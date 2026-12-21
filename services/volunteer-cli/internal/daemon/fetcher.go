package daemon

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"strings"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/client"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Fetcher is a background goroutine that fills the pre-fetch queue.
// It is controlled entirely via context cancellation — no Stop/Start methods.
// To pause: cancel the context (goroutine exits). To resume: create a new Fetcher.
type Fetcher struct {
	queue       *PreFetchQueue
	selector    *WeightedSelector
	leafCache   *LeafCache
	registry    *RuntimeRegistry
	multiClient *MultiServerClient
	logger      *slog.Logger
	backoff     time.Duration
	maxBackoff  time.Duration
	cachedHW    *lettucev1.HardwareCapabilities
	// hardwareFn returns the CURRENT advertisement (the daemon's
	// advertisedHardware), which a late container-engine detection may have
	// lowered the memory budget of (TB-63); cachedHW is the fallback for tests
	// that build a Fetcher by hand.
	hardwareFn func() *lettucev1.HardwareCapabilities
	pubKey     ed25519.PublicKey
	// notices receives the fetcher's volunteer-facing escalations (too-old
	// rejection, runtime breaker trip, no-work diagnostic); headStatus keeps
	// each head's update-required flag current. Both are nil-safe.
	notices    *NoticeLog
	headStatus *HeadStatusTracker

	// silentPolls counts, per head, the consecutive fetch rounds in which the
	// head was asked and answered every request empty without saying why, and
	// silentLeafs names the leafs it was asked for in those rounds. warnedNoWork
	// records that the streaks raised the machine-wide "connected but getting
	// no work" diagnostic, warnedHeads the heads that got one of their own. See
	// noteEmptyRound. Owned by the single Run goroutine — no lock.
	silentPolls  map[string]int
	silentLeafs  map[string][]string
	warnedNoWork bool
	warnedHeads  map[string]bool

	// reRegisterFn re-registers this machine against one head after a host-unknown
	// work-path refusal (BG-25 self-heal): it discards the refused id, registers with an
	// empty host id (so the head mints a fresh one), persists and returns the head's
	// new id (possibly empty). Injected from the daemon; nil disables self-heal (the
	// refusal then falls through to the normal reconnect backoff).
	reRegisterFn func(ctx context.Context, head *ServerConnection) (string, error)

	// readvertiseFn re-registers this machine with one head when the runtimes it
	// can run changed since that head last heard them — a container engine
	// detected after start (TB-59). Called at the top of each head's turn,
	// before any request, so the head's dispatch gate admits the newly runnable
	// leafs instead of refusing them until a restart. nil disables it.
	readvertiseFn func(ctx context.Context, head *ServerConnection)

	// engineUnreachableFn takes a container runtime whose engine stopped
	// answering out of service (Daemon.NoteContainerEngineUnreachable, TB-80).
	// Called once per outage from bufferBatch, on the fetcher's goroutine.
	// nil in tests that never exercise it.
	engineUnreachableFn func(rt runtime.Runtime, err error) bool

	// leafsRefreshedFn is told after a round refreshed at least one head's leaf
	// catalog, so what depends on the enabled leafs — the VM-clip notices
	// (TB-92) — is re-evaluated against the new one. Injected from the daemon.
	leafsRefreshedFn func()
	// runtimeBlockedFn re-evaluates whether EVERY attached leaf is
	// runtime-blocked (needs a runtime this machine lacks or the volunteer has
	// not trusted its head for — the pre-request skip's own verdict) and keeps
	// the "runtime_blocked" notice in step with it, returning the verdict
	// (TB-60). Owned by the daemon so the notice survives fetcher restarts and
	// a late runtime registration can resolve it. nil = never blocked.
	runtimeBlockedFn func() bool

	// enabledLeafsFunc is called to get enabled leafs for a server.
	// Injected from the daemon to reuse its filtering logic.
	enabledLeafsFunc func(serverName string) []CachedLeafInfo

	// leafPrefsFunc returns leaf ID filter and block list from config.
	leafPrefsFunc func() (leafIDs, blockedIDs []string)

	// serverBlockedLeafIDsFunc returns the leaf IDs a server's per-server
	// leaf_preferences exclude, so the any-leaf fallback can tell the head not to
	// dispatch them. Injected from the daemon.
	serverBlockedLeafIDsFunc func(serverName string) []string

	// shouldFetchFunc checks whether fetching is allowed (disk space, scheduler, etc.).
	// Returns true if fetching should proceed, false to wait.
	shouldFetchFunc func() bool

	// leafFailurePausedFn reports whether a leaf is currently held back by the
	// per-leaf execution-failure breaker (TB-10): its units ran on this machine
	// and failed, repeatedly, so re-requesting them only burns units. Distinct
	// from the per-runtime breaker below, which counts capability failures
	// (missing runtime, failed Prepare) and pauses a whole runtime kind. Injected
	// from the daemon, which owns the counter because failures are observed on
	// the coordinator goroutine. nil disables the skip.
	leafFailurePausedFn func(leafID string) bool

	// leafDiskGateFn is the per-leaf disk gate (TB-24): whether fetching work
	// for this leaf is currently allowed given free space, the leaf's declared
	// disk need, and the volunteer's usage budget. shouldFetch already blocks
	// the loop when NO leaf passes; this skip is the precise half — with mixed
	// leafs, the affordable ones keep fetching while an unaffordable one is
	// skipped instead of being requested, pulled, and dying mid-pull with
	// ENOSPC. Injected from the daemon; nil disables the skip.
	leafDiskGateFn func(leaf CachedLeafInfo) (bool, string)

	// leafNeedsAbsentGPUFn reports a leaf that requires a GPU this machine does
	// not offer — the head refuses those at dispatch, so requesting them only
	// burns an RPC, and letting them reach the disk gate logs disk remedies for
	// a leaf no allowance raise could unblock (TB-30). Injected from the
	// daemon; nil disables the skip.
	leafNeedsAbsentGPUFn func(leaf CachedLeafInfo) bool

	// leafClassBufferFullFn reports a leaf whose resource class — GPU work,
	// container work where the container engine's VM runs fewer units at once
	// than there are slots, or the leaf itself when fewer of its units run at
	// once — has already reached its own hours target (TB-48). Such a leaf is
	// skipped BEFORE RequestWorkUnit: asking for it would only produce
	// arrivals the buffer refuses on the spot.
	// A round in which every remaining leaf was skipped this way is "buffer
	// full for what this machine can use", not "the head has no work" — Run
	// waits on the buffer cadence and leaves the no-work diagnostic alone.
	// Injected from the daemon; nil disables the skip.
	leafClassBufferFullFn func(leaf CachedLeafInfo) (bool, string)

	// --- CLIENT WORK BUFFER (Layer 1) ---
	// workBufferFullFn reports whether the hours-based client work buffer is full.
	// When it returns true the fetcher issues ZERO RequestWorkUnit calls (DoD #2).
	// Since TB-32 a full-by-hours buffer that cannot occupy an idle slot reports
	// NOT full, so fetching continues in starved-backfill mode (below).
	workBufferFullFn func() bool
	// workInHandFn reports whether the buffer already holds the next unit for
	// every slot (Daemon.workInHandForEverySlot). A head's empty answer to such
	// a machine is not counted toward the "connected but getting no work"
	// diagnostic. nil counts every empty answer.
	workInHandFn func() bool
	// heldFromHeadFn counts the units this machine holds (buffered or running)
	// from one head, so a head that answered INFLIGHT_CAP is asked again only
	// once one of them is done. nil counts zero, which leaves the cap wait to its
	// time limit.
	heldFromHeadFn func(headName string) int
	// idleSlotsFn reports how many slots sit idle with nothing in the buffer the
	// picker would start, and how many slots there are. A head's stated reason is
	// worth a warning only while it leaves a slot like that. nil reports none.
	idleSlotsFn func() (idle, total int)
	// starvedBackfillFn reports the TB-32 starved-backfill state: the buffer is
	// full by hours but a slot is idle with nothing admissible buffered, so the
	// ONLY point of fetching is to fill that slot. The fetcher then also applies
	// leafFitGateFn, skipping leafs whose declared spec could not be admitted
	// right now — without the skip it would just re-request the big-memory leaf
	// that saturated the buffer in the first place. Injected from the daemon;
	// nil disables the mode (plain deficit fetching).
	starvedBackfillFn func() bool
	// leafFitGateFn reports whether a unit shaped like this leaf's declared
	// execution spec could currently be admitted to a slot. Only consulted in
	// starved-backfill mode — normal deficit fetching deliberately buffers ahead
	// units that cannot run beside the current mix but will run later.
	leafFitGateFn func(leaf CachedLeafInfo) (bool, string)
	// bufferAcceptsFn is the arrival-time guard on each unit of a batch reply
	// (TB-32): a unit over the hours target that cannot start now is abandoned
	// back to the head for immediate re-dispatch instead of being held past its
	// usefulness and dropped at 90 % of deadline. nil accepts everything.
	bufferAcceptsFn func(wu *runtime.WorkUnit) (bool, string)
	// unfitBufferedFn is the buffer-sweep half of a live resource-limit change
	// (TB-79): it names why a BUFFERED unit can no longer run on this machine
	// ("" when it still can). sweepBuffer gives such units back un-run. nil
	// keeps everything.
	unfitBufferedFn func(wu *runtime.WorkUnit) string
	// batchSizeFn returns how many assignments to request for a leaf given an
	// estimate of seconds-per-unit and the share of the buffer's deficit the
	// head and leaf weights give it (1 = all of it), clamped to
	// [1, maxBatchPerRequest]. The leaf is passed so a GPU-required leaf is
	// sized against the GPU class's own deficit, not the whole buffer's (TB-48).
	batchSizeFn func(leaf CachedLeafInfo, estSecondsPerUnit, share float64) int32
	// unitEstSecondsFn estimates wall-clock seconds for one arrived unit: the
	// figure it is booked at against the weights (0 = unknown).
	unitEstSecondsFn func(leafID string, rscFpopsEst float64) float64
	// unitCoresFn is the cores an arrived unit is booked at against the
	// weights: the fewest it will be granted (nil = one).
	unitCoresFn func(wu *runtime.WorkUnit) int
	// leafEstSecondsFn estimates wall-clock seconds for ONE unit of the given leaf
	// (0 = unknown), used to size the per-leaf batch request BEFORE any of that
	// leaf's units have been buffered (#29). It prefers the leaf-level,
	// benchmark-independent estimate carried in CachedLeafInfo
	// (EstimatedDurationSeconds), so it stays non-zero even on a host with no CPU
	// benchmark — the exact case the old FP-ops-only path tripped to 0. Since TB-34
	// the daemon folds in the per-unit estimate observed on the leaf's last ARRIVED
	// batch (max wins), so a leaf-level figure far below the units' real size stops
	// producing 60× over-asks after the first round.
	leafEstSecondsFn func(leaf CachedLeafInfo) float64
	// noteArrivalEstFn feeds the daemon one arrived unit's rsc_fpops_est so the
	// arrival-side estimate above learns (TB-34). nil disables the learning.
	noteArrivalEstFn func(leafID string, rscFpopsEst float64)
	// noteArrivalDeadlineFn feeds the daemon one arrived unit's deadline, so
	// the deadline check knows the leaf's before asking again. nil ignores it.
	noteArrivalDeadlineFn func(leafID string, deadlineSeconds int32)
	// leafDeadlineGateFn reports a leaf whose units cannot finish before their
	// deadline on this machine (deadline_skip.go). Such a leaf is skipped
	// before RequestWorkUnit; its notice is the daemon's. nil disables it.
	leafDeadlineGateFn func(leaf CachedLeafInfo) (bool, string)

	// batchCap caps the next ask per head+leaf after a round whose tail the buffer
	// returned (TB-34's batch feedback): the cap is what that round actually KEPT
	// plus one, so a mis-sized ask shrinks immediately instead of re-asking the
	// same figure from the same wrong estimate; a round kept in full clears the
	// cap. Keyed "head|leafID". Owned by the single Run goroutine — no lock (the
	// runtimeAbandons pattern).
	batchCap map[string]int32

	// heldWorkUnitIDsFn returns the ids of every work unit the volunteer currently
	// holds — its prefetch buffer (buffered, not yet started) plus its active slots
	// (in-transit and running) — reported on every RequestWorkUnit so the head can
	// release reservations the volunteer no longer holds. nil disables reporting.
	heldWorkUnitIDsFn func() []string

	// rateLimitBackoff is the fixed local backoff floor applied when a head
	// answers codes.ResourceExhausted. ResourceExhausted carries NO
	// server-directed value (the head is shedding load and wants the caller gone
	// now), so this is a pure jittered LOCAL backoff, distinct from the
	// authoritative server-directed retry delay carried in the response body.
	rateLimitBackoff time.Duration

	// --- ESCALATION (#15 fix 4): per-runtime consecutive-abandon breaker ---
	// runtimeAbandons counts consecutive capability-driven abandons (missing or
	// incapable runtime, or a failed Prepare), keyed on the normalized runtime
	// name. pausedRuntimes records when a runtime tripped the breaker so its
	// leafs are skipped until the cooldown elapses. Both are owned by the single
	// Run goroutine — no lock needed.
	runtimeAbandons map[string]int
	pausedRuntimes  map[string]time.Time

	// now is the clock seam (defaults to time.Now). Tests advance it to exercise
	// the pause cooldown without real sleeps.
	now func() time.Time

	// waiting names the idle wait the loop is sitting in ("" when it is not),
	// and waitingSince when it entered it. The loop re-checks every wait about
	// once a second but logs only the transition into it and out of it, so a
	// two-hour schedule window is two Debug lines, not 7,200 (TB-91). Owned by
	// the single Run goroutine — no lock needed.
	waiting      string
	waitingSince time.Time
}

// enterWait logs msg the first time the loop settles into the wait named
// reason and stays silent on every re-check after that (TB-91). Moving from
// one wait straight into another closes the first one.
func (f *Fetcher) enterWait(reason, msg string, args ...any) {
	if f.waiting == reason {
		return
	}
	f.leaveWait()
	f.waiting, f.waitingSince = reason, f.now()
	f.logger.Debug(msg, args...)
}

// leaveWait logs how long the loop sat in its current wait, if it was in one.
func (f *Fetcher) leaveWait() {
	if f.waiting == "" {
		return
	}
	f.logger.Debug("fetcher: wait over", "reason", f.waiting, "waited", f.now().Sub(f.waitingSince).Round(time.Second).String())
	f.waiting = ""
}

// Cadence defaults.
//
// The single authoritative cadence is the head-provided server-directed retry
// delay (RequestWorkUnitResponse.RetryAfterSeconds), obeyed verbatim via
// ServerConnection.NextContactAt. There is no client-side minimum-interval
// throttle anymore: the head decides when each volunteer checks back.
//
// defaultRateLimitBackoff is the fixed LOCAL backoff applied on
// codes.ResourceExhausted (which carries no server-directed value). It is
// jittered ±20% and capped at maxResourceExhaustedBackoff.
const (
	defaultRateLimitBackoff     = 30 * time.Second
	maxResourceExhaustedBackoff = 900 * time.Second
)

// maxBatchPerRequest is the SAFETY CEILING on how many assignments the volunteer
// requests in one RequestWorkUnit — not the primary limiter (#29). The primary
// limiter is the hours-deficit / per-unit-seconds math in requestBatchSize; this
// ceiling only stops a pathologically short-unit leaf from asking for an
// unbounded batch. Raised from 8 to 64 so short-unit leafs can actually fill
// work_buffer_hours in one request instead of idling between polls. Mirrors the
// head's max_batch_per_request default (also 64) so a volunteer never asks for
// more than the head will hand out in a batch.
const maxBatchPerRequest = 64

// runtimeAbandonPauseThreshold is how many consecutive capability-driven
// abandons for one runtime trip the circuit breaker. It matches the head's
// max_reassignments default (3): after a volunteer has caused a unit to exhaust
// its reassignments once, it stops contributing.
const runtimeAbandonPauseThreshold = 3

// reservationDropMargin is the safety window before a buffered unit's reservation
// window (reserved_until, sized once at hand-out and never renewed) lapses, at
// which point the fetcher drops it from the work buffer rather than wasting a
// run-start (StartWork) on a unit the head may have already re-staged via its
// lapsed-reservation sweep. It is the deadline-based-leasing analogue of the old
// prepare-heartbeat renewal interval: large enough to absorb a slow image pull
// before the unit reaches a slot, small enough that we don't race the head's
// reclaim. See PreFetchQueue.DropLapsedReservations.
const reservationDropMargin = 60 * time.Second

// expiringDropThreshold is the fraction of a buffered unit's deadline that must
// still remain for the unit to stay buffered: sweepBuffer drops it once 90 % of
// the deadline, measured from fetch, has passed without a slot starting it. See
// PreFetchQueue.DropExpiring.
const expiringDropThreshold = 0.1

// sweepBuffer drops buffered units that have aged out, on two independent
// grounds, and gives back units a resource-limit change has made unrunnable.
// Idempotent and cheap (one mutex, one pass over a short slice), so it is safe
// to call from both the fetcher loop and the daemon's buffer-maintenance
// ticker — whichever is still running.
func (f *Fetcher) sweepBuffer() {
	// Deadline safety: drop at 90% of the unit's deadline.
	f.queue.DropExpiring(expiringDropThreshold)

	// A unit whose declaration the live budget no longer covers (the memory
	// limit was lowered after it was buffered, TB-79) can never start here:
	// admission would refuse it forever and the starvation cap would hold
	// backfills behind it. Give it back now, flagged un-run so the head closes
	// the copy RETURNED (budget-neutral, TB-35) and re-offers it at once.
	if f.unfitBufferedFn != nil {
		for _, u := range f.queue.DropUnfit(func(item *PreFetchItem) string {
			if item == nil || item.WU == nil {
				return ""
			}
			if item.RunStarted {
				return "" // restarted by the volunteer: started as asked
			}
			return f.unfitBufferedFn(item.WU)
		}) {
			f.logger.Info("fetcher: returning buffered unit this machine can no longer run", "work_unit_id", u.Item.WU.ID, "leaf_id", u.Item.WU.LeafID, "reason", u.Reason)
			if u.Item.Conn != nil && u.Item.Conn.Client != nil {
				f.giveBackWorkUnit(context.Background(), u.Item.Conn, u.Item.WU, u.Reason)
			}
			if u.Item.Runtime != nil && u.Item.Prep != nil {
				if err := u.Item.Runtime.Cleanup(u.Item.Prep); err != nil {
					f.logger.Warn("cleanup failed for returned item", "work_unit_id", u.Item.WU.ID, "error", err)
				}
			}
		}
	}

	// Drop buffered items whose head-side reservation window has (nearly) lapsed.
	// With per-task heartbeats removed, the reservation window (reserved_until) is
	// sized ONCE at hand-out and is NOT renewed, so a unit held in the buffer past
	// its window is re-staged by the head's lapsed-reservation sweep. This guard
	// drops such a unit `reservationDropMargin` ahead of lapse, before we waste a
	// run-start (StartWork) on a unit the head no longer believes is ours.
	f.queue.DropLapsedReservations(reservationDropMargin, f.now())
}

// runtimeAbandonCooldown is how long a tripped runtime stays paused before it
// is re-probed once. Container backends recover (Docker/Podman restart) and
// leaf ExecutionSpecs change on head edits, so the pause is time-bounded rather
// than permanent-until-restart; this lines up with the 5-min leaf-cache refresh.
const runtimeAbandonCooldown = 10 * time.Minute

// NewFetcher creates a new fetcher that fills the pre-fetch queue.
func NewFetcher(d *Daemon, queue *PreFetchQueue, selector *WeightedSelector, leafCache *LeafCache) *Fetcher {
	return &Fetcher{
		queue:                    queue,
		selector:                 selector,
		leafCache:                leafCache,
		registry:                 d.runtimeRegistry,
		multiClient:              d.multiClient,
		logger:                   d.logger,
		backoff:                  d.initialBackoff,
		maxBackoff:               d.maxBackoff,
		cachedHW:                 d.cachedHW,
		hardwareFn:               d.advertisedHardware,
		pubKey:                   d.pubKey,
		notices:                  d.notices,
		headStatus:               d.headStatus,
		reRegisterFn:             d.reRegisterHost,
		readvertiseFn:            d.readvertiseIfPending,
		runtimeBlockedFn:         d.refreshRuntimeBlocked,
		leafsRefreshedFn:         d.refreshLeafNotices,
		engineUnreachableFn:      d.NoteContainerEngineUnreachable,
		enabledLeafsFunc:         d.enabledLeafs,
		leafPrefsFunc:            d.leafPreferences,
		serverBlockedLeafIDsFunc: d.serverBlockedLeafIDs,
		shouldFetchFunc:          d.shouldFetch,
		leafFailurePausedFn:      d.leafFailurePaused,
		leafDiskGateFn:           d.leafDiskGate,
		leafNeedsAbsentGPUFn:     d.leafNeedsAbsentGPU,
		leafClassBufferFullFn:    d.leafClassBufferFull,
		workBufferFullFn:         d.workBufferFull,
		workInHandFn:             d.workInHandForEverySlot,
		heldFromHeadFn:           d.heldFromHead,
		idleSlotsFn:              d.starvedIdleSlots,
		starvedBackfillFn:        d.starvedBackfill,
		leafFitGateFn:            d.leafFitGate,
		bufferAcceptsFn:          d.bufferAccepts,
		unfitBufferedFn:          d.unfitBuffered,
		batchSizeFn:              d.requestShareBatchSize,
		unitEstSecondsFn:         d.estSecondsForUnit,
		unitCoresFn:              d.bookedCPUCores,
		leafEstSecondsFn:         d.leafEstSeconds,
		noteArrivalEstFn:         d.noteArrivalEstimate,
		noteArrivalDeadlineFn:    d.noteArrivalDeadline,
		leafDeadlineGateFn:       d.leafDeadlineGate,
		heldWorkUnitIDsFn:        d.heldWorkUnitIDs,
		rateLimitBackoff:         defaultRateLimitBackoff,
		runtimeAbandons:          make(map[string]int),
		pausedRuntimes:           make(map[string]time.Time),
		batchCap:                 make(map[string]int32),
		silentPolls:              make(map[string]int),
		silentLeafs:              make(map[string][]string),
		warnedHeads:              make(map[string]bool),
		now:                      time.Now,
	}
}

// noWorkWarnThreshold is how many consecutive empty polls of one head — rounds
// in which the head was actually asked and answered every request with no work
// and no reason — trigger the one-time "connected but getting no work"
// diagnostic WARN. Each such round obeys the head's retry delay, so this is
// roughly half a minute of genuine idleness, long enough to skip a
// momentarily-empty queue but short enough to be useful. A round that asked
// nothing (every leaf skipped before the request) is not a poll and does not
// count (TB-60), and neither is an empty answer while the buffer already holds
// the next unit for every slot, or a round while a head is holding this
// machine at its in-flight cap. A head that says why it sent nothing ends its
// own streak; the other heads' streaks go on.
const noWorkWarnThreshold = 5

// idleWait is how long the fetcher sleeps when there is nothing to do right now
// (buffer full, every head waiting out its server-directed delay with no
// computable wake time, or no work served). The cadence between actual
// RequestWorkUnit calls is governed by the head's retry delay, not this value;
// this is only the loop's poll granularity.
const idleWait = 5 * time.Second

// Run is the fetcher's main loop. It fills the client work buffer until ctx is
// cancelled. Cadence is entirely server-directed: each head stamps a
// retry_after_seconds the volunteer obeys via ServerConnection.NextContactAt.
func (f *Fetcher) Run(ctx context.Context) {
	f.logger.Info("fetcher: started", "max_batch_per_request", maxBatchPerRequest)

	for {
		select {
		case <-ctx.Done():
			f.logger.Info("fetcher: context cancelled, exiting")
			return
		default:
		}

		// Buffer maintenance runs BEFORE the fetch gate, not after it (TB-19).
		//
		// Both guards below are deadline safety, and a buffered unit ages out
		// whether or not we are currently allowed to ask for more work. They used
		// to sit after the shouldFetch early-continue, so they went dormant during
		// exactly the long idle stretches — a closed schedule window, a tripped
		// disk gate — in which a unit sits long enough to expire. Observed: units
		// dropped 5 min 47 s and 27 min 7 s AFTER their head-side reservation had
		// already lapsed on two scheduled hosts, versus on the second it came due
		// on a third host running scheduling_mode ALWAYS.
		//
		// This ordering does not cover a thermal/resource pause, which cancels the
		// whole fetcher goroutine — Daemon.runBufferMaintenance covers that.
		f.sweepBuffer()

		// Check if fetching is allowed (disk space, scheduler, etc.).
		if f.shouldFetchFunc != nil && !f.shouldFetchFunc() {
			f.enterWait("fetch_gate", "fetcher: shouldFetch returned false, not requesting")
			if !f.sleep(ctx, 1*time.Second) {
				return
			}
			continue
		}

		// CLIENT WORK BUFFER (DoD #2): when the hours-based buffer is full, issue
		// ZERO RequestWorkUnit calls. Re-check on a short cadence (f.backoff, not
		// the longer idleWait) so the fetcher refills promptly the moment a running
		// slot completes and frees buffer capacity, without polling the head.
		// A queue at its depth is a full buffer too, whatever the hours say:
		// nothing a head sent now could be buffered, only given back.
		if full, queueFull := f.workBufferFullFn != nil && f.workBufferFullFn(), f.queue.Room() == 0; full || queueFull {
			f.enterWait("buffer_full", "fetcher: work buffer full, not requesting", "queue_len", f.queue.Len(), "queue_at_depth", queueFull)
			recheck := f.backoff
			if recheck <= 0 {
				recheck = time.Millisecond
			}
			if !f.sleep(ctx, recheck) {
				return
			}
			continue
		}

		// SERVER-DIRECTED DELAY (DoD #1): if every available head is still waiting
		// out its retry delay, sleep until the earliest NextContactAt (or a poll
		// tick), issuing no requests in the meantime.
		if wait, ok := f.waitUntilHeadEligible(); ok {
			f.enterWait("head_retry_delay", "fetcher: every head is waiting out its retry delay or holding this machine at its in-flight cap", "wait", wait)
			if !f.sleep(ctx, wait) {
				return
			}
			continue
		}
		f.leaveWait()

		f.logger.Debug("fetcher: attempting fetchOne", "queue_len", f.queue.Len())

		// Try to fetch a batch of work units.
		round, err := f.fetchRound(ctx)
		if err != nil {
			f.logger.Warn("fetcher: fetchOne returned error", "error", err)
			if !f.sleep(ctx, idleWait) {
				return
			}
			continue
		}

		if round.pushed == 0 && round.requested == 0 {
			// Nothing was asked of any head, so this round says nothing about the
			// heads and must not feed the "no work after repeated polls" streak
			// (TB-60): with the pre-request skips a runtime-blocked host asked
			// nothing every round and the notice fired 5 s after start, claiming
			// polls that never happened.
			if round.classFull > 0 {
				// TB-48: every leaf left to ask about belongs to a resource class
				// whose buffer is already at target — the GPU class on a host with
				// more slots than GPUs, the container class on one whose engine's
				// VM runs fewer container units at once than it has slots, or the
				// leaf's own class when fewer of its units run at once (its cores,
				// its memory, the volunteer's running cap for it). That is the
				// buffer being full for what this machine can use, not the head
				// having no work: wait on the loop's poll granularity (no RPC, no
				// retry delay to obey).
				f.logger.Debug("fetcher: every requestable leaf is at its class buffer target, not requesting", "class_full_leafs", round.classFull)
				if !f.sleep(ctx, idleWait) {
					return
				}
				continue
			}
			// Every attached leaf runtime-blocked is a static configuration fact
			// with its own notice, raised at once and kept current by the daemon
			// (runtime_blocked); poll slowly — nothing changes until a runtime is
			// registered (TB-59) or the leaf set does. Every other request-less
			// round (a paused runtime or leaf, a disk or fit gate, an absent GPU,
			// no head reachable) already has its own notice: stay silent.
			if f.runtimeBlockedFn != nil && f.runtimeBlockedFn() {
				f.logger.Debug("fetcher: no attached leaf can run on this machine; not requesting")
				if !f.sleep(ctx, idleWait) {
					return
				}
				continue
			}
			f.logger.Debug("fetcher: nothing requested this round (every leaf skipped for a reason with its own notice, or no head reachable)")
			if !f.sleep(ctx, f.backoff) {
				return
			}
			continue
		}

		// A request went out, so at least one leaf passed the runtime gate: keep
		// the runtime-blocked verdict current (it resolves its notice if live).
		if f.runtimeBlockedFn != nil {
			f.runtimeBlockedFn()
		}

		if round.pushed == 0 {
			f.noteEmptyRound(round)
			// No work was buffered this cycle (no assignments, or every assignment
			// was abandoned as unusable). The authoritative cadence is the head's
			// retry delay, obeyed via NextContactAt by the head-eligibility gate at
			// the top of the loop. This small no-work floor (f.backoff) only prevents
			// a busy-spin when a head answers with a zero delay and no work; it does
			// NOT grow (cadence is server-directed, not client exponential backoff).
			if !f.sleep(ctx, f.backoff) {
				return
			}
			continue
		}

		f.noteWorkArrived()
	}
}

// noteEmptyRound accounts for one fetch round that asked a head for work and
// buffered nothing. When a head's streak reaches noWorkWarnThreshold it
// surfaces the "connected but getting no work" diagnostic exactly once,
// instead of leaving the operator staring at a silent, idle daemon. Run only
// calls it for rounds that issued a request (TB-60).
//
// Each head keeps its own streak. A head that said why it sent nothing ends
// its streak and its own notice: its reason has a notice of its own
// (no_work_reason.go). A head that answered every request of the round
// without a reason adds one to its streak, but only while the machine is, or
// is about to be, without work, and no head is holding it at its in-flight
// cap. A buffer that already holds the next unit for every slot is not
// without work: on a fast host it is what a head's per-machine in-flight cap
// looks like from a head too old to say so (the head refuses a buffer deeper
// than the cap), and the notice told such a volunteer the heads had no units
// for the machine beside a full queue. A head holding this machine at its cap
// has work for it: above five slots per head the buffer can never hold a unit
// per slot under a cap of ten, so only the stated cap keeps the diagnostic
// honest there.
//
// The streak used to be one count for the whole machine, fed by every round in
// which no answer was explained, and ended only by work. Each head sets its own
// retry delay, so many rounds asked only the head with the shortest one; when
// that was a head that never says why (an older build), five such rounds raised
// a warning worded for every leaf on every head, beside the other heads' own
// lines, that lasted until work arrived.
func (f *Fetcher) noteEmptyRound(round fetchRound) {
	inHand := f.workInHandFn != nil && f.workInHandFn()
	capped := f.anyHeadCapWaiting()
	f.logger.Debug("fetcher: fetchOne buffered no work", "work_in_hand_for_every_slot", inHand,
		"explained_answers", round.explained, "silent_heads", len(round.silent), "head_holding_cap", capped)
	for _, head := range round.explainedHeads {
		f.noteHeadExplained(head)
	}
	if !inHand && !capped {
		for _, s := range round.silent {
			f.noteHeadSilent(s.head, s.leafs)
		}
	}
	f.refreshNoWorkNotices()
}

// noteHeadExplained ends a head's silent streak: it said why it sent nothing.
// Its own no-work notice ends with it, one an earlier fetcher raised included.
func (f *Fetcher) noteHeadExplained(head string) {
	delete(f.silentPolls, head)
	delete(f.silentLeafs, head)
	delete(f.warnedHeads, head)
	if head != "" { // an empty head would match every notice
		f.notices.Resolve("no_work", head, "")
	}
}

// noteHeadSilent adds one round to a head's silent streak, with the leafs it
// was asked for in it ("" for a request that named none).
func (f *Fetcher) noteHeadSilent(head string, leafs []string) {
	if f.silentPolls == nil {
		f.silentPolls = make(map[string]int)
	}
	if f.silentLeafs == nil {
		f.silentLeafs = make(map[string][]string)
	}
	f.silentPolls[head]++
	for _, l := range leafs {
		if l != "" && !contains(f.silentLeafs[head], l) {
			f.silentLeafs[head] = append(f.silentLeafs[head], l)
		}
	}
}

// refreshNoWorkNotices raises the no-work diagnostic for the heads whose
// streak reached noWorkWarnThreshold, worded for what they are. While no
// attached head has a reason on record for sending nothing (HeadStatusTracker),
// it is the one machine-wide notice it always was: every head asked had
// nothing and said nothing. Once any head has said why, that wording would
// speak for that head too, so it is resolved and each silent head gets a
// notice of its own, naming it and the leafs it was asked for. A notice for a
// head no longer attached is resolved.
func (f *Fetcher) refreshNoWorkNotices() {
	servers := f.attachedServers()
	f.resolveDetachedNoWork(servers)
	explains := false
	var silent []*ServerConnection
	for _, srv := range servers {
		if f.headStatus.Get(srv.Config.GRPCAddress).NoWork.Reason != "" {
			explains = true
		}
		if f.silentPolls[srv.Name] >= noWorkWarnThreshold {
			silent = append(silent, srv)
		}
	}
	// One form at a time: the machine-wide notice while no head says why, the
	// heads' own once one does.
	if explains {
		f.notices.ResolveDaemonWide("no_work")
		f.warnedNoWork = false
	} else {
		for _, srv := range servers {
			if srv.Name != "" { // an empty head would match every notice
				f.notices.Resolve("no_work", srv.Name, "")
				delete(f.warnedHeads, srv.Name)
			}
		}
	}
	if len(silent) == 0 {
		return
	}
	if !explains {
		if !f.warnedNoWork {
			f.warnNoWork()
			f.warnedNoWork = true
		}
		return
	}
	if f.warnedHeads == nil {
		f.warnedHeads = make(map[string]bool)
	}
	for _, srv := range silent {
		if !f.warnedHeads[srv.Name] {
			f.warnNoWorkFromHead(srv)
			f.warnedHeads[srv.Name] = true
		}
	}
}

// attachedServers is every head this fetcher works with, available or not.
func (f *Fetcher) attachedServers() []*ServerConnection {
	if f.multiClient == nil {
		return nil
	}
	return f.multiClient.Servers()
}

// resolveDetachedNoWork resolves the no-work notice of every head that is no
// longer among servers: a notice an earlier fetcher raised must not outlive
// the head it names.
func (f *Fetcher) resolveDetachedNoWork(servers []*ServerConnection) {
	attached := make(map[string]bool, len(servers))
	for _, srv := range servers {
		attached[srv.Name] = true
	}
	all, _ := f.notices.Since(0)
	for _, n := range all {
		if n.Code == "no_work" && n.ResolvedAt == nil && n.Head != "" && !attached[n.Head] {
			f.notices.Resolve("no_work", n.Head, "")
			delete(f.warnedHeads, n.Head)
		}
	}
}

// noteWorkArrived ends every no-work streak: the diagnostic can fire again if
// the volunteer later goes idle for a new reason, and every live no_work
// notice is resolved, the machine-wide one and each head's, because work
// arriving is exactly that condition ending — it used to outlive hours of
// completed units (TB-50). The resolve is unconditional rather than gated on
// this fetcher's own record: the fetcher is recreated on every pause/resume,
// and the notice an earlier instance raised is still in the ring.
func (f *Fetcher) noteWorkArrived() {
	f.silentPolls = make(map[string]int)
	f.silentLeafs = make(map[string][]string)
	f.warnedHeads = make(map[string]bool)
	f.warnedNoWork = false
	f.notices.Resolve("no_work", "", "")
	f.resolveCapNoticesIfBusy()
}

// sleep waits for d or until ctx is cancelled. Returns false if ctx was
// cancelled (the caller should return).
func (f *Fetcher) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// waitUntilHeadEligible reports whether EVERY available head is still waiting out
// its server-directed retry delay. If so it returns the duration until the
// earliest head becomes eligible (capped at idleWait so a far-future delay still
// re-checks periodically) and true. If at least one head is contactable now, it
// returns (0, false).
func (f *Fetcher) waitUntilHeadEligible() (time.Duration, bool) {
	now := f.now()
	var earliest time.Time
	any := false
	for _, srv := range f.availableServers() {
		next := srv.NextContactAt
		if f.capWaiting(srv) {
			// Held at its in-flight cap until a copy finishes: re-checked on the
			// poll granularity below, so a completion is noticed within idleWait.
			if hold := now.Add(idleWait); hold.After(next) {
				next = hold
			}
		}
		if !now.Before(next) {
			// Contactable now.
			return 0, false
		}
		any = true
		if earliest.IsZero() || next.Before(earliest) {
			earliest = next
		}
	}
	if !any {
		// No available heads at all (all in connection backoff) — let the caller
		// fall through to fetchOne, which returns no work and sleeps.
		return 0, false
	}
	wait := earliest.Sub(now)
	if wait > idleWait {
		wait = idleWait
	}
	return wait, true
}

// warnNoWork emits the one-time "connected but getting no work" diagnostic:
// the heads were asked, repeatedly, and had nothing for this machine. Since
// TB-60 it is reached only after rounds that actually issued a request, so
// the "every leaf is runtime-blocked" cases — a static configuration fact
// that used to be the first two branches here — cannot be what it is
// reporting; that verdict has its own notice (runtime_blocked, raised at
// once by the daemon). A partly blocked host is noted in passing, because a
// leaf the machine can never run is one the head is never asked for.
func (f *Fetcher) warnNoWork() {
	runtimes := f.runtimeNames()

	var totalLeafs, runtimeBlocked int
	if f.enabledLeafsFunc != nil && f.multiClient != nil {
		for _, srv := range f.multiClient.Servers() {
			for _, lf := range f.enabledLeafsFunc(srv.Name) {
				totalLeafs++
				if _, missing, untrusted := leafRuntimeVerdict(lf, f.registry, srv.Config); missing || untrusted {
					runtimeBlocked++
				}
			}
		}
	}

	blockedNote := ""
	if runtimeBlocked > 0 {
		blockedNote = fmt.Sprintf(" %d of the %d attached leaf(s) need a runtime this machine does not offer their head and are never requested.", runtimeBlocked, totalLeafs)
	}
	f.logger.Warn("connected but getting no work after repeated polls — the head has no matching units for this volunteer right now",
		"runtimes", runtimes, "attached_leafs", totalLeafs, "runtime_blocked_leafs", runtimeBlocked,
		"hint", "normal if the queue is just empty; if it persists, check that your runtimes match the leafs and that disk/scheduling aren't pausing fetches")
	f.notices.Notify(NoticeWarn, "no_work",
		fmt.Sprintf("Connected but getting no work after repeated polls: the attached heads have no units matching this machine right now (%d attached leaf(s); runtimes: %s). This is normal when a queue is empty; if it persists, check that the leafs match this machine's runtimes and that disk space or the schedule is not pausing fetches.%s",
			totalLeafs, strings.Join(runtimes, ", "), blockedNote),
		"", "")
}

// warnNoWorkFromHead emits the "connected but getting no work" diagnostic for
// one head, once per streak: the head was asked, repeatedly, answered with
// nothing and gave no reason, while another head has said why it sends
// nothing. It names the head and the leafs it was asked for, and counts only
// that head's leafs. A head that predates the reason field never gives one; a
// current one gives none when it simply has nothing ready.
func (f *Fetcher) warnNoWorkFromHead(srv *ServerConnection) {
	runtimes := f.runtimeNames()
	leafs := append([]string(nil), f.silentLeafs[srv.Name]...)
	sort.Strings(leafs)

	var totalLeafs, runtimeBlocked int
	if f.enabledLeafsFunc != nil {
		for _, lf := range f.enabledLeafsFunc(srv.Name) {
			totalLeafs++
			if _, missing, untrusted := leafRuntimeVerdict(lf, f.registry, srv.Config); missing || untrusted {
				runtimeBlocked++
			}
		}
	}
	what := "units"
	if len(leafs) > 0 {
		what = "units of " + leafList(leafs)
	}
	blockedNote := ""
	if runtimeBlocked > 0 {
		blockedNote = fmt.Sprintf(" %d of its %d enabled leaf(s) need a runtime this machine does not offer it and are never requested.", runtimeBlocked, totalLeafs)
	}
	f.logger.Warn("connected but getting no work from one head after repeated polls, and it gives no reason — it has no matching units for this volunteer right now",
		"server", srv.Name, "polls", f.silentPolls[srv.Name], "leafs", leafs, "runtimes", runtimes,
		"enabled_leafs", totalLeafs, "runtime_blocked_leafs", runtimeBlocked,
		"hint", "normal if its queue is just empty; a head on a Lettuce version older than 0.14 never says why it sends nothing")
	f.notices.Notify(NoticeWarn, "no_work",
		fmt.Sprintf("Connected to %s but getting no work from it after repeated polls, and it gives no reason: it has no %s matching this machine right now (runtimes: %s). This is normal when its queue is empty; a head that runs a Lettuce version older than 0.14 never says why it sends nothing.%s",
			srv.Name, what, strings.Join(runtimes, ", "), blockedNote),
		srv.Name, "")
}

// runtimeNames is the runtimes registered on this machine, sorted.
func (f *Fetcher) runtimeNames() []string {
	if f.registry == nil {
		return nil
	}
	runtimes := f.registry.AvailableRuntimes()
	sort.Strings(runtimes)
	return runtimes
}

// fetchOne issues at most one RequestWorkUnit (to the first eligible head/leaf
// in deficit order whose retry delay has elapsed), then prepares and buffers
// every assignment in the returned batch. It returns the number of units pushed
// into the client work buffer (0 = no work served). Cadence is server-directed:
// on every reply it stamps head.NextContactAt from the head's authoritative
// retry_after_seconds.
func (f *Fetcher) fetchOne(ctx context.Context) (int, error) {
	round, err := f.fetchRound(ctx)
	return round.pushed, err
}

// fetchRound is what one fetchOne pass did, for the Run loop's cadence
// decision: how many units it buffered, how many RequestWorkUnit calls it
// issued, and how many leafs it skipped only because their resource class's
// buffer is at target (TB-48). A pass with no request and a class-full skip is
// the buffer being full, not the head being empty.
type fetchRound struct {
	pushed    int
	requested int
	classFull int
	// explained counts the empty answers whose head named a reason.
	explained int
	// explainedHeads names the heads that named a reason for at least one of
	// their empty answers this round; silent names each head that was asked
	// and gave no reason for any of its answers, with the leafs it was asked
	// for. A head reached and skipped without a request is in neither.
	explainedHeads []string
	silent         []silentHead
}

// silentHead is a head that answered every request of a round without work
// and without a reason, and the leafs it was asked for ("" for a request that
// named none).
type silentHead struct {
	head  string
	leafs []string
}

// noteHeadAnswers records how one head answered this round.
func (r *fetchRound) noteHeadAnswers(head string, asked, explained bool, leafs []string) {
	switch {
	case !asked:
	case explained:
		r.explainedHeads = append(r.explainedHeads, head)
	default:
		r.silent = append(r.silent, silentHead{head: head, leafs: leafs})
	}
}

// fetchRound is fetchOne with the round's accounting; fetchOne keeps the
// pushed-count contract for callers that only need that.
func (f *Fetcher) fetchRound(ctx context.Context) (fetchRound, error) {
	var round fetchRound
	// ESCALATION (#15 fix 4): expire any paused runtimes whose cooldown has
	// elapsed so they are re-probed once. Done here (not only inside runtimePaused)
	// so a runtime no longer referenced by any leaf still clears eventually.
	f.expirePausedRuntimes()

	// Refresh leaf cache for servers that need it.
	refreshed := false
	for _, srv := range f.multiClient.Servers() {
		if f.leafCache.NeedsRefresh(srv.Name) {
			f.logger.Debug("fetcher: refreshing leaf cache", "server", srv.Name)
			if err := f.leafCache.Refresh(ctx, srv.Name, srv.Client); err != nil {
				f.logger.Warn("fetcher: leaf cache refresh failed", "server", srv.Name, "error", err)
			} else {
				refreshed = true
			}
		}
	}
	if refreshed && f.leafsRefreshedFn != nil {
		f.leafsRefreshedFn()
	}

	available := f.availableServers()
	if len(available) == 0 {
		f.logger.Debug("fetcher: no available servers")
		return round, nil
	}
	f.logger.Debug("fetcher: available servers", "count", len(available), "servers", serverNames(available))

	// TB-32: are we fetching only because a full-by-hours buffer is starving an
	// idle slot? Then restrict the round to leafs that could actually fill it.
	backfill := f.starvedBackfillFn != nil && f.starvedBackfillFn()
	if backfill {
		f.logger.Debug("fetcher: starved-backfill round — only leafs admissible to the idle slot will be requested")
	}

	// Try heads in deficit order, skipping any still waiting out their
	// server-directed retry delay. A head reached and left without work
	// (every leaf skipped or answered empty) is spent: its share of the
	// buffer's deficit passes to the heads still in play this round. A head
	// only waiting out its delay stays in play.
	tried := make(map[string]bool)
	spent := make(map[string]bool)
	for len(tried) < len(available) {
		head := f.selector.SelectHead(filterOut(available, tried))
		if head == nil {
			f.logger.Debug("fetcher: no more heads to try")
			break
		}
		tried[head.Name] = true

		// Obey the head's server-directed retry delay.
		if f.now().Before(head.NextContactAt) {
			f.logger.Debug("fetcher: head waiting out retry delay", "server", head.Name, "next_contact_at", head.NextContactAt)
			continue
		}
		// A head holding this machine at its in-flight cap has nothing for it until
		// one of its copies is done: its share of the deficit passes on.
		if f.capWaiting(head) {
			f.logger.Debug("fetcher: head is holding this machine at its in-flight cap; waiting for a copy to finish", "server", head.Name,
				"held", f.heldFromHead(head.Name), "stated_cap", head.statedCap)
			spent[head.Name] = true
			continue
		}
		headShare := f.selector.HeadShare(head.Name, filterOut(available, spent))
		spent[head.Name] = true

		// TB-59: if this machine's runtimes changed since this head last heard
		// them (a container engine detected after start), re-register before
		// asking — the head's dispatch gate only admits leafs whose runtime we
		// advertised, and a refused request would look like an empty head.
		if f.readvertiseFn != nil {
			f.readvertiseFn(ctx, head)
		}

		enabled := f.enabledLeafsFunc(head.Name)
		if len(enabled) == 0 {
			// No cached/enabled leafs for this head (e.g. a head that doesn't
			// surface GetHeadInfo). Fall back to a single any-leaf request through
			// the SAME batched path: the head picks any matching leaf for us,
			// honoring the volunteer's config-level leaf filters.
			var leafIDs, blockedIDs []string
			if f.leafPrefsFunc != nil {
				leafIDs, blockedIDs = f.leafPrefsFunc()
			}
			// Merge the per-server leaf_preferences blocklist so an any-leaf request
			// can't be served a leaf the user disabled for this head (the bug where a
			// per-server BLOCKLIST was respected in steady state but ignored here).
			if f.serverBlockedLeafIDsFunc != nil {
				blockedIDs = mergeUnique(blockedIDs, f.serverBlockedLeafIDsFunc(head.Name))
			}
			// TB-24: the any-leaf request can't be gated on a specific leaf's
			// need, so gate it on the synthetic descriptor (unknown-need
			// fallback, conservative container assumption).
			if f.leafDiskGateFn != nil {
				if ok, reason := f.leafDiskGateFn(anyLeafInfo); !ok {
					f.logger.Debug("fetcher: skipping disk-gated any-leaf request", "server", head.Name, "reason", reason)
					continue
				}
			}
			f.logger.Debug("fetcher: no cached leafs, requesting any-leaf", "server", head.Name, "leaf_ids", leafIDs, "blocked_ids", blockedIDs)
			round.requested++
			ans := f.ask(ctx, head, anyLeafInfo, leafIDs, blockedIDs, headShare)
			if ans.pushed > 0 {
				round.pushed = ans.pushed
				return round, nil
			}
			if ans.explained {
				round.explained++
			}
			round.noteHeadAnswers(head.Name, true, ans.explained, []string{""})
			continue
		}
		f.logger.Debug("fetcher: trying server", "server", head.Name, "enabled_leafs", len(enabled), "leaf_slugs", leafSlugs(enabled))

		// Every pre-request skip runs before the first request, so the leaves
		// left are the ones this machine can ask this head for right now: the
		// leaves a weight's share is taken among.
		orderedLeafs := f.selector.SelectLeafByDeficitOrder(head.Name, enabled)
		requestable := make([]CachedLeafInfo, 0, len(orderedLeafs))
		for _, leaf := range orderedLeafs {
			// TB-49: a leaf whose runtime this machine never advertised to this
			// head — not registered here, or the volunteer has not trusted the
			// head to run it — is skipped BEFORE RequestWorkUnit. The head refuses
			// such a request every time (its dispatch gate matches the leaf's
			// runtime against what we advertised), so the RPC was one wasted call
			// per leaf per round on every such host, and each refusal fired the
			// head's capability-mismatch WARN — the tell for REAL
			// misconfiguration, buried under healthy hosts asking for the one
			// leaf they could never run.
			if rt, missing, untrusted := leafRuntimeVerdict(leaf, f.registry, head.Config); missing || untrusted {
				f.logger.Debug("fetcher: skipping leaf whose runtime this machine does not offer this head",
					"server", head.Name, "leaf_slug", leaf.Slug, "runtime", rt, "registered", !missing, "trusted", !untrusted)
				continue
			}

			// ESCALATION (#15 fix 4): if this leaf needs a runtime we've paused
			// after repeated abandons, skip it BEFORE issuing RequestWorkUnit.
			// This pre-request skip is the load-bearing stop for the
			// grab->abandon churn and the head-side reassignment burn.
			if reqRt := requiredRuntimeForLeaf(leaf); reqRt != "" && f.runtimePaused(reqRt) {
				f.logger.Debug("fetcher: skipping leaf for paused runtime", "server", head.Name, "leaf_slug", leaf.Slug, "runtime", reqRt)
				continue
			}

			// TB-10: this leaf's units run on this machine and fail — every time.
			// The runtime breaker above cannot catch that (the runtime is present
			// and Prepare succeeds), so without this skip the client fetched,
			// failed and abandoned the same leaf several times a second for as
			// long as the artifact stayed broken. Skip BEFORE issuing
			// RequestWorkUnit, so the head is spared the churn too.
			if f.leafFailurePausedFn != nil && f.leafFailurePausedFn(leaf.ID) {
				f.logger.Debug("fetcher: skipping leaf paused after repeated local failures", "server", head.Name, "leaf_slug", leaf.Slug, "leaf_id", leaf.ID)
				continue
			}

			// TB-30: a leaf that requires a GPU this machine does not offer is
			// skipped BEFORE the disk gate — the head would refuse it whatever
			// the disk verdict, so the RPC is pointless and a disk-remedy log
			// line for it would invite an allowance raise that changes nothing.
			if f.leafNeedsAbsentGPUFn != nil && f.leafNeedsAbsentGPUFn(leaf) {
				f.logger.Debug("fetcher: skipping leaf that requires a GPU this machine does not offer", "server", head.Name, "leaf_slug", leaf.Slug)
				continue
			}

			// TB-48: a leaf whose resource class is already at its own buffer
			// target (GPU units on a host with fewer GPUs than slots) is skipped
			// BEFORE the disk gate and the request — its arrivals would be
			// refused on the spot by bufferAccepts, so the RPC is pure churn.
			if f.leafClassBufferFullFn != nil {
				if full, reason := f.leafClassBufferFullFn(leaf); full {
					round.classFull++
					f.logger.Debug("fetcher: skipping leaf whose class buffer is at target", "server", head.Name, "leaf_slug", leaf.Slug, "reason", reason)
					continue
				}
			}

			// A leaf whose units cannot finish before their deadline on this
			// machine is not asked for; the daemon's notice names it and what
			// would help (deadline_skip.go).
			if !leaf.HasPinnedAlternatives && f.leafDeadlineGateFn != nil {
				if ok, reason := f.leafDeadlineGateFn(leaf); !ok {
					f.logger.Debug("fetcher: skipping leaf this machine cannot finish before its deadline", "server", head.Name, "leaf_slug", leaf.Slug, "reason", reason)
					continue
				}
			}

			// TB-24: skip a leaf whose disk gate refuses — free space does not
			// cover ITS declared need right now — so its units are never
			// requested only to die mid-pull, while affordable leafs keep
			// fetching. This skip is the enforcement only: shouldFetch's sweep
			// owns the leaf's WARN and disk_gate_blocked notice (raised once
			// when its gate flips to refusing, ended when it passes again —
			// TB-70) and the all-leafs-gated WARN, so this line is the Debug
			// trail of every round the skip actually ran.
			if f.leafDiskGateFn != nil {
				if ok, reason := f.leafDiskGateFn(leaf); !ok {
					f.logger.Debug("fetcher: skipping disk-gated leaf", "server", head.Name, "leaf_slug", leaf.Slug, "reason", reason)
					continue
				}
			}

			// TB-32: in a starved-backfill round, skip a leaf whose declared
			// spec could not be admitted to the idle slot right now — its units
			// are exactly what saturated the buffer, and requesting more cannot
			// end the starvation. The request goes to a leaf that can.
			if backfill && f.leafFitGateFn != nil {
				if ok, reason := f.leafFitGateFn(leaf); !ok {
					f.logger.Debug("fetcher: skipping leaf that cannot fill the idle slot", "server", head.Name, "leaf_slug", leaf.Slug, "reason", reason)
					continue
				}
			}

			requestable = append(requestable, leaf)
		}

		asked, explained := false, false
		var silentLeafs []string
		for i, leaf := range requestable {
			// Ask for the leaf's own share of the deficit, not the whole buffer,
			// so a head's leaves fill it interleaved. The leaves ahead of this
			// one were asked this round and had nothing, so their shares pass
			// to the ones still in play: the last one is asked for the head's.
			share := headShare * f.selector.LeafShare(head.Name, leaf, requestable[i:])
			round.requested++
			asked = true
			ans := f.ask(ctx, head, leaf, []string{leaf.ID}, nil, share)
			if ans.pushed > 0 {
				round.pushed = ans.pushed
				return round, nil
			}
			if ans.explained {
				round.explained++
				explained = true
			} else {
				silentLeafs = append(silentLeafs, leafNoticeLabel(leaf))
			}
			if ans.stop {
				// Transport error or rate-limit on this head, or it is holding this
				// machine at its in-flight cap: stop trying its leafs.
				break
			}
			// No work / all-abandoned for this leaf: try the next leaf.
		}
		round.noteHeadAnswers(head.Name, asked, explained, silentLeafs)
	}

	f.logger.Debug("fetcher: exhausted all eligible servers and leafs, no work buffered")
	return round, nil
}

// anyLeafInfo is the placeholder leaf descriptor used for the no-cached-leafs
// any-leaf request path. The units it brings are booked to the leaves the
// head says they belong to.
var anyLeafInfo = CachedLeafInfo{ID: "", Slug: "any"}

// mergeUnique returns a∪b preserving order and dropping duplicates and empties.
func mergeUnique(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(append([]string{}, a...), b...) {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// requestAndBuffer is ask for callers that need only the units buffered and
// whether to stop trying this head's leafs.
func (f *Fetcher) requestAndBuffer(ctx context.Context, head *ServerConnection, leaf CachedLeafInfo, leafIDs, blockedIDs []string, share float64) (pushed int, stop bool) {
	ans := f.ask(ctx, head, leaf, leafIDs, blockedIDs, share)
	return ans.pushed, ans.stop
}

// askResult is what one RequestWorkUnit came to: the units buffered, whether
// the caller should stop trying further leafs on this head (a transport error,
// a rate-limit, or a head holding this machine at its in-flight cap), and
// whether an empty reply named its reason.
type askResult struct {
	pushed    int
	stop      bool
	explained bool
}

// ask issues one RequestWorkUnit to head for the given leaf filter, stamps the
// server-directed retry delay, and buffers every assignment in the reply, or
// handles the reason an empty reply gives. share is the part of the buffer's
// hours deficit the weights give this head and leaf (1 = all of it).
func (f *Fetcher) ask(ctx context.Context, head *ServerConnection, leaf CachedLeafInfo, leafIDs, blockedIDs []string, share float64) askResult {
	// Size the batch request from this head's and leaf's share of the remaining
	// hours deficit. The per-unit seconds estimate comes from the leaf-level,
	// benchmark-independent estimate (#29) so short-unit leafs fill
	// work_buffer_hours on the FIRST request rather than idling at the flat
	// ceiling. The hours-deficit math in batchSizeFn binds; maxBatchPerRequest is
	// only a safety ceiling.
	var estSec float64
	if f.leafEstSecondsFn != nil {
		estSec = f.leafEstSecondsFn(leaf)
	}
	maxAssignments := int32(1)
	if f.batchSizeFn != nil && !leaf.HasPinnedAlternatives {
		maxAssignments = f.batchSizeFn(leaf, estSec, share)
	}
	// TB-34 batch feedback: after a round whose tail this buffer returned, cap the
	// ask at what that round actually kept + 1 until a round is kept in full — the
	// direct bound that holds even while the estimates are still wrong.
	if limit, ok := f.batchCap[batchCapKey(head.Name, leaf.ID)]; ok && maxAssignments > limit {
		maxAssignments = limit
	}
	// Every limit that can refuse a unit bounds the ask, not only the hours: the room
	// left in the queue (a unit arriving to a full one can only go back), and the room
	// left under the in-flight cap this head stated on its last reply (it would hand out
	// no more). Neither is ever zero here: the loop asks nothing while the queue is full,
	// and passes over a head this machine holds its cap of (capWaiting).
	if room := int32(f.queue.Room()); room > 0 && maxAssignments > room {
		maxAssignments = room
	}
	if room, known := f.headRoom(head); known && room > 0 && maxAssignments > int32(room) {
		maxAssignments = int32(room)
	}

	// Report the work units this volunteer currently holds so the head can release
	// any reservations it no longer holds (e.g. dropped across a restart). The set
	// spans buffer + running slots across all heads; ids are globally unique, so a
	// head only ever matches its own units — over-reporting is safe, under-reporting
	// is what must be avoided.
	var heldIDs []string
	if f.heldWorkUnitIDsFn != nil {
		heldIDs = f.heldWorkUnitIDsFn()
	}

	f.logger.Debug("fetcher: requesting work unit", "server", head.Name, "leaf_id", leaf.ID, "leaf_slug", leaf.Slug, "max_assignments", maxAssignments, "share", share, "held", len(heldIDs))
	f.selector.NoteAsked(head.Name, leafKey(leaf))
	resp, err := head.Client.RequestWorkUnit(ctx, &lettucev1.RequestWorkUnitRequest{
		VolunteerId:             head.VolunteerID,
		PublicKey:               f.pubKey,
		HostId:                  head.HostID,
		LeafIds:                 leafIDs,
		BlockedLeafIds:          blockedIDs,
		MaxAssignments:          maxAssignments,
		CurrentAvailable:        f.currentHardware(),
		HeldWorkUnitIds:         heldIDs,
		SupportsSharedArtifacts: true,
	})
	if err != nil {
		st, ok := status.FromError(err)
		if client.IsMessageTooLargeError(err) {
			// The reply was too large to pass, not the head shedding load, though
			// gRPC reports both as ResourceExhausted: the batch's inline inputs
			// together are over the most one message may carry. Asking for fewer
			// units next time is what can change the answer; the units the head
			// reserved for this reply are released by its held-copy reconcile.
			// The local backoff still applies, so a reply that cannot shrink (one
			// unit alone over the limit) is not asked for again at once.
			f.noteReplyTooLarge(head, leaf, maxAssignments, err)
			return askResult{stop: true}
		}
		if ok && st.Code() == codes.ResourceExhausted {
			// RATE LIMITED: the head is shedding load. ResourceExhausted carries NO
			// server-directed value (blocker #2 resolution), so we apply a fixed
			// jittered LOCAL backoff to this head's NextContactAt. Logged at Info
			// (not Warn) since it is normal flow control.
			f.applyResourceExhaustedBackoff(head, leaf.Slug, err)
			return askResult{stop: true}
		}
		if ok && st.Code() == codes.NotFound {
			// DEFENSIVE: the no-work NotFound sentinel was removed from the protocol
			// (no-work is now an OK reply with empty assignments). A current head
			// never returns NotFound here, but if one does we treat it as no-work —
			// the head is healthy and just empty — rather than a transport fault, so
			// it stays available and is not parked in reconnect backoff.
			f.logger.Debug("fetcher: head returned NotFound (treated as no-work)", "server", head.Name, "leaf_slug", leaf.Slug)
			head.Available = true
			head.Backoff = 0
			return askResult{}
		}
		// HOST-UNKNOWN self-heal (BG-25): a non-empty host id this head no longer
		// recognizes (a head reset, a mint-time eviction, or an operator revocation).
		// Checked BEFORE IsVolunteerTooOldError — the refusal text also carries the word
		// "outdated" (so PRE-issuance builds classify it as too-old and print the update
		// hint), so this ordering is load-bearing (design audit F-G): an issuance-aware
		// build MUST re-register here instead of degrading to the no-work update path.
		// One re-register attempt per refusal, then the normal reconnect backoff.
		if client.IsHostUnknownError(err) {
			f.logger.Warn("fetcher: head refused our host id (unknown or revoked); discarding it and re-registering",
				"server", head.Name, "leaf_slug", leaf.Slug, "error", err)
			if f.reRegisterFn != nil {
				newID, rerr := f.reRegisterFn(ctx, head)
				if rerr == nil {
					// Re-registered: adopt the fresh id (possibly empty = host-less) and
					// keep the head available so the next loop tick retries it with the
					// new id — no backoff growth. Stop trying this head's other leafs
					// this cycle.
					head.HostID = newID
					f.logger.Info("fetcher: re-registered after host-unknown refusal",
						"server", head.Name, "host_id_issued", newID != "")
					return askResult{stop: true}
				}
				f.logger.Warn("fetcher: re-register after host-unknown refusal failed; backing off",
					"server", head.Name, "error", rerr)
			}
			// No self-heal hook, or the re-register failed: fall through to the reconnect
			// backoff and try again later.
			head.Available = false
			head.LastError = f.now()
			if head.Backoff == 0 {
				head.Backoff = f.backoff
			} else {
				head.Backoff = time.Duration(float64(head.Backoff) * 2)
				if head.Backoff > f.maxBackoff {
					head.Backoff = f.maxBackoff
				}
			}
			return askResult{stop: true}
		}
		// "Volunteer too old": the head's version-coupling rejection. Surface a
		// distinct, actionable WARN rather than burying it in the generic transport
		// error, so the (fleet-wide) "update your build" fix is obvious at a glance.
		if client.IsVolunteerTooOldError(err) {
			f.logger.Warn("fetcher: this volunteer build is too old for the head; run 'lettuce-volunteer update'",
				"server", head.Name, "leaf_slug", leaf.Slug, "error", err, "code", st.Code())
			f.headStatus.MarkUpdateRequired(head.Config.GRPCAddress)
			f.notices.Notify(NoticeWarn, "update_required",
				fmt.Sprintf("Head %q rejected this volunteer build as too old; it will not serve work until the volunteer is updated. Run 'lettuce-volunteer update'. (%s)", head.Name, st.Message()),
				head.Name, "")
		} else {
			// Connection error (Unavailable/Internal/etc.): no delay to obey, so fall
			// back to the per-head exponential reconnect backoff.
			f.logger.Warn("fetcher: gRPC error requesting work", "server", head.Name, "leaf_slug", leaf.Slug, "error", err, "code", st.Code())
		}
		head.Available = false
		head.LastError = f.now()
		if head.Backoff == 0 {
			head.Backoff = f.backoff
		} else {
			head.Backoff = time.Duration(float64(head.Backoff) * 2)
			if head.Backoff > f.maxBackoff {
				head.Backoff = f.maxBackoff
			}
		}
		return askResult{stop: true}
	}

	// Success: obey the server-directed retry delay on EVERY reply, including the
	// no-work path. A head that answered is not rejecting this build, so any
	// update-required flag it earned is cleared, and the notice that flag
	// raised is resolved.
	head.Available = true
	head.Backoff = 0
	f.headStatus.MarkContactOK(head.Config.GRPCAddress)
	f.notices.Resolve("update_required", head.Name, "")
	f.applyServerRetryDelay(head, resp.RetryAfterSeconds)
	f.noteStatedCap(head, resp)

	// No-work is an OK response carrying an empty assignments list (the
	// codes.NotFound sentinel was removed from the protocol).
	if len(resp.Assignments) == 0 {
		f.logger.Debug("fetcher: no work for leaf (empty assignments)", "server", head.Name, "leaf_slug", leaf.Slug,
			"retry_after_s", resp.RetryAfterSeconds, "reason", resp.GetNoWorkReason().String())
		explained := f.noteNoWorkReason(head, leaf, resp)
		// A head holding this machine at its in-flight cap refuses every leaf alike:
		// asking it for the next one only repeats the answer.
		capped := resp.GetNoWorkReason() == lettucev1.NoWorkReason_NO_WORK_REASON_INFLIGHT_CAP
		return askResult{stop: capped, explained: explained}
	}

	// Prepare and buffer every assignment in the batch.
	kept, returned := f.bufferBatch(ctx, head, leaf, resp.Assignments)
	f.noteBatchOutcome(head.Name, leaf.ID, kept, returned)
	if kept > 0 {
		f.noteHeadServed(head, leaf)
	}
	return askResult{pushed: kept}
}

// batchCapKey keys the per-head-per-leaf batch cap (see batchCap).
func batchCapKey(headName, leafID string) string {
	return headName + "|" + leafID
}

// noteBatchOutcome updates the TB-34 batch-feedback cap after a non-empty batch:
// a returned tail caps the next ask at kept+1; a fully-kept batch clears the cap
// (the deficit/estimate math takes over again, now fed by the arrival estimates).
func (f *Fetcher) noteBatchOutcome(headName, leafID string, kept, returned int) {
	key := batchCapKey(headName, leafID)
	if returned > 0 {
		limit := int32(kept + 1)
		if limit < 1 {
			limit = 1
		}
		f.batchCap[key] = limit
		f.logger.Debug("fetcher: batch tail returned; capping next ask",
			"server", headName, "leaf_id", leafID, "kept", kept, "returned", returned, "next_cap", limit)
		return
	}
	delete(f.batchCap, key)
}

// queueFullReason is the give-back reason for a unit the work buffer's queue had
// no room for.
const queueFullReason = "work buffer full (its queue is at its depth)"

// bufferBatch prepares each assignment in a batch and pushes it into the client
// work buffer, recording the assignment with the selector once per buffered
// unit. Unusable units (bad ID, no runtime, prepare failure) are abandoned back
// to the head. Every unit ends buffered or given back; only a duplicate of one
// already held is skipped. Returns the count actually buffered AND the count
// returned as un-run buffer give-backs (the bufferAccepts refusals and every
// unit the queue had no room for), so requestAndBuffer can shrink the next ask
// after a returned tail (TB-34).
func (f *Fetcher) bufferBatch(ctx context.Context, head *ServerConnection, leaf CachedLeafInfo, assignments []*lettucev1.WorkUnitAssignment) (pushed, returned int) {
	// Dedup against what this volunteer already holds (prefetch buffer + active slots)
	// and against earlier units in this same batch. A head should never hand a unit a
	// volunteer already holds, but if one slips through (e.g. a re-stage that raced the
	// volunteer's held-set report), running the duplicate is pure waste — its result is
	// rejected as a duplicate from the same volunteer. Skip it WITHOUT abandoning: an
	// abandon is keyed on (unit, volunteer) and would close the legitimate copy we
	// already hold; the redundant reservation instead lapses and the head reclaims it.
	held := make(map[string]struct{})
	if f.heldWorkUnitIDsFn != nil {
		for _, id := range f.heldWorkUnitIDsFn() {
			held[id] = struct{}{}
		}
	}
	// engineDown names a runtime whose engine stopped answering during THIS
	// batch (TB-80): the rest of the batch is returned un-run without another
	// Prepare, and without the runtime lookup that would now fail — the
	// outage took the runtime out of the registry — and bill the abandon.
	engineDown := make(map[string]bool)
	for _, asg := range assignments {
		wu := runtime.WorkUnitFromProto(asg)
		// Stamp the dispatching head (display name) on the unit: the artifact
		// netguard opt-in (runtime/artifact_exemption.go) is scoped per head, and
		// this is where units and heads meet.
		wu.SourceHead = head.Name
		f.logger.Info("fetcher: received work unit", "work_unit_id", wu.ID, "leaf_id", wu.LeafID, "leaf_slug", leaf.Slug, "runtime", wu.Runtime)

		// SECURITY (H2): the head supplies the work unit ID, which becomes the
		// trailing component of on-disk paths (and container bind-mount sources).
		// Reject anything that is not a canonical UUID before it reaches a runtime.
		if idErr := runtime.ValidateWorkUnitID(wu.ID); idErr != nil {
			f.logger.Warn("fetcher: rejecting work unit with invalid ID", "work_unit_id", wu.ID, "leaf_slug", leaf.Slug, "error", idErr)
			f.abandonWorkUnit(ctx, head, wu, idErr.Error())
			continue
		}

		// TB-34: let the batch-size estimate learn from what actually arrived —
		// including a unit the buffer is about to return, which is exactly the
		// evidence the leaf-level figure was wrong.
		if f.noteArrivalEstFn != nil {
			f.noteArrivalEstFn(wu.LeafID, wu.RscFpopsEst)
		}
		if f.noteArrivalDeadlineFn != nil {
			f.noteArrivalDeadlineFn(wu.LeafID, wu.DeadlineSeconds)
		}

		// Skip a unit already held (buffered, running, or seen earlier in this batch).
		if _, dup := held[wu.ID]; dup {
			f.logger.Debug("fetcher: skipping duplicate work unit already held", "work_unit_id", wu.ID, "leaf_slug", leaf.Slug)
			continue
		}
		held[wu.ID] = struct{}{}

		// TB-32: don't buffer past the hours target unless this unit can start
		// in a starving idle slot right now. A batch sized from a bad estimate
		// used to overshoot the target several times over; the excess sat until
		// the deadline drop while the head believed it was being computed.
		// Returning it here (before any Prepare cost) re-dispatches it in
		// seconds instead of hours. Flagged as an un-run give-back so the head
		// closes the copy RETURNED (budget-neutral, TB-35), and counted so the
		// next ask for this leaf shrinks (TB-34's batch feedback).
		if f.bufferAcceptsFn != nil {
			if ok, reason := f.bufferAcceptsFn(wu); !ok {
				f.logger.Info("fetcher: returning batch unit the buffer cannot use", "work_unit_id", wu.ID, "leaf_slug", leaf.Slug, "reason", reason)
				f.giveBackWorkUnit(ctx, head, wu, reason)
				returned++
				continue
			}
		}

		// The queue's depth is a limit too, and a unit it has no room for goes
		// back the same way, before any Prepare cost. Every unit a head hands out
		// ends buffered or given back: one that is neither is missing from the
		// held set the next request reports, and the head holds it against this
		// machine's cap until its reclaim notices, then re-offers it too soon.
		if f.queue.IsFull() {
			f.logger.Info("fetcher: returning batch unit; the work buffer's queue is full", "work_unit_id", wu.ID, "leaf_slug", leaf.Slug)
			f.giveBackWorkUnit(ctx, head, wu, queueFullReason)
			returned++
			continue
		}

		if engineDown[runtimeKeyForWU(wu)] {
			f.logger.Info("fetcher: returning batch unit un-run; its container engine stopped answering earlier in this batch", "work_unit_id", wu.ID, "leaf_slug", leaf.Slug)
			f.giveBackWorkUnit(ctx, head, wu, "container engine unreachable")
			continue
		}

		if leaf.HasPinnedAlternatives && f.runtimePaused(runtimeKeyForWU(wu)) {
			f.giveBackWorkUnit(ctx, head, wu, "runtime temporarily paused")
			continue
		}
		rt, selErr := f.registry.SelectRuntime(wu)
		if selErr != nil {
			if native, ok := f.registry.GetRuntime(runtime.RuntimeNative).(*runtime.NativeRuntime); ok && runtimeKeyForWU(wu) == runtime.RuntimeNative && !native.CanHandle(&wu.ExecutionSpec) {
				// No executable for this platform says nothing about runtime health.
				f.giveBackWorkUnit(ctx, head, wu, selErr.Error())
				continue
			}
			f.logger.Warn("fetcher: no runtime for work unit", "work_unit_id", wu.ID, "runtime", wu.Runtime, "error", selErr)
			// ESCALATION (#15 fix 4): capability category A — no registered or
			// capable runtime for this unit's required runtime.
			f.recordRuntimeAbandon(runtimeKeyForWU(wu), selErr)
			f.abandonWorkUnit(ctx, head, wu, selErr.Error())
			continue
		}

		// Per-head runtime trust (execute-side backstop): even if this machine CAN run the
		// selected runtime, only run it for a head the volunteer trusted for that runtime
		// kind at attach — WASM is always trusted. An honest head never dispatches an
		// untrusted runtime (we don't advertise it to that head; see advertisedForServer),
		// so this only fires for a malicious/compromised head. Abandon WITHOUT tripping the
		// per-runtime circuit breaker, which is global and would otherwise wrongly pause the
		// runtime for OTHER attached heads that do trust it.
		if !head.Config.TrustsRuntime(rt.Name()) {
			f.logger.Warn("fetcher: head not trusted for this runtime; abandoning unit",
				"work_unit_id", wu.ID, "runtime", rt.Name(), "head", head.Name)
			f.abandonWorkUnit(ctx, head, wu, "runtime not trusted for this head")
			continue
		}
		f.logger.Debug("fetcher: selected runtime", "work_unit_id", wu.ID, "runtime_type", fmt.Sprintf("%T", rt))

		// An earlier pin can use a different image and shared files. Apply
		// the disk gate to those bytes before work directories or pulls.
		if leaf.HasPinnedAlternatives && f.leafDiskGateFn != nil {
			if ok, reason := f.leafDiskGateFn(leaf.assignmentShape(wu)); !ok {
				f.giveBackWorkUnit(ctx, head, wu, reason)
				returned++
				continue
			}
		}

		f.logger.Debug("fetcher: preparing work unit", "work_unit_id", wu.ID)
		// A buffered (reserved) unit is leased purely via its reservation window
		// (reserved_until), not a per-task heartbeat, so a long image pull no longer
		// needs a keep-alive to look alive. Prepare directly.
		prep, prepErr := rt.Prepare(ctx, wu)
		if prepErr != nil {
			if errors.Is(prepErr, runtime.ErrArtifactSpace) {
				f.giveBackWorkUnit(ctx, head, wu, prepErr.Error())
				continue
			}
			if runtime.IsEngineUnreachable(prepErr) {
				// The container engine did not answer the ping: an OUTAGE of the
				// runtime, not a failure of this unit or this leaf. The unit was
				// never started here, so it goes back un-run — budget-neutral,
				// no bench (TB-35) — and the runtime is taken out of service at
				// once and re-probed with a ping until the engine answers (TB-80).
				// Before this every unit of every batch was a billed abandon and
				// three of them raised "prepare failed 3 times".
				name := strings.ToLower(rt.Name())
				f.logger.Warn("fetcher: container engine unreachable at prepare; returning the batch un-run and pausing container work until the engine answers",
					"work_unit_id", wu.ID, "leaf_slug", leaf.Slug, "runtime", name, "error", prepErr)
				f.giveBackWorkUnit(ctx, head, wu, prepErr.Error())
				engineDown[name] = true
				if f.engineUnreachableFn != nil {
					f.engineUnreachableFn(rt, prepErr)
				}
				continue
			}
			f.logger.Warn("fetcher: prepare FAILED", "work_unit_id", wu.ID, "leaf_slug", leaf.Slug, "runtime", wu.Runtime, "error", prepErr)
			// ESCALATION (#15 fix 4): capability category B — Prepare failed for
			// this runtime (image pull / binary download / setup).
			f.recordRuntimeAbandon(strings.ToLower(rt.Name()), prepErr)
			f.abandonWorkUnit(ctx, head, wu, prepErr.Error())
			continue
		}
		f.logger.Info("fetcher: prepare succeeded", "work_unit_id", wu.ID, "work_dir", prep.WorkDir)

		// ESCALATION (#15 fix 4): a successful Prepare clears the runtime's
		// abandon streak (and any pause).
		f.resetRuntimeAbandon(strings.ToLower(rt.Name()))

		item := &PreFetchItem{
			WU:        wu,
			WUResp:    asg,
			Prep:      prep,
			Runtime:   rt,
			Conn:      head,
			FetchedAt: f.now(),
		}
		if err := f.queue.Push(item); err != nil {
			// The queue filled while this unit was prepared (a restarted task goes
			// back in ahead of everything, whatever the depth). Return the un-run
			// unit to the head (a give-back: budget-neutral), clean up, and
			// carry on: every later unit of the batch meets the full queue above and
			// goes back too, rather than being dropped.
			f.logger.Warn("fetcher: queue push failed (full between check and push)", "error", err)
			f.giveBackWorkUnit(ctx, head, wu, queueFullReason)
			returned++
			if rt != nil && prep != nil {
				rt.Cleanup(prep)
			}
			continue
		}

		f.logger.Debug("fetcher: buffered work unit", "work_unit_id", wu.ID, "leaf_id", wu.LeafID)

		// Book the buffered unit against the weights at its expected length and
		// the fewest cores it will be granted (core-seconds), to
		// the leaf the request named (the head's own leaf for an any-leaf
		// request). Nothing returned or abandoned above is booked.
		booked := leafKey(leaf)
		if leaf.ID == "" && wu.LeafID != "" {
			booked = wu.LeafID
		}
		var estSec float64
		if f.unitEstSecondsFn != nil {
			estSec = f.unitEstSecondsFn(wu.LeafID, wu.RscFpopsEst)
		}
		if estSec <= 0 && f.leafEstSecondsFn != nil {
			estSec = f.leafEstSecondsFn(leaf)
		}
		cores := 1
		if f.unitCoresFn != nil {
			cores = f.unitCoresFn(wu)
		}
		f.selector.RecordAssignment(head.Name, booked, wu.ID, estSec, cores)
		pushed++
	}
	return pushed, returned
}

// abandonWorkUnit tells the server to release a work unit the volunteer can't execute.
// It detaches from the caller's context so abandonment still reaches the head even
// when the caller's context was cancelled (e.g. mid-shutdown). See item 4.
func (f *Fetcher) abandonWorkUnit(ctx context.Context, conn *ServerConnection, wu *runtime.WorkUnit, reason string) {
	f.abandon(ctx, conn, wu, reason, false)
}

// giveBackWorkUnit returns an un-run unit the buffer cannot use (the TB-32
// arrival-time give-back), flagged unrun_giveback so the head closes the copy
// RETURNED — budget-neutral (TB-35) — instead of ABANDONED. Only for units this
// volunteer never started; the head verifies that before honoring the flag.
func (f *Fetcher) giveBackWorkUnit(ctx context.Context, conn *ServerConnection, wu *runtime.WorkUnit, reason string) {
	f.abandon(ctx, conn, wu, reason, true)
}

func (f *Fetcher) abandon(ctx context.Context, conn *ServerConnection, wu *runtime.WorkUnit, reason string, unrunGiveback bool) {
	abCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	resp, err := conn.Client.AbandonWorkUnit(abCtx, &lettucev1.AbandonWorkUnitRequest{
		WorkUnitId:    wu.ID,
		VolunteerId:   conn.VolunteerID,
		PublicKey:     f.pubKey,
		Reason:        reason,
		UnrunGiveback: unrunGiveback,
	})
	if err != nil {
		f.logger.Warn("fetcher: abandon work unit failed", "work_unit_id", wu.ID, "error", err)
		return
	}
	f.logger.Info("fetcher: abandoned work unit", "work_unit_id", wu.ID, "requeued", resp.Requeued)
}

// The PREPARING-heartbeat helpers (prepareWithHeartbeat / runPrepareHeartbeat) are
// removed: per-task heartbeats no longer exist. A buffered unit is leased via its
// reservation window (reserved_until) and reclaimed by the head's lapsed-reservation
// sweep if never run-started, so rt.Prepare runs without a keep-alive heartbeat.

// availableServers returns servers not in backoff.
func (f *Fetcher) availableServers() []*ServerConnection {
	var available []*ServerConnection
	for _, srv := range f.multiClient.Servers() {
		if srv.Available || time.Since(srv.LastError) >= srv.Backoff {
			available = append(available, srv)
		} else {
			f.logger.Debug("fetcher: server in backoff", "server", srv.Name, "backoff", srv.Backoff, "last_error", srv.LastError)
		}
	}
	return available
}

// applyServerRetryDelay obeys the head's authoritative server-directed retry
// delay: it stamps head.NextContactAt so the fetcher will not contact this head
// again until at least retryAfterSeconds have elapsed. The head already applied
// its own jitter, so the volunteer obeys the value verbatim. A zero/negative
// value means "no enforced delay" (contact again as soon as other gates allow).
func (f *Fetcher) applyServerRetryDelay(head *ServerConnection, retryAfterSeconds int32) {
	if retryAfterSeconds <= 0 {
		head.NextContactAt = time.Time{}
		return
	}
	head.NextContactAt = f.now().Add(time.Duration(retryAfterSeconds) * time.Second)
	f.logger.Debug("fetcher: obeying server-directed retry delay",
		"server", head.Name, "retry_after_s", retryAfterSeconds, "next_contact_at", head.NextContactAt)
}

// currentHardware returns the hardware advertisement to send with a poll: the
// daemon's live one when wired, else the copy taken at construction.
func (f *Fetcher) currentHardware() *lettucev1.HardwareCapabilities {
	if f.hardwareFn != nil {
		return f.hardwareFn()
	}
	return f.cachedHW
}

// applyResourceExhaustedBackoff applies a fixed, jittered LOCAL backoff to a head
// that answered codes.ResourceExhausted. Unlike the server-directed retry delay,
// ResourceExhausted carries no authoritative value (the head returned no body and
// just wants the caller gone), so the volunteer chooses the delay locally:
// rateLimitBackoff (default 30s) ±20%, capped at maxResourceExhaustedBackoff
// (900s). It is parked via NextContactAt, the same per-head gate as the
// server-directed delay, so the two mechanisms compose cleanly.
func (f *Fetcher) applyResourceExhaustedBackoff(head *ServerConnection, leafSlug string, err error) {
	backoff := withBackoffJitter(f.rateLimitBackoff)
	if backoff > maxResourceExhaustedBackoff {
		backoff = maxResourceExhaustedBackoff
	}
	head.NextContactAt = f.now().Add(backoff)
	f.logger.Info("fetcher: head shed load (ResourceExhausted), backing off locally",
		"server", head.Name, "leaf_slug", leafSlug, "error", err, "backoff", backoff)
}

// noteReplyTooLarge handles a work reply refused for its size: a WARN that says
// so (not "head shed load"), the next ask for this head and leaf capped at half
// of this one (the batch cap, which a fully kept batch clears again), and the
// same local backoff as a load-shedding answer.
func (f *Fetcher) noteReplyTooLarge(head *ServerConnection, leaf CachedLeafInfo, asked int32, err error) {
	next := asked / 2
	if next < 1 {
		next = 1
	}
	f.batchCap[batchCapKey(head.Name, leaf.ID)] = next
	backoff := withBackoffJitter(f.rateLimitBackoff)
	if backoff > maxResourceExhaustedBackoff {
		backoff = maxResourceExhaustedBackoff
	}
	head.NextContactAt = f.now().Add(backoff)
	f.logger.Warn("fetcher: the head's work reply was too large to receive; asking for fewer units next time",
		"server", head.Name, "leaf_slug", leaf.Slug, "asked", asked, "next_ask_at_most", next, "backoff", backoff, "error", err)
}

// withBackoffJitter applies +/-20% jitter to a backoff duration.
func withBackoffJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	jittered := float64(d) * (1 + (rand.Float64()*2-1)*0.2)
	if jittered < 0 {
		jittered = 0
	}
	return time.Duration(jittered)
}

// runtimeKeyForWU normalizes a work unit's runtime hint for the abandon counter,
// mirroring RuntimeRegistry.SelectRuntime (empty -> "native").
func runtimeKeyForWU(wu *runtime.WorkUnit) string {
	name := runtime.NormalizeRuntimeName(wu.Runtime)
	if name == "" {
		return runtime.RuntimeNative
	}
	return name
}

// isContainerUnit reports whether a unit runs in the container runtime —
// inside the container engine's VM on macOS and Windows, so bounded by the
// container budgets rather than the host ones (TB-85). A nil unit is not.
func isContainerUnit(wu *runtime.WorkUnit) bool {
	return wu != nil && runtimeKeyForWU(wu) == runtime.RuntimeContainer
}

// requiredRuntimeForLeaf derives the runtime a leaf needs, mirroring the
// SelectRuntime/CanHandle precedence: container if an image is set; else wasm if
// a wasm binary is present and no image; else native. Used to decide whether a
// leaf must be skipped because its runtime is paused.
func requiredRuntimeForLeaf(leaf CachedLeafInfo) string {
	if leaf.HasPinnedAlternatives {
		return "" // wait for the runtime on the pinned copy
	}
	spec := leaf.ExecutionSpec
	if spec == nil {
		return "native"
	}
	if spec.Image != "" {
		return "container"
	}
	if _, ok := spec.Binaries["wasm"]; ok {
		return "wasm"
	}
	return "native"
}

// recordRuntimeAbandon increments the consecutive-abandon counter for a
// capability-driven abandon (missing/incapable runtime, or a failed Prepare).
// When the count first reaches the threshold (and the runtime is not already
// paused) it emits exactly one loud WARN naming the runtime, the count, the last
// error and a runtime-specific remedy, then pauses the runtime.
func (f *Fetcher) recordRuntimeAbandon(name string, err error) {
	f.runtimeAbandons[name]++
	count := f.runtimeAbandons[name]
	if count != runtimeAbandonPauseThreshold {
		return
	}
	if _, already := f.pausedRuntimes[name]; already {
		return
	}
	f.pausedRuntimes[name] = f.now()
	f.logger.Warn("fetcher: runtime repeatedly failing — pausing leaf requests that need it",
		"runtime", name,
		"consecutive_abandons", count,
		"last_error", err,
		"remedy", remedyForRuntime(name),
		"cooldown", runtimeAbandonCooldown)
	f.notices.Notify(NoticeWarn, "prepare_failed",
		fmt.Sprintf("The %s runtime failed to prepare work %d times in a row (last error: %v). Requests for leafs that need it are paused for %s, then retried once. %s",
			name, count, err, runtimeAbandonCooldown, remedyForRuntime(name)),
		"", "")
}

// resetRuntimeAbandon clears the abandon counter and any pause for a runtime
// after a successful Prepare for it. When this clears an active pause it emits a
// single Info marking the recovery (the trip is logged loudly in
// recordRuntimeAbandon; without this the un-pause was silent).
func (f *Fetcher) resetRuntimeAbandon(name string) {
	delete(f.runtimeAbandons, name)
	if _, wasPaused := f.pausedRuntimes[name]; wasPaused {
		delete(f.pausedRuntimes, name)
		f.logger.Info("fetcher: runtime recovered, resuming requests", "runtime", name)
		f.notices.Resolve("prepare_failed", "", "")
	}
}

// runtimePaused reports whether the named runtime is currently paused, clearing
// the pause (and zeroing its count) if the cooldown has elapsed so it is
// re-probed once.
func (f *Fetcher) runtimePaused(name string) bool {
	pausedAt, ok := f.pausedRuntimes[name]
	if !ok {
		return false
	}
	if f.now().Sub(pausedAt) >= runtimeAbandonCooldown {
		delete(f.pausedRuntimes, name)
		delete(f.runtimeAbandons, name)
		return false
	}
	return true
}

// expirePausedRuntimes sweeps all paused runtimes and clears any whose cooldown
// has elapsed, so a runtime no longer referenced by any leaf is still re-probed.
func (f *Fetcher) expirePausedRuntimes() {
	now := f.now()
	for name, pausedAt := range f.pausedRuntimes {
		if now.Sub(pausedAt) >= runtimeAbandonCooldown {
			delete(f.pausedRuntimes, name)
			delete(f.runtimeAbandons, name)
		}
	}
}

// remedyForRuntime returns a runtime-specific operator hint for the loud WARN.
func remedyForRuntime(name string) string {
	switch name {
	case "container":
		return "install or repair the container backend (Docker/Podman) and make sure it is running"
	case "wasm":
		return "verify the wasm runtime is available and the wasm binary URL/checksum is correct"
	default:
		return "check this leaf's native binary URLs/checksums and that this host can run the work unit"
	}
}

// serverNames extracts names from server connections for logging.
func serverNames(servers []*ServerConnection) []string {
	names := make([]string, len(servers))
	for i, s := range servers {
		names[i] = s.Name
	}
	return names
}

// leafSlugs extracts slugs from cached leaf info for logging.
func leafSlugs(leafs []CachedLeafInfo) []string {
	slugs := make([]string, len(leafs))
	for i, l := range leafs {
		slugs[i] = l.Slug
	}
	return slugs
}
