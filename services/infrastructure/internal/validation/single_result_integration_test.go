//go:build integration

package validation_test

import (
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/transition"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

// A replacement and a late return can both be pending before evaluation.
// Only one can earn credit. The extra copy must never be recorded as a
// disagreement, even if independent runs need not return identical bytes.
func TestSingleResultRetries(t *testing.T) {
	pool, cleanup := finSetupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	st := finNewStack(t, pool)
	lf := finSeedLeaf(t, pool, finSeedUser(t, pool), `{"comparison_mode":"NONE","output_schema":{"type":"object","required":["answer"]},"agreement_threshold":1,"redundancy_factor":1}`)
	for _, tc := range []struct {
		name, first, second string
		winner              int
	}{
		{"replacement after probation", "PROBATION", "OK", 1},
		{"eligible answer before probation", "OK", "PROBATION", 0},
		{"late return with another eligible answer", "OK", "OK", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wu := finSeedWorkUnit(t, pool, lf, "COMPLETED", 1, 1, 8)
			var ids [2]types.ID
			for i, standing := range []string{tc.first, tc.second} {
				ids[i] = finSeedResult(t, pool, wu, finSeedVolunteer(t, pool), finChecksum(byte('a'+i)), "PENDING")
				_, err := pool.Exec(ctx, `UPDATE results SET standing_at_submit=$2, output_data=jsonb_build_object('answer',$3::int),
					submitted_at='2025-05-06 12:00:00+00'::timestamptz + $3::int * interval '1 second' WHERE id=$1`, ids[i], standing, i)
				if err != nil {
					t.Fatal(err)
				}
			}
			if outcome, err := st.transitioner.Evaluate(ctx, wu); err != nil || outcome != transition.OutcomeValidated {
				t.Fatalf("outcome %v, error %v", outcome, err)
			}
			if _, err := st.transitioner.Evaluate(ctx, wu); err != nil {
				t.Fatal(err)
			}
			if got := finCreditRows(t, pool, wu); got != 1 {
				t.Fatalf("credit rows=%d, want 1", got)
			}
			if finStatusCount(t, pool, wu, "SUPERSEDED") != 1 || finStatusCount(t, pool, wu, "AGREED") != 1 {
				t.Fatal("expected one accepted result and one superseded attempt")
			}
			var paid types.ID
			if err := pool.QueryRow(ctx, "SELECT result_id FROM credit_ledger WHERE work_unit_id=$1", wu).Scan(&paid); err != nil {
				t.Fatal(err)
			}
			if paid != ids[tc.winner] {
				t.Fatalf("credited result %s, want %s", paid, ids[tc.winner])
			}
		})
	}
	finAssertE1S(t, pool)
}
