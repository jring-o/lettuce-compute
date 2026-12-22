package daemon

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

func TestResumeNativeArtifactLink(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%v", stale), func(t *testing.T) {
			child := startSpinChild(t)
			if err := NewNativeProcessHandle(child.pid).Suspend(); err != nil {
				t.Skipf("cannot suspend test child: %v", err)
			}
			if !child.frozen(150 * time.Millisecond) {
				t.Fatal("test child did not stop")
			}
			d, ctx, cancel := daemonForOrphan(t, child)
			defer cancel()
			state, err := LoadActiveState(d.cfg.DataDir)
			if err != nil {
				t.Fatal(err)
			}
			task := &state.Tasks[0]
			task.BinaryPath = child.cmd.Path
			task.WorkDir = filepath.Dir(child.spinFile)
			if !ownsPersistedProcess(*task, state.SavedAt) {
				t.Fatal("fixture failed to verify its own child")
			}
			contents := []byte("correct")
			digest := fmt.Sprintf("%x", sha256.Sum256(contents))
			task.ExecutionSpec.SharedArtifacts = []runtime.SharedArtifact{{Name: "mesh", URL: "https://example.org/mesh", SHA256: digest, SizeBytes: int64(len(contents))}}
			cache := runtime.SharedArtifactCacheDir(d.cfg.DataDir)
			dir := filepath.Join(task.WorkDir, "artifacts")
			for _, path := range []string{dir, cache} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			source := filepath.Join(cache, digest)
			if err := os.WriteFile(source, contents, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "mesh")
			if stale {
				err = os.WriteFile(path, []byte("changed"), 0600)
			} else {
				err = os.Link(source, path)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := SaveActiveState(d.cfg.DataDir, state.Tasks); err != nil {
				t.Fatal(err)
			}
			d.resumePersistedTasks(ctx)
			if stale {
				if child.advanced(250 * time.Millisecond) {
					t.Error("resumed native task with stale file")
				}
			} else if !child.advanced(2 * time.Second) {
				t.Fatal("intact link should allow native resume")
			}
		})
	}
}

func TestStaleArtifactLinkDoesNotKillReusedPID(t *testing.T) {
	child := startSpinChild(t)
	d, ctx, cancel := daemonForOrphan(t, child)
	defer cancel()
	state, err := LoadActiveState(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	task := &state.Tasks[0]
	task.BinaryPath = filepath.Join(task.WorkDir, "other")
	if err := os.WriteFile(task.BinaryPath, []byte("different executable"), 0600); err != nil {
		t.Fatal(err)
	}
	task.ExecutionSpec.SharedArtifacts = []runtime.SharedArtifact{{Name: "missing"}}
	if err := SaveActiveState(d.cfg.DataDir, state.Tasks); err != nil {
		t.Fatal(err)
	}
	d.resumePersistedTasks(ctx)
	if !child.advanced(250 * time.Millisecond) {
		t.Fatal("terminated an unrelated process with a reused PID")
	}
	if d.slotManager.ActiveCount() != 0 {
		t.Fatal("started job despite uncertain process identity")
	}
}

// ownsPersistedProcess reports whether the saved record identifies the
// process now holding its PID as the saved worker.
func ownsPersistedProcess(pt PersistedTask, savedAt time.Time) bool {
	return identifySavedWorker(pt, savedAt) == workerVerified
}
