//go:build integration

package server

import (
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

func TestCorrelationReplicaReconciliation(t *testing.T) {
	for _, outcome := range []string{"ABANDONED", "EXPIRED", "SUPERSEDED", "COMPLETED"} {
		t.Run(outcome, func(t *testing.T) {
			pool := newBG17SingleConnPool(t)
			ctx := t.Context()
			leafID, first, vol, _ := bg17Seed(t, pool)
			second := types.NewID()
			if _, err := pool.Exec(ctx, "UPDATE work_units SET correlation_group='pair' WHERE id=$1", first); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO work_units(id,leaf_id,state,priority,input_data,code_artifact_ref,
				parameters,estimated_duration_seconds,deadline_seconds,reassignment_count,max_reassignments,
				flagged_for_review,correlation_group)
				SELECT $1,leaf_id,state,priority,input_data,code_artifact_ref,parameters,estimated_duration_seconds,
				deadline_seconds,reassignment_count,max_reassignments,flagged_for_review,correlation_group
				FROM work_units WHERE id=$2`, second, first); err != nil {
				t.Fatal(err)
			}
			repo := workunit.NewPgxWorkUnitRepository(pool)
			newCache := func() *dispatchCache {
				lf := &fakeLeafRepo{}
				c := newTestCacheWithHead(repo, lf, &fakeAssignRepo{}, types.NewID(), time.Minute)
				c.warm(nativeLeaf(leafID, 1, false, 0), lf)
				return c
			}
			a, b := newCache(), newCache()
			a.fetchAndStage(ctx, 1, []types.ID{second}, nil)
			b.fetchAndStage(ctx, 1, []types.ID{first}, nil)
			opts := pinnedOpts(vol.ID, leafID, nil)
			if got, _ := a.HandOut(vol.ID, opts, 1); len(got) != 1 || got[0].unit.ID != first {
				t.Fatalf("first replica got %v", got)
			}
			if got, _ := b.HandOut(vol.ID, opts, 1); len(got) != 0 {
				t.Fatal("another replica exposed an uncommitted group assignment")
			}
			if _, err := repo.Assign(ctx, first, vol.ID); err != nil {
				t.Fatal(err)
			}
			a.onRunStart(first, vol.ID)
			// The second replica closes the copy. The first gets no notification.
			if _, err := repo.CloseCopyByVolunteer(ctx, first, vol.ID, outcome, nil, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, "UPDATE work_units SET dispatch_claimed_by=NULL, dispatch_claim_expires_at=NULL WHERE id=$1", second); err != nil {
				t.Fatal(err)
			}
			a.fetchAndStage(ctx, 1, []types.ID{first}, nil)
			a.reconcileOnce(ctx)
			got, _ := a.HandOut(vol.ID, opts, 1)
			if outcome == "COMPLETED" {
				if len(got) != 0 {
					t.Fatal("completed contribution stopped blocking")
				}
			} else if len(got) != 1 || got[0].unit.ID != second {
				t.Fatalf("after %s, sibling not handed out: %v", outcome, got)
			}
		})
	}
}
