//go:build integration

package workunit

import (
	"context"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/apierror"
	"github.com/lettuce-compute/infrastructure/internal/leaf"
)

func TestSingleResultRejectsStaleSpotCheck(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	uid := createTestUser(t, pool, "stale-spot")
	id := createTestLeaf(t, pool, &uid)
	repo := NewPgxWorkUnitRepository(pool)
	if _, err := pool.Exec(ctx, `UPDATE leafs SET validation_config =
		'{"comparison_mode":"NONE","redundancy_factor":1,"output_schema":{"type":"object"}}'
		WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	wu := newTestWorkUnit(id, nil)
	wu.State = WorkUnitStateQueued
	if err := repo.Create(ctx, wu); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkSpotCheck(ctx, wu.ID); err == nil {
		t.Error("a stale dispatch decision marked a single-result unit for comparison")
	}
	saved, err := repo.GetByID(ctx, wu.ID)
	if err != nil || saved.SpotCheck {
		t.Fatalf("read after stale mark: %+v, %v", saved, err)
	}
}

func TestSpotCheckRevivalWaitsForComparisonChange(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	uid := createTestUser(t, pool, "revive-spot")
	id := createTestLeaf(t, pool, &uid)
	repo := NewPgxWorkUnitRepository(pool)
	wu := newTestWorkUnit(id, nil)
	wu.State = WorkUnitStateFailed
	wu.SpotCheck = true
	if err := repo.Create(ctx, wu); err != nil {
		t.Fatal(err)
	}

	// Start a change while the failed unit is out of the queue. A
	// concurrent revival must wait for the new comparison mode.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SELECT id FROM leafs WHERE id=$1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := repo.ReviveDeadLettered(ctx, wu.ID, false, 0, 0)
		done <- err
	}()
	for {
		select {
		case err := <-done:
			t.Fatalf("revival completed during edit: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks
			WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE leafs SET validation_config =
		'{"comparison_mode":"NONE","redundancy_factor":1,"output_schema":{"type":"object"}}'
		WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || apierror.FromError(err).HTTPStatus != 409 {
		t.Fatalf("revive after switch to NONE: %v, want conflict", err)
	}
	saved, err := repo.GetByID(ctx, wu.ID)
	if err != nil || saved.State != WorkUnitStateFailed {
		t.Fatalf("read after incompatible revival: %+v, %v", saved, err)
	}
}

func TestAuditRequeueUsesCurrentComparison(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	uid := createTestUser(t, pool, "audit-spot")
	leaves := leaf.NewPgxRepository(pool)
	repo := NewPgxWorkUnitRepository(pool)
	demoter := NewEnforcementDemoter(repo, func(context.Context, *WorkUnit) (int, int, error) {
		return 8, 0, nil
	}, discardLogger())
	for _, mode := range []string{"EXACT", "NONE"} {
		id := createTestLeaf(t, pool, &uid)
		wu := newTestWorkUnit(id, nil)
		wu.State = WorkUnitStateValidated
		wu.SpotCheck = true
		if err := repo.Create(ctx, wu); err != nil {
			t.Fatal(err)
		}
		lf, err := leaves.GetByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		lf.ValidationConfig.ComparisonMode = mode
		lf.ValidationConfig.RedundancyFactor = 1
		lf.ValidationConfig.OutputSchema = []byte(`{"type":"object"}`)
		if err := leaves.Update(ctx, lf); err != nil {
			t.Fatal(err)
		}
		if err := demoter.DemoteAndRequeue(ctx, wu.ID); err != nil {
			t.Fatal(err)
		}
		got, err := repo.GetByID(ctx, wu.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != WorkUnitStateQueued || got.SpotCheck != (mode == "EXACT") || got.MaxTotalCopies != 8 {
			t.Errorf("%s after audit: state %s, spot check %t, budget %d", mode, got.State, got.SpotCheck, got.MaxTotalCopies)
		}
	}
}
