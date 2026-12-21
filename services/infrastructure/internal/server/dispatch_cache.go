package server

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/apierror"
	"github.com/lettuce-compute/infrastructure/internal/assignment"
	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/reliability"
	"github.com/lettuce-compute/infrastructure/internal/standing"
	"github.com/lettuce-compute/infrastructure/internal/trust"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/volunteer"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

// --- Layer 2/3: in-process dispatch cache (per-replica, claim-on-refill) -------
//
// A background refiller bulk-fetches QUEUED, dispatch-eligible units into an
// in-memory ready pool. RequestWorkUnit selects reservations in memory, then
// resolves each unit's durable artifact pin outside the cache lock. A background
// flusher writes ordinary reservations asynchronously in batches. Related work
// requires a committed reservation before the reply can disclose a unit.
//
// It is an in-memory MIRROR of the existing Layer-1 reservation-columns model, not
// a new ASSIGNED-at-handout model: a hand-out produces a reservation (the unit
// stays state='QUEUED'), exactly as ReserveNextAssignable did, so every Layer-1
// correctness property (no double-reserve, per-volunteer inflight cap, redundancy,
// spot-check, runtime/capability eligibility, blocked leafs, the reservation lease)
// is preserved. Run-start (QUEUED->ASSIGNED + active history row) is a separate
// explicit StartWork step.
//
// HORIZONTAL SCALE-OUT (Layer 3, claim-on-refill): each replica runs its OWN cache
// against the SHARED Postgres. The refill is NOT a plain SELECT but an atomic
// ClaimDispatchableBatch UPDATE that stamps a per-head dispatch claim
// (dispatch_claimed_by = this replica's instance id, dispatch_claim_expires_at = a
// short lease) on each staged unit. A unit one replica stages is invisible to every
// other replica's refill (its claim is live and owned by another head), so two
// replicas can NEVER double-hand the same QUEUED unit. The claim is amortized at
// bulk-refill, so the selection step stays in memory. A held
// unit's claim is renewed off the hot path by the async reservation flush. When no
// head id is configured (single-replica) the cache uses the claim-free Layer-2
// refill/flush — identical behavior, no DB column writes for claims.
//
// CRASH SAFETY: the cache is an optimization over the source-of-truth Postgres.
//   - An unflushed reservation lost at crash leaves the unit plain QUEUED in PG ->
//     immediately re-dispatchable. Its dispatch claim simply EXPIRES (the crashed
//     owner stopped renewing it) and the unit becomes re-claimable by any survivor
//     on its next refill — passive expiry is the reclaim guarantee, no active sweep
//     is required for correctness (the leader-gated hygiene sweep only tidies).
//   - A flushed-as-reserved unit whose in-memory owner vanished is reclaimed by the
//     lapsed-reservation sweep (FindLapsedReservations, WP-HEAD-DEADLINE) once
//     reserved_until passes.
//   - In-memory counters are rebuilt lazily / reconciled from authoritative DB
//     counts on the reconcile tick, so crash/drift cannot cause permanent
//     over-admission or stranding.

const (
	defaultRefillTickInterval = 250 * time.Millisecond
	defaultReconcileInterval  = 30 * time.Second
	dispatchDBTimeout         = 2 * time.Second
	// defaultLeafSnapshotTTL bounds how long the cache trusts a cached leaf snapshot
	// before re-reading it on the assignment-build path. It is the propagation
	// ceiling for an artifact publish/rollback (TODO #38): a RUNNING volunteer picks
	// up a new version on its next work request within this window, with no restart.
	defaultLeafSnapshotTTL = 30 * time.Second
	// reconcileGracePeriod is the minimum age a copy must reach before the held-copy
	// reconcile may release it as no-longer-held. It protects a copy handed out moments
	// ago from being reaped before the volunteer's next request reports holding it.
	reconcileGracePeriod = 60 * time.Second
	// heldReportFreshness bounds how recent a volunteer's reported held set must be for
	// the held-copy reconcile to act on it. A volunteer that has stopped polling (stale
	// report) is not reconciled against — its copies are reclaimed by the deadline
	// instead, so a transient disconnect never wrongly drops its work.
	heldReportFreshness = 90 * time.Second
	// starveLogInterval throttles the per-machine WARN that names an in-flight-cap
	// starvation (TB-13). A starved client polls continuously, so the condition must be
	// visible without one line per request; a few minutes is short enough to catch the
	// episode and long enough not to flood.
	starveLogInterval = 5 * time.Minute
	// trustScoreTTL bounds how long the cache trusts its in-memory snapshot of subject
	// trust scores before the refill path re-reads them. The snapshot feeds only the
	// trusted-corroborator reservation in eligibleLocked, which is stale-tolerant by
	// construction (the SQL landing writes re-check the reservation against fresh scores),
	// so a modest window keeps the read off the hot path at negligible correctness cost.
	trustScoreTTL = 30 * time.Second
	// standingSnapshotTTL bounds how long the cache trusts its in-memory snapshot of the
	// non-OK account-standing population (BG-24b) before the refill path re-reads it. Like
	// trustScoreTTL it is stale-tolerant by construction: the SQL landing gates
	// (FlushReservations / ReserveCopy / FindNextAssignable) recompute standing fresh and
	// are authoritative, so a stale snapshot costs at most a voided hand-out to a
	// just-benched account or a briefly-late bench — never a wrong LANDED copy.
	standingSnapshotTTL = 30 * time.Second
	// voidBenchTTL bounds how long a flush-conflict bench (voidNonLandedCopy) refuses the
	// volunteer on the still-staged candidate (PB-9). The SQL landing gates are the
	// authoritative refusal, so this in-memory bench is a hand-out throttle, not a gate:
	// it damps the re-offer/void livelock without out-living the SQL cooldown the way the
	// old unexpiring set did. On expiry the volunteer gets ONE fresh offer; if the SQL
	// still refuses it, the void re-benches for another interval.
	voidBenchTTL = 60 * time.Second
)

// benchPoolExhaustedGraceSeconds is the in-memory mirror of the SQL cooldown's
// pool-exhausted fallback (workunit.BenchPoolExhaustedGraceSeconds, PB-9): once a
// benching outcome is older than this grace AND the unit currently has zero active
// coverage — no fresh volunteer has taken it in all that time — the bench yields so
// work never strands in a small pool (head-setup.md §Redundancy's promise).
const benchPoolExhaustedGraceSeconds = workunit.BenchPoolExhaustedGraceSeconds

// candidate is one pre-fetched, ready-to-assign QUEUED unit in the ready pool. It
// carries everything HandOut + buildWorkUnitAssignment need so a hand-out touches
// no DB.
type candidate struct {
	unit    *workunit.WorkUnit
	program *leaf.ExecutionConfig // pinned requirements, read and updated under mu
	// effectiveRedundancy is the leaf redundancy (2 for spot-check), the cap on the
	// number of distinct in-memory holders of this unit.
	effectiveRedundancy int
	// dbActiveCount is the active-history-row count of this unit at refill time,
	// the authoritative floor on its redundancy headroom. This is the RAW seed (live
	// copies + PENDING results, standing-agnostic); the countable portion subtracts
	// probationCoverage below.
	dbActiveCount int
	// probationCoverage is the NON-COUNTABLE portion of dbActiveCount at refill time
	// (account standing, BG-24b — DispatchCandidate.ProbationCoverage): live copies held by
	// a non-OK account plus PENDING results stamped non-OK. eligibleLocked's COVERAGE bound
	// subtracts it (and the in-memory non-OK holders) so redundancy is closed only by
	// COUNTABLE copies — the same number the SQL headroom enforces — forcing full
	// replication around neutralized copies/results. 0 for an all-OK population, so the
	// coverage arithmetic reduces to today's.
	probationCoverage int
	// contributors is the set of trust SUBJECTS that already count toward this unit's
	// redundancy: live-copy holders + PENDING-result authors at refill time, kept
	// current as copies run-start (onRunStart) and as counted copies close without a
	// result (closeCopyLocked). A subject is the account-level trust key — a live-bound
	// DID, else the per-keypair "vol:<uuid>" sentinel (trust.SubjectForVolunteer).
	// eligibleLocked excludes them so each of the N redundant results comes from a
	// DISTINCT PRINCIPAL: two devices under one live DID are ONE principal, so handing
	// each a copy of one unit buys no extra corroboration (validation counts them as one
	// subject) and only wastes compute. A subject stays while its contribution stands: a
	// PENDING result, or a live copy (which stays counted when it ends in a result, so a
	// candidate that lingers staged across the submitter's submit still excludes it). A
	// copy closed without a result stops standing, as it does in the SQL landing, so its
	// holder is removed and the post-failure bench alone keeps it out.
	contributors map[string]struct{}
	// pendingContributors is the subset of contributors counted through a PENDING result
	// at refill time. A result's coverage never ends while the unit is staged, so a
	// subject in this set is never removed by a copy close.
	pendingContributors map[string]struct{}
	// liveCopies is every live copy this candidate counts, keyed by the holder's ACCOUNT
	// (a copy close reaches the cache by account): the refill-time live holders and the
	// copies run-started here after staging. Each copy is counted once in dbActiveCount
	// (and, when neutralized at refill, in probationCoverage), and its subject is in
	// contributors. closeCopyLocked takes a closed copy back out of all three, so the
	// candidate stays what a fresh refill would stage. A copy held only in memory (not
	// yet run-started) is not here: reservedInMem counts it.
	liveCopies map[types.ID]liveCopy
	// benched maps volunteers whose recent copy of this unit timed out / was abandoned
	// (a refill-time snapshot, plus flush-conflict entries from
	// voidNonLandedCopy) to their bench window. They are given last refusal so a fresh
	// volunteer gets first crack on a requeue; the DB reservation is the authoritative
	// cooldown gate, this is the hand-out optimization. Entries are TIMED (PB-9): the
	// old unexpiring set out-lived the SQL cooldown whenever the candidate lingered in
	// the ready pool (it refreshed only on re-stage, which never happens while the unit
	// sits staged), permanently stranding one-volunteer pools. eligibleLocked reads the
	// window and the pool-exhausted fallback instead of mere membership.
	benched map[types.ID]benchEntry
	// effectiveTrustK is the leaf's resolved trusted-corroborator requirement
	// (DispatchCandidate.EffectiveTrustK): the number of this unit's redundant results
	// that must come from TRUSTED subjects. 0 disables the trusted-corroborator
	// reservation for this candidate (the head trust gate is off, or the leaf requires no
	// trusted corroborators) — eligibleLocked then does ZERO extra work, the gate-off fast
	// path. Non-zero turns on the reservation: the unit's last K-minus-already-present
	// slots are withheld from UNTRUSTED requesters so the quorum can still be completed by
	// trusted results.
	effectiveTrustK int
	// effectiveTrustFloor is the leaf's resolved trust floor
	// (DispatchCandidate.EffectiveTrustFloor): the minimum score at which a subject counts
	// TRUSTED for this unit's reservation. Read against the cache's trust-score snapshot to
	// classify the requester and the post-refill live holders.
	effectiveTrustFloor int
	// trustedContributors is the refill-time snapshot of contributor subjects that already
	// count TRUSTED toward this unit (DispatchCandidate.TrustedContributorSubjects): a
	// live-copy holder whose CURRENT score met the floor, or a PENDING-result author whose
	// STAMPED submission-time score met it. It is FROZEN at refill on purpose — a pending
	// author's verdict counts its stamped score, so its trustedness must never be
	// re-evaluated against a later (drifted) current score. Its one change is a removal: a
	// live holder whose copy closes without a result no longer covers the unit
	// (uncountLiveCopy). eligibleLocked unions this set with the trusted subjects among the
	// post-refill live copies (current in-memory holds + onRunStart-converted running
	// copies) to size the reservation.
	trustedContributors map[string]struct{}
	// runStartedSubjects is the set of subjects whose in-memory hold was converted to a
	// RUNNING copy AFTER this candidate was staged (recorded by onRunStart). Unlike the
	// refill-time contributors these are post-refill LIVE copies, so their trustedness is
	// evaluated against the CURRENT score snapshot (like an in-memory hold), not frozen —
	// kept separate from the frozen contributors precisely so the reservation does not
	// re-score a refill-time pending author. Only populated when effectiveTrustK > 0.
	runStartedSubjects map[string]struct{}
	// Cross-unit correlation_group snapshots from refill (inert when unit.CorrelationGroup is nil/empty):
	// corrDurableSubjects and corrDurableHosts hold durable sibling contributors/hosts
	// (COMPLETED copies or PENDING/AGREED results on other units in the same group);
	// corrLiveCopies holds live copies on other units in the group at staging time (removed
	// when a copy closes without a result).
	corrDurableSubjects map[string]struct{}
	corrDurableHosts    map[types.ID]struct{}
	corrLiveCopies      []workunit.CorrelationLiveCopy
}

// corrCopyKey identifies a specific (work_unit, volunteer) live copy in corrLive.
type corrCopyKey struct {
	unitID      types.ID
	volunteerID types.ID
}

// corrParticipant records the principal subject and effective host key of a live copy
// tracked in corrLive.
type corrParticipant struct {
	subject string
	hostKey types.ID
}

// corrCompletedSet records subjects and effective host keys that completed a work unit
// in a correlation_group after sibling candidates were already staged in memory.
type corrCompletedSet struct {
	subjects map[string]struct{}
	hosts    map[types.ID]struct{}
}

// liveCopy is one live copy a staged candidate counts (candidate.liveCopies): the
// holder's trust subject, and whether the copy was counted as non-countable coverage
// (probationCoverage) when the unit was staged or when a non-OK account run-started it.
type liveCopy struct {
	subject      string
	nonCountable bool
}

// benchEntry is one volunteer's timed bench on a staged candidate (PB-9): the
// post-failure cooldown window as the cache last learned it, mirroring the SQL
// cooldown gate rather than out-living it.
type benchEntry struct {
	// until is when the bench lapses — outcome_at + ~one deadline for a refill-time
	// snapshot entry (the SQL cooldown window), or a short fixed throttle for a
	// flush-conflict entry (voidBenchTTL). After it, the volunteer is offered the unit
	// again; the SQL landing stays authoritative either way.
	until time.Time
	// fallbackAt is when the pool-exhausted fallback may re-admit the volunteer even
	// inside the bench window (outcome_at + benchPoolExhaustedGraceSeconds): if the
	// unit still has zero active coverage by then — no fresh volunteer took it — the
	// bench yields so work never strands (the SQL cooldown's fallback term is the
	// authoritative twin). Void entries set fallbackAt == until (no early fallback:
	// the void does not know the underlying outcome time).
	fallbackAt time.Time
}

// heldCopy is one account's in-memory reservation on a unit: when it expires (the lease),
// which MACHINE holds it, and the holder's trust SUBJECT. The reservedInMem inner map keys
// on the ACCOUNT (release bookkeeping is per-account — a user's own machines must not
// corroborate each other), but a release must decrement the right host's in-flight count,
// so the host id rides along here (TODO #19); and the self-held distinctness check compares
// PRINCIPALS, so the holder's subject (a live-bound DID, else the "vol:<uuid>" sentinel —
// trust.SubjectForVolunteer, resolved at hand-out) rides along too. The subject can go
// stale across a mid-process bind/revoke, which is SAFE: the SQL landing writes recompute
// subjects fresh and refuse a same-subject copy, so staleness only costs a voided hand-out.
type heldCopy struct {
	confirming    bool // provisional hold under review before entering the write queue
	reservedUntil time.Time
	hostID        types.ID
	subject       string
}

// meterID returns the effective host id the per-machine metering (in-flight cap, send
// floor) keys on: the VALIDATED server-issued host id when present (BG-25 — the handler
// only populates opts.HostID for an id issued to the requesting account), else the
// account id (the per-account fallback). Matches COALESCE(host_id, volunteer_id) in SQL.
func meterID(volunteerID types.ID, hostID *types.ID) types.ID {
	if hostID != nil {
		return *hostID
	}
	return volunteerID
}

// requesterSubject returns the requester's account-level trust subject for the in-memory
// distinctness checks: opts.TrustSubject when RequestWorkUnit resolved it from the identity
// snapshot (a live-bound DID, else the per-keypair sentinel), else — defensive, for an
// unresolved snapshot or a test that did not populate it — the sentinel of the account id.
// It is the single place the requester subject is read, so the fallback rule lives once.
// Two volunteer rows sharing a live DID resolve to the SAME subject here, so they are
// treated as one principal.
func requesterSubject(volunteerID types.ID, opts workunit.AssignmentOptions) string {
	if opts.TrustSubject != "" {
		return opts.TrustSubject
	}
	return trust.SubjectForVolunteerID(volunteerID)
}

// inMemHolderCap is the maximum number of DISTINCT in-memory reservation holders the
// cache may stage for this candidate concurrently, before the flush has landed.
//
// Per-copy dispatch (migration 00006): each reservation lands as its OWN copy row
// (a work_unit_assignment_history row), not a shared single column, so a redundancy=N
// unit can have up to N live copies AT ONCE, each held by a DISTINCT volunteer. The
// cache therefore stages up to effectiveRedundancy concurrent holders from one ready
// snapshot — the N copies of one unit go out to N different volunteers IN PARALLEL
// (property 7), and run-starting one copy no longer flips the whole unit out of the
// dispatchable universe (the unit stays QUEUED while its copies run). Each holder is
// a distinct volunteer (the self-exclusion in eligibleLocked + the live-copy partial
// unique guarantee no two copies to one volunteer).
func (cd candidate) inMemHolderCap() int {
	return cd.effectiveRedundancy
}

// dispatchCacheConfig holds the cache's tunables.
type dispatchCacheConfig struct {
	readyPoolSize           int
	lowWatermark            int
	refillBatchSize         int
	admissionCap            int
	maintenanceAdmissionCap int
	flushInterval           time.Duration
	flushBatchSize          int
	leaseSeconds            int
	maxInflightPerVolunteer int
	// minSendInterval is the per-volunteer minimum interval between successful work
	// hand-outs. When > 0, HandOut refuses
	// to hand any new work to a volunteer within this window of its last hand-out — a
	// server-side hard floor on work-acquisition cadence that holds even when a client
	// ignores the advisory server-directed retry delay. 0 disables it.
	minSendInterval time.Duration
	// leafSnapshotTTL bounds staleness of the cached leaf snapshot used to build
	// assignments, so a published/rolled-back artifact version (or a direct
	// execution_config change) propagates to RUNNING volunteers within the TTL with
	// no head restart (TODO #38). 0 -> defaultLeafSnapshotTTL.
	leafSnapshotTTL time.Duration

	// --- TODO #54: reliability-weighted adaptive in-flight quota ---
	//
	// reliabilityQuotaEnabled turns the per-MACHINE in-flight cap into a function of the
	// host's MEASURED reliability (the adaptive "buffer size") instead of the flat
	// maxInflightPerVolunteer. When false, HandOut uses the flat cap exactly as today
	// (byte-for-byte) and the budget cache / refresher are inert. It is also inert when
	// maxInflightPerVolunteer <= 0 (an unbounded cap cannot be shaped).
	reliabilityQuotaEnabled bool
	// reliabilityFloor is the cold-start / fully-throttled in-flight buffer a host with no
	// measured signal gets (a brand-new host, or one not yet warmed after a restart). Small
	// but non-zero (never starves an honest new host) and below the cap (a fresh key never
	// gets the full quota). An honest host ramps from here to maxInflightPerVolunteer over
	// reliability.DefaultRampUnits validated units.
	reliabilityFloor int
	// maxInflightPerCore scales each machine's in-flight CEILING with the machine: this many
	// copies per advertised CPU core and per GPU, or maxInflightPerVolunteer when that is
	// more (reliability.Ceiling). With the quota on, a host past the ramp earns one copy per
	// further net-good point up to its ceiling (reliability.ScaledBudget); with it off, every
	// host keeps the flat cap. 0 -> defaultMaxInflightPerCore; negative turns it off.
	maxInflightPerCore int

	// --- Layer 3: horizontal scale-out (claim-on-refill) ---
	//
	// headID is this replica's stable instance id, stamped as the dispatch-claim
	// owner (dispatch_claimed_by) at bulk-refill. When it is the zero value (single-
	// replica / pre-Layer-3), the cache falls back to the claim-free
	// FindDispatchableBatch refill and FlushReservations performs no claim renewal —
	// identical to Layer-2 behavior.
	headID types.ID
	// claimLease is how long a dispatch claim is held before it expires and the unit
	// becomes re-claimable. Renewed every flush tick for actively-held units.
	claimLease time.Duration
	// shuffleSeed, when non-empty, orders staged candidates within each priority band by
	// workunit.DispatchOrderHash(shuffleSeed, leafID, unitID), matching SQL dispatchOrderBySQL.
	shuffleSeed string
}

// scaleOutEnabled reports whether claim-on-refill is active (a non-nil head id was
// configured). When false the cache uses the Layer-2 claim-free refill/flush paths.
func (cfg dispatchCacheConfig) scaleOutEnabled() bool {
	return cfg.headID != (types.ID{})
}

// dispatchDeps is the cache's DB-facing dependency surface (the subset of repos it
// touches), narrow so tests can substitute fakes.
type dispatchDeps struct {
	wuRepo        workunit.WorkUnitRepository
	leafRepo      leaf.Repository
	assignRepo    assignment.Repository
	volunteerRepo volunteer.Repository
	// hostRepo resolves per-MACHINE host rows for the per-host runtime cold miss (TODO
	// #19): when a host's advertised runtimes are not warmed in memory (e.g. just after a
	// head restart, before the volunteer re-registers), the hot path reads the
	// authoritative runtimes from the hosts table once and warms them. May be nil
	// (tests / no-pool): the cache then falls back to the account's stored runtimes.
	hostRepo volunteer.HostRepository
	// artifactVersionRepo resolves immutable artifact version rows and pins a unit to
	// a version for homogeneous redundancy (TODO #38). May be nil (legacy / tests):
	// the cache then builds assignments from the leaf's denormalized current
	// execution_config only, with no pinning.
	artifactVersionRepo leaf.ArtifactVersionRepository
	// reliabilityRepo provides the per-host measured-reliability score (TODO #54). The
	// budget refresher reads it OFF the hot path to recompute each host's adaptive in-flight
	// budget; the hand-out path never touches it. May be nil (tests / reliability disabled):
	// the budget refresher is then a no-op and the flat in-flight cap applies.
	reliabilityRepo reliability.Repository
	// trustRepo provides the account-level trust scores for the trusted-corroborator
	// reservation. The refill path reads AllScores OFF the hot path (on trustScoreTTL
	// cadence, riding the maintenance admission slot fetchAndStage already holds) to
	// refresh an in-memory subject -> score snapshot; the hand-out path reads only that
	// snapshot. May be nil (tests / no pool / trust gate never used): the snapshot then
	// stays nil, and since a nil-score map classifies nobody as trusted while every
	// candidate with effectiveTrustK == 0 skips the reservation entirely, nothing changes.
	trustRepo trust.Repository
	// standingRepo provides the non-OK account-standing population (BG-24b) for the
	// BENCHED dispatch gate, the countable-coverage / trusted-present standing filters, and
	// the PROBATION in-flight floor. The refill path reads AllNonOK OFF the hot path (on
	// standingSnapshotTTL cadence, riding the same maintenance slot as the trust read) into
	// an in-memory account -> entry snapshot; the hand-out path reads only that snapshot.
	// May be nil (tests / no pool / standing never used): the snapshot then stays nil and
	// EVERY account resolves OK, so the gates are inert and dispatch behaves as before.
	standingRepo standingSnapshotReader
}

// standingSnapshotReader is the narrow read the dispatch cache needs from the account-
// standing store (internal/standing.Repository): the whole non-OK population in one map
// keyed by account id. A consumer-side interface so tests can substitute a fake without the
// full standing repository, and so the cache never depends on the write surface.
type standingSnapshotReader interface {
	AllNonOK(ctx context.Context) (map[types.ID]standing.Entry, error)
}

// volunteerIdentity is the in-process snapshot of a volunteer's identity +
// capabilities the RequestWorkUnit hot path needs (Blocker 1). It mirrors the
// fields the per-request s.volunteerRepo.GetByID used to fetch from Postgres on
// every request, so the hot path resolves identity/capabilities in memory and never
// touches the pool. It is warmed at RegisterVolunteer (the natural write point),
// refreshed lazily on a cache miss under the admission semaphore, and is otherwise
// process-lifetime stable (a volunteer's pubkey/hardware change only on re-register,
// which re-warms it).
type volunteerIdentity struct {
	publicKey         []byte
	hardware          volunteer.HardwareCapabilities
	availableRuntimes []string
	// trustSubject is the volunteer's account-level trust subject at warm time
	// (trust.SubjectForVolunteer): the bound DID while the binding is live (OK or STALE),
	// else the per-keypair "vol:<uuid>" sentinel. RequestWorkUnit copies it into
	// opts.TrustSubject so the hot-path distinctness checks compare PRINCIPALS (two
	// devices under one live DID are one subject) with no DB read. It can go STALE across
	// a mid-process bind/revoke that does not re-register (the snapshot is only re-warmed
	// at RegisterVolunteer / a cold-miss resolve). That is SAFE: the SQL landing writes
	// (FlushReservations / ReserveCopy) recompute the subject fresh and refuse a
	// same-subject copy, so a stale snapshot costs at most one voided hand-out, never a
	// wrong corroboration.
	trustSubject string
}

// spotCheckWrite is one deferred spot-check marking (MarkSpotCheck + ReserveCopy to
// land the spot-check copy row), flushed asynchronously like a normal reservation but
// via a distinct DB shape.
type spotCheckWrite struct {
	workUnitID  types.ID
	volunteerID types.ID
	// hostID attributes the spot-check copy to the requesting machine (TODO #19); nil =
	// no host reported.
	hostID        *types.ID
	reservedUntil time.Time
}

// dispatchCache is the in-process dispatch ledger. All mutable state is guarded by
// mu; the refiller/flusher/reconciler acquire mu only briefly to swap slices /
// drain queues, never across a DB call.
type dispatchCache struct {
	cfg    dispatchCacheConfig
	deps   dispatchDeps
	logger *slog.Logger
	now    func() time.Time

	mu sync.Mutex
	// ready is the bounded pool of stageable units (front = highest priority).
	ready []candidate
	// reservedInMem maps a handed-out unit id -> the set of distinct ACCOUNTS (volunteer
	// ids) that currently hold an in-memory reservation on it: the in-process
	// no-double-reserve guard and the redundancy>1 multi-holder tracker. The KEY stays the
	// ACCOUNT (per-WU distinctness is per-account — a user's own machines must not
	// corroborate each other); the VALUE records which MACHINE (host id) holds it so a
	// release decrements that host's in-flight count, not the account's (TODO #19).
	reservedInMem map[types.ID]map[types.ID]heldCopy
	// inflight is the per-MACHINE (effective host id) count of live reservations + active
	// history rows. Re-keyed off the account onto the host (TODO #19) so a user's beefy rig
	// and laptop each get their OWN in-flight budget instead of sharing one account cap.
	inflight map[types.ID]int
	// lastHandOut records, per MACHINE (effective host id), the wall-clock time of its most
	// recent SUCCESSFUL work hand-out (taken > 0). When cfg.minSendInterval > 0, HandOut
	// refuses any new work to a machine within that interval of its last hand-out — a
	// server-side, per-machine minimum send interval that does NOT depend on the client
	// honoring the advisory retry delay. Re-keyed off the account onto the host (TODO #19)
	// so each of a user's machines has its own send clock.
	// Pruned of entries older than the interval on the reconcile tick so it cannot grow
	// unbounded with the lifetime host set. Empty/unused when minSendInterval == 0.
	lastHandOut map[types.ID]time.Time
	// lastRefillReturnedCount is how many candidates the most recent COMPLETED
	// dispatchable query returned (PB-25): the watermark probe's signal for whether a
	// below-watermark pool has waiting work (actionable) or an empty backlog (the
	// healthy caught-up state). Guarded by mu.
	lastRefillReturnedCount int
	// pendingWrites is the async copy-reservation write queue (each lands as a
	// RESERVED copy row via FlushReservations).
	pendingWrites []workunit.FlushReservation
	// pendingSpotChecks is the async spot-check marking queue: each is MarkSpotCheck +
	// ReserveCopy (land the spot-check copy row). Kept separate from pendingWrites
	// because it is a different (non-batchable) DB shape.
	pendingSpotChecks []spotCheckWrite
	// flushInFlight counts flush batches (reservation AND spot-check) that have been
	// snapshotted OUT of their pending queue but whose DB landing has not completed
	// (PB-15). While a batch is in flight its records are in NEITHER the queue nor the
	// DB, so a forced flush that only drains the queues can return with a racing
	// StartWork's copy still un-durable — exactly the warm-cache first-run-start
	// denial observed live. flushAllPendingHeld waits for this to reach zero (via
	// flushDoneCh) in addition to draining, making the Major-3 guard deterministic.
	flushInFlight int
	// flushDoneCh is closed and replaced each time an in-flight flush batch completes
	// (landed, voided, or requeued), waking flushAllPendingHeld waiters. Guarded by mu.
	flushDoneCh chan struct{}
	// trustScores is a TTL snapshot of subject -> current trust score (positively-scored
	// subjects only; see trust.Repository.AllScores). eligibleLocked reads it — under mu —
	// to classify the requester and the post-refill live holders for the trusted-
	// corroborator reservation. It is refreshed OFF the hot path on the refill cadence
	// (refreshTrustScores, called from fetchAndStage where a DB touch already happens),
	// NEVER by a DB call while holding mu (the peekLeaf rule). A nil/empty map means nobody
	// is known trusted — the conservative default: the reservation then withholds a slot
	// rather than admit an untrusted requester in a trusted subject's place. Staleness is
	// SAFE: the SQL landing writes re-check the reservation against fresh scores (mirroring
	// the #86 subject-distinctness precedent), so a stale verdict costs at most a voided
	// hand-out or a briefly withheld slot, never a wrong acceptance.
	trustScores map[string]int
	// trustScoresAt is when trustScores was last refreshed (zero = never), the TTL clock
	// refreshTrustScores checks against trustScoreTTL. Guarded by mu with trustScores.
	trustScoresAt time.Time
	// standingSnapshot is a TTL snapshot of the NON-OK account-standing population (account
	// id -> its raw standing entry; only non-OK accounts appear — see
	// standing.Repository.AllNonOK). eligibleLocked and the coverage/reservation helpers read
	// it — under mu — via effectiveStandingLocked, which resolves each entry through
	// volunteer.EffectiveStanding at read time (so an expired bench reads PROBATION, not
	// BENCHED). Refreshed OFF the hot path on the refill cadence (refreshStanding, from
	// fetchAndStage), NEVER by a DB call while holding mu (the peekLeaf rule). A nil/absent
	// entry means the account is OK — the snapshot only carries the neutralized minority, so
	// a nil map (dep unwired) treats EVERYONE as OK and every standing gate is inert.
	// Staleness is SAFE: the SQL landing gates recompute standing fresh and are
	// authoritative, so a stale verdict costs at most a voided hand-out or a briefly-late
	// bench, never a wrong landed copy (the trustScores precedent).
	standingSnapshot map[types.ID]standing.Entry
	// standingSnapshotAt is when standingSnapshot was last refreshed (zero = never), the TTL
	// clock refreshStanding checks against standingSnapshotTTL. Guarded by mu with the snapshot.
	standingSnapshotAt time.Time

	// leafCache caches per-leaf metadata (the full leaf, used for capability matching
	// and proto building). Guarded by leafMu (separate from mu so a leaf fetch under
	// admission does not block hand-outs).
	leafMu    sync.Mutex
	leafCache map[types.ID]*cachedLeaf

	// versionCache holds immutable execution snapshots by published version ID.
	// Different units can reuse the same program across assignments.
	versionMu    sync.Mutex
	versionCache map[types.ID]*leaf.ArtifactVersion

	// identityCache caches per-volunteer identity snapshots (pubkey + hardware +
	// available runtimes) so RequestWorkUnit resolves identity/capabilities in memory
	// (Blocker 1: takes s.volunteerRepo.GetByID off the hot path). Guarded by its own
	// mutex (separate from mu / leafMu so an identity fetch under admission does not
	// block hand-outs).
	identityMu    sync.Mutex
	identityCache map[types.ID]*volunteerIdentity

	// hostRuntimeCache caches per-MACHINE advertised runtimes keyed by effective host id
	// (TODO #19). RequestWorkUnit resolves the REQUESTING host's runtimes from here so
	// two machines under one account no longer overwrite each other's runtime set on the
	// single volunteers row (the flapping-row bug): a NATIVE-only laptop is never handed
	// container work just because the account's beefy box registered CONTAINER last.
	// Warmed at RegisterVolunteer (the natural write point); a cold miss (e.g. after a
	// head restart, before the volunteer re-registers) falls back to the account's stored
	// runtimes — self-correcting on the next register, and the per-request hardware still
	// gates capability. Guarded by its own mutex so a read never blocks hand-outs.
	hostRuntimeMu    sync.Mutex
	hostRuntimeCache map[types.ID]hostRuntimeOffer

	// hostOwnerCache caches per-host OWNERSHIP facts (issued host id -> account) plus
	// the work-path last-seen bump throttle, for BG-25's work-path validation: a
	// non-empty host id must have been issued to the requesting account or the request
	// is refused. TTL'd (hostOwnerTTL) — unlike hostRuntimeCache — because expiry is
	// what makes DELETE-based revocation and mint-time eviction land on the hot path;
	// negative outcomes are cached too, bounding unknown-id lookups. See
	// host_identity.go for the methods and semantics (incl. the fold-don't-refuse rule
	// on shed/error).
	hostOwnerMu    sync.Mutex
	hostOwnerCache map[types.ID]*hostOwnerEntry

	// hostScoreCache maps a machine's effective host id -> its current decayed reliability
	// score (TODO #54), re-read OFF the hot path by runBudgetRefresher from the reliability
	// store. The hand-out hot path reads ONE entry here under budgetMu (mirrors
	// hostRuntimeCache) with no DB touch and turns it into the host's budget against the
	// ceiling of the machine asking (the score, not a precomputed budget, is cached because
	// the ceiling comes from each request's advertised cores and GPUs). A MISS means a host
	// with no measured signal yet (brand new, or before the first refresh tick) -> the
	// cold-start floor, so a fresh key is throttled until it earns more. Empty / unread when
	// reliabilityQuotaEnabled is false. The whole map is swapped (not mutated in place) on
	// each refresh, so a reader holds a consistent snapshot.
	budgetMu       sync.Mutex
	hostScoreCache map[types.ID]float64

	// admission bounds concurrent CLIENT write-path dispatch-cache DB operations
	// (StartWork / SubmitResult / AbandonWorkUnit gates, the RequestWorkUnit
	// cold-miss identity read, getLeaf, resolveIdentity). See maintenanceAdmission
	// for the SEPARATE background-restock budget.
	admission chan struct{}
	// maintenanceAdmission is a SEPARATE, reserved admission budget for background
	// restock/landing ops (the refiller's fetchAndStage, the ticker flusher's
	// reservation-flush, and the spot-check flush) so a client write storm holding
	// the client `admission` budget cannot starve cache restock (FIX 4). It is a
	// brand-new channel pulled ONLY by the refiller + flusher goroutines, which
	// never simultaneously hold the client `admission` slot — and the held-slot path
	// (flushAllPendingHeld, called while StartWork holds a client slot) does NOT
	// touch it — so it cannot reintroduce the cap-1 self-deadlock.
	maintenanceAdmission chan struct{}
	// scanCount is a TEST-ONLY counter incremented once per ready-pool candidate
	// VISITED by HandOut, used to assert the FIX-1 early-exit stops scanning the pool
	// once n reservations are taken. It carries no production behavior.
	scanCount int
	// refillSignal nudges the refiller when a hand-out drains the pool.
	refillSignal chan struct{}
	// leafRefillSignal nudges the refiller to do an ON-DEMAND, LEAF-SCOPED refill
	// (resolves Blocker 2: leaf-filtered starvation). When a HandOut filtered to a set
	// of leafs finds zero eligible candidates while the ready pool is non-empty (the
	// pool is monopolized by a different leaf), it requests a leaf-scoped refill for
	// those leafs so they get staged regardless of the global low-watermark. Buffered
	// so the hot path never blocks; pendingLeafRefills coalesces requests.
	leafRefillSignal chan struct{}
	// pendingLeafRefills is the set of leaf ids awaiting an on-demand leaf-scoped
	// refill (guarded by leafRefillMu). Coalesces bursts of starved leaf-filtered
	// requests into one targeted refill.
	leafRefillMu       sync.Mutex
	pendingLeafRefills map[types.ID]struct{}

	// heldReports records, per MACHINE (effective host id), the set of work units that
	// host last reported holding — its client buffer plus its running slots
	// (NoteVolunteerHeld, set on every RequestWorkUnit). The held-copy reconcile
	// (reconcileHeldCopies) releases reservations a host no longer holds, so a client that
	// drops buffered or running work (e.g. across a crash) stops being charged for
	// reservations it forgot. Keyed per HOST (TODO #19)
	// because the held set is per-machine: two machines under one key report DIFFERENT
	// buffers, so account-keying would make one machine's report evict the other's copies.
	// Guarded by heldMu, separate from mu so recording a report on the hot path never
	// blocks hand-outs.
	heldMu      sync.Mutex
	heldReports map[types.ID]heldReport

	// lastStarveLog records, per MACHINE, when the in-flight-cap starvation WARN was last
	// emitted for it, so a continuously-polling starved client produces one line per
	// starveLogInterval instead of one per request. Its own mutex: the check runs after
	// the hand-out releases mu and must not contend with hand-outs.
	starveMu      sync.Mutex
	lastStarveLog map[types.ID]time.Time

	// fallbackRuns records the latest per-requester database fallback for each machine and
	// request scope (see dispatch_requester_fallback.go): it throttles the fallback and is the
	// answer ALREADY_CONTRIBUTED stands on. Guarded by mu; pruned on the reconcile tick.
	fallbackRuns map[fallbackKey]fallbackRun

	// Cross-unit correlation_group live/completed tracking (guarded by mu):
	// unitCorrGroup maps unit_id -> correlation_group for staged/held units;
	// corrLive tracks post-staging buffered and running copies per correlation_group;
	// corrCompleted tracks post-staging completed copies per correlation_group while
	// sibling units remain staged. Pruned on reconcileOnce.
	unitCorrGroup map[types.ID]string
	corrLive      map[string]map[corrCopyKey]corrParticipant
	corrCompleted map[string]*corrCompletedSet

	// flusherDone is closed by runFlusher after its final best-effort flush on
	// shutdown. Drained() exposes it so the shutdown tail can wait for the final
	// flush to finish BEFORE closing the pool (BG-32) — closing first would fail
	// the flush and drop freshly handed-out reservations back to the lease-expiry
	// recovery path.
	flusherDone chan struct{}
}

// heldReport is a MACHINE's most recently reported holdings (the work units it currently
// has buffered or running) plus when it reported them. `at` gates staleness so the
// reconcile only trusts a recent report. account carries the owning account id so the
// reconcile can drop the released unit from the in-memory ledger, whose holders key on
// the ACCOUNT (distinctness is per-account) even though the report keys on the host.
type heldReport struct {
	units   map[types.ID]struct{}
	account types.ID
	at      time.Time
}

// newDispatchCache builds a cache. admissionCap <= 0 is treated as 1.
func newDispatchCache(cfg dispatchCacheConfig, deps dispatchDeps, logger *slog.Logger) *dispatchCache {
	if cfg.admissionCap <= 0 {
		cfg.admissionCap = 1
	}
	if cfg.readyPoolSize <= 0 {
		cfg.readyPoolSize = 2000
	}
	if cfg.lowWatermark <= 0 {
		cfg.lowWatermark = cfg.readyPoolSize / 4
	}
	if cfg.refillBatchSize <= 0 {
		cfg.refillBatchSize = 500
	}
	if cfg.flushInterval <= 0 {
		cfg.flushInterval = 100 * time.Millisecond
	}
	if cfg.flushBatchSize <= 0 {
		cfg.flushBatchSize = 200
	}
	if cfg.maintenanceAdmissionCap <= 0 {
		// Default a reserved background budget of a quarter of the client budget so
		// client writers cannot starve restock; always >= 1.
		cfg.maintenanceAdmissionCap = cfg.admissionCap / 4
		if cfg.maintenanceAdmissionCap < 1 {
			cfg.maintenanceAdmissionCap = 1
		}
	}
	if cfg.leafSnapshotTTL <= 0 {
		cfg.leafSnapshotTTL = defaultLeafSnapshotTTL
	}
	if cfg.maxInflightPerCore == 0 {
		cfg.maxInflightPerCore = defaultMaxInflightPerCore
	}
	return &dispatchCache{
		cfg:                  cfg,
		deps:                 deps,
		logger:               logger,
		now:                  time.Now,
		reservedInMem:        make(map[types.ID]map[types.ID]heldCopy),
		inflight:             make(map[types.ID]int),
		lastHandOut:          make(map[types.ID]time.Time),
		leafCache:            make(map[types.ID]*cachedLeaf),
		versionCache:         make(map[types.ID]*leaf.ArtifactVersion),
		identityCache:        make(map[types.ID]*volunteerIdentity),
		hostRuntimeCache:     make(map[types.ID]hostRuntimeOffer),
		hostOwnerCache:       make(map[types.ID]*hostOwnerEntry),
		hostScoreCache:       make(map[types.ID]float64),
		admission:            make(chan struct{}, cfg.admissionCap),
		maintenanceAdmission: make(chan struct{}, cfg.maintenanceAdmissionCap),
		refillSignal:         make(chan struct{}, 1),
		leafRefillSignal:     make(chan struct{}, 1),
		pendingLeafRefills:   make(map[types.ID]struct{}),
		heldReports:          make(map[types.ID]heldReport),
		lastStarveLog:        make(map[types.ID]time.Time),
		fallbackRuns:         make(map[fallbackKey]fallbackRun),
		unitCorrGroup:        make(map[types.ID]string),
		corrLive:             make(map[string]map[corrCopyKey]corrParticipant),
		corrCompleted:        make(map[string]*corrCompletedSet),
		flusherDone:          make(chan struct{}),
		flushDoneCh:          make(chan struct{}),
	}
}

// beginFlushInFlightLocked marks one flush batch as snapshotted-but-not-landed
// (PB-15). Caller holds mu, having just taken a non-empty batch off a pending queue.
func (c *dispatchCache) beginFlushInFlightLocked() {
	c.flushInFlight++
}

// endFlushInFlight marks one in-flight flush batch complete (landed, voided, or
// requeued) and wakes every flushAllPendingHeld waiter by rotating flushDoneCh.
func (c *dispatchCache) endFlushInFlight() {
	c.mu.Lock()
	c.flushInFlight--
	close(c.flushDoneCh)
	c.flushDoneCh = make(chan struct{})
	c.mu.Unlock()
}

// DispatchCacheRef is a late-bound, nil-safe handle to the in-process dispatch
// cache (PB-9). The HTTP router (and its WorkUnitHandler) is built BEFORE
// StartDispatchCache creates the cache, so the requeue handler cannot hold the cache
// directly; it holds this ref instead, which StartDispatchCache points at the live
// cache once it exists. Every method is a no-op until then (and forever, on a
// deployment that never starts the cache), so the HTTP surface needs no ordering
// guarantee.
type DispatchCacheRef struct {
	mu    sync.Mutex
	cache *dispatchCache
}

// NewDispatchCacheRef builds an unbound ref (see DispatchCacheRef).
func NewDispatchCacheRef() *DispatchCacheRef {
	return &DispatchCacheRef{}
}

func (r *DispatchCacheRef) set(c *dispatchCache) {
	r.mu.Lock()
	r.cache = c
	r.mu.Unlock()
}

// InvalidateWorkUnit forwards to the bound cache (workunit.DispatchInvalidator).
func (r *DispatchCacheRef) InvalidateWorkUnit(id types.ID) {
	r.mu.Lock()
	c := r.cache
	r.mu.Unlock()
	if c != nil {
		c.InvalidateWorkUnit(id)
	}
}

// copyClosed forwards a copy close the fault monitor performed to the bound cache
// (TB-82): the reaper's EXPIRED / ABANDONED close must reach onCopyClosed exactly as
// AbandonWorkUnit's does, or the closed copy's in-memory hold outlives it. A no-op
// until the cache exists. Never a RETURNED close — the sweep writes only benching
// outcomes.
func (r *DispatchCacheRef) copyClosed(unitID, volunteerID types.ID) {
	r.mu.Lock()
	c := r.cache
	r.mu.Unlock()
	if c != nil {
		c.onCopyClosed(unitID, volunteerID, false)
	}
}

// InvalidateLeaf forwards to the bound cache (leaf.DispatchInvalidator): the leaf
// update/visibility/lifecycle handlers call it after every successful leaf mutation
// so this replica's cached leaf snapshot stops being trusted immediately (PB-16 /
// PB-38b — a flip to UNLISTED/PRIVATE must not keep dispatching on a snapshot that
// still says PUBLIC).
func (r *DispatchCacheRef) InvalidateLeaf(id types.ID) {
	r.mu.Lock()
	c := r.cache
	r.mu.Unlock()
	if c != nil {
		c.InvalidateLeaf(id)
	}
}

// handOutResult is one reserved unit + its leaf, ready to build into a proto
// assignment.
type handOutResult struct {
	pendingPin *leaf.WorkUnitPin
	confirm    bool                  // first, grouped, or homogeneous copy selected locally
	enqueue    bool                  // asynchronous write awaits the program check
	followUp   *leaf.ExecutionConfig // matching fields for a candidate retained in the pool
	unit       *workunit.WorkUnit
	leaf       *leaf.Leaf
	// execConfig is the program frozen at first dispatch. Test repositories
	// without pinning can leave it nil to use leaf.ExecutionConfig.
	execConfig *leaf.ExecutionConfig
}

// admissionSaturated reports whether the DB-admission semaphore is currently full
// (every slot held). Used by the shed rule.
func (c *dispatchCache) admissionSaturated() bool {
	return len(c.admission) >= cap(c.admission)
}

// tryAcquire attempts to take an admission slot without blocking. Returns a release
// func and true on success.
func (c *dispatchCache) tryAcquire() (func(), bool) {
	select {
	case c.admission <- struct{}{}:
		return func() { <-c.admission }, true
	default:
		return nil, false
	}
}

// acquire blocks (until ctx is done) for an admission slot.
func (c *dispatchCache) acquire(ctx context.Context) (func(), bool) {
	select {
	case c.admission <- struct{}{}:
		return func() { <-c.admission }, true
	case <-ctx.Done():
		return nil, false
	}
}

// maintenanceAdmissionSaturated reports whether the maintenance admission budget is
// currently full (FIX 4).
func (c *dispatchCache) maintenanceAdmissionSaturated() bool {
	return len(c.maintenanceAdmission) >= cap(c.maintenanceAdmission)
}

// tryAcquireMaintenance attempts to take a maintenance admission slot without
// blocking. Returns a release func and true on success (FIX 4).
func (c *dispatchCache) tryAcquireMaintenance() (func(), bool) {
	select {
	case c.maintenanceAdmission <- struct{}{}:
		return func() { <-c.maintenanceAdmission }, true
	default:
		return nil, false
	}
}

// acquireMaintenance blocks (until ctx is done) for a maintenance admission slot.
// Used by background restock/landing ops (refiller fetchAndStage, ticker
// reservation-flush, spot-check flush) so a client write storm holding the client
// `admission` budget cannot starve them (FIX 4).
func (c *dispatchCache) acquireMaintenance(ctx context.Context) (func(), bool) {
	select {
	case c.maintenanceAdmission <- struct{}{}:
		return func() { <-c.maintenanceAdmission }, true
	case <-ctx.Done():
		return nil, false
	}
}

// readyLen returns the current ready-pool length (for tests / shed checks).
func (c *dispatchCache) readyLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ready)
}

// lastRefillReturned returns how many candidates the most recent completed
// dispatchable query returned (PB-25 — see lastRefillReturnedCount).
func (c *dispatchCache) lastRefillReturned() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastRefillReturnedCount
}

// signalRefill nudges the refiller (non-blocking).
func (c *dispatchCache) signalRefill() {
	select {
	case c.refillSignal <- struct{}{}:
	default:
	}
}

// requestLeafRefill records that one or more leafs need an on-demand, leaf-scoped
// refill (Blocker 2) and nudges the refiller (non-blocking, never blocks the hot
// path). Requests for the same leaf coalesce into one refill.
func (c *dispatchCache) requestLeafRefill(leafIDs []types.ID) {
	if len(leafIDs) == 0 {
		return
	}
	c.leafRefillMu.Lock()
	for _, id := range leafIDs {
		c.pendingLeafRefills[id] = struct{}{}
	}
	c.leafRefillMu.Unlock()
	select {
	case c.leafRefillSignal <- struct{}{}:
	default:
	}
}

// drainLeafRefills returns and clears the set of leafs awaiting an on-demand
// leaf-scoped refill.
func (c *dispatchCache) drainLeafRefills() []types.ID {
	c.leafRefillMu.Lock()
	defer c.leafRefillMu.Unlock()
	if len(c.pendingLeafRefills) == 0 {
		return nil
	}
	out := make([]types.ID, 0, len(c.pendingLeafRefills))
	for id := range c.pendingLeafRefills {
		out = append(out, id)
	}
	c.pendingLeafRefills = make(map[types.ID]struct{})
	return out
}

// HandOut serves up to n reservations to volunteerID from the in-memory ready pool,
// re-checking every per-requester predicate in memory (ported verbatim from the SQL
// FindNextAssignable). First, grouped, and homogeneous copies are confirmed
// before delivery. Later ordinary reservations use the asynchronous flush.
//
// On return it also reports whether the pool is now below the low watermark (so the
// caller can nudge the refiller).
func (c *dispatchCache) HandOut(volunteerID types.ID, opts workunit.AssignmentOptions, n int) (results []handOutResult, drained bool) {
	results, drained, _ = c.HandOutWithReason(volunteerID, opts, n)
	return results, drained
}

// HandOutWithReason is HandOut plus what the reply states besides its units: the machine's
// in-flight cap and count, on every hand-out (see dispatch_inflight_statement.go), and, when
// it hands out nothing, the requester-specific reason the empty reply carries (see
// dispatch_no_work_reason.go). The reason is the zero value (UNSPECIFIED) whenever anything
// was handed out.
func (c *dispatchCache) HandOutWithReason(volunteerID types.ID, opts workunit.AssignmentOptions, n int) (results []handOutResult, drained bool, reply handOutReply) {
	return c.handOut(context.Background(), volunteerID, opts, n, nil)
}

// A declined synchronous reservation can expose an eligible task behind it.
// Retry at most once, excluding refused units even if a refill restaged them.
func (c *dispatchCache) handOut(ctx context.Context, volunteerID types.ID, opts workunit.AssignmentOptions, n int, skip map[types.ID]bool) (results []handOutResult, drained bool, reply handOutReply) {
	if n < 1 {
		n = 1
	}
	leaseFallback := time.Duration(c.cfg.leaseSeconds) * time.Second
	// hostKey is the requesting MACHINE's effective host id — the key for the per-machine
	// in-flight cap and send-interval floor (TODO #19). It is the account id when the
	// volunteer reported no host, so the metering transparently falls back to per-account.
	// Distinctness keys on the requester's trust SUBJECT (reqSubject), never on hostKey.
	hostKey := meterID(volunteerID, opts.HostID)
	// reqSubject is the requester's account-level trust subject, resolved once for this
	// whole hand-out (opts and volunteerID are fixed): recorded on each accepted hold so
	// the self-held distinctness check compares PRINCIPALS.
	reqSubject := requesterSubject(volunteerID, opts)

	// TODO #54: when the reliability quota is on, the per-machine in-flight cap becomes the
	// host's ADAPTIVE budget (grounded in measured throughput), not the flat configured cap.
	// Resolved once per hand-out from the in-memory budget cache (no DB touch); eligibleLocked
	// then enforces it per candidate exactly as it enforces the flat cap. opts is a value
	// copy, so overriding the field here is scoped to this hand-out. A no-op when the quota
	// is disabled or the flat cap is unbounded. A proven host's budget can pass the flat cap,
	// up to the ceiling this request's advertised cores and GPUs give its machine.
	opts.MaxInflightPerVolunteer = c.effectiveInflightCap(hostKey, opts.MaxInflightPerVolunteer, c.inflightCeiling(opts))

	c.mu.Lock()
	// PROBATION dispatch-budget floor (account standing, BG-24b): a requester the head has
	// neutralized (effective standing non-OK) is pinned to the cold-start reliability floor
	// regardless of the adaptive budget effectiveInflightCap just resolved for it — a
	// neutralized account's results cannot corroborate, so it must not hog dispatch capacity
	// a once-proven-then-benched account would otherwise keep. A BENCHED requester never
	// reaches acceptance (eligibleLocked refuses it outright below), so this floor is what
	// throttles the still-dispatched PROBATION case. Gated on the reliability quota because
	// that is where the floor exists — with a flat cap every account already shares one
	// budget, so there is no adaptive budget to hog. Resolved here under the main lock (the
	// standing snapshot's guard) so it costs no extra lock, before eligibleLocked reads the
	// capped value. Only lowers, never raises (never above the resolved adaptive cap).
	if c.cfg.reliabilityQuotaEnabled && opts.MaxInflightPerVolunteer > c.cfg.reliabilityFloor &&
		c.effectiveStandingLocked(volunteerID) != volunteer.StandingOK {
		opts.MaxInflightPerVolunteer = c.cfg.reliabilityFloor
	}
	// Per-machine minimum send interval: refuse to hand any new work to a machine within
	// cfg.minSendInterval of ITS last successful hand-out. This is a server-side hard floor
	// on per-machine work-acquisition cadence that holds even when a (self-compiled)
	// volunteer ignores the advisory RetryAfterSeconds — the request is still served (it
	// simply returns no work), and the per-pubkey rate limit backstops the polling itself.
	// Keyed per host so a user's rig and laptop each have their own send clock. A zero
	// interval disables the floor; the resolved interval comes from
	// config.EffectiveMinSendIntervalSeconds, which is ENABLED by default.
	if c.cfg.minSendInterval > 0 {
		if last, ok := c.lastHandOut[hostKey]; ok && c.now().Sub(last) < c.cfg.minSendInterval {
			held := c.inflight[hostKey]
			c.mu.Unlock()
			if c.logger.Enabled(context.Background(), slog.LevelDebug) {
				c.logger.Debug("hand-out throttled: min send interval not elapsed",
					"volunteer_id", volunteerID,
					"host_id", hostKey,
					"min_send_interval", c.cfg.minSendInterval)
			}
			return nil, false, handOutReply{inflightCap: opts.MaxInflightPerVolunteer, inflightHeld: held}
		}
	}
	kept := c.ready[:0]
	taken := 0
	// D-1: per-reason tally of why candidates were refused, so a hand-out that returns
	// nothing can explain itself ("why did this volunteer get zero work"). Stack-allocated
	// fixed array — incremented per rejected candidate only, never allocates.
	var rejects [numRejectReasons]int
	// The volunteer's half of the same question: the refusals within the request's own
	// scope, in the classes the empty reply can name. Counted only while nothing has been
	// taken, because a reply that carries work carries no reason; the cap's re-check runs
	// at most until one unit shows the cap binding.
	var noWorkT noWorkTally
	noWorkScope := c.noWorkScopeLocked(opts)
	noCapOpts := opts
	noCapOpts.MaxInflightPerVolunteer = 0
	// FIX 1: scan front-to-back, but STOP scanning once n reservations are taken and
	// splice the unscanned tail back in one append (below), instead of copying every
	// trailing element tail-into-kept under the global lock (the O(pool) latency
	// cliff). `kept` aliases c.ready's backing array; an element is DROPPED only when
	// accepted-and-exhausted, never inserted ahead of the read cursor, so len(kept)
	// <= i always and the tail-splice is a safe forward-overlapping copy with no
	// realloc (len(kept)+len(tail) <= len(c.ready) <= cap). A fully-ineligible or
	// tightly leaf-filtered request that never reaches n legitimately scans to the
	// end (i == len(c.ready)); that O(pool) corner is accepted/rare per the directive.
	i := 0
	for ; i < len(c.ready); i++ {
		cand := c.ready[i]
		if taken >= n {
			break
		}
		if skip[cand.unit.ID] {
			kept = append(kept, cand)
			continue
		}
		c.scanCount++ // TEST-ONLY: count candidates actually visited (FIX-1 early-exit probe).
		if ok, reason := c.eligibleLocked(volunteerID, hostKey, opts, cand); !ok {
			rejects[reason]++
			if taken == 0 {
				noWorkT.noteLocked(c, volunteerID, hostKey, noCapOpts, noWorkScope, cand, reason)
			}
			kept = append(kept, cand)
			continue
		}
		// Hold the buffered unit until its head-owned deadline (the buffer window);
		// fall back to the configured lease only when the unit has no deadline.
		reservedUntil := c.now().UTC().Add(leaseFallback)
		if cand.unit.DeadlineSeconds > 0 {
			reservedUntil = c.now().UTC().Add(time.Duration(cand.unit.DeadlineSeconds) * time.Second)
		}
		// Accept this candidate as a reservation for volunteerID (the ACCOUNT — distinctness
		// keys here) held by hostKey (the MACHINE — in-flight metering keys there).
		uid := cand.unit.ID
		holders := c.reservedInMem[uid]
		if holders == nil {
			holders = make(map[types.ID]heldCopy)
			c.reservedInMem[uid] = holders
		}
		cg := cand.unit.CorrelationKey()
		holders[volunteerID] = heldCopy{reservedUntil: reservedUntil, hostID: hostKey, subject: reqSubject, confirming: true}
		c.inflight[hostKey]++
		if cg != "" {
			c.recordCorrLiveLocked(cg, uid, volunteerID, hostKey, reqSubject)
		}

		// The database chooses the hardware class with the first landed copy.
		// A provisional hold alone cannot exclude another hardware class.
		lf := c.peekLeaf(cand.unit.LeafID)
		confirm := cg != "" || (lf != nil && lf.ValidationConfig.HomogeneousRedundancy)

		// Spot-check decision: evaluated in memory at the FIRST reservation of a
		// redundancy-1, spot-check-enabled unit that is not already a spot-check.
		// A spot-checked unit stays QUEUED for a SECOND corroborating volunteer, so
		// we mark the in-memory candidate spot_check + redundancy 2 and route its
		// write to the deferred spot-check queue (MarkSpotCheck + history row).
		isFirstHold := len(holders) == 1 && cand.dbActiveCount == 0
		if isFirstHold && !cand.unit.SpotCheck {
			if lf != nil &&
				lf.ValidationConfig.SpotCheckEnabled &&
				lf.ValidationConfig.RedundancyFactor == 1 &&
				workunit.ShouldSpotCheck(lf.ValidationConfig.SpotCheckPercentage) {
				cand.unit.SpotCheck = true
				cand.effectiveRedundancy = 2
			}
		}
		// Echo the reservation window on the unit copy returned to the requester.
		ru := reservedUntil
		unitCopy := *cand.unit
		unitCopy.ReservedUntil = &ru
		vid := volunteerID
		unitCopy.ReservedVolunteerID = &vid
		results = append(results, handOutResult{unit: &unitCopy, confirm: confirm, enqueue: !confirm})
		taken++

		// Keep the candidate staged while it still has redundancy headroom for another
		// DISTINCT volunteer, so the SAME ready snapshot hands the N copies of one unit
		// to N different volunteers in parallel (property 7). Dropped once its copies
		// are exhausted; a copy that later times out frees a slot and the refiller
		// re-stages the unit for a fresh distinct volunteer.
		remainingCountable := cand.dbActiveCount - cand.probationCoverage + c.countableHoldersLocked(holders)
		if remainingCountable < 0 {
			remainingCountable = 0
		}
		if remainingCountable < cand.effectiveRedundancy &&
			len(holders) < cand.inMemHolderCap() {
			// A first dispatch can pin an already staged candidate. Retain
			// that pin for the next copy even if the leaf changes meanwhile.
			if cand.program == nil && c.deps.artifactVersionRepo != nil {
				cand.program = &leaf.ExecutionConfig{}
			}
			if cand.program != nil && cand.program.Runtime == "" {
				results[len(results)-1].followUp = cand.program
			}
			kept = append(kept, cand)
		}
	}
	// Splice the unscanned tail [i:] back. When the loop ran to completion (n never
	// reached) i == len(c.ready) and the tail is empty, degenerating to the old
	// full-compaction result. kept aliases c.ready's backing array and len(kept) <= i,
	// so this forward-overlapping append never reallocates and Go's copy handles it.
	c.ready = append(kept, c.ready[i:]...)
	readyLen := len(c.ready)
	drained = readyLen < c.cfg.lowWatermark
	// Stamp the per-MACHINE send clock ONLY when work was actually handed out, so a
	// machine that got nothing (no eligible work) may retry immediately and the interval
	// governs only the spacing between real hand-outs.
	var sendStamp time.Time
	if taken > 0 && c.cfg.minSendInterval > 0 {
		sendStamp = c.now()
		c.lastHandOut[hostKey] = sendStamp
	}
	var noWork noWorkReply
	var fallback fallbackPlan
	if taken == 0 {
		noWork = c.noWorkReplyLocked(volunteerID, noWorkT)
		fallback = c.planFallbackLocked(hostKey, opts, n, &rejects, noWork)
	}
	c.mu.Unlock()

	// Refused on its own account by everything staged in reach: the pool, stocked without
	// regard to who asks, may hold nothing for this requester while the database still does.
	// Ask the database directly (dispatch_requester_fallback.go). ALREADY_CONTRIBUTED claims
	// "every task", so it stands only on the database's answer, never on the pool's alone.
	fallbackOutcome := ""
	switch fallback.state {
	case fallbackDue:
		fb, ran := c.handOutFromDB(ctx, volunteerID, hostKey, reqSubject, opts, fallback)
		switch {
		case len(fb) > 0:
			results, taken, noWork = fb, len(fb), noWorkReply{}
		case ran:
			fallbackOutcome = "none_in_database"
		default:
			noWork = noWork.unverified()
			fallbackOutcome = "not_run"
		}
	case fallbackAnsweredEmpty:
		fallbackOutcome = "none_in_database_recently"
	case fallbackUnverified:
		noWork = noWork.unverified()
		fallbackOutcome = "not_run"
	}

	// Leaf-filtered starvation (PB-16): a requester that named specific leafs and was
	// handed NOTHING always queues an on-demand, leaf-scoped refill for those leafs. This
	// predicate is UNCONDITIONAL by design — no attempt is made to predict whether the
	// global watermark refill would have staged them anyway. Two distinct shapes reach
	// this point and both need the refill:
	//
	//   1. Blocker 2 — the ready pool still holds units, so the requester is starved by a
	//      different leaf monopolizing the pool (the watermark refill never notices, since
	//      the pool is "full").
	//   2. PB-16 — the requested leaf is non-PUBLIC. The global refill's visibility gate
	//      (PB-38) stages PUBLIC leafs only, so an UNLISTED/PRIVATE leaf's units NEVER
	//      enter the ready pool through it, at any watermark; a leaf-scoped refill is the
	//      ONLY way they are staged.
	//
	// Two successive predictive gates have lived here and BOTH starved a pinned volunteer
	// indefinitely, which is why there is no third. The first was `readyNonEmpty` — a
	// stand-in for "the watermark refill is already about to stage everything dispatchable,
	// so a second leaf-scoped query would be duplicate work". That was exact while the
	// global refill spanned every ACTIVE leaf; PB-38's visibility gate broke the
	// equivalence, and on a head whose only ACTIVE leafs are UNLISTED/PRIVATE the pool is
	// permanently empty, so the gate stayed shut forever. The second was a coverage check
	// that skipped the refill when every named leaf was warmed in the leaf cache AND
	// PUBLIC. It read `peekLeaf`, and nothing in the head ever invalidates that snapshot:
	// `warmLeaf` will not refresh an entry that already exists, and the only refresher
	// (`getLeaf`'s leafSnapshotTTL) runs solely while building an ACCEPTED hand-out — the
	// one thing the starvation prevents. A leaf warmed while PUBLIC and later set UNLISTED
	// therefore read as "covered" permanently: 50 polls over 147 s produced zero hand-outs
	// and zero refills on a live head, and only a restart (which drops the cache) cured it.
	//
	// The economy this gate was protecting is carried by machinery that does not have to
	// predict anything: requestLeafRefill COALESCES repeat requests per leaf id, the single
	// refiller goroutine SERIALIZES the resulting queries, and each one runs under the
	// maintenance admission budget. Measured on a live head, that is nowhere near binding —
	// ~2 000 hammered polls pinning nonexistent leaf ids produced 10 leaf-scoped refills,
	// no admission saturation, and no regression in control dispatch latency. A redundant
	// query is cheap; a starved volunteer is not.
	//
	// (BlockedLeafIDs alone are an exclusion, not a positive scope, so we only do this for
	// an explicit LeafIDs filter.)
	if len(results) == 0 && len(opts.LeafIDs) > 0 {
		c.requestLeafRefill(opts.LeafIDs)
	}

	// Preview the entire locally selected batch in one read. The fallback
	// has already checked and committed its selections.
	var previewIDs []types.ID
	if c.deps.artifactVersionRepo != nil {
		for _, r := range results {
			if r.execConfig == nil {
				previewIDs = append(previewIDs, r.unit.ID)
			}
		}
	}
	previews := c.previewPins(ctx, previewIDs)

	// Attach leaf metadata (may fetch under admission; never holds c.mu).
	final := results[:0]
	for _, r := range results {
		lf, err := c.getLeaf(r.unit.LeafID)
		if err != nil || lf == nil {
			// Could not load the leaf to build the assignment: void this hand-out
			// (it would otherwise be un-buildable). The reservation flush is harmless
			// (the unit stays QUEUED+reserved and lapses), but to avoid leaking an
			// in-memory holder we release it.
			c.releaseInMem(r.unit.ID, volunteerID)
			c.logger.Warn("dispatch cache: failed to load leaf for hand-out; voiding",
				"work_unit_id", r.unit.ID, "leaf_id", r.unit.LeafID, "volunteer_id", volunteerID, "error", err)
			continue
		}
		// Visibility re-check at the last write point (PB-38b): getLeaf may have just
		// refreshed the snapshot past its TTL, and an accepted batch must not ship a
		// hidden leaf's unit to a requester that did not pin it — the eligibility gate
		// decided on the snapshot as it was, this decides on the freshest one in hand.
		// Costs one branch on data already loaded; voids like the un-buildable case
		// (the release also purges the still-queued reservation write).
		if (lf.Visibility == leaf.VisibilityUnlisted || lf.Visibility == leaf.VisibilityPrivate) &&
			!containsID(opts.LeafIDs, r.unit.LeafID) {
			c.releaseInMem(r.unit.ID, volunteerID)
			c.logger.Warn("dispatch cache: voided hand-out of a non-PUBLIC leaf's unit to an un-pinned requester (stale-visibility race)",
				"work_unit_id", r.unit.ID, "leaf_id", r.unit.LeafID, "volunteer_id", volunteerID)
			continue
		}
		r.leaf = lf
		// A leaf can publish its first version between copies. Resolve even
		// unversioned work from the pin, outside the cache lock.
		if r.execConfig == nil {
			program := &lf.ExecutionConfig
			if c.deps.artifactVersionRepo != nil || lf.CurrentArtifactVersionID != nil {
				r.execConfig, r.pendingPin = c.previewProgram(ctx, r.unit.ID, previews[r.unit.ID])
				program = r.execConfig
			}
			if !pinnedProgramFits(lf, program, opts, r.unit.DeadlineSeconds) {
				// The leaf may have changed between staging and first dispatch.
				// This volunteer cannot run the selected program.
				c.releaseInMem(r.unit.ID, volunteerID)
				continue
			}
		}
		if ctx.Err() != nil {
			c.releaseInMem(r.unit.ID, volunteerID)
			continue
		}
		if r.enqueue && (r.pendingPin != nil || lf.ValidationConfig.HomogeneousRedundancy) {
			r.confirm, r.enqueue = true, false
		}
		if r.enqueue && !c.enqueueCheckedCopy(r.unit, volunteerID, opts.HostID) {
			continue
		}
		final = append(final, r)
	}
	final, refused := c.confirmReservations(ctx, final, volunteerID, opts)
	// A retained candidate follows only a committed selection. A refusal,
	// canceled request, or concurrent edit must leave it free to change.
	for _, r := range final {
		if p := r.execConfig; p != nil && r.followUp != nil {
			c.mu.Lock()
			*r.followUp = leaf.ExecutionConfig{
				Runtime: p.Runtime, Binaries: p.Binaries, GPURequired: p.GPURequired, GPUType: p.GPUType,
				MaxMemoryMB: p.MaxMemoryMB, RscFpopsEst: p.RscFpopsEst,
			}
			// Like the SQL refill, retain only the file requirement here.
			if len(p.SharedArtifacts) != 0 {
				r.followUp.SharedArtifacts = []leaf.SharedArtifact{{}}
			}
			c.mu.Unlock()
		}
	}
	if len(final) == 0 && !sendStamp.IsZero() {
		c.mu.Lock()
		if c.lastHandOut[hostKey] == sendStamp {
			delete(c.lastHandOut, hostKey)
		}
		c.mu.Unlock()
	}
	if drained || len(refused) > 0 {
		c.signalRefill()
	}
	if len(final) == 0 && len(refused) > 0 && skip == nil && ctx.Err() == nil && c.readyLen() > 0 {
		return c.handOut(ctx, volunteerID, opts, n, refused)
	}
	// The machine's count once this reply's units are counted (a hand-out the fallback made
	// is in it, a voided one is not), stated on the reply beside the cap it was held to.
	held := c.inflightFor(hostKey)
	// TB-38 (1): every accepted hand-out is one Info line per unit carrying the
	// identifying triple (unit, leaf, volunteer) plus the requesting machine and the
	// reservation window — the head-side record that this unit left for that machine.
	// Volume is bounded by real dispatch rate (≈ results accepted, already Info). This
	// used to be a Debug-only per-call summary, which is why TB-35's claimless serving
	// was provable only from the client's receipts plus absent DB rows.
	for _, r := range final {
		c.logger.Info("hand-out",
			"work_unit_id", r.unit.ID,
			"leaf_id", r.unit.LeafID,
			"volunteer_id", volunteerID,
			"host_id", hostKey,
			"reserved_until", *r.unit.ReservedUntil)
	}
	// D-1: when nothing was handed out, the per-reason reject tally that explains it.
	// Guarded behind an Enabled check so the steady-state hot path allocates nothing
	// when Debug is disabled (the production default).
	if c.logger.Enabled(context.Background(), slog.LevelDebug) {
		if taken == 0 {
			attrs := make([]any, 0, 4+2*numRejectReasons)
			attrs = append(attrs, "volunteer_id", volunteerID, "ready_len", readyLen)
			for r := rejectReason(1); r < numRejectReasons; r++ {
				if rejects[r] > 0 {
					attrs = append(attrs, r.String(), rejects[r])
				}
			}
			c.logger.Debug("hand-out empty: reject tally", attrs...)
		}
	}
	// TB-13 / TB-21 / TB-27: a machine handed nothing for a reason INVISIBLE TO IT gets a
	// WARN, throttled per machine, with the full tally so the mix is visible. At the client
	// every such refusal looks identical — an empty response — and on a production head the
	// tally above is Debug-only, so these left no trace at all and explaining one took a
	// database session. Six reasons qualify:
	//
	//   in-flight cap (TB-13)       — starved by work it is already charged for, or by stale
	//                                 claims it never returned; not an empty queue.
	//   capability mismatch (TB-21) — refused on a dimension the client may not be able to
	//                                 check. Disk and cores reach it only from a TB-15+ head,
	//                                 the three GPU dimensions only from a TB-21+ head, and an
	//                                 older client checks none of them however new the head is.
	//   benched / already-contributed (TB-27) — units refuse this ACCOUNT specifically: a
	//                                 recent failed copy benches it, or it already contributed
	//                                 a result. On a small fleet this is how a stranded unit
	//                                 presents, and it ran 10+ hours with zero head-side signal
	//                                 before this arm existed.
	//   account standing BENCHED    — the account gets no dispatch at all until the bench
	//                                 lapses or an operator clears it.
	//   infeasible deadline         — by the account's stored benchmark (whichever of its
	//                                 machines registered last), the unit cannot finish before
	//                                 its deadline. At Debug only, this refusal used to leave
	//                                 no Info trace.
	//
	// The machine's advertised budgets are logged alongside, because the whole diagnostic is
	// "which of these is below what some leaf asked for" and reading them out of the database
	// was the expensive half.
	//
	// The tally counts only the request's own scope (eligibleLocked checks the leaf filters
	// first), so these reasons are about the leaves the machine asked for. The throttle is
	// consulted only once a reason qualifies: an empty answer that writes nothing must not
	// spend the machine's window and hide a genuine WARN a request later.
	qualifies := rejects[rejectInflightCap] > 0 || rejects[rejectCapabilityMismatch] > 0 ||
		rejects[rejectBenched] > 0 || rejects[rejectAlreadyContributed] > 0 ||
		rejects[rejectStandingBenched] > 0 || rejects[rejectInfeasibleDeadline] > 0
	if taken == 0 && qualifies && c.noteStarved(hostKey) {
		attrs := make([]any, 0, 20+2*numRejectReasons)
		attrs = append(attrs,
			"volunteer_id", volunteerID,
			"host_id", hostKey,
			"inflight", held,
			"inflight_cap", opts.MaxInflightPerVolunteer,
			"ready_len", readyLen,
			// TB-38 (2): the request's own inputs — what the machine ASKED for — next
			// to the tallies that answer it. Without the leaf filter here, "did this
			// client ask narrowly (a client bug) or broadly" was unanswerable from the
			// head log at all (the 2026-08-01 starved-backfill case).
			"requested", n,
			"leaf_ids", opts.LeafIDs,
			"blocked_leaf_ids", opts.BlockedLeafIDs)
		if fallbackOutcome != "" {
			// What the database said when asked for this requester directly: whether a
			// refused_already_contributed as large as ready_len means the account has done
			// everything, or only everything the pool holds.
			attrs = append(attrs, "requester_fallback", fallbackOutcome)
		}
		if rejects[rejectCapabilityMismatch] > 0 {
			attrs = append(attrs,
				"max_cpu_cores", opts.MaxCPUCores,
				"max_memory_mb", opts.MaxMemoryMB,
				"host_max_cpu_cores", opts.HostMaxCPUCores,
				"host_max_memory_mb", opts.HostMaxMemoryMB,
				"max_disk_mb", opts.MaxDiskMB,
				"has_gpu", opts.HasGPU,
				"max_gpu_vram_mb", opts.MaxGPUVRAMMB,
				"gpu_vendors", opts.GPUVendors,
				"available_runtimes", opts.AvailableRuntimes)
		}
		// Tally keys are prefixed here: "inflight_cap" as a reject reason would otherwise
		// collide with the machine's cap value above, and a refusal COUNT reading as a cap
		// is exactly the kind of ambiguity an operator does not need mid-incident.
		for r := rejectReason(1); r < numRejectReasons; r++ {
			if rejects[r] > 0 {
				attrs = append(attrs, "refused_"+r.String(), rejects[r])
			}
		}
		var msg string
		switch {
		case rejects[rejectInflightCap] > 0:
			msg = "no work handed out: machine is at its own in-flight cap " +
				"(copies it already holds, or stale claims it never returned)"
		case rejects[rejectCapabilityMismatch] > 0:
			msg = "no work handed out: no leaf fits this machine's advertised capabilities " +
				"(compare the budgets logged here against the leafs' resource_requirements)"
		case rejects[rejectStandingBenched] > 0:
			msg = "no work handed out: this account is BENCHED (standing)"
		case rejects[rejectInfeasibleDeadline] > 0:
			msg = "no work handed out: by the account's stored benchmark, the requested units cannot " +
				"finish before their deadlines (rsc_fpops_est / benchmark > deadline_seconds; the " +
				"benchmark is whichever machine registered last)"
		default:
			msg = "no work handed out: the requested units refuse this account specifically " +
				"(a recent failed copy benches it, or it already contributed a result — see the refused_* tally)"
		}
		c.logger.Warn(msg, attrs...)
	}
	return final, drained, handOutReply{
		noWorkReply: noWork, inflightCap: opts.MaxInflightPerVolunteer, inflightHeld: held,
		missingSharedArtifacts: noWorkScope != noWorkScopeNone && rejects[rejectSharedArtifacts] > 0,
	}
}

// enqueueCheckedCopy publishes the write only after the program has been
// checked. Purging an earlier queued write would race the background flusher.
func (c *dispatchCache) enqueueCheckedCopy(unit *workunit.WorkUnit, volunteer types.ID, host *types.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	hold, ok := c.reservedInMem[unit.ID][volunteer]
	if !ok || !hold.confirming || !hold.reservedUntil.Equal(*unit.ReservedUntil) {
		return false // invalidated while loading the pin
	}
	hold.confirming = false
	c.reservedInMem[unit.ID][volunteer] = hold
	if unit.SpotCheck {
		c.pendingSpotChecks = append(c.pendingSpotChecks, spotCheckWrite{
			workUnitID: unit.ID, volunteerID: volunteer, hostID: host, reservedUntil: hold.reservedUntil,
		})
	} else {
		c.pendingWrites = append(c.pendingWrites, workunit.FlushReservation{
			WorkUnitID: unit.ID, VolunteerID: volunteer, HostID: host, ReservedUntil: hold.reservedUntil,
			DeadlineSeconds: unit.DeadlineSeconds,
		})
	}
	return true
}

// noteStarved reports whether the no-work WARN should be emitted for this machine now,
// stamping the machine's clock when it returns true. One line per starveLogInterval per
// machine. Call it only once the WARN is otherwise due, because a true answer spends the
// machine's window.
func (c *dispatchCache) noteStarved(hostKey types.ID) bool {
	now := c.now()
	c.starveMu.Lock()
	defer c.starveMu.Unlock()
	if last, ok := c.lastStarveLog[hostKey]; ok && now.Sub(last) < starveLogInterval {
		return false
	}
	c.lastStarveLog[hostKey] = now
	return true
}

// inflightFor returns a machine's current in-flight count (for the reply and the starvation
// WARN).
func (c *dispatchCache) inflightFor(hostKey types.ID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight[hostKey]
}

// rejectReason explains why eligibleLocked refused a candidate for a volunteer. It
// is the per-candidate answer to "why did this volunteer get zero work": HandOut
// tallies these across the ready-pool scan and, when nothing was handed out, logs the
// non-zero counts. The iota order has no meaning beyond being a stable array index.
type rejectReason int

const (
	rejectNone               rejectReason = iota // eligible (handed out)
	rejectRedundancyFull                         // redundancy headroom exhausted (db active + in-mem holders)
	rejectHolderCap                              // concurrent in-mem holder cap reached
	rejectSelfHeld                               // volunteer already holds an in-mem copy of this unit
	rejectAlreadyContributed                     // volunteer already contributed (distinctness)
	rejectBenched                                // volunteer benched (post-failure cooldown)
	rejectInflightCap                            // per-volunteer inflight cap reached
	rejectLeafFilter                             // unit's leaf not in the requested LeafIDs
	rejectBlockedLeaf                            // unit's leaf is blocked for this volunteer
	rejectHRClassMismatch                        // unit pinned to a different hardware class
	rejectLeafNotCached                          // leaf metadata not yet warmed
	rejectLeafNotPublic                          // non-PUBLIC leaf, requester did not pin it by id (PB-38)
	rejectLeafSnapshotStale                      // leaf snapshot over-TTL/invalidated; not trusted as PUBLIC for an un-pinned requester (PB-38b)
	rejectCapabilityMismatch                     // volunteer capabilities do not fit the leaf
	rejectSharedArtifacts                        // this request lacks shared file support
	rejectInfeasibleDeadline                     // host too slow to finish this unit before its deadline
	rejectTrustReserved                          // untrusted requester; unit's last slots reserved for trusted subjects
	rejectStandingBenched                        // requester's account is BENCHED (no dispatch until the bench lapses)
	rejectCorrelationGroup                       // requester subject or host already active/completed on another unit in correlation_group
	numRejectReasons                             // sentinel: count of reasons (tally array size)
)

// String returns the canonical field-key form for a reject reason, used as the slog
// key in HandOut's "reject tally" line.
func (r rejectReason) String() string {
	switch r {
	case rejectNone:
		return "eligible"
	case rejectRedundancyFull:
		return "redundancy_full"
	case rejectHolderCap:
		return "holder_cap"
	case rejectSelfHeld:
		return "self_held"
	case rejectAlreadyContributed:
		return "already_contributed"
	case rejectBenched:
		return "benched_cooldown"
	case rejectInflightCap:
		return "inflight_cap"
	case rejectLeafFilter:
		return "leaf_filter"
	case rejectBlockedLeaf:
		return "blocked_leaf"
	case rejectHRClassMismatch:
		return "hr_class_mismatch"
	case rejectLeafNotCached:
		return "leaf_not_cached"
	case rejectLeafNotPublic:
		return "leaf_not_public"
	case rejectLeafSnapshotStale:
		return "leaf_snapshot_stale"
	case rejectCapabilityMismatch:
		return "capability_mismatch"
	case rejectSharedArtifacts:
		return "shared_artifacts"
	case rejectInfeasibleDeadline:
		return "infeasible_deadline"
	case rejectTrustReserved:
		return "trust_reserved"
	case rejectStandingBenched:
		return "standing_benched"
	case rejectCorrelationGroup:
		return "correlation_group"
	default:
		return "unknown"
	}
}

// eligibleLocked re-checks every per-requester predicate in memory against the
// cached candidate. Ported verbatim from FindNextAssignable's SQL. Caller holds mu.
// It returns whether the candidate is eligible and, when not, the specific
// rejectReason so HandOut can tally why a volunteer was handed nothing. Callers that
// do not need the reason discard the second value.
//
// The distinctness rules (self-held copy, already-contributed) are per-PRINCIPAL: each
// of a unit's N redundant results must come from a distinct trust SUBJECT, so two
// volunteer rows sharing one live DID (one principal) never both hold or contribute to
// the same unit — validation counts them as one, so a second copy only wastes compute.
// The post-failure cooldown ("benched") and the per-machine in-flight cap deliberately
// stay keyed on the account / host, not the subject: they are reliability / metering
// signals, not corroboration distinctness.
//
// volunteerID is the ACCOUNT (the key for redundancy headroom release bookkeeping and the
// per-account post-failure cooldown). hostKey is the requesting MACHINE's effective host
// id (the key for the in-flight cap, per-machine by TODO #19) — distinct so a user's rig
// and laptop get independent in-flight budgets. The requester's SUBJECT (for distinctness)
// is resolved from opts via requesterSubject.
//
// The request's own scope is checked FIRST. A candidate must pass every check to be
// handed out, so the order changes only which reason a refused candidate is tallied
// under, never whether it is refused (none of these checks has a side effect). What the
// order decides is what HandOut's empty-answer WARN reports: a unit of a leaf the request
// did not name is out of scope and counts as leaf_filter / blocked_leaf, not as "this
// account already contributed" or "this machine is at its cap" — reasons the request
// never met, which named a cause for an empty answer that no cap or account change could
// have served.
func (c *dispatchCache) eligibleLocked(volunteerID, hostKey types.ID, opts workunit.AssignmentOptions, cand candidate) (bool, rejectReason) {
	uid := cand.unit.ID
	leafID := cand.unit.LeafID
	subject := requesterSubject(volunteerID, opts)

	// Leaf-id filter (preferred leafs) and blocked-leaf filter.
	if len(opts.LeafIDs) > 0 && !containsID(opts.LeafIDs, leafID) {
		return false, rejectLeafFilter
	}
	if containsID(opts.BlockedLeafIDs, leafID) {
		return false, rejectBlockedLeaf
	}

	// Redundancy bounds, enforced by TWO checks that key on DIFFERENT numbers by design:
	//   (1) COVERAGE (corroboration): only COUNTABLE copies close a unit's redundancy need
	//       (account standing, BG-24b). The countable coverage is the RAW db seed minus its
	//       non-countable portion (cand.probationCoverage — non-OK live holders + non-OK
	//       pending results at refill) PLUS the in-memory holders whose ACCOUNT standing is
	//       OK (countableHoldersLocked). A unit whose copies are all held by neutralized
	//       accounts has zero countable coverage, so a fresh OK requester still finds
	//       headroom — full replication FORCED around neutralized results. Mirrors the SQL
	//       countableCoverageSQL headroom. With an all-OK population it reduces to
	//       dbActiveCount + len(holders), byte-for-byte today's arithmetic.
	//   (2) CONCURRENCY cap (RAW, standing-agnostic): at most inMemHolderCap() ==
	//       effectiveRedundancy DISTINCT holders may hold this unit AT ONCE regardless of
	//       standing — it bounds simultaneous work/compute, NOT corroboration coverage, so a
	//       neutralized holder still occupies a concurrency slot. (Forced replication happens
	//       over TIME: as a neutralized copy completes or lapses its slot frees and the
	//       refiller re-stages the unit for a fresh OK volunteer — the coverage bound above,
	//       not this cap, is what keeps it dispatchable.)
	holders := c.reservedInMem[uid]
	countableCoverage := cand.dbActiveCount - cand.probationCoverage + c.countableHoldersLocked(holders)
	if countableCoverage < 0 {
		countableCoverage = 0 // defensive: snapshot skew can never push coverage below zero
	}
	if countableCoverage >= cand.effectiveRedundancy {
		return false, rejectRedundancyFull
	}
	if len(holders) >= cand.inMemHolderCap() {
		return false, rejectHolderCap
	}
	// Trusted-corroborator reservation: a unit whose leaf requires K TRUSTED
	// corroborators keeps its LAST slots reserved for trusted subjects, so an UNTRUSTED
	// volunteer cannot consume a slot the quorum still needs a trusted result to fill. This
	// is the in-memory mirror of the SQL reservation the landing writes enforce.
	//
	// Gate-off fast path: when the leaf resolves no trusted requirement (effectiveTrustK ==
	// 0 — the head trust gate is disabled, or the leaf asks for no trusted corroborators)
	// the whole block is skipped, so a non-trust deployment does ZERO extra work here and
	// behaves byte-for-byte as before.
	//
	// With K > 0: the requester is TRUSTED iff its CURRENT snapshot score meets the leaf's
	// floor, and a trusted requester is NEVER blocked by the reservation (it can fill a
	// reserved slot itself). An UNTRUSTED requester is refused iff handing it this copy
	// would leave too few of the unit's remaining slots for the trusted results the quorum
	// still requires:
	//     countableCoverage + 1 + max(0, K - trustedPresent) > effectiveRedundancy
	// using the SAME countable coverage as the redundancy bound above (account standing,
	// BG-24b: a neutralized copy/result covers nothing, so it must not be counted here
	// either) and trustedPresent the number of DISTINCT trusted-AND-countable subjects
	// already counting toward the unit (see trustedPresentLocked). Below that bound an
	// untrusted copy still leaves room for the outstanding trusted results, so it is admitted.
	//
	// STALENESS: trustScores / standingSnapshot are TTL snapshots refreshed off the hot path
	// on the refill cadence (never a DB read under mu). A stale verdict is self-correcting —
	// the SQL landing re-checks the reservation against fresh scores/standing (the #86
	// precedent) — so it costs at most a voided hand-out (a copy the landing then refuses) or
	// a briefly withheld slot, never a wrong acceptance into a trusted subject's place.
	if cand.effectiveTrustK > 0 {
		if c.trustScores[subject] < cand.effectiveTrustFloor {
			reservedForTrusted := cand.effectiveTrustK - c.trustedPresentLocked(cand)
			if reservedForTrusted < 0 {
				reservedForTrusted = 0
			}
			if countableCoverage+1+reservedForTrusted > cand.effectiveRedundancy {
				return false, rejectTrustReserved
			}
		}
	}
	// Self-exclusion (per PRINCIPAL): never hand this requester a unit any of whose current
	// in-memory holders shares its trust subject — the requester's own account, or another
	// of its devices under the same live DID (one principal cannot corroborate itself). The
	// holder map stays keyed on the account for release bookkeeping, so the check scans the
	// holders (at most redundancy of them, trivially cheap) comparing subjects. The direct
	// account-key check stays IN ADDITION to the subject scan: a hold's subject is a
	// hand-out-time snapshot that can lag a mid-process bind/revoke, but the account key
	// cannot — the requester's own live hold must be refused no matter how its subject has
	// since moved.
	if _, held := holders[volunteerID]; held {
		return false, rejectSelfHeld
	}
	for _, hc := range holders {
		if hc.subject == subject {
			return false, rejectSelfHeld
		}
	}
	// Distinctness (per PRINCIPAL): never hand this requester a unit its subject already
	// contributed to — a live copy held elsewhere or an already-submitted (still-PENDING)
	// result, by any device of the same principal. Each of a unit's N redundant results
	// must come from a DISTINCT subject; without this a unit re-queued for corroboration is
	// re-handed to its own prior submitter (or that submitter's other device), which can
	// only run it and have the duplicate result rejected. The DB reservation is the
	// authoritative gate; this avoids the wasted hand-out entirely.
	if _, did := cand.contributors[subject]; did {
		return false, rejectAlreadyContributed
	}
	// Cross-unit correlation_group separation (TI-36 widened): never hand this requester
	// a unit when its principal subject OR effective host holds an active or completed
	// copy (or pending/agreed result) on any other unit sharing the same non-empty
	// correlation_group. Mirrors correlationGroupGuardSQL across all SQL gates.
	if c.excludedByCorrelationGroupLocked(cand, subject, hostKey) {
		return false, rejectCorrelationGroup
	}
	// Post-failure cooldown: a volunteer whose recent copy of this unit timed out or was
	// abandoned is benched for ~one deadline so a fresh volunteer gets first crack. Keyed on
	// the ACCOUNT, not the subject, by design — the cooldown is a per-account reliability
	// signal (this account's copy failed), not corroboration distinctness.
	//
	// The bench is TIMED and carries the pool-exhausted fallback (PB-9): it refuses only
	// while its window is live, and even then it yields once the fallback grace has passed
	// with the unit still uncovered (zero live coverage — nobody fresh took it), mirroring
	// the SQL cooldown gate so the in-memory snapshot can never out-live it and strand a
	// small pool. Exhaustion is judged on the in-memory holders ONLY — never on
	// dbActiveCount, a refill-time snapshot that is not refreshed while the candidate
	// stays staged (rejected candidates stay in ready and refill excludes staged ids), so
	// folding it in froze `exhausted` at its staging-time value and turned the fallback
	// grace into the full leaf deadline for every benched account (TB-26). The holders-only
	// arm can err ADMITTING (the unit may still hold live coverage this replica did not
	// hand out, or a PENDING result), but the SQL landing re-checks the cooldown
	// authoritatively — a wrong admit costs one voided hand-out and a voidBenchTTL
	// re-bench, the same self-correction the trust-score staleness above relies on. Erring
	// the other way has no correction: the refused request never reaches the SQL.
	if e, benched := cand.benched[volunteerID]; benched {
		now := c.now()
		exhausted := len(holders) == 0 && now.After(e.fallbackAt)
		if now.Before(e.until) && !exhausted {
			return false, rejectBenched
		}
	}
	// Account standing — BENCHED requester (BG-24b): an account the head has BENCHED gets NO
	// dispatch at all until its bench lapses. The per-ACCOUNT standing twin of the per-unit
	// cooldown just above (both are "this requester may not take work right now"), keyed on
	// the account like the cooldown and read from the TTL standing snapshot. Only a LIVE
	// bench refuses — effectiveStandingLocked resolves an expired bench to PROBATION, and a
	// PROBATION account is still dispatched (its results simply never corroborate; the
	// coverage/reservation arithmetic above and the in-flight floor neutralize it instead).
	// Absent snapshot / nil dep ⇒ OK ⇒ inert, so a non-standing deployment is unchanged.
	if c.effectiveStandingLocked(volunteerID) == volunteer.StandingBenched {
		return false, rejectStandingBenched
	}
	// Per-MACHINE inflight cap (TODO #19): a user's beefy rig is not throttled to its
	// laptop's share — each host has its own live-copy budget. Keyed on hostKey, which is
	// the account id in the per-account fallback (so the cap is unchanged for a volunteer
	// that reports no host).
	if opts.MaxInflightPerVolunteer > 0 && c.inflight[hostKey] >= opts.MaxInflightPerVolunteer {
		return false, rejectInflightCap
	}
	// Homogeneous Redundancy: once a unit is pinned to a hardware class, only volunteers
	// of that SAME class may take a copy (so redundant results are bit-comparable).
	// Unpinned units (hr_class == nil, incl. every non-HR leaf) are unconstrained.
	if cand.unit.HRClass != nil && *cand.unit.HRClass != "" && *cand.unit.HRClass != opts.HRClass {
		return false, rejectHRClassMismatch
	}
	// Capability fit against the cached leaf metadata.
	lf, leafFresh := c.peekLeafFresh(leafID)
	if lf == nil {
		// Leaf not yet cached: be conservative and skip; the next refill / a warmed
		// cache lets it through. (getLeaf is not called under mu to avoid a DB touch
		// while locked.)
		return false, rejectLeafNotCached
	}
	// Visibility gate (PB-38), the in-memory mirror of the SQL selection predicate: a
	// non-PUBLIC (UNLISTED/PRIVATE) leaf's units go ONLY to a requester that named the
	// leaf explicitly in its leaf filter — the pin-by-id opt-in. The global refill no
	// longer stages non-PUBLIC leafs, but a LEAF-SCOPED refill (for a pinned requester)
	// stages them into the SHARED ready pool, so without this check an any-leaf
	// requester could still be handed a hidden leaf's unit out of that pool. Matched on
	// the two explicit hidden values (not != PUBLIC) so a sparsely-built snapshot with
	// a zero-value Visibility stays eligible — the DB column is NOT NULL DEFAULT
	// 'PUBLIC', so a warmed production leaf is never empty.
	//
	// The gate is FAIL-SAFE against snapshot staleness (PB-38b, PB-16 closeout #2 R1):
	// a snapshot older than leafSnapshotTTL (or invalidated by a leaf mutation — see
	// InvalidateLeaf) is NOT trusted to say PUBLIC, because nothing guarantees it still
	// reflects the leaf's visibility — the live leak handed UNLISTED units to any-leaf
	// volunteers 95 s after a flip precisely because this read trusted an aged PUBLIC
	// snapshot. An un-pinned requester is therefore refused on a stale snapshot; the
	// error costs one refused candidate until the off-hot-path refresh (the TTL-aware
	// warmLeaf at staging, or the refiller tick's refreshStaleLeafSnapshots, both a
	// bounded DB read under the maintenance admission budget) restores fresh truth —
	// never a hidden unit handed to a requester that did not pin it. A PINNED requester
	// is exempt from both checks: naming the leaf id is the opt-in, valid whatever the
	// visibility, so pinned dispatch never degrades on an aged snapshot (making hidden-
	// ness sticky here would just re-create the PB-16 starvation).
	if !containsID(opts.LeafIDs, leafID) {
		if lf.Visibility == leaf.VisibilityUnlisted || lf.Visibility == leaf.VisibilityPrivate {
			return false, rejectLeafNotPublic
		}
		if !leafFresh {
			return false, rejectLeafSnapshotStale
		}
	}
	program := cand.program
	if program == nil || program.Runtime == "" {
		program = &lf.ExecutionConfig
	}
	if why := programMismatch(lf.ResourceRequirements, program, opts); why != rejectNone {
		return false, why
	}
	// Feasibility-at-dispatch: don't hand this host a unit its measured benchmark says
	// it can't finish before the deadline — the head re-offers it to a faster volunteer
	// instead of this host burning the whole deadline window on a run that the runtime
	// would kill at the timeout. Skipped (feasible) when any input is unknown. Mirrors
	// the SQL gate in FlushReservations/ReserveCopy/FindNextAssignable.
	if !workunit.FeasibleByDeadline(program.RscFpopsEst, opts.BenchmarkFPOPS, cand.unit.DeadlineSeconds) {
		return false, rejectInfeasibleDeadline
	}
	return true, rejectNone
}

// trustedPresentLocked returns how many DISTINCT trusted subjects already count toward
// cand's trusted-corroborator quorum, the trustedPresent term of eligibleLocked's
// reservation gate. It unions three sources, deduped by subject string:
//
//	(a) cand.trustedContributors — the refill-time snapshot of contributor subjects that
//	    counted trusted then (a live holder by its score, a PENDING author by its STAMPED
//	    submission-time score). FROZEN: these are taken as-is and never re-scored, because a
//	    pending author's verdict counts its stamped score, so re-scoring it against a later
//	    current value would diverge from what validation will actually credit.
//	(b) the current in-memory holds (heldCopy.subject) whose CURRENT snapshot score meets
//	    the floor AND whose ACCOUNT's current standing is OK — post-refill live copies,
//	    evaluated live. A neutralized (PROBATION/BENCHED) holder cannot corroborate, so it is
//	    not trusted-present even if its subject scores above the floor (account standing,
//	    BG-24b) — the live-arm twin of the standing filter now in trustedContributorSubjectsSQL.
//	(c) cand.runStartedSubjects — subjects converted from a hold to a RUNNING copy after
//	    staging (onRunStart), also post-refill live copies, evaluated by CURRENT score the
//	    same way as (b). Kept apart from (a) precisely so a refill-time pending author is
//	    never swept into the live-scored set. UNLIKE (a) and (b), arm (c) is deliberately NOT
//	    standing-filtered (BG-24b): runStartedSubjects are bare subject strings with no
//	    account id to resolve against the standing snapshot. The error direction is bounded
//	    and safe — a neutralized run-started subject can only OVER-count trusted_present,
//	    which makes the in-memory reservation verdict slightly MORE permissive (it may admit
//	    an untrusted requester the reservation would otherwise withhold), and that
//	    self-corrects at the standing-filtered SQL landing (a voided hand-out at worst — the
//	    #86/#87 staleness class), never a wrong LANDED copy. Tightening it would require
//	    stamping account ids onto run-started entries; evaluated and skipped as net-new
//	    coupling for a stale-tolerant optimization.
//
// Caller holds mu (it reads reservedInMem and the trust-score / standing snapshots). Only
// reached for a candidate with effectiveTrustK > 0, so the map allocation stays off the
// gate-off path.
func (c *dispatchCache) trustedPresentLocked(cand candidate) int {
	floor := cand.effectiveTrustFloor
	present := make(map[string]struct{}, len(cand.trustedContributors)+len(cand.runStartedSubjects))
	for s := range cand.trustedContributors {
		present[s] = struct{}{}
	}
	for acct, hc := range c.reservedInMem[cand.unit.ID] {
		if hc.subject != "" && c.trustScores[hc.subject] >= floor &&
			c.effectiveStandingLocked(acct) == volunteer.StandingOK {
			present[hc.subject] = struct{}{}
		}
	}
	for s := range cand.runStartedSubjects {
		if c.trustScores[s] >= floor {
			present[s] = struct{}{}
		}
	}
	return len(present)
}

// effectiveStandingLocked resolves the requester/holder ACCOUNT's CURRENT effective standing
// (BG-24b) from the TTL snapshot. Caller holds mu. An account ABSENT from the snapshot is OK
// (the snapshot carries only the non-OK minority); a present entry is resolved through
// volunteer.EffectiveStanding against now() so a live bench reads BENCHED, an EXPIRED bench
// reads PROBATION, and a stored probation reads PROBATION. A nil snapshot (dep unwired /
// never refreshed) ⇒ everyone OK, so every standing gate is inert.
func (c *dispatchCache) effectiveStandingLocked(accountID types.ID) string {
	e, ok := c.standingSnapshot[accountID]
	if !ok {
		return volunteer.StandingOK
	}
	return volunteer.EffectiveStanding(e.Standing, e.BenchedUntil, c.now())
}

// countableHoldersLocked returns how many of the given in-memory holders CORROBORATE — i.e.
// whose ACCOUNT's current effective standing is OK (BG-24b). A holder held by a
// PROBATION/BENCHED account occupies a concurrency slot but does not cover redundancy, so
// eligibleLocked's COVERAGE bound counts only these; the holder map keys on the ACCOUNT
// (volunteer id), exactly the standing snapshot's key. Caller holds mu. An empty / all-OK
// population makes this len(holders), so the coverage arithmetic reduces to today's.
func (c *dispatchCache) countableHoldersLocked(holders map[types.ID]heldCopy) int {
	n := 0
	for acct := range holders {
		if c.effectiveStandingLocked(acct) == volunteer.StandingOK {
			n++
		}
	}
	return n
}

// releaseInMem drops a single in-memory reservation (one holder) and decrements the
// volunteer's inflight count. Used to void a hand-out (flush conflict, un-buildable
// leaf) or on submit/abandon.
func (c *dispatchCache) releaseInMem(unitID, volunteerID types.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseInMemLocked(unitID, volunteerID)
}

func (c *dispatchCache) releaseInMemLocked(unitID, volunteerID types.ID) {
	holders := c.reservedInMem[unitID]
	if holders == nil {
		return
	}
	hc, ok := holders[volunteerID]
	if !ok {
		return
	}
	delete(holders, volunteerID)
	if len(holders) == 0 {
		delete(c.reservedInMem, unitID)
	}
	// Decrement the count of the MACHINE that held this copy, not the account (TODO #19).
	if c.inflight[hc.hostID] > 0 {
		c.inflight[hc.hostID]--
		if c.inflight[hc.hostID] == 0 {
			delete(c.inflight, hc.hostID)
		}
	}
	c.uncountCorrLiveLocked(unitID, volunteerID, false)
	// MINOR: when an in-memory hold is VOIDED (flush conflict, un-buildable leaf, or
	// a buffered-abandon's ClearReservation), purge any STILL-QUEUED pending
	// reservation / spot-check write for this (unit, volunteer) so a late flush
	// cannot re-stamp a reservation onto a unit whose hold was just dropped (and, for
	// abandon, already requeued). Done under the same mu as the hold drop so there is
	// no window where the hold is gone but the queued write survives.
	c.purgePendingForLocked(unitID, volunteerID)
}

// voidNonLandedCopy reverses a hand-out the DB flush refused (FlushReservations returned the
// copy un-landed) and benches the volunteer on the still-staged candidate so the cache stops
// re-offering an un-reservable unit to the same volunteer.
//
// A flush conflict is usually the POST-FAILURE COOLDOWN — a recent EXPIRED/ABANDONED copy of
// this unit benches the volunteer for ~one deadline (FlushReservations / ReserveCopy enforce it
// authoritatively) — but can also be a live copy already held or redundancy already met. The
// ready candidate keeps its REFILL-TIME benched/contributor snapshot, taken BEFORE this
// rejection; eligibleLocked reads that snapshot, so without recording the rejection here HandOut
// re-offers the same unit to the same volunteer every tick. That is a tight LIVELOCK when the
// volunteer is the only one polling for the unit's leaf — e.g. a small (2-volunteer)
// redundancy=2 pool where one volunteer is benched: the unit still needs that volunteer's copy,
// the DB refuses it, and it is handed back, refused, and re-fetched forever (the volunteer burns
// its whole buffer on run-start-denied units). Marking it benched in memory makes eligibleLocked
// exclude the volunteer until the candidate is next re-staged with a fresh DB snapshot (which
// re-benches it if the cooldown still holds, or admits it once the cooldown has lapsed).
func (c *dispatchCache) voidNonLandedCopy(unitID, volunteerID types.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeCopyLocked(unitID, volunteerID, copyVoided)
}

// onCopyClosed drops one volunteer's in-memory hold after its copy row was closed —
// by AbandonWorkUnit, or by the fault monitor's deadline sweep (TB-82) — and benches
// the volunteer on the still-staged candidate with the window the fresh row now
// enforces (TB-40). The candidate's bench map is a refill-time snapshot, taken BEFORE
// this close existed, and it refreshes only on re-stage — which never happens while
// the candidate sits staged. So a bare release left eligibleLocked blind to the SQL
// cooldown the close just started: the closer's next poll (30–60 s later, squarely
// inside the window) was re-handed the same unit, the async reservation flush was
// refused, and the client — never told — buffered a phantom that died at run-start
// (~14 % of fleet slot starts on 2026-08-02). And a close the cache was never told
// about at all (the reaper's, before TB-82) left the hold in place for the life of
// the process: the unit stayed excluded from refill and its staged candidate
// counted a holder that no longer existed, so two units sat offered to nobody for
// 30 days until a restart. voidNonLandedCopy stays the backstop for refusals this
// replica did NOT perform (it learns of those only from the flush conflict, so it
// can only throttle blind); this path knows the honored outcome and its time, so it
// mirrors the SQL gate exactly — the per-outcome window, and the pool-exhausted
// fallback intact so a small pool still cannot strand.
//
// Every close benches (TB-81): a RETURNED give-back for its short re-offer throttle
// (that IS the give-back's only teeth, TB-35), any other outcome — EXPIRED, or
// ABANDONED whether or not the copy had started — for ~one deadline. The #59
// exemption that let an un-started ABANDONED bench nothing predates the give-back
// flag: the client now marks its graceful returns, so an un-started ABANDONED is a
// failure to start the unit, exactly what the SQL gate benches on.
//
// `returned` is what the close actually WROTE (workunit.ClosedCopy — the repo
// downgrades a mis-flagged give-back of a started copy to ABANDONED), so this stays
// in lockstep with the row the SQL gate will read.
func (c *dispatchCache) onCopyClosed(unitID, volunteerID types.ID, returned bool) {
	how := copyFailed
	if returned {
		how = copyReturned
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeCopyLocked(unitID, volunteerID, how)
}

// copyClose is how a copy ended, which decides the bench closeCopyLocked records.
type copyClose int

const (
	// copyReturned: closed RETURNED, an un-run give-back (the client's, or the held-copy
	// reconcile's for a buffered copy the machine no longer reports). The landing refuses the
	// closer the unit for the short re-offer window (workunit.ReturnedReofferCooldownSeconds).
	copyReturned copyClose = iota
	// copyFailed: closed EXPIRED or ABANDONED. The landing refuses the closer for about one
	// deadline.
	copyFailed
	// copyVoided: the landing write refused the hand-out, so no copy row exists and the cache
	// does not know the refusal's cause or time. The re-offer is throttled for voidBenchTTL:
	// the SQL landing stays the authoritative refusal, so on expiry the volunteer gets one
	// fresh offer, and a still-standing SQL refusal benches it right back here. fallbackAt
	// equals until, so no early pool-exhausted re-admission is attempted from a void.
	copyVoided
)

// closeCopyLocked is the dispatch cache's one close of a copy. Every path that ends a
// volunteer's copy of a unit (a give-back or abandon, the deadline reaper, the held-copy
// reconcile, a refused landing) comes here, so the cache's view of the copy ends the way the
// database's did: the volunteer's in-memory hold and its machine's in-flight count are dropped,
// and the still-staged candidate benches the volunteer for the window the SQL landing now
// enforces. The candidate's bench map is a refill-time snapshot that refreshes only on re-stage,
// which never happens while it sits staged, so without this record the cache re-offers the unit
// to the same volunteer on its next poll and the landing refuses the copy.
//
// A copy the candidate counts (a live copy at staging, or one run-started since) also stops
// counting: the closed row is neither a live copy nor a result, so the SQL landing no longer
// refuses its holder as having contributed, only for the cooldown. Without this the candidate
// went on refusing the holder as "already contributed" for as long as the unit stayed staged,
// past the bench and its pool-exhausted fallback, while the database would admit it.
//
// Copies closed with their whole unit (validation, an operator requeue, a dead letter) go
// through InvalidateWorkUnit or onUnitDone instead, which drop the candidate itself. The census
// test (copy_close_census_test.go) fails when a copy-closing statement's caller reaches neither.
// Caller holds mu.
func (c *dispatchCache) closeCopyLocked(unitID, volunteerID types.ID, how copyClose) {
	c.releaseInMemLocked(unitID, volunteerID)
	if how != copyVoided {
		c.uncountCorrLiveLocked(unitID, volunteerID, true)
	}
	for i := range c.ready {
		if c.ready[i].unit.ID != unitID {
			continue
		}
		// A void had no copy row, so it un-counts nothing.
		if how != copyVoided {
			c.ready[i].uncountLiveCopy(volunteerID)
		}
		var e benchEntry
		if how == copyVoided {
			expiry := c.now().Add(voidBenchTTL)
			e = benchEntry{until: expiry, fallbackAt: expiry}
		} else {
			e = benchEntryFor(c.now(), how == copyReturned, c.ready[i].unit.DeadlineSeconds)
		}
		if c.ready[i].benched == nil {
			c.ready[i].benched = make(map[types.ID]benchEntry)
		}
		// Keep whichever bench holds longest (benchSet's merge rule: the SQL gate refuses
		// while ANY arm refuses).
		if prev, ok := c.ready[i].benched[volunteerID]; ok {
			if prev.until.After(e.until) {
				e.until = prev.until
			}
			if prev.fallbackAt.After(e.fallbackAt) {
				e.fallbackAt = prev.fallbackAt
			}
		}
		c.ready[i].benched[volunteerID] = e
		return
	}
}

// uncountLiveCopy takes the account's live copy, closed without a result, out of the
// candidate's coverage: dbActiveCount (and probationCoverage when it was counted there),
// and its subject from contributors, trustedContributors and runStartedSubjects unless
// the subject still stands another way (a PENDING result, or another live copy under the
// same subject). A copy the candidate never counted changes nothing. Caller holds mu.
func (cand *candidate) uncountLiveCopy(account types.ID) {
	lc, counted := cand.liveCopies[account]
	if !counted {
		return
	}
	delete(cand.liveCopies, account)
	if cand.dbActiveCount > 0 {
		cand.dbActiveCount--
	}
	if lc.nonCountable && cand.probationCoverage > 0 {
		cand.probationCoverage--
	}
	if _, pending := cand.pendingContributors[lc.subject]; pending {
		return
	}
	for _, other := range cand.liveCopies {
		if other.subject == lc.subject {
			return
		}
	}
	delete(cand.contributors, lc.subject)
	delete(cand.trustedContributors, lc.subject)
	delete(cand.runStartedSubjects, lc.subject)
}

// purgePendingForLocked drops any queued reservation / spot-check write for
// (unitID, volunteerID) so a late flush cannot re-stamp a reservation onto a unit
// whose in-memory hold was just voided. Caller holds mu. (Forward-overlapping
// in-place compaction, the same safe pattern as FIX 1's tail-splice: the write
// cursor never overtakes the read cursor.)
//
// This closes the re-stamp window only for entries STILL QUEUED here; an entry
// already snapshotted into an in-flight flushBatch (copied under mu, written outside
// the lock) cannot be recalled. The buffered-abandon path no longer has that
// residual window at all: AbandonWorkUnit forces flushPendingFor first (PB-7), which
// drains the queues AND waits out any in-flight batch (PB-15) — and when that drain
// cannot complete within the shed budget (maintenance-semaphore saturation, PB-37)
// the abandon fails RETRYABLE before releasing the hold, so there is never anything
// in flight to re-stamp a released hold.
func (c *dispatchCache) purgePendingForLocked(unitID, volunteerID types.ID) {
	if len(c.pendingWrites) > 0 {
		w := c.pendingWrites[:0]
		for _, r := range c.pendingWrites {
			if r.WorkUnitID == unitID && r.VolunteerID == volunteerID {
				continue
			}
			w = append(w, r)
		}
		c.pendingWrites = w
	}
	if len(c.pendingSpotChecks) > 0 {
		s := c.pendingSpotChecks[:0]
		for _, r := range c.pendingSpotChecks {
			if r.workUnitID == unitID && r.volunteerID == volunteerID {
				continue
			}
			s = append(s, r)
		}
		c.pendingSpotChecks = s
	}
}

// hasInMemReservation reports whether the cache currently holds an in-memory
// reservation for (unitID, volunteerID) that has not yet been flushed/cleared. Used
// by StartWork to tolerate the flush race (Major 3): a unit handed out in memory but
// whose async reservation-write has not yet landed reads back as plain QUEUED with a
// NULL reserved_volunteer_id, so the DB precondition alone would wrongly reject the
// run-start. The in-memory hold is the authoritative source for "this volunteer
// reserved this unit," so StartWork consults it and proceeds.
func (c *dispatchCache) hasInMemReservation(unitID, volunteerID types.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	holders := c.reservedInMem[unitID]
	if holders == nil {
		return false
	}
	_, ok := holders[volunteerID]
	return ok
}

// flushPendingFor forces an immediate flush of the pending write queues (reservations
// AND spot-check landings) so a freshly handed-out reservation is durable in Postgres
// before StartWork's run-start transaction reads/Assigns the unit — or before an
// abandon closes it (PB-7). The CALLER already holds an admission slot, so this drains
// without re-acquiring (avoiding a self-deadlock when admissionCap == 1). It closes
// the flush race deterministically: after a TRUE return, a landed reservation is
// durable and an in-memory hold the flush could not land was voided, so the caller's
// subsequent checks fail closed. Unlike the pre-PB-15 version it also waits out any
// ticker flush batch already in flight — the window that made the old drain
// non-deterministic — and drains the spot-check queue, which the old version never
// touched (the unconditional spot-check variant of the same denial).
//
// Returns FALSE when ctx expired before everything pending had landed or voided
// (PB-37: reachable under maintenance-semaphore saturation, when the in-flight ticker
// batch the drain must wait out is itself blocked on the saturated maintenance slot).
// A false return means a write for the caller's (unit, volunteer) may STILL land after
// this returns — the caller must not take any branch that assumes the DB state is
// settled (StartWork's drop-the-unit denial, abandon's hold release); it should fail
// RETRYABLE instead so the outcome under saturation is deterministic.
func (c *dispatchCache) flushPendingFor(ctx context.Context) bool {
	return c.flushAllPendingHeld(ctx)
}

// onUnitDone evicts a unit from the in-memory ledger entirely (all holders) and
// decrements their inflight counts. Called when a unit completes / is abandoned /
// run-starts so the cache no longer counts it. Also removes it from the ready pool.
func (c *dispatchCache) onUnitDone(unitID types.ID) {
	c.mu.Lock()
	c.dropCorrelationUnitLocked(unitID)
	defer c.mu.Unlock()
	if holders := c.reservedInMem[unitID]; holders != nil {
		for _, hc := range holders {
			// Decrement the MACHINE that held the copy, not the account (TODO #19).
			if c.inflight[hc.hostID] > 0 {
				c.inflight[hc.hostID]--
				if c.inflight[hc.hostID] == 0 {
					delete(c.inflight, hc.hostID)
				}
			}
		}
		delete(c.reservedInMem, unitID)
	}
	for i := range c.ready {
		if c.ready[i].unit.ID == unitID {
			c.ready = append(c.ready[:i], c.ready[i+1:]...)
			break
		}
	}
}

// InvalidateWorkUnit drops every trace of a unit from this replica's in-memory
// dispatch state — its staged candidate (with the candidate's bench/contributor
// snapshots), every in-memory reservation hold (each release also purges any queued
// reservation/spot-check write for that holder), and nudges the refiller so the unit
// is re-staged from a FRESH DB snapshot.
//
// This is the operator-requeue hook (PB-9): requeue expires the unit's live copies in
// Postgres, but the HTTP handler previously had no way to reach this cache, so the
// staged candidate kept serving its stale refill-time bench/contributor sets and the
// in-memory holds kept the unit excluded from refill — an operator 200 OK that
// changed nothing about dispatch until the reconciler happened to catch up.
func (c *dispatchCache) InvalidateWorkUnit(unitID types.ID) {
	c.mu.Lock()
	c.dropCorrelationUnitLocked(unitID)
	if holders := c.reservedInMem[unitID]; holders != nil {
		for acct := range holders {
			c.releaseInMemLocked(unitID, acct)
		}
	}
	for i := range c.ready {
		if c.ready[i].unit.ID == unitID {
			c.ready = append(c.ready[:i], c.ready[i+1:]...)
			break
		}
	}
	c.mu.Unlock()
	c.signalRefill()
}

// onRunStart converts one volunteer's in-memory reservation hold into a RUNNING copy
// (the StartWork transaction set started_at on the copy row). The cache drops the
// reservation hold but KEEPS the volunteer's inflight count (the slot is still
// occupied, now by a live RUNNING copy the reconcile counts authoritatively).
//
// Per-copy dispatch: the WORK UNIT stays QUEUED while its copies run, so the cache
// keeps it staged for its REMAINING redundancy copies — it moves the run-started
// holder from the in-memory holder set into the candidate's dbActiveCount so the
// accounting is exact, and only evicts the unit once its redundancy is fully covered.
// A redundancy=1 unit (or one whose copies are now all accounted) is evicted.
func (c *dispatchCache) onRunStart(unitID, volunteerID types.ID) {
	// Resolve the account's cached identity before taking mu (same lock discipline as
	// HandOut): when no in-memory hold exists on this replica (e.g. recovered after a
	// restart), the run-started contributor still records the principal's true DID
	// subject rather than falling back to the per-row sentinel.
	subject := trust.SubjectForVolunteerID(volunteerID)
	if ident := c.peekIdentity(volunteerID); ident != nil && ident.trustSubject != "" {
		subject = ident.trustSubject
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	holders := c.reservedInMem[unitID]
	if holders != nil {
		if hc, ok := holders[volunteerID]; ok {
			if hc.subject != "" {
				subject = hc.subject
			}
			delete(holders, volunteerID)
			if len(holders) == 0 {
				delete(c.reservedInMem, unitID)
			}
		}
	}
	nonCountable := c.effectiveStandingLocked(volunteerID) != volunteer.StandingOK
	for i := range c.ready {
		if c.ready[i].unit.ID == unitID {
			if lc, counted := c.ready[i].liveCopies[volunteerID]; counted {
				// A copy that was already live when the unit was staged (reserved then,
				// starting now) is already in dbActiveCount and contributors, under the
				// subject the refill resolved; counting it again would cover the unit
				// twice for one copy.
				subject = lc.subject
				nonCountable = lc.nonCountable
			} else {
				// The run-started copy is now a live DB row: move it from the holder set
				// into dbActiveCount (and probationCoverage when the holder's current
				// effective standing is non-OK, matching countableLiveCopiesSQL) so
				// eligibleLocked still sees exact countable coverage.
				c.ready[i].dbActiveCount++
				if nonCountable {
					c.ready[i].probationCoverage++
				}
				// Record this principal as a contributor on the STAGED candidate. The unit
				// stays QUEUED while a redundancy>1 copy runs, so the candidate lingers in
				// the ready pool across this volunteer's submit (which does not meet
				// redundancy and so does not evict it). Its refill-time contributor snapshot
				// predates this run-start, so without recording it here the same subject
				// would become eligible again the moment its in-memory hold is released —
				// re-handed its own unit. Adding it now keeps the staged candidate's
				// distinctness correct. The copy is recorded by account so a close without a
				// result can take it out again (uncountLiveCopy).
				if c.ready[i].contributors == nil {
					c.ready[i].contributors = make(map[string]struct{})
				}
				c.ready[i].contributors[subject] = struct{}{}
				if c.ready[i].liveCopies == nil {
					c.ready[i].liveCopies = make(map[types.ID]liveCopy)
				}
				c.ready[i].liveCopies[volunteerID] = liveCopy{
					subject:      subject,
					nonCountable: nonCountable,
				}
			}
			// Trusted-corroborator reservation: also record this run-started subject as a
			// post-refill countable live copy so trustedPresentLocked can count it (evaluated
			// against the CURRENT score snapshot, like an in-memory hold — NOT frozen like the
			// refill-time contributors). Kept off the gate-off path: only tracked when the
			// candidate carries a trusted requirement and the holder's standing is OK.
			if c.ready[i].effectiveTrustK > 0 && !nonCountable {
				if c.ready[i].runStartedSubjects == nil {
					c.ready[i].runStartedSubjects = make(map[string]struct{})
				}
				c.ready[i].runStartedSubjects[subject] = struct{}{}
			}
			remainingHolders := c.reservedInMem[unitID]
			countableCoverage := c.ready[i].dbActiveCount - c.ready[i].probationCoverage + c.countableHoldersLocked(remainingHolders)
			if countableCoverage < 0 {
				countableCoverage = 0
			}
			if countableCoverage >= c.ready[i].effectiveRedundancy {
				// Countable redundancy fully covered: drop it from ready (the refiller
				// re-stages it if a copy later times out and frees a slot).
				c.ready = append(c.ready[:i], c.ready[i+1:]...)
			}
			break
		}
	}
}

// onCopySubmitted promotes one volunteer's copy on a still-QUEUED (partial-quorum) unit
// from a live copy into a durable PENDING result contributor. When SubmitResult commits a
// PENDING result that does not yet complete the unit, the unit remains staged in ready;
// promoting the copy out of liveCopies into pendingContributors ensures a subsequent stray
// or sibling-device copy close (uncountLiveCopy) can never un-count a submitted result.
func (c *dispatchCache) onCopySubmitted(unitID, volunteerID types.ID, subject string, trustScoreAtSubmit int, nonCountable bool) {
	if subject == "" {
		subject = trust.SubjectForVolunteerID(volunteerID)
		if ident := c.peekIdentity(volunteerID); ident != nil && ident.trustSubject != "" {
			subject = ident.trustSubject
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	hadHold := false
	if holders := c.reservedInMem[unitID]; holders != nil {
		if hc, ok := holders[volunteerID]; ok {
			hadHold = true
			if subject == "" && hc.subject != "" {
				subject = hc.subject
			}
			delete(holders, volunteerID)
			if len(holders) == 0 {
				delete(c.reservedInMem, unitID)
			}
			if c.inflight[hc.hostID] > 0 {
				c.inflight[hc.hostID]--
				if c.inflight[hc.hostID] == 0 {
					delete(c.inflight, hc.hostID)
				}
			}
		}
	}
	for i := range c.ready {
		if c.ready[i].unit.ID != unitID {
			continue
		}
		if lc, counted := c.ready[i].liveCopies[volunteerID]; counted {
			delete(c.ready[i].liveCopies, volunteerID)
			if nonCountable && !lc.nonCountable {
				c.ready[i].probationCoverage++
			} else if !nonCountable && lc.nonCountable && c.ready[i].probationCoverage > 0 {
				c.ready[i].probationCoverage--
			}
			stillRunningSameSubject := false
			for _, other := range c.ready[i].liveCopies {
				if other.subject == lc.subject && !other.nonCountable {
					stillRunningSameSubject = true
					break
				}
			}
			if !stillRunningSameSubject {
				delete(c.ready[i].runStartedSubjects, lc.subject)
			}
		} else if hadHold {
			c.ready[i].dbActiveCount++
			if nonCountable {
				c.ready[i].probationCoverage++
			}
		}
		if c.ready[i].pendingContributors == nil {
			c.ready[i].pendingContributors = make(map[string]struct{})
		}
		c.ready[i].pendingContributors[subject] = struct{}{}
		if c.ready[i].contributors == nil {
			c.ready[i].contributors = make(map[string]struct{})
		}
		c.ready[i].contributors[subject] = struct{}{}
		if c.ready[i].effectiveTrustK > 0 && !nonCountable && trustScoreAtSubmit >= c.ready[i].effectiveTrustFloor {
			if c.ready[i].trustedContributors == nil {
				c.ready[i].trustedContributors = make(map[string]struct{})
			}
			c.ready[i].trustedContributors[subject] = struct{}{}
		}
		break
	}
}

// --- leaf metadata cache -----------------------------------------------------

// cachedLeaf is a leaf snapshot plus the time it was read, so getLeaf can bound its
// staleness (leafSnapshotTTL) and re-read after an artifact publish/rollback or a
// direct execution_config change — the fix for RUNNING volunteers keeping the old
// artifact (TODO #38).
type cachedLeaf struct {
	leaf      *leaf.Leaf
	fetchedAt time.Time
}

// peekLeaf returns a cached leaf without a DB fetch (nil if not warmed). Used by the
// hot-path reads that are freshness-agnostic (HR pin, spot-check decision — a
// slightly stale ValidationConfig is harmless; the build path re-resolves freshness
// via getLeaf). The VISIBILITY consumer must use peekLeafFresh instead: it needs to
// know whether the snapshot is still within its TTL, because an aged snapshot must
// not be trusted to say PUBLIC (PB-38b).
func (c *dispatchCache) peekLeaf(id types.ID) *leaf.Leaf {
	c.leafMu.Lock()
	defer c.leafMu.Unlock()
	if cl := c.leafCache[id]; cl != nil {
		return cl.leaf
	}
	return nil
}

// peekLeafFresh returns a cached leaf without a DB fetch, plus whether the snapshot
// is FRESH — younger than leafSnapshotTTL and not invalidated (InvalidateLeaf zeroes
// fetchedAt, which reads as maximally stale). eligibleLocked's visibility gate keys
// on the second value: only a fresh snapshot may vouch that a leaf is PUBLIC to a
// requester that did not pin it. ((nil, false) when not warmed.)
func (c *dispatchCache) peekLeafFresh(id types.ID) (*leaf.Leaf, bool) {
	c.leafMu.Lock()
	defer c.leafMu.Unlock()
	cl := c.leafCache[id]
	if cl == nil {
		return nil, false
	}
	return cl.leaf, c.now().Sub(cl.fetchedAt) < c.cfg.leafSnapshotTTL
}

// loadDispatchLeaf keeps editable drafts out of dispatch. Staged unpinned
// units follow this snapshot, refreshed on publication, rollback, or TTL.
// The caller already holds admission, so read the version on that budget.
func (c *dispatchCache) loadDispatchLeaf(ctx context.Context, id types.ID) (*leaf.Leaf, error) {
	lf, err := c.deps.leafRepo.GetByID(ctx, id)
	if err != nil || lf == nil || lf.CurrentArtifactVersionID == nil || c.deps.artifactVersionRepo == nil {
		return lf, err
	}
	v, err := c.deps.artifactVersionRepo.GetVersionByID(ctx, *lf.CurrentArtifactVersionID)
	if err != nil {
		return nil, err
	}
	snapshot := *lf
	snapshot.ExecutionConfig = v.ExecutionConfig
	return &snapshot, nil
}

// getLeaf returns the leaf for building an accepted hand-out's assignment. Off the
// hot path. It re-reads from Postgres on a miss OR when the cached snapshot is older
// than leafSnapshotTTL, so a new artifact version propagates to assignments within
// the TTL with no head restart. On a refresh that cannot be admitted (DB pressure) or
// errors, it serves the existing snapshot rather than failing the hand-out.
func (c *dispatchCache) getLeaf(id types.ID) (*leaf.Leaf, error) {
	c.leafMu.Lock()
	cl := c.leafCache[id]
	c.leafMu.Unlock()
	if cl != nil && c.now().Sub(cl.fetchedAt) < c.cfg.leafSnapshotTTL {
		return cl.leaf, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquire(ctx)
	if !ok {
		if cl != nil {
			return cl.leaf, nil // serve the (stale) snapshot under admission pressure
		}
		return nil, ctx.Err()
	}
	defer release()
	lf, err := c.loadDispatchLeaf(ctx, id)
	if err != nil {
		if cl != nil {
			return cl.leaf, nil // serve the (stale) snapshot on a transient read error
		}
		return nil, err
	}
	c.leafMu.Lock()
	c.leafCache[id] = &cachedLeaf{leaf: lf, fetchedAt: c.now()}
	c.leafMu.Unlock()
	return lf, nil
}

// warmLeaf caches a leaf if not present, and REFRESHES it when the existing snapshot
// is over-TTL or invalidated (best-effort, called by the refiller under the
// maintenance admission slot fetchAndStage already holds, so eligibleLocked has
// current metadata for newly-staged units). The refresh half is load-bearing for the
// visibility gate (PB-38b): the leaf-scoped refill that stages a pinned hidden leaf's
// units lands here, so the very staging event that puts hidden units into the SHARED
// ready pool also restores a truthful snapshot for the any-leaf requesters that must
// not receive them. (The pre-fix early-return on ANY existing entry was one of the
// three dead ends the PB-16 closeouts enumerated: it kept a flipped leaf cached as
// PUBLIC forever.) On a read error the prior snapshot is kept: the eligibleLocked
// gate fail-closes on its staleness, so serving stale here can not leak.
func (c *dispatchCache) warmLeaf(ctx context.Context, id types.ID) {
	if _, fresh := c.peekLeafFresh(id); fresh {
		return
	}
	lf, err := c.loadDispatchLeaf(ctx, id)
	if err != nil {
		c.logger.Warn("dispatch cache: failed to warm leaf metadata", "leaf_id", id, "error", err)
		return
	}
	if lf == nil {
		return
	}
	c.leafMu.Lock()
	c.leafCache[id] = &cachedLeaf{leaf: lf, fetchedAt: c.now()}
	c.leafMu.Unlock()
}

// InvalidateLeaf marks a cached leaf snapshot STALE so it is refreshed before it is
// trusted again: the next getLeaf re-reads it immediately, eligibleLocked stops
// treating it as PUBLIC for un-pinned requesters (peekLeafFresh reads it as aged
// out), and the next refresh (getLeaf on the build path, warmLeaf at staging, or the
// refiller tick's refreshStaleLeafSnapshots) swaps in fresh truth. Called after every
// leaf mutation — visibility/config update, lifecycle transition, artifact version
// publish/rollback, delete — so the change reaches dispatch at once on THIS replica;
// other replicas converge within leafSnapshotTTL (their eligibleLocked gate fail-
// closes past the TTL, so a missed event bounds exposure rather than extending it).
//
// The entry is marked stale rather than DELETED deliberately: deleting it would send
// every requester — including the pinned volunteers PB-16 exists to serve — through
// rejectLeafNotCached with no re-warm path while the leaf's units sit staged, i.e. a
// fresh starvation. Marking it stale keeps the capability/validation metadata
// available (the same tolerance the TTL already grants) while withdrawing only the
// visibility trust. The entry is REPLACED, not mutated: cachedLeaf values are
// immutable once published, since readers hold them outside leafMu.
func (c *dispatchCache) InvalidateLeaf(id types.ID) {
	c.leafMu.Lock()
	if cl := c.leafCache[id]; cl != nil {
		c.leafCache[id] = &cachedLeaf{leaf: cl.leaf} // zero fetchedAt = maximally stale
	}
	c.leafMu.Unlock()
}

// getVersion returns an immutable artifact version row, caching it for the process
// lifetime (a published version never changes). Off the hot path. (nil, nil) when no
// artifact repo is wired.
func (c *dispatchCache) getVersion(parent context.Context, id types.ID) (*leaf.ArtifactVersion, error) {
	if c.deps.artifactVersionRepo == nil {
		return nil, nil
	}
	c.versionMu.Lock()
	v := c.versionCache[id]
	c.versionMu.Unlock()
	if v != nil {
		return v, nil
	}
	ctx, cancel := context.WithTimeout(parent, dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquire(ctx)
	if !ok {
		return nil, ctx.Err()
	}
	defer release()
	ver, err := c.deps.artifactVersionRepo.GetVersionByID(ctx, id)
	if err != nil {
		return nil, err
	}
	c.versionMu.Lock()
	c.versionCache[id] = ver
	c.versionMu.Unlock()
	return ver, nil
}

// Read the effective programs before matching the host. Release admission
// before resolving immutable versions.
func (c *dispatchCache) previewPins(parent context.Context, ids []types.ID) map[types.ID]leaf.WorkUnitPin {
	if len(ids) == 0 || c.deps.artifactVersionRepo == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquire(ctx)
	if !ok {
		return nil
	}
	defer release()
	pins, err := c.deps.artifactVersionRepo.PreviewWorkUnitPins(ctx, ids)
	if err != nil {
		c.logger.Warn("dispatch cache: failed to read work unit versions", "error", err)
		return nil
	}
	return pins
}

// previewProgram returns the matching program and, on first dispatch,
// the selection the reservation must verify in its transaction.
func (c *dispatchCache) previewProgram(ctx context.Context, unitID types.ID, pin leaf.WorkUnitPin) (*leaf.ExecutionConfig, *leaf.WorkUnitPin) {
	var pending *leaf.WorkUnitPin
	if pin.Provisional {
		pending = &pin
	}
	if pin.VersionID == nil {
		return pin.Config, pending
	}
	ver, err := c.getVersion(ctx, *pin.VersionID)
	if err != nil || ver == nil {
		c.logger.Warn("dispatch cache: failed to load selected version",
			"work_unit_id", unitID, "version_id", *pin.VersionID, "error", err)
		return nil, nil
	}
	cfg := ver.ExecutionConfig
	return &cfg, pending
}

// --- volunteer identity cache (Blocker 1: identity off the hot path) ----------

// peekIdentity returns a cached volunteer-identity snapshot without a DB fetch (nil
// on a miss).
func (c *dispatchCache) peekIdentity(id types.ID) *volunteerIdentity {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	return c.identityCache[id]
}

// putIdentity warms (or refreshes) the identity snapshot for a volunteer. Called at
// RegisterVolunteer (the natural write point) so the FIRST RequestWorkUnit after a
// registration already resolves in memory, and on a lazy DB refresh.
func (c *dispatchCache) putIdentity(v *volunteer.Volunteer) {
	if v == nil {
		return
	}
	pk := make([]byte, len(v.PublicKey))
	copy(pk, v.PublicKey)
	rts := make([]string, len(v.AvailableRuntimes))
	copy(rts, v.AvailableRuntimes)
	c.identityMu.Lock()
	c.identityCache[v.ID] = &volunteerIdentity{
		publicKey:         pk,
		hardware:          v.HardwareCapabilities,
		availableRuntimes: rts,
		// Trust subject resolved through the production rule (the single source of truth):
		// the bound DID while live (OK/STALE), else the per-keypair sentinel.
		trustSubject: trust.SubjectForVolunteer(v),
	}
	c.identityMu.Unlock()
}

// The runtime list and native platform belong to one machine. Neither
// may be inferred from another machine that happens to share its account.
type hostRuntimeOffer struct {
	runtimes []string
	platform string
}

// putHostRuntimes warms (or refreshes) the advertised-runtimes snapshot for a machine,
// keyed by effective host id (TODO #19). Called at RegisterVolunteer when the volunteer
// reports a host, so the first RequestWorkUnit from that machine resolves its own
// runtimes in memory.
func (c *dispatchCache) putHostRuntimes(hostID types.ID, runtimes []string, hw volunteer.HardwareCapabilities) {
	rts := make([]string, len(runtimes))
	copy(rts, runtimes)
	c.hostRuntimeMu.Lock()
	c.hostRuntimeCache[hostID] = hostRuntimeOffer{runtimes: rts, platform: nativePlatform(hw)}
	c.hostRuntimeMu.Unlock()
}

// peekHostRuntimes returns a machine's advertised runtimes without a DB fetch (ok=false
// on a miss). The hot path uses it to resolve the REQUESTING host's runtimes; a miss
// falls back to resolveHostRuntimes (a bounded DB read) and then the account's runtimes.
func (c *dispatchCache) peekHostRuntimes(hostID types.ID) (hostRuntimeOffer, bool) {
	c.hostRuntimeMu.Lock()
	defer c.hostRuntimeMu.Unlock()
	rts, ok := c.hostRuntimeCache[hostID]
	return rts, ok
}

// resolveHostRuntimes returns the host's advertised runtimes, reading the authoritative
// hosts row on a cache miss and warming the cache (TODO #19). It exists for the cold-miss
// case that the warm-at-register path does not cover: after a head restart the new
// instance's hostRuntimeCache is empty and a volunteer reconnects WITHOUT re-registering
// (registration happens only at volunteer start), so without this the per-host runtimes
// would fall back to the account's (flapping) stored set for the rest of the session,
// undermining the flapping-row fix — and a head restart is exactly what deploying this
// change does. The miss read is bounded by the dispatch admission semaphore + a short
// timeout, mirroring resolveIdentity, so a reconnect storm sheds instead of collapsing the
// pool; on shed / not-found / no host repo it returns ok=false and the caller falls back
// to the account runtimes. The steady state (warm cache) never reaches here.
func (c *dispatchCache) resolveHostRuntimes(hostID types.ID) (hostRuntimeOffer, bool) {
	if rts, ok := c.peekHostRuntimes(hostID); ok {
		return rts, true
	}
	if c.deps.hostRepo == nil {
		return hostRuntimeOffer{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquire(ctx)
	if !ok {
		return hostRuntimeOffer{}, false // admission saturated: fall back to account runtimes this request
	}
	defer release()
	h, err := c.deps.hostRepo.GetByID(ctx, hostID)
	if err != nil {
		if !isNotFound(err) {
			c.logger.Warn("dispatch cache: host runtimes resolve failed", "host_id", hostID, "error", err)
		}
		return hostRuntimeOffer{}, false
	}
	c.putHostRuntimes(hostID, h.AvailableRuntimes, h.HardwareCapabilities)
	return c.peekHostRuntimes(hostID)
}

// resolveIdentity returns the volunteer-identity snapshot for id, fetching+caching
// it under the admission semaphore on a miss. The hot path (RequestWorkUnit) calls
// this; a warmed snapshot (the steady state, since RegisterVolunteer pre-warms it)
// resolves entirely in memory with NO pool touch. Only a cold miss hits Postgres,
// and that single read is bounded by the admission semaphore + a short shed timeout
// so it fails fast under overload instead of blocking on the request ctx.
//
// notFound reports a 404 (volunteer unknown). shed reports the DB read could not be
// admitted (pool saturated / timed out) — the caller sheds with ResourceExhausted
// rather than collapsing on a "context deadline exceeded".
func (c *dispatchCache) resolveIdentity(id types.ID) (ident *volunteerIdentity, notFound, shed bool) {
	if v := c.peekIdentity(id); v != nil {
		return v, false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquire(ctx)
	if !ok {
		return nil, false, true
	}
	defer release()
	v, err := c.deps.volunteerRepo.GetByID(ctx, id)
	if err != nil {
		if isNotFound(err) {
			return nil, true, false
		}
		// A transient DB error (timeout under load): treat as shed so the volunteer
		// backs off rather than seeing an Internal collapse.
		c.logger.Warn("dispatch cache: identity resolve failed", "volunteer_id", id, "error", err)
		return nil, false, true
	}
	c.putIdentity(v)
	return c.peekIdentity(id), false, false
}

// --- reliability-weighted adaptive in-flight budget (TODO #54) ----------------

// defaultBudgetRefreshInterval is how often runBudgetRefresher recomputes per-host
// adaptive in-flight budgets from the reliability store. Off the hot path; a budget only
// needs to track the slowly-decaying reliability signal within tens of seconds (it grows
// as a host's units validate, which is itself paced by real throughput).
const defaultBudgetRefreshInterval = 30 * time.Second

// defaultMaxInflightPerCore is the in-flight ceiling's copies per advertised CPU core and
// per GPU when the head sets none (config.defaultMaxInflightPerCore mirrors it).
const defaultMaxInflightPerCore = 2

// inflightCeiling is the most copies the requesting machine may hold once its record earns
// it: the flat cap scaled by the machine's advertised CPU cores (the larger of the two core
// figures it sends, since container work may be clipped to an engine VM's CPUs while native
// and WASM work is not) and its GPUs (GPUVendors carries one entry per advertised GPU). The
// figures are the ones this request carries, so a machine that lowers its limits gets the
// lower ceiling from its next request.
func (c *dispatchCache) inflightCeiling(opts workunit.AssignmentOptions) int {
	cores := opts.MaxCPUCores
	if opts.HostMaxCPUCores > cores {
		cores = opts.HostMaxCPUCores
	}
	return reliability.Ceiling(opts.MaxInflightPerVolunteer, c.cfg.maxInflightPerCore, cores, len(opts.GPUVendors))
}

// effectiveInflightCap returns the per-machine in-flight cap to enforce for hostKey: the
// host's ADAPTIVE budget when the reliability quota is enabled, else the flat configured
// cap (today's behavior, byte-for-byte). The budget ramps from the floor to the flat cap
// over the first few validated units and, for a machine whose ceiling is higher, one copy
// per further net-good point up to that ceiling (reliability.ScaledBudget). A host with no
// warmed score (brand new, or before the first refresher tick after a restart) gets the
// cold-start floor — never the full cap (a fresh key does not get the full quota) and never
// zero (the floor keeps an honest new host busy while it proves itself). One map read under
// budgetMu, off the hand-out lock; no DB touch. Inert (returns flatCap) when the quota is
// off or the flat cap is unbounded.
func (c *dispatchCache) effectiveInflightCap(hostKey types.ID, flatCap, ceiling int) int {
	if !c.cfg.reliabilityQuotaEnabled || flatCap <= 0 {
		return flatCap
	}
	c.budgetMu.Lock()
	score, ok := c.hostScoreCache[hostKey]
	c.budgetMu.Unlock()
	if ok {
		return reliability.ScaledBudget(score, c.cfg.reliabilityFloor, flatCap, ceiling, reliability.DefaultRampUnits)
	}
	// No measured signal yet: cold-start at the floor, bounded by the flat cap (a floor
	// configured above the cap can never exceed it).
	if c.cfg.reliabilityFloor < flatCap {
		return c.cfg.reliabilityFloor
	}
	return flatCap
}

// runBudgetRefresher periodically re-reads the per-host reliability scores behind the
// adaptive in-flight budgets (#54) from the reliability store and SWAPS them into
// hostScoreCache, so the hand-out hot path computes a fresh budget with no DB touch. It
// primes ONCE at start (so an established host keeps the budget it EARNED across a head
// restart — the score is persisted and barely decays over a restart, so this avoids
// re-throttling proven hosts to the floor on deploy) then runs on a ticker. A no-op when the reliability quota is disabled or no reliability
// repo is wired. Returns when ctx is done.
func (c *dispatchCache) runBudgetRefresher(ctx context.Context, interval time.Duration) {
	if !c.cfg.reliabilityQuotaEnabled || c.deps.reliabilityRepo == nil {
		return
	}
	if interval <= 0 {
		interval = defaultBudgetRefreshInterval
	}
	c.logger.Info("dispatch cache budget refresher starting",
		"interval", interval, "floor", c.cfg.reliabilityFloor, "cap", c.cfg.maxInflightPerVolunteer,
		"per_core", c.cfg.maxInflightPerCore)
	c.refreshBudgetsOnce(ctx) // prime so warmed hosts keep their earned budget from the first hand-out
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("dispatch cache budget refresher stopping")
			return
		case <-ticker.C:
			c.refreshBudgetsOnce(ctx)
		}
	}
}

// refreshBudgetsOnce reads the active hosts' decayed reliability scores and rebuilds the
// in-memory per-host score map the budgets are computed from. Bounded by the maintenance
// admission semaphore + a short timeout so it sheds under DB pressure (the existing map
// keeps serving, slightly stale). The whole map is swapped atomically so the hot path
// never sees a half-built one.
func (c *dispatchCache) refreshBudgetsOnce(ctx context.Context) {
	dbCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquireMaintenance(dbCtx)
	if !ok {
		return // admission/ctx pressure: keep the current (stale) budgets, retry next tick
	}
	inputs, err := c.deps.reliabilityRepo.ListBudgetInputs(dbCtx)
	release()
	if err != nil {
		c.logger.Warn("dispatch cache: reliability budget refresh failed", "error", err)
		return
	}
	next := make(map[types.ID]float64, len(inputs))
	for _, in := range inputs {
		next[in.HostID] = in.Score
	}
	c.budgetMu.Lock()
	c.hostScoreCache = next
	c.budgetMu.Unlock()
	c.logger.Debug("dispatch cache: reliability scores refreshed", "hosts", len(next))
}

// --- refiller ----------------------------------------------------------------

// runRefiller is the background goroutine that keeps the ready pool topped up. It
// runs on a ticker and on-demand (when a hand-out drains the pool below the low
// watermark). Returns when ctx is done.
func (c *dispatchCache) runRefiller(ctx context.Context, tick time.Duration) {
	if tick <= 0 {
		tick = defaultRefillTickInterval
	}
	c.logger.Info("dispatch cache refiller starting",
		"ready_pool_size", c.cfg.readyPoolSize,
		"low_watermark", c.cfg.lowWatermark,
		"refill_batch_size", c.cfg.refillBatchSize,
		"tick", tick)
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	// Prime the pool immediately on start.
	c.refillOnce(ctx)
	// FIX 4 observability: count consecutive ticks where the ready pool sits below the
	// low watermark and emit a rate-limited line. This is the refill-starvation
	// probe the operator currently lacks (the refiller logs nothing after "starting")
	// and doubles as the FIX-4 acceptance signal.
	//
	// PB-25: a ready pool below the watermark is the PERMANENT state of any healthy,
	// caught-up head (the QUEUED backlog is simply empty), and the unconditional WARN
	// spammed ~42k lines/day on an idle head — drowning real WARNs, burning the log
	// cap, and training operators to ignore the level. The line now WARNs only in the
	// ACTIONABLE case — the last refill DID return dispatchable candidates and the
	// pool is still starved (demand outpacing refill, admission starvation, pool
	// ceiling too low) — and is Debug when the dispatchable universe was empty (the
	// caught-up idle head; nothing an operator can or should act on).
	const lowTickLogEvery = 8 // ~2s at the default 250ms tick
	consecutiveLowTicks := 0
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("dispatch cache refiller stopping")
			return
		case <-ticker.C:
			c.refillOnce(ctx)
			// Service any pending leaf-scoped requests on the tick too, so a starved
			// leaf is unblocked even if its signal was coalesced away.
			c.leafRefillOnce(ctx)
			// Keep the leaf snapshots of STAGED candidates fresh (PB-38b): the
			// visibility gate fail-closes on an over-TTL/invalidated snapshot for
			// un-pinned requesters, so without this refresh a staged PUBLIC leaf
			// whose snapshot aged out (or was invalidated by a config update, or a
			// leaf flipped BACK to PUBLIC while cached hidden) would stay refused to
			// any-leaf volunteers until a hand-out happened to refresh it — which the
			// refusal itself prevents. One bounded DB read per stale leaf per TTL,
			// off the hot path, under the maintenance admission budget.
			c.refreshStaleLeafSnapshots(ctx)
			if c.readyLen() < c.cfg.lowWatermark {
				consecutiveLowTicks++
				if consecutiveLowTicks%lowTickLogEvery == 1 {
					level := slog.LevelDebug
					if c.lastRefillReturned() > 0 {
						level = slog.LevelWarn
					}
					c.logger.Log(context.Background(), level, "dispatch cache: ready pool below low watermark",
						"ready_len", c.readyLen(),
						"low_watermark", c.cfg.lowWatermark,
						"last_refill_returned", c.lastRefillReturned(),
						"client_admission_inflight", len(c.admission),
						"maintenance_admission_inflight", len(c.maintenanceAdmission),
						"consecutive_low_ticks", consecutiveLowTicks)
				}
			} else {
				consecutiveLowTicks = 0
			}
		case <-c.refillSignal:
			c.refillOnce(ctx)
		case <-c.leafRefillSignal:
			c.leafRefillOnce(ctx)
		}
	}
}

// refillOnce performs one bulk refill if the pool is below its low watermark and
// there is headroom. It is bounded by the admission semaphore and a short DB
// timeout so a slow pool fails fast instead of piling up.
func (c *dispatchCache) refillOnce(ctx context.Context) {
	c.mu.Lock()
	have := len(c.ready)
	if have >= c.cfg.readyPoolSize || have >= c.cfg.lowWatermark {
		// Either full, or above the low watermark: no refill needed. (A drained pool
		// signals on-demand, which lands here below the watermark.)
		c.mu.Unlock()
		return
	}
	want := c.cfg.refillBatchSize
	if have+want > c.cfg.readyPoolSize {
		want = c.cfg.readyPoolSize - have
	}
	// Exclude every id the cache currently holds in memory (ready + reserved) so a
	// refill never re-stages an in-flight unit (the DB-level backstop).
	excluded := c.excludedIDsLocked()
	c.mu.Unlock()

	if want <= 0 {
		return
	}
	c.fetchAndStage(ctx, want, excluded, nil)
}

// leafRefillOnce services pending on-demand, leaf-scoped refill requests (Blocker 2).
// Unlike refillOnce it does NOT gate on the global low-watermark — its whole purpose
// is to stage units for a starved leaf even when the pool is "full" of a different
// leaf. For the same reason it does not gate on the ready-pool ceiling either (TB-37):
// a pool AT capacity, monopolized by other leaves, is exactly the starvation this path
// exists to break, so fetchAndStage makes room by evicting unheld other-leaf
// candidates for what the leaf-scoped query returns. The old answer — re-queue the
// request until a hand-out frees a slot — starved a leaf-filtered volunteer beside ten
// thousand QUEUED units of its leaf (the pool only shrinks when a staged candidate's
// copies are exhausted, so the refill got a slot or two per episode at best) and spun
// the refiller's select on the re-queued signal in the meantime.
func (c *dispatchCache) leafRefillOnce(ctx context.Context) {
	leafIDs := c.drainLeafRefills()
	if len(leafIDs) == 0 {
		return
	}
	c.mu.Lock()
	excluded := c.excludedIDsLocked()
	c.mu.Unlock()
	c.fetchAndStage(ctx, c.cfg.refillBatchSize, excluded, leafIDs)
}

// refreshStaleLeafSnapshots re-reads, from Postgres, the leaf snapshot of every leaf
// that currently has STAGED candidates and whose snapshot is over-TTL or invalidated
// (PB-38b). It is the off-hot-path refresh arm of eligibleLocked's fail-safe
// visibility gate: the gate refuses to treat a stale snapshot as PUBLIC for an
// un-pinned requester, and this — running every refiller tick — is what restores
// fresh truth so a genuinely-PUBLIC leaf's any-leaf dispatch resumes within ~one tick
// instead of degrading. It equally serves the flip-BACK direction (a leaf cached
// hidden and then made PUBLIC would otherwise stay refused forever, because the
// refusal prevents the very hand-outs whose getLeaf would refresh it).
//
// Cost is self-limiting: a refresh stamps fetchedAt, so each staged leaf costs at
// most one bounded read per leafSnapshotTTL, serialized on the single refiller
// goroutine under the maintenance admission budget. Under admission pressure it skips
// the whole pass — the gate stays fail-safe on the stale snapshots in the meantime.
//
// A leaf the DB no longer has (deleted) has its snapshot dropped and its staged
// candidates evicted: its units are gone with it, and dropping them stops this pass
// from re-probing the id every tick.
func (c *dispatchCache) refreshStaleLeafSnapshots(ctx context.Context) {
	c.mu.Lock()
	staged := make(map[types.ID]struct{})
	for i := range c.ready {
		staged[c.ready[i].unit.LeafID] = struct{}{}
	}
	c.mu.Unlock()
	if len(staged) == 0 {
		return
	}
	var stale []types.ID
	c.leafMu.Lock()
	for id := range staged {
		cl := c.leafCache[id]
		if cl == nil || c.now().Sub(cl.fetchedAt) >= c.cfg.leafSnapshotTTL {
			stale = append(stale, id)
		}
	}
	c.leafMu.Unlock()
	if len(stale) == 0 {
		return
	}
	dbCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquireMaintenance(dbCtx)
	if !ok {
		return // admission/ctx pressure: keep the stale snapshots, retry next tick
	}
	defer release()
	for _, id := range stale {
		lf, err := c.loadDispatchLeaf(dbCtx, id)
		if err != nil && !isNotFound(err) {
			c.logger.Warn("dispatch cache: stale leaf snapshot refresh failed; keeping prior snapshot",
				"leaf_id", id, "error", err)
			if dbCtx.Err() != nil {
				return // budget exhausted: one WARN, not one per remaining leaf (PB-25 discipline)
			}
			continue
		}
		if err != nil || lf == nil {
			// Leaf gone: drop the snapshot and evict its staged candidates.
			c.leafMu.Lock()
			delete(c.leafCache, id)
			c.leafMu.Unlock()
			c.dropStagedCandidatesForLeaf(id)
			continue
		}
		c.leafMu.Lock()
		c.leafCache[id] = &cachedLeaf{leaf: lf, fetchedAt: c.now()}
		c.leafMu.Unlock()
	}
}

// dropStagedCandidatesForLeaf removes every ready-pool candidate belonging to leafID
// (used when the snapshot refresh finds the leaf deleted — its units are gone too).
func (c *dispatchCache) dropStagedCandidatesForLeaf(leafID types.ID) {
	c.mu.Lock()
	kept := c.ready[:0]
	for i := range c.ready {
		if c.ready[i].unit.LeafID != leafID {
			kept = append(kept, c.ready[i])
		}
	}
	c.ready = kept
	c.mu.Unlock()
}

// evictForLeafDemandLocked drops up to need ready-pool candidates whose leaf is NOT
// among the demanded leafIDs, walking from the back (lowest priority) so the pool's
// best candidates survive (TB-37: room for a leaf-scoped refill in a full pool). Two
// kinds of candidate are never evicted: one with live in-memory holders (its staged
// entry is what hands the unit's REMAINING redundant copies out in parallel —
// property 7), and the demanded leaves' own candidates (they are what the requester
// is starved for; that some may refuse the requester per-account is the per-account
// freshness problem, deliberately out of scope here). Caller holds mu. Returns how
// many were evicted; one filtered compaction pass, no per-eviction memmove.
func (c *dispatchCache) evictForLeafDemandLocked(need int, leafIDs []types.ID) int {
	drop := make(map[int]struct{}, need)
	for i := len(c.ready) - 1; i >= 0 && len(drop) < need; i-- {
		cd := c.ready[i]
		if containsID(leafIDs, cd.unit.LeafID) {
			continue
		}
		if _, held := c.reservedInMem[cd.unit.ID]; held {
			continue
		}
		drop[i] = struct{}{}
	}
	if len(drop) == 0 {
		return 0
	}
	kept := c.ready[:0]
	for i := range c.ready {
		if _, gone := drop[i]; gone {
			continue
		}
		kept = append(kept, c.ready[i])
	}
	c.ready = kept
	return len(drop)
}

// fetchAndStage runs one bounded FindDispatchableBatch (optionally leaf-scoped) and
// appends the results to the ready pool, warming leaf metadata first. Shared by the
// watermark refill and the leaf-scoped refill.
func (c *dispatchCache) fetchAndStage(ctx context.Context, want int, excluded, leafIDs []types.ID) {
	dbCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
	defer cancel()
	// FIX 4: restock pulls from the SEPARATE maintenance budget so a client write
	// storm holding the client `admission` slots cannot starve cache refill.
	release, ok := c.acquireMaintenance(dbCtx)
	if !ok {
		return // admission/ctx timeout: shed the refill, retry next tick
	}
	defer release()

	// Refresh the trusted-subject score snapshot on the refill cadence. This is the ONE
	// place the trust store is read for the reservation: a DB touch already happens here
	// under the maintenance slot we hold, so the trust read rides the existing budget and
	// never lands on the hand-out hot path (nor a DB call under mu — the peekLeaf rule). It
	// runs before the dispatchable query so an empty dispatchable universe still keeps the
	// snapshot fresh for already-staged candidates. Stale-tolerant and nil-repo-tolerant.
	c.refreshTrustScores(dbCtx)
	// Same for the account-standing snapshot (BG-24b): one more OFF-hot-path read under the
	// maintenance slot already held, feeding the BENCHED dispatch gate, the countable-
	// coverage / trusted-present standing filters, and the PROBATION in-flight floor. Same
	// staleness / nil-repo tolerance as the trust read.
	c.refreshStanding(dbCtx)

	// Layer 3: when scale-out is enabled, the refill ATOMICALLY stamps a per-head
	// dispatch claim on each staged unit so no other replica can stage it (claim-on-
	// refill). When disabled (single-replica), fall back to the claim-free Layer-2
	// refill. The claim cost is amortized here at bulk-refill, NOT per request.
	var cands []workunit.DispatchCandidate
	var err error
	if c.cfg.scaleOutEnabled() {
		cands, err = c.deps.wuRepo.ClaimDispatchableBatch(dbCtx, c.cfg.headID, c.cfg.claimLease, want, excluded, leafIDs)
	} else {
		cands, err = c.deps.wuRepo.FindDispatchableBatch(dbCtx, want, excluded, leafIDs)
	}
	if err != nil {
		c.logger.Warn("dispatch cache: refill failed", "error", err, "leaf_scoped", len(leafIDs) > 0)
		return
	}
	// PB-25: record how much the dispatchable query returned so the watermark probe
	// can tell a starved pool WITH waiting work (actionable → WARN) from a healthy,
	// caught-up head whose backlog is simply empty (permanent state → Debug). Only a
	// completed query updates it; an errored refill keeps the prior signal.
	c.mu.Lock()
	c.lastRefillReturnedCount = len(cands)
	c.mu.Unlock()
	if len(cands) == 0 {
		// D-3: nothing came back from the dispatchable query — the operator's signal that
		// the refiller is healthy but the QUEUED/eligible universe is empty (vs. a DB error,
		// which logs separately above).
		c.logger.Debug("refill: nothing dispatchable",
			"want", want, "excluded_count", len(excluded), "leaf_scoped", len(leafIDs) > 0)
		return
	}

	// Warm leaf metadata for the staged units (so eligibleLocked has capability data)
	// before they become visible in the ready pool.
	seenLeaf := make(map[types.ID]struct{})
	staged := make([]candidate, 0, len(cands))
	for _, dc := range cands {
		if _, ok := seenLeaf[dc.LeafID]; !ok {
			seenLeaf[dc.LeafID] = struct{}{}
			c.warmLeaf(dbCtx, dc.LeafID)
		}
		contributors, pending, live := contributorSets(dc.LiveContributors, dc.PendingContributorSubjects)
		staged = append(staged, candidate{
			unit:                dc.WorkUnit,
			program:             dc.ProgramRequirements,
			effectiveRedundancy: dc.RedundancyFactor,
			dbActiveCount:       dc.ActiveAssignments,
			// Non-countable portion of the raw seed (account standing, BG-24b), subtracted
			// by eligibleLocked's coverage bound so redundancy is closed only by countable
			// copies — the cache's forced-replication parity with countableCoverageSQL.
			probationCoverage:   dc.ProbationCoverage,
			contributors:        contributors,
			pendingContributors: pending,
			liveCopies:          live,
			benched:             benchSet(dc.Benched, dc.WorkUnit.DeadlineSeconds),
			// Trusted-corroborator reservation inputs (SQL twin: DispatchCandidate). K == 0
			// leaves the reservation inert; the trusted-contributor snapshot is frozen here
			// (see the candidate field docs) so a pending author's stamped trustedness is
			// never re-scored at hand-out.
			effectiveTrustK:     dc.EffectiveTrustK,
			effectiveTrustFloor: dc.EffectiveTrustFloor,
			trustedContributors: strSet(dc.TrustedContributorSubjects),
			corrDurableSubjects: strSet(dc.CorrelationDurableSubjects),
			corrDurableHosts:    idSet(dc.CorrelationDurableHosts),
			corrLiveCopies:      dc.CorrelationLiveCopies,
		})
	}

	c.mu.Lock()
	// TB-37: a leaf-scoped refill answers EXPRESSED, currently-unmet demand — a
	// leaf-filtered requester was just handed nothing — so a pool full of OTHER leaves
	// must not refuse it room; that monopoly is the exact starvation this path exists
	// to break. Make room by evicting unheld candidates of undemanded leaves, lowest
	// priority first (the pool back). The eviction budget is what the query returned
	// AND can stage, so a demand the DB cannot serve (a bogus or drained leaf id)
	// evicts nothing. The watermark refill (no leaf scope) keeps the plain ceiling
	// break below. An evicted candidate is merely un-staged: its unit stays QUEUED in
	// Postgres, and under scale-out its dispatch claim lapses passively (the header's
	// crash-safety rule), so eviction never loses work.
	evicted := 0
	if len(leafIDs) > 0 {
		stageable := 0
		for i := range staged {
			uid := staged[i].unit.ID
			if _, held := c.reservedInMem[uid]; held {
				continue
			}
			if c.readyContainsLocked(uid) {
				continue
			}
			stageable++
		}
		if need := stageable - (c.cfg.readyPoolSize - len(c.ready)); need > 0 {
			evicted = c.evictForLeafDemandLocked(need, leafIDs)
		}
	}
	stagedCount := 0
	// Skip any id that became in-memory-held between the snapshot and now (a hand-out
	// raced the refill); SKIP LOCKED + excluded make this rare, but guard anyway.
	for _, cd := range staged {
		uid := cd.unit.ID
		if _, held := c.reservedInMem[uid]; held {
			continue
		}
		if c.readyContainsLocked(uid) {
			continue
		}
		if len(c.ready) >= c.cfg.readyPoolSize {
			break
		}
		if cg := cd.unit.CorrelationKey(); cg != "" {
			if c.unitCorrGroup == nil {
				c.unitCorrGroup = make(map[types.ID]string)
			}
			c.unitCorrGroup[uid] = cg
		}
		c.ready = append(c.ready, cd)
		stagedCount++
	}
	if stagedCount > 0 && c.cfg.shuffleSeed != "" {
		c.sortReadyLocked()
	}
	c.mu.Unlock()
	// D-3: confirm a successful restock and how much of the returned batch actually
	// landed (the remainder was already held/staged or hit the pool ceiling).
	c.logger.Debug("refill: staged",
		"returned", len(cands), "staged", stagedCount, "evicted", evicted, "leaf_scoped", len(leafIDs) > 0)
}

// refreshTrustScores re-reads the subject trust-score snapshot from the trust store when
// it has gone stale (older than trustScoreTTL), feeding eligibleLocked's trusted-
// corroborator reservation. It is called ONLY from fetchAndStage, where a DB touch already
// happens under the maintenance admission slot the caller holds, so the read adds no DB
// call to the hot path — and it never reads the DB while holding mu (the peekLeaf rule):
// the staleness check and the store are under mu, the AllScores read is not.
//
// A nil trust repo (tests, no-pool / mux-only constructions) is tolerated — the snapshot
// stays nil, which classifies nobody as trusted; combined with only-K==0 candidates the
// reservation is a no-op. On a read error the previous (stale) snapshot is kept: a stale
// verdict is self-correcting at the SQL landing, so serving stale beats dropping the
// snapshot to nil and needlessly withholding slots.
func (c *dispatchCache) refreshTrustScores(ctx context.Context) {
	if c.deps.trustRepo == nil {
		return
	}
	c.mu.Lock()
	fresh := !c.trustScoresAt.IsZero() && c.now().Sub(c.trustScoresAt) < trustScoreTTL
	c.mu.Unlock()
	if fresh {
		return
	}
	scores, err := c.deps.trustRepo.AllScores(ctx)
	if err != nil {
		c.logger.Warn("dispatch cache: trust score refresh failed; keeping prior snapshot", "error", err)
		return
	}
	c.mu.Lock()
	c.trustScores = scores
	c.trustScoresAt = c.now()
	c.mu.Unlock()
}

// refreshStanding re-reads the non-OK account-standing snapshot from the standing store when
// it has gone stale (older than standingSnapshotTTL), feeding the BENCHED dispatch gate, the
// countable-coverage / trusted-present standing filters, and the PROBATION in-flight floor
// (BG-24b). Like refreshTrustScores it is called ONLY from fetchAndStage, where a DB touch
// already happens under the maintenance admission slot the caller holds, so it adds no DB
// call to the hot path — and it never reads the DB while holding mu (the peekLeaf rule): the
// staleness check and the store are under mu, the AllNonOK read is not.
//
// A nil standing repo (tests, no-pool / mux-only constructions) is tolerated — the snapshot
// stays nil, which classifies EVERY account OK, so every standing gate is inert. On a read
// error the previous (stale) snapshot is kept: a stale verdict is self-correcting at the SQL
// landing, so serving stale beats dropping the snapshot to nil and either wrongly benching
// nobody or forcing every gate open.
func (c *dispatchCache) refreshStanding(ctx context.Context) {
	if c.deps.standingRepo == nil {
		return
	}
	c.mu.Lock()
	fresh := !c.standingSnapshotAt.IsZero() && c.now().Sub(c.standingSnapshotAt) < standingSnapshotTTL
	c.mu.Unlock()
	if fresh {
		return
	}
	entries, err := c.deps.standingRepo.AllNonOK(ctx)
	if err != nil {
		c.logger.Warn("dispatch cache: standing snapshot refresh failed; keeping prior snapshot", "error", err)
		return
	}
	c.mu.Lock()
	c.standingSnapshot = entries
	c.standingSnapshotAt = c.now()
	c.mu.Unlock()
}

// excludedIDsLocked returns the set of ids the cache currently holds (ready units +
// in-memory reservations) so a refill never re-stages an in-flight unit. Caller
// holds mu.
func (c *dispatchCache) excludedIDsLocked() []types.ID {
	out := make([]types.ID, 0, len(c.ready)+len(c.reservedInMem))
	for i := range c.ready {
		out = append(out, c.ready[i].unit.ID)
	}
	for id := range c.reservedInMem {
		out = append(out, id)
	}
	return out
}

func (c *dispatchCache) readyContainsLocked(id types.ID) bool {
	for i := range c.ready {
		if c.ready[i].unit.ID == id {
			return true
		}
	}
	return false
}

// --- flusher -----------------------------------------------------------------

// shutdownFlushTimeout bounds the flusher's final best-effort flush. The
// shutdown tail waits on Drained() before closing the pool, so an unreachable
// database must not be able to hold that join (and thus pool.Close) hostage
// beyond the shutdown budget.
const shutdownFlushTimeout = 5 * time.Second

// Drained is closed once the flusher has completed its final best-effort flush
// after context cancellation. The shutdown tail waits on it before pool.Close()
// so the final flush runs against a live pool (BG-32). If the flusher dies
// without reaching its shutdown path the channel never closes — callers must
// bound their wait.
func (c *dispatchCache) Drained() <-chan struct{} {
	return c.flusherDone
}

// runFlusher is the background goroutine that drains pendingWrites to Postgres in
// batched multi-row UPDATEs. It flushes every flushInterval or whenever the queue
// reaches flushBatchSize. Returns when ctx is done (with a final best-effort flush,
// signalled via Drained).
func (c *dispatchCache) runFlusher(ctx context.Context) {
	c.logger.Info("dispatch cache flusher starting",
		"flush_interval", c.cfg.flushInterval, "flush_batch_size", c.cfg.flushBatchSize)
	ticker := time.NewTicker(c.cfg.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("dispatch cache flusher stopping")
			// Best-effort final flush so freshly handed-out reservations are durable.
			// Bounded (not context.Background) so a dead database cannot stall the
			// shutdown join that waits on Drained().
			flushCtx, cancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
			c.flushOnce(flushCtx)
			c.flushSpotChecksOnce(flushCtx)
			cancel()
			close(c.flusherDone)
			return
		case <-ticker.C:
			c.flushOnce(ctx)
			c.flushSpotChecksOnce(ctx)
		}
	}
}

// flushOnce drains up to flushBatchSize pending reservation writes and persists them
// in one multi-row UPDATE, acquiring the admission semaphore for the DB touch.
// Conflicts (ids the UPDATE did not return) void their in-memory hand-out per the
// no-double-reserve rule.
func (c *dispatchCache) flushOnce(ctx context.Context) {
	c.flushBatch(ctx, true)
}

// flushAllPendingHeld drains the ENTIRE pending write queue — reservations AND
// spot-check landings — (looping over flushBatchSize-sized batches) WITHOUT acquiring
// the admission semaphore: the caller must already hold an admission slot. StartWork
// and the buffered-copy abandon use this to force a freshly handed-out reservation
// durable inside the flush window (Major 3) without self-deadlocking against their
// own held admission slot when admissionCap == 1.
//
// PB-15: draining the queues alone is NOT deterministic — the ticker flusher removes
// a batch from its queue BEFORE the DB write lands (and can hold it out for up to the
// DB timeout while it waits on the maintenance semaphore, which the burst-triggered
// refill contends for). During that in-flight window the racing record is in neither
// the queue nor the DB, so the pre-fix drain returned with the copy un-durable and
// StartWork's Assign denied the run-start ("work unit no longer reserved") — the
// warm-cache first-StartWork denial observed live. So after draining, this also WAITS
// (bounded by ctx) until no flush batch is in flight. On return every reservation
// this cache had accepted is either durable in Postgres or voided (its in-memory
// hold dropped), exactly the contract the Major-3 guard needs.
//
// PB-15 (spot-check half): the spot-check queue was previously drained ONLY by the
// 100ms ticker, so a warm-cache volunteer's first StartWork on a spot-checked unit
// was denied unconditionally. It is now drained here too.
//
// PB-37: the drain reports whether it COMPLETED. True = every pending write landed or
// was voided (the settled state the Major-3 guard needs). False = ctx expired first —
// either mid-drain (a dead ctx makes flushBatch error-and-requeue, which would
// otherwise busy-loop here forever) or while waiting out an in-flight ticker batch
// (maintenance-semaphore saturation can hold that batch out for the whole DB timeout).
// On false, a write can still land AFTER this returns; callers must fail retryable
// rather than proceed on an assumed-settled DB state.
func (c *dispatchCache) flushAllPendingHeld(ctx context.Context) bool {
	for {
		c.mu.Lock()
		remaining := len(c.pendingWrites)
		remainingSC := len(c.pendingSpotChecks)
		inFlight := c.flushInFlight
		doneCh := c.flushDoneCh
		c.mu.Unlock()
		if remaining == 0 && remainingSC == 0 && inFlight == 0 {
			return true
		}
		// A dead ctx can make no further progress: flushBatch/flushSpotChecks would
		// error against the expired ctx and requeue their records (an unbounded
		// busy-loop pre-PB-37), and the in-flight wait below would return on the same
		// ctx anyway. Report the drain incomplete.
		if ctx.Err() != nil {
			return false
		}
		if remaining > 0 {
			c.flushBatch(ctx, false)
			continue
		}
		if remainingSC > 0 {
			c.flushSpotChecks(ctx, false)
			continue
		}
		// Both queues empty but a snapshotted batch is still landing elsewhere: wait for
		// it to complete (or ctx to expire — the caller's shed budget bounds the wait).
		select {
		case <-doneCh:
		case <-ctx.Done():
			return false
		}
	}
}

// flushBatch drains up to flushBatchSize pending reservation writes and persists them
// in one multi-row UPDATE. When acquireAdmission is true it takes an admission slot
// for the DB touch; when false the caller is assumed to already hold one. Conflicts
// (ids the UPDATE did not return) void their in-memory hand-out per the
// no-double-reserve rule.
func (c *dispatchCache) flushBatch(ctx context.Context, acquireAdmission bool) {
	c.mu.Lock()
	if len(c.pendingWrites) == 0 {
		c.mu.Unlock()
		return
	}
	take := len(c.pendingWrites)
	if take > c.cfg.flushBatchSize {
		take = c.cfg.flushBatchSize
	}
	batch := make([]workunit.FlushReservation, take)
	copy(batch, c.pendingWrites[:take])
	c.pendingWrites = c.pendingWrites[take:]
	// Compact the backing array occasionally so it does not grow unbounded.
	if len(c.pendingWrites) == 0 {
		c.pendingWrites = nil
	}
	// PB-15: the batch leaves the queue here but is not durable until FlushReservations
	// returns; track it so flushAllPendingHeld can wait out the window instead of
	// returning with a racing StartWork's copy in limbo.
	c.beginFlushInFlightLocked()
	defer c.endFlushInFlight()
	c.mu.Unlock()

	dbCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
	defer cancel()
	if acquireAdmission {
		// FIX 4: the ticker flusher's reservation-flush pulls from the SEPARATE
		// maintenance budget so a client write storm cannot starve reservation
		// landing. The held-slot path (flushAllPendingHeld, acquireAdmission=false,
		// called while StartWork holds a CLIENT slot) acquires nothing here, so the
		// cap-1 anti-deadlock is untouched.
		release, ok := c.acquireMaintenance(dbCtx)
		if !ok {
			// Could not get an admission slot: requeue the batch so it is not dropped.
			c.requeueWrites(batch)
			return
		}
		defer release()
	}

	// Layer 3: pass headID + claimLease so the flush also RENEWS this head's dispatch
	// claim on each landed unit (off the hot path), keeping a held-but-unflushed
	// unit's claim from expiring under it. headID == zero (single-replica) disables
	// renewal inside FlushReservations.
	landed, err := c.deps.wuRepo.FlushReservations(dbCtx, batch, c.cfg.headID, c.cfg.claimLease)
	if err != nil {
		// Transient DB error: requeue so the reservations are retried next tick.
		c.requeueWrites(batch)
		c.logger.Warn("dispatch cache: reservation flush failed; requeued", "count", len(batch), "error", err)
		return
	}

	// Void any copy that did NOT land (a flush conflict: the unit is no longer QUEUED,
	// redundancy was already met, or this volunteer already holds a live copy). Remove
	// the in-memory hold so the cache does not count a copy it could not persist.
	//
	// Per-copy dispatch: a batch CAN legitimately carry several records for the SAME
	// unit (distinct volunteers — the parallel-copy case), so landed is matched on the
	// exact (work_unit, volunteer) pair, not just the unit id.
	landedPairs := make(map[[2]types.ID]bool, len(landed))
	for _, fc := range landed {
		landedPairs[[2]types.ID{fc.WorkUnitID, fc.VolunteerID}] = true
	}
	var conflicts []workunit.FlushReservation
	for _, rec := range batch {
		if !landedPairs[[2]types.ID{rec.WorkUnitID, rec.VolunteerID}] {
			conflicts = append(conflicts, rec)
		}
	}
	if len(conflicts) == 0 {
		return
	}
	// TB-61: a refused copy has two very different causes, and the flush could not tell
	// them apart. Per-volunteer refusals (post-failure cooldown, a live copy already held,
	// redundancy met by others) are right to BENCH: the unit is still QUEUED and another
	// volunteer can land it. But a unit that is no longer QUEUED — dead-lettered FAILED by
	// the fault monitor or the recovery sweeper, validated, rejected, or deleted — can
	// never land a copy for ANYONE, and a 60 s bench on it is the wrong tool: the bench
	// lapsed, the stale candidate re-admitted the same volunteer, the landing refused it
	// again, forever (one host on infra.scios.tech received nothing but one FAILED unit
	// for two weeks, ~1,200 refused cycles a day). The state writers now evict through
	// the transitioner's hook; this probe is the landing-side backstop for any writer
	// that does not, at one point read per refused unit — conflicts are rare by design
	// (each one is the WARN tripwire below).
	notQueued := c.notQueuedStates(dbCtx, conflicts)
	evicted := make(map[types.ID]bool, len(notQueued))
	for _, rec := range conflicts {
		if state, gone := notQueued[rec.WorkUnitID]; gone {
			if !evicted[rec.WorkUnitID] {
				evicted[rec.WorkUnitID] = true
				// Drop the candidate and EVERY holder (each pending copy of it would be
				// refused the same way) so it is not re-offered to anyone; the refill
				// nudge re-stages it only if it is QUEUED again (its predicate).
				c.InvalidateWorkUnit(rec.WorkUnitID)
			}
			c.logger.Warn("dispatch cache: hand-out copy did not land: work unit is no longer QUEUED; evicted the staged candidate",
				"work_unit_id", rec.WorkUnitID, "volunteer_id", rec.VolunteerID, "state", state)
			continue
		}
		c.voidNonLandedCopy(rec.WorkUnitID, rec.VolunteerID)
		// D-5 / TB-38 (5): a non-landed copy silently revokes a hand-out the volunteer
		// already received (redundancy was met, this volunteer already holds a live copy,
		// or it is in post-failure cooldown). voidNonLandedCopy also benches the volunteer
		// on the staged candidate so the same un-reservable unit is not re-offered to it
		// next tick. Warn, not Debug: a hand-out whose claim never became durable is the
		// TB-35 zombie-window shape, and its recurrence must be visible on a production
		// head.
		c.logger.Warn("dispatch cache: hand-out copy did not land (flush conflict); voided and benched volunteer on candidate",
			"work_unit_id", rec.WorkUnitID, "volunteer_id", rec.VolunteerID)
	}
}

// notQueuedStates reads the current state of every distinct unit among the refused
// flush records and returns those that are no longer QUEUED (state by unit id; a
// deleted unit reports as "" — gone is gone). One point read per unit, on the flush
// goroutine's DB budget. A read that fails for any other reason leaves the unit OUT of
// the map, so the caller falls back to the bench — the pre-TB-61 behavior, which
// self-corrects at the next refused flush; the failure is logged once per batch.
func (c *dispatchCache) notQueuedStates(ctx context.Context, conflicts []workunit.FlushReservation) map[types.ID]workunit.WorkUnitState {
	out := make(map[types.ID]workunit.WorkUnitState)
	seen := make(map[types.ID]bool, len(conflicts))
	warned := false
	for _, rec := range conflicts {
		if seen[rec.WorkUnitID] {
			continue
		}
		seen[rec.WorkUnitID] = true
		wu, err := c.deps.wuRepo.GetByID(ctx, rec.WorkUnitID)
		switch {
		case err != nil && isNotFound(err):
			out[rec.WorkUnitID] = ""
		case err != nil:
			if !warned {
				warned = true
				c.logger.Warn("dispatch cache: could not read the state of a refused unit; benching instead of evicting",
					"work_unit_id", rec.WorkUnitID, "error", err)
			}
		case wu == nil:
			out[rec.WorkUnitID] = ""
		case wu.State != workunit.WorkUnitStateQueued:
			out[rec.WorkUnitID] = wu.State
		}
	}
	return out
}

// requeueWrites prepends a batch back onto the pending queue (preserving order).
func (c *dispatchCache) requeueWrites(batch []workunit.FlushReservation) {
	if len(batch) == 0 {
		return
	}
	c.mu.Lock()
	c.pendingWrites = append(batch, c.pendingWrites...)
	c.mu.Unlock()
}

// flushSpotChecksOnce is the ticker entry point for the spot-check flush: it pulls
// from the maintenance admission budget (FIX 4).
func (c *dispatchCache) flushSpotChecksOnce(ctx context.Context) {
	c.flushSpotChecks(ctx, true)
}

// flushSpotChecks drains pending spot-check markings: each is MarkSpotCheck +
// ReserveCopy (land the spot-check copy row). The unit stays QUEUED so a second
// corroborating volunteer can still be dispatched it. Unlike the NORMAL flush, a
// spot-check that fails to land (the unit is no longer QUEUED) voids the in-memory hold.
//
// When acquireAdmission is true (the ticker) each landing pulls a maintenance
// admission slot; when false the caller already holds a CLIENT slot
// (flushAllPendingHeld — the held-slot forced flush, PB-15) and no slot is taken,
// mirroring flushBatch's held-slot contract.
func (c *dispatchCache) flushSpotChecks(ctx context.Context, acquireAdmission bool) {
	c.mu.Lock()
	if len(c.pendingSpotChecks) == 0 {
		c.mu.Unlock()
		return
	}
	take := len(c.pendingSpotChecks)
	if take > c.cfg.flushBatchSize {
		take = c.cfg.flushBatchSize
	}
	batch := make([]spotCheckWrite, take)
	copy(batch, c.pendingSpotChecks[:take])
	c.pendingSpotChecks = c.pendingSpotChecks[take:]
	if len(c.pendingSpotChecks) == 0 {
		c.pendingSpotChecks = nil
	}
	// PB-15: like the reservation flush, a snapshotted spot-check batch is in neither
	// the queue nor the DB until it lands; track it so the held-slot forced flush can
	// wait out the window.
	c.beginFlushInFlightLocked()
	defer c.endFlushInFlight()
	c.mu.Unlock()

	for _, sc := range batch {
		dbCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
		release := func() {}
		if acquireAdmission {
			// FIX 4: the spot-check landing (MarkSpotCheck + ReserveCopy + history
			// row) is part of the flusher goroutine and is correctness-bearing for
			// spot-check deferral, so it pulls from the SEPARATE maintenance budget. After
			// FIX 3, Submit/Abandon hold heavier client slots; leaving this on the client
			// budget would let a write storm starve spot-check landing MORE than at HEAD.
			var ok bool
			release, ok = c.acquireMaintenance(dbCtx)
			if !ok {
				cancel()
				c.requeueSpotChecks([]spotCheckWrite{sc})
				continue
			}
		}
		if err := c.deps.wuRepo.MarkSpotCheck(dbCtx, sc.workUnitID); err != nil {
			release()
			cancel()
			// Could not mark (unit gone / not QUEUED): void the in-memory hold.
			c.releaseInMem(sc.workUnitID, sc.volunteerID)
			c.logger.Warn("dispatch cache: spot-check mark failed; voided",
				"work_unit_id", sc.workUnitID, "error", err)
			continue
		}
		// Land the spot-check copy as a RESERVED copy row (per-copy model). A
		// spot-check unit's effective deadline still governs its buffered hold.
		deadline := int(time.Until(sc.reservedUntil).Seconds())
		if deadline < 0 {
			deadline = 0
		}
		if _, err := c.deps.wuRepo.ReserveCopy(dbCtx, sc.workUnitID, sc.volunteerID, sc.hostID, sc.reservedUntil, deadline); err != nil {
			release()
			cancel()
			c.releaseInMem(sc.workUnitID, sc.volunteerID)
			c.logger.Warn("dispatch cache: spot-check copy reserve failed; voided",
				"work_unit_id", sc.workUnitID, "error", err)
			continue
		}
		release()
		cancel()
	}
}

// requeueSpotChecks prepends spot-check writes back onto the queue.
func (c *dispatchCache) requeueSpotChecks(batch []spotCheckWrite) {
	if len(batch) == 0 {
		return
	}
	c.mu.Lock()
	c.pendingSpotChecks = append(batch, c.pendingSpotChecks...)
	c.mu.Unlock()
}

// pendingWriteCount returns the queued reservation-write count (for tests and
// the lettuce_dispatch_pending_reservation_writes gauge).
func (c *dispatchCache) pendingWriteCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pendingWrites)
}

// pendingSpotCheckCount returns the queued spot-check-write count (for the
// lettuce_dispatch_pending_spot_check_writes gauge).
func (c *dispatchCache) pendingSpotCheckCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pendingSpotChecks)
}

// --- reconciler --------------------------------------------------------------

// runReconciler periodically rebuilds the per-volunteer inflight counters from the
// authoritative DB counts so crash/drift cannot cause permanent over-admission.
func (c *dispatchCache) runReconciler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = defaultReconcileInterval
	}
	c.logger.Info("dispatch cache reconciler starting", "interval", interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.logger.Info("dispatch cache reconciler stopping")
			return
		case <-ticker.C:
			c.reconcileOnce(ctx)
		}
	}
}

// NoteVolunteerHeld records the set of work units a MACHINE reports holding on a
// RequestWorkUnit (every buffered and running unit it currently has), keyed by
// the requesting host's effective id (TODO #19) so two machines under one key never evict
// each other's buffers. volunteerID (the account) is kept so the reconcile can drop the
// released unit from the account-keyed in-memory ledger. Cheap and purely in-memory — it
// does NOT touch Postgres, so it stays off the request hot path; the DB reconciliation
// happens on the reconciler tick.
func (c *dispatchCache) NoteVolunteerHeld(volunteerID, hostID types.ID, held []types.ID) {
	set := make(map[types.ID]struct{}, len(held))
	for _, id := range held {
		set[id] = struct{}{}
	}
	c.heldMu.Lock()
	c.heldReports[hostID] = heldReport{units: set, account: volunteerID, at: c.now()}
	c.heldMu.Unlock()
}

// reconcileHeldCopies releases each machine's live reservations that it no longer holds,
// per the held set it last reported. This is the durable correction for a client whose
// state and the head's reservations have diverged — a client that dropped its buffer
// across a restart, a client killed mid-run, or a head restart that left copies in the DB
// the volunteer no longer tracks: the stale copy is closed, its work unit redispatches at
// once, and it stops counting against the machine's inflight cap. Only reports fresh
// enough to trust are acted on (a machine that stopped polling has its copies reclaimed by
// the deadline instead), and a copy is released only if it was created before BOTH the
// machine's last report and the grace window — so the batch that filled a now-quiet
// client's buffer (created after its last report) and a just-handed copy are never wrongly
// reaped.
//
// RUN-STARTED copies are released too (TB-13). The client reports its running units on
// every request for exactly this reason, and without acting on that report a holder that
// died mid-run kept its claim for the leaf's entire deadline — long enough (5 h on current
// leaves) to consume a new volunteer's whole in-flight quota and leave it refused with no
// explanation. A released RUNNING copy is wasted compute, so unlike a returned buffer
// entry it records a bad reliability outcome for the machine, matching what the deadline
// sweep would have recorded hours later.
//
// This trusts the client's report for running work, so it REQUIRES a client that sends the
// held set (volunteer-CLI v0.10.0+). An older client reports nothing and would have its
// running copies reaped; per the alpha compatibility policy that is a coordinated cutover,
// not a reason to keep the lockout.
func (c *dispatchCache) reconcileHeldCopies(ctx context.Context) {
	now := c.now()

	// Snapshot fresh reports and prune stale ones (a returning machine re-reports). Keyed
	// per host; account carried for the in-memory release.
	type pending struct {
		host     types.ID
		account  types.ID
		held     []types.ID
		reported time.Time
	}
	var todo []pending
	c.heldMu.Lock()
	for host, r := range c.heldReports {
		if now.Sub(r.at) > heldReportFreshness {
			delete(c.heldReports, host)
			continue
		}
		held := make([]types.ID, 0, len(r.units))
		for u := range r.units {
			held = append(held, u)
		}
		todo = append(todo, pending{host: host, account: r.account, held: held, reported: r.at})
	}
	c.heldMu.Unlock()
	if len(todo) == 0 {
		return
	}

	graceCutoff := now.Add(-reconcileGracePeriod)
	releasedAny := false
	for _, p := range todo {
		// Reap only copies created BEFORE the volunteer's last held report: a copy newer
		// than the report could not have been in it (the volunteer had not received it when
		// it built the request), so reaping it would drop work the volunteer holds but has
		// not yet had the chance to report — e.g. the batch that filled its buffer, after
		// which a full client stops requesting and goes quiet. The grace window further
		// guards a just-handed copy. So reap iff created < min(report time, now - grace).
		cutoff := graceCutoff
		if p.reported.Before(cutoff) {
			cutoff = p.reported
		}
		relCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
		release, ok := c.acquireMaintenance(relCtx)
		if !ok {
			cancel()
			continue // admission/ctx pressure: retry on the next tick
		}
		// Release by HOST (TODO #19): only THIS machine's copies it no longer holds, so
		// host A's report never reaps host B's.
		released, err := c.deps.wuRepo.ReleaseStaleHeldCopies(relCtx, p.host, p.held, cutoff)
		release()
		cancel()
		if err != nil {
			c.logger.Warn("dispatch cache: held-copy reconcile failed", "host_id", p.host, "error", err)
			continue
		}
		if len(released) == 0 {
			continue
		}
		releasedAny = true
		// Close the released copies in this replica's in-memory ledger the way the database
		// closed them: the hold and the machine's in-flight count go, and the still-staged
		// candidate benches the holder for the cooldown the landing now enforces (RETURNED
		// for an un-started copy, ABANDONED for a started one), so the machine is not
		// re-offered the unit on its next poll only to have the copy refused. The in-memory
		// holders key on the ACCOUNT, so close by account (the host's owner). The hold part is
		// a no-op for copies this replica never held in memory (a run-started copy, whose hold
		// onRunStart already dropped, or one recovered from the DB after a head restart); the
		// inflight recount that follows this reconcile corrects those.
		startedCount := 0
		c.mu.Lock()
		for _, rc := range released {
			how := copyReturned
			if rc.Started {
				how = copyFailed
				startedCount++
			}
			c.closeCopyLocked(rc.WorkUnitID, p.account, how)
		}
		c.mu.Unlock()
		// A lost RUNNING copy is wasted work and a bad reliability signal for the machine
		// that held it — the same signal the fault monitor records when such a copy finally
		// times out. Recording it here keeps that signal instead of dropping it in exchange
		// for the faster release. Best-effort: pure dispatch shaping, never correctness-
		// bearing, so a failure is logged and the reconcile continues. Un-started copies
		// stay unpenalized (#59): returning buffered work promptly is cooperative.
		if c.deps.reliabilityRepo != nil {
			for i := 0; i < startedCount; i++ {
				if rerr := c.deps.reliabilityRepo.RecordOutcome(ctx, p.host, false); rerr != nil {
					c.logger.Warn("dispatch cache: failed to record host reliability for released running copy",
						"host_id", p.host, "error", rerr)
					break
				}
			}
		}
		c.logger.Info("dispatch cache: released stale held reservations",
			"host_id", p.host, "volunteer_id", p.account,
			"released", len(released), "released_running", startedCount)
	}
	if releasedAny {
		c.signalRefill()
	}
}

// reconcileOnce reconciles the in-memory inflight counters with the authoritative DB
// per-MACHINE count (TODO #19). The DB count (active history rows + live reservations,
// keyed by COALESCE(host_id, volunteer_id)) is authoritative; the in-memory deltas for
// not-yet-flushed reservations are layered on top so a freshly handed-out (still-
// unflushed) reservation is not under-counted. Both are keyed on the effective host id,
// which equals the account id for a copy with no host — so the keys agree everywhere.
func (c *dispatchCache) reconcileOnce(ctx context.Context) {
	// First release any reservations machines no longer hold, so the freed copies are
	// reflected in the authoritative inflight counts recomputed below.
	c.reconcileHeldCopies(ctx)
	c.pruneStarveLog()
	c.pruneFallbackRuns()
	c.pruneCorrelationGroups()
	c.releaseLapsedHolds()

	dbCtx, cancel := context.WithTimeout(ctx, dispatchDBTimeout)
	defer cancel()
	release, ok := c.acquire(dbCtx)
	if !ok {
		return
	}
	defer release()
	c.reconcileCorrelationGroups(dbCtx)
	dbCounts, err := c.deps.wuRepo.CountActiveByHost(dbCtx)
	if err != nil {
		c.logger.Warn("dispatch cache: inflight reconcile failed", "error", err)
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Count not-yet-flushed in-memory reservations per MACHINE (these may not yet be
	// reflected in dbCounts). The pending write carries a nullable host id; meterID folds
	// a no-host write onto the account id, matching CountActiveByHost's COALESCE.
	pending := make(map[types.ID]int)
	for _, holds := range c.reservedInMem {
		for _, h := range holds {
			if h.confirming {
				pending[h.hostID]++
			}
		}
	}
	for _, rec := range c.pendingWrites {
		pending[meterID(rec.VolunteerID, rec.HostID)]++
	}
	for _, rec := range c.pendingSpotChecks {
		pending[meterID(rec.volunteerID, rec.hostID)]++
	}
	next := make(map[types.ID]int)
	for host, n := range dbCounts {
		next[host] = n
	}
	for host, n := range pending {
		next[host] += n
	}
	// D-4: report the drift the reconcile is about to correct, but only when the
	// authoritative recount actually differs from the in-memory counters (a steady-state
	// tick stays silent). Guarded by Enabled so the comparison loops run only when Debug
	// is on.
	if c.logger.Enabled(context.Background(), slog.LevelDebug) {
		changed := 0
		oldTotal := 0
		newTotal := 0
		for vol, n := range c.inflight {
			oldTotal += n
			if next[vol] != n {
				changed++
			}
		}
		for vol, n := range next {
			newTotal += n
			if _, ok := c.inflight[vol]; !ok && n != 0 {
				changed++
			}
		}
		if changed > 0 {
			c.logger.Debug("dispatch cache: inflight reconcile corrected drift",
				"volunteers_changed", changed, "old_total", oldTotal, "new_total", newTotal)
		}
	}
	c.inflight = next

	// Prune per-volunteer send-clock entries older than the min-send interval: such an
	// entry can never throttle again, so dropping it keeps lastHandOut bounded by the
	// volunteers seen within one interval rather than the lifetime set.
	if c.cfg.minSendInterval > 0 {
		cutoff := c.now().Add(-c.cfg.minSendInterval)
		for vol, at := range c.lastHandOut {
			if at.Before(cutoff) {
				delete(c.lastHandOut, vol)
			}
		}
	}
}

// lapsedHoldGrace is how long past its own lease an in-memory hold may linger before
// releaseLapsedHolds drops it: comfortably longer than the fault monitor's scan
// interval, so the reaper's close — which releases the hold directly (TB-82) — gets
// there first on the replica that runs the sweep, and this only catches what no
// close-time path told this replica about.
const lapsedHoldGrace = 5 * time.Minute

// releaseLapsedHolds drops every in-memory hold whose lease lapsed more than
// lapsedHoldGrace ago — the reconcile-time backstop behind TB-82. A hold's lease is
// the copy row's reserved_until: once it passes, the copy is either run-started (the
// hold already converted, onRunStart) or reaped by the fault monitor's lapsed-
// reservation sweep (closed ABANDONED, so the SQL gate refuses this holder anyway).
// Either way the hold is a fossil, and a fossil hold kept its unit excluded from
// refill and its staged candidate counting a holder that no longer existed — the
// shape that left two units offered to nobody for 30 days. The close-time paths
// (AbandonWorkUnit, the reaper) release holds as they close; this catches a close
// this replica never heard of (another replica's sweep, or a future writer that
// forgets to say so) within one reconcile tick of the grace instead of never.
func (c *dispatchCache) releaseLapsedHolds() {
	cutoff := c.now().Add(-lapsedHoldGrace)
	c.mu.Lock()
	defer c.mu.Unlock()
	released := 0
	for unitID, holders := range c.reservedInMem {
		for acct, hc := range holders {
			if hc.reservedUntil.Before(cutoff) {
				c.releaseInMemLocked(unitID, acct)
				c.uncountCorrLiveLocked(unitID, acct, true)
				released++
			}
		}
	}
	if released > 0 {
		c.logger.Warn("dispatch cache: released in-memory holds whose lease lapsed unannounced",
			"released", released, "grace", lapsedHoldGrace)
	}
}

// pruneStarveLog drops starvation-log clock entries older than the throttle window: such
// an entry can never suppress a line again, so it is pure residue. Takes only starveMu —
// called before the reconcile takes the main lock, so the two are never nested.
func (c *dispatchCache) pruneStarveLog() {
	cutoff := c.now().Add(-starveLogInterval)
	c.starveMu.Lock()
	defer c.starveMu.Unlock()
	for host, at := range c.lastStarveLog {
		if at.Before(cutoff) {
			delete(c.lastStarveLog, host)
		}
	}
}

// --- capability matching -----------------------------------------------------

// leafMatchesCapabilities re-checks the volunteer's capability fit against the leaf
// in memory, ported verbatim from FindNextAssignable's SQL predicates (cpu cores,
// max_memory_mb budget, disk, GPU required/vram/vendor/compute-capability, runtime).
func leafMatchesCapabilities(lf *leaf.Leaf, opts workunit.AssignmentOptions) bool {
	return programMismatch(lf.ResourceRequirements, &lf.ExecutionConfig, opts) == rejectNone
}

// The final check uses the same immutable program and leaf requirements
// as buildWorkUnitAssignment, including the runtime supported by each GPU.
func pinnedProgramFits(lf *leaf.Leaf, ec *leaf.ExecutionConfig, opts workunit.AssignmentOptions, deadline int) bool {
	return ec != nil && programMismatch(lf.ResourceRequirements, ec, opts) == rejectNone &&
		workunit.FeasibleByDeadline(ec.RscFpopsEst, opts.BenchmarkFPOPS, deadline)
}

func programMismatch(rr leaf.ResourceRequirements, ec *leaf.ExecutionConfig, opts workunit.AssignmentOptions) rejectReason {
	if !programMatchesResources(rr, ec, opts) {
		return rejectCapabilityMismatch
	}
	if len(ec.SharedArtifacts) > 0 && !opts.SupportsSharedArtifacts {
		return rejectSharedArtifacts
	}
	return rejectNone
}

func programMatchesResources(rr leaf.ResourceRequirements, ec *leaf.ExecutionConfig, opts workunit.AssignmentOptions) bool {
	runtime := ec.Runtime
	if runtime == "" {
		runtime = leaf.RuntimeNative
	}

	// Cores and memory are matched against the budgets of the leaf's runtime: a
	// NATIVE or WASM leaf against the machine's own limits, a CONTAINER leaf
	// against the figures clipped to the container engine's VM (TB-85).
	maxCPUCores, maxMemoryMB := opts.BudgetsFor(runtime)
	// CPU cores: leaf min must fit the volunteer's budget.
	if rr.MinCPUCores > maxCPUCores {
		return false
	}
	// Memory: the container limit (execution_config.max_memory_mb), the single
	// source of truth, must fit the volunteer's budget.
	if ec.MaxMemoryMB > maxMemoryMB {
		return false
	}
	// Disk.
	if int64(rr.MinDiskMB) > opts.MaxDiskMB {
		return false
	}
	if !containsString(opts.AvailableRuntimes, runtime) {
		return false
	}
	if runtime == leaf.RuntimeNative && (opts.NativePlatform == "" || ec.Binaries[opts.NativePlatform] == "") {
		return false
	}
	if !rr.GPURequired && !ec.GPURequired {
		return true
	}
	// One card must satisfy every condition. Combining the VRAM of the
	// largest device with the vendor of another would strand this job.
	vendor := strings.ToUpper(strings.TrimSpace(ec.GPUType))
	if vendor == leaf.GPUTypeMetal {
		vendor = leaf.GPUTypeApple
	}
	for _, card := range opts.GPUOffers {
		if card.Runtime != runtime || card.AllowedVRAMMB < rr.MinGPUVRAMMB {
			continue
		}
		if vendor != "" && vendor != leaf.GPUTypeAny && card.Vendor != vendor {
			continue
		}
		if cc := rr.GPUComputeCapability; cc != nil && *cc != "" && card.ComputeCapability != *cc {
			continue
		}
		return true
	}
	return false
}

// benchSet builds a candidate's timed bench map from the refill snapshot's
// per-volunteer benching outcomes (nil for an empty/absent slice, so an unstaged
// candidate carries a nil — not empty — map, read as "no members" at no allocation
// cost). Each entry mirrors the SQL cooldown gate exactly (PB-9): a bench outcome
// lapses one cooldown window (~one deadline, floor 1s — GREATEST(deadline_seconds, 1))
// after it; a RETURNED give-back (TB-35) lapses after the short re-offer throttle
// (ReturnedReofferCooldownSeconds) instead. Either way the pool-exhausted fallback may
// re-admit the volunteer benchPoolExhaustedGraceSeconds after the outcome if the unit
// is still uncovered. A volunteer with entries of both kinds keeps whichever bench
// holds longest (the SQL gate refuses while ANY arm refuses).
func benchSet(benched []workunit.BenchedVolunteer, deadlineSeconds int) map[types.ID]benchEntry {
	if len(benched) == 0 {
		return nil
	}
	s := make(map[types.ID]benchEntry, len(benched))
	for _, b := range benched {
		e := benchEntryFor(b.OutcomeAt, b.Returned, deadlineSeconds)
		if prev, ok := s[b.VolunteerID]; ok {
			if prev.until.After(e.until) {
				e.until = prev.until
			}
			if prev.fallbackAt.After(e.fallbackAt) {
				e.fallbackAt = prev.fallbackAt
			}
		}
		s[b.VolunteerID] = e
	}
	return s
}

// benchEntryFor computes one benching outcome's timed window, the single formula the
// refill snapshot (benchSet) and the live close path (onCopyClosed, TB-40) share so
// the two can never drift: ~one deadline for a benching outcome (floor 1 s —
// GREATEST(deadline_seconds, 1) parity with the SQL gate), the short re-offer
// throttle for a RETURNED give-back (TB-35), and either way the pool-exhausted
// fallback moment (outcome + benchPoolExhaustedGraceSeconds).
func benchEntryFor(outcomeAt time.Time, returned bool, deadlineSeconds int) benchEntry {
	window := time.Duration(deadlineSeconds) * time.Second
	if window < time.Second {
		window = time.Second
	}
	if returned {
		window = workunit.ReturnedReofferCooldownSeconds * time.Second
	}
	return benchEntry{
		until:      outcomeAt.Add(window),
		fallbackAt: outcomeAt.Add(benchPoolExhaustedGraceSeconds * time.Second),
	}
}

// strSet builds a set from a slice of strings (nil for an empty/absent slice, so an
// unstaged candidate carries a nil — not empty — map, read as "no members" at no
// allocation cost). The string twin of idSet, for the subject-keyed contributor set.
func strSet(ss []string) map[string]struct{} {
	if len(ss) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(ss))
	for _, v := range ss {
		s[v] = struct{}{}
	}
	return s
}

func idSet(ids []types.ID) map[types.ID]struct{} {
	if len(ids) == 0 {
		return nil
	}
	s := make(map[types.ID]struct{}, len(ids))
	for _, id := range ids {
		s[id] = struct{}{}
	}
	return s
}

func priorityRank(p workunit.WorkUnitPriority) int {
	switch p {
	case workunit.WorkUnitPriorityCritical:
		return 3
	case workunit.WorkUnitPriorityHigh:
		return 2
	default:
		return 1
	}
}

// sortReadyLocked orders ready candidates by priority DESC, then seeded SHA-256
// dispatch hash ASC, then created_at ASC — matching SQL dispatchOrderBySQL when
// shuffleSeed is configured. Caller holds mu.
func (c *dispatchCache) sortReadyLocked() {
	if c.cfg.shuffleSeed == "" || len(c.ready) <= 1 {
		return
	}
	seed := c.cfg.shuffleSeed
	sort.SliceStable(c.ready, func(i, j int) bool {
		pi, pj := priorityRank(c.ready[i].unit.Priority), priorityRank(c.ready[j].unit.Priority)
		if pi != pj {
			return pi > pj
		}
		hi := workunit.DispatchOrderHash(seed, c.ready[i].unit.LeafID, c.ready[i].unit.ID)
		hj := workunit.DispatchOrderHash(seed, c.ready[j].unit.LeafID, c.ready[j].unit.ID)
		if hi != hj {
			return hi < hj
		}
		return c.ready[i].unit.CreatedAt.Before(c.ready[j].unit.CreatedAt)
	})
}

func (c *dispatchCache) excludedByCorrelationGroupLocked(cand candidate, subject string, hostKey types.ID) bool {
	cg := cand.unit.CorrelationKey()
	if cg == "" {
		return false
	}
	return c.excludedByCorrelationGroupKeyLocked(cg, cand.unit.ID, cand.corrDurableSubjects, cand.corrDurableHosts, cand.corrLiveCopies, subject, hostKey)
}

func (c *dispatchCache) excludedByCorrelationGroupKeyLocked(
	cg string,
	selfUnitID types.ID,
	durableSubjects map[string]struct{},
	durableHosts map[types.ID]struct{},
	stagedLive []workunit.CorrelationLiveCopy,
	subject string,
	hostKey types.ID,
) bool {
	if cg == "" {
		return false
	}
	if _, ok := durableSubjects[subject]; ok {
		return true
	}
	if _, ok := durableHosts[hostKey]; ok {
		return true
	}
	for _, lc := range stagedLive {
		if lc.WorkUnitID != selfUnitID && (lc.Subject == subject || lc.HostKey == hostKey) {
			return true
		}
	}
	if live := c.corrLive[cg]; live != nil {
		for k, p := range live {
			if k.unitID != selfUnitID && (p.subject == subject || p.hostKey == hostKey) {
				return true
			}
		}
	}
	if comp := c.corrCompleted[cg]; comp != nil {
		if _, ok := comp.subjects[subject]; ok {
			return true
		}
		if _, ok := comp.hosts[hostKey]; ok {
			return true
		}
	}
	return false
}

func (c *dispatchCache) recordCorrLiveLocked(cg string, unitID, volunteerID, hostKey types.ID, subject string) {
	if cg == "" {
		return
	}
	if c.unitCorrGroup == nil {
		c.unitCorrGroup = make(map[types.ID]string)
	}
	if c.corrLive == nil {
		c.corrLive = make(map[string]map[corrCopyKey]corrParticipant)
	}
	c.unitCorrGroup[unitID] = cg
	m := c.corrLive[cg]
	if m == nil {
		m = make(map[corrCopyKey]corrParticipant)
		c.corrLive[cg] = m
	}
	m[corrCopyKey{unitID: unitID, volunteerID: volunteerID}] = corrParticipant{
		subject: subject,
		hostKey: hostKey,
	}
}

func (c *dispatchCache) uncountCorrLiveLocked(unitID, volunteerID types.ID, dropFromStagedSnapshots bool) {
	cg := c.unitCorrGroup[unitID]
	if cg != "" {
		if m := c.corrLive[cg]; m != nil {
			delete(m, corrCopyKey{unitID: unitID, volunteerID: volunteerID})
			if len(m) == 0 {
				delete(c.corrLive, cg)
			}
		}
	} else {
		for g, m := range c.corrLive {
			if _, ok := m[corrCopyKey{unitID: unitID, volunteerID: volunteerID}]; ok {
				cg = g
				delete(m, corrCopyKey{unitID: unitID, volunteerID: volunteerID})
				if len(m) == 0 {
					delete(c.corrLive, g)
				}
				break
			}
		}
	}
	if !dropFromStagedSnapshots {
		return
	}
	for i := range c.ready {
		if cg != "" && c.ready[i].unit.CorrelationKey() != cg {
			continue
		}
		live := c.ready[i].corrLiveCopies
		if len(live) == 0 {
			continue
		}
		kept := live[:0]
		for _, lc := range live {
			if lc.WorkUnitID == unitID && lc.VolunteerID == volunteerID {
				continue
			}
			kept = append(kept, lc)
		}
		if len(kept) == 0 {
			c.ready[i].corrLiveCopies = nil
		} else {
			c.ready[i].corrLiveCopies = kept
		}
	}
}

// onCorrelationCompleted moves a submitted copy on a correlated unit from live
// correlation tracking into post-staging durable correlation exclusions so any
// sibling/check units still staged in ready immediately exclude both the submitter's
// principal subject and effective host.
func (c *dispatchCache) onCorrelationCompleted(cg string, unitID, volunteerID, hostKey types.ID, subject string) {
	if cg == "" {
		return
	}
	if subject == "" {
		subject = trust.SubjectForVolunteerID(volunteerID)
		if ident := c.peekIdentity(volunteerID); ident != nil && ident.trustSubject != "" {
			subject = ident.trustSubject
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := c.corrLive[cg]; m != nil {
		delete(m, corrCopyKey{unitID: unitID, volunteerID: volunteerID})
		if len(m) == 0 {
			delete(c.corrLive, cg)
		}
	}
	if c.corrCompleted == nil {
		c.corrCompleted = make(map[string]*corrCompletedSet)
	}
	comp := c.corrCompleted[cg]
	if comp == nil {
		comp = &corrCompletedSet{
			subjects: make(map[string]struct{}),
			hosts:    make(map[types.ID]struct{}),
		}
		c.corrCompleted[cg] = comp
	}
	comp.subjects[subject] = struct{}{}
	comp.hosts[hostKey] = struct{}{}
}

func (c *dispatchCache) pruneCorrelationGroups() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.corrCompleted) == 0 && len(c.unitCorrGroup) == 0 {
		return
	}
	stagedGroups := make(map[string]struct{}, len(c.ready))
	activeUnits := make(map[types.ID]struct{}, len(c.ready)+len(c.reservedInMem))
	for i := range c.ready {
		activeUnits[c.ready[i].unit.ID] = struct{}{}
		if cg := c.ready[i].unit.CorrelationKey(); cg != "" {
			stagedGroups[cg] = struct{}{}
		}
	}
	for uid := range c.reservedInMem {
		activeUnits[uid] = struct{}{}
	}
	for _, m := range c.corrLive {
		for k := range m {
			activeUnits[k.unitID] = struct{}{}
		}
	}
	for cg := range c.corrCompleted {
		if _, needed := stagedGroups[cg]; !needed {
			delete(c.corrCompleted, cg)
		}
	}
	for uid := range c.unitCorrGroup {
		if _, active := activeUnits[uid]; !active {
			delete(c.unitCorrGroup, uid)
		}
	}
}

// contributorSets builds a staged candidate's contributor bookkeeping from the refill
// snapshot: the union of live and pending subjects that eligibleLocked excludes, the
// pending subset (never removed while staged), and the live copies by holder account
// (removed by uncountLiveCopy when one closes without a result). A live copy whose
// holder's standing neutralized it is marked, so its close takes it back out of
// probationCoverage too.
func contributorSets(live []workunit.LiveContributor, pending []string) (map[string]struct{}, map[string]struct{}, map[types.ID]liveCopy) {
	pendingSet := strSet(pending)
	var contributors map[string]struct{}
	if len(live)+len(pending) > 0 {
		contributors = make(map[string]struct{}, len(live)+len(pending))
	}
	for s := range pendingSet {
		contributors[s] = struct{}{}
	}
	var copies map[types.ID]liveCopy
	if len(live) > 0 {
		copies = make(map[types.ID]liveCopy, len(live))
	}
	for _, lc := range live {
		contributors[lc.Subject] = struct{}{}
		copies[lc.VolunteerID] = liveCopy{subject: lc.Subject, nonCountable: !lc.Countable}
	}
	return contributors, pendingSet, copies
}

func containsID(ids []types.ID, target types.ID) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func containsString(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

// isNotFound reports whether err is a 404 APIError (volunteer/leaf/unit not found).
func isNotFound(err error) bool {
	apiErr, ok := err.(*apierror.APIError)
	return ok && apiErr.HTTPStatus == 404
}
