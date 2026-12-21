package runtime

import (
	"context"
	"errors"
	"testing"
)

type cleanupEngine struct {
	*MockDockerClient
	inspect func() (bool, error)
}

func (e cleanupEngine) ContainerStopped(context.Context, string) (bool, error) {
	return e.inspect()
}

func TestGPUDiscardRequiresConfirmedRetirement(t *testing.T) {
	for _, failure := range []string{"list", "remove", "inspect", "unknown state", "paused", "gone", "exited"} {
		t.Run(failure, func(t *testing.T) {
			withMockExecutor(t, notFoundForAll)
			mock := &MockDockerClient{}
			cr, _ := newTestContainerRuntime(t, mock)
			cards := []*GpuDetectionResult{{Vendor: "nvidia", DeviceID: "nvidia:GPU-test", VRAMMB: 8192, MaxVRAMPct: 100}}
			cr.SetGPUs(cards)
			nr := NewNativeRuntime(t.TempDir(), newTestLogger())
			nr.UseGPUReservations(cr.gpuPool)
			nr.setNativeGPUs(cards, "windows", "amd64")
			old := &WorkUnit{ID: "old", ExecutionSpec: ExecutionSpec{GPURequired: true, GPUType: "NVIDIA"}}
			next := &WorkUnit{ID: "new", ExecutionSpec: old.ExecutionSpec}
			ct := ContainerSummary{ID: "existing", State: "running", Labels: map[string]string{
				WorkUnitIDLabel: old.ID, DataDirLabel: cr.dataDir, gpuDeviceLabel: cards[0].DeviceID, gpuGrantLabel: "8192",
			}}
			var outage, inspected bool
			cr.dockerClient = cleanupEngine{mock, func() (bool, error) {
				inspected = true
				if failure == "inspect" && outage {
					return true, errors.New("incomplete inspection")
				}
				return !outage && failure == "inspect", nil
			}}
			mock.ContainerListFn = func(context.Context, string) ([]ContainerSummary, error) {
				if outage && failure == "list" {
					return nil, errors.New("list failed")
				}
				if !outage && failure == "gone" && inspected {
					return nil, nil
				}
				return []ContainerSummary{ct}, nil
			}
			mock.ContainerRemoveFn = func(context.Context, string) error {
				if outage || failure == "exited" || failure == "inspect" || failure == "gone" {
					return errors.New("remove failed")
				}
				return nil
			}
			if ok, err := cr.RestoreContainer(t.Context(), old, ct.ID); !ok || err != nil {
				t.Fatalf("adopt: ok=%v err=%v", ok, err)
			}
			if nr.CanRunGPU(next.ExecutionSpec, true) {
				t.Fatal("adopted container did not claim the card")
			}
			outage = true
			if failure == "unknown state" || failure == "paused" {
				ct.State = failure
			}
			cr.DiscardResumedUnit(t.Context(), old.ID)
			if failure == "inspect" && !inspected {
				t.Error("failed removal never inspected")
			}
			cr.ReconcileGPUCleanup(t.Context(), nil)
			if release, err := ReserveGPU(t.Context(), nr, next, &PrepareResult{}); err == nil {
				release()
				t.Fatal("native task reserved the adopted card before confirmed retirement")
			}
			outage = false
			if failure == "exited" {
				ct.State = "exited"
			}
			// Reconnecting must keep the claim while a different socket
			// answers, then retry against the original engine.
			reconnected, _ := newTestContainerRuntime(t, mock)
			reconnected.dataDir = cr.dataDir
			reconnected.dockerClient = cr.dockerClient
			reconnected.UseGPUReservations(cr.gpuPool)
			reconnected.engineSocket = "other"
			reconnected.ReconcileGPUCleanup(t.Context(), nil)
			if nr.CanRunGPU(next.ExecutionSpec, true) {
				t.Fatal("a different engine released the claim")
			}
			reconnected.engineSocket = cr.engineSocket
			reconnected.ReconcileGPUCleanup(t.Context(), nil)
			release, err := ReserveGPU(t.Context(), nr, next, &PrepareResult{})
			if err != nil {
				t.Fatalf("native task could not claim the retired card: %v", err)
			}
			release()
		})
	}
}
