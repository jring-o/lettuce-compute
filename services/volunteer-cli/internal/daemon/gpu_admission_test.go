package daemon

import (
	"context"
	goruntime "runtime"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

func TestStartOnlyWithCompatibleGPU(t *testing.T) {
	if goruntime.GOOS != "windows" && goruntime.GOOS != "linux" {
		t.Skip("requires a native CUDA host platform")
	}
	d := newBufferTestDaemon(t, 2, 2, 0)
	d.cfg.DataDir = t.TempDir()
	d.cfg.ResourceLimits.MaxGPUVRAMPct = 100
	d.cfg.ResourceLimits.MaxMemoryMB = 8192
	d.runtimeRegistry = NewRuntimeRegistry()
	nr := runtime.NewNativeRuntime(d.cfg.DataDir, d.logger)
	d.runtimeRegistry.Register(nr)
	d.wireGPUReservations(nr)
	d.detectedGPUs = []*runtime.GpuDetectionResult{
		{Vendor: "nvidia", DeviceID: "nvidia:GPU-small", VRAMMB: 4096},
		{Vendor: "nvidia", DeviceID: "nvidia:GPU-large", VRAMMB: 24576},
	}
	d.cachedHW = &lettucev1.HardwareCapabilities{}
	d.refreshGPUInventory()
	started := make(chan string, 2)
	unblock := make(chan struct{})
	mc := &mockClient{startWorkFn: func(ctx context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		started <- req.WorkUnitId
		<-unblock
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}}
	server := &ServerConnection{Name: "test", VolunteerID: "vol", Client: mc}
	for _, id := range []string{"one", "two"} {
		item := bufItem(id, 0)
		item.Conn = server
		item.Runtime = nr
		item.Prep = &runtime.PrepareResult{WorkDir: t.TempDir()}
		item.WU.Runtime = "native"
		item.WU.ExecutionSpec = runtime.ExecutionSpec{MaxMemoryMB: 512, GPURequired: true, GPUType: "NVIDIA", MinGPUVRAMMB: 16384}
		item.FetchedAt = time.Now()
		if err := d.prefetchQueue.Push(item); err != nil {
			t.Fatal(err)
		}
	}
	d.fillSlots(t.Context())
	n := d.slotManager.ActiveCount()
	for i := 0; i < n; i++ {
		select {
		case x := <-started:
			if id, _ := nr.GPUGrant(x); id != "nvidia:GPU-large" {
				t.Errorf("StartWork sent before reserving the compatible card: %q", id)
			}
		case <-time.After(5 * time.Second):
			close(unblock)
			t.Fatal("StartWork timed out")
		}
	}
	close(unblock)
	for i := 0; i < n; i++ {
		<-d.slotManager.results
	}
	if !nr.CanRunGPU(runtime.ExecutionSpec{MinGPUVRAMMB: 16384}, true) {
		t.Error("refused start retained GPU")
	}
	if n != 1 || d.prefetchQueue.Len() != 1 {
		t.Errorf("%d slots invoked StartWork despite only 1 card with >= 16384 MB", n)
	}
}

func TestGPUReleasedOnCanceledStartOrLaunchFailure(t *testing.T) {
	if goruntime.GOOS != "windows" && goruntime.GOOS != "linux" {
		t.Skip("requires a native CUDA host platform")
	}
	for _, cancelStart := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d := newBufferTestDaemon(t, 1, 1, 0)
		nr := runtime.NewNativeRuntime(t.TempDir(), d.logger)
		nr.SetGPUs([]*runtime.GpuDetectionResult{{Vendor: "nvidia", DeviceID: "nvidia:GPU-test", VRAMMB: 8192, MaxVRAMPct: 100}})
		item := bufItem("gpu", 0)
		item.Runtime = nr
		item.WU.Runtime = "native"
		item.WU.ExecutionSpec = runtime.ExecutionSpec{GPURequired: true, GPUType: "ANY"}
		item.Prep = &runtime.PrepareResult{WorkDir: t.TempDir()} // missing binary
		started := make(chan struct{})
		item.Conn = &ServerConnection{Client: &mockClient{startWorkFn: func(ctx context.Context, _ *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
			close(started)
			if cancelStart {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &lettucev1.StartWorkResponse{Ok: true}, nil
		}}}
		if err := d.slotManager.StartSlot(ctx, d.slotManager.AvailableSlotID(), item, d); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
			if cancelStart {
				cancel()
			}
		case <-time.After(5 * time.Second):
			t.Fatal("StartWork did not run")
		}
		select {
		case result := <-d.slotManager.results:
			if result.Err == nil || !nr.CanRunGPU(item.WU.ExecutionSpec, true) {
				t.Fatalf("cancel=%t: expected failed attempt and free GPU, got %v", cancelStart, result.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("GPU slot did not return")
		}
	}
}

func TestResumedNativeGPUKeepsOriginalGrant(t *testing.T) {
	if goruntime.GOOS != "windows" && goruntime.GOOS != "linux" {
		t.Skip("requires a native CUDA host platform")
	}
	d := newBufferTestDaemon(t, 2, 2, 0)
	nr := runtime.NewNativeRuntime(t.TempDir(), d.logger)
	card := &runtime.GpuDetectionResult{Vendor: "nvidia", DeviceID: "nvidia:GPU-large", VRAMMB: 24576, MaxVRAMPct: 100}
	nr.SetGPUs([]*runtime.GpuDetectionResult{card})
	spec := runtime.ExecutionSpec{GPURequired: true, GPUType: "NVIDIA", MinGPUVRAMMB: 4096}
	if err := nr.RestoreGPU(t.Context(), "one", spec, card.DeviceID, 12288); err != nil {
		t.Fatal(err)
	}
	id, grant := nr.GPUGrant("one")
	if grant != 12288 {
		t.Errorf("saved grant %d, want original 12288", grant)
	}
	nr.ReleaseGPU("one")
	card.MaxVRAMPct = 75
	nr.SetGPUs([]*runtime.GpuDetectionResult{card})
	if err := nr.RestoreGPU(t.Context(), "one", spec, id, grant); err != nil {
		t.Errorf("second resume refused even though actual grant 12288 <= 18432: %v", err)
	}
}

func TestFetchOlderCompatibleProgram(t *testing.T) {
	if goruntime.GOOS != "windows" && goruntime.GOOS != "linux" {
		t.Skip("requires a native CUDA host platform")
	}
	mc := &mockClient{}
	d := newTestDaemonWithResources(mc, &mockRuntime{canHandle: true}, &thresholdLimiter{availMB: 1 << 30}, nil)
	d.cfg.DataDir = t.TempDir()
	d.cfg.ResourceLimits.MaxGPUVRAMPct = 100
	d.runtimeRegistry = NewRuntimeRegistry()
	nr := runtime.NewNativeRuntime(d.cfg.DataDir, d.logger)
	d.runtimeRegistry.Register(nr)
	d.wireGPUReservations(nr)
	d.detectedGPUs = []*runtime.GpuDetectionResult{{Vendor: "nvidia", DeviceID: "nvidia:GPU-large", VRAMMB: 24576}}
	d.cachedHW = &lettucev1.HardwareCapabilities{}
	d.refreshGPUInventory()
	job := &runtime.WorkUnit{Runtime: "native", ExecutionSpec: runtime.ExecutionSpec{GPURequired: true, GPUType: "NVIDIA"}}
	if !d.gpuFits(job, false) {
		t.Fatal("test device is unusable for old program")
	}
	var mixed bool
	mc.getHeadInfoFn = func(context.Context, *lettucev1.GetHeadInfoRequest) (*lettucev1.GetHeadInfoResponse, error) {
		return &lettucev1.GetHeadInfoResponse{Leafs: []*lettucev1.LeafInfo{{
			Id: "example", Slug: "example", State: "ACTIVE", HasPinnedAlternatives: mixed,
			ExecutionSpec:        &lettucev1.ExecutionSpec{Binaries: map[string]string{"darwin_arm64": "https://example.org/new-metal"}, GpuRequired: true, GpuType: "METAL"},
			ResourceRequirements: &lettucev1.LeafResourceRequirements{GpuType: "METAL"},
		}}}, nil
	}
	requested := 0
	mc.requestWorkUnitFn = func(_ context.Context, req *lettucev1.RequestWorkUnitRequest) (*lettucev1.RequestWorkUnitResponse, error) {
		requested++
		if len(req.LeafIds) != 1 || req.LeafIds[0] != "example" || req.MaxAssignments != 1 {
			t.Errorf("expected one bounded request: %+v", req)
		}
		return &lettucev1.RequestWorkUnitResponse{}, nil
	}
	for _, mixed = range []bool{false, true} {
		if err := d.leafCache.Refresh(t.Context(), "default", mc); err != nil {
			t.Fatal(err)
		}
		if d.shouldFetch() != mixed {
			t.Errorf("mixed=%t, wrong availability", mixed)
		}
		f := NewFetcher(d, NewPreFetchQueue(4, d.logger), d.weightedSelector, d.leafCache)
		f.batchSizeFn = func(CachedLeafInfo, float64, float64) int32 { return 4 }
		if _, err := f.fetchOne(t.Context()); err != nil {
			t.Fatal(err)
		}
		if (requested == 1) != mixed {
			t.Errorf("mixed=%t, got %d requests", mixed, requested)
		}
	}
	if ok, _ := d.bufferAccepts(&runtime.WorkUnit{Runtime: "native", ExecutionSpec: runtime.ExecutionSpec{GPURequired: true, GPUType: "METAL"}}); ok {
		t.Fatal("incompatible program accepted")
	}
}
