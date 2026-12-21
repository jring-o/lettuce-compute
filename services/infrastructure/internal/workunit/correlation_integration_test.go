//go:build integration

package workunit

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/types"
)

// A single head setting orders eligible work. A bulk request can label
// related units but cannot choose the dispatch seed.
func TestDispatchShuffleAcrossSelectionPaths(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	owner := createTestUser(t, pool, "head-order")
	id := createActiveTestLeaf(t, pool, &owner, "", "", valConfigRedundancy1)
	v := createTestVolunteer(t, pool)
	for _, seed := range []string{"run-order", "study-\u03bb", `study\winter`, `study\123`} {
		t.Run(seed, func(t *testing.T) {
			if _, err := pool.Exec(ctx, "DELETE FROM work_units WHERE leaf_id=$1", id); err != nil {
				t.Fatal(err)
			}
			r := NewPgxWorkUnitRepository(pool).WithDispatchShuffleSeed(seed)
			var ids []types.ID
			for i := 0; i < 12; i++ {
				ids = append(ids, mustQueuedWU(t, ctx, r, id).ID)
			}
			slices.SortFunc(ids, func(a, b types.ID) int {
				return strings.Compare(DispatchOrderHash(seed, id, a), DispatchOrderHash(seed, id, b))
			})
			if _, err := pool.Exec(ctx, "UPDATE work_units SET priority='HIGH' WHERE id=$1", ids[len(ids)-1]); err != nil {
				t.Fatal(err)
			}
			first, err := r.FindNextAssignable(ctx, reserveOpts(v, 0))
			if err != nil || first == nil || first.ID != ids[len(ids)-1] {
				t.Fatalf("direct assignment = %+v, err %v, want high priority first", first, err)
			}
			refill, err := r.FindDispatchableBatch(ctx, len(ids), nil, nil)
			if err != nil || len(refill) != len(ids) {
				t.Fatalf("refill: %v, %d candidates", err, len(refill))
			}
			for i, row := range refill[1:] {
				if row.WorkUnit.ID != ids[i] {
					t.Fatalf("refill order differs from Go at position %d", i+1)
				}
			}
			for _, head := range []types.ID{types.NilID(), types.NewID()} {
				batch, err := r.FindAssignableBatch(ctx, reserveOpts(v, 0), 3, nil, head, time.Minute)
				if err != nil || len(batch) != 3 || batch[0].ID != ids[len(ids)-1] || batch[1].ID != ids[0] || batch[2].ID != ids[1] {
					t.Fatalf("unexpected priority or hash order for head %s: %v, err %v", head, batch, err)
				}
			}
		})
	}
}

func TestCorrelationTransactions(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := createTestUser(t, pool, "correlation-races")
	a := createActiveTestLeaf(t, pool, &owner, "", "", valConfigRedundancy1)
	b := createActiveTestLeaf(t, pool, &owner, "", "", valConfigRedundancy1)
	repo := NewPgxWorkUnitRepository(pool)
	for _, tc := range []struct {
		name                                                     string
		sameLeaf, flushFirst, flushSecond, sameHost, sameSubject bool
	}{
		{name: "direct on one leaf", sameLeaf: true},
		{name: "direct across leaves"},
		{name: "batched then direct", flushFirst: true},
		{name: "direct then batched", flushSecond: true},
		{name: "two replica flushes", flushFirst: true, flushSecond: true},
		{name: "different accounts with one subject", flushFirst: true, sameSubject: true},
		{name: "different accounts with one host", flushSecond: true, sameHost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l2 := b
			if tc.sameLeaf {
				l2 = a
			}
			u1, u2 := newTestWorkUnit(a, nil), newTestWorkUnit(l2, nil)
			for _, u := range []*WorkUnit{u1, u2} {
				u.CorrelationGroup, u.State = &tc.name, WorkUnitStateQueued
				if err := repo.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			v1, h1 := createTestVolunteer(t, pool), types.NewID()
			v2, h2 := v1, types.NewID()
			if tc.sameSubject {
				v2 = createTestVolunteer(t, pool)
				did := "did:example:" + types.NewID().String()
				setVolunteerDID(t, pool, v1, did, "OK")
				setVolunteerDID(t, pool, v2, did, "STALE")
			}
			if tc.sameHost {
				v2, h2 = createTestVolunteer(t, pool), h1
			}
			tx1, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx1.Rollback(ctx)
			tx2, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx2.Rollback(ctx)
			reserve := func(r *PgxWorkUnitRepository, u *WorkUnit, v, host types.ID, flush bool) bool {
				t.Helper()
				until := time.Now().Add(time.Hour)
				if flush {
					landed, err := r.FlushReservations(ctx, []FlushReservation{{WorkUnitID: u.ID, VolunteerID: v, HostID: &host, ReservedUntil: until, DeadlineSeconds: 3600}}, types.NewID(), time.Minute)
					if err != nil {
						t.Fatal(err)
					}
					return len(landed) > 0
				}
				opts := reserveOpts(v, 0)
				opts.HostID, opts.LeafIDs = &host, []types.ID{u.LeafID}
				// Restrict the picker to this case's queued pair.
				w, err := r.ReserveNextAssignable(ctx, opts, time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				return w != nil
			}
			if !reserve(NewPgxWorkUnitRepository(tx1), u1, v1, h1, tc.flushFirst) {
				t.Fatal("first transaction missed")
			}
			if reserve(NewPgxWorkUnitRepository(tx2), u2, v2, h2, tc.flushSecond) {
				t.Fatal("second transaction also reserved a sibling")
			}
			if err := tx2.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := tx1.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if got := len(liveCopyVolunteers(t, pool, u1.ID)) + len(liveCopyVolunteers(t, pool, u2.ID)); got != 1 {
				t.Fatalf("%d live copies, want one", got)
			}
			if _, err := pool.Exec(ctx, "UPDATE work_units SET state='VALIDATED' WHERE id = ANY($1)", []types.ID{u1.ID, u2.ID}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHardwareClassBoundOnlyOnAcceptedCopy(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	owner := createTestUser(t, pool, "hardware-class")
	lf := createActiveTestLeaf(t, pool, &owner, "", "", valConfigRedundancy1)
	if _, err := pool.Exec(ctx, `
        UPDATE leafs SET validation_config = validation_config || '{"homogeneous_redundancy":true,"redundancy_factor":2}'::jsonb
        WHERE id = $1`, lf); err != nil {
		t.Fatal(err)
	}
	repo := NewPgxWorkUnitRepository(pool)
	wu := mustQueuedWU(t, ctx, repo, lf)
	a, b := createTestVolunteer(t, pool), createTestVolunteer(t, pool)
	flush := func(vol types.ID, class string, want int) {
		t.Helper()
		rec := FlushReservation{WorkUnitID: wu.ID, VolunteerID: vol, HRClass: class, ReservedUntil: time.Now().Add(time.Hour), DeadlineSeconds: 3600}
		got, err := repo.FlushReservations(ctx, []FlushReservation{rec}, types.NilID(), time.Minute)
		if err != nil || len(got) != want {
			t.Fatalf("class %q assigned %v, err %v, want %d", class, got, err, want)
		}
	}
	flush(a, "first", 1)
	// Another replica staged its copy before the first reservation pinned
	// the unit. Its incompatible offer must fail at the database boundary.
	flush(b, "other", 0)
	flush(b, "first", 1)
}

// The late submitter and a second dispatcher can both see an empty group
// until one commits. Exercise both orders with two open transactions.
func TestLateResultSharesReservationLocks(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	owner := createTestUser(t, pool, "late-contribution")
	lf := createActiveTestLeaf(t, pool, &owner, "", "", valConfigRedundancy1)
	repo := NewPgxWorkUnitRepository(pool)
	a, b := mustQueuedWU(t, ctx, repo, lf), mustQueuedWU(t, ctx, repo, lf)
	if _, err := pool.Exec(ctx, "UPDATE work_units SET correlation_group='pair' WHERE leaf_id=$1", lf); err != nil {
		t.Fatal(err)
	}
	vol := createTestVolunteer(t, pool)
	for _, lateFirst := range []bool{true, false} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		first, second := NewPgxWorkUnitRepository(tx), repo
		if !lateFirst {
			first, second = second, first
		}
		late := func() {
			t.Helper()
			ok, err := first.ReserveLateContribution(ctx, a.ID, vol, nil, "vol:"+vol.String())
			if err != nil || ok != lateFirst {
				t.Fatalf("late first %t, allowed %t, err %v", lateFirst, ok, err)
			}
		}
		assign := func() {
			t.Helper()
			got, err := second.FlushReservations(ctx, []FlushReservation{{WorkUnitID: b.ID, VolunteerID: vol, ReservedUntil: time.Now().Add(time.Hour), DeadlineSeconds: 3600}}, types.NilID(), time.Minute)
			if err != nil || (len(got) > 0) == lateFirst {
				t.Fatalf("late first %t, assigned %v, err %v", lateFirst, got, err)
			}
		}
		if lateFirst {
			late()
			assign()
		} else {
			assign()
			late()
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCorrelationOwnerAndCampaign(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	r := NewPgxWorkUnitRepository(pool)
	one, two := createTestUser(t, pool, "owner-one"), createTestUser(t, pool, "owner-two")
	first := createActiveTestLeaf(t, pool, &one, "", "", valConfigRedundancy1)
	sibling := createActiveTestLeaf(t, pool, &one, "", "", valConfigRedundancy1)
	unrelated := createActiveTestLeaf(t, pool, &two, "", "", valConfigRedundancy1)
	group := "same group"
	v := createTestVolunteer(t, pool)
	var batch []FlushReservation
	var units []*WorkUnit
	for _, tc := range []struct {
		leaf     types.ID
		campaign string
	}{{first, "one"}, {sibling, "one"}, {sibling, "two"}, {unrelated, "one"}} {
		u := newTestWorkUnit(tc.leaf, nil)
		u.State, u.CorrelationGroup, u.CorrelationCampaign = WorkUnitStateQueued, &group, tc.campaign
		u.CorrelationOwner = "untrusted"
		units = append(units, u)
	}
	if err := r.BulkCreate(ctx, units); err != nil {
		t.Fatal(err)
	}
	for _, u := range units {
		batch = append(batch, FlushReservation{WorkUnitID: u.ID, VolunteerID: v, ReservedUntil: time.Now().Add(time.Hour), DeadlineSeconds: 3600})
	}
	campaign := "two"
	list, _, err := r.List(ctx, WorkUnitListFilters{LeafID: &sibling, CorrelationGroup: &group, CorrelationCampaign: &campaign}, types.PaginationRequest{})
	if err != nil || len(list) != 1 || list[0].ID != units[2].ID || list[0].CorrelationOwner != "user:"+one.String() {
		t.Fatalf("scoped list = %+v, err %v", list, err)
	}
	got, err := r.FlushReservations(ctx, batch, types.NilID(), time.Minute)
	if err != nil || len(got) != 3 {
		t.Fatalf("scoped batch = %+v, err %v, want three independent scopes", got, err)
	}
	for i, u := range units {
		if active := len(liveCopyVolunteers(t, pool, u.ID)) != 0; active != (i != 1) {
			t.Errorf("unit %d active=%v", i, active)
		}
	}
	if _, err := r.ReserveCopy(ctx, units[1].ID, v, nil, time.Now().Add(time.Hour), 3600); err == nil {
		t.Fatal("direct copy bypassed sibling reservation")
	}
	if _, err := r.CloseCopyByVolunteer(ctx, units[0].ID, v, "ABANDONED", nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReserveCopy(ctx, units[1].ID, v, nil, time.Now().Add(time.Hour), 3600); err != nil {
		t.Fatal(err)
	}
}
