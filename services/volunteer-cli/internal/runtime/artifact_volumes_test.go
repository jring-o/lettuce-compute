package runtime

import (
	"context"
	"testing"
)

func TestOnlyBoundArtifactFilesExemptFromVolumeLimit(t *testing.T) {
	mock := &MockDockerClient{ImageDeclaredVolumesFn: func(context.Context, string) ([]string, error) {
		return []string{"/artifacts", "/artifacts/weights.bin", "/artifacts/scratch", "/scratch"}, nil
	}}
	cr, _ := newTestContainerRuntime(t, mock)
	cfg := &ContainerConfig{Binds: []string{"/cache/a:/artifacts/weights.bin:ro"}}
	cr.neutralizeImageVolumes(t.Context(), cfg, 128)
	for _, name := range []string{"/artifacts", "/artifacts/scratch", "/scratch"} {
		if cfg.TmpfsMounts[name] == "" {
			t.Errorf("%s is not a bound file and needs a bounded mount", name)
		}
	}
	if cfg.TmpfsMounts["/artifacts/weights.bin"] != "" {
		t.Error("bound file hidden by tmpfs")
	}
}
