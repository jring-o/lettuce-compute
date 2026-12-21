package daemon

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

type amdContainer struct{ *mockRuntime }

func (*amdContainer) UseGPUReservations(*runtime.GPUReservations) {}
func (*amdContainer) SetGPUs([]*runtime.GpuDetectionResult)       {}
func (*amdContainer) SupportsGPU(string) bool                     { return true }
func (*amdContainer) CanRunGPU(spec runtime.ExecutionSpec, free bool) bool {
	return spec.GPUType == "AMD"
}

func TestMixedProgramUsesAssignedRuntime(t *testing.T) {
	for _, commonGPU := range []bool{true, false} {
		t.Run(fmt.Sprintf("commonGPU=%t", commonGPU), func(t *testing.T) {
			mc := &mockClient{}
			srv := &ServerConnection{Name: "test", VolunteerID: "v", Client: mc, Available: true}
			d := newFetcherTestDaemon([]*ServerConnection{srv})
			d.cfg.DataDir = t.TempDir()
			d.runtimeRegistry.Register(runtime.NewNativeRuntime(d.cfg.DataDir, d.logger))
			cr := &amdContainer{&mockRuntime{name: "container", canHandle: true}}
			d.runtimeRegistry.Register(cr)
			d.cachedHW = &lettucev1.HardwareCapabilities{Gpus: []*lettucev1.GpuInfo{
				{Vendor: "amd", VramMb: 16384, MaxVramPct: 100, SupportedRuntimes: []string{"CONTAINER"}},
			}}
			leaf := CachedLeafInfo{ID: "leaf-1", Slug: "leaf-1", State: "ACTIVE", HasPinnedAlternatives: true,
				ExecutionSpec:        &CachedExecutionSpec{Image: "new", GPUType: "NVIDIA", GPURequired: true},
				ResourceRequirements: &CachedResourceRequirements{GPURequired: commonGPU, GPUType: "NVIDIA"}}
			d.leafCache.PopulateForTest(srv.Name, &CachedHeadInfo{Leafs: []CachedLeafInfo{leaf}})
			if d.leafNeedsAbsentGPU(leaf) {
				t.Error("probing the mixed queue required a native GPU")
			}
			assignment := &lettucev1.WorkUnitAssignment{
				WorkUnitId: "00000000-0000-4000-8000-000000000001", LeafId: leaf.ID, Runtime: "CONTAINER",
				ExecutionSpec: &lettucev1.ExecutionSpec{Image: "old", GpuRequired: true, GpuType: "AMD"},
			}
			mc.requestWorkUnitFn = func(context.Context, *lettucev1.RequestWorkUnitRequest) (*lettucev1.RequestWorkUnitResponse, error) {
				return &lettucev1.RequestWorkUnitResponse{Assignments: []*lettucev1.WorkUnitAssignment{assignment}}, nil
			}
			f := NewFetcher(d, NewPreFetchQueue(4, d.logger), d.weightedSelector, d.leafCache)
			f.pausedRuntimes["native"] = time.Now()
			if got, err := f.fetchOne(t.Context()); err != nil || got != 1 || cr.getPrepareCalls() != 1 {
				t.Fatalf("paused native runtime hid a compatible container: pushed=%d, err=%v", got, err)
			}
			assignment.WorkUnitId = "00000000-0000-4000-8000-000000000002"
			assignment.ExecutionSpec.GpuType = "NVIDIA"
			if got, _ := f.bufferBatch(t.Context(), srv, leaf.fetchShape(), []*lettucev1.WorkUnitAssignment{assignment}); got != 0 {
				t.Fatal("prepared an incompatible GPU assignment")
			}
			assignment.ExecutionSpec.GpuType = "AMD"
			f.pausedRuntimes["container"] = time.Now()
			if got, _ := f.bufferBatch(t.Context(), srv, leaf.fetchShape(), []*lettucev1.WorkUnitAssignment{assignment}); got != 0 {
				t.Fatal("prepared a paused container assignment")
			}
			delete(f.pausedRuntimes, "container")
			srv.Config.TrustedRuntimes = []string{"NATIVE"}
			if got, _ := f.bufferBatch(t.Context(), srv, leaf.fetchShape(), []*lettucev1.WorkUnitAssignment{assignment}); got != 0 || cr.getPrepareCalls() != 1 {
				t.Fatal("prepared an untrusted container assignment")
			}
		})
	}
}

func TestMixedProgramChecksAssignedFiles(t *testing.T) {
	srv := &ServerConnection{Name: "test", VolunteerID: "v", Client: &mockClient{}, Available: true}
	d := newFetcherTestDaemon([]*ServerConnection{srv})
	d.cfg.DataDir = t.TempDir()
	d.cfg.ResourceLimits.MaxDiskGB = 1
	d.limiter = &thresholdLimiter{availMB: 8192}
	data := make([]byte, 8<<20)
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	dir := runtime.SharedArtifactCacheDir(d.cfg.DataDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, digest), data, 0600); err != nil {
		t.Fatal(err)
	}
	leaf := CachedLeafInfo{ID: "leaf-1", HasPinnedAlternatives: true,
		ExecutionSpec:        &CachedExecutionSpec{Image: "new"},
		ResourceRequirements: &CachedResourceRequirements{MinDiskMB: 1020}}
	d.leafCache.PopulateForTest(srv.Name, &CachedHeadInfo{Leafs: []CachedLeafInfo{leaf}})
	if ok, why := d.leafDiskGate(leaf.fetchShape()); !ok {
		t.Errorf("cached file blocked probe: %s", why)
	}
	f := NewFetcher(d, NewPreFetchQueue(4, d.logger), d.weightedSelector, d.leafCache)
	for i, hash := range []string{strings.Repeat("a", 64), digest} {
		a := &lettucev1.WorkUnitAssignment{
			WorkUnitId: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), LeafId: leaf.ID, Runtime: "NATIVE",
			ExecutionSpec: &lettucev1.ExecutionSpec{MaxDiskMb: 32, SharedArtifacts: []*lettucev1.SharedArtifact{
				{Name: "mesh", Url: "https://example.org/mesh", Sha256: hash, SizeBytes: int64(len(data))},
			}},
		}
		if got, _ := f.bufferBatch(t.Context(), srv, leaf.fetchShape(), []*lettucev1.WorkUnitAssignment{a}); got != i {
			t.Errorf("cached=%t, pushed=%d, want %d", i == 1, got, i)
		}
	}
}
