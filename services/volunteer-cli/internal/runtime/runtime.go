package runtime

import (
	"context"
	"strings"
	"time"
)

// The runtime kinds, as the daemon keys them: the names the runtimes report
// (Name()), the registry indexes by, and every comparison of a work unit's
// Runtime field uses. A head writes the leaf's execution_config.runtime on an
// assignment verbatim — the enum name, "CONTAINER" — so the field is
// normalised to these at the boundary (WorkUnitFromProto, the persisted-task
// load) rather than compared case-by-case; the exit-137 memory diagnosis
// keyed on the lower-case spelling and never fired in production (TB-76).
const (
	RuntimeNative    = "native"
	RuntimeContainer = "container"
	RuntimeWasm      = "wasm"
)

// NormalizeRuntimeName returns the canonical form of a runtime kind name: the
// head's "CONTAINER", the proto comment's "container" and a stray " Wasm "
// all become the constant the daemon compares against.
func NormalizeRuntimeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// gracefulShutdownGrace bounds how long a compute process is given to exit after it
// is asked to terminate on cancellation (a graceful stop or a deadline). It is long
// enough for a cooperating leaf to flush a final checkpoint, after which the process
// is killed. Leaves that ignore termination simply exit when killed, as before.
const gracefulShutdownGrace = 15 * time.Second

// WorkUnit contains all info needed to execute a unit of work.
type WorkUnit struct {
	ID                string            // work unit UUID
	LeafID            string            // leaf UUID
	Runtime           string            // the runtime kind, canonical lower-case (RuntimeNative, RuntimeContainer, RuntimeWasm)
	InputData         []byte            // inline data (< 1 MB)
	InputDataURL      string            // URL for external data
	CodeArtifactURL   string            // URL to download code/binary
	ParametersJSON    string            // parameter set as JSON
	DeadlineSeconds   int32             // max wall-clock time
	EnvVars           map[string]string // environment variables
	ExecutionSpec     ExecutionSpec     // runtime-specific config
	RscFpopsEst       float64           // estimated FP ops (0 = unknown)
	ReservedUntilUnix int64             // head-set lease expiry for this buffered unit (0 = unset)

	// SourceHead is the display name of the head this unit was dispatched by
	// (config server name; gRPC address for an unnamed head). Set by the fetcher
	// when the unit is received — it is NOT part of the wire assignment — and
	// consulted by the artifact netguard opt-in (artifact_exemption.go) to scope
	// private/loopback fetches to explicitly named heads. It is NOT persisted:
	// when a persisted unit is resumed it is re-stamped from the server
	// connection the unit is re-attached to (the same config-derived name the
	// fetcher stamps), so a resumed unit keeps its opt-in scope without a second
	// on-disk copy that could drift from the config (PB-31).
	SourceHead string

	// CPUGrant is the CPU the daemon gave this unit when it started: whole
	// cores between its leaf's minimum and maximum, held for the whole run.
	// The runtime enforces it and tells the task. Zero until the unit starts;
	// a runtime driven outside the daemon (the audit runner) then uses its own
	// fixed budget.
	CPUGrant CPUGrant

	// Checkpoint fields (from RequestWorkUnitResponse)
	HasCheckpoint             bool  // true if a checkpoint exists for this reassigned WU
	CheckpointSequence        int32 // sequence number of the latest checkpoint
	CheckpointIntervalSeconds int32 // from leaf config (0 = no checkpointing)
}

// SharedArtifact is a read-only input identified by content across work units.
type SharedArtifact struct {
	Name      string
	URL       string
	SHA256    string
	SizeBytes int64
}

// ExecutionSpec describes how to run the work unit.
type ExecutionSpec struct {
	Binaries map[string]string // platform -> URL (native)
	// BinaryChecksums maps a platform key in Binaries to the expected lowercase
	// hex SHA-256 of the artifact at that URL. Runtimes verify downloaded bytes
	// against this before execution. For native binaries and WASM modules a
	// checksum is required (fail-closed, PB-33); for viz it is verified when
	// present.
	BinaryChecksums      map[string]string
	SharedArtifacts      []SharedArtifact
	Image                string // OCI image (container)
	GPURequired          bool
	GPUType              string // "nvidia", "amd", "any", or "" (empty = any)
	MinGPUVRAMMB         int32  // minimum allowed memory on the assigned device
	GPUComputeCapability string // exact match when set
	MaxMemoryMB          int32
	MaxDiskMB            int32
	NetworkAccess        bool
}

// PrepareResult contains paths and metadata from the prepare phase.
type PrepareResult struct {
	gpu           gpuDevice // reserved by the slot until execution finishes
	BinaryPath    string    // path to downloaded/cached binary
	InputPath     string    // path to input data file (if written to disk)
	WorkDir       string    // temp working directory for execution
	VizBundlePath string    // path to extracted viz bundle ({workDir}/.lettuce-viz), or "" if none

	// StartGuard, when set, is called by the native runtime with the function
	// that starts the process and returns its PID. The caller runs it, or
	// refuses the start with an error, and so knows of every process from
	// the moment it exists.
	StartGuard func(start func() (pid int, err error)) (int, error)

	// PIDCallback is called by the native runtime after the process starts,
	// passing the child PID. Set by the slot before calling Execute(). An
	// error means the caller could not record the process: the runtime kills
	// it, waits for it to exit, and fails the execution.
	PIDCallback func(pid int) error

	// ContainerIDCallback is called by the container runtime after the
	// container starts. Set by the slot before calling Execute().
	ContainerIDCallback func(containerID string)

	// OrphanPID, if > 0, means an already-running (suspended) process exists
	// from a previous daemon session. The slot should poll for its completion
	// instead of calling rt.Execute() to start a new process.
	OrphanPID int

	// OrphanContainerID, if set, names a container a previous daemon session
	// left for this unit — paused at quit, or still running after a crash —
	// that the container runtime's Execute adopts and supervises to completion
	// instead of creating a new one. The work dir is the preserved one its
	// binds still point at (TB-74). The daemon sets it only after
	// ContainerRuntime.ResumeWorkUnitContainer reported the container running.
	OrphanContainerID string

	// OriginalStartedAt preserves the original (first-ever) start time for resumed
	// tasks. It is used as a stable reference timestamp, not to derive elapsed time.
	OriginalStartedAt time.Time

	// ElapsedAccrued and PausedAccrued carry the run/paused time a resumed task
	// accumulated in previous daemon sessions. The slot starts a fresh wall-clock
	// segment on resume and adds these bases, so displayed elapsed/CPU time advances
	// only while the task is actually running under a live daemon — it does not count
	// the wall-clock gap during which the daemon was stopped. Zero for fresh tasks.
	ElapsedAccrued time.Duration
	PausedAccrued  time.Duration
}

// ExecutionResult contains output and metrics from execution.
type ExecutionResult struct {
	OutputData     []byte           // raw output data
	OutputChecksum string           // SHA-256 hex digest of output
	ExitCode       int              // process exit code
	Metrics        ExecutionMetrics // resource usage
	// MemoryLimitMB is the memory limit the unit actually ran under, as the
	// runtime set it when it started the unit (a container's memory cgroup).
	// It is read when explaining a kill, so the explanation names the limit
	// the unit had, not one recomputed afterwards from settings that may have
	// changed while it ran. 0 when the runtime does not report it, or did not
	// set it this session (a container adopted from an earlier one).
	MemoryLimitMB int
}

// ExecutionMetrics maps directly to the proto ExecutionMetadata.
type ExecutionMetrics struct {
	WallClockSeconds int64
	CPUSecondsUser   float64
	CPUSecondsSystem float64
	CPUCoresUsed     int32
	PeakMemoryMB     int32
	DiskReadMB       int64
	DiskWriteMB      int64
	// GPU metrics (v0.7)
	GPUSeconds    float64
	GPUModel      string
	GPUVRAMUsedMB int32
}

// Runtime is the interface all execution environments implement.
type Runtime interface {
	// Prepare downloads code/binaries and sets up the work directory.
	Prepare(ctx context.Context, wu *WorkUnit) (*PrepareResult, error)

	// Execute runs the work unit and returns the result.
	Execute(ctx context.Context, wu *WorkUnit, prep *PrepareResult) (*ExecutionResult, error)

	// Cleanup removes temp files and releases resources.
	Cleanup(prep *PrepareResult) error

	// CanHandle returns true if this runtime supports the given spec.
	CanHandle(spec *ExecutionSpec) bool

	// Name returns the runtime identifier ("native", "container", etc.)
	Name() string
}
