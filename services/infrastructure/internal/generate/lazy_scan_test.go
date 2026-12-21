package generate

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

// The lazy leaves are at positions 200, 201, and 401 among active leaves.
type refillPages struct {
	*mockLeafRepo
	t      *testing.T
	active []*leaf.Leaf
	calls  []string
	failAt string
	onList func()
}

func (r *refillPages) List(_ context.Context, filters leaf.LeafListFilters, page types.PaginationRequest) ([]*leaf.Leaf, types.PaginationResponse, error) {
	r.t.Helper()
	if filters.State == nil || *filters.State != leaf.StateActive || page.PageSize != types.MaxPageSize {
		r.t.Fatalf("expected a bounded page of active leaves, got %+v, %+v", filters, page)
	}
	r.calls = append(r.calls, page.Cursor)
	if r.onList != nil {
		r.onList()
	}
	if r.failAt != "" && page.Cursor == r.failAt {
		return nil, types.PaginationResponse{}, errors.New("page unavailable")
	}
	switch page.Cursor {
	case "":
		return r.active[:200], types.PaginationResponse{HasMore: true, NextCursor: "middle"}, nil
	case "middle":
		return r.active[200:400], types.PaginationResponse{HasMore: true, NextCursor: "end"}, nil
	case "end":
		return r.active[400:], types.PaginationResponse{}, nil
	default:
		r.t.Fatalf("unexpected continuation %q", page.Cursor)
		return nil, types.PaginationResponse{}, nil
	}
}

func pagedRefill(t *testing.T) (*LazyManager, *refillPages, *mockWorkUnitRepo) {
	t.Helper()
	repo := &refillPages{mockLeafRepo: newMockLeafRepo(), t: t}
	for position := 1; position <= 401; position++ {
		p := &leaf.Leaf{ID: types.NewID(), State: leaf.StateActive}
		p.DataConfig.GenerationMode = leaf.GenerationModeEager
		if position == 200 || position == 201 || position == 401 {
			p = makeMonteCarloProject(false, 1)
			p.DataConfig.LazyBatchSize = 1
		}
		repo.active = append(repo.active, p)
		repo.leafs[p.ID] = p
	}
	wu := newMockWURepo()
	mgr := newTestLazyManager(wu, &mockBatchRepo{}, repo.mockLeafRepo)
	mgr.leafRepo = repo
	return mgr, repo, wu
}

func TestScanProjectsVisitsEveryActivePage(t *testing.T) {
	mgr, repo, wu := pagedRefill(t)
	for pass := 1; pass <= 2; pass++ {
		repo.calls = nil
		mgr.scanProjects(context.Background())
		if !slices.Equal(repo.calls, []string{"", "middle", "end"}) {
			t.Errorf("pass %d: cursors %q, want all three pages", pass, repo.calls)
		}
		if wu.bulkCreated != 3 {
			t.Errorf("pass %d: %d work units, want 3 total", pass, wu.bulkCreated)
		}
		for _, pos := range []int{200, 201, 401} {
			cursor := cursorOf(repo.mockLeafRepo, repo.active[pos-1].ID)
			if cursor.TotalGenerated != 1 || cursor.LastSeedOffset != 1 {
				t.Errorf("pass %d: position %d cursor %+v, want one trial", pass, pos, cursor)
			}
		}
	}
}

func TestScanProjectsRetriesAfterPageFailure(t *testing.T) {
	mgr, repo, wu := pagedRefill(t)
	repo.failAt = "middle"
	mgr.scanProjects(context.Background())
	if !slices.Equal(repo.calls, []string{"", "middle"}) || wu.bulkCreated != 1 {
		t.Fatalf("failed scan: cursors %q, units %d, want stop at page two after one unit", repo.calls, wu.bulkCreated)
	}
	repo.calls, repo.failAt = nil, ""
	mgr.scanProjects(context.Background())
	if !slices.Equal(repo.calls, []string{"", "middle", "end"}) || wu.bulkCreated != 3 {
		t.Errorf("next scan: cursors %q, units %d, want three pages and three units in total", repo.calls, wu.bulkCreated)
	}
}

func TestScanProjectsStopsOnCancellation(t *testing.T) {
	mgr, repo, wu := pagedRefill(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo.onList = cancel
	mgr.scanProjects(ctx)
	mgr.scanProjects(ctx)
	if len(repo.calls) != 1 || wu.bulkCreated != 0 {
		t.Errorf("cancelled scan: calls %d, units %d, want one list call and no generation", len(repo.calls), wu.bulkCreated)
	}
}
