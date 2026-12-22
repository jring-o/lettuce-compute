package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CommandModifier is a function that modifies an exec.Cmd before it is started.
// Applies OS-level resource limits (cgroups, job objects, setrlimit). declaredMemMB
// is the work unit's declared memory (MaxMemoryMB, 0 = unspecified); the modifier
// clamps it to the volunteer's configured ceiling via BookedMemMB and enforces THAT
// per-unit value, so the number enforced matches the number admission booked (BG-16).
// cpu is the CPU the task is granted — its share of the volunteer's budget (TB-75),
// the same grant the task is told through its environment.
type CommandModifier func(cmd *exec.Cmd, declaredMemMB int, cpu CPUGrant) error

// ProcessNotifier is called by NativeRuntime after cmd.Start() with the child PID,
// the work unit's declared memory and its CPU grant (see CommandModifier). It
// returns a cleanup function that is called after the process exits.
type ProcessNotifier func(pid int, declaredMemMB int, cpu CPUGrant) (cleanup func(), err error)

// NativeRuntime executes pre-compiled binaries for the volunteer's platform.
type NativeRuntime struct {
	artifactBudget  ArtifactBudget
	gpuPool         *GPUReservations
	dataDir         string
	logger          *slog.Logger
	cmdModifier     CommandModifier
	processNotifier ProcessNotifier
	httpClient      *http.Client // injectable for testing
	// cpuGrant is the grant for a unit the daemon gave none; see
	// ContainerRuntime.cpuGrant. Nil means no CPU limit.
	cpuGrant func() CPUGrant
}

// NewNativeRuntime creates a NativeRuntime with the given data directory. Its HTTP
// client is the shared netguard-guarded one, so binary/input/viz downloads cannot be
// steered at loopback/metadata/private addresses (BG-14). Tests override httpClient.
func NewNativeRuntime(dataDir string, logger *slog.Logger) *NativeRuntime {
	return &NativeRuntime{
		gpuPool:    &GPUReservations{},
		dataDir:    dataDir,
		logger:     logger,
		httpClient: NewGuardedHTTPClient(),
	}
}

// SetCommandModifier sets a function called on exec.Cmd before Start().
// This is the integration point for S28's resource limiter.
func (n *NativeRuntime) SetCommandModifier(fn CommandModifier) {
	n.cmdModifier = fn
}

// SetProcessNotifier sets a function called after cmd.Start() with the child PID.
// Used by S28 for post-start enforcement (cgroups, job objects).
func (n *NativeRuntime) SetProcessNotifier(fn ProcessNotifier) {
	n.processNotifier = fn
}

// SetCPUBudget gives the runtime a fixed CPU budget: a process whose unit the
// daemon gave no grant (WorkUnit.CPUGrant) is granted the whole of it — the
// audit runner's case. The grant reaches the limiter through the command
// modifier and the process notifier, and the task through its environment.
func (n *NativeRuntime) SetCPUBudget(cores int) {
	n.cpuGrant = staticCPUGrant(cores)
}

// Name returns "native".
func (n *NativeRuntime) Name() string { return RuntimeNative }

// platformKey returns the current OS/arch key (e.g., "linux_amd64").
func platformKey() string {
	return runtime.GOOS + "_" + runtime.GOARCH
}

// CanHandle returns true if spec.Binaries contains a key for the current platform.
func (n *NativeRuntime) CanHandle(spec *ExecutionSpec) bool {
	if spec == nil || len(spec.Binaries) == 0 {
		return false
	}
	_, ok := spec.Binaries[platformKey()]
	return ok
}

// Prepare downloads the binary (with caching), creates a work directory,
// and writes input data and parameters files.
func (n *NativeRuntime) Prepare(ctx context.Context, wu *WorkUnit) (*PrepareResult, error) {
	n.logger.Info("native.Prepare: starting", "work_unit_id", wu.ID, "leaf_id", wu.LeafID)

	// SECURITY (H2): defense-in-depth — wu.ID is the trailing component of workDir
	// below. Reject non-UUID IDs before building any path so a malicious head can't
	// escape n.dataDir via path traversal.
	if err := ValidateWorkUnitID(wu.ID); err != nil {
		n.logger.Warn("native.Prepare: rejecting work unit with invalid ID", "work_unit_id", wu.ID, "error", err)
		return nil, err
	}

	pk := platformKey()
	binaryURL, ok := wu.ExecutionSpec.Binaries[pk]
	if !ok {
		n.logger.Warn("native.Prepare: no binary for platform", "work_unit_id", wu.ID, "platform", pk, "available_platforms", binaryKeys(wu.ExecutionSpec.Binaries))
		return nil, fmt.Errorf("no binary for platform %s", pk)
	}

	// SECURITY (C2): native code runs directly on the host, so it MUST be
	// integrity-verified. Fail closed: reject the work unit if the head did not
	// supply an expected SHA-256 for our platform. The expected digest is
	// normalized to lowercase before comparison.
	expectedChecksum := strings.ToLower(wu.ExecutionSpec.BinaryChecksums[pk])
	if expectedChecksum == "" {
		n.logger.Warn("native.Prepare: missing binary checksum, refusing to run unverified native code",
			"work_unit_id", wu.ID, "platform", pk)
		return nil, fmt.Errorf("no binary checksum for platform %s: refusing to execute unverified native binary", pk)
	}
	n.logger.Debug("native.Prepare: downloading binary", "work_unit_id", wu.ID, "platform", pk, "url", binaryURL, "expected_sha256", expectedChecksum)

	// One client for all of this unit's artifact downloads: guarded, unless the
	// unit's head carries the explicit private-artifact opt-in (WARN-logged).
	client := artifactClientForUnit(n.httpClient, wu, n.logger)

	// Download (or reuse a checksum-keyed cached copy) and verify integrity.
	binaryPath, err := n.ensureBinary(ctx, client, binaryURL, expectedChecksum)
	if err != nil {
		n.logger.Warn("native.Prepare: binary download/verify failed", "work_unit_id", wu.ID, "error", err)
		return nil, fmt.Errorf("prepare binary: %w", err)
	}
	n.logger.Debug("native.Prepare: binary ready", "work_unit_id", wu.ID, "path", binaryPath)

	// Create work directory.
	workDir := filepath.Join(n.dataDir, "work", wu.ID)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("create work dir: %w", err)
	}

	result := &PrepareResult{
		BinaryPath: binaryPath,
		WorkDir:    workDir,
	}

	// Write input data.
	inputs, err := stageTaskInputs(workDir, wu)
	if err != nil {
		return nil, err
	}
	defer inputs.cleanup(n.logger)
	if len(wu.InputData) > 0 {
		if err := os.WriteFile(inputs.path("input.dat"), wu.InputData, 0o644); err != nil {
			return nil, fmt.Errorf("write input data: %w", err)
		}
		result.InputPath = filepath.Join(workDir, "input.dat")
		n.logger.Debug("native.Prepare: wrote input data", "work_unit_id", wu.ID, "size", len(wu.InputData))
	} else if wu.InputDataURL != "" {
		if err := n.downloadFile(ctx, client, wu.InputDataURL, inputs.path("input.dat")); err != nil {
			return nil, fmt.Errorf("download input data: %w", err)
		}
		result.InputPath = filepath.Join(workDir, "input.dat")
	}

	// Write parameters JSON.
	if wu.ParametersJSON != "" {
		paramsPath := inputs.path("params.json")
		if err := os.WriteFile(paramsPath, []byte(wu.ParametersJSON), 0o644); err != nil {
			return nil, fmt.Errorf("write params: %w", err)
		}
		n.logger.Debug("native.Prepare: wrote params", "work_unit_id", wu.ID)
	}

	// Download and verify shared files by digest
	// into {dataDir}/cache/artifacts/<sha256>, shared across work units without the
	// 2 GiB executable binary cap.
	if len(wu.ExecutionSpec.SharedArtifacts) > 0 {
		_, err := prepareSharedArtifacts(ctx, wu, n.dataDir, client, n.logger, n.artifactBudget)
		if err != nil {
			n.logger.Warn("native.Prepare: shared artifact download/verify failed", "work_unit_id", wu.ID, "error", err)
			return nil, fmt.Errorf("prepare shared artifacts: %w", err)
		}
	}

	if err := inputs.install(); err != nil {
		return nil, err
	}

	// Download and extract viz bundle if present.
	n.logger.Debug("native.Prepare: checking viz bundle", "work_unit_id", wu.ID)
	vizPath, err := PrepareVizBundle(ctx, n.dataDir, workDir, &wu.ExecutionSpec, client, n.logger)
	if err != nil {
		// Viz is a dashboard-only rendering concern; the compute binary never reads
		// it. A bad/missing viz bundle must NEVER block computation, so we warn and
		// continue without viz (forgoing only the optional local replay copy that
		// SaveResult would persist). See TODO #39.
		n.logger.Warn("native.Prepare: viz bundle prep failed; continuing without viz (compute unaffected)",
			"work_unit_id", wu.ID, "error", err)
		vizPath = ""
	} else if vizPath != "" {
		n.logger.Info("native.Prepare: viz bundle ready", "work_unit_id", wu.ID, "path", vizPath)
	}
	result.VizBundlePath = vizPath

	n.logger.Info("native.Prepare: complete", "work_unit_id", wu.ID, "work_dir", workDir)
	return result, nil
}

// Execute runs the binary as a subprocess and collects output and metrics.
func (n *NativeRuntime) Execute(ctx context.Context, wu *WorkUnit, prep *PrepareResult) (*ExecutionResult, error) {
	n.logger.Info("executing work unit", "work_unit_id", wu.ID, "leaf_id", wu.LeafID, "runtime", wu.Runtime)

	// Apply deadline timeout.
	if wu.DeadlineSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(wu.DeadlineSeconds)*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, prep.BinaryPath)
	cmd.Dir = prep.WorkDir
	// On cancellation (graceful stop or deadline) ask the process to terminate and
	// give it a short grace window to flush a final checkpoint before it is killed,
	// rather than killing it outright. setGracefulShutdown is platform-specific.
	setGracefulShutdown(cmd, gracefulShutdownGrace)

	// Build environment. SECURITY (BG-12): start from an allowlisted subset of the
	// host environment, NOT os.Environ(), so an untrusted native leaf never inherits
	// the volunteer's secrets (AWS_*, GITHUB_TOKEN, cloud credentials). The leaf's
	// own declared vars and the LETTUCE_* handshake vars are layered on top.
	env := scrubbedHostEnv()
	for k, v := range wu.EnvVars {
		env = append(env, k+"="+v)
	}
	env = append(env, "LETTUCE_WORK_DIR="+prep.WorkDir)
	outputPath := filepath.Join(prep.WorkDir, "output.dat")
	env = append(env, "LETTUCE_OUTPUT_FILE="+outputPath)
	env = append(env, "LETTUCE_PROGRESS_FILE="+filepath.Join(prep.WorkDir, "progress.txt"))
	// Checkpoint state lives in a per-unit directory that the leaf writes into
	// (LETTUCE_CHECKPOINT_DIR) and the checkpoint manager archives/restores as a unit.
	// LETTUCE_CHECKPOINT_FILE is kept for single-file leaves and points INSIDE that
	// directory, so whichever convention a leaf uses is captured and restored together.
	// The directory is created up front so it exists for a fresh run and for a resumed
	// one (where Prepare is skipped but the work dir was preserved).
	checkpointDir := filepath.Join(prep.WorkDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0o755); err != nil {
		return nil, fmt.Errorf("create checkpoint dir: %w", err)
	}
	env = append(env, "LETTUCE_CHECKPOINT_DIR="+checkpointDir)
	env = append(env, "LETTUCE_CHECKPOINT_FILE="+filepath.Join(checkpointDir, "checkpoint.dat"))
	if prep.InputPath != "" {
		env = append(env, "LETTUCE_INPUT_FILE="+prep.InputPath)
	}
	paramsPath := filepath.Join(prep.WorkDir, "params.json")
	if _, err := os.Stat(paramsPath); err == nil {
		env = append(env, "LETTUCE_PARAMS_FILE="+paramsPath)
	}
	if len(wu.ExecutionSpec.SharedArtifacts) > 0 {
		paths, err := executionArtifacts(ctx, wu, n.dataDir, artifactClientForUnit(n.httpClient, wu, n.logger), n.logger, n.artifactBudget)
		if err != nil {
			return nil, err
		}
		vars, err := nativeArtifactEnv(prep.WorkDir, paths)
		if err != nil {
			return nil, err
		}
		env = append(env, vars...)
	}
	// The CPU this task is given: the grant the daemon decided for its unit,
	// read once so the limiter's cap and the figure the task is told agree.
	// LETTUCE_CPU_LIMIT and the thread-pool knobs let the leaf size its
	// workers to the grant rather than to os.cpu_count().
	cpu := grantFor(wu, n.cpuGrant)
	env = append(env, cpu.Env()...)
	if wu.ExecutionSpec.GPURequired {
		device, release, err := n.gpuPool.executionDevice(ctx, RuntimeNative, wu, prep)
		if err != nil {
			return nil, err
		}
		defer release()
		env = append(env, device.card.nativeEnv()...)
	}
	cmd.Env = env

	// Per-unit declared memory (0 = unspecified) threaded to the resource limiter so
	// the enforced ceiling is the clamped, per-unit BookedMemMB — the same number
	// admission booked — rather than the whole configured budget (BG-16).
	declaredMemMB := int(wu.ExecutionSpec.MaxMemoryMB)

	// Apply command modifier (resource limiter hook).
	if n.cmdModifier != nil {
		if err := n.cmdModifier(cmd, declaredMemMB, cpu); err != nil {
			return nil, fmt.Errorf("command modifier: %w", err)
		}
	}

	// Capture stdout/stderr to execution log, capped at 10 MB.
	logPath := ExecutionLogPath(prep.WorkDir)
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, fmt.Errorf("create log file: %w", err)
	}
	limitedWriter := &limitedWriter{w: logFile, remaining: 10 * 1024 * 1024}
	cmd.Stdout = limitedWriter
	cmd.Stderr = limitedWriter

	// Resumed and buffered jobs skip Prepare. A path (or even a cache
	// name) is no evidence that the expected bytes are still there.
	expected := wu.ExecutionSpec.BinaryChecksums[platformKey()]
	if wu.ExecutionSpec.GPURequired || expected != "" {
		if err := verifyNativeBinary(cmd.Path, expected); err != nil {
			logFile.Close()
			return nil, err
		}
	}

	// Start the process, apply post-start enforcement, then wait.
	startTime := time.Now()
	start := func() (int, error) {
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		return cmd.Process.Pid, nil
	}
	var startErr error
	if prep.StartGuard != nil {
		_, startErr = prep.StartGuard(start)
	} else {
		_, startErr = start()
	}
	if startErr != nil {
		if cmd.Process != nil {
			cmd.Process.Kill()
			_ = cmd.Wait()
		}
		logFile.Close()
		return nil, fmt.Errorf("start process: %w", startErr)
	}

	// Apply post-start resource limits (cgroups, job objects) first: on
	// Windows this also places the process in the daemon's job, which ends it
	// if the daemon itself dies before the caller has recorded it.
	var enforcementCleanup func()
	if n.processNotifier != nil {
		cleanup, notifyErr := n.processNotifier(cmd.Process.Pid, declaredMemMB, cpu)
		if notifyErr != nil {
			cmd.Process.Kill()
			_ = cmd.Wait()
			logFile.Close()
			return nil, fmt.Errorf("process notifier: %w", notifyErr)
		}
		enforcementCleanup = cleanup
	}

	// Notify caller of PID for suspend/resume support and for its saved
	// record. A process the caller could not record must not keep running.
	if prep.PIDCallback != nil {
		if err := prep.PIDCallback(cmd.Process.Pid); err != nil {
			cmd.Process.Kill()
			_ = cmd.Wait()
			logFile.Close()
			if enforcementCleanup != nil {
				enforcementCleanup()
			}
			return nil, fmt.Errorf("record started process: %w", err)
		}
	}

	// Start disk I/O monitoring (reads /proc/[pid]/io periodically on Linux).
	diskIOCleanup, diskIOMonitor := startDiskIOMonitor(cmd.Process.Pid, n.logger)

	runErr := cmd.Wait()
	wallClock := time.Since(startTime)
	logFile.Close()

	// Stop disk I/O monitoring before cleanup (captures final read).
	diskIOCleanup()

	if enforcementCleanup != nil {
		enforcementCleanup()
	}

	// Determine exit code. Check context first — if the deadline expired or
	// the context was cancelled, the process may have been killed (producing
	// an ExitError) but the root cause is cancellation.
	exitCode := 0
	if runErr != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("execution cancelled: %w", ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, fmt.Errorf("execution failed: %w", runErr)
		}
	}

	// Collect resource metrics.
	metrics := ExecutionMetrics{
		WallClockSeconds: int64(math.Ceil(wallClock.Seconds())),
	}
	if cmd.ProcessState != nil {
		metrics.CPUSecondsUser = cmd.ProcessState.UserTime().Seconds()
		metrics.CPUSecondsSystem = cmd.ProcessState.SystemTime().Seconds()
		totalCPU := metrics.CPUSecondsUser + metrics.CPUSecondsSystem
		if wallClock.Seconds() > 0 {
			cores := int32(math.Ceil(totalCPU / wallClock.Seconds()))
			maxCores := int32(runtime.NumCPU())
			if cores > maxCores {
				cores = maxCores
			}
			if cores < 1 {
				cores = 1
			}
			metrics.CPUCoresUsed = cores
		} else {
			metrics.CPUCoresUsed = 1
		}
		collectPlatformMetrics(cmd, &metrics)
	}

	// Apply disk I/O metrics from monitor.
	applyDiskIOMetrics(diskIOMonitor, &metrics)

	// Read output. SECURITY (BG-15): read output.dat only if it is a regular file
	// whose final component is not a symlink, so a leaf that points output.dat at the
	// volunteer's signing key exfiltrates nothing. (Native has no isolation to break
	// once opted in, but all three runtime readers share this guard so none can drift.)
	var outputData []byte
	if data, err := readRegularNoFollow(outputPath); err == nil {
		outputData = data
	} else if limitedWriter.written > 0 {
		// Fall back to stdout if output.dat doesn't exist (or was refused).
		outputData, _ = readRegularNoFollow(logPath)
	}

	// Surface the failure reason on a non-zero exit, exactly as the container
	// runtime does. Without this the native path was silent: a leaf whose binary
	// dies on this machine produced a bare abandon, the work dir (and with it the
	// only copy of the process's output) was removed moments later, and the
	// volunteer was left concluding they simply never received native work
	// (TB-10). The full stdout/stderr stays in execution.log; the WARN carries a
	// bounded tail of it.
	if exitCode != 0 {
		n.logger.Warn("native process exited non-zero",
			"work_unit_id", wu.ID,
			"exit_code", exitCode,
			"log_tail", ExecutionLogTail(prep.WorkDir),
			"log_path", logPath,
		)
	}

	n.logger.Info("execution finished", "work_unit_id", wu.ID, "exit_code", exitCode, "wall_clock_s", wallClock.Seconds())

	return &ExecutionResult{
		OutputData:     outputData,
		OutputChecksum: checksumSHA256(outputData),
		ExitCode:       exitCode,
		Metrics:        metrics,
	}, nil
}

// Cleanup removes the work directory. Cached binaries are preserved.
func (n *NativeRuntime) Cleanup(prep *PrepareResult) error {
	if prep == nil || prep.WorkDir == "" {
		return nil
	}
	return os.RemoveAll(prep.WorkDir)
}

// ensureBinary downloads the binary if not cached, verifies its SHA-256 against
// expectedChecksum (lowercase hex), and returns the cached path.
//
// Cache entries are shared by digest. Recheck the bytes before reusing an
// existing binary, just as for a fresh download.
func (n *NativeRuntime) ensureBinary(ctx context.Context, client *http.Client, url, expectedChecksum string) (string, error) {
	if expectedChecksum == "" {
		// Defense in depth: callers must pre-check, but never run unverified.
		return "", fmt.Errorf("no expected checksum: refusing to download unverified native binary")
	}

	cacheDir := filepath.Join(n.dataDir, "cache", "binaries")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("create cache dir: %w", err)
	}

	// Cache key is the expected content SHA-256. Add .exe on Windows so the OS
	// recognizes the file as executable.
	cacheKey := expectedChecksum
	if runtime.GOOS == "windows" {
		cacheKey += ".exe"
	}
	cachePath := filepath.Join(cacheDir, cacheKey)

	if _, err := os.Stat(cachePath); err == nil {
		if err := verifyNativeBinary(cachePath, expectedChecksum); err != nil {
			return "", err
		}
		n.logger.Debug("binary cache hit", "url", url, "path", cachePath, "expected_sha256", expectedChecksum)
		return cachePath, nil
	}

	n.logger.Info("downloading binary", "url", url, "expected_sha256", expectedChecksum)

	// Download to a temp file in the cache dir so we can verify before committing.
	tmp, err := os.CreateTemp(cacheDir, ".download-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath) // no-op once renamed away

	if err := n.downloadFile(ctx, client, url, tmpPath); err != nil {
		return "", err
	}

	// Verify integrity before the binary is ever made executable or run.
	actual, err := fileChecksumSHA256(tmpPath)
	if err != nil {
		return "", fmt.Errorf("checksum downloaded binary: %w", err)
	}
	if actual != expectedChecksum {
		n.logger.Error("native binary checksum mismatch, rejecting", "url", url,
			"expected_sha256", expectedChecksum, "actual_sha256", actual)
		return "", fmt.Errorf("binary checksum mismatch: expected %s, got %s", expectedChecksum, actual)
	}
	n.logger.Debug("checksum verified", "expected_sha256", expectedChecksum, "url", url)

	// Commit the verified bytes to the checksum-keyed cache path.
	if err := os.Rename(tmpPath, cachePath); err != nil {
		return "", fmt.Errorf("rename to cache: %w", err)
	}

	// Set executable permission on Unix.
	if err := os.Chmod(cachePath, 0o755); err != nil {
		n.logger.Warn("failed to set executable permission", "error", err)
	}

	return cachePath, nil
}

func verifyNativeBinary(path, expected string) error {
	if expected == "" {
		return fmt.Errorf("missing native binary checksum for %s", platformKey())
	}
	actual, err := fileChecksumSHA256(path)
	if err != nil {
		return fmt.Errorf("checksum native binary: %w", err)
	}
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("native binary checksum mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

// fileChecksumSHA256 returns the lowercase hex SHA-256 of a file's contents.
func fileChecksumSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// downloadFile downloads a URL to the given path using atomic write, through
// the given per-unit artifact client (see artifactClientForUnit), with its
// timeout widened for the bandwidth limit (clientForTransfer).
func (n *NativeRuntime) downloadFile(ctx context.Context, client *http.Client, url, destPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := clientForTransfer(client, DefaultMaxArtifactBytes).Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	// Write to temp file in the same directory for atomic rename.
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()

	if _, err := copyCapped(tmp, resp.Body, DefaultMaxArtifactBytes); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write download: %w", err)
	}
	tmp.Close()

	if err := os.Rename(tmpPath, destPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename to cache: %w", err)
	}

	return nil
}

// checksumSHA256 computes the SHA-256 hex digest of data.
func checksumSHA256(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// limitedWriter wraps a writer and stops writing after a byte limit.
type limitedWriter struct {
	w         io.Writer
	remaining int64
	written   int64
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	if lw.remaining <= 0 {
		return len(p), nil // silently discard
	}
	toWrite := p
	if int64(len(p)) > lw.remaining {
		toWrite = p[:lw.remaining]
	}
	n, err := lw.w.Write(toWrite)
	lw.remaining -= int64(n)
	lw.written += int64(n)
	if err != nil {
		return n, err
	}
	return len(p), nil // report full write to caller
}

// scrubbedHostEnv returns only the allowlisted host environment variables (see
// nativeEnvAllowed), dropping everything else in os.Environ() so an opted-in native
// leaf never inherits the volunteer's secrets — cloud credentials, tokens, etc.
// (BG-12). The LETTUCE_* handshake vars and the leaf's own wu.EnvVars are layered on
// top of this base by the caller.
func scrubbedHostEnv() []string {
	all := os.Environ()
	out := make([]string, 0, len(all))
	for _, kv := range all {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			if nativeEnvAllowed(kv[:i]) {
				out = append(out, kv)
			}
		}
	}
	return out
}

// binaryKeys returns the keys of a map for logging.
func binaryKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
