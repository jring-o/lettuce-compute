//go:build integration

package e2e_test

import (
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLateResultCannotEarnBothGroupCredits(t *testing.T) {
	for _, outcome := range []string{"EXPIRED", "ABANDONED"} {
		t.Run(outcome, func(t *testing.T) {
			env, cleanup := setupHeadsLeafsServer(t)
			defer cleanup()
			ctx := t.Context()
			owner := createTestUser(t, env.pool, ctx, "study")
			a := createHLLeaf(t, env, ctx, owner, hlDefaultLeafOpts("Primary input"))
			b := createHLLeaf(t, env, ctx, owner, hlDefaultLeafOpts("Independent check"))
			for _, lf := range []types.ID{a.ID, b.ID} {
				generateLeafWUs(t, env, lf, 1)
				if _, err := env.pool.Exec(ctx, "UPDATE work_units SET correlation_campaign='study',correlation_group='pair' WHERE leaf_id=$1", lf); err != nil {
					t.Fatal(err)
				}
			}
			p := genVolunteerKey(t)
			v := registerHLVolunteer(t, env, ctx, p, "same volunteer")
			first := requestWUFromLeafs(t, env, ctx, v, p, []string{a.ID.String()})
			ensureRunStart(t, env.pool, env.grpc, ctx, v, p, first.WorkUnitId)
			requestWUExpectNone(t, env, ctx, v, p, []string{b.ID.String()})
			id, _ := types.ParseID(first.WorkUnitId)
			vol, _ := types.ParseID(v)
			repo := workunit.NewPgxWorkUnitRepository(env.pool)
			if _, err := repo.CloseCopyByVolunteer(ctx, id, vol, outcome, nil, ""); err != nil {
				t.Fatal(err)
			}
			second := requestWUFromLeafs(t, env, ctx, v, p, []string{b.ID.String()})
			submitWUResult(t, env, ctx, v, p, second.WorkUnitId, []byte(`{"value":1}`))
			data := []byte(`{"value":1}`)
			resp, err := env.grpc.SubmitResult(signFor(t, ctx, p), &lettucev1.SubmitResultRequest{
				WorkUnitId: first.WorkUnitId, VolunteerId: v, PublicKey: p, OutputData: data, OutputChecksumSha256: sha256Hex(data),
				Metadata: &lettucev1.ExecutionMetadata{WallClockSeconds: 10, CpuCoresUsed: 2},
			})
			if status.Code(err) != codes.FailedPrecondition {
				t.Errorf("late return should be declined, got %v err %v", resp, err)
			}
			var done, agreed, credits int
			if err := env.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM work_units WHERE state='VALIDATED' AND leaf_id IN ($1,$2)),
 (SELECT count(*) FROM results r JOIN work_units w ON w.id=r.work_unit_id WHERE w.leaf_id IN ($1,$2) AND r.volunteer_id=$3 AND r.validation_status='AGREED'),
 (SELECT count(*) FROM credit_ledger c JOIN work_units w ON w.id=c.work_unit_id WHERE w.leaf_id IN ($1,$2) AND c.volunteer_id=$3)`, a.ID, b.ID, vol).Scan(&done, &agreed, &credits); err != nil {
				t.Fatal(err)
			}
			if done != 1 || agreed != 1 || credits != 1 {
				t.Errorf("one contributor counted for related units: validated=%d agreed=%d credit rows=%d", done, agreed, credits)
			}
		})
	}
}
