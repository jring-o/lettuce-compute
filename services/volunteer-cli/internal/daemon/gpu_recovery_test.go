package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

func savedGPUFixture(t *testing.T) (*Daemon, *mockClient, *runtime.NativeRuntime, PersistedTask) {
	t.Helper()
	if goruntime.GOOS != "windows" && goruntime.GOOS != "linux" {
		t.Skip("requires a native CUDA host platform")
	}
	mc := &mockClient{}
	d := newTestDaemon(mc, &mockRuntime{})
	d.cfg.DataDir = t.TempDir()
	d.cfg.ResourceLimits.MaxGPUVRAMPct = 100
	d.cfg.ResourceLimits.MaxMemoryMB = 8192
	// Free disk space is simulated, so admission does not depend on the
	// machine running the test.
	d.limiter = &thresholdLimiter{availMB: 1 << 20}
	d.slotManager = NewSlotManager(2, d.logger)
	d.prefetchQueue = NewPreFetchQueue(2, d.logger)
	d.runtimeRegistry = NewRuntimeRegistry()
	nr := runtime.NewNativeRuntime(d.cfg.DataDir, d.logger)
	d.runtimeRegistry.Register(nr)
	d.wireGPUReservations(nr)
	d.detectedGPUs = []*runtime.GpuDetectionResult{
		{Vendor: "nvidia", DeviceID: "nvidia:GPU-small", VRAMMB: 4096, ComputeCapability: "7.5"},
		{Vendor: "nvidia", DeviceID: "nvidia:GPU-large", VRAMMB: 32768, ComputeCapability: "8.6"},
	}
	d.cachedHW = &lettucev1.HardwareCapabilities{}
	d.refreshGPUInventory()
	h := d.multiClient.Servers()[0]
	// The head has since published a version that fits on either card.
	d.leafCache.heads[h.Name] = &CachedHeadInfo{Leafs: []CachedLeafInfo{{
		ID: "leaf", Name: "GPU task", State: "ACTIVE",
		ExecutionSpec:        &CachedExecutionSpec{GPURequired: true, GPUType: "NVIDIA", MaxMemoryMB: 512},
		ResourceRequirements: &CachedResourceRequirements{MinGPUVRAMMB: 1024},
	}}}
	task := PersistedTask{
		WorkUnitID: "a1111111-1111-1111-1111-111111111111", WorkDir: t.TempDir(), LeafID: "leaf",
		ServerGRPCAddress: h.Config.GRPCAddress, VolunteerID: h.VolunteerID, RuntimeName: "native",
		ExecutionSpec:     runtime.ExecutionSpec{GPURequired: true, GPUType: "NVIDIA", MaxMemoryMB: 512, MinGPUVRAMMB: 24576, GPUComputeCapability: "8.6"},
		ReservedUntilUnix: time.Now().Add(time.Hour).Unix(), FetchedAt: time.Now(), StartedAt: time.Now(), DeadlineSeconds: 3600,
	}
	return d, mc, nr, task
}

func writeSavedGPU(t *testing.T, path string, task PersistedTask, omit ...string) {
	t.Helper()
	data, err := json.Marshal(PersistedState{Tasks: []PersistedTask{task}, SavedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	spec := obj["tasks"].([]any)[0].(map[string]any)["execution_spec"].(map[string]any)
	for _, key := range omit {
		delete(spec, key)
	}
	data, err = json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSavedGPURequiresPinnedFields(t *testing.T) {
	for _, state := range []string{"active", "buffered"} {
		for _, tc := range []struct {
			name    string
			omit    []string
			wantGPU string
		}{
			{"old", []string{"MinGPUVRAMMB", "GPUComputeCapability", "SharedArtifacts"}, ""},
			{"missing memory", []string{"MinGPUVRAMMB"}, ""},
			{"missing capability", []string{"GPUComputeCapability"}, ""},
			{"current", nil, "nvidia:GPU-large"},
			{"zero", nil, "nvidia:GPU-small"},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				d, mc, nr, task := savedGPUFixture(t)
				if tc.name == "zero" {
					task.ExecutionSpec.MinGPUVRAMMB = 0
					task.ExecutionSpec.GPUComputeCapability = ""
				}
				started := make(chan string, 1)
				mc.startWorkFn = func(ctx context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
					id, _ := nr.GPUGrant(req.WorkUnitId)
					started <- id
					return &lettucev1.StartWorkResponse{Ok: false}, nil
				}
				buffered := state == "buffered"
				if buffered {
					writeSavedGPU(t, bufferedTasksPath(d.cfg.DataDir), task, tc.omit...)
					d.resumePrefetchBuffer(t.Context())
					d.fillSlots(t.Context())
				} else {
					writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task, tc.omit...)
					d.resumePersistedTasks(t.Context())
				}
				if tc.wantGPU != "" || d.slotManager.ActiveCount() > 0 || len(started) != 0 {
					select {
					case got := <-started:
						<-d.slotManager.results
						if got != tc.wantGPU {
							t.Errorf("StartWork on %q, wanted %q", got, tc.wantGPU)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("no StartWork")
					}
				}
				if tc.wantGPU == "" {
					req := mc.lastAbandonReq
					if mc.abandonCalls != 1 || req.GetWorkUnitId() != task.WorkUnitID || req.GetUnrunGiveback() != buffered {
						t.Fatalf("expected one return for %s work, got %d: %v", state, mc.abandonCalls, req)
					}
				} else if mc.abandonCalls != 0 {
					t.Fatalf("returned current task %d times", mc.abandonCalls)
				}
			})
		}
	}
}

func TestLegacyGPUDetectionUsesDeviceEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"CPU", `{"execution_spec":{"GPURequired":false,"GPUType":""}}`, false},
		{"vendor", `{"execution_spec":{"GPURequired":false,"GPUType":"NVIDIA"}}`, true},
		{"device", `{"gpu_device_id":"nvidia:GPU-test","execution_spec":{}}`, true},
		{"grant", `{"gpu_grant_mb":8192,"execution_spec":{}}`, true},
		{"null floor", `{"execution_spec":{"GPURequired":true,"MinGPUVRAMMB":null,"GPUComputeCapability":""}}`, true},
		{"null capability", `{"execution_spec":{"GPURequired":true,"MinGPUVRAMMB":0,"GPUComputeCapability":null}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var task PersistedTask
			if err := json.Unmarshal([]byte(tc.body), &task); err != nil {
				t.Fatal(err)
			}
			if task.missingGPUFields != tc.want {
				t.Errorf("missing GPU requirements = %v, want %v", task.missingGPUFields, tc.want)
			}
		})
	}
}

func TestLegacyGPUWorkerSurvivesUncertainIdentity(t *testing.T) {
	d, mc, nr, task := savedGPUFixture(t)
	child := startSpinChild(t)
	task.PID = child.pid
	task.BinaryPath = filepath.Join(task.WorkDir, "another")
	task.WorkDir = filepath.Join(d.cfg.DataDir, "work", task.WorkUnitID)
	if err := os.MkdirAll(task.WorkDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task, "MinGPUVRAMMB", "GPUComputeCapability")
	writeSavedGPU(t, bufferedTasksPath(d.cfg.DataDir), task, "MinGPUVRAMMB", "GPUComputeCapability")
	original, err := LoadActiveState(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	d.resumePersistedTasks(t.Context())
	d.resumePrefetchBuffer(t.Context())
	d.gcOrphanedWorkDirs()
	d.persistActiveTasks()
	if _, err := os.Stat(task.WorkDir); err != nil {
		t.Fatalf("unconfirmed worker lost its work directory: %v", err)
	}
	if !child.advanced(500*time.Millisecond) || nr.CanRunGPU(task.ExecutionSpec, true) || mc.abandonCalls != 0 || len(d.heldWorkUnitIDs()) != 1 {
		t.Fatal("unverified worker was signalled, released, or forgotten")
	}
	// Rewriting an old spec fills in the absent fields. This must never
	// turn an outstanding cleanup into permission to run the task.
	d2, mc2, nr2, _ := savedGPUFixture(t)
	d2.cfg.DataDir = d.cfg.DataDir
	d2.resumePersistedTasks(t.Context())
	pending := d2.pendingGPURetirements()
	if len(pending) != 1 || !pending[0].RetireGPU.SavedAt.Equal(original.SavedAt) || nr2.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("a second restart lost the pending worker or changed the PID verification window")
	}
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := child.cmd.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	// Windows may keep the process object visible briefly after Wait.
	for deadline := time.Now().Add(5 * time.Second); isProcessAliveFunc(child.pid) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	d2.retryGPUCleanup(t.Context())
	d2.retryGPUCleanup(t.Context())
	if mc2.abandonCalls != 1 || !nr2.CanRunGPU(task.ExecutionSpec, true) || len(d2.heldWorkUnitIDs()) != 0 {
		t.Fatalf("confirmed exit: alive=%t, returns=%d, free=%t, held=%v", isProcessAliveFunc(child.pid), mc2.abandonCalls, nr2.CanRunGPU(task.ExecutionSpec, true), d2.heldWorkUnitIDs())
	}
	if state, err := LoadActiveState(d.cfg.DataDir); err != nil || state != nil {
		t.Fatalf("retired worker still persisted: %v, %v", state, err)
	}
}

type gpuRecoveryEngine struct {
	*tb74Engine
	fail bool
}

func (e *gpuRecoveryEngine) ContainerRemove(ctx context.Context, id string) error {
	if e.fail {
		return errors.New("engine unavailable")
	}
	return e.tb74Engine.ContainerRemove(ctx, id)
}

func (e *gpuRecoveryEngine) ContainerWait(context.Context, string) (int64, error) {
	return -1, errors.New("socket disconnected")
}

func TestLegacyGPUContainerRetiredBeforeReturn(t *testing.T) {
	d, mc, nr, task := savedGPUFixture(t)
	task.RuntimeName = "container"
	task.ContainerID = "paused"
	engine := &gpuRecoveryEngine{newTB74Engine(t, []runtime.ContainerSummary{
		{ID: task.ContainerID, State: "paused", Labels: map[string]string{runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir}},
		{ID: "unrelated", State: "running", Labels: map[string]string{runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: "another"}},
	}), true}
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task, "GPUComputeCapability")
	d.resumePersistedTasks(t.Context()) // no engine at startup
	cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, engine)
	d.wireGPUReservations(cr)
	d.runtimeRegistry.Register(cr)
	d.retryGPUCleanup(t.Context())
	if mc.abandonCalls != 0 || len(engine.unpaused) != 0 || nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("returned or woke the paused unit, or freed its GPU before confirmed removal")
	}
	engine.fail = false
	d.retryGPUCleanup(t.Context())
	d.retryGPUCleanup(t.Context())
	if len(engine.removed) != 1 || engine.removed[0] != task.ContainerID || mc.abandonCalls != 1 || !nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatalf("removed %v, returns %d", engine.removed, mc.abandonCalls)
	}
}

func TestDeniedGPUStartRetainsWorkerForCleanupOnly(t *testing.T) {
	checkGPUWorkerCleanup(t, false)
}

func TestDisconnectedGPUWaitRetainsWorkerForCleanupOnly(t *testing.T) {
	checkGPUWorkerCleanup(t, true)
}

func checkGPUWorkerCleanup(t *testing.T, accepted bool) {
	t.Helper()
	d, mc, nr, task := savedGPUFixture(t)
	mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		return &lettucev1.StartWorkResponse{Ok: accepted}, nil
	}
	engine := &gpuRecoveryEngine{newTB74Engine(t, []runtime.ContainerSummary{
		{ID: "adopted", State: "running", Labels: map[string]string{runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir}},
	}), true}
	cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, engine)
	d.wireGPUReservations(cr)
	d.runtimeRegistry.Register(cr)
	d.gpuReservations.HoldForRecovery(task.WorkUnitID, "nvidia:GPU-large")
	item := &PreFetchItem{
		Conn: d.multiClient.Servers()[0], Runtime: cr, FetchedAt: time.Now(),
		WU:   &runtime.WorkUnit{ID: task.WorkUnitID, Runtime: "container", ExecutionSpec: task.ExecutionSpec},
		Prep: &runtime.PrepareResult{OrphanContainerID: "adopted", WorkDir: task.WorkDir},
	}
	if err := d.slotManager.StartSlot(t.Context(), d.slotManager.AvailableSlotID(), item, d); err != nil {
		t.Fatal(err)
	}
	result := <-d.slotManager.results
	if result.Err == nil || errors.Is(result.Err, errStartWorkDropped) == accepted || nr.CanRunGPU(task.ExecutionSpec, true) || len(d.heldWorkUnitIDs()) != 0 {
		t.Fatalf("failed slot must retain the device without renewing the head reservation: %v", result.Err)
	}
	d.persistActiveTasks()
	if _, err := os.Stat(task.WorkDir); err != nil {
		t.Fatal("lost the live container's work directory")
	}
	d2, mc2, nr2, _ := savedGPUFixture(t)
	d2.cfg.DataDir = d.cfg.DataDir
	d2.wireGPUReservations(cr)
	d2.runtimeRegistry.Register(cr)
	d2.resumePersistedTasks(t.Context())
	if nr2.CanRunGPU(task.ExecutionSpec, true) || !nr2.CanRunGPU(runtime.ExecutionSpec{GPUType: "NVIDIA"}, true) {
		t.Fatal("restart must keep only the affected card busy")
	}
	engine.fail = false
	d2.retryGPUCleanup(t.Context())
	if !nr2.CanRunGPU(task.ExecutionSpec, true) || mc2.abandonCalls != 0 || len(engine.removed) != 1 {
		t.Fatal("failed to release the device or returned a denied reservation twice")
	}
}

func TestGPUCleanupStaysWithOriginalEngineAcrossRestarts(t *testing.T) {
	for _, mode := range []string{"legacy", "failed restore"} {
		t.Run(mode, func(t *testing.T) {
			d, mc, nr, task := savedGPUFixture(t)
			task.RuntimeName = runtime.RuntimeContainer
			task.ContainerID = "worker"
			engine := &gpuRecoveryEngine{newTB74Engine(t, []runtime.ContainerSummary{
				{ID: task.ContainerID, State: "paused", Labels: map[string]string{
					runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir,
				}},
			}), true}
			cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, engine)
			cr.SetBackend(runtime.BackendDocker)
			cr.SetEngine("docker")
			d.wireGPUReservations(cr)
			d.runtimeRegistry.Register(cr)
			if mode == "legacy" {
				writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task, "MinGPUVRAMMB")
			} else {
				// A current task with a paused container and no GPU label
				// must be retired before a new device can be chosen.
				writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			}
			d.resumePersistedTasks(t.Context())
			if mc.abandonCalls != 0 || nr.CanRunGPU(task.ExecutionSpec, true) {
				t.Fatal("lost ownership on initial failed cleanup")
			}
			if state, err := LoadActiveState(d.cfg.DataDir); err != nil || state == nil || len(state.Tasks) != 1 {
				t.Fatalf("failed cleanup missing from active state after restart: %v, %v", state, err)
			}
			d2, mc2, nr2, _ := savedGPUFixture(t)
			d2.cfg.DataDir = d.cfg.DataDir
			other := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, newTB74Engine(t, nil))
			other.SetBackend(runtime.BackendDocker)
			other.SetEngine("podman") // the Docker-compatible socket now reaches a different engine
			d2.wireGPUReservations(other)
			d2.runtimeRegistry.Register(other)
			d2.resumePersistedTasks(t.Context())
			d2.retryGPUCleanup(t.Context())
			if mc2.abandonCalls != 0 || nr2.CanRunGPU(task.ExecutionSpec, true) {
				t.Fatal("a different engine's empty list released the original worker's card")
			}
			engine.fail = false
			d2.wireGPUReservations(cr)
			d2.runtimeRegistry.Register(cr)
			d2.retryGPUCleanup(t.Context())
			if len(engine.removed) != 1 || mc2.abandonCalls != 1 || !nr2.CanRunGPU(task.ExecutionSpec, true) {
				t.Fatal("original engine did not retire the task and free the card")
			}
		})
	}
}

func TestSavedGPUContainerMustIdentifyOriginalEngine(t *testing.T) {
	for _, id := range []string{"original", ""} {
		t.Run("saved_id="+id, func(t *testing.T) {
			checkSavedGPUEngine(t, id)
		})
	}
}

func checkSavedGPUEngine(t *testing.T, id string) {
	t.Helper()
	d, mc, nr, task := savedGPUFixture(t)
	task.RuntimeName = runtime.RuntimeContainer
	task.ContainerID = id
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task, "MinGPUVRAMMB")
	other := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, newTB74Engine(t, nil))
	other.SetEngine("podman")
	d.wireGPUReservations(other)
	d.runtimeRegistry.Register(other)
	d.resumePersistedTasks(t.Context())
	if mc.abandonCalls != 0 || nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("first available engine was trusted without seeing the saved container")
	}
	engine := newTB74Engine(t, []runtime.ContainerSummary{
		{ID: "original", State: "running", Labels: map[string]string{runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir}},
	})
	original := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, engine)
	original.SetEngine("docker")
	d.wireGPUReservations(original)
	d.runtimeRegistry.Register(original)
	d.retryGPUCleanup(t.Context())
	if mc.abandonCalls != 1 || len(engine.removed) != 1 || !nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("original container could not be retired")
	}
}

func TestGPUContainerAppearsAfterSnapshot(t *testing.T) {
	d, mc, nr, task := savedGPUFixture(t)
	engine := &gpuRecoveryEngine{newTB74Engine(t, []runtime.ContainerSummary{
		{ID: "late", State: "running", Labels: map[string]string{runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir}},
	}), true}
	cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, engine)
	cr.SetBackend(runtime.BackendDocker)
	cr.SetEngine("docker")
	d.wireGPUReservations(cr)
	d.runtimeRegistry.Register(cr)
	d.refreshGPUInventory()
	// The first slot snapshot precedes the container ID callback.
	slot := d.slotManager.slots[0]
	slot.active, slot.rt, slot.conn = true, cr, d.multiClient.Servers()[0]
	slot.wu = &runtime.WorkUnit{ID: task.WorkUnitID, Runtime: runtime.RuntimeContainer, ExecutionSpec: task.ExecutionSpec}
	slot.prep = &runtime.PrepareResult{WorkDir: task.WorkDir}
	d.persistActiveTasks()
	state, err := LoadActiveState(d.cfg.DataDir)
	if err != nil || state == nil || len(state.Tasks) != 1 || state.Tasks[0].GPUEngine == nil || *state.Tasks[0].GPUEngine != cr.EngineID() {
		t.Fatal("first snapshot lost its engine")
	}
	d.slotManager = NewSlotManager(1, d.logger)
	mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		t.Error("asked to start a new worker before retiring the old one")
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	d.resumePersistedTasks(t.Context())
	if nr.CanRunGPU(task.ExecutionSpec, true) || mc.abandonCalls != 0 || len(d.pendingGPURetirements()) != 1 {
		t.Fatal("failed removal of a late container lost its claim")
	}
	engine.fail = false
	d.retryGPUCleanup(t.Context())
	if len(engine.removed) != 1 || !nr.CanRunGPU(task.ExecutionSpec, true) || mc.abandonCalls != 1 {
		t.Fatal("late container was not retired exactly once")
	}
}

func TestGPUReadoptionSurvivesCrashDuringStartWork(t *testing.T) {
	d, mc, nr, task := savedGPUFixture(t)
	task.RuntimeName = runtime.RuntimeContainer
	task.ContainerID = "owned"
	engine := &gpuRecoveryEngine{newTB74Engine(t, []runtime.ContainerSummary{
		{ID: task.ContainerID, State: "running", Labels: map[string]string{
			runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir,
			"lettuce.gpu-device": "nvidia:GPU-large", "lettuce.gpu-vram-mb": "32768",
		}},
	}), true}
	cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, engine)
	cr.SetBackend(runtime.BackendDocker)
	cr.SetEngine("docker")
	d.wireGPUReservations(cr)
	d.runtimeRegistry.Register(cr)
	d.refreshGPUInventory()
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	started, release := make(chan struct{}), make(chan struct{})
	mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		close(started)
		<-release
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	d.resumePersistedTasks(t.Context())
	select {
	case <-started:
		defer func() { close(release); <-d.slotManager.results }()
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("no adoption attempt")
	}
	if nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("first restart failed to reserve the worker's GPU")
	}
	d2, mc2, nr2, _ := savedGPUFixture(t)
	d2.cfg.DataDir = d.cfg.DataDir
	other := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, newTB74Engine(t, nil))
	other.SetEngine("podman")
	d2.wireGPUReservations(other)
	d2.runtimeRegistry.Register(other)
	d2.resumePersistedTasks(t.Context())
	pending := d2.pendingGPURetirements()
	if nr2.CanRunGPU(task.ExecutionSpec, true) || mc2.abandonCalls != 0 || len(pending) != 1 || pending[0].ContainerID != task.ContainerID {
		t.Fatal("second restart lost the adopted worker while StartWork was pending")
	}
}
