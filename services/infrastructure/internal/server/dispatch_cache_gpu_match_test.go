package server

import (
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/volunteer"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

// TestLeafMatchesCapabilities_GPURequiredViaExecutionConfig reproduces the #30 GPU
// field-split sub-bug: a leaf that declares it needs a GPU only via the natural
// execution_config.gpu_required flag (leaving the parallel
// resource_requirements.gpu_required unset) must not be handed to a GPU-less
// volunteer. The GPU-presence gate historically keyed only on
// resource_requirements.gpu_required, so such a leaf slipped through.
func TestLeafMatchesCapabilities_GPURequiredViaExecutionConfig(t *testing.T) {
	// A roomy volunteer with NO GPU.
	gpuless := workunit.AssignmentOptions{
		MaxCPUCores:       16,
		MaxMemoryMB:       16384,
		MaxDiskMB:         100 * 1024,
		HasGPU:            false,
		AvailableRuntimes: []string{leaf.RuntimeNative},
		NativePlatform:    "linux_amd64",
	}
	// A GPU volunteer (NVIDIA, plenty of VRAM).
	gpuful := workunit.AssignmentOptions{
		MaxCPUCores:       16,
		MaxMemoryMB:       16384,
		MaxDiskMB:         100 * 1024,
		HasGPU:            true,
		MaxGPUVRAMMB:      24000,
		AvailableRuntimes: []string{leaf.RuntimeNative},
		NativePlatform:    "linux_amd64",
		GPUVendors:        []string{leaf.GPUTypeNvidia},
		GPUOffers:         []workunit.GPUOffer{{Runtime: "NATIVE", Vendor: "NVIDIA", AllowedVRAMMB: 24000}},
	}

	// Leaf needs a GPU, declared ONLY on execution_config (gpu_type left at the
	// default ANY); resource_requirements.gpu_required is unset.
	gpuLeaf := &leaf.Leaf{
		ExecutionConfig: leaf.ExecutionConfig{
			Runtime:     leaf.RuntimeNative,
			Binaries:    map[string]string{"linux_amd64": "https://example.org/app"},
			GPURequired: true,
			MaxMemoryMB: 4096,
		},
		ResourceRequirements: leaf.ResourceRequirements{},
	}

	if leafMatchesCapabilities(gpuLeaf, gpuless) {
		t.Errorf("a GPU-required leaf (execution_config.gpu_required=true) must NOT match a GPU-less volunteer")
	}
	if !leafMatchesCapabilities(gpuLeaf, gpuful) {
		t.Errorf("a GPU-required leaf must match a volunteer that has a GPU with ample VRAM")
	}

	// Regression guard: a leaf that needs no GPU still matches a GPU-less volunteer.
	cpuLeaf := &leaf.Leaf{
		ExecutionConfig: leaf.ExecutionConfig{
			Runtime:     leaf.RuntimeNative,
			Binaries:    map[string]string{"linux_amd64": "https://example.org/app"},
			MaxMemoryMB: 4096,
		},
	}
	if !leafMatchesCapabilities(cpuLeaf, gpuless) {
		t.Errorf("a CPU-only leaf must match a GPU-less volunteer")
	}
}

func TestGPUAssignmentRequiresSingleMatchingCard(t *testing.T) {
	cap := "8.6"
	lf := &leaf.Leaf{ExecutionConfig: leaf.ExecutionConfig{Runtime: "CONTAINER", GPURequired: true, GPUType: "NVIDIA"}, ResourceRequirements: leaf.ResourceRequirements{GPURequired: true, MinGPUVRAMMB: 24576, GPUComputeCapability: &cap}}
	cards := []volunteer.GpuInfo{
		{Vendor: "nvidia", VRAMMB: 4096, MaxVRAMPct: 100, ComputeCapability: cap, SupportedRuntimes: []string{"CONTAINER"}},
		{Vendor: "amd", VRAMMB: 32768, MaxVRAMPct: 100, ComputeCapability: "gfx1100", SupportedRuntimes: []string{"CONTAINER"}},
	}
	opts := workunit.AssignmentOptions{AvailableRuntimes: []string{"CONTAINER"}}
	check := func(name string, want bool) {
		t.Helper()
		_, _, opts.GPUOffers = dispatchGPUs(cards)
		if got := leafMatchesCapabilities(lf, opts); got != want {
			t.Fatalf("%s: matched=%t, want %t", name, got, want)
		}
	}
	check("mixed vendors", false)
	cards[1].Vendor = "nvidia"
	check("wrong capability", false)
	cards[1].ComputeCapability = cap
	cards[1].MaxVRAMPct = 50
	check("limited allowance", false)
	cards[1].MaxVRAMPct = 75
	check("exact fit", true)
	cards[1].SupportedRuntimes = []string{"NATIVE"}
	check("native only", false)
	cards[1].SupportedRuntimes = nil
	check("old client has no placement guarantee", false)
	lf.ExecutionConfig.Runtime = "NATIVE"
	lf.ExecutionConfig.GPUType = "METAL"
	lf.ExecutionConfig.Binaries = map[string]string{"darwin_arm64": "https://example.org/app"}
	opts.NativePlatform = "darwin_arm64"
	opts.AvailableRuntimes = []string{"NATIVE"}
	cards[1].Vendor = "apple"
	cards[1].SupportedRuntimes = []string{"NATIVE"}
	lf.ResourceRequirements.GPUComputeCapability = nil
	check("native Apple Metal", true)
}

func TestAssignmentCarriesEffectiveGPUConstraints(t *testing.T) {
	cap := "8.6"
	lf := &leaf.Leaf{ResourceRequirements: leaf.ResourceRequirements{GPURequired: true, MinGPUVRAMMB: 24576, GPUComputeCapability: &cap}}
	pinned := &leaf.ExecutionConfig{Runtime: leaf.RuntimeContainer, GPUType: "NVIDIA"}
	spec := buildWorkUnitAssignment(&workunit.WorkUnit{}, lf, pinned).ExecutionSpec
	if !spec.GpuRequired || spec.MinGpuVramMb != 24576 || spec.GpuType != "NVIDIA" || spec.GpuComputeCapability != cap {
		t.Fatalf("lost effective GPU requirements: %v", spec)
	}
}
