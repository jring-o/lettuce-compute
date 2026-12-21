package server

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"

	"github.com/lettuce-compute/infrastructure/internal/trust"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

func corrRefillRow(unitID, leafID types.ID, corrGroup string, priority workunit.WorkUnitPriority) workunit.DispatchCandidate {
	var cgPtr *string
	if corrGroup != "" {
		cg := corrGroup
		cgPtr = &cg
	}
	return workunit.DispatchCandidate{
		WorkUnit: &workunit.WorkUnit{
			ID:               unitID,
			LeafID:           leafID,
			State:            workunit.WorkUnitStateQueued,
			Priority:         priority,
			DeadlineSeconds:  3600,
			CorrelationGroup: cgPtr,
			CreatedAt:        time.Now().UTC(),
		},
		LeafID:           leafID,
		RedundancyFactor: 1,
		Runtime:          "NATIVE",
	}
}

// TestCorrelationGroup_MultiLeafSiblingsAndFollowUpUnitGoToDistinctContributorsAndHosts
// proves that 4 sibling ensemble work units plus a paired follow-up verification unit sharing a
// correlation_group can never be handed to the same volunteer account, same DID principal,
// or same machine (host_id) — neither within a single batched HandOut nor across run-start,
// completion, and subsequent verification-unit staging.
func TestCorrelationGroup_MultiLeafSiblingsAndFollowUpUnitGoToDistinctContributorsAndHosts(t *testing.T) {
	wuRepo := &fakeWURepo{}
	leafRepo := &fakeLeafRepo{}
	c := newTestCache(wuRepo, leafRepo, &fakeAssignRepo{})
	clock := time.Now()
	c.now = func() time.Time { return clock }

	const itemGroup = "item:sha256:0123456789abcdef"
	var stageLeafs [4]types.ID
	var siblingUnits [4]types.ID
	rows := make([]workunit.DispatchCandidate, 0, 4)
	allLeafs := make([]types.ID, 0, 5)
	for i := 0; i < 4; i++ {
		stageLeafs[i] = types.NewID()
		siblingUnits[i] = types.NewID()
		c.warm(nativeLeaf(stageLeafs[i], 1, false, 0), leafRepo)
		rows = append(rows, corrRefillRow(siblingUnits[i], stageLeafs[i], itemGroup, workunit.WorkUnitPriorityNormal))
		allLeafs = append(allLeafs, stageLeafs[i])
	}
	verifyLeaf := types.NewID()
	c.warm(nativeLeaf(verifyLeaf, 1, false, 0), leafRepo)
	allLeafs = append(allLeafs, verifyLeaf)

	stageThroughRefill(t, c, wuRepo, rows...)

	// Volunteer 1 polls with max_assignments = 8 across all leaves: must receive AT MOST ONE
	// sibling unit for itemGroup, not all four.
	vol1, host1 := types.NewID(), types.NewID()
	did1 := "did:plc:vol1-" + types.NewID().String()
	opts1 := pinnedOpts(vol1, stageLeafs[0], &host1)
	opts1.LeafIDs = allLeafs
	opts1.TrustSubject = did1

	got1, _ := c.HandOut(vol1, opts1, 8)
	if len(got1) != 1 {
		t.Fatalf("vol1 batch hand-out across 4 sibling leaves returned %d units, want 1", len(got1))
	}
	firstUnitID := got1[0].unit.ID

	// A DIFFERENT unbound account sharing host1 must be refused every remaining sibling.
	sameHostOtherAcct := types.NewID()
	sameHostOpts := pinnedOpts(sameHostOtherAcct, stageLeafs[0], &host1)
	sameHostOpts.LeafIDs = allLeafs
	if got, _, reply := c.HandOutWithReason(sameHostOtherAcct, sameHostOpts, 4); len(got) != 0 {
		t.Fatalf("second account on host1 received %d sibling units, want 0", len(got))
	} else if reply.reason != lettucev1.NoWorkReason_NO_WORK_REASON_ALREADY_CONTRIBUTED {
		t.Fatalf("same-host refusal reason = %v, want ALREADY_CONTRIBUTED", reply.reason)
	}

	// A DIFFERENT account on a DIFFERENT host sharing did1 must also be refused.
	sameDIDOtherAcct, hostAlt := types.NewID(), types.NewID()
	sameDIDOpts := pinnedOpts(sameDIDOtherAcct, stageLeafs[0], &hostAlt)
	sameDIDOpts.LeafIDs = allLeafs
	sameDIDOpts.TrustSubject = did1
	if got, _ := c.HandOut(sameDIDOtherAcct, sameDIDOpts, 4); len(got) != 0 {
		t.Fatalf("second device of did1 received %d sibling units, want 0", len(got))
	}

	// Run-start and complete vol1's unit. Even after firstUnitID is evicted from ready
	// and completed, vol1 and host1 stay excluded from the 3 still-staged siblings.
	c.onRunStart(firstUnitID, vol1)
	c.onCorrelationCompleted(rows[0].WorkUnit.CorrelationKey(), firstUnitID, vol1, host1, did1)
	c.onUnitDone(firstUnitID)

	if got, _ := c.HandOut(vol1, opts1, 4); len(got) != 0 {
		t.Fatalf("after completing first sibling, vol1 was handed another sibling (%d)", len(got))
	}
	if got, _ := c.HandOut(sameHostOtherAcct, sameHostOpts, 4); len(got) != 0 {
		t.Fatalf("after completing first sibling, same-host account was handed a sibling (%d)", len(got))
	}

	// Three distinct volunteers on distinct hosts take the remaining 3 siblings.
	assignedSubjects := map[string]types.ID{did1: firstUnitID}
	assignedHosts := map[types.ID]types.ID{host1: firstUnitID}
	var allPriorSubjects []string
	var allPriorHosts []types.ID
	allPriorSubjects = append(allPriorSubjects, did1)
	allPriorHosts = append(allPriorHosts, host1)

	for k := 0; k < 3; k++ {
		v, h := types.NewID(), types.NewID()
		subj := trust.SubjectForVolunteerID(v)
		o := pinnedOpts(v, stageLeafs[0], &h)
		o.LeafIDs = allLeafs
		got, _ := c.HandOut(v, o, 4)
		if len(got) != 1 {
			t.Fatalf("distinct volunteer %d got %d units, want 1", k+2, len(got))
		}
		uid := got[0].unit.ID
		if _, dupSubj := assignedSubjects[subj]; dupSubj {
			t.Fatalf("duplicate subject %s assigned", subj)
		}
		if _, dupHost := assignedHosts[h]; dupHost {
			t.Fatalf("duplicate host %s assigned", h)
		}
		assignedSubjects[subj] = uid
		assignedHosts[h] = uid
		allPriorSubjects = append(allPriorSubjects, subj)
		allPriorHosts = append(allPriorHosts, h)
		c.onRunStart(uid, v)
		c.onCorrelationCompleted(rows[0].WorkUnit.CorrelationKey(), uid, v, h, subj)
		c.onUnitDone(uid)
	}

	// Stage the paired follow-up verification unit for itemGroup (with refill snapshot carrying
	// the 4 completed subjects & hosts, mirroring FindDispatchableBatch).
	verifyUnitID := types.NewID()
	verifyRow := corrRefillRow(verifyUnitID, verifyLeaf, itemGroup, workunit.WorkUnitPriorityHigh)
	verifyRow.CorrelationDurableSubjects = allPriorSubjects
	verifyRow.CorrelationDurableHosts = allPriorHosts
	stageThroughRefill(t, c, wuRepo, verifyRow)

	// Neither vol1 nor any prior host may take the follow-up verification unit.
	if got := candidateRefusal(c, vol1, opts1, verifyUnitID); got != rejectCorrelationGroup.String() {
		t.Fatalf("vol1 refusal on follow-up unit = %s, want %s", got, rejectCorrelationGroup)
	}
	if got := candidateRefusal(c, sameHostOtherAcct, sameHostOpts, verifyUnitID); got != rejectCorrelationGroup.String() {
		t.Fatalf("same-host refusal on follow-up unit = %s, want %s", got, rejectCorrelationGroup)
	}

	// A 5th distinct volunteer on a 5th host receives the follow-up unit cleanly.
	vol5, host5 := types.NewID(), types.NewID()
	opts5 := pinnedOpts(vol5, verifyLeaf, &host5)
	got5, _ := c.HandOut(vol5, opts5, 1)
	if len(got5) != 1 || got5[0].unit.ID != verifyUnitID {
		t.Fatalf("5th distinct volunteer did not receive follow-up unit: got %v", got5)
	}
}

// A volunteer who fails or abandons one copy without returning a result
// can still receive a sibling unit in the same correlation group.
func TestCorrelationGroup_FailedSiblingCopyDoesNotPermanentlyExclude(t *testing.T) {
	wuRepo := &fakeWURepo{}
	leafRepo := &fakeLeafRepo{}
	c := newTestCache(wuRepo, leafRepo, &fakeAssignRepo{})

	leafA, leafB := types.NewID(), types.NewID()
	c.warm(nativeLeaf(leafA, 1, false, 0), leafRepo)
	c.warm(nativeLeaf(leafB, 1, false, 0), leafRepo)
	unitA, unitB := types.NewID(), types.NewID()
	const cg = "item:sha256:transient-fail"

	stageThroughRefill(t, c, wuRepo,
		corrRefillRow(unitA, leafA, cg, workunit.WorkUnitPriorityNormal),
		corrRefillRow(unitB, leafB, cg, workunit.WorkUnitPriorityNormal),
	)

	vol, host := types.NewID(), types.NewID()
	optsA := pinnedOpts(vol, leafA, &host)
	optsB := pinnedOpts(vol, leafB, &host)

	if got, _ := c.HandOut(vol, optsA, 1); len(got) != 1 {
		t.Fatalf("setup: vol not handed unitA")
	}
	c.onRunStart(unitA, vol)

	// While running unitA, vol is excluded from sibling unitB.
	if got := candidateRefusal(c, vol, optsB, unitB); got != rejectCorrelationGroup.String() {
		t.Fatalf("while unitA runs, refusal on unitB = %s, want %s", got, rejectCorrelationGroup)
	}

	// unitA fails (ABANDONED without result): cooldown benches vol on unitA, NOT on unitB,
	// and correlation_group exclusion lifts because no copy/result stands on unitA.
	c.onCopyClosed(unitA, vol, false)
	if got, _ := c.HandOut(vol, optsB, 1); len(got) != 1 || got[0].unit.ID != unitB {
		t.Fatalf("after unitA failed without result, vol should be eligible for sibling unitB; refusal=%s",
			candidateRefusal(c, vol, optsB, unitB))
	}
}

func TestCorrelationGroupInvalidationAfterStart(t *testing.T) {
	repo, leaves := &fakeWURepo{}, &fakeLeafRepo{}
	c := newTestCache(repo, leaves, &fakeAssignRepo{})
	a, b, vol := types.NewID(), types.NewID(), types.NewID()
	c.warm(nativeLeaf(a, 1, false, 0), leaves)
	c.warm(nativeLeaf(b, 1, false, 0), leaves)
	first := corrRefillRow(types.NewID(), a, "pair", workunit.WorkUnitPriorityNormal)
	second := corrRefillRow(types.NewID(), b, "pair", workunit.WorkUnitPriorityNormal)
	stageThroughRefill(t, c, repo, first, second)
	if got, _ := c.HandOut(vol, pinnedOpts(vol, a, nil), 1); len(got) != 1 {
		t.Fatal("first copy was not reserved")
	}
	c.onRunStart(first.WorkUnit.ID, vol)
	if got := candidateRefusal(c, vol, pinnedOpts(vol, b, nil), second.WorkUnit.ID); got != rejectCorrelationGroup.String() {
		t.Fatalf("while running: %s", got)
	}
	c.InvalidateWorkUnit(first.WorkUnit.ID)
	c.pruneCorrelationGroups()
	if got, _ := c.HandOut(vol, pinnedOpts(vol, b, nil), 1); len(got) != 1 {
		t.Fatal("invalidated copy still blocks sibling")
	}
}

func TestCorrelationGroupCacheScope(t *testing.T) {
	repo, leaves := &fakeWURepo{}, &fakeLeafRepo{}
	c := newTestCache(repo, leaves, &fakeAssignRepo{})
	vol := types.NewID()
	var units []workunit.DispatchCandidate
	for _, scope := range [][2]string{{"owner-a", "first"}, {"owner-a", "first"}, {"owner-a", "second"}, {"owner-b", "first"}} {
		id := types.NewID()
		c.warm(nativeLeaf(id, 1, false, 0), leaves)
		row := corrRefillRow(types.NewID(), id, "pair", workunit.WorkUnitPriorityNormal)
		row.WorkUnit.CorrelationOwner = scope[0]
		row.WorkUnit.CorrelationCampaign = scope[1]
		units = append(units, row)
	}
	stageThroughRefill(t, c, repo, units...)
	got, _ := c.HandOut(vol, capableOpts(vol, 0), 4)
	if len(got) != 3 || c.pendingWriteCount() != 0 {
		t.Fatalf("expected three scoped durable copies, got %d copies and %d pending", len(got), c.pendingWriteCount())
	}
}

// TestDispatchShuffleSeed_IndependentPerLeafUnitPermutation verifies that configuring a
// dispatch shuffleSeed orders candidates within each priority band by DispatchOrderHash,
// preserves CRITICAL > HIGH > NORMAL priority precedence, and produces independent unit
// arrival sequences across sibling leaves.
func TestDispatchShuffleSeed_IndependentPerLeafUnitPermutation(t *testing.T) {
	wuRepo := &fakeWURepo{}
	leafRepo := &fakeLeafRepo{}
	c := newDispatchCache(dispatchCacheConfig{
		readyPoolSize:   200,
		refillBatchSize: 200,
		admissionCap:    2,
		leaseSeconds:    600,
		shuffleSeed:     "dispatch-shuffle-seed-2026",
	}, dispatchDeps{wuRepo: wuRepo, leafRepo: leafRepo, assignRepo: &fakeAssignRepo{}}, testLogger())

	leafA, leafB := types.NewID(), types.NewID()
	c.warm(nativeLeaf(leafA, 1, false, 0), leafRepo)
	c.warm(nativeLeaf(leafB, 1, false, 0), leafRepo)

	const numItems = 24
	var rows []workunit.DispatchCandidate
	for i := 0; i < numItems; i++ {
		cg := fmt.Sprintf("item:%02d", i)
		rA := corrRefillRow(types.NewID(), leafA, cg, workunit.WorkUnitPriorityNormal)
		rB := corrRefillRow(types.NewID(), leafB, cg, workunit.WorkUnitPriorityNormal)
		rows = append(rows, rA, rB)
	}
	// Add one CRITICAL unit on leafA to verify priority band precedence still holds.
	critID := types.NewID()
	rows = append(rows, corrRefillRow(critID, leafA, "item:critical", workunit.WorkUnitPriorityCritical))

	stageThroughRefill(t, c, wuRepo, rows...)

	// Drain leafA with distinct volunteers to observe arrival sequence of items.
	var seqA []string
	for i := 0; i < numItems+1; i++ {
		v := types.NewID()
		got, _ := c.HandOut(v, pinnedOpts(v, leafA, nil), 1)
		if len(got) != 1 {
			t.Fatalf("leafA drain %d got %d units", i, len(got))
		}
		if i == 0 && got[0].unit.ID != critID {
			t.Fatalf("first unit dispatched on leafA = %s, want CRITICAL unit %s", got[0].unit.ID, critID)
		}
		if i > 0 {
			seqA = append(seqA, *got[0].unit.CorrelationGroup)
		}
	}

	var seqB []string
	for i := 0; i < numItems; i++ {
		v := types.NewID()
		got, _ := c.HandOut(v, pinnedOpts(v, leafB, nil), 1)
		if len(got) != 1 {
			t.Fatalf("leafB drain %d got %d units", i, len(got))
		}
		seqB = append(seqB, *got[0].unit.CorrelationGroup)
	}

	if reflect.DeepEqual(seqA, seqB) {
		t.Fatalf("expected independent unit permutations across leafA and leafB, both were %v", seqA)
	}
	// Also verify seqA is not sequential 00..23.
	var sequential []string
	for i := 0; i < numItems; i++ {
		sequential = append(sequential, fmt.Sprintf("item:%02d", i))
	}
	if reflect.DeepEqual(seqA, sequential) {
		t.Fatalf("expected shuffled order on leafA, got sequential %v", seqA)
	}
	_ = context.Background()
}
