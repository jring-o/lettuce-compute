//go:build integration

package workunit

import (
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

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
