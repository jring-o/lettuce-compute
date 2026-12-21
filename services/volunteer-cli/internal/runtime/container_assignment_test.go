package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Keep execution on a fake engine, including vendor metrics collection.
func gpuTask(t *testing.T, cr *ContainerRuntime, n int, vendor string) (*WorkUnit, *PrepareResult) {
	t.Helper()
	wu := &WorkUnit{
		ID: fmt.Sprintf("6f1d3c1e-2b8a-4d55-9a57-%012d", n), LeafID: "gpu", DeadlineSeconds: 10,
		ExecutionSpec: ExecutionSpec{Image: "img:1", GPURequired: true, GPUType: vendor},
	}
	prep, err := cr.Prepare(t.Context(), wu)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cr.Cleanup(prep) })
	if err := os.WriteFile(filepath.Join(prep.WorkDir, "output", "output.dat"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	return wu, prep
}

func TestGPUDeviceIsVendorLocal(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.SetGPUs([]*GpuDetectionResult{{Vendor: "amd"}, {Vendor: "nvidia"}})
	wu, prep := gpuTask(t, cr, 1, "NVIDIA")
	if _, err := cr.Execute(t.Context(), wu, prep); err != nil {
		t.Fatal(err)
	}
	cfg := mock.LastCreateConfig
	if !slices.Equal(cfg.GPUDeviceIDs, []string{"0"}) || !slices.Contains(cfg.Env, "NVIDIA_VISIBLE_DEVICES=0") {
		t.Fatalf("first NVIDIA card was assigned %v, want NVIDIA 0", cfg.GPUDeviceIDs)
	}
}

func TestGPUUnsupportedVendorNeverStarts(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	for _, vendor := range []string{"apple", "intel", "amd"} {
		t.Run(vendor, func(t *testing.T) {
			mock := &MockDockerClient{}
			cr, _ := newTestContainerRuntime(t, mock)
			cr.gpuOS = "windows"
			cr.SetBackend(BackendDocker)
			cr.SetGPUs([]*GpuDetectionResult{{Vendor: vendor, PCIBus: "0000:03:00.0"}})
			wu, prep := gpuTask(t, cr, 1, "ANY")
			if _, err := cr.Execute(t.Context(), wu, prep); err == nil || mock.LastCreateConfig != nil {
				t.Fatalf("created %s GPU task without passthrough", vendor)
			}
		})
	}
}

func TestGPUAssignmentsHeldUntilRemoval(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.SetGPUs([]*GpuDetectionResult{{Vendor: "nvidia"}, {Vendor: "nvidia"}})
	first, prep := gpuTask(t, cr, 1, "NVIDIA")
	mock.ContainerCreateFn = func(ctx context.Context, cfg *ContainerConfig) (string, error) {
		return cfg.Labels[WorkUnitIDLabel], nil
	}
	mock.ContainerWaitFn = func(ctx context.Context, id string) (int64, error) {
		if id == first.ID {
			started <- struct{}{}
			select {
			case <-finish:
			case <-ctx.Done():
				return 1, ctx.Err()
			}
		}
		return 0, nil
	}
	done := make(chan error, 1)
	go func() { _, err := cr.Execute(t.Context(), first, prep); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first task returned early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first did not start")
	}
	t.Cleanup(func() {
		select {
		case <-finish:
		default:
			close(finish)
			<-done
		}
	})
	check := func(want string) {
		t.Helper()
		if got := mock.LastCreateConfig.GPUDeviceIDs; !slices.Equal(got, []string{want}) {
			t.Errorf("assigned %v, want [%s]", got, want)
		}
	}
	check("0")
	second, prep2 := gpuTask(t, cr, 2, "NVIDIA")
	if _, err := cr.Execute(t.Context(), second, prep2); err != nil {
		t.Fatal(err)
	}
	check("1")
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	third, prep3 := gpuTask(t, cr, 3, "NVIDIA")
	if _, err := cr.Execute(t.Context(), third, prep3); err != nil {
		t.Fatal(err)
	}
	check("0")
}

func TestGPURenderDeviceFollowsPCIBus(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.gpuReadlink = func(link string) (string, error) {
		if link != "/dev/dri/by-path/pci-0000:0b:00.0-render" {
			t.Fatalf("unexpected AMD device lookup %q", link)
		}
		return "../renderD135", nil
	}
	cards := parseRocmSmiCSV("device,Card series,PCI Bus,VRAM Total Memory (B)\ncard0,AMD GPU,0000:0B:00.0,8589934592\n")
	cr.SetGPUs(append([]*GpuDetectionResult{{Vendor: "nvidia"}}, cards...))
	wu, prep := gpuTask(t, cr, 1, "AMD")
	if _, err := cr.Execute(t.Context(), wu, prep); err != nil {
		t.Fatal(err)
	}
	got := mock.LastCreateConfig
	if len(got.DeviceMappings) != 2 || got.DeviceMappings[0].PathOnHost != "/dev/dri/renderD135" || got.DeviceMappings[1].PathOnHost != "/dev/kfd" || got.Labels[gpuDeviceLabel] != "amd:0000:0b:00.0" {
		t.Fatalf("wrong AMD assignment: %v, %v", got.DeviceMappings, got.Labels)
	}
	for _, target := range []string{"../card0", "../../sda", "/dev/dri/renderD1/../../sda"} {
		if _, err := amdRenderNode("0000:0b:00.0", func(string) (string, error) { return target, nil }); err == nil {
			t.Errorf("accepted invalid render path %s", target)
		}
	}
}

func TestGPUReservationOnResume(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cards := parseNvidiaSmiCSV("RTX A, 4096, 8.6, 0, GPU-A\nRTX B, 8192, 8.6, 1, GPU-B\n")
	for _, card := range cards {
		card.MaxVRAMPct = 50
	}
	cr.SetGPUs(cards)
	old, prep := gpuTask(t, cr, 1, "NVIDIA")
	other, prep2 := gpuTask(t, cr, 2, "NVIDIA")
	labels := map[string]string{WorkUnitIDLabel: old.ID, DataDirLabel: cr.dataDir}
	mock.ContainerListFn = func(context.Context, string) ([]ContainerSummary, error) {
		return []ContainerSummary{{ID: "paused", State: "paused", Labels: labels}}, nil
	}
	if cr.ResumeContainer(t.Context(), old, "paused") {
		t.Fatal("adopted GPU task without an address")
	}
	labels[gpuDeviceLabel] = "nvidia:GPU-A"
	labels[gpuGrantLabel] = "8192"
	if cr.ResumeContainer(t.Context(), old, "paused") || cr.gpuPool.assigned(old.ID).card != nil {
		t.Fatal("adopted above the current GPU budget or leaked its reservation")
	}
	delete(labels, gpuGrantLabel)
	if cr.ResumeContainer(t.Context(), old, "paused") || cr.gpuPool.assigned(old.ID).card != nil {
		t.Fatal("adopted container with unknown original GPU allowance")
	}
	labels[gpuGrantLabel] = "1024"
	mock.ContainerUnpauseFn = func(context.Context, string) error { return fmt.Errorf("unpause failed") }
	if cr.ResumeContainer(t.Context(), old, "paused") || cr.gpuPool.assigned(old.ID).card != nil {
		t.Fatal("failed unpause leaked reservation")
	}
	mock.ContainerUnpauseFn = func(context.Context, string) error {
		if cr.gpuPool.assigned(old.ID).card == nil {
			t.Error("container unpaused before reclaiming its device")
		}
		return nil
	}
	if !cr.ResumeContainer(t.Context(), old, "paused") {
		t.Fatal("failed to adopt known GPU")
	}
	cr.SetGPUs(cards) // a live config refresh must preserve the reservation
	if _, err := cr.Execute(t.Context(), other, prep2); err != nil {
		t.Fatal(err)
	}
	if got := mock.LastCreateConfig.GPUDeviceIDs; !slices.Equal(got, []string{"1"}) {
		t.Fatalf("reused adopted card: %v", got)
	}
	prep.OrphanContainerID = "paused"
	if _, err := cr.Execute(t.Context(), old, prep); err != nil {
		t.Fatal(err)
	}
	if cr.gpuPool.assigned(old.ID).card != nil {
		t.Fatal("completed adoption leaked reservation")
	}
	if !cr.ResumeContainer(t.Context(), old, "paused") {
		t.Fatal("second adoption failed")
	}
	cr.DiscardResumedUnit(t.Context(), old.ID)
	if cr.gpuPool.assigned(old.ID).card != nil {
		t.Fatal("dropped unit leaked reservation")
	}
	cr.SetGPUs(cards[1:])
	if cr.ResumeContainer(t.Context(), old, "paused") {
		t.Fatal("adopted disabled card")
	}
}

func TestGPUProbeOrderDoesNotChangeInventory(t *testing.T) {
	for _, first := range []string{"amd", "nvidia"} {
		ready := make(chan struct{})
		probe := func(vendor string) gpuDetector {
			return gpuDetector{vendor, func() ([]*GpuDetectionResult, error) {
				if vendor == first {
					close(ready)
				} else {
					<-ready
				}
				return []*GpuDetectionResult{{Vendor: vendor}}, nil
			}}
		}
		cards := collectGPUs(t.Context(), []gpuDetector{probe("nvidia"), probe("amd")})
		if len(cards) != 2 || cards[0].DeviceID != "nvidia:0" || cards[1].DeviceID != "amd:0" {
			t.Fatalf("unstable GPU inventory with %s first: %v", first, cards)
		}
	}
}

func TestGPUFilteredNVIDIAKeepsOrdinalAndBudget(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cards := IndexedGPUs([]*GpuDetectionResult{{Vendor: "nvidia"}, {Vendor: "nvidia", VRAMMB: 8192, MaxVRAMPct: 25}})
	cr.SetGPUs(cards[1:])
	wu, prep := gpuTask(t, cr, 1, "ANY")
	if _, err := cr.Execute(t.Context(), wu, prep); err != nil {
		t.Fatal(err)
	}
	got := mock.LastCreateConfig
	if !slices.Equal(got.GPUDeviceIDs, []string{"1"}) || !slices.Contains(got.Env, "NVIDIA_VISIBLE_DEVICES=1") || !slices.Contains(got.Env, "LETTUCE_GPU_VRAM_LIMIT_MB=2048") {
		t.Fatalf("filtered device was renumbered or lost its budget: %v, %v", got.GPUDeviceIDs, got.Env)
	}
}

func TestGPUPlatformLimits(t *testing.T) {
	for _, tc := range []struct {
		os             string
		backend        ContainerBackend
		engine, vendor string
		want           bool
	}{
		{"windows", BackendDocker, "docker", "nvidia", true},
		{"windows", BackendPodman, "podman", "nvidia", false},
		{"windows", BackendDocker, "podman", "nvidia", false},
		{"windows", BackendDocker, "docker", "amd", false},
		{"darwin", BackendDocker, "docker", "apple", false},
		{"linux", BackendPodman, "podman", "amd", true},
		{"linux", BackendPodman, "podman", "intel", false},
	} {
		if got := ContainerBackendSupportsGPU(tc.os, tc.backend, tc.engine, tc.vendor); got != tc.want {
			t.Errorf("passthrough %v: got %v", tc, got)
		}
	}
}

func TestGPUReservationsSurviveReconnectAndUnwindOnFailure(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	cards := []*GpuDetectionResult{{Vendor: "nvidia"}}
	pool := &GPUReservations{}
	mock := &MockDockerClient{ContainerCreateFn: func(context.Context, *ContainerConfig) (string, error) { return "", fmt.Errorf("engine refused task") }}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.UseGPUReservations(pool)
	cr.SetGPUs(cards)
	wu, prep := gpuTask(t, cr, 1, "nvidia")
	if _, err := cr.Execute(t.Context(), wu, prep); err == nil || !cr.CanPassGPU("nvidia", true) {
		t.Fatal("failed create leaked reservation")
	}
	if _, err := pool.acquire(t.Context(), wu.ID, RuntimeContainer, ExecutionSpec{GPUType: "nvidia"}, ""); err != nil {
		t.Fatal(err)
	}
	replacement, _ := newTestContainerRuntime(t, &MockDockerClient{})
	replacement.UseGPUReservations(pool)
	replacement.SetGPUs(cards)
	if !replacement.CanPassGPU("ANY", false) || replacement.CanPassGPU("ANY", true) {
		t.Fatal("reconnect lost occupancy")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := pool.acquire(ctx, "waiter", RuntimeContainer, ExecutionSpec{GPUType: "ANY"}, "")
		done <- err
	}()
	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("waiting assignment returned %v", err)
	}
	pool.release(wu.ID)
	if !replacement.CanPassGPU("ANY", true) {
		t.Fatal("released card did not become available")
	}
}

func TestGPUUnadoptableContainerRemovedBeforeReexecution(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	for _, tc := range []struct{ state, device string }{
		{"running", "nvidia:0"}, {"paused", "nvidia:0"}, {"running", ""}, {"paused", ""},
	} {
		t.Run(tc.state+"/"+tc.device, func(t *testing.T) {
			mock := &MockDockerClient{}
			cr, _ := newTestContainerRuntime(t, mock)
			cr.SetGPUs(nil) // volunteer disabled every GPU after a crash
			wu, prep := gpuTask(t, cr, 1, "NVIDIA")
			ct := func(id, dir, unit string) ContainerSummary {
				return ContainerSummary{ID: id, State: tc.state, Labels: map[string]string{
					DataDirLabel: dir, WorkUnitIDLabel: unit, gpuDeviceLabel: tc.device,
				}}
			}
			mock.ContainerListFn = func(context.Context, string) ([]ContainerSummary, error) {
				return []ContainerSummary{ct("other-data-dir", "another", wu.ID), ct("different-unit", cr.dataDir, "unrelated"), ct("sibling", cr.dataDir, wu.ID), ct("ours", cr.dataDir, wu.ID)}, nil
			}
			var removed []string
			mock.ContainerRemoveFn = func(_ context.Context, id string) error { removed = append(removed, id); return nil }
			mock.ContainerUnpauseFn = func(context.Context, string) error { t.Error("resumed unassignable GPU"); return nil }
			for _, id := range []string{"other-data-dir", "different-unit", "ours"} {
				if cr.ResumeContainer(t.Context(), wu, id) {
					t.Fatalf("adopted %s", id)
				}
			}
			if !slices.Equal(removed, []string{"ours"}) {
				t.Fatalf("removed %v before re-execution, want only ours", removed)
			}
			if _, err := cr.Execute(t.Context(), wu, prep); err == nil || mock.LastCreateConfig != nil {
				t.Fatal("executed a unit with the GPU disabled")
			}
		})
	}
}

func TestGPUAssignmentHonorsDeviceMemory(t *testing.T) {
	withMockExecutor(t, notFoundForAll)
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.SetGPUs([]*GpuDetectionResult{{Vendor: "nvidia", VRAMMB: 4096, MaxVRAMPct: 100}, {Vendor: "nvidia", VRAMMB: 32768, MaxVRAMPct: 100}})
	wu, prep := gpuTask(t, cr, 1, "ANY")
	wu.ExecutionSpec.MinGPUVRAMMB = 24576
	if _, err := cr.Execute(t.Context(), wu, prep); err != nil {
		t.Fatal(err)
	}
	if got := mock.LastCreateConfig.GPUDeviceIDs; !slices.Equal(got, []string{"1"}) {
		t.Fatalf("24 GiB assignment selected %v; want device 1 (32 GiB)", got)
	}
}
