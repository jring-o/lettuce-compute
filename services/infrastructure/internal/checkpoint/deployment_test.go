package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Check the production layout, not just the repository against two temporary
// directories. Each infrastructure replica must mount the same named volume.
func TestProductionCheckpointVolume(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "compose.production.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct{ Volumes []string }
		Volumes  map[string]any
	}
	if err := yaml.Unmarshal(manifest, &compose); err != nil {
		t.Fatal(err)
	}
	for _, mount := range compose.Services["infrastructure"].Volumes {
		name, target, ok := strings.Cut(mount, ":")
		if _, declared := compose.Volumes[name]; ok && declared && target == "/app/data/checkpoints" {
			return
		}
	}
	t.Fatal("infrastructure has no shared, persistent checkpoint volume at /app/data/checkpoints")
}
