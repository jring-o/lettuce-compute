package daemon

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"path/filepath"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type restartEngine struct {
	*gpuRecoveryEngine
	waiting chan struct{}
	listErr error
}

func (e *restartEngine) ContainerList(ctx context.Context, label string) ([]runtime.ContainerSummary, error) {
	if e.listErr != nil {
		return nil, e.listErr
	}
	return e.gpuRecoveryEngine.ContainerList(ctx, label)
}

func (e *restartEngine) ContainerRemove(ctx context.Context, id string) error {
	if err := e.gpuRecoveryEngine.ContainerRemove(ctx, id); err != nil {
		return err
	}
	e.listed = nil
	return nil
}

func (e *restartEngine) ContainerWait(ctx context.Context, id string) (int64, error) {
	close(e.waiting)
	return e.tb74Engine.ContainerWait(ctx, id)
}

func (e *restartEngine) install(d *Daemon, name string) *runtime.ContainerRuntime {
	cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, e)
	cr.SetGPUPlatformForTest("linux") // both mock engines support the same cards
	cr.SetBackend(runtime.BackendDocker)
	cr.SetEngine(name)
	d.wireGPUReservations(cr)
	d.runtimeRegistry.Register(cr)
	d.refreshGPUInventory()
	return cr
}

func savedContainer(t *testing.T, state string) (*Daemon, *mockClient, *runtime.NativeRuntime, PersistedTask, *restartEngine, *runtime.ContainerRuntime) {
	t.Helper()
	d, mc, nr, task := savedGPUFixture(t)
	task.RuntimeName, task.ContainerID = runtime.RuntimeContainer, "worker"
	engine := &restartEngine{
		gpuRecoveryEngine: &gpuRecoveryEngine{tb74Engine: newTB74Engine(t, []runtime.ContainerSummary{{
			ID: task.ContainerID, State: state, Labels: map[string]string{
				runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir,
				"lettuce.gpu-device": "nvidia:GPU-large", "lettuce.gpu-vram-mb": "32768",
			},
		}})},
		waiting: make(chan struct{}),
	}
	cr := engine.install(d, "docker")
	owner := cr.EngineID()
	task.GPUEngine = &owner
	return d, mc, nr, task, engine, cr
}

func TestSkippedContainerKeepsGPUUntilRemoval(t *testing.T) {
	for _, reason := range []string{"trust withdrawn", "missing directory", "full slots", "past full slots"} {
		for _, state := range []string{"running", "paused"} {
			for _, outcome := range []string{"failed", "removed"} {
				t.Run(reason+"/"+state+"/"+outcome, func(t *testing.T) {
					d, mc, nr, task, engine, cr := savedContainer(t, state)
					engine.fail = outcome == "failed"
					var saved []PersistedTask
					switch reason {
					case "trust withdrawn":
						d.multiClient.Servers()[0].Config.TrustedRuntimes = []string{"NATIVE"}
					case "missing directory":
						task.WorkDir = filepath.Join(task.WorkDir, "missing")
					case "full slots", "past full slots":
						d.slotManager = NewSlotManager(1, d.logger)
						d.slotManager.AvailableSlotID()
						if reason == "past full slots" {
							// Exhaustion can end the loop before it even visits the GPU record.
							saved = append(saved, PersistedTask{WorkUnitID: "cpu", WorkDir: t.TempDir(),
								ServerGRPCAddress: task.ServerGRPCAddress, RuntimeName: runtime.RuntimeNative})
						}
					}
					if err := SaveActiveState(d.cfg.DataDir, append(saved, task)); err != nil {
						t.Fatal(err)
					}
					d.resumePersistedTasks(t.Context())
					d.resumePrefetchBuffer(t.Context())
					d.gcOrphanedWorkDirs()
					cr.ReapStrandedContainers(t.Context(), d.ownedWorkUnitIDs())
					d.retryGPUCleanup(t.Context())
					next := &runtime.WorkUnit{ID: "second", ExecutionSpec: task.ExecutionSpec}
					release, err := runtime.ReserveGPU(t.Context(), nr, next, &runtime.PrepareResult{})
					if release != nil {
						defer release()
					}
					if !engine.fail {
						if len(engine.listed) != 0 || err != nil || len(d.pendingGPURetirements()) != 0 {
							t.Fatalf("confirmed cleanup left a busy GPU: %v", err)
						}
						return
					}
					if err == nil {
						id, _ := nr.GPUGrant(next.ID)
						t.Fatalf("native task reserved %s with %d %s worker still present", id, len(engine.listed), state)
					}
					if len(engine.unpaused) != 0 || mc.abandonCalls != 0 || len(engine.listed) != 1 {
						t.Fatal("skipped worker was woken or returned before cleanup")
					}
					checkPendingGPU(t, d.cfg.DataDir, task, engine)
				})
			}
		}
	}
}

func checkPendingGPU(t *testing.T, dir string, task PersistedTask, engine *restartEngine) {
	t.Helper()
	for _, name := range []string{"podman", "docker"} {
		d, mc, nr, _ := savedGPUFixture(t)
		d.cfg.DataDir = dir
		if name == "podman" {
			other := &restartEngine{gpuRecoveryEngine: &gpuRecoveryEngine{tb74Engine: newTB74Engine(t, nil)}}
			other.install(d, name)
		} else {
			engine.install(d, name)
		}
		d.resumePersistedTasks(t.Context())
		d.retryGPUCleanup(t.Context())
		if len(d.pendingGPURetirements()) != 1 || nr.CanRunGPU(task.ExecutionSpec, true) || mc.abandonCalls != 0 {
			t.Fatalf("lost unresolved GPU worker on %s restart", name)
		}
		if !nr.CanRunGPU(runtime.ExecutionSpec{GPUType: "NVIDIA"}, true) {
			t.Fatal("cleanup held the unrelated free GPU")
		}
		if name == "docker" {
			engine.fail = false
			d.retryGPUCleanup(t.Context())
			d.retryGPUCleanup(t.Context())
			if !nr.CanRunGPU(task.ExecutionSpec, true) || len(engine.removed) != 1 || len(d.pendingGPURetirements()) != 0 {
				t.Fatal("original engine did not release the device after cleanup")
			}
			if state, err := LoadActiveState(dir); err != nil || state != nil {
				t.Fatalf("retired worker remains on disk: %v, %v", state, err)
			}
		}
	}
}

func TestEarlierRestartCannotClaimSavedContainerGPU(t *testing.T) {
	d, mc, _, task, engine, _ := savedContainer(t, "running")
	engine.fail = true
	native := task
	native.RuntimeName, native.ContainerID, native.GPUEngine = runtime.RuntimeNative, "", nil
	native.WorkUnitID, native.WorkDir = "earlier", t.TempDir()
	task.WorkDir = filepath.Join(task.WorkDir, "missing")
	if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{native, task}); err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	mc.startWorkFn = func(_ context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		started <- req.WorkUnitId
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	d.resumePersistedTasks(t.Context())
	d.slotManager.StopAll()
	select {
	case id := <-started:
		t.Fatalf("started %s before resolving the existing GPU worker", id)
	default:
	}
}

func TestSkippedContainerWithUnknownGPUProtectsAllCards(t *testing.T) {
	d, _, nr, task, engine, _ := savedContainer(t, "paused")
	delete(engine.listed[0].Labels, "lettuce.gpu-device")
	engine.fail = true
	task.WorkDir = filepath.Join(task.WorkDir, "missing")
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	d.resumePersistedTasks(t.Context())
	anyGPU := runtime.ExecutionSpec{GPUType: "NVIDIA"}
	if nr.CanRunGPU(anyGPU, true) || len(d.pendingGPURetirements()) != 1 {
		t.Fatal("unidentified GPU worker must block both cards")
	}
	engine.fail = false
	d.retryGPUCleanup(t.Context())
	if !nr.CanRunGPU(anyGPU, true) || len(engine.removed) != 1 {
		t.Fatal("confirmed cleanup did not release the hold")
	}
}

func TestGPURecoveryWhenListingFails(t *testing.T) {
	for _, scenario := range []string{"known", "unknown", "stopped"} {
		t.Run(scenario, func(t *testing.T) {
			d, _, nr, task, engine, _ := savedContainer(t, "running")
			engine.listErr = errors.New("engine unavailable")
			if scenario == "known" {
				task.GPUDeviceID = "nvidia:GPU-large"
			}
			if scenario == "stopped" {
				task.GPUContainerStopped = true
				engine.listed = nil
			}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			d.resumePersistedTasks(t.Context())
			d.retryGPUCleanup(t.Context())
			large := nr.CanRunGPU(task.ExecutionSpec, true)
			small := nr.CanRunGPU(runtime.ExecutionSpec{GPUComputeCapability: "7.5"}, true)
			if large != (scenario == "stopped") || small != (scenario != "unknown") {
				t.Fatalf("wrong recovery hold: free large=%t, small=%t", large, small)
			}
			if scenario == "stopped" {
				if len(d.pendingGPURetirements()) != 0 {
					t.Fatal("confirmed stop became a pending cleanup")
				}
			} else {
				checkPending := d.pendingGPURetirements()
				if len(checkPending) != 1 || checkPending[0].GPUDeviceID != task.GPUDeviceID {
					t.Fatalf("lost device on list error: %v", checkPending)
				}
			}
		})
	}
}

func TestGPURecoveryRefreshesDeviceAfterListError(t *testing.T) {
	d, _, nr, task, engine, _ := savedContainer(t, "running")
	task.ContainerID, task.GPUDeviceID = "older", "nvidia:GPU-small"
	task.ExecutionSpec.MinGPUVRAMMB, task.ExecutionSpec.GPUComputeCapability = 1024, ""
	engine.listErr = errors.New("engine unavailable")
	engine.fail = true
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	d.resumePersistedTasks(t.Context())
	engine.listErr = nil
	d.retryGPUCleanup(t.Context())
	saved, err := LoadActiveState(d.cfg.DataDir)
	if err != nil || saved == nil || len(saved.Tasks) != 1 || saved.Tasks[0].GPUDeviceID != "nvidia:GPU-large" ||
		nr.CanRunGPU(runtime.ExecutionSpec{MinGPUVRAMMB: 24576}, true) || !nr.CanRunGPU(runtime.ExecutionSpec{GPUComputeCapability: "7.5"}, true) {
		t.Fatal("reconnected engine still protects the stale card instead of the replacement")
	}
}

func TestGPURecoveryReconcilesEveryOwnedWorker(t *testing.T) {
	for _, scenario := range []string{"skipped", "mismatched", "twins", "shared files"} {
		t.Run(scenario, func(t *testing.T) {
			d, mc, nr, task, engine, _ := savedContainer(t, "running")
			task.ExecutionSpec.MinGPUVRAMMB, task.ExecutionSpec.GPUComputeCapability = 1024, ""
			task.ContainerID, task.GPUDeviceID = "older", "nvidia:GPU-small"
			switch scenario {
			case "skipped":
				d.multiClient.Servers()[0].Config.TrustedRuntimes = []string{"NATIVE"}
			case "twins":
				engine.listed = append(engine.listed, runtime.ContainerSummary{
					ID: task.ContainerID, State: "paused", Labels: map[string]string{
						runtime.WorkUnitIDLabel: task.WorkUnitID, runtime.DataDirLabel: d.cfg.DataDir,
						"lettuce.gpu-device": task.GPUDeviceID, "lettuce.gpu-vram-mb": "4096",
					},
				})
			case "shared files":
				task.ExecutionSpec.SharedArtifacts = []runtime.SharedArtifact{{Name: "mesh"}}
			}
			engine.fail = true
			mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				return &lettucev1.StartWorkResponse{Ok: false}, nil
			}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			d.resumePersistedTasks(t.Context())
			d.slotManager.StopAll()
			d.retryGPUCleanup(t.Context())
			if nr.CanRunGPU(runtime.ExecutionSpec{MinGPUVRAMMB: 24576}, true) || len(d.pendingGPURetirements()) != 1 || len(engine.unpaused) != 0 {
				t.Fatal("replacement worker was ignored during GPU recovery")
			}
			small := nr.CanRunGPU(runtime.ExecutionSpec{GPUComputeCapability: "7.5"}, true)
			if small != (scenario != "twins") {
				t.Fatalf("wrong hold on the previous card: free=%t", small)
			}
			engine.fail = false
			count := len(engine.listed)
			d.retryGPUCleanup(t.Context())
			if len(engine.removed) != count || !nr.CanRunGPU(runtime.ExecutionSpec{MinGPUVRAMMB: 24576}, true) {
				t.Fatal("cleanup did not retire every worker")
			}
		})
	}
}

// Capture the crash window after a slot starts and before the coordinator
// takes its normal snapshot. The replacement may choose a different card.
type onGPUResume struct {
	slog.Handler
	check func()
}

func (h onGPUResume) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "resumed persisted task" {
		h.check()
	}
	return nil
}

func TestGPUReplacementSnapshotBeforeStart(t *testing.T) {
	d, mc, _, task, engine, _ := savedContainer(t, "running")
	task.ExecutionSpec.MinGPUVRAMMB, task.ExecutionSpec.GPUComputeCapability = 1024, ""
	task.GPUDeviceID = "nvidia:GPU-large"
	engine.listed = nil // the first worker stopped after the most recent snapshot
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	release := make(chan struct{})
	mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		<-release
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	checked := false
	d.logger = slog.New(onGPUResume{slog.NewTextHandler(nil, nil), func() {
		checked = true
		state, err := LoadActiveState(d.cfg.DataDir)
		if err != nil || state == nil || len(state.Tasks) != 1 {
			t.Errorf("no pre-launch snapshot: %v", err)
			return
		}
		saved := state.Tasks[0]
		if saved.GPUDeviceID != "nvidia:GPU-small" || saved.ContainerID != "" || saved.GPUContainerStopped || saved.GPUEngine == nil || *saved.GPUEngine != *task.GPUEngine {
			t.Errorf("stale pre-launch record: GPU=%q container=%q", saved.GPUDeviceID, saved.ContainerID)
		}
	}})
	d.resumePersistedTasks(t.Context())
	close(release)
	d.slotManager.StopAll()
	if !checked {
		t.Fatal("replacement did not start")
	}
}

func TestGPUShutdownWhileStartDenied(t *testing.T) {
	for _, outcome := range []string{"removed", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			d, mc, nr, task, engine, _ := savedContainer(t, "running")
			engine.fail = outcome == "failed"
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			release := make(chan struct{})
			mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				<-release
				return nil, status.Error(codes.PermissionDenied, "start denied")
			}
			d.resumePersistedTasks(t.Context())
			d.slotManager.SetShuttingDown()
			close(release)
			select {
			case result := <-d.slotManager.results:
				if result.Err != errStartWorkDropped || len(d.slotManager.GetPreservedTasks()) != 0 {
					t.Fatal("a rejected start became resumable on shutdown")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no rejected start")
			}
			pending := d.pendingGPURetirements()
			if nr.CanRunGPU(task.ExecutionSpec, true) == engine.fail || len(pending) > 0 != engine.fail {
				t.Fatal("incorrect device hold for rejected start")
			}
			if engine.fail && !pending[0].RetireGPU.Dropped {
				t.Fatal("rejected task was retained for more than cleanup")
			}
		})
	}
}

func TestCleanGPUShutdownProofExpiresBeforeRelaunch(t *testing.T) {
	d, mc, _, task, engine, _ := savedContainer(t, "running")
	containers := engine.listed
	engine.listed = nil
	task.GPUContainerStopped = true
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	release := make(chan struct{})
	defer func() { close(release); d.slotManager.StopAll() }()
	mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		<-release
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	// The first startup switches engines, then crashes after launching a
	// replacement but before the slot saves a new container ID.
	replacement := engine.install(d, "podman")
	d.resumePersistedTasks(t.Context())
	saved, err := LoadActiveState(d.cfg.DataDir)
	if err != nil || saved == nil || len(saved.Tasks) != 1 {
		t.Fatalf("missing startup snapshot: %v", err)
	}
	got := saved.Tasks[0]
	if got.GPUContainerStopped || got.ContainerID != "" || got.GPUEngine == nil || *got.GPUEngine != replacement.EngineID() || got.GPUDeviceID != "nvidia:GPU-large" {
		t.Fatal("the previous worker's shutdown proof could survive the next launch")
	}
	engine.listed = containers
	d2, _, nr, _ := savedGPUFixture(t)
	d2.cfg.DataDir = d.cfg.DataDir
	other := &restartEngine{gpuRecoveryEngine: &gpuRecoveryEngine{tb74Engine: newTB74Engine(t, nil)}}
	other.install(d2, "docker")
	d2.resumePersistedTasks(t.Context())
	if nr.CanRunGPU(task.ExecutionSpec, true) || len(d2.pendingGPURetirements()) != 1 {
		t.Fatal("an empty list on the old engine released the replacement's card")
	}
	engine.install(d2, "podman")
	d2.retryGPUCleanup(t.Context())
	if len(engine.removed) != 1 || !nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("replacement engine did not retire the new worker")
	}
}

func TestGPUReplacementRequiresDurableReservation(t *testing.T) {
	d, _, nr, task, _, cr := savedContainer(t, "running")
	other := task
	other.WorkUnitID = "unrelated"
	if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{other}); err != nil {
		t.Fatal(err)
	}
	task.RscFpopsEst = math.NaN() // the new snapshot cannot be encoded
	state := &PersistedState{Tasks: []PersistedTask{task, other}}
	item := &PreFetchItem{
		WU:      &runtime.WorkUnit{ID: task.WorkUnitID, ExecutionSpec: task.ExecutionSpec},
		Runtime: cr, Conn: d.multiClient.Servers()[0], Prep: &runtime.PrepareResult{WorkDir: task.WorkDir},
	}
	err := d.slotManager.startSlot(t.Context(), d.slotManager.AvailableSlotID(), item, d, func() error {
		return d.bindGPUReplacement(state, 0, cr)
	})
	if err == nil || d.slotManager.ActiveCount() != 0 || !nr.CanRunGPU(task.ExecutionSpec, true) {
		t.Fatal("failed snapshot must prevent launch and release the new reservation")
	}
	saved, err := LoadActiveState(d.cfg.DataDir)
	if err != nil || saved == nil || len(saved.Tasks) != 1 || saved.Tasks[0].WorkUnitID != other.WorkUnitID {
		t.Fatalf("failed snapshot lost an unrelated worker: %v", err)
	}
}

func TestGPUShutdownAfterReadoption(t *testing.T) {
	for _, outcome := range []string{"removed", "removed then switched engine", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			d, mc, _, task, engine, _ := savedContainer(t, "running")
			engine.fail = outcome == "failed"
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				return &lettucev1.StartWorkResponse{Ok: true}, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d.resumePersistedTasks(ctx)
			select {
			case <-engine.waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("did not reach adopted container")
			}
			d.slotManager.SetShuttingDown()
			cancel()
			d.slotManager.StopAll()
			<-d.slotManager.results
			saved := d.withGPURetirements(d.slotManager.GetPreservedTasks())
			if len(saved) != 1 || (len(engine.listed) != 0) != engine.fail {
				t.Fatalf("unexpected shutdown: saved=%d workers=%d", len(saved), len(engine.listed))
			}
			if err := SaveActiveState(d.cfg.DataDir, saved); err != nil {
				t.Fatal(err)
			}
			if engine.fail {
				checkPendingGPU(t, d.cfg.DataDir, task, engine)
				return
			}
			d2, mc2, nr2, _ := savedGPUFixture(t)
			d2.cfg.DataDir = d.cfg.DataDir
			name := "docker"
			if outcome == "removed then switched engine" {
				name = "podman"
			}
			engine.install(d2, name)
			mc2.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				return &lettucev1.StartWorkResponse{Ok: false}, nil
			}
			d2.resumePersistedTasks(t.Context())
			d2.retryGPUCleanup(t.Context())
			if len(d2.pendingGPURetirements()) != 0 {
				t.Fatalf("confirmed removal left a pending worker on %s; any GPU free=%t", name, nr2.CanRunGPU(runtime.ExecutionSpec{GPUType: "NVIDIA"}, true))
			}
			select {
			case result := <-d2.slotManager.results:
				if result.Err != errStartWorkDropped || !nr2.CanRunGPU(task.ExecutionSpec, true) {
					t.Fatalf("want fresh start attempt and free GPUs, got %v", result.Err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no fresh start after successful cleanup")
			}
		})
	}
}
