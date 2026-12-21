package daemon

import (
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMissingArtifactSpaceIncludesColdFilesWithCachedImage(t *testing.T) {
	d := newTestDaemon(&mockClient{}, &mockRuntime{canHandle: true})
	d.cfg.DataDir = t.TempDir()
	d.cfg.ResourceLimits.MaxDiskGB = 24
	d.limiter = &thresholdLimiter{availMB: 12 * 1024}
	d.imgCached = map[string]bool{"img": true}
	d.imgCacheChecked = time.Now()
	leaf := CachedLeafInfo{ID: "l", ExecutionSpec: &CachedExecutionSpec{Image: "img", MaxDiskMB: 4096, SharedArtifacts: []runtime.SharedArtifact{{Name: "weights.gguf", URL: "https://example.org/weights", SHA256: strings.Repeat("a", 64), SizeBytes: 20 << 30}}}, ResourceRequirements: &CachedResourceRequirements{MinDiskMB: 22528}}
	if ok, _ := d.leafDiskGate(leaf); ok {
		t.Error("admitted 20 GiB file with only 12 GiB free")
	}
	leaf.ResourceRequirements.MinDiskMB = 22000
	leaf.ExecutionSpec.SharedArtifacts[0].SizeBytes = 16213550694
	if ok, _ := d.leafDiskGate(leaf); ok {
		t.Error("admitted 15.1 GiB file with only 12 GiB free")
	}
	d.cfg.ResourceLimits.MaxDiskGB = 10
	d.imgCached["img"] = false
	leaf.ResourceRequirements.MinDiskMB = 1024
	leaf.ExecutionSpec.SharedArtifacts[0].SizeBytes = 20 << 30
	if ok, _ := d.leafDiskGate(leaf); ok {
		t.Error("admitted 20 GiB file against 10 GiB user budget")
	}
}
func TestDiskUsageCountsHardlinkedFilesOnce(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "weights")
	if err := os.WriteFile(src, make([]byte, 8<<20), 0600); err != nil {
		t.Fatal(err)
	}
	for _, child := range []string{"a", "b"} {
		if err := os.Link(src, filepath.Join(dir, child)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := DirSizeMB(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != 8 {
		t.Errorf("one 8 MiB file counted as %d MiB", got)
	}
}

type budgetProbe struct {
	*mockRuntime
	check runtime.ArtifactBudget
}

func (r *budgetProbe) SetArtifactBudget(check runtime.ArtifactBudget) { r.check = check }

func TestArtifactBudgetRemeasuresPinnedAssignment(t *testing.T) {
	dir := t.TempDir()
	probe := &budgetProbe{mockRuntime: &mockRuntime{}}
	limit := 1
	WireArtifactBudget(probe, NewRuntimeRegistry(), &thresholdLimiter{availMB: 8192}, dir, func() int { return limit })
	if err := probe.check(1000<<20, 24, ""); err != nil {
		t.Fatalf("exact fit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "completed"), []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := probe.check(1000<<20, 24, ""); err == nil {
		t.Fatal("ignored previous download")
	}
	limit = 2
	if err := probe.check(1000<<20, 24, ""); err != nil {
		t.Fatalf("new allowance: %v", err)
	}
}
