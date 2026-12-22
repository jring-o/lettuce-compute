package daemon

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// PreFetchItem is a fetched+prepared WU waiting for an open slot.
type PreFetchItem struct {
	WU      *runtime.WorkUnit
	WUResp  *lettucev1.WorkUnitAssignment
	Prep    *runtime.PrepareResult
	Runtime runtime.Runtime
	Conn    *ServerConnection
	FetchedAt time.Time

	// BlockedSince is when this buffered unit first failed slot admission
	// (zero = never refused); it keys the once-per-unit capacity-wait log and
	// the wait duration reported when the unit finally starts (TB-23).
	BlockedSince time.Time
	// BlockedReason is the kind of admission refusal (refusalKind) last seen
	// for this unit, so the 1-second slot tick logs a new kind of reason, not
	// the same one again (TB-91).
	BlockedReason string
	// TimesSkipped counts units started past this one while it waited for
	// capacity — PopFit's starvation guard (TB-22).
	TimesSkipped int
	// RunStarted marks a unit the volunteer restarted: its head already holds
	// it as running here, so it is started as asked, not judged again for the
	// buffer's give-backs.
	RunStarted bool
	// Worker identifies the resumed native process of an item whose Prep
	// has an OrphanPID, so the slot can verify it before stopping it.
	Worker *savedWorker
}

// StartBy is when the buffer gives this unit up if no slot has started it:
// the earlier of the moment DropExpiring drops it (1 − threshold of its
// deadline after fetch) and margin before its reservation window lapses
// (DropLapsedReservations). Zero when the unit has neither a deadline nor a
// reservation window. It is the countdown a volunteer needs for a queued unit:
// the unit's deadline is counted afresh from the moment a slot starts it, so
// while it waits the only clock that matters is this one — a queue deep enough
// to reach the drop returns the unit unrun while a deadline counted from fetch
// still looks distant.
func (item *PreFetchItem) StartBy(threshold float64, margin time.Duration) time.Time {
	if item == nil || item.WU == nil {
		return time.Time{}
	}
	var by time.Time
	if item.WU.DeadlineSeconds > 0 {
		deadline := time.Duration(item.WU.DeadlineSeconds) * time.Second
		by = item.FetchedAt.Add(time.Duration(float64(deadline) * (1.0 - threshold)))
	}
	if item.WU.ReservedUntilUnix > 0 {
		lapse := time.Unix(item.WU.ReservedUntilUnix, 0).Add(-margin)
		if by.IsZero() || lapse.Before(by) {
			by = lapse
		}
	}
	return by
}

// PreFetchQueue is a thread-safe queue of pre-fetched work units.
type PreFetchQueue struct {
	mu       sync.Mutex
	items    []*PreFetchItem
	// starting holds items popped for a slot whose activation has not finished
	// (between fillSlots' PopFit and its FinishStart call). Such a unit is in
	// neither items nor an active slot, so without this set every slot start
	// opens a window where buffer accounting undercounts by one unit — long
	// enough for the fetcher to judge the buffer "not full", request one more
	// unit, and have the TB-32 arrival guard bounce that unit back to the head
	// when the count recovers before it lands (TB-33).
	starting map[string]*PreFetchItem
	maxDepth int
	logger   *slog.Logger
	notify   chan struct{} // signaled when an item is pushed
}

// NewPreFetchQueue creates a new pre-fetch queue with the given max depth.
func NewPreFetchQueue(maxDepth int, logger *slog.Logger) *PreFetchQueue {
	if maxDepth <= 0 {
		maxDepth = 3
	}
	return &PreFetchQueue{
		starting: make(map[string]*PreFetchItem),
		maxDepth: maxDepth,
		logger:   logger,
		notify:   make(chan struct{}, 1),
	}
}

// Notify returns a channel that is signaled when an item is pushed.
func (q *PreFetchQueue) Notify() <-chan struct{} {
	return q.notify
}

// Push adds an item to the back of the queue. Returns error if full.
func (q *PreFetchQueue) Push(item *PreFetchItem) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) >= q.maxDepth {
		return fmt.Errorf("prefetch queue is full (%d/%d)", len(q.items), q.maxDepth)
	}
	q.items = append(q.items, item)
	// Non-blocking signal that a new item is available.
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return nil
}

// PushFront adds an item at the front of the queue, whatever its depth: a
// unit the volunteer restarted goes back ahead of everything waiting, so it
// is the next to start.
func (q *PreFetchQueue) PushFront(item *PreFetchItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append([]*PreFetchItem{item}, q.items...)
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// maxBackfillStarts bounds how many DELAYING units may start past a buffered
// unit that does not currently fit (see PopFit). Once a unit has been jumped
// this many times by backfills that could postpone its own admission, no
// further such backfill may pass it, so running work drains and the skipped
// unit gets the next free slot instead of being starved by a steady stream of
// competing units. If capacity never frees, the reservation and deadline drops
// (DropLapsedReservations, DropExpiring) remain the backstop.
const maxBackfillStarts = 16

// PopFit removes and returns the first item (in FIFO order) accepted by fits
// and vetoed by no starvation-capped item ahead of it, leaving every other
// item in place and in order. Selecting an item past the front is a backfill:
// a unit the machine cannot currently fit no longer idles a free slot while
// fitting units wait behind it (TB-22).
//
// mayDelay(blocked, candidate) reports whether starting candidate now could
// postpone blocked's own admission. Only such jumps count against a waiting
// unit's TimesSkipped, and only such candidates are refused once the unit's
// count reaches maxBackfillStarts — a harmless backfill (one whose booking
// coexists with the waiting unit's) passes freely however often the unit has
// been jumped. TB-45 is the cap doing neither: it stopped the whole scan AT a
// capped item, freezing every unit behind it and idling a slot for as long as
// the running work lasted, while blocking exactly the backfills that could
// not have delayed the capped unit by one second.
//
// holds(blocked, candidate), when non-nil, is a veto with no tolerance: it
// reports that candidate would take capacity blocked is waiting for, and such
// a candidate may not pass blocked at all. The daemon uses it for cores
//: a unit waiting for more cores than are free would otherwise wait
// behind every narrow unit that fits the moment one core frees, however many
// of them jumped it.
//
// Returns nil if no acceptable item is reachable. The predicates are called
// while holding the queue lock, so they must not call back into the queue.
func (q *PreFetchQueue) PopFit(fits func(*PreFetchItem) bool, mayDelay, holds func(blocked, candidate *PreFetchItem) bool) *PreFetchItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := q.scanFit(fits, mayDelay, holds)
	if i < 0 {
		return nil
	}
	item := q.items[i]
	for _, skipped := range q.items[:i] {
		if mayDelay(skipped, item) {
			skipped.TimesSkipped++
		}
	}
	q.items = append(q.items[:i], q.items[i+1:]...)
	// The unit stays accounted as held until FinishStart: it leaves
	// the queue and enters the slot handoff in one critical section,
	// so no reader ever sees it in neither place (TB-33).
	if item.WU != nil {
		q.starting[item.WU.ID] = item
	}
	return item
}

// scanFit returns the index of the first item accepted by fits that no capped
// or holding item ahead of it vetoes, or -1. Callers hold q.mu. Every item ahead of a
// candidate failed fits this scan (first-fit), so the veto question is exactly
// "has this unfitting unit exhausted its tolerance for delaying jumps, and is
// the candidate such a jump", or "does this unfitting unit hold what the
// candidate would take".
func (q *PreFetchQueue) scanFit(fits func(*PreFetchItem) bool, mayDelay, holds func(blocked, candidate *PreFetchItem) bool) int {
scan:
	for i, item := range q.items {
		if !fits(item) {
			continue
		}
		for _, ahead := range q.items[:i] {
			if ahead.TimesSkipped >= maxBackfillStarts && mayDelay(ahead, item) || holds != nil && holds(ahead, item) {
				continue scan
			}
		}
		return i
	}
	return -1
}

// HasRunnable reports whether PopFit with the same predicates would return an
// item, without popping or counting anything. The starvation watchdog
// (idleSlotStarved) asks THIS — the picker's own reachability — instead of
// running a parallel whole-queue scan: TB-45's freeze stayed silent precisely
// because the watchdog's predicate disagreed with the picker's about whether
// the fitting unit behind a capped head was startable.
func (q *PreFetchQueue) HasRunnable(fits func(*PreFetchItem) bool, mayDelay, holds func(blocked, candidate *PreFetchItem) bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.scanFit(fits, mayDelay, holds) >= 0
}

// FinishStart ends a unit's queue→slot handoff: fillSlots calls it once the
// slot activation attempt is over — the slot is active, or the unit was
// abandoned after a failed start. Until this call the popped unit still counts
// as held (see the starting field); afterwards the active slot (or nobody)
// carries it. Unknown ids are a no-op.
func (q *PreFetchQueue) FinishStart(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.starting, id)
}

// HeldSnapshot returns, under one lock, the queued items and the items in the
// queue→slot handoff (popped but not yet FinishStart-ed). Buffer accounting
// and the held-IDs list read this instead of Items so a unit mid-handoff never
// disappears from the arithmetic (TB-33). Callers deduplicate against active
// slots by work-unit ID: near the end of a handoff a unit is briefly both
// starting and active, and must count once, not twice.
func (q *PreFetchQueue) HeldSnapshot() (queued, starting []*PreFetchItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	queued = make([]*PreFetchItem, len(q.items))
	copy(queued, q.items)
	starting = make([]*PreFetchItem, 0, len(q.starting))
	for _, item := range q.starting {
		starting = append(starting, item)
	}
	return queued, starting
}

// Pop removes and returns the front item (FIFO). Returns nil if empty.
func (q *PreFetchQueue) Pop() *PreFetchItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	item := q.items[0]
	q.items = q.items[1:]
	return item
}

// Len returns the number of items in the queue.
func (q *PreFetchQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Items returns a snapshot of the current queue items.
func (q *PreFetchQueue) Items() []*PreFetchItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*PreFetchItem, len(q.items))
	copy(out, q.items)
	return out
}

// IsFull returns true if the queue is at max capacity.
func (q *PreFetchQueue) IsFull() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) >= q.maxDepth
}

// Room is how many more items Push would take now (never below zero: a unit
// the volunteer restarted goes back in whatever the depth, see PushFront).
func (q *PreFetchQueue) Room() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if room := q.maxDepth - len(q.items); room > 0 {
		return room
	}
	return 0
}

// DropExpiring removes items whose deadline is nearly expired.
// threshold is the fraction of deadline remaining below which items are dropped
// (e.g., 0.1 means drop when < 10% of deadline remains).
// Cleanup is called on dropped items' runtimes.
func (q *PreFetchQueue) DropExpiring(threshold float64) {
	q.mu.Lock()
	var kept []*PreFetchItem
	var dropped []*PreFetchItem
	for _, item := range q.items {
		if item.WU.DeadlineSeconds <= 0 {
			kept = append(kept, item)
			continue
		}
		elapsed := time.Since(item.FetchedAt)
		deadline := time.Duration(item.WU.DeadlineSeconds) * time.Second
		ratio := float64(elapsed) / float64(deadline)
		if ratio > (1.0 - threshold) {
			dropped = append(dropped, item)
		} else {
			kept = append(kept, item)
		}
	}
	q.items = kept
	q.mu.Unlock()

	// Cleanup dropped items outside the lock.
	for _, item := range dropped {
		q.logger.Info("dropping expired prefetch item",
			"work_unit_id", item.WU.ID,
			"deadline_seconds", item.WU.DeadlineSeconds,
			"fetched_at", item.FetchedAt,
		)
		// The head reclaims this unit via its deadline (these items always have
		// DeadlineSeconds > 0); we just clean up the local work dir.
		if item.Runtime != nil && item.Prep != nil {
			if err := item.Runtime.Cleanup(item.Prep); err != nil {
				q.logger.Warn("cleanup failed for dropped item", "work_unit_id", item.WU.ID, "error", err)
			}
		}
	}
}

// DropLapsedReservations removes buffered items whose head-side reservation
// window (reserved_until_unix) has lapsed or is within `margin` of lapsing.
//
// With per-task heartbeats removed, the reservation window is sized ONCE at
// hand-out and is NEVER renewed: it is the deadline-based lease for a buffered
// (not-yet-run-started) unit. A unit therefore approaches lapse simply by sitting
// in the buffer, and once reserved_until passes, the head's lapsed-reservation
// sweep re-stages the unit for re-dispatch. If we later pop such a unit, its
// run-start StartWork would return Ok=false (no longer reserved for us) after a
// wasted prepare — possibly racing a SECOND volunteer the head already handed it
// to — so we drop it from the buffer `margin` ahead of lapse instead. Items with
// no reservation window (ReservedUntilUnix == 0) are left untouched. now is
// injected for tests.
func (q *PreFetchQueue) DropLapsedReservations(margin time.Duration, now time.Time) {
	q.mu.Lock()
	var kept []*PreFetchItem
	var dropped []*PreFetchItem
	cutoff := now.Add(margin).Unix()
	for _, item := range q.items {
		if item.WU == nil || item.WU.ReservedUntilUnix == 0 {
			kept = append(kept, item)
			continue
		}
		if item.WU.ReservedUntilUnix <= cutoff {
			dropped = append(dropped, item)
		} else {
			kept = append(kept, item)
		}
	}
	q.items = kept
	q.mu.Unlock()

	for _, item := range dropped {
		q.logger.Warn("dropping buffered item with lapsed reservation window",
			"work_unit_id", item.WU.ID,
			"reserved_until_unix", item.WU.ReservedUntilUnix,
		)
		if item.Runtime != nil && item.Prep != nil {
			if err := item.Runtime.Cleanup(item.Prep); err != nil {
				q.logger.Warn("cleanup failed for lapsed-reservation item", "work_unit_id", item.WU.ID, "error", err)
			}
		}
	}
}

// DropUnfit removes every buffered item for which unfit returns a non-empty
// reason and returns them, in queue order, paired with their reasons; the
// caller gives them back to their heads and cleans up their work dirs. It is
// the buffer's side of a live resource-limit change (TB-79): a unit that was
// admissible when it arrived but declares more than the budget allows now
// can never start here, and leaving it in place would hold its reservation
// until the head reclaimed it — a billed copy — while the starvation cap held
// backfills behind it. unfit is called under the queue lock and must not
// call back into the queue.
func (q *PreFetchQueue) DropUnfit(unfit func(*PreFetchItem) string) []UnfitItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	var kept []*PreFetchItem
	var dropped []UnfitItem
	for _, item := range q.items {
		if reason := unfit(item); reason != "" {
			dropped = append(dropped, UnfitItem{Item: item, Reason: reason})
			continue
		}
		kept = append(kept, item)
	}
	q.items = kept
	return dropped
}

// UnfitItem is a buffered unit DropUnfit removed, with the reason it can no
// longer run on this machine.
type UnfitItem struct {
	Item   *PreFetchItem
	Reason string
}

// Clear removes all items and returns them so the caller can clean up.
func (q *PreFetchQueue) Clear() []*PreFetchItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := q.items
	q.items = nil
	return items
}
