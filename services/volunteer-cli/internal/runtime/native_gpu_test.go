package runtime

import (
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
)

func TestNativeAndContainerSharePhysicalGPU(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	pool := &GPUReservations{}
	cards := []*GpuDetectionResult{
		{Vendor: "nvidia", DeviceID: "nvidia:GPU-small", VendorIndex: 0, VRAMMB: 4096, MaxVRAMPct: 100, ComputeCapability: "8.6"},
		{Vendor: "nvidia", DeviceID: "nvidia:GPU-large", VendorIndex: 1, VRAMMB: 32768, MaxVRAMPct: 75, ComputeCapability: "8.6"},
	}
	cr, _ := newTestContainerRuntime(t, &MockDockerClient{})
	cr.UseGPUReservations(pool)
	cr.SetGPUs(cards)
	nr := NewNativeRuntime(t.TempDir(), newTestLogger())
	nr.UseGPUReservations(pool)
	nr.setNativeGPUs(cards, "linux", "amd64")
	wu := WorkUnitFromProto(&lettucev1.WorkUnitAssignment{WorkUnitId: "native", Runtime: "NATIVE",
		ExecutionSpec: &lettucev1.ExecutionSpec{GpuRequired: true, GpuType: "NVIDIA", MinGpuVramMb: 24576, GpuComputeCapability: "8.6"}})
	if wu.ExecutionSpec.MinGPUVRAMMB != 24576 || wu.ExecutionSpec.GPUComputeCapability != "8.6" {
		t.Fatal("lost GPU constraints in assignment")
	}
	// The modifier sees the exact environment cmd.Start would receive.
	nr.SetCommandModifier(func(cmd *exec.Cmd, _ int, _ CPUGrant) error {
		if !slices.Contains(cmd.Env, "CUDA_VISIBLE_DEVICES=GPU-large") || !slices.Contains(cmd.Env, "LETTUCE_GPU_VRAM_LIMIT_MB=24576") {
			t.Error("wrong native card or budget")
		}
		if cr.CanRunGPU(wu.ExecutionSpec, true) || nr.CanRunGPU(wu.ExecutionSpec, true) {
			t.Fatal("small card cannot satisfy a second large request")
		}
		if !cr.CanRunGPU(ExecutionSpec{GPUType: "ANY"}, true) {
			t.Error("smaller GPU should still be available")
		}
		return nil
	})
	binary := buildTestBinary(t, "gpu-probe", `package main
 import "os"
 func main(){_ = os.WriteFile(os.Getenv("LETTUCE_OUTPUT_FILE"),[]byte(os.Getenv("CUDA_VISIBLE_DEVICES")),0600)}
 `)
	digest, err := fileChecksumSHA256(binary)
	if err != nil {
		t.Fatal(err)
	}
	wu.ExecutionSpec.BinaryChecksums = map[string]string{platformKey(): digest}
	prep := &PrepareResult{BinaryPath: binary, WorkDir: t.TempDir()}
	wu.EnvVars = map[string]string{"CUDA_VISIBLE_DEVICES": "all"}
	result, err := nr.Execute(t.Context(), wu, prep)
	if err != nil || string(result.OutputData) != "GPU-large" {
		t.Fatalf("native GPU execution: %v, %v", result, err)
	}
	if !cr.CanRunGPU(wu.ExecutionSpec, true) {
		t.Fatal("native exit did not free device")
	}
	if _, err := pool.acquire(t.Context(), "container", RuntimeContainer, wu.ExecutionSpec, ""); err != nil {
		t.Fatal(err)
	}
	if nr.CanRunGPU(wu.ExecutionSpec, true) {
		t.Error("container and native assigned same device")
	}
	pool.release("container")
	if err := nr.RestoreGPU(t.Context(), wu.ID, wu.ExecutionSpec, "nvidia:GPU-small", 4096); err == nil {
		t.Fatal("resumed on undersized device")
	}
	if err := nr.RestoreGPU(t.Context(), wu.ID, wu.ExecutionSpec, "nvidia:GPU-large", 24576); err != nil {
		t.Fatal(err)
	}
	id, grant := nr.GPUGrant(wu.ID)
	if id != "nvidia:GPU-large" || grant != 24576 || cr.CanRunGPU(wu.ExecutionSpec, true) {
		t.Fatal("wrong device or budget after resume")
	}
	nr.ReleaseGPU(wu.ID)
	cards[1].MaxVRAMPct = 50
	nr.setNativeGPUs(cards, "linux", "amd64")
	if nr.CanRunGPU(wu.ExecutionSpec, false) {
		t.Fatal("ignored reduced VRAM allowance")
	}
	if err := nr.RestoreGPU(t.Context(), wu.ID, ExecutionSpec{GPUType: "ANY"}, id, grant); err == nil {
		t.Fatal("resumed beyond previous grant")
	}
	cards[1].MaxVRAMPct = 100
	cards[1].ComputeCapability = "8.0"
	nr.setNativeGPUs(cards, "linux", "amd64")
	if nr.CanRunGPU(wu.ExecutionSpec, false) {
		t.Fatal("combined capability of small card and memory of large card")
	}
}
func TestNativeMetalOnlyOnSingleAppleDevice(t *testing.T) {
	nr := NewNativeRuntime(t.TempDir(), newTestLogger())
	mac := &GpuDetectionResult{Vendor: "apple", VRAMMB: 32768, MaxVRAMPct: 50}
	spec := ExecutionSpec{GPURequired: true, GPUType: "METAL", MinGPUVRAMMB: 16384}
	nr.setNativeGPUs([]*GpuDetectionResult{mac}, "darwin", "arm64")
	if !nr.CanRunGPU(spec, true) {
		t.Fatal("single Metal GPU is usable without model files")
	}
	if err := nr.RestoreGPU(t.Context(), "first", spec, "apple:0", 16384); err != nil {
		t.Fatal(err)
	}
	if nr.CanRunGPU(spec, true) {
		t.Fatal("Metal device already reserved")
	}
	nr.ReleaseGPU("first")
	nr.setNativeGPUs([]*GpuDetectionResult{mac, mac}, "darwin", "arm64")
	if nr.CanRunGPU(spec, false) {
		t.Error("cannot constrain Metal on multiple devices")
	}
	nr.setNativeGPUs([]*GpuDetectionResult{{Vendor: "amd"}, {Vendor: "intel"}, {Vendor: "nvidia"}}, "linux", "amd64")
	if nr.CanRunGPU(ExecutionSpec{GPUType: "ANY"}, false) {
		t.Fatal("admitted a native device without a reliable selector")
	}
}

func TestNativeGPURechecksCachedAndRestoredBinary(t *testing.T) {
	dir := t.TempDir()
	nr := NewNativeRuntime(dir, newTestLogger())
	nr.setNativeGPUs([]*GpuDetectionResult{{Vendor: "apple", VRAMMB: 8192, MaxVRAMPct: 50}}, "darwin", "arm64")
	expected := checksumSHA256([]byte("expected"))
	path := filepath.Join(dir, "cache", "binaries", expected)
	if goruntime.GOOS == "windows" {
		path += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := nr.ensureBinary(t.Context(), nil, "unused", expected); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("cache accepted changed bytes: %v", err)
	}
	wu := &WorkUnit{ID: "restored", ExecutionSpec: ExecutionSpec{GPURequired: true, GPUType: "METAL"}}
	for _, checksum := range []string{"", expected} {
		wu.ExecutionSpec.BinaryChecksums = map[string]string{platformKey(): checksum}
		if _, err := nr.Execute(t.Context(), wu, &PrepareResult{BinaryPath: path, WorkDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "checksum") {
			t.Errorf("restored GPU binary was not verified: %v", err)
		}
	}
}
