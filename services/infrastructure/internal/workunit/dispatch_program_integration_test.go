//go:build integration

package workunit

import (
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

func TestAssignableUsesPinnedSharedArtifacts(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := t.Context()
	owner := createTestUser(t, pool, "shared-owner")
	id := createActiveTestLeaf(t, pool, &owner, "", `{"runtime":"NATIVE","binaries":{"linux_amd64":"https://example.org/app"},"shared_artifacts":[{"name":"mesh"}]}`, valConfigRedundancy1)
	repo := NewPgxWorkUnitRepository(pool)
	versions := leaf.NewPgxRepository(pool)
	pin := func() types.ID {
		t.Helper()
		u := mustQueuedWU(t, ctx, repo, id)
		if _, err := versions.EnsureWorkUnitPin(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	publish := func(label string, files ...leaf.SharedArtifact) {
		t.Helper()
		cfg := leaf.ExecutionConfig{Runtime: "NATIVE", Binaries: map[string]string{"linux_amd64": "https://example.org/app"}, SharedArtifacts: files}
		v := &leaf.ArtifactVersion{LeafID: id, VersionLabel: label, RuntimeType: "NATIVE", ExecutionConfig: cfg}
		if err := versions.PublishVersion(ctx, v); err != nil {
			t.Fatal(err)
		}
		if err := versions.SetCurrentVersion(ctx, id, v.ID); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := pin()
	publish("v1", leaf.SharedArtifact{Name: "mesh"})
	versioned := pin()
	publish("v2")
	opts := reserveOpts(createTestVolunteer(t, pool), 0)
	if hint, err := repo.NeedsSharedArtifactUpdate(ctx, opts); err != nil || !hint {
		t.Fatalf("both pins need files: update hint = %v, error %v", hint, err)
	}
	for _, visibility := range []string{"UNLISTED", "PRIVATE", "PUBLIC"} {
		if _, err := pool.Exec(ctx, "UPDATE leafs SET visibility=$2 WHERE id=$1", id, visibility); err != nil {
			t.Fatal(err)
		}
		scoped := opts
		scoped.LeafIDs = []types.ID{id}
		if hint, err := repo.NeedsSharedArtifactUpdate(ctx, scoped); err != nil || hint != (visibility == "PUBLIC") {
			t.Fatalf("%s leaf: update hint = %v, error %v", visibility, hint, err)
		}
	}
	blocked := opts
	blocked.BlockedLeafIDs = []types.ID{id}
	if hint, err := repo.NeedsSharedArtifactUpdate(ctx, blocked); err != nil || hint {
		t.Fatalf("blocked leaf: update hint = %v, error %v", hint, err)
	}
	plain := pin()
	publish("v3", leaf.SharedArtifact{Name: "mesh"})
	if hint, err := repo.NeedsSharedArtifactUpdate(ctx, opts); err != nil || hint {
		t.Fatalf("ordinary job is eligible: update hint = %v, error %v", hint, err)
	}
	rows, err := repo.FindDispatchableBatch(ctx, 10, nil, nil)
	if err != nil || len(rows) != 3 {
		t.Fatalf("refill: %d candidates, %v", len(rows), err)
	}
	for _, row := range rows {
		cfg := row.ProgramRequirements
		if cfg == nil || (len(cfg.SharedArtifacts) > 0) != (row.WorkUnit.ID != plain) {
			t.Errorf("wrong file requirement for %s: %+v", row.WorkUnit.ID, cfg)
		}
	}
	got, err := repo.FindNextAssignable(ctx, opts)
	if err != nil || got == nil || got.ID != plain {
		t.Fatalf("direct selection got %v, %v, want the ordinary pin", got, err)
	}
	for _, head := range []types.ID{types.NilID(), types.NewID()} {
		batch, err := repo.FindAssignableBatch(ctx, opts, 3, nil, head, time.Minute)
		if err != nil || len(batch) != 1 || batch[0].ID != plain {
			t.Fatalf("fallback got %v, %v, want only the ordinary pin", batch, err)
		}
	}
	var claims int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM work_units
		WHERE id IN ($1,$2) AND dispatch_claimed_by IS NOT NULL`, snapshot, versioned).Scan(&claims); err != nil || claims != 0 {
		t.Fatalf("file-dependent fallback claims = %d, error %v", claims, err)
	}
	opts.SupportsSharedArtifacts = true
	batch, err := repo.FindAssignableBatch(ctx, opts, 3, nil, types.NilID(), time.Minute)
	if err != nil || len(batch) != 3 {
		t.Errorf("capable requester: %d assignments, %v", len(batch), err)
	}
}

// A unit still needs another copy when its owner publishes a different
// program. Eligibility must describe the program that copy will run.
func TestAssignableUsesPinnedDevice(t *testing.T) {
	for _, tc := range []struct {
		name                string
		versioned, gpuFirst bool
	}{
		{"versioned GPU to CPU", true, true},
		{"unversioned GPU to CPU", false, true},
		{"CPU to GPU", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, cleanup := setupTestDB(t)
			defer cleanup()
			ctx := t.Context()
			owner := createTestUser(t, pool, "program-owner")
			id := createActiveTestLeaf(t, pool, &owner, "", `{"runtime":"NATIVE","binaries":{"linux_amd64":"https://example.org/app"},"gpu_required":true,"gpu_type":"NVIDIA","max_memory_mb":1024}`, `{"redundancy_factor":2,"agreement_threshold":1.0,"comparison_mode":"EXACT","max_retries":3}`)
			versions := leaf.NewPgxRepository(pool)
			publish := func(label string, gpu bool) {
				t.Helper()
				exec := leaf.ExecutionConfig{Runtime: "NATIVE", Binaries: map[string]string{"linux_amd64": "https://example.org/app"}, MaxMemoryMB: 1024, GPURequired: gpu}
				if gpu {
					exec.GPUType = "NVIDIA"
				}
				v := &leaf.ArtifactVersion{LeafID: id, VersionLabel: label, RuntimeType: "NATIVE", ExecutionConfig: exec}
				if err := versions.PublishVersion(ctx, v); err != nil {
					t.Fatal(err)
				}
				if err := versions.SetCurrentVersion(ctx, id, v.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.versioned {
				publish("v1", tc.gpuFirst)
			}
			repo := NewPgxWorkUnitRepository(pool)
			unit := mustQueuedWU(t, ctx, repo, id)
			if _, err := versions.EnsureWorkUnitPin(ctx, unit.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.ReserveCopy(ctx, unit.ID, createTestVolunteer(t, pool), nil, time.Now().Add(time.Hour), 3600); err != nil {
				t.Fatal(err)
			}
			publish("v2", !tc.gpuFirst)
			checkRefill := func(rows []DispatchCandidate, err error) {
				t.Helper()
				if err != nil || len(rows) != 1 || rows[0].ProgramRequirements == nil {
					t.Fatalf("missing refill candidate: %+v, error %v", rows, err)
				}
				ec := rows[0].ProgramRequirements
				if ec.Runtime != "NATIVE" || ec.MaxMemoryMB != 1024 || ec.GPURequired != tc.gpuFirst || (ec.GPUType == "NVIDIA") != tc.gpuFirst {
					t.Errorf("refill used the wrong program: %+v", ec)
				}
			}
			checkRefill(repo.FindDispatchableBatch(ctx, 10, nil, nil))
			checkRefill(repo.ClaimDispatchableBatch(ctx, types.NewID(), time.Minute, 10, nil, nil))
			opts := reserveOpts(createTestVolunteer(t, pool), 0)
			for _, device := range []string{"", "AMD", "NVIDIA"} {
				opts.GPUOffers = nil
				if device != "" {
					opts.GPUOffers = []GPUOffer{{Runtime: "NATIVE", Vendor: device, AllowedVRAMMB: 8192}}
				}
				want := !tc.gpuFirst || device == "NVIDIA"
				candidate, err := repo.FindNextAssignable(ctx, opts)
				if err != nil || (candidate != nil) != want {
					t.Errorf("direct, GPU %q: matched %t, want %t (error=%v)", device, candidate != nil, want, err)
				}
				batch, err := repo.FindAssignableBatch(ctx, opts, 1, nil, types.NilID(), time.Minute)
				if err != nil || (len(batch) > 0) != want {
					t.Errorf("fallback, GPU %q: matched %d, want %t (error=%v)", device, len(batch), want, err)
				}
			}
		})
	}
}
