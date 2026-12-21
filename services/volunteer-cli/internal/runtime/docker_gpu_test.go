package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestBuildGPUDeviceRequests_NoGPU verifies no DeviceRequests are produced when
// the config requests no GPU.
func TestBuildGPUDeviceRequests_NoGPU(t *testing.T) {
	cfg := &ContainerConfig{Backend: BackendDocker}
	if reqs := buildGPUDeviceRequests(cfg, true); reqs != nil {
		t.Fatalf("expected nil for no-GPU config, got %+v", reqs)
	}
}

// TestBuildGPUDeviceRequests_DockerWithCDI verifies that on the Docker backend,
// when a CDI spec is present, the GPU is requested via Driver "cdi" with a
// per-index CDI device name (works under the toolkit's default CDI/auto mode).
func TestBuildGPUDeviceRequests_DockerWithCDI(t *testing.T) {
	cfg := &ContainerConfig{Backend: BackendDocker, GPUDeviceIDs: []string{"0"}}
	reqs := buildGPUDeviceRequests(cfg, true)
	if len(reqs) != 1 {
		t.Fatalf("expected 1 device request, got %d", len(reqs))
	}
	if reqs[0].Driver != "cdi" {
		t.Errorf("Driver = %q, want \"cdi\"", reqs[0].Driver)
	}
	if len(reqs[0].DeviceIDs) != 1 || reqs[0].DeviceIDs[0] != "nvidia.com/gpu=0" {
		t.Errorf("DeviceIDs = %v, want [nvidia.com/gpu=0]", reqs[0].DeviceIDs)
	}
}

// TestBuildGPUDeviceRequests_DockerNoCDI verifies that on the Docker backend with
// no CDI spec present, the legacy Driver "nvidia" request is used as a fallback.
func TestBuildGPUDeviceRequests_DockerNoCDI(t *testing.T) {
	cfg := &ContainerConfig{Backend: BackendDocker, GPUDeviceIDs: []string{"0"}}
	reqs := buildGPUDeviceRequests(cfg, false)
	if len(reqs) != 1 {
		t.Fatalf("expected 1 device request, got %d", len(reqs))
	}
	if reqs[0].Driver != "nvidia" {
		t.Errorf("Driver = %q, want \"nvidia\"", reqs[0].Driver)
	}
	if len(reqs[0].DeviceIDs) != 1 || reqs[0].DeviceIDs[0] != "0" {
		t.Errorf("DeviceIDs = %v, want [0]", reqs[0].DeviceIDs)
	}
	if len(reqs[0].Capabilities) != 1 || len(reqs[0].Capabilities[0]) != 1 || reqs[0].Capabilities[0][0] != "gpu" {
		t.Errorf("Capabilities = %v, want [[gpu]]", reqs[0].Capabilities)
	}
}

// TestBuildGPUDeviceRequests_PodmanAlwaysCDI verifies that the Podman backend
// always uses Driver "cdi" regardless of host CDI-spec detection (its
// Docker-compatible API ignores Driver "nvidia").
func TestBuildGPUDeviceRequests_PodmanAlwaysCDI(t *testing.T) {
	cfg := &ContainerConfig{Backend: BackendPodman, GPUDeviceIDs: []string{"1"}}
	reqs := buildGPUDeviceRequests(cfg, false)
	if len(reqs) != 1 || reqs[0].Driver != "cdi" {
		t.Fatalf("expected cdi driver for podman, got %+v", reqs)
	}
	if reqs[0].DeviceIDs[0] != "nvidia.com/gpu=1" {
		t.Errorf("DeviceIDs = %v, want [nvidia.com/gpu=1]", reqs[0].DeviceIDs)
	}
}

// TestBuildGPUDeviceRequests_AllGPUs verifies the "all GPUs" path (no explicit
// device IDs, Count != 0) produces nvidia.com/gpu=all under CDI and Count under
// the legacy fallback.
func TestBuildGPUDeviceRequests_AllGPUs(t *testing.T) {
	cdiCfg := &ContainerConfig{Backend: BackendDocker, GPUCount: -1}
	cdiReqs := buildGPUDeviceRequests(cdiCfg, true)
	if len(cdiReqs) != 1 || cdiReqs[0].Driver != "cdi" ||
		len(cdiReqs[0].DeviceIDs) != 1 || cdiReqs[0].DeviceIDs[0] != "nvidia.com/gpu=all" {
		t.Errorf("CDI all-GPUs request = %+v, want cdi/[nvidia.com/gpu=all]", cdiReqs)
	}

	legacyCfg := &ContainerConfig{Backend: BackendDocker, GPUCount: -1}
	legacyReqs := buildGPUDeviceRequests(legacyCfg, false)
	if len(legacyReqs) != 1 || legacyReqs[0].Driver != "nvidia" || legacyReqs[0].Count != -1 {
		t.Errorf("legacy all-GPUs request = %+v, want nvidia/Count=-1", legacyReqs)
	}
}

// TestNvidiaCDIAvailable verifies CDI-spec detection reuses the cdiSpecPaths
// locations via the overridable fileExists hook.
func TestNvidiaCDIAvailable(t *testing.T) {
	withMockFileExists(t, noFilesExist)
	if nvidiaCDIAvailable() {
		t.Error("expected false when no CDI spec present")
	}

	withMockFileExists(t, func(path string) bool { return path == "/etc/cdi/nvidia.yaml" })
	if !nvidiaCDIAvailable() {
		t.Error("expected true when /etc/cdi/nvidia.yaml present")
	}

	// Windows and macOS must never treat host /etc/cdi paths as Docker CDI specs:
	// Windows Docker Desktop WSL2 passes GPUs via Driver "nvidia" (--gpus).
	if nvidiaCDIAvailableForOS("windows") {
		t.Error("expected nvidiaCDIAvailableForOS(windows) == false even when mock fileExists matches /etc/cdi/nvidia.yaml")
	}
	if nvidiaCDIAvailableForOS("darwin") {
		t.Error("expected nvidiaCDIAvailableForOS(darwin) == false")
	}
	if !nvidiaCDIAvailableForOS("linux") {
		t.Error("expected nvidiaCDIAvailableForOS(linux) == true when /etc/cdi/nvidia.yaml present")
	}
}

func TestBuildGPUDeviceRequests_WindowsDockerUsesNvidiaDriver(t *testing.T) {
	// Windows Docker Desktop / WSL2 Engine: BackendDocker, Engine "docker", no Linux CDI.
	cfg := &ContainerConfig{
		Backend:      BackendDocker,
		Engine:       "docker",
		GPUDeviceIDs: []string{"0"},
	}
	reqs := buildGPUDeviceRequests(cfg, nvidiaCDIAvailableForOS("windows"))
	if len(reqs) != 1 {
		t.Fatalf("expected 1 device request, got %d", len(reqs))
	}
	if reqs[0].Driver != "nvidia" {
		t.Errorf("Driver = %q, want \"nvidia\" (--gpus) on Windows Docker WSL2", reqs[0].Driver)
	}
	if len(reqs[0].DeviceIDs) != 1 || reqs[0].DeviceIDs[0] != "0" {
		t.Errorf("DeviceIDs = %v, want [0]", reqs[0].DeviceIDs)
	}

	// Docker-compatible socket served by Podman must still use CDI.
	podmanCompat := &ContainerConfig{
		Backend:      BackendDocker,
		Engine:       "podman",
		GPUDeviceIDs: []string{"0"},
	}
	pReqs := buildGPUDeviceRequests(podmanCompat, false)
	if len(pReqs) != 1 || pReqs[0].Driver != "cdi" {
		t.Fatalf("Docker socket served by Podman must use CDI, got %+v", pReqs)
	}
}

func TestContainerBackendSupportsGPU_Matrix(t *testing.T) {
	cases := []struct {
		goos    string
		backend ContainerBackend
		engine  string
		vendor  string
		want    bool
	}{
		{"linux", BackendDocker, "docker", "nvidia", true},
		{"linux", BackendDocker, "docker", "amd", true},
		{"linux", BackendPodman, "podman", "nvidia", true},
		{"linux", BackendPodman, "podman", "amd", true},
		{"windows", BackendDocker, "docker", "nvidia", true},
		{"windows", BackendDocker, "", "nvidia", true},
		{"windows", BackendDocker, "podman", "nvidia", false},
		{"windows", BackendPodman, "podman", "nvidia", false},
		{"windows", BackendDocker, "docker", "amd", false},
		{"windows", BackendDocker, "docker", "intel", false},
		{"darwin", BackendDocker, "docker", "apple", false},
		{"darwin", BackendPodman, "podman", "apple", false},
	}
	for _, tc := range cases {
		if got := ContainerBackendSupportsGPU(tc.goos, tc.backend, tc.engine, tc.vendor); got != tc.want {
			t.Errorf("ContainerBackendSupportsGPU(%q, %q, %q, %q) = %v, want %v",
				tc.goos, tc.backend, tc.engine, tc.vendor, got, tc.want)
		}
	}
}

func TestWindowsDockerGPUWithCachedArtifact(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	mock := &MockDockerClient{}
	cr, dir := newTestContainerRuntime(t, mock)
	cr.SetGPUPlatformForTest("windows")
	cr.SetBackend(BackendDocker)
	cr.SetEngine("docker")
	cards := []*GpuDetectionResult{
		{Model: "Intel Iris Xe", Vendor: "intel", VRAMMB: 128},
		{Model: "AMD Radeon iGPU", Vendor: "amd", VRAMMB: 512},
		{Model: "NVIDIA GeForce RTX 4070", Vendor: "nvidia", VRAMMB: 12288},
	}
	cr.SetGPUs(cards)

	// A resumed unit has its work directory and cached weights but no
	// in-memory model paths. It must still acquire the correct physical GPU.
	wu, prep := gpuTask(t, cr, 1, "ANY")
	weights := []byte("shared shared files")
	digest := sha256HexBytes(weights)
	cacheDir := SharedArtifactCacheDir(dir)
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(cacheDir, digest)
	if err := os.WriteFile(model, weights, 0600); err != nil {
		t.Fatal(err)
	}
	wu.ExecutionSpec.SharedArtifacts = []SharedArtifact{{Name: "model.gguf", URL: "https://example.org/model.gguf", SHA256: digest, SizeBytes: int64(len(weights))}}
	if _, err := cr.Execute(t.Context(), wu, prep); err != nil {
		t.Fatal(err)
	}
	cfg := mock.LastCreateConfig
	if !slices.Contains(cfg.Binds, model+":/artifacts/model.gguf:ro") || !slices.Contains(cfg.Env, "LETTUCE_ARTIFACTS_DIR=/artifacts") {
		t.Fatalf("missing read-only model: %v, %v", cfg.Binds, cfg.Env)
	}
	if cfg.Engine != "docker" || !slices.Contains(cfg.Env, "NVIDIA_VISIBLE_DEVICES=0") || cfg.Labels[gpuDeviceLabel] != "nvidia:0" {
		t.Fatalf("wrong engine or GPU: %s, %v, %v", cfg.Engine, cfg.Env, cfg.Labels)
	}
	reqs := buildGPUDeviceRequests(cfg, nvidiaCDIAvailableForOS("windows"))
	if len(reqs) != 1 || reqs[0].Driver != "nvidia" || !slices.Equal(reqs[0].DeviceIDs, []string{"0"}) {
		t.Fatalf("wrong Docker GPU request: %+v", reqs)
	}
	if !cr.CanPassGPU("nvidia", true) {
		t.Fatal("finished unit did not release NVIDIA card")
	}

	// Podman on Windows cannot pass through these devices, even behind
	// a Docker-compatible socket. Never silently fall back to CPU.
	for _, backend := range []ContainerBackend{BackendPodman, BackendDocker} {
		cr.SetBackend(backend)
		cr.SetEngine("podman")
		cr.SetGPUs(cards)
		mock.LastCreateConfig = nil
		if _, err := cr.Execute(t.Context(), wu, prep); err == nil || mock.LastCreateConfig != nil {
			t.Fatalf("%s served by Podman started a GPU job", backend)
		}
	}
}
