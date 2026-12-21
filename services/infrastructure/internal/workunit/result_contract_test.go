//go:build integration

package workunit

import (
	"context"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/apierror"
	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

func TestConfirmReservationsRejectsStaleSpotCheck(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	uid := createTestUser(t, pool, "stale-confirmation")
	repo := NewPgxWorkUnitRepository(pool)
	vol := createTestVolunteer(t, pool)
	single := createActiveTestLeaf(t, pool, &uid, "", "", `{"comparison_mode":"NONE","redundancy_factor":1,"output_schema":{"type":"object"}}`)
	checked := createActiveTestLeaf(t, pool, &uid, "", "", `{"comparison_mode":"EXACT","redundancy_factor":1,"spot_check_enabled":true,"spot_check_percentage":20}`)
	// The replica sampled both first reservations under its old EXACT snapshot.
	stale := mustQueuedWU(t, ctx, repo, single)
	valid := mustQueuedWU(t, ctx, repo, checked)
	ordinary := mustQueuedWU(t, ctx, repo, single)
	hold := func(wu *WorkUnit, spot bool) FlushReservation {
		return FlushReservation{WorkUnitID: wu.ID, VolunteerID: vol, DeadlineSeconds: wu.DeadlineSeconds,
			ReservedUntil: time.Now().Add(time.Minute), SpotCheck: spot}
	}
	landed, err := repo.FlushReservations(ctx, []FlushReservation{
		hold(stale, true), hold(valid, true), hold(ordinary, false), hold(ordinary, true),
	}, types.ID{}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(landed) != 2 || !containsFlushedPair(landed, valid.ID, vol) || !containsFlushedPair(landed, ordinary.ID, vol) {
		t.Errorf("confirmed %d copies, want only the current spot check and ordinary single result", len(landed))
	}
	for _, wu := range []*WorkUnit{stale, valid, ordinary} {
		var spot bool
		var holds int
		if err := pool.QueryRow(ctx, `SELECT spot_check,
			(SELECT count(*) FROM work_unit_assignment_history WHERE work_unit_id=wu.id)
			FROM work_units wu WHERE id=$1`, wu.ID).Scan(&spot, &holds); err != nil {
			t.Fatal(err)
		}
		if spot != (wu == valid) || (wu == stale && holds != 0) || (wu != stale && holds != 1) {
			t.Errorf("stale=%t: spot check %t, reservations %d", wu == stale, spot, holds)
		}
	}
}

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

func TestSpotSamplingRequiresCurrentSingleCopyPolicy(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	uid := createTestUser(t, pool, "sampling")
	repo := NewPgxWorkUnitRepository(pool)
	vol := createTestVolunteer(t, pool)
	for _, tc := range []struct {
		name, config string
		target       int
		already      bool
	}{
		{"disabled", `{"comparison_mode":"EXACT","redundancy_factor":1,"spot_check_enabled":false}`, 0, false},
		{"explicit target", `{"comparison_mode":"EXACT","redundancy_factor":1,"target_copies":3,"spot_check_enabled":true,"spot_check_percentage":10}`, 0, false},
		{"unit target", `{"comparison_mode":"EXACT","redundancy_factor":1,"spot_check_enabled":true,"spot_check_percentage":10}`, 3, false},
		{"existing sample", `{"comparison_mode":"EXACT","redundancy_factor":1,"spot_check_enabled":false}`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := createActiveTestLeaf(t, pool, &uid, "", "", tc.config)
			wu := newTestWorkUnit(id, nil)
			wu.State = WorkUnitStateQueued
			wu.TargetCopies = tc.target
			wu.SpotCheck = tc.already
			if err := repo.Create(ctx, wu); err != nil {
				t.Fatal(err)
			}
			landed, err := repo.FlushReservations(ctx, []FlushReservation{{
				WorkUnitID: wu.ID, VolunteerID: vol, SpotCheck: true, DeadlineSeconds: 60, ReservedUntil: time.Now().Add(time.Minute),
			}}, types.NilID(), 0)
			if err != nil {
				t.Fatal(err)
			}
			mark := repo.MarkSpotCheck(ctx, wu.ID)
			if (len(landed) == 1) != tc.already || (mark == nil) != tc.already {
				t.Errorf("landed=%d, mark error=%v, existing sample=%v", len(landed), mark, tc.already)
			}
		})
	}
}

func TestPriorSpotStampCannotLimitThreeCopies(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	uid := createTestUser(t, pool, "prior-sample")
	id := createActiveTestLeaf(t, pool, &uid, "", "", `{"comparison_mode":"EXACT","redundancy_factor":3}`)
	wu := newTestWorkUnit(id, nil)
	wu.State = WorkUnitStateQueued
	wu.SpotCheck = true
	if err := NewPgxWorkUnitRepository(pool).Create(ctx, wu); err != nil {
		t.Fatal(err)
	}
	var target, quorum int
	if err := pool.QueryRow(ctx, `SELECT `+effTargetWuL+`, `+effQuorumWuL+`
		FROM work_units wu JOIN leafs l ON l.id = wu.leaf_id WHERE wu.id=$1`, wu.ID).Scan(&target, &quorum); err != nil {
		t.Fatal(err)
	}
	if target != 3 || quorum != 3 {
		t.Fatalf("existing stamp: target %d quorum %d, want 3 of 3", target, quorum)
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
