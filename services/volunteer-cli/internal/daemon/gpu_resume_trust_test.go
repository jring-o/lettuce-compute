package daemon

import (
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"testing"
	"time"
)

func TestResumeAppliesCurrentHeadTrust(t *testing.T) {
	for _, kind := range []string{"native", "container", ""} {
		t.Run("restored-"+kind, func(t *testing.T) {
			name := kind
			if name == "" {
				name = "native"
			}
			rt := &mockRuntime{canHandle: true, name: name}
			d := newTestDaemon(&mockClient{}, rt)
			d.cfg.DataDir = t.TempDir()
			d.slotManager = NewSlotManager(2, d.logger)
			d.prefetchQueue = NewPreFetchQueue(2, d.logger)
			head := d.multiClient.Servers()[0]
			head.Config.TrustedRuntimes = []string{}
			task := PersistedTask{WorkUnitID: "3bc67a49-e610-43de-a4a3-a47af0c79d00", LeafID: "leaf", RuntimeName: kind,
				WorkDir: t.TempDir(), ServerGRPCAddress: head.Config.GRPCAddress, VolunteerID: head.VolunteerID,
				StartedAt: time.Now(), FetchedAt: time.Now(), ExecutionSpec: runtime.ExecutionSpec{GPURequired: true}}
			if err := SaveBufferState(d.cfg.DataDir, []PersistedTask{task}); err != nil {
				t.Fatal(err)
			}
			d.resumePrefetchBuffer(t.Context())
			if d.prefetchQueue.Len() != 0 {
				t.Error("restored a buffered task from a head after trust was withdrawn")
			}
			task.WorkDir = t.TempDir()
			if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{task}); err != nil {
				t.Fatal(err)
			}
			d.resumePersistedTasks(t.Context())
			if d.slotManager.ActiveCount() > 0 || rt.getExecuteCalls() > 0 {
				t.Error("started a checkpointed task after trust was withdrawn")
			}
		})
	}
}

func TestResumeLegacyNativeRequiresTrustAndWasmDoesNot(t *testing.T) {
	d := newTestDaemon(&mockClient{}, &mockRuntime{canHandle: true, name: "native"})
	d.cfg.DataDir = t.TempDir()
	d.prefetchQueue = NewPreFetchQueue(2, d.logger)
	d.runtimeRegistry.Register(&mockRuntime{canHandle: true, name: "wasm"})
	head := d.multiClient.Servers()[0]
	for _, kind := range []string{"", "WASM"} {
		if kind == "WASM" {
			head.Config.TrustedRuntimes = nil
		}
		task := PersistedTask{WorkUnitID: "3bc67a49-e610-43de-a4a3-a47af0c79d01", LeafID: "leaf", RuntimeName: kind,
			WorkDir: t.TempDir(), ServerGRPCAddress: head.Config.GRPCAddress, VolunteerID: head.VolunteerID, FetchedAt: time.Now()}
		if err := SaveBufferState(d.cfg.DataDir, []PersistedTask{task}); err != nil {
			t.Fatal(err)
		}
		d.resumePrefetchBuffer(t.Context())
		item := d.prefetchQueue.Pop()
		if item == nil || item.WU.Runtime != persistedRuntime(kind) {
			t.Fatalf("failed to resume trusted runtime %q", kind)
		}
	}
}
