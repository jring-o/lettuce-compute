package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/lettuce-compute/infrastructure/netguard"
)

// ContainerRuntime executes work units inside Docker containers.
type ContainerRuntime struct {
	artifactBudget ArtifactBudget
	dataDir        string
	logger         *slog.Logger
	dockerClient   DockerClient
	backend        ContainerBackend // which container backend (podman, docker)
	engine         string           // engine answering the socket ("docker", "podman", "")
	// engineSocket is where the engine's API was reached (a Unix socket path,
	// a Windows named pipe, or the Docker host string), kept so an outage can
	// be reported with the one fact the volunteer can act on (TB-80). Empty
	// for a runtime built without a detector.
	engineSocket string
	// cpuGrant is the grant for a unit the daemon gave none (WorkUnit.CPUGrant
	// is zero): the whole fixed budget set by SetCPUBudget — the audit
	// runner's case, where one task runs at a time. Nil means no CPU limit.
	cpuGrant      func() CPUGrant
	gpuPool       *GPUReservations
	gpuOS         string // optional platform override in tests
	gpuReadlink   func(string) (string, error)
	maxGPUVRAMPct int
	memCeilingMB  int // the memory budget container work is given (0 = unset); clamps per-unit BookedMemMB
	// memCeiling, when set, answers the same question live: the daemon wires
	// its memory budget here so a limit changed while the daemon runs reaches
	// the ceiling at once, the way a changed CPU budget reaches cpuGrant
	// (TB-79). memCeilingMB is the figure in force until then, and outside the
	// daemon (the audit runner).
	memCeiling    func() int
	diskCeilingMB int // volunteer's configured disk budget in MB (0 = unset); clamps per-unit BookedDiskMB
	// engineMemMB is the memory of the virtual machine the engine runs inside,
	// as the engine reported it, when it runs inside one (macOS/Windows); 0 on a
	// host whose containers share its RAM (Linux) or when the engine did not
	// say. It is the fact behind a memCeilingMB below the configured budget
	// (TB-63) and is reported so diagnostics can name it.
	engineMemMB  int
	maxPids      int // fork-bomb PID cap from config (<=0 = built-in default)
	capAdd       []string
	gpuRelaxUser bool         // BG-13 GPU carve-out: relax non-root/caps for GPU leaves
	httpClient   *http.Client // for viz bundle downloads

	usagePollOverride time.Duration // for testing; 0 = containerUsageInterval

	// wantedImages, when set, returns every image ref the volunteer currently
	// wants cached (all enabled leaves across all heads). The stale-image reaper
	// keeps these; see SetWantedImages / reapStaleImages.
	wantedImages func() []string
}

// NewContainerRuntime creates a ContainerRuntime, connecting to the Docker daemon.
func NewContainerRuntime(dataDir string, logger *slog.Logger) (*ContainerRuntime, error) {
	dc, err := NewDockerClientWrapper(logger)
	if err != nil {
		return nil, fmt.Errorf("connect to docker: %w", err)
	}
	return &ContainerRuntime{
		dataDir:      dataDir,
		logger:       logger,
		dockerClient: dc,
		backend:      BackendDocker,
		gpuPool:      &GPUReservations{},
		httpClient:   NewGuardedHTTPClient(),
	}, nil
}

// NewContainerRuntimeWithClient creates a ContainerRuntime with an injected DockerClient (for testing).
func NewContainerRuntimeWithClient(dataDir string, logger *slog.Logger, dc DockerClient) *ContainerRuntime {
	return &ContainerRuntime{
		dataDir:      dataDir,
		logger:       logger,
		dockerClient: dc,
		gpuPool:      &GPUReservations{},
		httpClient:   NewGuardedHTTPClient(),
	}
}

// NewContainerRuntimeForBackend creates a ContainerRuntime using the specified backend.
// For Podman: connects Docker SDK to Podman's compatible socket.
// For Docker: uses default Docker connection.
// For None: returns an error.
func NewContainerRuntimeForBackend(dataDir string, logger *slog.Logger, backend BackendInfo) (*ContainerRuntime, error) {
	var dc DockerClient
	var err error

	switch backend.Backend {
	case BackendPodman:
		host := podmanHostString(backend.SocketPath)
		dc, err = NewDockerClientWrapperWithHost(host, logger)
		if err != nil {
			return nil, fmt.Errorf("connect to podman at %s: %w", backend.SocketPath, err)
		}
		logger.Info("using Podman container backend", "socket", backend.SocketPath, "version", backend.Version)
	case BackendDocker:
		dc, err = NewDockerClientWrapper(logger)
		if err != nil {
			return nil, fmt.Errorf("connect to docker: %w", err)
		}
		// Label by what answers the socket, not by which probe found it: a
		// Podman Desktop / podman-mac-helper host serves the Docker socket from
		// Podman, and "using Docker" sent a tester chasing Docker settings that
		// do not exist there (TB-54).
		if backend.Engine == "podman" {
			logger.Info("using Docker-compatible container backend served by Podman", "engine", backend.Engine)
		} else {
			logger.Info("using Docker container backend", "engine", backend.Engine)
		}
	default:
		return nil, fmt.Errorf("no container runtime available")
	}

	socket := backend.SocketPath
	if socket == "" && backend.Backend == BackendDocker {
		socket = dockerHostForDisplay()
	}
	return &ContainerRuntime{
		dataDir:      dataDir,
		logger:       logger,
		dockerClient: dc,
		backend:      backend.Backend,
		engine:       backend.Engine,
		gpuPool:      &GPUReservations{},
		engineSocket: socket,
		httpClient:   NewGuardedHTTPClient(),
	}, nil
}

// dockerHostForDisplay names the Docker socket the default client connects
// to — the DOCKER_HOST override when set, else the platform default — for
// the outage message; the connection itself is the SDK's own FromEnv.
func dockerHostForDisplay() string {
	if h := strings.TrimSpace(os.Getenv("DOCKER_HOST")); h != "" {
		return h
	}
	return client.DefaultDockerHost
}

// SetBackend sets the container backend (for testing).
func (c *ContainerRuntime) SetBackend(b ContainerBackend) {
	c.backend = b
}

// SetGPUPlatformForTest lets a mock engine model a different host OS.
// Call before SetGPUs, which filters out unsupported devices.
func (c *ContainerRuntime) SetGPUPlatformForTest(goos string) {
	c.gpuOS = goos
}

// Backend reports which engine this runtime is connected to.
func (c *ContainerRuntime) Backend() ContainerBackend {
	return c.backend
}

// SetEngine sets the detected engine identity (e.g. "docker" or "podman").
func (c *ContainerRuntime) SetEngine(e string) {
	c.engine = e
}

// Engine reports the detected engine identity behind the socket, if known.
func (c *ContainerRuntime) Engine() string {
	return c.engine
}

// SetCPUBudget gives the runtime a fixed CPU budget: a container whose unit
// the daemon gave no grant (WorkUnit.CPUGrant) is granted the whole of it.
// That is the audit runner's case, where one task runs at a time; the daemon
// grants every unit it starts.
func (c *ContainerRuntime) SetCPUBudget(cores int) {
	c.cpuGrant = staticCPUGrant(cores)
}

// SetMaxGPUVRAMPct sets the maximum GPU VRAM percentage from config.
func (c *ContainerRuntime) SetMaxGPUVRAMPct(pct int) {
	c.maxGPUVRAMPct = pct
}

// SetMemoryCeilingMB sets the memory budget container work is given: the
// volunteer's configured budget (config.ResourceLimits.MaxMemoryMB), clipped to
// the engine VM's memory less headroom where the engine runs inside a VM
// (ContainerMemoryBudgetMB, TB-63). Per-unit enforcement clamps the declared
// memory to this ceiling via BookedMemMB so enforcement matches admission (BG-16).
func (c *ContainerRuntime) SetMemoryCeilingMB(mb int) { c.memCeilingMB = mb }

// SetMemoryCeilingSource wires the daemon's live memory budget as the
// ceiling: asked at the moment a container is created, so a memory limit
// changed while the daemon runs is enforced on the next unit without a
// restart, and enforcement never drifts from what admission books (TB-79).
func (c *ContainerRuntime) SetMemoryCeilingSource(fn func() int) { c.memCeiling = fn }

// MemoryCeilingMB reports the memory budget container work is given (0 =
// unset): the live source when the daemon wired one, else the static figure.
func (c *ContainerRuntime) MemoryCeilingMB() int {
	if c.memCeiling != nil {
		return c.memCeiling()
	}
	return c.memCeilingMB
}

// SetEngineMemoryMB records the memory of the VM the engine runs inside, as
// the engine reported it (EngineInfo.MemTotalMB); 0 when the engine does not
// run inside a VM or did not report it.
func (c *ContainerRuntime) SetEngineMemoryMB(mb int) { c.engineMemMB = mb }

// EngineMemoryMB reports the memory of the VM the engine runs inside, or 0.
func (c *ContainerRuntime) EngineMemoryMB() int { return c.engineMemMB }

// SetDiskCeilingMB sets the volunteer's configured disk budget in MB
// (config.ResourceLimits.MaxDiskGB * 1024). The /work size watchdog and any
// StorageOpt quota are driven by BookedDiskMB clamped to this, never by the
// attacker-declared MaxDiskMB (BG-16c).
func (c *ContainerRuntime) SetDiskCeilingMB(mb int) { c.diskCeilingMB = mb }

// SetHardeningConfig sets the BG-13 container-hardening knobs from config: the PID
// cap, the explicit capability re-adds, and whether GPU leaves may relax the
// non-root/minimal-capability posture that CPU leaves always get.
func (c *ContainerRuntime) SetHardeningConfig(maxPids int, capAdd []string, gpuRelaxUser bool) {
	c.maxPids = maxPids
	c.capAdd = capAdd
	c.gpuRelaxUser = gpuRelaxUser
}

// defaultContainerPidsLimit is the fork-bomb PID cap used when max_pids is unset.
// Generous for compute leaves; blunts a fork bomb.
const defaultContainerPidsLimit int64 = 512

// nobodyUser is the non-root uid:gid CPU leaves run as (nobody:nogroup).
const nobodyUser = "65534:65534"

// applyHardening sets the BG-13 security posture on the container config. CPU leaves
// run fully locked down: no-new-privileges, all capabilities dropped, a read-only
// rootfs with a small writable tmpfs /tmp, a PID cap, and a non-root user. GPU
// leaves keep the structural protections (no-new-privileges, read-only rootfs, PID
// cap) but — when container_gpu_relax_user is set — leave the user and capabilities
// at the backend default, because device passthrough (/dev/nvidia*, /dev/kfd,
// /dev/dri/renderD*) commonly needs it. The relaxation is explicit and logged.
func (c *ContainerRuntime) applyHardening(cfg *ContainerConfig, wu *WorkUnit) {
	// BG-13c: the explicit ":true" form. Docker honors the bare "no-new-privileges",
	// but some Podman-compat backends are spelling-sensitive and only recognize the
	// key:value form; ":true" is accepted by both.
	cfg.SecurityOpt = []string{"no-new-privileges:true"}
	cfg.ReadonlyRootfs = true
	// A small writable tmpfs at /tmp lets images that only need scratch space run
	// under a read-only rootfs; /work and /work/checkpoint stay writable via binds.
	cfg.TmpfsMounts = map[string]string{"/tmp": "rw,noexec,nosuid,size=64m"}
	pids := int64(c.maxPids)
	if pids <= 0 {
		pids = defaultContainerPidsLimit
	}
	cfg.PidsLimit = pids

	if len(c.capAdd) > 0 {
		cfg.CapAdd = append([]string(nil), c.capAdd...)
	}

	if wu.ExecutionSpec.GPURequired && c.gpuRelaxUser {
		// GPU carve-out: keep the structural protections but leave user/caps at the
		// backend default so the device nodes stay usable.
		c.logger.Info("container hardening: GPU leaf runs with relaxed user/capabilities (container_gpu_relax_user)",
			"work_unit_id", wu.ID)
		return
	}

	// CPU leaves (and GPU leaves when the carve-out is disabled): drop every
	// capability and run as a non-root user.
	cfg.CapDrop = []string{"ALL"}
	cfg.User = nobodyUser
}

// cleanContainerPath normalizes a Linux container path (forward-slash, absolute)
// for set membership — trimming whitespace and any trailing slash. It deliberately
// does NOT use path/filepath, whose Windows behavior would corrupt a container path
// on a Windows daemon host.
func cleanContainerPath(p string) string {
	p = strings.TrimSpace(p)
	for len(p) > 1 && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

// ourMountTargets are the container paths the runtime always mounts itself (the
// /work binds and the /tmp tmpfs). A declared VOLUME at one of these is already
// backed by our mount, so it is left alone by neutralizeImageVolumes.
var ourMountTargets = map[string]bool{
	"/work/input":      true,
	"/work/output":     true,
	"/work/checkpoint": true,
	"/tmp":             true,
}

// neutralizeImageVolumes replaces every image-declared VOLUME with a bounded tmpfs
// mount (BG-13b). An image VOLUME is exempt from ReadonlyRootfs, and left alone
// Docker/OCI backs it with a writable ANONYMOUS host volume that (a) escapes the
// /work disk watchdog with unbounded writes and (b) leaks onto host storage. A
// size-bounded tmpfs over each declared path makes those writes RAM-backed and
// bounded by the container's memory cgroup (BookedMemMB) — never host disk — and
// stops the engine from creating the anonymous volume at all. Paths we already
// mount (the /work binds, /tmp) are skipped. Best-effort: an image we cannot
// inspect logs a warning and relies on RemoveVolumes at cleanup for the leak half.
func (c *ContainerRuntime) neutralizeImageVolumes(ctx context.Context, cfg *ContainerConfig, bookedMemMB int) {
	vols, err := c.dockerClient.ImageDeclaredVolumes(ctx, cfg.Image)
	if err != nil {
		c.logger.Warn("container: image inspect for declared VOLUMEs failed; disk bounding skipped (RemoveVolumes still reclaims the leak)",
			"image", cfg.Image, "error", err)
		return
	}
	if len(vols) == 0 {
		return
	}
	if cfg.TmpfsMounts == nil {
		cfg.TmpfsMounts = map[string]string{}
	}
	sizeMB := bookedMemMB
	if sizeMB <= 0 {
		sizeMB = 512
	}
	// nosuid,nodev harden the mount; no noexec, since a scratch VOLUME may legitimately
	// need to run helper binaries. The memory cgroup caps the SUM across all tmpfs
	// mounts and the process, so size= is an upper label, not the true bound.
	opts := fmt.Sprintf("rw,nosuid,nodev,size=%dm", sizeMB)
	// Only the exact read-only file binds are provided by the runtime.
	// An image declaring an ancestor directory or a sibling still needs a bound.
	bound := make(map[string]bool)
	for _, bind := range cfg.Binds {
		if srcTarget, ok := strings.CutSuffix(bind, ":ro"); ok {
			if idx := strings.LastIndex(srcTarget, ":"); idx >= 0 {
				target := srcTarget[idx+1:]
				if strings.HasPrefix(target, "/artifacts/") {
					bound[target] = true
				}
			}
		}
	}
	for _, v := range vols {
		clean := cleanContainerPath(v)
		if clean == "" || clean == "/" || ourMountTargets[clean] || bound[clean] {
			continue
		}
		if _, already := cfg.TmpfsMounts[clean]; already {
			continue
		}
		cfg.TmpfsMounts[clean] = opts
		c.logger.Info("container: neutralized image-declared VOLUME with a bounded tmpfs (BG-13b)",
			"volume", clean, "size_mb", sizeMB, "image", cfg.Image)
	}
}

// registryHostFromImage extracts the registry authority host from an OCI image
// reference, or "" when the reference uses the default public registry (no registry
// component). Mirrors the head-side validateImageRegistryHost split: the registry is
// the first '/'-separated component only when it looks like an authority (contains
// '.'/':' or is "localhost"); a plain first component is a path on the default
// registry. Any port or IPv6 brackets are stripped.
func registryHostFromImage(image string) string {
	slash := strings.IndexByte(image, '/')
	if slash < 0 {
		return ""
	}
	first := image[:slash]
	if first != "localhost" && !strings.ContainsAny(first, ".:") {
		return ""
	}
	host := first
	if h, _, err := net.SplitHostPort(first); err == nil {
		host = h
	} else if strings.HasPrefix(first, "[") && strings.HasSuffix(first, "]") {
		host = first[1 : len(first)-1]
	}
	return host
}

// screenImageRegistry refuses an image pull whose registry authority is an internal
// address (BG-14d). An IP-literal registry is screened directly against netguard; a
// registry hostname is resolved and every returned IP screened. A hostname we cannot
// resolve is allowed through (the engine's own pull will fail if it is truly
// unreachable) — the concrete literal-metadata-IP attack is closed deterministically.
// localhost is refused. Best-effort DNS still leaves a TOCTOU/rebinding gap versus the
// engine's own resolution; the head-side registry screen is the companion layer.
func screenImageRegistry(ctx context.Context, image string) error {
	host := registryHostFromImage(image)
	if host == "" {
		return nil
	}
	if host == "localhost" {
		return fmt.Errorf("refusing image pull: registry host %q is internal", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if reason := netguard.DisallowedIPReason(ip); reason != "" {
			return fmt.Errorf("refusing image pull: registry %s is an internal address (%s)", ip, reason)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil // transient/unresolvable: let the engine attempt and fail
	}
	for _, ipa := range ips {
		if reason := netguard.DisallowedIPReason(ipa.IP); reason != "" {
			return fmt.Errorf("refusing image pull: registry %q resolves to an internal address %s (%s)", host, ipa.IP, reason)
		}
	}
	return nil
}

// Name returns "container".
func (c *ContainerRuntime) Name() string { return RuntimeContainer }

// Client returns the underlying DockerClient for suspend/resume operations.
func (c *ContainerRuntime) Client() DockerClient { return c.dockerClient }

// EngineSocket reports where this runtime reaches its engine's API (a Unix
// socket path, a Windows named pipe, or the Docker host string), for outage
// reporting; empty for a runtime built without a detector.
func (c *ContainerRuntime) EngineSocket() string { return c.engineSocket }

// CanHandle returns true if the spec has an OCI image reference.
func (c *ContainerRuntime) CanHandle(spec *ExecutionSpec) bool {
	return spec != nil && spec.Image != ""
}

// Prepare verifies Docker availability, creates work directories, writes input files,
// and pulls the container image if not locally cached.
func (c *ContainerRuntime) Prepare(ctx context.Context, wu *WorkUnit) (*PrepareResult, error) {
	// SECURITY (H2): defense-in-depth — wu.ID is the trailing component of workDir
	// below, and the resulting input/output dirs are bind-mounted into the
	// container. Reject non-UUID IDs before building any path so a malicious head
	// can't escape c.dataDir or mount an arbitrary host directory.
	if err := ValidateWorkUnitID(wu.ID); err != nil {
		c.logger.Warn("container.Prepare: rejecting work unit with invalid ID", "work_unit_id", wu.ID, "error", err)
		return nil, err
	}

	// Verify the engine is accessible. A ping that fails is an engine OUTAGE,
	// not this unit's failure: it is reported as such so the daemon returns the
	// unit un-run and takes the runtime out of service instead of billing the
	// abandon and counting it toward the prepare breaker (TB-80).
	if err := c.dockerClient.Ping(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("docker is not available: %w", err)
		}
		return nil, c.engineUnreachable(err)
	}

	// Create work directory structure. The checkpoint dir is bind-mounted rw into the
	// container at /work/checkpoint and archived/restored by the checkpoint manager.
	workDir := filepath.Join(c.dataDir, "container-work", wu.ID)
	inputDir := filepath.Join(workDir, "input")
	outputDir := filepath.Join(workDir, "output")
	checkpointDir := filepath.Join(workDir, "checkpoint")
	for _, dir := range []string{inputDir, outputDir, checkpointDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create work dir: %w", err)
		}
	}
	// The hardened container runs as nobody (65534:65534, applyHardening), but these
	// bind sources are created owned by the volunteer's own uid — 0o755 leaves the
	// leaf's final output write failing with EACCES on rootless podman AND rootful
	// engines alike, so every real CPU container unit exited 1. Make the two rw bind
	// dirs world-writable; a host-side chown to the sandbox uid is not portable
	// (rootless engines remap uids, Windows/macOS binds cross a VM share). The
	// data dir's own 0o700 keeps other host users out of the tree, and the dirs
	// are per-unit and removed at Cleanup.
	if err := makeSandboxWritable(outputDir, checkpointDir); err != nil {
		return nil, err
	}

	// Write input data (inline or external download).
	inputs, err := stageTaskInputs(inputDir, wu)
	if err != nil {
		return nil, err
	}
	defer inputs.cleanup(c.logger)
	if len(wu.InputData) > 0 {
		if err := os.WriteFile(inputs.path("input.dat"), wu.InputData, 0o644); err != nil {
			return nil, fmt.Errorf("write input data: %w", err)
		}
	} else if wu.InputDataURL != "" {
		// SECURITY (BG-14, design finding #3): the container input path must use the
		// runtime's netguard-guarded client — the default-image SSRF surface — not an
		// unscreened default client. Passing c.httpClient routes it through the same
		// dial screen as every other fetch (and is the test seam).
		data, _, err := DownloadExternalDataWithClient(ctx, artifactClientForUnit(c.httpClient, wu, c.logger), wu.InputDataURL, DefaultMaxDownloadBytes)
		if err != nil {
			return nil, fmt.Errorf("download input data: %w", err)
		}
		if err := os.WriteFile(inputs.path("input.dat"), data, 0o644); err != nil {
			return nil, fmt.Errorf("write downloaded input data: %w", err)
		}
	}

	// Write parameters JSON.
	if wu.ParametersJSON != "" {
		if err := os.WriteFile(inputs.path("parameters.json"), []byte(wu.ParametersJSON), 0o644); err != nil {
			return nil, fmt.Errorf("write parameters: %w", err)
		}
	}

	// Pull policy (TODO #38): make sure we run the artifact the head actually points
	// at, not a staler cached copy under the same tag.
	//
	//   * Digest-pinned ref (…@sha256:…): content-addressed and immutable, so a copy
	//     already present is provably the right bytes — pull only on a cache miss. A
	//     new version means a NEW digest -> new ref -> miss -> pull. This is the
	//     recommended path (the head's publish lint pushes container leaves to digests).
	//   * Tag ref (which MAY be mutable, e.g. a re-pushed :latest — the exact footgun
	//     behind #38): attempt a pull so a re-pushed tag is refreshed. If the pull
	//     fails but we already hold the image, fall back to the cached copy so a
	//     registry outage can't break an otherwise-runnable unit.
	image := wu.ExecutionSpec.Image
	exists, err := c.dockerClient.ImageExists(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("check image: %w", err)
	}
	// SECURITY (BG-14d): a pull egresses through the Docker/Podman engine, OUTSIDE the
	// daemon's netguard dial screen, so an image reference naming an internal registry
	// (e.g. 169.254.169.254/repo) would let the engine reach cloud metadata / loopback.
	// Screen the registry host before any pull. A cached image that needs no pull
	// performs no egress and is not re-screened. This is the load-bearing daemon layer
	// (a malicious head can hand any image directly, bypassing the head-side screen).
	needPull := !(strings.Contains(image, "@sha256:") && exists)
	if needPull {
		if err := screenImageRegistry(ctx, image); err != nil {
			return nil, err
		}
	}
	pulled := false
	if strings.Contains(image, "@sha256:") {
		if !exists {
			if err := c.dockerClient.ImagePull(ctx, image); err != nil {
				if isEngineConnectionError(err) {
					return nil, c.engineUnreachable(err)
				}
				return nil, interpretPullError(c.backend, image, err)
			}
			pulled = true
		}
	} else {
		if err := c.dockerClient.ImagePull(ctx, image); err != nil {
			if isEngineConnectionError(err) {
				return nil, c.engineUnreachable(err)
			}
			if !exists {
				return nil, interpretPullError(c.backend, image, err)
			}
			c.logger.Warn("container.Prepare: image pull failed; using cached image",
				"image", image, "error", err)
		} else {
			pulled = true
		}
	}

	// After a fresh pull, reap superseded cached copies of the same repository so
	// a re-pushed mutable tag (or a new digest) does not leave orphaned images
	// consuming the volunteer's disk allowance until the disk gate trips (#60 —
	// the disk-reclamation companion to #38's artifact-freshness work).
	// Best-effort and runtime-only; never blocks compute.
	if pulled {
		c.reapStaleImages(ctx, image)
	}

	result := &PrepareResult{WorkDir: workDir}

	// Download and verify shared files by digest
	// once into {dataDir}/cache/artifacts/<sha256>, shared across work units and leaves.
	if len(wu.ExecutionSpec.SharedArtifacts) > 0 {
		_, err := prepareSharedArtifacts(ctx, wu, c.dataDir, artifactClientForUnit(c.httpClient, wu, c.logger), c.logger, c.artifactBudget)
		if err != nil {
			return nil, fmt.Errorf("prepare shared artifacts: %w", err)
		}
	}

	if err := inputs.install(); err != nil {
		return nil, err
	}

	// Download and extract viz bundle if present. Viz is a dashboard-only concern
	// (the container never reads it); a bad/missing bundle must NEVER block compute,
	// so we warn and continue without it. See TODO #39.
	vizPath, err := PrepareVizBundle(ctx, c.dataDir, workDir, &wu.ExecutionSpec, artifactClientForUnit(c.httpClient, wu, c.logger), c.logger)
	if err != nil {
		c.logger.Warn("container.Prepare: viz bundle prep failed; continuing without viz (compute unaffected)",
			"work_unit_id", wu.ID, "error", err)
		vizPath = ""
	}
	result.VizBundlePath = vizPath

	return result, nil
}

// diskExhaustionSignatures are substrings (lowercased) that indicate an image
// pull failed because the backend ran out of disk space.
var diskExhaustionSignatures = []string{
	"no space left on device",
	"enospc",
	"not enough space",
	"insufficient disk",
	"out of disk",
	"write: no space",
}

// interpretPullError turns a raw image-pull failure into an actionable error.
// Disk-exhaustion failures are the common mode for large-image leaves (some
// ship tens of GB), so when one is detected we explain the likely cause and
// where to free space — the backend's image storage, which on Windows/macOS is
// a VM disk (Podman machine) or the Docker Desktop WSL2/host volume, not the
// directory the leaf's work lives in. Other failures are wrapped unchanged.
func interpretPullError(backend ContainerBackend, image string, err error) error {
	if err == nil {
		return nil
	}
	if !isDiskExhaustionError(err) {
		return fmt.Errorf("pull image %q: %w", image, err)
	}

	location := "the container backend's image storage"
	switch backend {
	case BackendPodman:
		location = "the Podman machine's disk (on Windows/macOS this is a VM; on Linux it is the host filesystem)"
	case BackendDocker:
		location = "Docker's image store (on Linux this is /var/lib/docker, or the containerd root such as /var/lib/containerd when Docker uses the containerd snapshotter; on Windows/macOS it is the Docker Desktop WSL2/VM disk on the system drive)"
	}

	return fmt.Errorf("pull image %q failed: out of disk space on %s. "+
		"Large leaves can need 100+ GB free to pull and unpack their image — "+
		"free up space (or move the backend's storage to a larger drive) and retry: %w",
		image, location, err)
}

// isDiskExhaustionError reports whether err looks like a disk-space failure.
func isDiskExhaustionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, sig := range diskExhaustionSignatures {
		if strings.Contains(msg, sig) {
			return true
		}
	}
	return false
}

// Execute runs the work unit in a Docker container and returns results.
func (c *ContainerRuntime) Execute(ctx context.Context, wu *WorkUnit, prep *PrepareResult) (*ExecutionResult, error) {
	// The slot reserved its GPU before StartWork. Recovery downloads
	// share the same deadline as the container itself.
	if wu.DeadlineSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(wu.DeadlineSeconds)*time.Second)
		defer cancel()
	}
	// A container a previous session left for this unit, reported running by
	// ResumeWorkUnitContainer: supervise it instead of starting a second one.
	if prep.OrphanContainerID != "" {
		return c.adoptContainer(ctx, wu, prep)
	}

	c.logger.Info("executing work unit", "work_unit_id", wu.ID, "leaf_id", wu.LeafID, "runtime", wu.Runtime)

	inputDir := filepath.Join(prep.WorkDir, "input")
	outputDir := filepath.Join(prep.WorkDir, "output")
	// Checkpoint dir, bind-mounted rw at /work/checkpoint. Recreated here (not just in
	// Prepare) so it exists for a resumed unit, where Execute runs without Prepare but
	// the work dir was preserved.
	checkpointDir := filepath.Join(prep.WorkDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0o755); err != nil {
		return nil, fmt.Errorf("create checkpoint dir: %w", err)
	}
	// Same sandbox-writability contract as Prepare (see there): the hardened
	// container's nobody user must be able to write both rw bind dirs, including
	// on the resumed-unit path that reaches Execute without a fresh Prepare.
	if err := makeSandboxWritable(outputDir, checkpointDir); err != nil {
		return nil, err
	}

	// The CPU this task is given: the grant the daemon decided for its unit,
	// read once here so the quota enforced and the figure the task is told
	// agree.
	cpu := grantFor(wu, c.cpuGrant)

	// Build environment variables.
	env := make([]string, 0, len(wu.EnvVars)+14)
	for k, v := range wu.EnvVars {
		env = append(env, k+"="+v)
	}
	env = append(env,
		"LETTUCE_WORK_UNIT_ID="+wu.ID,
		"LETTUCE_INPUT_DIR=/work/input",
		"LETTUCE_OUTPUT_DIR=/work/output",
		"LETTUCE_PARAMETERS_FILE=/work/input/parameters.json",
		"LETTUCE_PROGRESS_FILE=/work/output/progress.txt",
		"LETTUCE_CHECKPOINT_DIR=/work/checkpoint",
		"LETTUCE_CHECKPOINT_FILE=/work/checkpoint/checkpoint.dat",
	)
	// Tell the task its CPU grant (LETTUCE_CPU_LIMIT and the thread-pool
	// knobs), so it sizes its workers to what it was given rather than to the
	// CPUs it can see — inside a container that is every CPU of the machine.
	env = append(env, cpu.Env()...)

	// Resolve external shared_artifacts for read-only /artifacts/<name> bind mounts.
	var artifactBinds []string
	if len(wu.ExecutionSpec.SharedArtifacts) > 0 {
		paths, err := executionArtifacts(ctx, wu, c.dataDir, artifactClientForUnit(c.httpClient, wu, c.logger), c.logger, c.artifactBudget)
		if err != nil {
			return nil, err
		}
		exposed := make(map[string]string, len(paths))
		for _, art := range wu.ExecutionSpec.SharedArtifacts {
			target := "/artifacts/" + art.Name
			artifactBinds = append(artifactBinds, paths[art.Name]+":"+target+":ro")
			exposed[art.Name] = target
		}
		vars, err := sharedArtifactEnv("/artifacts", exposed)
		if err != nil {
			return nil, err
		}
		env = append(env, vars...)
	}

	// GPU passthrough.
	var device gpuDevice
	if wu.ExecutionSpec.GPURequired {
		var err error
		var release func()
		device, release, err = c.gpuPool.executionDevice(ctx, RuntimeContainer, wu, prep)
		if err != nil {
			c.logger.Warn("cannot assign container GPU", "work_unit_id", wu.ID, "error", err)
			return nil, err
		}
		defer release()
		selectedGPU := device.card

		// Give the workload the same per-device budget used for placement.
		pct := selectedGPU.MaxVRAMPct
		if pct == 0 {
			pct = c.maxGPUVRAMPct
		}
		if pct > 0 && selectedGPU.VRAMMB > 0 {
			allowedVRAMMB := int64(pct) * int64(selectedGPU.VRAMMB) / 100
			env = append(env,
				fmt.Sprintf("LETTUCE_GPU_VRAM_LIMIT_MB=%d", allowedVRAMMB),
			)
		}

		env = append(env,
			"LETTUCE_GPU_ENABLED=true",
			"LETTUCE_GPU_VENDOR="+selectedGPU.Vendor,
		)
	}

	// Compute resource limits. SECURITY (BG-16): the memory ceiling is BookedMemMB, so
	// a declared 0 is bounded to the per-task default (never Docker's unlimited-0) and
	// a huge declaration is clamped to the volunteer's configured budget. The container
	// can therefore never exceed what admission booked for it.
	bookedMemMB := BookedMemMB(int(wu.ExecutionSpec.MaxMemoryMB), c.MemoryCeilingMB())
	memoryBytes := int64(bookedMemMB) * 1024 * 1024

	// The CPU quota is this task's grant, not the whole budget: every
	// container used to be given max_cpu_cores of its own, so N running
	// containers could use N times the limit. The grant is fixed for the run.
	cpuQuota, cpuPeriod := CFSQuota(cpu.Cores)

	// Network mode.
	networkMode := "none"
	if wu.ExecutionSpec.NetworkAccess {
		networkMode = "bridge"
	}

	binds := []string{
		inputDir + ":/work/input:ro",
		outputDir + ":/work/output",
		checkpointDir + ":/work/checkpoint",
	}
	binds = append(binds, artifactBinds...)

	cfg := &ContainerConfig{
		Image:       wu.ExecutionSpec.Image,
		Env:         env,
		WorkDir:     "/work",
		Backend:     c.backend,
		Engine:      c.engine,
		Binds:       binds,
		MemoryBytes: memoryBytes,
		CPUQuota:    cpuQuota,
		CPUPeriod:   cpuPeriod,
		CPUShares:   LowestCPUShares,
		NetworkMode: networkMode,
		Labels: map[string]string{
			WorkUnitIDLabel:   wu.ID,
			"lettuce.leaf-id": wu.LeafID,
			DataDirLabel:      c.dataDir,
		},
	}

	// SECURITY (BG-13): apply the hardened container posture (no-new-privileges,
	// dropped capabilities, read-only rootfs + tmpfs /tmp, PID cap, non-root user),
	// with the GPU carve-out for leaves that need device passthrough.
	c.applyHardening(cfg, wu)

	// SECURITY (BG-13b): replace any image-declared VOLUME with a bounded tmpfs so it
	// cannot open a writable, host-backed path that escapes ReadonlyRootfs and the
	// /work disk watchdog. Uses the same bookedMemMB ceiling as the memory limit.
	c.neutralizeImageVolumes(ctx, cfg, bookedMemMB)

	// Configure GPU device passthrough on the container.
	if selectedGPU := device.card; selectedGPU != nil {
		cfg.Labels[gpuDeviceLabel] = selectedGPU.DeviceID
		cfg.Labels[gpuGrantLabel] = strconv.FormatInt(selectedGPU.allowedVRAMMB(), 10)
		gpuDeviceIdx := selectedGPU.VendorIndex
		switch selectedGPU.Vendor {
		case "nvidia":
			cfg.GPUDeviceIDs = []string{strconv.Itoa(gpuDeviceIdx)}
			// Restrict visible GPUs via NVIDIA_VISIBLE_DEVICES for VRAM isolation.
			cfg.Env = append(cfg.Env,
				"NVIDIA_VISIBLE_DEVICES="+strconv.Itoa(gpuDeviceIdx),
			)
		case "amd":
			renderDev := device.renderNode
			cfg.DeviceMappings = []DeviceMapping{
				{PathOnHost: renderDev, PathInContainer: renderDev, Permissions: "rwm"},
				{PathOnHost: "/dev/kfd", PathInContainer: "/dev/kfd", Permissions: "rwm"},
			}
		}
	}

	// A container of this unit from a previous session — one the relaunch could
	// not adopt, or a stop the engine never confirmed — would run beside the new
	// one on the same work dir, holding its memory (TB-74): make the new
	// container the unit's only one.
	if n := c.RemoveWorkUnitContainers(ctx, wu.ID, ""); n > 0 {
		c.logger.Info("removed leftover containers of this unit before starting a new one", "work_unit_id", wu.ID, "removed", n)
	}

	// Verifying cached bytes can itself exhaust a short deadline.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("execution stopped before container creation: %w", err)
	}
	// Create container.
	containerID, err := c.dockerClient.ContainerCreate(ctx, cfg)
	if err != nil {
		if isEngineConnectionError(err) {
			// The engine is gone, not the unit: reported as an outage so the
			// daemon pauses container work instead of blaming the leaf (TB-80).
			c.logger.Warn("container create failed: the engine did not answer", "work_unit_id", wu.ID, "image", cfg.Image, "backend", c.backend, "socket", c.engineSocket, "error", err)
			return nil, c.engineUnreachable(fmt.Errorf("create container: %w", err))
		}
		c.logger.Error("container create failed", "work_unit_id", wu.ID, "image", cfg.Image, "backend", c.backend, "error", err)
		return nil, fmt.Errorf("create container: %w", err)
	}

	// Best-effort removal when done.
	defer c.removeContainer(wu, containerID)

	// Start container.
	if err := c.dockerClient.ContainerStart(ctx, containerID); err != nil {
		c.logger.Error("container start failed", "work_unit_id", wu.ID, "container", containerID, "image", cfg.Image, "backend", c.backend, "error", err)
		return nil, c.classifyEngineError(fmt.Errorf("start container: %w", err))
	}

	result, err := c.runContainer(ctx, wu, prep, containerID, device.card, false)
	if result != nil {
		// The limit this container was created with: a kill is explained by
		// it, even if the budget changed while the container ran.
		result.MemoryLimitMB = bookedMemMB
	}
	return result, err
}

// removeContainer is the best-effort removal every started container of a
// unit gets when its supervision ends (deferred by Execute and adoptContainer).
// Skipped only by a quit that suspended the unit, which exits the process
// without running defers on purpose so the paused container survives.
func (c *ContainerRuntime) removeContainer(wu *WorkUnit, containerID string) {
	if rmErr := c.dockerClient.ContainerRemove(context.Background(), containerID); rmErr != nil {
		c.logger.Warn("failed to remove container", "container", containerID, "error", rmErr)
		if wu.ExecutionSpec.GPURequired && !c.confirmStopped(context.Background(), containerID, rmErr) {
			c.deferGPUCleanup(wu.ID)
		}
	}
}

// adoptContainer supervises a container a previous session left for this unit
// — paused at quit and unpaused again by ResumeWorkUnitContainer, or still
// running after a crash — to completion, in place of creating a new one. The
// work dir was preserved, so the container's binds are still in place. This is
// the container analogue of the daemon's orphan-PID resume; before it, every
// resume of a container unit re-ran it from scratch beside the frozen twin
// (TB-74).
func (c *ContainerRuntime) adoptContainer(ctx context.Context, wu *WorkUnit, prep *PrepareResult) (*ExecutionResult, error) {
	containerID := prep.OrphanContainerID
	c.logger.Info("adopting the unit's container from the previous session",
		"work_unit_id", wu.ID, "leaf_id", wu.LeafID, "container", shortImageID(containerID))

	// Any other container of this unit is a leftover twin (TB-74).
	if n := c.RemoveWorkUnitContainers(ctx, wu.ID, containerID); n > 0 {
		c.logger.Info("removed leftover twins of the adopted container", "work_unit_id", wu.ID, "removed", n)
	}
	device := c.gpuPool.assigned(wu.ID)
	if device.card != nil {
		defer c.gpuPool.release(wu.ID)
	}
	defer c.removeContainer(wu, containerID)
	if wu.ExecutionSpec.GPURequired && device.card == nil {
		return nil, fmt.Errorf("could not recover the container's GPU reservation")
	}
	return c.runContainer(ctx, wu, prep, containerID, device.card, true)
}

// runContainer supervises a started container of the unit to completion —
// the deadline, the /work disk watchdog, GPU and CPU/memory metrics, the
// graceful stop on cancellation, log capture and the output read — and is
// shared by Execute (a container it just created) and adoptContainer (one a
// previous session left running, adopted true). selectedGPU may be nil.
func (c *ContainerRuntime) runContainer(ctx context.Context, wu *WorkUnit, prep *PrepareResult, containerID string, selectedGPU *GpuDetectionResult, adopted bool) (*ExecutionResult, error) {
	outputDir := filepath.Join(prep.WorkDir, "output")
	checkpointDir := filepath.Join(prep.WorkDir, "checkpoint")

	// Notify caller of container ID for suspend/resume support.
	if prep.ContainerIDCallback != nil {
		prep.ContainerIDCallback(containerID)
	}

	// Start GPU metrics collection.
	var gpuExecMetrics *GPUExecutionMetrics
	var gpuMetricsCancel context.CancelFunc
	var gpuMetricsDone chan struct{}
	if selectedGPU != nil {
		gpuCollector := NewGPUMetricsCollector(selectedGPU.Vendor, selectedGPU.VendorIndex, c.logger)
		var gpuMetricsCtx context.Context
		gpuMetricsCtx, gpuMetricsCancel = context.WithCancel(ctx)
		gpuMetricsDone = make(chan struct{})
		go func() {
			gpuExecMetrics = gpuCollector.CollectDuringExecution(gpuMetricsCtx, 5*time.Second)
			if gpuExecMetrics.GPUModel == "" {
				gpuExecMetrics.GPUModel = selectedGPU.Model
			}
			close(gpuMetricsDone)
		}()
	}

	// CPU time and peak memory, read while the container runs: the engine
	// reports neither once it has exited.
	usage := &containerUsage{}
	if adopted {
		// An adopted container's counters include the time it ran in the
		// previous session, and this run's wall clock starts now.
		base, err := c.readContainerUsage(ctx, containerID)
		if err != nil {
			c.logger.Info("could not read the adopted container's CPU time so far; this run's CPU time will not be reported",
				"work_unit_id", wu.ID, "container", shortImageID(containerID), "error", err)
		}
		usage.setBaseline(base)
	}
	stopUsage := c.startContainerUsageSampler(ctx, containerID, usage)
	defer stopUsage()

	startTime := time.Now()

	// BG-16c: bound /work growth at bookedDiskMB — the volunteer's configured disk
	// ceiling — never at the attacker-declared MaxDiskMB (which the head accepts with
	// no upper clamp). On overshoot, stop the container and fail the unit at the
	// config ceiling. The watchdog polls, so a unit can overshoot by up to one
	// interval's writes before termination — bounded, not zero.
	bookedDiskMB := BookedDiskMB(int(wu.ExecutionSpec.MaxDiskMB), c.diskCeilingMB)
	var diskExceeded atomic.Bool
	stopWatchdog := startDiskWatchdog(ctx, int64(bookedDiskMB)*1024*1024,
		[]string{outputDir, checkpointDir}, func(size int64) {
			diskExceeded.Store(true)
			c.logger.Warn("disk watchdog: /work exceeded booked disk budget; stopping container",
				"work_unit_id", wu.ID, "size_bytes", size, "booked_disk_mb", bookedDiskMB)
			stopCtx, stopCancel := context.WithTimeout(context.Background(), gracefulShutdownGrace+5*time.Second)
			defer stopCancel()
			if stopErr := c.dockerClient.ContainerStop(stopCtx, containerID, gracefulShutdownGrace); stopErr != nil {
				c.logger.Warn("disk watchdog: container stop failed", "work_unit_id", wu.ID, "container", containerID, "error", stopErr)
			}
		})
	defer stopWatchdog()

	// Wait for container to exit.
	exitCode, err := c.dockerClient.ContainerWait(ctx, containerID)
	wallClock := time.Since(startTime)
	stopUsage()

	// Stop GPU metrics collection.
	if gpuMetricsCancel != nil {
		gpuMetricsCancel()
		<-gpuMetricsDone
	}

	// If the disk watchdog stopped the container, the unit failed its disk budget.
	if diskExceeded.Load() {
		return nil, fmt.Errorf("work unit terminated: exceeded disk budget of %d MB", bookedDiskMB)
	}

	if err != nil {
		if ctx.Err() != nil {
			// Cancelled (graceful stop) or deadline: stop the container with a grace
			// period so its entrypoint receives a termination signal and can flush a
			// final checkpoint before being killed. Detached context — ctx is done.
			stopCtx, stopCancel := context.WithTimeout(context.Background(), gracefulShutdownGrace+5*time.Second)
			// The cancellation can land mid-pause (the daemon suspends container
			// units with `docker pause`). A paused container cannot take the TERM:
			// podman refuses the stop outright ("container state improper") and the
			// unit dies frozen under the deferred force-remove, its grace window
			// silently defeated (TB-29). Unpause first, best-effort — "not paused"
			// is the normal case and not worth a log line.
			if unpauseErr := c.dockerClient.ContainerUnpause(stopCtx, containerID); unpauseErr == nil {
				c.logger.Info("unpaused container for graceful stop", "work_unit_id", wu.ID, "container", containerID)
			}
			if stopErr := c.dockerClient.ContainerStop(stopCtx, containerID, gracefulShutdownGrace); stopErr != nil {
				c.logger.Warn("graceful container stop failed", "work_unit_id", wu.ID, "container", containerID, "error", stopErr)
			}
			stopCancel()
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, fmt.Errorf("execution cancelled: %w", ctx.Err())
			}
			return nil, fmt.Errorf("execution deadline exceeded: %w", ctx.Err())
		}
		// An engine that died under a running container drops the wait: an
		// outage, not the unit's exit (TB-80).
		return nil, c.classifyEngineError(fmt.Errorf("container wait: %w", err))
	}

	// Capture logs to execution.log (capped at 10 MB).
	c.captureContainerLogs(ctx, containerID, prep.WorkDir)

	// Surface the failure reason on a non-zero exit: the exit code alone told a
	// leaf author nothing (the PB-23 permission failures were invisible for
	// exactly this reason). The full stdout/stderr stays in execution.log; the
	// WARN carries a bounded tail of it.
	if exitCode != 0 {
		c.logger.Warn("container exited non-zero",
			"work_unit_id", wu.ID,
			"exit_code", int(exitCode),
			"log_tail", ExecutionLogTail(prep.WorkDir),
			"log_path", ExecutionLogPath(prep.WorkDir),
		)
	}

	// Read output.
	outputData, err := c.readOutput(outputDir)
	if err != nil {
		return nil, fmt.Errorf("read output: %w", err)
	}

	// Build metrics.
	metrics := c.buildMetrics(usage, wallClock)

	// Merge GPU metrics.
	if gpuExecMetrics != nil {
		metrics.GPUSeconds = gpuExecMetrics.GPUSeconds
		metrics.GPUModel = gpuExecMetrics.GPUModel
		metrics.GPUVRAMUsedMB = int32(gpuExecMetrics.PeakVRAMMB)
	}

	c.logger.Info("execution finished", "work_unit_id", wu.ID, "exit_code", int(exitCode), "wall_clock_s", wallClock.Seconds())

	return &ExecutionResult{
		OutputData:     outputData,
		OutputChecksum: checksumSHA256(outputData),
		ExitCode:       int(exitCode),
		Metrics:        metrics,
	}, nil
}

// makeSandboxWritable makes the given rw bind-source directories writable by the
// hardened container's non-root user (nobody, 65534:65534). Explicit os.Chmod
// after MkdirAll so the process umask cannot narrow the mode. World-writable is
// deliberate: chown-to-sandbox-uid is not portable (rootless engines remap uids;
// Windows/macOS binds cross a VM share), while the 0o700 data dir above these
// keeps other host users away from the whole tree.
func makeSandboxWritable(dirs ...string) error {
	for _, dir := range dirs {
		if err := os.Chmod(dir, 0o777); err != nil {
			return fmt.Errorf("make %s writable for the container user: %w", dir, err)
		}
	}
	return nil
}

// Cleanup removes the work directory. Docker images are preserved for caching.
func (c *ContainerRuntime) Cleanup(prep *PrepareResult) error {
	if prep == nil || prep.WorkDir == "" {
		return nil
	}
	return os.RemoveAll(prep.WorkDir)
}

// captureContainerLogs writes container stdout/stderr to execution.log capped at 10 MB.
//
// The engine's log stream is MULTIPLEXED (the container runs without a TTY, so
// Docker/Podman frame stdout and stderr with 8-byte stream headers). It must be
// demultiplexed before writing — a raw copy lands frame-header bytes in
// execution.log and in the non-zero-exit WARN tail built from it, garbling what
// a leaf author reads (PB-32). Both demuxed streams interleave into the one
// file, preserving output order.
func (c *ContainerRuntime) captureContainerLogs(ctx context.Context, containerID, workDir string) {
	logReader, err := c.dockerClient.ContainerLogs(ctx, containerID)
	if err != nil {
		c.logger.Warn("failed to get container logs", "error", err)
		return
	}
	defer logReader.Close()

	logPath := ExecutionLogPath(workDir)
	logFile, err := os.Create(logPath)
	if err != nil {
		c.logger.Warn("failed to create execution log", "error", err)
		return
	}
	defer logFile.Close()

	// The cap bounds the multiplexed input; truncating mid-frame makes StdCopy
	// return an error after flushing every complete frame, which is exactly the
	// best-effort behavior wanted here.
	const maxLogSize = 10 * 1024 * 1024
	if _, err := stdcopy.StdCopy(logFile, logFile, io.LimitReader(logReader, maxLogSize)); err != nil {
		c.logger.Debug("container log stream ended irregularly (truncated frame or non-multiplexed stream)", "error", err)
	}
}

// readOutput reads output.dat from the output directory. If output.dat doesn't
// exist, it reads the first regular file in the output directory.
//
// SECURITY (BG-15): reads go through readRegularNoFollow, which refuses any entry
// that is not a regular file — above all a symlink. A container that writes
// output.dat as a symlink to the volunteer's signing key (the /work/output bind is
// host-backed) therefore exfiltrates nothing; the link is skipped, on the primary
// read AND every fallback entry.
func (c *ContainerRuntime) readOutput(outputDir string) ([]byte, error) {
	outputPath := filepath.Join(outputDir, "output.dat")
	if data, err := readRegularNoFollow(outputPath); err == nil {
		return data, nil
	}

	// Fallback: read the first regular file in the output directory (never
	// descending into subdirectories, and never following a symlinked entry).
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return nil, nil // empty output
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := readRegularNoFollow(filepath.Join(outputDir, entry.Name()))
		if err != nil {
			continue
		}
		return data, nil
	}

	return nil, nil
}

// buildMetrics maps a run's container usage readings to ExecutionMetrics. A
// figure the engine never gave is left 0 rather than made up: CPU time and
// cores when the run's CPU was not measured, the peak memory when no reading
// arrived.
func (c *ContainerRuntime) buildMetrics(usage *containerUsage, wallClock time.Duration) ExecutionMetrics {
	metrics := ExecutionMetrics{
		WallClockSeconds: int64(math.Ceil(wallClock.Seconds())),
	}

	if usage == nil {
		return metrics
	}

	metrics.PeakMemoryMB = int32(usage.peakMemory() / (1024 * 1024))

	user, kernel, measured := usage.cpu()
	if !measured {
		return metrics
	}
	metrics.CPUSecondsUser = float64(user) / 1e9
	metrics.CPUSecondsSystem = float64(kernel) / 1e9

	// Estimate CPU cores used from total CPU time / wall clock.
	totalCPU := metrics.CPUSecondsUser + metrics.CPUSecondsSystem
	if wallClock.Seconds() > 0 && totalCPU > 0 {
		metrics.CPUCoresUsed = int32(math.Ceil(totalCPU / wallClock.Seconds()))
	}
	if metrics.CPUCoresUsed < 1 {
		metrics.CPUCoresUsed = 1
	}

	return metrics
}
