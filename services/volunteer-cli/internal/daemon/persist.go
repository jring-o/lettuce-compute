package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// PersistedTask captures all state needed to resume a work unit across daemon restarts.
type PersistedTask struct {
	WorkUnitID              string            `json:"work_unit_id"`
	LeafID                  string            `json:"leaf_id"`
	ServerGRPCAddress       string            `json:"server_grpc_address"`
	ServerName              string            `json:"server_name"`
	VolunteerID             string            `json:"volunteer_id"`
	RuntimeName             string            `json:"runtime"`
	WorkDir                 string            `json:"work_dir"`
	BinaryPath              string            `json:"binary_path,omitempty"`
	InputPath               string            `json:"input_path,omitempty"`
	CodeArtifactURL         string            `json:"code_artifact_url,omitempty"`
	ParametersJSON          string            `json:"parameters_json,omitempty"`
	DeadlineSeconds         int32             `json:"deadline_seconds"`
	EnvVars                 map[string]string `json:"env_vars,omitempty"`
	ExecutionSpec           runtime.ExecutionSpec `json:"execution_spec"`
	CheckpointSequence      int32             `json:"checkpoint_sequence"`
	CheckpointIntervalSecs  int32             `json:"checkpoint_interval_seconds"`
	RscFpopsEst             float64           `json:"rsc_fpops_est,omitempty"`
	VizBundlePath           string            `json:"viz_bundle_path,omitempty"`
	StartedAt               time.Time         `json:"started_at"`
	// ElapsedAccruedSeconds and PausedAccruedSeconds are the run/paused time the task
	// had accumulated under previous daemon sessions, persisted so displayed elapsed/
	// CPU time does not count the wall-clock gap while the daemon was stopped. Both are
	// additive (a file written by an older client simply omits them → treated as 0).
	ElapsedAccruedSeconds int64 `json:"elapsed_accrued_seconds,omitempty"`
	PausedAccruedSeconds  int64 `json:"paused_accrued_seconds,omitempty"`
	PID                   int   `json:"pid,omitempty"` // OS PID for resuming suspended orphans
	// PIDStart is the start time the OS reported for PID when it was
	// recorded (processStartToken). A process that has taken the PID since
	// reports a different one, so it is never mistaken for the worker.
	PIDStart string `json:"pid_start,omitempty"`
	// A frozen process already owns a device and retains its original
	// allowance. Both must still fit before it can be woken.
	GPUDeviceID string `json:"gpu_device_id,omitempty"`
	GPUGrantMB  int64  `json:"gpu_grant_mb,omitempty"`
	// A worker awaiting confirmed retirement must never be resumed, even
	// after re-saving its spec writes zero values for previously absent
	// fields. Keep the original timestamp for the PID ownership check.
	GPUEngine        *runtime.ContainerEngineID `json:"gpu_engine,omitempty"`
	RetireGPU        *gpuRetirement            `json:"retire_gpu,omitempty"`
	missingGPUFields bool
	// A clean shutdown confirmed removal. Consume this before starting
	// another worker, which may use a different engine.
	GPUContainerStopped bool `json:"gpu_container_stopped,omitempty"`
	// ContainerID is the engine id of a container unit's container, recorded so
	// the next launch can unpause and adopt it (a container has no PID to
	// resume by). Empty for native units and before the container exists. A
	// quit that suspended the unit leaves the container paused; without the id
	// the relaunch re-ran the unit beside its frozen twin (TB-74).
	ContainerID             string            `json:"container_id,omitempty"`
	// CPUGrantCores is the cores the task was granted when it started. A task
	// adopted on the next launch (a frozen process, a paused container) is
	// still held to that grant, so it is booked at it again; a task run again
	// from the start is given a new one. 0 from an older client: the adopted
	// task is booked at its leaf's minimum.
	CPUGrantCores int `json:"cpu_grant_cores,omitempty"`
	// ReservedUntilUnix and FetchedAt are used for buffered (not-yet-started) tasks
	// persisted from the prefetch queue: the reservation window drives the on-resume
	// lapse check, and the fetch time drives the deadline-expiry check, so a restored
	// buffer item is treated exactly like a freshly fetched one.
	ReservedUntilUnix int64     `json:"reserved_until_unix,omitempty"`
	FetchedAt         time.Time `json:"fetched_at,omitempty"`
}

func (pt *PersistedTask) UnmarshalJSON(data []byte) error {
	type task PersistedTask
	if err := json.Unmarshal(data, (*task)(pt)); err != nil {
		return err
	}
	s := pt.ExecutionSpec
	if !s.GPURequired && s.GPUType == "" && s.MinGPUVRAMMB == 0 && s.GPUComputeCapability == "" && pt.GPUDeviceID == "" && pt.GPUGrantMB == 0 && pt.GPUEngine == nil {
		return nil
	}
	// A zero memory floor and an empty capability are both legitimate.
	// The current leaf catalog may describe a different program version.
	var saved struct {
		Spec struct {
			MinGPUVRAMMB         *int32
			GPUComputeCapability *string
		} `json:"execution_spec"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	pt.missingGPUFields = saved.Spec.MinGPUVRAMMB == nil || saved.Spec.GPUComputeCapability == nil
	return nil
}

// PersistedState is the top-level structure saved to disk.
type PersistedState struct {
	SavedAt time.Time       `json:"saved_at"`
	Tasks   []PersistedTask `json:"tasks"`
}

// normalizeRuntimeNames brings every persisted task's runtime name to the
// canonical form (runtime.NormalizeRuntimeName). A file written by a build
// before TB-76 carries the head's spelling ("CONTAINER"); the resumed unit's
// comparisons — the runtime lookup, the exit-137 memory diagnosis — read the
// canonical one.
func normalizeRuntimeNames(state *PersistedState) {
	for i := range state.Tasks {
		state.Tasks[i].RuntimeName = runtime.NormalizeRuntimeName(state.Tasks[i].RuntimeName)
	}
}

func activeTasksPath(dataDir string) string {
	return filepath.Join(dataDir, "active-tasks.json")
}

// SaveActiveState writes the current in-progress tasks to disk so they can be
// resumed on the next daemon startup.
func SaveActiveState(dataDir string, tasks []PersistedTask) error {
	return saveActiveState(dataDir, &PersistedState{
		SavedAt: time.Now().UTC(),
		Tasks:   tasks,
	})
}

func saveActiveState(dataDir string, state *PersistedState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling active tasks: %w", err)
	}
	// Never truncate another worker's record when publishing a replacement
	// before launch. A failed write must leave the previous snapshot intact.
	f, err := os.CreateTemp(dataDir, ".active-tasks-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), activeTasksPath(dataDir))
}

// A write of the task list can be refused for a moment, as on Windows while
// another program has the file open. retrySave tries up to saveAttempts
// times, saveRetryDelay apart, about a second in all.
const (
	saveAttempts   = 5
	saveRetryDelay = 200 * time.Millisecond
)

// retrySave runs save until it succeeds, fails for a reason another attempt
// cannot change (a snapshot that cannot be encoded), or has been tried
// saveAttempts times. It sleeps only between attempts: save takes and
// releases any lock itself.
func retrySave(save func() error) error {
	for attempt := 1; ; attempt++ {
		err := save()
		var pathErr *fs.PathError
		var linkErr *os.LinkError
		if err == nil || attempt == saveAttempts || !errors.As(err, &pathErr) && !errors.As(err, &linkErr) {
			return err
		}
		time.Sleep(saveRetryDelay)
	}
}

// LoadActiveState reads previously saved in-progress tasks from disk.
// Returns nil, nil if no state file exists.
func LoadActiveState(dataDir string) (*PersistedState, error) {
	data, err := os.ReadFile(activeTasksPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading active tasks: %w", err)
	}
	var state PersistedState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing active tasks: %w", err)
	}
	normalizeRuntimeNames(&state)
	return &state, nil
}

// ClearActiveState removes the active tasks file.
func ClearActiveState(dataDir string) {
	os.Remove(activeTasksPath(dataDir))
}

func bufferedTasksPath(dataDir string) string {
	return filepath.Join(dataDir, "prefetch-buffer.json")
}

// SaveBufferState writes the current prefetch-buffer contents (buffered, not-yet-
// started units) to disk so they survive a non-graceful exit. On the next startup the
// volunteer re-enqueues them and reports them as held, so the head keeps their
// reservations instead of leaving them stranded until their deadline. A graceful
// shutdown returns buffered units to the head and clears this file instead.
func SaveBufferState(dataDir string, tasks []PersistedTask) error {
	state := PersistedState{
		SavedAt: time.Now().UTC(),
		Tasks:   tasks,
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling buffered tasks: %w", err)
	}
	return os.WriteFile(bufferedTasksPath(dataDir), data, 0600)
}

// LoadBufferState reads previously saved prefetch-buffer contents from disk.
// Returns nil, nil if no state file exists.
func LoadBufferState(dataDir string) (*PersistedState, error) {
	data, err := os.ReadFile(bufferedTasksPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading buffered tasks: %w", err)
	}
	var state PersistedState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing buffered tasks: %w", err)
	}
	normalizeRuntimeNames(&state)
	return &state, nil
}

// ClearBufferState removes the prefetch-buffer file.
func ClearBufferState(dataDir string) {
	os.Remove(bufferedTasksPath(dataDir))
}
