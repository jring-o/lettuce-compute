//go:build integration

package e2e_test

import (
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
)

func TestNativeAssignmentMatchesPlatform(t *testing.T) {
	for _, gpu := range []bool{false, true} {
		for _, platform := range []string{"windows", "linux"} {
			t.Run(platform, func(t *testing.T) {
				env, cleanup := setupHeadsLeafsServer(t)
				defer cleanup()
				ctx := t.Context()
				o := hlDefaultLeafOpts("Native measurement")
				o.ExecConfig = leaf.ExecutionConfig{Runtime: "NATIVE", Binaries: map[string]string{"linux_amd64": "https://example.org/compute"}, BinaryChecksums: map[string]string{"linux_amd64": wasmTestChecksum}, GPURequired: gpu, MaxMemoryMB: 4096, MaxDiskMB: 1024, MaxCPUSeconds: 3600}
				if gpu {
					o.ExecConfig.GPUType = "NVIDIA"
				}
				lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "native-check"), o)
				generateLeafWUs(t, env, lf.ID, 1)
				p := genVolunteerKey(t)
				hw := &lettucev1.HardwareCapabilities{Os: platform, CpuArch: "amd64", CpuCores: 8, MaxCpuCores: 4, MemoryTotalMb: 32768, MaxMemoryMb: 16384, DiskAvailableMb: 102400, MaxDiskMb: 51200, Gpus: []*lettucev1.GpuInfo{{Model: "Synthetic", Vendor: "nvidia", VramMb: 16384, MaxVramPct: 100, SupportedRuntimes: []string{"NATIVE"}}}}
				reg, err := env.grpc.RegisterVolunteer(signFor(t, ctx, p), &lettucev1.RegisterVolunteerRequest{PublicKey: p, DisplayName: "tester", Hardware: hw, AvailableRuntimes: []string{"NATIVE"}, SchedulingMode: "ALWAYS"})
				if err != nil {
					t.Fatal(err)
				}
				response, err := env.grpc.RequestWorkUnit(signFor(t, ctx, p), &lettucev1.RequestWorkUnitRequest{VolunteerId: reg.GetVolunteerId(), PublicKey: p, LeafIds: []string{lf.ID.String()}})
				if err != nil {
					t.Fatal(err)
				}
				if (platform == "linux") != (len(response.Assignments) == 1) {
					t.Errorf("gpu=%t host=%s got %d assignments", gpu, platform, len(response.Assignments))
				}
				for _, a := range response.Assignments {
					if a.ExecutionSpec.Binaries[platform+"_amd64"] == "" {
						t.Errorf("no corresponding binary for %s", platform)
					}
				}
			})
		}
	}
}

func TestBrowserEffectiveGPURequirement(t *testing.T) {
	for _, fromSpec := range []bool{false, true} {
		label := "requirements"
		if fromSpec {
			label = "execution"
		}
		t.Run(label, func(t *testing.T) {
			env, cleanup := setupHeadsLeafsServer(t)
			defer cleanup()
			ctx := t.Context()
			o := hlDefaultLeafOpts("WebGPU measurement")
			o.ExecConfig = leaf.ExecutionConfig{Runtime: "WASM", Binaries: map[string]string{"wasm": "https://example.org/main.wasm", "wgsl": "https://example.org/render.wgsl"}, BinaryChecksums: map[string]string{"wasm": wasmTestChecksum, "wgsl": wasmTestChecksum}, GPURequired: fromSpec, GPUType: "WEBGPU", MaxMemoryMB: 4096, MaxDiskMB: 10240, MaxCPUSeconds: 3600}
			o.ResourceReqs = &leaf.ResourceRequirements{GPURequired: !fromSpec}
			lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "web-check"), o)
			if !lf.ResourceRequirements.GPURequired && !lf.ExecutionConfig.GPURequired {
				t.Fatal("fixture did not store flags")
			}
			generateLeafWUs(t, env, lf.ID, 1)
			bc := newBrowserClient(env.httpURL)
			bc.register(t, []string{"WASM"}, true, []string{"WEBGPU"})
			w := bc.requestWorkGPU(t, []string{lf.ID.String()})
			if w == nil {
				t.Fatal("no assignment")
			}
			t.Logf("%s spec=%t requirements=%t response=%t shader=%t", label, lf.ExecutionConfig.GPURequired, lf.ResourceRequirements.GPURequired, w.ExecutionSpec.GPURequired, w.ExecutionSpec.Binaries["wgsl"] != "")
			if !w.ExecutionSpec.GPURequired {
				t.Error("GPU lost on browser assignment")
			}
		})
	}
}

// A version change must not hide a second copy whose executable still runs
// on this machine, whether the original pin is a snapshot or a version.
func TestCatalogSignalsEarlierProgram(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		env, cleanup := setupHeadsLeafsServer(t)
		ctx := t.Context()
		opts := hlDefaultLeafOpts("Program change")
		lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "pin-owner"), opts)
		repo := leaf.NewPgxRepository(env.pool)
		publish := func(label string, exec leaf.ExecutionConfig) {
			t.Helper()
			v := &leaf.ArtifactVersion{LeafID: lf.ID, VersionLabel: label, RuntimeType: exec.Runtime, ExecutionConfig: exec}
			if err := repo.PublishVersion(ctx, v); err != nil {
				t.Fatal(err)
			}
			if err := repo.SetCurrentVersion(ctx, lf.ID, v.ID); err != nil {
				t.Fatal(err)
			}
		}
		if versioned {
			publish("v1", lf.ExecutionConfig)
		}
		generateLeafWUs(t, env, lf.ID, 1)
		var id types.ID
		if err := env.pool.QueryRow(ctx, "SELECT id FROM work_units WHERE leaf_id=$1", lf.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.EnsureWorkUnitPin(ctx, id); err != nil {
			t.Fatal(err)
		}
		check := func(want bool) {
			t.Helper()
			resp, err := env.grpc.GetHeadInfo(ctx, &lettucev1.GetHeadInfoRequest{})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range resp.Leafs {
				if row.Id == lf.ID.String() {
					if row.HasPinnedAlternatives != want {
						t.Errorf("versioned=%v, older program hint=%v, want %v", versioned, row.HasPinnedAlternatives, want)
					}
					return
				}
			}
			t.Fatal("missing catalog entry")
		}
		check(false)
		next := lf.ExecutionConfig
		next.Binaries = map[string]string{"darwin_arm64": "https://example.org/new-metal"}
		next.BinaryChecksums = map[string]string{"darwin_arm64": wasmTestChecksum}
		next.GPURequired = true
		next.GPUType = "METAL"
		publish("v2", next)
		check(true)
		cleanup()
	}
}
