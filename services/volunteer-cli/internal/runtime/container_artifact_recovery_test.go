package runtime

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func recoveryArtifacts() []SharedArtifact {
	return []SharedArtifact{{Name: "weights", URL: "https://example.org/model", SHA256: strings.Repeat("a", 64), SizeBytes: 5 << 30}}
}

func TestContainerArtifactRecoveryUsesExecutionDeadline(t *testing.T) {
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	wu, prep := gpuTask(t, cr, 1, "ANY")
	wu.DeadlineSeconds = 5
	wu.ExecutionSpec.SharedArtifacts = recoveryArtifacts()
	var budget time.Duration
	cr.httpClient = &http.Client{Transport: artifactTestTransport(func(r *http.Request) (*http.Response, error) {
		if end, ok := r.Context().Deadline(); ok {
			budget = time.Until(end)
		}
		return nil, errors.New("fixture stops before transfer")
	})}
	if _, err := cr.Execute(t.Context(), wu, prep); err == nil {
		t.Fatal("unexpected success")
	}
	if budget <= 0 || budget > 5*time.Second {
		t.Fatalf("download allowed %v for a 5s task", budget)
	}
}

func TestContainerArtifactResumeRetiresOldMountBeforeGPUReservation(t *testing.T) {
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.SetGPUs([]*GpuDetectionResult{{Vendor: "nvidia", VRAMMB: 8192, MaxVRAMPct: 50}})
	wu := &WorkUnit{ID: "work", ExecutionSpec: ExecutionSpec{GPURequired: true, GPUType: "nvidia", SharedArtifacts: recoveryArtifacts()}}
	var removed string
	mock.ContainerListFn = func(context.Context, string) ([]ContainerSummary, error) {
		return []ContainerSummary{
			{ID: "old", State: "paused", Labels: map[string]string{WorkUnitIDLabel: wu.ID, DataDirLabel: cr.dataDir, gpuDeviceLabel: "nvidia:0"}},
			{ID: "other", State: "paused", Labels: map[string]string{WorkUnitIDLabel: wu.ID, DataDirLabel: "another"}},
		}, nil
	}
	mock.ContainerUnpauseFn = func(context.Context, string) error { t.Error("woke stale bind mount"); return nil }
	mock.ContainerRemoveFn = func(_ context.Context, id string) error { removed = id; return nil }
	if cr.ResumeContainer(t.Context(), wu, "old") {
		t.Error("adopted an unverifiable mount")
	}
	if removed != "old" || !cr.CanPassGPU("nvidia", true) {
		t.Errorf("retired %q, free GPU=%t", removed, cr.CanPassGPU("nvidia", true))
	}
}

func TestContainerArtifactRecoveryDoesNotRunAlongsideOldWriter(t *testing.T) {
	mock := &MockDockerClient{}
	cr, _ := newTestContainerRuntime(t, mock)
	wu := &WorkUnit{ID: "work", ExecutionSpec: ExecutionSpec{SharedArtifacts: recoveryArtifacts()}}
	mock.ContainerListFn = func(context.Context, string) ([]ContainerSummary, error) {
		return []ContainerSummary{{ID: "busy", State: "running", Labels: map[string]string{WorkUnitIDLabel: wu.ID, DataDirLabel: cr.dataDir}}}, nil
	}
	mock.ContainerRemoveFn = func(context.Context, string) error { return errors.New("device unavailable") }
	if adopted, err := cr.RestoreContainer(t.Context(), wu, "busy"); err == nil || adopted {
		t.Fatalf("adopted=%v err=%v, restart must be blocked", adopted, err)
	}
}
