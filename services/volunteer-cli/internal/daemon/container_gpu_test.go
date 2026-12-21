package daemon

import (
	goruntime "runtime"
	"testing"

	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

func TestContainerGPUFetchChecksPassthrough(t *testing.T) {
	d := newTestDaemon(&mockClient{}, &mockRuntime{})
	cr := runtime.NewContainerRuntimeWithClient(t.TempDir(), d.logger, nil)
	cr.SetBackend(runtime.BackendDocker)
	d.runtimeRegistry.Register(cr)
	d.detectedGPUs = []*runtime.GpuDetectionResult{{Vendor: "intel", Model: "GPU"}}
	d.cfg.ResourceLimits.MaxGPUVRAMPct = 80
	d.setAdvertisedResourceLimits()
	leaf := CachedLeafInfo{ExecutionSpec: &CachedExecutionSpec{Image: "img", GPURequired: true, GPUType: "ANY"}}
	if !d.HasGPU() || !d.leafNeedsAbsentGPU(leaf) {
		t.Error("should skip container leaf when advertised card has no passthrough")
	}
	leaf.ExecutionSpec.Image = ""
	if d.leafNeedsAbsentGPU(leaf) {
		t.Error("container restriction must not change other runtimes")
	}
	d.detectedGPUs = append(d.detectedGPUs, &runtime.GpuDetectionResult{Vendor: "nvidia"})
	d.setAdvertisedResourceLimits()
	leaf.ExecutionSpec.Image = "img"
	if d.leafNeedsAbsentGPU(leaf) == runtime.ContainerBackendSupportsGPU(goruntime.GOOS, runtime.BackendDocker, "", "nvidia") {
		t.Error("NVIDIA fetch decision disagrees with Docker passthrough support")
	}
	updated := *d.cfg
	updated.GPUOverrides = []config.GPUOverride{{Index: 1, Disabled: true}}
	d.ApplyConfig(&updated)
	if got := d.advertisedHardware().GetGpus(); len(got) != 1 || got[0].Vendor != "intel" {
		t.Fatalf("advertised GPUs = %v", got)
	}
	if !d.leafNeedsAbsentGPU(leaf) {
		t.Error("live-disabled NVIDIA card still usable by container")
	}
}
