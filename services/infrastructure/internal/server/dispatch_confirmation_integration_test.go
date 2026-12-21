//go:build integration

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/assignment"
	headconfig "github.com/lettuce-compute/infrastructure/internal/config"
	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/result"
	"github.com/lettuce-compute/infrastructure/internal/transition"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/volunteer"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cancelAfterPin struct {
	leaf.ArtifactVersionRepository
	cancel context.CancelFunc
}

func (c cancelAfterPin) PreviewWorkUnitPins(ctx context.Context, ids []types.ID) (map[types.ID]leaf.WorkUnitPin, error) {
	pin, e := c.ArtifactVersionRepository.PreviewWorkUnitPins(ctx, ids)
	c.cancel()
	return pin, e
}

func TestDispatchRefusedSibling(t *testing.T) {
	for _, hr := range []bool{false, true} {
		name := "next eligible candidate"
		if hr {
			name = "hardware class"
		}
		t.Run(name, func(t *testing.T) {
			pool := newBG17SingleConnPool(t)
			lf, first, v, _ := bg17Seed(t, pool)
			ctx := t.Context()
			if _, e := pool.Exec(ctx, "UPDATE work_units SET correlation_group='pair' WHERE id=$1", first); e != nil {
				t.Fatal(e)
			}
			second, third := types.NewID(), types.NewID()
			for _, u := range []struct {
				id    types.ID
				group string
			}{{second, "pair"}, {third, "other"}} {
				if _, err := pool.Exec(ctx, `
                    INSERT INTO work_units(id, leaf_id, state, priority, input_data, code_artifact_ref,
                        parameters, estimated_duration_seconds, deadline_seconds, reassignment_count,
                        max_reassignments, flagged_for_review, correlation_group, target_copies)
                    SELECT $1, leaf_id, state, priority, input_data, code_artifact_ref, parameters,
                        estimated_duration_seconds, deadline_seconds, reassignment_count,
                        max_reassignments, flagged_for_review, $2, 2
                    FROM work_units WHERE id = $3`, u.id, u.group, first); err != nil {
					t.Fatal(err)
				}
			}
			repo := workunit.NewPgxWorkUnitRepository(pool)
			leaves := &fakeLeafRepo{}
			c := newTestCacheWithHead(repo, leaves, &fakeAssignRepo{}, types.NewID(), time.Minute)
			l, err := leaf.NewPgxRepository(pool).GetByID(ctx, lf)
			if err != nil {
				t.Fatal(err)
			}
			if hr {
				l.ValidationConfig.HomogeneousRedundancy = true
				if _, e := pool.Exec(ctx, `UPDATE leafs SET validation_config=validation_config||'{"homogeneous_redundancy":true}'::jsonb WHERE id=$1`, lf); e != nil {
					t.Fatal(e)
				}
			}
			c.warm(l, leaves)
			c.deps.artifactVersionRepo = leaf.NewPgxRepository(pool)
			c.fetchAndStage(ctx, 1, []types.ID{first, third}, nil)
			if !hr {
				c.fetchAndStage(ctx, 1, []types.ID{first, second}, nil)
			}
			if c.readyLen() == 0 || c.ready[0].unit.ID != second {
				t.Fatal("refused sibling must be first in queue")
			}
			// A different replica acquires a related copy after local staging.
			if _, e := repo.ReserveCopy(ctx, first, v.ID, nil, time.Now().Add(time.Hour), 3600); e != nil {
				t.Fatal(e)
			}
			opts := capableOpts(v.ID, 0)
			opts.AvailableRuntimes = []string{"WASM"}
			opts.HRClass = "AuthenticAMD/linux/amd64"
			opts.LeafIDs = []types.ID{lf}
			c.cfg.minSendInterval = time.Minute
			got, _ := c.HandOut(v.ID, opts, 1)
			if !hr {
				if len(got) != 1 || got[0].unit.ID != third {
					t.Fatalf("wanted unrelated assignment in same poll, got %d", len(got))
				}
				return
			}
			if len(got) != 0 {
				t.Fatal("unexpected delivery")
			}
			row, e := repo.GetByID(ctx, second)
			if e != nil {
				t.Fatal(e)
			}
			live, e := repo.CountLiveCopies(ctx, second)
			if e != nil {
				t.Fatal(e)
			}
			if live != 0 || row.HRClass != nil {
				t.Errorf("refused request left live=%d or a class pin=%v", live, row.HRClass != nil)
			}
			if _, err = pool.Exec(ctx, "UPDATE leafs SET execution_config=jsonb_set(execution_config, '{max_memory_mb}', '768') WHERE id=$1", lf); err != nil {
				t.Fatal(err)
			}
			var pinned bool
			if err = pool.QueryRow(ctx, "SELECT pinned_execution_config IS NOT NULL OR pinned_artifact_version_id IS NOT NULL FROM work_units WHERE id=$1", second).Scan(&pinned); err != nil {
				t.Fatal(err)
			}
			if pinned {
				t.Errorf("refused assignment has durable program pin and %d copies", live)
			}
			if _, err := repo.CloseCopyByVolunteer(ctx, first, v.ID, "ABANDONED", nil, ""); err != nil {
				t.Fatal(err)
			}
			c.fetchAndStage(ctx, 1, []types.ID{first, third}, nil)
			opts.HRClass = "GenuineIntel/linux/amd64"
			if got, _ := c.HandOut(v.ID, opts, 1); len(got) == 1 && got[0].execConfig != nil && got[0].execConfig.MaxMemoryMB != 768 {
				t.Errorf("first actual dispatch after edit got old program %d MiB, want 768", got[0].execConfig.MaxMemoryMB)
			} else if len(got) != 1 || got[0].unit.ID != second {
				t.Fatal("new class could not reserve after refusal")
			}
			row, e = repo.GetByID(ctx, second)
			if e != nil || row.HRClass == nil || *row.HRClass != opts.HRClass {
				t.Fatalf("wrong pin on first accepted reservation: %+v, %v", row, e)
			}
		})
	}
}

func TestDispatchUsesPublishedProgram(t *testing.T) {
	pool := newBG17SingleConnPool(t)
	lf, unit, v, _ := bg17Seed(t, pool)
	ctx := t.Context()
	r := workunit.NewPgxWorkUnitRepository(pool)
	versions := leaf.NewPgxRepository(pool)
	config := leaf.ExecutionConfig{
		Runtime: "NATIVE", MaxMemoryMB: 512,
		Binaries:        map[string]string{"linux_amd64": "https://example.org/compute"},
		BinaryChecksums: map[string]string{"linux_amd64": "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	}
	leaf.ApplyExecutionConfigDefaults(&config)
	if e := leaf.ValidateExecutionConfig(&config); e != nil {
		t.Fatal(e)
	}
	pub := &leaf.ArtifactVersion{LeafID: lf, VersionLabel: "v1", RuntimeType: "NATIVE", ExecutionConfig: config}
	if e := versions.PublishVersion(ctx, pub); e != nil {
		t.Fatal(e)
	}
	if e := versions.SetCurrentVersion(ctx, lf, pub.ID); e != nil {
		t.Fatal(e)
	}
	l, e := versions.GetByID(ctx, lf)
	if e != nil {
		t.Fatal(e)
	}
	l.ExecutionConfig.GPURequired = true
	l.ExecutionConfig.GPUType = "NVIDIA"
	if e := leaf.ValidateExecutionConfig(&l.ExecutionConfig); e != nil {
		t.Fatal(e)
	}
	if e := versions.Update(ctx, l); e != nil {
		t.Fatal(e)
	}
	leaves := &fakeLeafRepo{}
	c := newTestCacheWithHead(r, leaves, &fakeAssignRepo{}, types.NewID(), time.Minute)
	c.deps.leafRepo = versions
	c.deps.artifactVersionRepo = versions
	c.fetchAndStage(ctx, 1, nil, nil)
	opts := capableOpts(v.ID, 0)
	opts.NativePlatform = "linux_amd64"
	got, e := r.FindNextAssignable(ctx, opts)
	if e != nil || got == nil || got.ID != unit {
		t.Fatalf("published program not eligible: %v", e)
	}
	if c.readyLen() != 1 {
		t.Fatal("cache not ready")
	}
	refusal := candidateRefusal(c, v.ID, opts, unit)
	if got, _ := c.HandOut(v.ID, opts, 1); len(got) == 0 {
		t.Errorf("CPU published version selected by SQL but cached unpinned work refused with %q", refusal)
	}
	svc := &volunteerService{pool: pool, logger: testLogger()}
	catalog, err := svc.GetHeadInfo(ctx, &lettucev1.GetHeadInfoRequest{})
	if err != nil || len(catalog.Leafs) != 1 || catalog.Leafs[0].ExecutionSpec.GpuRequired || catalog.Leafs[0].ResourceRequirements.GpuType != config.GPUType {
		t.Errorf("catalog must describe CPU publication, got %v, %v", catalog, err)
	}
	rec := httptest.NewRecorder()
	leaf.NewHeadHandler(&headconfig.HeadConfig{}, pool, testLogger()).HandleGetHeadInfo(rec, httptest.NewRequest(http.MethodGet, "/api/v1/head", nil))
	var httpCatalog leaf.HeadInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &httpCatalog); err != nil || len(httpCatalog.Leafs) != 1 || httpCatalog.Leafs[0].ExecutionSpec.GPURequired || httpCatalog.Leafs[0].ExecutionSpec.GPUType != config.GPUType {
		t.Errorf("web catalog should match the CPU publication, got %s, %v", rec.Body, err)
	}
	// Activating the draft invalidates the CPU snapshot for new work.
	h := leaf.NewLeafHandler(versions, pool, testLogger())
	h.SetDispatchInvalidator(c)
	req := httptest.NewRequest(http.MethodPost, "/versions", strings.NewReader(`{"version_label":"v2"}`))
	req.SetPathValue("leaf_id", lf.String())
	rec = httptest.NewRecorder()
	h.HandlePublishVersion(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish GPU version: %s", rec.Body)
	}
	if _, fresh := c.peekLeafFresh(lf); fresh {
		t.Fatal("activation did not invalidate cached publication")
	}
	c.warmLeaf(ctx, lf)
	if refreshed := c.peekLeaf(lf); refreshed == nil || !refreshed.ExecutionConfig.GPURequired || refreshed.ExecutionConfig.GPUType != "NVIDIA" {
		t.Fatal("cache did not adopt activated GPU version")
	}
}

func TestDispatchCanceledDuringPin(t *testing.T) {
	pool := newBG17SingleConnPool(t)
	lf, unit, v, pub := bg17Seed(t, pool)
	ctx, cancel := context.WithCancel(contextWithGRPCAuthPublicKey(t.Context(), pub))
	defer cancel()
	if _, e := pool.Exec(ctx, "UPDATE work_units SET correlation_group='pair' WHERE id=$1", unit); e != nil {
		t.Fatal(e)
	}
	r := workunit.NewPgxWorkUnitRepository(pool)
	versions := leaf.NewPgxRepository(pool)
	svc := NewVolunteerService(pool, "test", time.Now(), volunteer.NewPgxRepository(pool), r, versions, assignment.NewPgxRepository(pool), result.NewPgxRepository(pool), workunit.NewPgxBatchRepository(pool), nil, nil, testLogger(), transition.TrustPolicy{}).(*volunteerService)
	c := newTestCacheWithHead(r, &fakeLeafRepo{}, &fakeAssignRepo{}, types.NewID(), time.Minute)
	c.deps.leafRepo = versions
	c.deps.artifactVersionRepo = cancelAfterPin{versions, cancel}
	c.putIdentity(v)
	svc.dispatchCache = c
	c.fetchAndStage(ctx, 1, nil, nil)
	req := &lettucev1.RequestWorkUnitRequest{VolunteerId: v.ID.String(), PublicKey: pub, LeafIds: []string{lf.String()}, MaxAssignments: 1}
	_, e := svc.RequestWorkUnit(ctx, req)
	live, err := r.CountLiveCopies(t.Context(), unit)
	if err != nil {
		t.Fatal(err)
	}
	var pinned bool
	if err = pool.QueryRow(t.Context(), "SELECT pinned_execution_config IS NOT NULL OR pinned_artifact_version_id IS NOT NULL FROM work_units WHERE id=$1", unit).Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	if pinned {
		t.Errorf("canceled request has durable pin and %d copies", live)
	}
	if ctx.Err() == nil {
		t.Fatalf("cancel did not run, err %v", e)
	}
	if live != 0 || c.inflightFor(v.ID) != 0 || status.Code(e) != codes.Canceled {
		t.Errorf("request canceled before confirmation, RPC error %v, %d live copies, %d held", e, live, c.inflightFor(v.ID))
	}
}

// Simulate a publication between program eligibility and the copy write.
type editDuringSelection struct {
	leaf.ArtifactVersionRepository
	after func()
}

func (s editDuringSelection) PreviewWorkUnitPins(ctx context.Context, ids []types.ID) (map[types.ID]leaf.WorkUnitPin, error) {
	pin, err := s.ArtifactVersionRepository.PreviewWorkUnitPins(ctx, ids)
	s.after()
	return pin, err
}

func TestDispatchPublicationRace(t *testing.T) {
	for _, mode := range []string{"grouped", "ordinary", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			pool := newBG17SingleConnPool(t)
			lf, unit, v, _ := bg17Seed(t, pool)
			ctx := t.Context()
			if mode == "grouped" {
				if _, err := pool.Exec(ctx, "UPDATE work_units SET correlation_group='pair' WHERE id=$1", unit); err != nil {
					t.Fatal(err)
				}
			}
			r := workunit.NewPgxWorkUnitRepository(pool)
			versions := leaf.NewPgxRepository(pool)
			c := newTestCacheWithHead(r, &fakeLeafRepo{}, &fakeAssignRepo{}, types.NewID(), time.Minute)
			c.deps.leafRepo = versions
			c.deps.artifactVersionRepo = editDuringSelection{versions, func() {
				if _, err := pool.Exec(ctx, `UPDATE leafs SET execution_config = jsonb_set(execution_config, '{max_memory_mb}', '768') WHERE id=$1`, lf); err != nil {
					t.Fatal(err)
				}
			}}
			opts := capableOpts(v.ID, 0)
			opts.AvailableRuntimes = []string{"WASM"}
			var got []handOutResult
			if mode == "fallback" {
				got, _ = c.handOutFromDB(ctx, v.ID, v.ID, "", opts, fallbackPlan{limit: 1})
			} else {
				c.fetchAndStage(ctx, 1, nil, nil)
				got, _ = c.HandOut(v.ID, opts, 1)
			}
			if len(got) > 0 {
				t.Errorf("handed out old program %d MiB across concurrent edit", got[0].execConfig.MaxMemoryMB)
			}
			live, err := r.CountLiveCopies(ctx, unit)
			if err != nil {
				t.Fatal(err)
			}
			var pinned bool
			if err := pool.QueryRow(ctx, "SELECT pinned_execution_config IS NOT NULL OR pinned_artifact_version_id IS NOT NULL FROM work_units WHERE id=$1", unit).Scan(&pinned); err != nil {
				t.Fatal(err)
			}
			if pinned || live != 0 || c.inflightFor(v.ID) != 0 || c.pendingWriteCount() != 0 {
				t.Errorf("edited program left pin=%t copies=%d held=%d pending=%d", pinned, live, c.inflightFor(v.ID), c.pendingWriteCount())
			}
		})
	}
}

func TestDispatchBatchFreezesOnFirstCopy(t *testing.T) {
	pool := newBG17SingleConnPool(t)
	ctx := t.Context()
	_, first, v, _ := bg17Seed(t, pool)
	_, second, other, _ := bg17Seed(t, pool)
	ids := []types.ID{first, second}
	if _, err := pool.Exec(ctx, "UPDATE work_units SET target_copies = 2 WHERE id = ANY($1::uuid[])", ids); err != nil {
		t.Fatal(err)
	}
	r := workunit.NewPgxWorkUnitRepository(pool)
	versions := leaf.NewPgxRepository(pool)
	c := newTestCacheWithHead(r, &fakeLeafRepo{}, &fakeAssignRepo{}, types.NewID(), time.Minute)
	c.deps.leafRepo = versions
	c.deps.artifactVersionRepo = versions
	c.fetchAndStage(ctx, 2, nil, nil)
	offer := func(id types.ID, pending int) {
		t.Helper()
		opts := capableOpts(id, 0)
		opts.AvailableRuntimes = []string{"WASM"}
		got, _ := c.HandOut(id, opts, 2)
		if len(got) != 2 || c.pendingWriteCount() != pending {
			t.Fatalf("assignments=%d pending=%d, want 2 and %d", len(got), c.pendingWriteCount(), pending)
		}
		for _, r := range got {
			if r.execConfig == nil || r.execConfig.MaxMemoryMB != 512 {
				t.Fatal("copy lost its original program")
			}
		}
	}
	offer(v.ID, 0)
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM work_units w JOIN work_unit_assignment_history h ON h.work_unit_id = w.id
		WHERE w.id = ANY($1::uuid[]) AND w.pinned_execution_config IS NOT NULL AND h.outcome IS NULL`, ids).Scan(&n); err != nil || n != 2 {
		t.Fatalf("first copies with committed programs = %d, err %v", n, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE leafs SET execution_config = jsonb_set(execution_config, '{max_memory_mb}', '768')`); err != nil {
		t.Fatal(err)
	}
	offer(other.ID, 2)
}
