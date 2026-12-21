package daemon

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

func TestSharedArtifactDiskGateCountsExistingBytesOnce(t *testing.T) {
	for _, tc := range []struct {
		name               string
		size, have, needMB int64
	}{
		{"partial", 990 << 20, 5 << 20, 1022},
		{"warm", 8 << 20, 8 << 20, 1020},
		{"fractional prefix exact fit", 992 << 20, (5 << 20) + 1, 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDaemon(&mockClient{}, &mockRuntime{canHandle: true})
			d.cfg.DataDir = t.TempDir()
			d.cfg.ResourceLimits.MaxDiskGB = 1
			d.limiter = &thresholdLimiter{availMB: 8192}
			b := make([]byte, tc.have)
			a := runtime.SharedArtifact{Name: "mesh", URL: "https://example.org/mesh", SHA256: fmt.Sprintf("%x", sha256.Sum256(b)), SizeBytes: tc.size}
			spec := &CachedExecutionSpec{MaxDiskMB: 32, SharedArtifacts: []runtime.SharedArtifact{a}}
			leaf := CachedLeafInfo{ID: "l", ExecutionSpec: spec, ResourceRequirements: &CachedResourceRequirements{MinDiskMB: tc.needMB}}
			if ok, reason := d.leafDiskGate(leaf); !ok {
				t.Fatal(reason)
			}
			dir := runtime.SharedArtifactCacheDir(d.cfg.DataDir)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, a.SHA256)
			var wantCached int64
			if tc.have == tc.size {
				wantCached = tc.have
			} else {
				path += ".part"
			}
			if err := os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			d.diskUsageChecked = time.Time{}
			cached, missing := runtime.SharedArtifactSpace(d.cfg.DataDir, spec.SharedArtifacts)
			if cached != wantCached || missing != tc.size-tc.have {
				t.Fatalf("cached=%d missing=%d", cached, missing)
			}
			probe := &budgetProbe{mockRuntime: &mockRuntime{}}
			WireArtifactBudget(probe, NewRuntimeRegistry(), d.limiter, d.cfg.DataDir, func() int { return 1 })
			if err := probe.check(missing, 32, ""); err != nil {
				t.Errorf("transfer gate: %v", err)
			}
			if got := d.LeafDiskGateStatus(leaf); got.Blocked || got.RaiseToGB != 1 {
				t.Errorf("fetch gate: %+v", got)
			}
			if tc.size == 992<<20 {
				// One unrelated byte turns the exact fit into a refusal at both gates.
				if err := os.WriteFile(filepath.Join(d.cfg.DataDir, "prior-input"), []byte{1}, 0600); err != nil {
					t.Fatal(err)
				}
				d.diskUsageChecked = time.Time{}
				if err := probe.check(missing, 32, ""); err == nil {
					t.Fatal("transfer gate accepted one byte over budget")
				}
				if got := d.LeafDiskGateStatus(leaf); !got.Blocked || got.RaiseToGB != 2 {
					t.Errorf("fetch gate one byte over budget: %+v", got)
				}
			}
			// With a warm image, the known workspace and missing files are
			// the only remaining costs in the combined estimate.
			got, store := LocalDiskNeedMB(d.cfg.DataDir, tc.needMB, true, true, spec.SharedArtifacts, spec.MaxDiskMB, 1024)
			if want := ((missing + (1 << 20) - 1) >> 20) + 32 + DiskFloorMB; got != want || store != 0 {
				t.Errorf("cached image needs %d MiB plus %d MiB in store, want %d and 0", got, store, want)
			}
		})
	}
}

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
