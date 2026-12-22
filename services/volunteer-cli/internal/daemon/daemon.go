package daemon

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/client"
	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/identity"
	"github.com/lettuce-compute/volunteer-cli/internal/netlimit"
	"github.com/lettuce-compute/volunteer-cli/internal/resource"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// WorkClient defines the gRPC operations the daemon needs from the server.
type WorkClient interface {
	RequestWorkUnit(ctx context.Context, req *lettucev1.RequestWorkUnitRequest) (*lettucev1.RequestWorkUnitResponse, error)
	SubmitResult(ctx context.Context, req *lettucev1.SubmitResultRequest) (*lettucev1.SubmitResultResponse, error)
	// StartWork run-starts a buffered reserved unit (QUEUED -> ASSIGNED) when a slot
	// begins executing it. It replaces the removed per-task Heartbeat RPC; liveness
	// is deadline-based.
	StartWork(ctx context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error)
	SaveCheckpoint(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error)
	GetCheckpoint(ctx context.Context, req *lettucev1.GetCheckpointRequest) (*lettucev1.GetCheckpointResponse, error)
	GetHeadInfo(ctx context.Context, req *lettucev1.GetHeadInfoRequest) (*lettucev1.GetHeadInfoResponse, error)
	AbandonWorkUnit(ctx context.Context, req *lettucev1.AbandonWorkUnitRequest) (*lettucev1.AbandonWorkUnitResponse, error)
	// GetMyContribution returns the authenticated account's own credit (across all
	// leaves and machines) from this head. Used by the management bridge to surface
	// authoritative head credit instead of the local history.jsonl proxy.
	GetMyContribution(ctx context.Context, req *lettucev1.GetMyContributionRequest) (*lettucev1.GetMyContributionResponse, error)
	Close() error
}

// registerClient is the subset of a head client the work-path self-heal needs. The
// production client (*client.Client) implements it; keeping it a separate narrow
// interface (rather than widening WorkClient) means the many WorkClient mocks need not
// grow a RegisterVolunteer method just to compile.
type registerClient interface {
	RegisterVolunteer(ctx context.Context, req *lettucev1.RegisterVolunteerRequest) (*lettucev1.RegisterVolunteerResponse, error)
}

// reRegisterHost re-registers this machine against one head after a host-unknown
// work-path refusal (BG-25 self-heal). It registers with an EMPTY host id so the head
// mints a fresh one (discarding the refused id), persists exactly what the head returns
// (empty => run host-less), and returns the new id. Re-registration of the existing
// account key is an UPDATE branch, so it never trips registration proof-of-work — no
// solver needed here. It is wired into the Fetcher as reRegisterFn.
func (d *Daemon) reRegisterHost(ctx context.Context, head *ServerConnection) (string, error) {
	rc, ok := head.Client.(registerClient)
	if !ok {
		return "", fmt.Errorf("head client does not support re-registration")
	}
	// Host id "": discard the refused id — empty => the head mints a fresh one.
	req := client.BuildRegistrationRequest(d.pubKey, "", d.clientVersion, d.advertisedHardware(), d.cfg, d.advertisedRuntimesFor(head.Config)...)
	resp, err := rc.RegisterVolunteer(ctx, req)
	if err != nil {
		return "", err
	}
	if d.hostIDStore != nil {
		key := head.Config.GRPCAddress
		var perr error
		if resp.HostId == "" {
			perr = d.hostIDStore.Delete(key)
		} else {
			perr = d.hostIDStore.Set(key, resp.HostId)
		}
		if perr != nil {
			d.logger.Warn("daemon: failed to persist re-issued host id", "server", head.Name, "error", perr)
		}
	}
	return resp.HostId, nil
}

// Daemon manages the volunteer compute loop using concurrent execution slots
// and a pre-fetch queue.
type Daemon struct {
	cfg     *config.Config
	pubKey  ed25519.PublicKey
	privKey ed25519.PrivateKey
	// hostIDStore persists head-issued per-machine host ids keyed by head gRPC address
	// (BG-25). The work-path self-heal (reRegisterHost) updates it after a host-unknown
	// refusal. Per-head ids themselves live on each ServerConnection.HostID; this store
	// is the durable backing. May be nil in tests that never exercise self-heal.
	hostIDStore     *identity.HostIDStore
	multiClient     *MultiServerClient
	runtimeRegistry *RuntimeRegistry
	logger          *slog.Logger

	// Resource management
	limiter   resource.Limiter
	scheduler *resource.Scheduler
	// scheduleClosedLogged records that shouldFetch has already said the
	// schedule forbids running, so a closed window is logged when it closes
	// and when it reopens rather than on each of the fetcher's 1-second
	// re-checks (TB-91).
	scheduleClosedLogged atomic.Bool

	// slotFillLog remembers what the slot filler last said at Debug, so its
	// 1-second tick narrates changes rather than repeating itself (TB-91).
	// Touched only by the Run goroutine.
	slotFillLog slotFillLog

	// Thermal monitoring
	thermalMonitor *runtime.ThermalMonitor
	thermalPauseCh chan bool

	// Yielding to other programs (TB-83): a second automatic pause source
	// beside the thermal monitor, wired the same way. ownMeter keeps the
	// daemon's own cumulative CPU time monotonic for its sampler.
	yieldMonitor *runtime.YieldMonitor
	yieldPauseCh chan bool
	ownMeter     ownCPUMeter

	// The CPU time limit (cpu_time.go): a fourth automatic pause source,
	// driven by runCPUTimeLimit's cycle.
	cpuTimePauseCh chan bool

	// Backoff configuration (overridable for tests)
	initialBackoff time.Duration
	maxBackoff     time.Duration

	// Cached hardware capabilities (detected once at startup). This is what
	// every head is told and what each poll carries (CurrentAvailable). Read
	// through advertisedHardware and replaced — never mutated in place — under
	// hwMu, because the fetcher reads it on its own goroutine while a late
	// container-engine detection may lower the advertised memory budget
	// (setAdvertisedMemoryMB, TB-63).
	cachedHW *lettucev1.HardwareCapabilities
	hwMu     sync.RWMutex
	// detectedGPUs is the raw GPU detection the advertisement's GPU list is
	// derived from (DaemonConfig.DetectedGPUs); nil when unknown. Read under
	// hwMu beside cachedHW.
	detectedGPUs    []*runtime.GpuDetectionResult
	gpuReservations runtime.GPUReservations
	gpuRecoveryMu   sync.Mutex
	retiringGPUs    map[string]PersistedTask
	// persistMu makes taking an active-task snapshot and writing it one
	// step, so an older snapshot can never replace a newer one on disk.
	persistMu sync.Mutex
	// While startup recovery runs, recovering holds the saved tasks it has
	// not yet handed to a slot, and recoveringSince the saved file's
	// timestamp. Every save in that window keeps both, so a crash part-way
	// through recovery loses no worker's record. Guarded by gpuRecoveryMu.
	recovering      map[string]PersistedTask
	recoveringSince time.Time
	// unlistedGPUContainers is set while the container engine has not yet
	// answered the startup search for GPU containers no saved task names;
	// nextStrandedSearch (Unix nanoseconds) spaces out the retries.
	unlistedGPUContainers atomic.Bool
	nextStrandedSearch    atomic.Int64
	// launchMu is held for reading while a native process is started and
	// handed to its slot; quitting, set under the write lock by
	// suspend-and-quit, holds back any start after that.
	launchMu sync.RWMutex
	quitting bool
	// A crash can leave a stale buffer entry for a unit already in a slot.
	// Active state takes precedence during the two startup passes.
	recoveredGPUUnits map[string]bool

	// Podman machine lifecycle (Windows/macOS). Whether this process started the
	// machine (and so may stop it at shutdown, PB-27) is tracked by the manager
	// itself — see runtime.PodmanMachineManager.StartedByThisProcess.
	machineManager *runtime.PodmanMachineManager

	// Late container-engine detection (TB-59, container_detect.go). The
	// factory outlives every detection attempt (it owns the Podman machine
	// manager and the PB-27 ownership record); containerRedetectCh wakes the
	// loop for an on-demand probe; lastRedetectOutcome makes the loop's
	// logging change-only; readvertisePending names the heads that have not
	// yet been told this machine's changed runtimes.
	containerFactory    *ContainerRuntimeFactory
	containerRedetectMu sync.Mutex
	containerRedetectCh chan struct{}
	// containerRedetectForce is set by RequestContainerRedetect (a person's
	// request) before the wake, and read by the loop with the wake: a forced
	// probe runs the Podman machine bring-up even inside its retry interval
	// and releases a machine the volunteer had stopped (TB-88); a wake
	// without it (an outage, a machine stop) only probes.
	containerRedetectForce atomic.Bool
	lastRedetectOutcome    string
	readvertiseMu          sync.Mutex
	readvertisePending     map[string]bool
	// containerOutage records a container engine that was in service and
	// stopped answering (TB-80); nil while none is. Set by
	// NoteContainerEngineUnreachable, cleared when a probe registers a
	// runtime again. Read by the management API and the buffer sweep.
	containerOutageMu sync.Mutex
	containerOutage   *containerOutage

	// runtimeBlocked records that every attached leaf is currently
	// runtime-blocked and the "runtime_blocked" notice is live (TB-60); see
	// refreshRuntimeBlocked.
	runtimeBlockedMu sync.Mutex
	runtimeBlocked   bool

	// Leaf discovery and weighted scheduling.
	leafCache        *LeafCache
	weightedSelector *WeightedSelector

	// Per-leaf execution-failure breaker (TB-10): counts consecutive local
	// failures per leaf so the fetcher stops re-requesting a leaf that keeps
	// failing on THIS machine, and so `status`/`leafs list` can say it is
	// happening instead of leaving the volunteer to infer they are receiving no
	// work. See leaf_failures.go.
	leafFailures *leafFailureTracker

	// Concurrent execution (replaces serial currentWU/pipelining).
	slotManager   *SlotManager
	prefetchQueue *PreFetchQueue
	fetcher       *Fetcher

	// State
	mu       sync.Mutex
	stopping bool
	running  bool
	// paused is true while ANY automatic source holds a pause; the flags say
	// which. Each source is remembered on its own — the resource monitor
	// (schedule window, low disk), the thermal monitor, the yield monitor,
	// the CPU time limit — so one source resuming cannot unfreeze work
	// another still holds. All are maintained only by setAutoPause.
	paused         bool
	resourcePaused bool
	thermalPaused  bool
	busyPaused     bool
	cpuTimePaused  bool
	// pauseReason is the automatic source holding the pause, derived by
	// setAutoPause: "thermal", "busy", "scheduled" or "cpu_time", ranked in
	// that order when several hold at once.
	pauseReason string

	// User-initiated pause (separate from the automatic sources above).
	userPaused  bool
	userPauseCh chan bool

	// Daemon start time for uptime calculation.
	startedAt time.Time

	// Process group: ensures child processes are killed when daemon exits.
	// Windows: Job Object with KILL_ON_JOB_CLOSE. Unix: setpgid + tracked pgids.
	processGroup ProcessGroup
	runCancel    context.CancelFunc // cancels all slot contexts on Stop()

	// CPU benchmark score: the per-unit duration estimate's fallback before a
	// leaf has completed on this machine (TB-58); also reported to heads.
	benchmarkFPOPS float64
	// Unit durations learned per leaf from this machine's own completions — the
	// per-unit estimate (estSecondsForUnit) and the first-request figure
	// (leafEstSeconds) once a leaf has completed here.
	durations *DurationTracker

	// Per-leaf FP-ops estimate of the most recent ARRIVED unit (TB-34): the
	// batch-size estimate (leafEstSeconds) takes the max of the leaf-level figure
	// and what this implies under the current per-unit estimate, so one 60×
	// over-ask corrects itself on the very next round instead of waiting on
	// completions — which never hear about units that keep being returned un-run
	// (the self-sustaining loop). The FP-ops figure is kept rather than the
	// seconds it implied at arrival, so the booking stays current as the leaf's
	// learned duration changes (TB-58).
	arrivalEstMu    sync.Mutex
	arrivalFpopsEst map[string]float64
	// arrivalDeadline is the deadline, in seconds, of the most recent arrived
	// unit of each leaf, so the deadline check judges a leaf by it before
	// asking for more (deadline_skip.go). Guarded by arrivalEstMu.
	arrivalDeadline map[string]int32

	// Fetch-gate hysteresis (TB-34): once the buffer fills to the hours target,
	// fetching stays closed until the REMAINING buffered work drains below the
	// low-water mark (workBufferLowWaterFrac), instead of reopening one unit under
	// the target line. Without the latch, fetch-gate and arrival-acceptance shared
	// one threshold, so a buffer hovering at the line requested-and-refused
	// indefinitely (the observed 170–283 give-backs per host per day).
	bufferFilledMu sync.Mutex
	bufferFilled   bool

	// Image-presence gate: caches, per enabled leaf image, whether that image is
	// already pulled, so the disk gate requires only workspace headroom for a
	// cached-image rerun — for THAT leaf, not for every leaf (TB-24; the old
	// single-bool cache let any cached image relax the gate for images that still
	// needed a full pull).
	imgCacheMu      sync.Mutex
	imgCacheChecked time.Time
	imgCached       map[string]bool

	// Lettuce's own measured disk usage (TB-24): the data-dir tree plus the
	// cached container images of the wanted repositories. Feeds the
	// usage + need <= allowance budget check and the management metrics; cached
	// because the data-dir walk is not free.
	diskUsageMu      sync.Mutex
	diskUsageChecked time.Time
	diskUsageMB      int64
	diskUsageBytes   int64 // exact footprint for shared file admission
	diskUsageOK      bool

	// Image-store path cache (TODO #31): the container backend's image/layer
	// store filesystem (Docker DockerRootDir / Podman graphroot), which the disk
	// gate checks in addition to the data dir because the image does not land
	// under the data dir. Cached for imageCacheCheckTTL to avoid an /info probe on
	// every fetch-loop iteration.
	imgStoreMu      sync.Mutex
	imgStoreChecked time.Time
	imgStorePaths   []string
	imgStoreKnown   bool

	// Disk-gate warning state: surfaces the otherwise-silent "no free disk, so
	// not fetching" stall as a one-time WARN, reset once the gate clears, so a
	// volunteer that's idle on disk space says so instead of only at Debug.
	diskGateMu     sync.Mutex
	diskGateWarned bool
	// diskGatedLeafs is the set of enabled leaf ids whose own disk gate refused
	// at the last shouldFetch sweep, each carrying one live disk_gate_blocked
	// notice and one WARN. A gate that blocks SOME leafs while others keep
	// fetching used to leave no trace above Debug — the machine-wide WARN
	// above fires only when every leaf is gated (TB-70). Guarded by diskGateMu.
	diskGatedLeafs map[string]bool
	// unstattableStores records image-store paths whose free space cannot be
	// determined from this host (see noteUnstattableImageStore), so the
	// informational log fires once per path per daemon run. Guarded by diskGateMu.
	unstattableStores map[string]bool

	// Slot-starvation visibility (TB-32): an idle slot beside a buffer of
	// inadmissible units lived entirely at INFO/DEBUG — testers measured
	// slot-hours of idleness from log archaeology. trackSlotStarvation stamps
	// when the state began and throttles the WARN.
	slotStarveMu       sync.Mutex
	slotStarvedSince   time.Time
	slotStarveWarnedAt time.Time

	// Volunteer-facing notices (see notices.go): the log's WARN/escalation
	// sites mirrored into a ring the management API serves, so a desktop
	// client can show what the log would otherwise say only to a reader of
	// the log. Shared with the thermal monitor and the fetcher.
	notices *NoticeLog
	// vmNotices de-duplicates the VM-clip notices' re-evaluation (TB-92).
	vmNotices vmNoticeState
	// cpuThrottle tracks the running tasks' CPU throttling between readings
	// (cpu_throttle.go).
	cpuThrottle cpuThrottleWatch
	// setupNotices remembers what the re-evaluated CPU setup notices last
	// said (cpu_setup_notices.go); setupNoticeMu serializes their refresh,
	// which the buffer maintenance, a settings change and a catalog refresh
	// all run.
	setupNoticeMu sync.Mutex
	setupNotices  setupNoticeState

	// Per-head version and update-required state (see head_status.go),
	// keyed by gRPC address. Seeded at start-up from registration, then kept
	// current by the fetcher on every work request to the head.
	headStatus *HeadStatusTracker

	// clientVersion is this build's version string, reported on the
	// management API's status so a client can compare it with each head's.
	clientVersion string
}

// DaemonConfig holds all dependencies for creating a Daemon.
type DaemonConfig struct {
	Config  *config.Config
	PubKey  ed25519.PublicKey
	PrivKey ed25519.PrivateKey
	// HostIDStore persists head-issued per-machine host ids keyed by head gRPC address
	// (BG-25). Threaded in so the work-path self-heal can persist a re-minted id. May
	// be nil (self-heal then re-registers but persists nothing).
	HostIDStore *identity.HostIDStore

	// Multi-server: preferred way to configure servers.
	Servers []*ServerConnection

	// Hardware is the machine's already-detected capabilities (client.DetectHardware),
	// advertised to heads and consulted for GPU budgets. Start-up detects once and
	// passes the result here; when nil the daemon detects for itself (tests, and
	// any caller without a prior detection).
	Hardware *lettucev1.HardwareCapabilities
	// DetectedGPUs is the raw GPU detection Hardware's advertisement was built
	// from (client.DetectHardwareWithGPUs). The daemon keeps it so a changed
	// GPU share (resource_limits.max_gpu_vram_pct, the per-GPU overrides) can
	// be re-applied to the advertisement without probing the vendor tools
	// again (TB-79). nil when the caller did not detect; the daemon then
	// detects for itself, or leaves the advertised GPUs as they are.
	DetectedGPUs []*runtime.GpuDetectionResult
	// ClientVersion is this build's version string (the value `--version`
	// prints), surfaced on GET /api/v1/status as client_version.
	ClientVersion string
	// Notices and HeadStatus are created by the daemon when nil. Start-up
	// passes its own so notices and head state observed BEFORE the daemon
	// exists — a too-old rejection at registration, a head's reported version
	// — are carried into the running daemon rather than lost.
	Notices    *NoticeLog
	HeadStatus *HeadStatusTracker

	// Legacy single-server fields (used if Servers is empty).
	Client      WorkClient
	VolunteerID string

	Runtime         runtime.Runtime               // Legacy: wraps in single-entry registry if RuntimeRegistry is nil
	RuntimeRegistry *RuntimeRegistry              // Preferred: explicit registry with multiple runtimes
	MachineManager  *runtime.PodmanMachineManager // optional: Podman machine lifecycle
	// ContainerFactory is the detector that built (or failed to build) the
	// container runtime at start; the daemon keeps probing with it while no
	// container runtime is registered (TB-59). nil disables re-detection.
	ContainerFactory *ContainerRuntimeFactory
	Logger           *slog.Logger
	Limiter          resource.Limiter    // optional, auto-detected if nil
	Scheduler        *resource.Scheduler // optional, created from config if nil
}

// NewDaemon creates a new daemon with the provided configuration.
func NewDaemon(cfg DaemonConfig) *Daemon {
	limiter := cfg.Limiter
	if limiter == nil {
		limiter = resource.NewLimiter(cfg.Logger)
	}

	scheduler := cfg.Scheduler
	if scheduler == nil {
		scheduler = resource.NewScheduler(&cfg.Config.Scheduling, cfg.Logger)
	}

	// Build runtime registry.
	registry := cfg.RuntimeRegistry
	if registry == nil {
		registry = NewRuntimeRegistry()
		if cfg.Runtime != nil {
			registry.Register(cfg.Runtime)
		}
	}

	// Create process group for child process lifecycle management.
	// On Windows: Job Object with KILL_ON_JOB_CLOSE ensures children die with daemon.
	// On Unix: setpgid + tracked pgids for explicit cleanup.
	pg, pgErr := NewProcessGroup(cfg.Logger)
	if pgErr != nil {
		cfg.Logger.Warn("failed to create process group, child processes may outlive daemon", "error", pgErr)
	}

	// Create thermal monitor.
	thermalPauseCh := make(chan bool, 1)
	thermalCfg := runtime.ThermalConfig{
		Enabled:             cfg.Config.Thermal.Enabled,
		CPUPauseThresholdC:  cfg.Config.Thermal.CPUPauseThresholdC,
		CPUResumeThresholdC: cfg.Config.Thermal.CPUResumeThresholdC,
		GPUPauseThresholdC:  cfg.Config.Thermal.GPUPauseThresholdC,
		GPUResumeThresholdC: cfg.Config.Thermal.GPUResumeThresholdC,
		PollIntervalSeconds: cfg.Config.Thermal.PollIntervalSeconds,
		MaxThrottleMinutes:  cfg.Config.Thermal.MaxThrottleMinutes,
	}
	thermalMonitor := runtime.NewThermalMonitor(thermalCfg, thermalPauseCh, cfg.Logger)

	// Create the yield monitor (TB-83): the same pause verb, for other
	// programs' CPU use instead of heat. Its sampler needs the daemon (the
	// daemon's own CPU use is what it subtracts), so that is wired below.
	yieldPauseCh := make(chan bool, 1)
	yieldMonitor := runtime.NewYieldMonitor(yieldMonitorConfig(cfg.Config.Yield), yieldPauseCh, cfg.Logger)

	// Notices and per-head state: adopt start-up's instances when given (they
	// may already hold a registration-time rejection), else start empty.
	notices := cfg.Notices
	if notices == nil {
		notices = NewNoticeLog()
	}
	headStatus := cfg.HeadStatus
	if headStatus == nil {
		headStatus = NewHeadStatusTracker()
	}
	// The thermal monitor emits its own throttle notices (it alone knows the
	// temperatures and the cause); it only needs somewhere to put them.
	thermalMonitor.SetNoticeSink(notices)
	yieldMonitor.SetNoticeSink(notices)

	// Build multi-server client. Support both new Servers field and legacy
	// Client/VolunteerID for backward compatibility with existing tests.
	servers := cfg.Servers
	if len(servers) == 0 && cfg.Client != nil {
		// Legacy single-Client constructor. This branch is TEST-ONLY: production always
		// passes Servers (built from config, each carrying the volunteer's per-head runtime
		// trust). There is no per-head config to consult here, so the synthesized head trusts
		// all runtime kinds — otherwise the fetcher's per-head trust gate would abandon every
		// unit and no execution-flow test could run.
		servers = []*ServerConnection{{
			Client:      cfg.Client,
			VolunteerID: cfg.VolunteerID,
			Name:        "default",
			Available:   true,
			Config:      config.ServerConfig{TrustedRuntimes: []string{"CONTAINER", "NATIVE"}},
		}}
	}
	multiClient := NewMultiServerClient(servers, cfg.Logger)

	// Use the hardware start-up already detected; detect here only when the
	// caller did not. Detection launches vendor tools and reads platform
	// registries, and a second probe per start is exactly what once raised a
	// second UAC prompt on Windows.
	hw := cfg.Hardware
	detectedGPUs := cfg.DetectedGPUs
	if hw == nil {
		hw, detectedGPUs = client.DetectHardwareWithGPUs(cfg.Config)
	}
	// The GPU thresholds judge the cards this detection found, read with their
	// vendor tools; without this the monitor had no GPU source at all.
	thermalMonitor.SetDetectedGPUs(detectedGPUs)

	// Run or load CPU benchmark for runtime estimation.
	var benchFPOPS float64
	cpuModel := ""
	if hw != nil {
		cpuModel = hw.CpuModel
	}
	benchFPOPS, benchErr := EnsureBenchmark(cfg.Config.DataDir, cpuModel)
	if benchErr != nil {
		cfg.Logger.Warn("failed to save benchmark result", "error", benchErr)
	}
	if benchFPOPS > 0 && hw != nil {
		hw.BenchmarkFpops = benchFPOPS
	}

	// Load the unit durations learned from earlier completions.
	durations := LoadDurationTracker(cfg.Config.DataDir)

	// Create leaf cache (5 min refresh) and weighted selector.
	leafCache := NewLeafCache(5*time.Minute, cfg.Logger)
	ws := NewWeightedSelector()

	// The weights' balance of compute time continues from the runs history.jsonl
	// recorded recently, so a restart does not begin a new race between the
	// heads and leaves; nothing else about it is kept across restarts.
	if entries, err := ReadAllHistory(cfg.Config.DataDir); err != nil {
		cfg.Logger.Warn("weights: could not read the run history; the compute-time balance starts empty", "error", err)
	} else {
		cfg.Logger.Info("weights: compute-time balance continued from recent history",
			"runs", ws.SeedFromHistory(entries), "window", weightBalanceWindow.String(), "half_life", weightBalanceHalfLife.String())
	}

	// Initialize head weights from config.
	headWeights := make(map[string]int, len(cfg.Config.Servers))
	for _, srv := range cfg.Config.Servers {
		w := srv.Weight
		if w <= 0 {
			w = 100
		}
		headWeights[srv.DisplayName()] = w
	}
	ws.SetHeadWeights(headWeights)

	d := &Daemon{
		cfg:                 cfg.Config,
		pubKey:              cfg.PubKey,
		privKey:             cfg.PrivKey,
		hostIDStore:         cfg.HostIDStore,
		multiClient:         multiClient,
		runtimeRegistry:     registry,
		machineManager:      cfg.MachineManager,
		containerFactory:    cfg.ContainerFactory,
		containerRedetectCh: make(chan struct{}, 1),
		lastRedetectOutcome: "none",
		logger:              cfg.Logger,
		limiter:             limiter,
		scheduler:           scheduler,
		thermalMonitor:      thermalMonitor,
		thermalPauseCh:      thermalPauseCh,
		yieldMonitor:        yieldMonitor,
		yieldPauseCh:        yieldPauseCh,
		cpuTimePauseCh:      make(chan bool, 1),
		initialBackoff:      1 * time.Second,
		maxBackoff:          30 * time.Second,
		cachedHW:            hw,
		detectedGPUs:        detectedGPUs,
		leafCache:           leafCache,
		weightedSelector:    ws,
		leafFailures:        newLeafFailureTracker(time.Now),
		userPauseCh:         make(chan bool, 1),
		processGroup:        pg,
		benchmarkFPOPS:      benchFPOPS,
		durations:           durations,
		arrivalFpopsEst:     make(map[string]float64),
		notices:             notices,
		headStatus:          headStatus,
		clientVersion:       cfg.ClientVersion,
	}

	// Wire the resource limiter, the process group, the live CPU grant and
	// the live memory ceiling into the registered runtimes (BG-16, TB-75,
	// TB-79).
	d.wireRuntimeLimits(pg, limiter)
	d.wireGPUReservations(registry.GetRuntime(runtime.RuntimeContainer))
	d.wireGPUReservations(registry.GetRuntime(runtime.RuntimeNative))
	d.refreshGPUInventory()
	scheduler.OnIdleDetectionChange(d.noteIdleDetection)
	yieldMonitor.SetSampler(runtime.NewCPULoadSampler(runtime.NewMachineCPUSampler(), d.ownCPUSeconds, goruntime.NumCPU(), nil))
	return d
}

// Notices returns the daemon's volunteer-facing notice ring.
func (d *Daemon) Notices() *NoticeLog {
	return d.notices
}

// HeadStatus returns the per-head version and update-required tracker.
func (d *Daemon) HeadStatus() *HeadStatusTracker {
	return d.headStatus
}

// ClientVersion returns this build's version string as configured at start-up.
func (d *Daemon) ClientVersion() string {
	return d.clientVersion
}

// Run starts the coordinator loop. It blocks until ctx is cancelled or Stop() is called.
// On context cancellation, it waits for all active slots to finish before returning.
func (d *Daemon) Run(ctx context.Context) error {
	// Wrap context so Stop() can cancel all slot execution.
	ctx, runCancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.running = true
	d.startedAt = time.Now()
	d.runCancel = runCancel
	d.mu.Unlock()
	defer func() {
		runCancel()
		d.mu.Lock()
		d.running = false
		d.runCancel = nil
		d.mu.Unlock()
	}()

	slotPool := slotPoolSize(d.cfg)

	serverNames := make([]string, len(d.multiClient.Servers()))
	for i, s := range d.multiClient.Servers() {
		serverNames[i] = s.Name
	}
	d.logger.Info("daemon started",
		"servers", serverNames,
		"server_count", len(serverNames),
		"max_cpu_cores", d.cfg.ResourceLimits.MaxCPUCores,
		"max_running_tasks", d.cfg.MaxRunningTasks,
		"runtimes", d.runtimeRegistry.AvailableRuntimes(),
		"scheduling_mode", d.cfg.Scheduling.Mode,
	)
	for _, warning := range d.cfg.LeafConfigWarnings() {
		d.logger.Warn("leaf-filter config", "warning", warning)
	}
	for _, warning := range d.cfg.DeprecatedKeyWarnings() {
		d.logger.Warn("config", "warning", warning)
	}

	// Initialize leaf cache from all servers.
	d.leafCache.RefreshAll(ctx, d.multiClient.Servers())
	d.initializeWeights()

	// A container runtime built before the daemon existed (start-up) may have
	// had its memory budget clipped to the engine's VM; start-up lowered the
	// advertisement it registered with, and the volunteer is told here (TB-63).
	// The CPU budget likewise (TB-75). After the catalog is loaded: the
	// notices name the enabled leafs the clip holds back, and say nothing when
	// it holds none back (TB-92).
	d.refreshContainerVMNotices()
	d.refreshCPUSetupNotices()

	// Give the container runtime the keep-set for its stale-image reaper: every
	// image an enabled leaf wants cached, so a re-pushed mutable tag's superseded
	// copies are reclaimed without ever removing an image another active leaf
	// still needs (#60).
	if cr, ok := d.runtimeRegistry.GetRuntime("container").(*runtime.ContainerRuntime); ok && cr != nil {
		cr.SetWantedImages(d.allEnabledImageRefs)
		// The startup image reap runs later (after the resumers), once stranded
		// containers have been cleared so superseded images are actually reclaimable.
	}

	// Readiness banner: now that runtimes are registered and the leaf list is
	// fetched, report what this volunteer can actually run and warn loudly about
	// the silent "connected but will never get work" cases (no matching runtime,
	// disk already below the allowance).
	d.logReadiness()

	// Write PID file.
	if err := WritePID(d.cfg.DataDir); err != nil {
		d.logger.Warn("failed to write PID file", "error", err)
	}
	defer RemovePID(d.cfg.DataDir)

	// Initialize slot manager and the client work buffer. The buffer's "fullness"
	// is governed by work_buffer_hours (see workBufferFull); the queue's hard
	// maxDepth is only a safety ceiling on descriptor count, sized from the slot
	// pool so it stays above the hours target on a large machine too.
	d.slotManager = NewSlotManager(slotPool, d.logger)
	d.prefetchQueue = NewPreFetchQueue(workBufferQueueDepthFor(slotPool), d.logger)

	// Pace this process's own transfers to the configured bandwidth limit
	// before anything is downloaded or submitted; ApplyConfig keeps it live.
	d.applyBandwidthLimit(d.cfg.ResourceLimits.MaxBandwidthMbps)

	// Start resource monitor goroutine.
	pauseCh := make(chan bool, 1)
	monitorCtx, monitorCancel := context.WithCancel(ctx)
	defer monitorCancel()
	monitor := resource.NewMonitor(d.limiter, d.scheduler, &d.cfg.ResourceLimits, d.cfg.DataDir, d.logger)
	go monitor.Run(monitorCtx, pauseCh)

	// Start thermal monitor.
	if d.thermalMonitor != nil {
		d.thermalMonitor.Start(monitorCtx)
		defer d.thermalMonitor.Stop()
	}

	// Start the yield monitor (TB-83); a no-op unless yield.enabled.
	if d.yieldMonitor != nil {
		d.yieldMonitor.Start(monitorCtx)
		defer d.yieldMonitor.Stop()
	}

	// Resume any tasks preserved from the previous daemon session: first the running
	// tasks (back into slots), then the buffered prefetch units (back into the queue),
	// so the volunteer reports its full held set on its first request and the head
	// keeps the matching reservations instead of stranding them.
	d.resumePersistedTasks(ctx)
	d.resumePrefetchBuffer(ctx)

	// Reap orphaned per-unit work dirs left by a previous unclean exit (#58). MUST be
	// after both resumers so a dir about to be re-attached is never deleted; the owned set
	// is exactly the active slots' + restored buffer's work dirs at this point.
	d.gcOrphanedWorkDirs()

	// Reclaim container-image disk and memory left by a previous session, in two
	// ordered steps. MUST run after the resumers (so a just-resumed unit is in the
	// owned set and its freshly-created — or adopted, TB-74 — container is spared)
	// and off the startup path. First remove this volunteer's own stranded work-unit
	// containers in any state (crash/dirty-shutdown leftovers, and the paused
	// container of a quit whose unit could not be adopted — still holding its
	// memory) — they pin the leaf image, so the non-force image reaper cannot
	// reclaim it — THEN sweep superseded cached images now that they are unpinned.
	// Without this, a stale image left while the wanted image is already cached
	// lingers indefinitely, since the per-pull reaper only fires on a fresh pull
	// (confirmed in the field on v0.8.11/v0.8.12). Best-effort; never blocks startup.
	if cr, ok := d.runtimeRegistry.GetRuntime("container").(*runtime.ContainerRuntime); ok && cr != nil {
		owned := d.ownedWorkUnitIDs()
		go func() {
			cr.ReapStrandedContainers(ctx, owned)
			cr.ReapStaleImages(ctx)
		}()
	}

	// Start the pending-result retry worker. It sweeps once now (recovering any
	// results stranded by a previous run's submission failure) then periodically.
	go d.runPendingResultRetry(ctx)

	// Start fetcher goroutine. We track the cancel func in a variable
	// so it can be replaced when the fetcher is restarted after pause.
	var fetcherCancel context.CancelFunc
	startFetcher := func() {
		var fetcherCtx context.Context
		fetcherCtx, fetcherCancel = context.WithCancel(ctx)
		d.fetcher = NewFetcher(d, d.prefetchQueue, d.weightedSelector, d.leafCache)
		go d.fetcher.Run(fetcherCtx)
	}
	startFetcher()

	// Buffer maintenance is tied to the RUN context, not the fetcher's (TB-19).
	//
	// A thermal or resource pause cancels the fetcher outright and the coordinator
	// loop below blocks in waitForResume, so neither one sweeps the buffer while
	// paused — and a pause is precisely when a buffered unit sits long enough to
	// outlive its head-side reservation. Observed: 69 min and 2 h 28 min thermal
	// freezes on two tester hosts, over which nothing would have aged the buffer
	// out. This goroutine keeps running across pauses and outlives every fetcher
	// restart.
	go d.runBufferMaintenance(ctx)
	go d.runCPUThrottleWatch(ctx)
	go d.runCPUTimeLimit(ctx)

	// Late container-engine detection (TB-59): while no container runtime is
	// registered and a head is trusted for one, keep probing for an engine so
	// one that comes up after the daemon is put to work without a restart.
	go d.runContainerRedetect(ctx)

	// Coordinator cleanup on exit.
	defer func() {
		if fetcherCancel != nil {
			fetcherCancel()
		}

		// Signal shutdown so slots preserve work directories instead of cleaning up.
		d.slotManager.SetShuttingDown()

		// Wait for all active slots to finish.
		d.slotManager.StopAll()

		// Collect preserved tasks (work dirs kept for resumption).
		preserved := d.slotManager.GetPreservedTasks()

		// Drain any remaining results and submit them.
		// Use Background context since the original ctx may be cancelled.
		submitCtx := context.Background()
		for {
			result, ok := d.slotManager.TryGetResult()
			if !ok {
				break
			}
			d.handleSlotResult(submitCtx, result)
		}

		// Return remaining buffered (un-run, reserved) units to the head so they
		// aren't held until their reservation window lapses, then clean up.
		// abandonItem uses a detached context since the run context is already
		// cancelled. See item 4.
		for _, item := range d.prefetchQueue.Clear() {
			d.abandonItem(item, "volunteer shutdown")
			if item.Runtime != nil && item.Prep != nil {
				item.Runtime.Cleanup(item.Prep)
			}
		}
		// Buffered units were just returned to the head and their work dirs cleaned, so
		// the persisted buffer is stale — clear it to make the next startup's resume a
		// no-op (these units must NOT be re-enqueued; they are no longer ours).
		ClearBufferState(d.cfg.DataDir)

		// Save preserved tasks to disk for next startup. From here on no
		// other save may replace this one (saveActiveTasks).
		preserved = d.withGPURetirements(preserved)
		err := retrySave(func() error {
			d.persistMu.Lock()
			defer d.persistMu.Unlock()
			if len(preserved) == 0 {
				ClearActiveState(d.cfg.DataDir)
				return nil
			}
			return SaveActiveState(d.cfg.DataDir, preserved)
		})
		if err != nil {
			d.logger.Error("failed to save active tasks for resume", "error", err)
		} else if len(preserved) > 0 {
			d.logger.Info("saved active tasks for resume", "count", len(preserved))
		}

		// Kill any remaining child processes via the process group.
		if d.processGroup != nil {
			d.processGroup.Terminate()
		}

		d.slotManager = nil
		d.prefetchQueue = nil
		d.fetcher = nil
	}()

	// Coordinator tick for queue maintenance.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		// Check if we should stop.
		d.mu.Lock()
		stopping := d.stopping
		d.mu.Unlock()
		if stopping {
			d.logger.Info("daemon stopping (stop requested)")
			return nil
		}

		select {
		case <-ctx.Done():
			d.logger.Info("daemon stopping (context cancelled)")
			return nil
		default:
		}

		// Check for pause/resume signals from resource, thermal, and user.
		d.checkPauseSignals(pauseCh)

		// If paused, stop execution but keep fetcher running for user pause.
		d.mu.Lock()
		systemPaused := d.paused
		userPaused := d.userPaused
		d.mu.Unlock()
		if systemPaused || userPaused {
			// A schedule, thermal or yield pause stops everything including the
			// fetcher; a user pause and the CPU time limit's paused part only
			// freeze the running work. The limit's pause recurs every few
			// seconds, so it is narrated at Debug.
			fetchStopped := false
			stopFetchIfDue := func() {
				if !fetchStopped && d.pauseStopsFetching() {
					fetcherCancel()
					fetchStopped = true
				}
			}
			stopFetchIfDue()
			logPause := d.logger.Info
			if d.onlyCPUTimePaused() {
				logPause = d.logger.Debug
			}

			// Suspend all running processes (freeze in place).
			d.slotManager.SuspendAll()
			logPause("suspended all active processes",
				"reason", d.autoPauseReason(),
				"active_slots", d.slotManager.ActiveCount(),
			)

			// Wait for resume.
			if !d.waitForResume(ctx, pauseCh, stopFetchIfDue) {
				// Shutting down — resume processes so they can be cleaned up. Mark the
				// shutdown BEFORE resuming: the executors' own cancel paths are already
				// racing to unpause-and-stop their containers, so a resume that finds
				// its container gone (or no longer paused) is cleanup succeeding, not
				// failing, and ResumeAll must not WARN about it (TB-29).
				d.slotManager.SetShuttingDown()
				d.slotManager.ResumeAll()
				return nil // context cancelled
			}

			// Resume all suspended processes.
			d.slotManager.ResumeAll()
			if fetchStopped {
				logPause = d.logger.Info
			}
			logPause("resumed all active processes")

			// Restart fetcher if it was stopped.
			if fetchStopped {
				startFetcher()
			}
			continue
		}

		// Check scheduler before filling slots. When inactive this also suspends any
		// already-running tasks (e.g. ones resumed from a previous session) for the
		// duration of the off-schedule window instead of letting them run through it.
		if !d.waitForScheduleActive(ctx) {
			return nil
		}

		// Process completed slots.
		for {
			result, ok := d.slotManager.TryGetResult()
			if !ok {
				break
			}
			d.logger.Info("daemon: slot completed", "work_unit_id", result.WU.ID, "leaf_id", result.WU.LeafID, "server", result.Conn.Name, "volunteer_id", result.Conn.VolunteerID, "success", result.Err == nil)
			d.handleSlotResult(ctx, result)
			d.persistActiveTasks()
		}

		// Fill available slots from the pre-fetch queue. The tick runs every
		// second; say so only when the figures moved (TB-91).
		active, queued := d.slotManager.ActiveCount(), d.prefetchQueue.Len()
		if d.slotFillLog.tickChanged(fmt.Sprint(active, " ", queued)) {
			d.logger.Debug("daemon: filling slots", "active_slots", active, "queue_len", queued)
		}
		d.fillSlots(ctx)

		// Surface a slot that stays idle with only inadmissible work buffered
		// (TB-32) — throttled WARN, otherwise the condition lives at DEBUG.
		d.trackSlotStarvation()

		// Keep the persisted prefetch buffer current so a non-graceful exit can resume
		// it. Runs every iteration — the loop wakes on a queue push (Notify) and on slot
		// completion, so additions and pops are captured promptly.
		d.persistPrefetchBuffer()

		// Wait for next event: slot completion, queue item, pause signal, or tick.
		select {
		case <-ctx.Done():
			d.logger.Info("daemon stopping (context cancelled)")
			return nil
		case result := <-d.slotManager.results:
			d.logger.Info("daemon: slot result received", "work_unit_id", result.WU.ID)
			d.handleSlotResult(ctx, result)
			d.persistActiveTasks()
			// Immediately try to fill the freed slot.
			d.fillSlots(ctx)
		case <-d.prefetchQueue.Notify():
			d.logger.Debug("daemon: prefetch queue notification, filling slots")
			// New item in queue — try to fill slots.
			d.fillSlots(ctx)
		case shouldPause := <-pauseCh:
			d.setAutoPause(pauseSourceResource, shouldPause)
		case shouldPause := <-d.thermalPauseCh:
			d.setAutoPause(pauseSourceThermal, shouldPause)
		case shouldPause := <-d.yieldPauseCh:
			d.setAutoPause(pauseSourceBusy, shouldPause)
		case shouldPause := <-d.cpuTimePauseCh:
			d.setAutoPause(pauseSourceCPUTime, shouldPause)
		case shouldPause := <-d.userPauseCh:
			d.mu.Lock()
			d.userPaused = shouldPause
			d.mu.Unlock()
		case <-ticker.C:
			d.retryGPUCleanup(ctx)
		}
	}
}

// handleSlotResult submits the result from a completed slot to the server.
func (d *Daemon) handleSlotResult(ctx context.Context, result SlotResult) {
	wu := result.WU
	conn := result.Conn

	if result.Restart {
		d.requeueForRestart(result)
		return
	}

	if result.Err != nil {
		if errors.Is(result.Err, context.Canceled) {
			// Execution was cancelled because the daemon is shutting down or a stop
			// was requested (Stop() cancels the run context). The slot has already
			// preserved the work dir + checkpoint for resume — this is the normal
			// graceful-stop path, not a compute failure, so it must not surface at
			// ERROR (it would trip alarm-on-ERROR monitoring on every clean shutdown).
			d.logger.Info("slot execution cancelled (shutdown/stop); work preserved for resume",
				"work_unit_id", wu.ID,
				"slot", result.SlotID,
			)
			return
		}
		if errors.Is(result.Err, errStartWorkDropped) {
			// The slot never executed: run-start reported the unit is no longer ours,
			// so the head already re-staged it via its lapsed-reservation / deadline
			// sweep. Abandoning would earn a FailedPrecondition (no live copy for this
			// volunteer) — nothing to submit and nothing to abandon, just drop it.
			d.logger.Info("slot dropped at run-start; unit no longer reserved for this volunteer, head re-staged it",
				"work_unit_id", wu.ID,
				"slot", result.SlotID,
			)
			return
		}
		if errors.Is(result.Err, errGPUWorkerNotRecorded) {
			// The process was stopped because its record could not be
			// written: a fault of this machine's disk, not of the leaf.
			d.logger.Warn("GPU task stopped because its process could not be recorded on disk; returning the unit",
				"work_unit_id", wu.ID, "slot", result.SlotID, "error", result.Err)
			d.abandonUnit(wu, conn, result.Err.Error())
			return
		}
		if runtime.IsEngineUnreachable(result.Err) {
			// The container engine stopped answering under this unit (a create
			// or start that the socket refused, a wait the engine dropped). That
			// is a RUNTIME outage, not this leaf failing on this machine: the
			// unit is abandoned with the engine named as the reason — it was
			// run-started, so the head bills the copy as any started abandon —
			// but the leaf breaker does not count it, and the runtime is taken
			// out of service and re-probed until the engine answers (TB-80).
			// Before this the notice read "leaf keeps failing on this machine".
			d.logger.Warn("slot execution failed because the container engine stopped answering; the unit is returned and container work is paused until the engine answers again",
				"work_unit_id", wu.ID,
				"slot", result.SlotID,
				"error", result.Err,
			)
			d.abandonUnit(wu, conn, result.Err.Error())
			d.NoteContainerEngineUnreachable(result.Runtime, result.Err)
			return
		}
		d.logger.Error("slot execution failed",
			"work_unit_id", wu.ID,
			"slot", result.SlotID,
			"error", result.Err,
			"log_tail", logTailOrNone(result.FailureLogTail),
		)
		d.noteLeafFailure(wu, result.Err.Error())
		d.abandonUnit(wu, conn, withLogTail("execution failed: "+result.Err.Error(), result.FailureLogTail))
		return
	}

	if result.Result == nil {
		d.logger.Error("slot returned nil result", "work_unit_id", wu.ID, "slot", result.SlotID)
		return
	}

	if result.Result.ExitCode != 0 {
		reason := fmt.Sprintf("non-zero exit code %d", result.Result.ExitCode)
		if note := d.containerKillNote(wu, result.Result); note != "" {
			reason += " (" + note + ")"
		}
		d.logger.Error("slot execution non-zero exit",
			"work_unit_id", wu.ID,
			"slot", result.SlotID,
			"exit_code", result.Result.ExitCode,
			"log_tail", logTailOrNone(result.FailureLogTail),
		)
		d.noteLeafFailure(wu, reason)
		// Send the log tail to the head too. Without it the abandon reason was
		// just the exit code, so an operator whose artifact is broken for a whole
		// class of volunteer machines had nothing to diagnose from and the
		// volunteer's own log was the only copy (TB-10).
		d.abandonUnit(wu, conn, withLogTail(reason, result.FailureLogTail))
		return
	}

	// The unit ran to a clean exit: this leaf works on this machine, so clear any
	// failure streak the breaker was accumulating for it. Success is judged on the
	// exit code, not on the submission below — whether the head is reachable says
	// nothing about whether the artifact runs here.
	d.noteLeafSuccess(wu)

	// wallClock is elapsed time INCLUDING any period the unit spent suspended —
	// frozen by a thermal throttle, the resource monitor, or a schedule window
	// closing. activeSeconds subtracts that: the time it was actually computing.
	wallClock := result.Result.Metrics.WallClockSeconds
	active := activeSeconds(wallClock, result.TotalPausedDur)

	// Record the unit's duration for this leaf's estimate (TB-58).
	//
	// This must use the ACTIVE duration, not the raw wall clock (TB-18). The
	// figure scales every future estimate for this leaf and is persisted to
	// durations.json — so a single unit that happened to be suspended mid-run
	// once poisoned the estimate for days across restarts, and the client
	// throttled its own work intake in response. Observed: a unit reporting
	// 10212 s wall clock for ~1400 s of computation after a 2 h 28 min thermal
	// freeze, against a normal range of 146–2821 s for that leaf on that host.
	//
	// Elapsed rather than CPU time is deliberate and stays: competing load from
	// the volunteer's own other work genuinely does make a unit take longer here,
	// and the estimate should reflect that. Suspension is the opposite case —
	// time the unit was not running at all.
	//
	// It is recorded here, before the submission, because what it measures is
	// the run: a result that only reaches the head on a resend, or one the head
	// no longer needs, took exactly as long on this machine as one accepted at
	// once.
	if d.durations != nil && active > 0 {
		d.durations.RecordRun(wu.LeafID, wu.RscFpopsEst, float64(active), wu.CPUGrant.Cores, wu.DeadlineSeconds)
		d.logger.Debug("unit duration recorded for the leaf's estimate",
			"work_unit_id", wu.ID,
			"leaf_id", wu.LeafID,
			"active_seconds", active,
			"completions_held", d.durations.Completions(wu.LeafID),
			"estimate_seconds", d.estSecondsForUnit(wu.LeafID, wu.RscFpopsEst),
		)
	}

	// Persist result JSON for replay if the leaf has a viz bundle. The bundle
	// the runtime extracted into the work directory is already gone (the slot
	// removed the work directory on completion), so SaveResult re-extracts a
	// persistent copy from the cached tarball, identified by the spec's URL
	// and checksum.
	if result.VizBundlePath != "" && len(result.Result.OutputData) > 0 {
		leafName, leafSlug := d.resolveLeafInfo(wu.LeafID)
		maxBytes := int64(d.cfg.ResultCacheMaxMB) * 1024 * 1024
		viz := VizBundleSource{
			URL:      wu.ExecutionSpec.Binaries["viz"],
			Checksum: strings.ToLower(wu.ExecutionSpec.BinaryChecksums["viz"]),
		}
		if err := SaveResult(d.cfg.DataDir, wu.ID, leafName, leafSlug, conn.Name, result.Result.OutputData, viz, maxBytes); err != nil {
			d.logger.Warn("failed to persist result for replay",
				"work_unit_id", wu.ID,
				"error", err,
			)
		}
	}

	// Submit result to the server.
	submitReq := d.buildSubmitRequest(wu, result.Result, conn)
	submitResp, err := conn.Client.SubmitResult(ctx, submitReq)
	if err != nil {
		// A definitive refusal is the head's final answer on this result: the
		// identical bytes resent later would get the same one, so it is neither
		// persisted nor resent. The retry worker applies the same test.
		switch classifySubmitError(err) {
		case submitRefusedNotNeeded:
			d.noteResultNotNeeded(wu, conn.Name, wallClock, active, err)
			return
		case submitRefusedFinal:
			st, _ := status.FromError(err)
			d.logger.Warn("submit result rejected by head; not resending",
				"work_unit_id", wu.ID,
				"slot", result.SlotID,
				"server", conn.Name,
				"code", st.Code(),
				"message", st.Message(),
			)
			return
		}
		// Don't drop a finished result on a network blip — persist it and let the
		// retry worker resubmit (now and on future daemon starts). See item 6.
		d.logger.Error("submit result failed; persisting for retry",
			"work_unit_id", wu.ID,
			"slot", result.SlotID,
			"error", err,
		)
		d.persistPendingResult(wu, result, conn, submitReq)
		return
	}

	d.logger.Info("result submitted",
		"work_unit_id", wu.ID,
		"leaf_id", wu.LeafID,
		"result_id", submitResp.ResultId,
		"accepted", submitResp.Accepted,
		"server", conn.Name,
		"volunteer_id", conn.VolunteerID,
		"slot", result.SlotID,
	)

	d.recordHistory(wu, wallClock, active, submitResp.Accepted, conn.Name)
}

// activeSeconds is the time a work unit spent actually computing: its elapsed
// wall clock less any period it was suspended.
//
// The two differ whenever a unit is frozen mid-run — a thermal throttle, the
// resource monitor, or a schedule window closing — and conflating them is TB-18.
// Suspension is not slowness: the unit was not running at all. Competing load
// from the volunteer's own other work IS slowness and stays in the figure, which
// is why this subtracts pause time rather than switching to CPU time.
//
// Clamped at zero: pause accounting is sampled independently of the runtime's
// wall clock, and a rounding disagreement must never reach the estimator as a
// negative duration.
func activeSeconds(wallClockSec int64, paused time.Duration) int64 {
	active := wallClockSec - int64(paused.Seconds())
	if active < 0 {
		return 0
	}
	return active
}

// persistActiveTasks writes the current active tasks to disk so they survive
// a crash or force-kill. Called after every task start and completion — the file
// is always up to date, no graceful shutdown needed.
func (d *Daemon) persistActiveTasks() {
	if err := d.saveActiveTasks(); err != nil && !errors.Is(err, errSaveAfterShutdown) {
		d.logger.Warn("failed to persist active tasks", "error", err)
	}
}

var errSaveAfterShutdown = errors.New("the volunteer is shutting down")

// saveActiveTasks writes the active tasks, every pending GPU cleanup and,
// during startup recovery, the saved tasks not yet resumed. A GPU worker is
// launched only after this has succeeded with its record in the snapshot.
//
// Each attempt takes a fresh snapshot, so a retry never writes one older than
// a save that succeeded meanwhile, and no lock is held between attempts.
func (d *Daemon) saveActiveTasks() error {
	sm := d.slotManager
	if sm == nil {
		return nil
	}
	return retrySave(func() error {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
		// A shutdown saves the preserved tasks itself, after the slots
		// have ended; no later save may replace that file, and no GPU
		// worker may start on the strength of one.
		if sm.shuttingDown.Load() {
			return errSaveAfterShutdown
		}
		tasks, savedAt := d.savedSnapshot(sm.GetActivePersistableTasks())
		if len(tasks) == 0 {
			ClearActiveState(d.cfg.DataDir)
			return nil
		}
		return saveActiveState(d.cfg.DataDir, &PersistedState{SavedAt: savedAt, Tasks: tasks})
	})
}

// heldWorkUnitIDs returns the ids of every work unit this volunteer currently holds:
// its prefetch buffer (buffered, not yet started) plus its active slots (in-transit
// and running). Reported on each RequestWorkUnit so the head can release any
// reservation the volunteer no longer holds.
//
// Running units MUST be included. The head reconciles RUNNING copies against this set
// too, and releases any it does not find (TB-13) — without that, a claim held by a
// crashed client stood until the leaf's whole deadline and locked the volunteer out of
// all work. Under-reporting therefore costs real work: a running unit left out of the
// set is reaped and handed to someone else while this machine is still computing it.
func (d *Daemon) heldWorkUnitIDs() []string {
	held := d.heldWorkUnits()
	ids := make([]string, 0, len(held))
	for _, wu := range held {
		ids = append(ids, wu.ID)
	}
	return ids
}

// heldWorkUnits returns every work unit this volunteer currently holds,
// exactly once each: queued in the prefetch buffer, mid queue→slot handoff
// (popped by fillSlots, slot not yet active — TB-33), or running in a slot.
// The handoff overlaps the active set for an instant at its end, so the union
// deduplicates by work-unit ID. All buffer arithmetic (fullness, held-IDs
// reported to heads) is built on this so a unit in transition never reads as
// dropped or doubled.
func (d *Daemon) heldWorkUnits() []*runtime.WorkUnit {
	seen := make(map[string]struct{})
	var held []*runtime.WorkUnit
	add := func(wu *runtime.WorkUnit) {
		if wu == nil {
			return
		}
		if _, dup := seen[wu.ID]; dup {
			return
		}
		seen[wu.ID] = struct{}{}
		held = append(held, wu)
	}
	if q := d.prefetchQueue; q != nil {
		queued, starting := q.HeldSnapshot()
		for _, item := range queued {
			add(item.WU)
		}
		for _, item := range starting {
			add(item.WU)
		}
	}
	if sm := d.slotManager; sm != nil {
		for _, wu := range sm.ActiveWorkUnits() {
			add(wu)
		}
	}
	for _, pt := range d.pendingGPURetirements() {
		if !pt.RetireGPU.Dropped {
			add(&runtime.WorkUnit{ID: pt.WorkUnitID, LeafID: pt.LeafID, Runtime: pt.RuntimeName, ExecutionSpec: pt.ExecutionSpec})
		}
	}
	return held
}

// persistPrefetchBuffer writes the current prefetch-buffer contents (buffered,
// not-yet-started units) to disk so a non-graceful exit (crash/force-kill) does not
// strand them: on the next startup the volunteer re-enqueues them and reports them as
// held, so the head keeps their reservations instead of leaving them stranded until
// their deadline. Called every coordinator iteration so the file stays current without
// a graceful shutdown; a graceful shutdown returns buffered units to the head and
// clears the file, making the next resume a no-op.
func (d *Daemon) persistPrefetchBuffer() {
	if d.prefetchQueue == nil {
		return
	}
	items := d.prefetchQueue.Items()
	tasks := make([]PersistedTask, 0, len(items))
	for _, it := range items {
		if it.WU == nil || it.Prep == nil || it.Conn == nil {
			continue
		}
		tasks = append(tasks, PersistedTask{
			WorkUnitID:             it.WU.ID,
			LeafID:                 it.WU.LeafID,
			ServerGRPCAddress:      it.Conn.Config.GRPCAddress,
			ServerName:             it.Conn.Name,
			VolunteerID:            it.Conn.VolunteerID,
			RuntimeName:            it.WU.Runtime,
			WorkDir:                it.Prep.WorkDir,
			BinaryPath:             it.Prep.BinaryPath,
			InputPath:              it.Prep.InputPath,
			CodeArtifactURL:        it.WU.CodeArtifactURL,
			ParametersJSON:         it.WU.ParametersJSON,
			DeadlineSeconds:        it.WU.DeadlineSeconds,
			EnvVars:                it.WU.EnvVars,
			ExecutionSpec:          it.WU.ExecutionSpec,
			RscFpopsEst:            it.WU.RscFpopsEst,
			VizBundlePath:          it.Prep.VizBundlePath,
			CheckpointIntervalSecs: int32(it.WU.CheckpointIntervalSeconds),
			ReservedUntilUnix:      it.WU.ReservedUntilUnix,
			FetchedAt:              it.FetchedAt,
		})
	}
	if len(tasks) == 0 {
		ClearBufferState(d.cfg.DataDir)
		return
	}
	if err := SaveBufferState(d.cfg.DataDir, tasks); err != nil {
		d.logger.Warn("failed to persist prefetch buffer", "error", err)
	}
}

// fillSlots fills available execution slots from the pre-fetch queue. The
// picker is first-fit, not pop-head-or-give-up: a buffered unit the machine
// cannot currently fit stays in place, in order, while fitting units behind it
// may start — see PopFit for the backfill and starvation rules (TB-22).
func (d *Daemon) fillSlots(ctx context.Context) {
	for {
		slotID := d.slotManager.AvailableSlotID()
		if slotID < 0 {
			active := d.slotManager.ActiveCount()
			if d.slotFillLog.outcomeChanged(fmt.Sprint("full ", active)) {
				d.logger.Debug("fillSlots: no available slots", "active", active)
			}
			return // no available slots
		}

		picker := d.newSlotPicker(func(it *PreFetchItem, reason string) {
			// Once per unit at Info, then Debug: this check runs on a
			// 1-second tick, and per-check Info was ~30k identical
			// lines/day on a machine waiting for capacity (TB-23).
			// The Debug follow-up is logged only when the kind of
			// reason changes, for the same tick (TB-91).
			kind := refusalKind(reason)
			if it.BlockedSince.IsZero() {
				it.BlockedSince = time.Now()
				d.logger.Info("buffered work unit waiting for capacity",
					"work_unit_id", it.WU.ID, "leaf_id", it.WU.LeafID, "reason", reason)
			} else if kind != it.BlockedReason {
				d.logger.Debug("buffered work unit still waiting for capacity",
					"work_unit_id", it.WU.ID, "reason", reason)
			}
			it.BlockedReason = kind
		})
		item := d.prefetchQueue.PopFit(picker.fits, d.itemMayDelay, picker.holds)
		if item == nil {
			// Queue empty, nothing currently fits, or backfill is held for a
			// starved unit — return the slot and wait for capacity to change.
			queued := d.prefetchQueue.Len()
			if d.slotFillLog.outcomeChanged(fmt.Sprint("none_runnable ", queued)) {
				d.logger.Debug("fillSlots: no runnable buffered unit", "queue_len", queued)
			}
			d.slotManager.ReturnSlotID(slotID)
			return
		}
		// A unit is starting: the next dead end is news again.
		d.slotFillLog.outcome = ""

		// One that could no longer finish before its deadline here — its
		// leaf's run time rose, or the cores, CPU time or schedule it would
		// run under shrank, since it was fetched — goes back un-run for a
		// machine that can, rather than being started only to be stopped at
		// its deadline. A unit restarted by the volunteer is already running
		// at its head and is started as asked.
		if !item.RunStarted {
			if why := d.unitDeadlineUnfit(item.WU); why != "" {
				d.slotManager.ReturnSlotID(slotID)
				d.logger.Info("returning a buffered unit that cannot finish before its deadline here",
					"work_unit_id", item.WU.ID, "leaf_id", item.WU.LeafID, "reason", why)
				d.abandonItem(item, why)
				if item.Runtime != nil && item.Prep != nil {
					item.Runtime.Cleanup(item.Prep)
				}
				d.prefetchQueue.FinishStart(item.WU.ID)
				continue
			}
		}

		// The cores it is given, decided now against the running tasks and the
		// units still waiting, and kept for its whole run.
		item.WU.CPUGrant = d.grantCPU(item.WU, d.waitingUnits())

		startAttrs := []any{
			"work_unit_id", item.WU.ID,
			"leaf_id", item.WU.LeafID,
			"slot", slotID,
			"server", item.Conn.Name,
			"cpu_cores", item.WU.CPUGrant.Cores,
		}
		if !item.BlockedSince.IsZero() {
			startAttrs = append(startAttrs, "waited_for_capacity", time.Since(item.BlockedSince).Round(time.Second).String())
		}
		d.logger.Info("starting work unit in slot", startAttrs...)

		if err := d.slotManager.StartSlot(ctx, slotID, item, d); err != nil {
			d.logger.Error("failed to start slot", "slot", slotID, "error", err)
			d.slotManager.ReturnSlotID(slotID)
			// Return the un-run unit to the head instead of holding its reservation.
			d.abandonItem(item, "slot start failed")
			if item.Runtime != nil && item.Prep != nil {
				item.Runtime.Cleanup(item.Prep)
			}
		}
		// StartSlot saved the new slot.
		// End the handoff only now: on success the active slot carries the unit
		// (set before StartSlot returned), on failure it was abandoned to the
		// head — either way the accounting never saw it uncounted (TB-33).
		d.prefetchQueue.FinishStart(item.WU.ID)
	}
}

// slotFillLog is the slot filler's Debug memory (TB-91). The main loop runs
// the filler on a 1-second tick whether or not anything changed, and it used
// to narrate every one: 153,718 "filling slots" / "no available slots" lines
// in 21 hours on a machine whose slots were simply busy. Each narrating line
// is now logged only when what it would say differs from what it said last.
type slotFillLog struct {
	tick    string // the "filling slots" figures last logged
	outcome string // the dead end fillSlots last logged; "" after a start
}

func (l *slotFillLog) tickChanged(s string) bool    { return changedFrom(&l.tick, s) }
func (l *slotFillLog) outcomeChanged(s string) bool { return changedFrom(&l.outcome, s) }

// changedFrom reports whether s differs from *last, recording it if so.
func changedFrom(last *string, s string) bool {
	if *last == s {
		return false
	}
	*last = s
	return true
}

// refusalKind is an admission refusal's kind — its text before the first
// colon ("configured memory budget", "free system RAM", …) — so a live figure
// inside the reason, such as free RAM moving every second, is not news.
func refusalKind(reason string) string {
	kind, _, _ := strings.Cut(reason, ":")
	return kind
}

// canAccommodateWU checks whether there are enough resources to run the WU
// before admitting it to a slot. It applies these guards (only run
// what the machine can actually fit):
//
//  1. Configured budget — the sum of declared per-WU memory across active slots
//     plus this WU must stay within the volunteer's max_memory_mb, and a
//     container unit's, with the other container units', within what the
//     container engine's VM can hold (TB-85). Uses declared maxes, so it is
//     robust to container memory ramping up over time.
//  2. Real free system RAM — the machine must currently have enough available
//     memory for this WU (plus a small headroom), regardless of the configured
//     budget. Skipped on platforms where free memory can't be read.
//  3. GPU exclusivity — at most one GPU work unit per physical GPU, so concurrent
//     units never oversubscribe VRAM (the per-WU VRAM requirement isn't
//     transmitted, so admission gates on device count).
//  4. Disk workspace — free space on the data-dir volume must cover the unit's
//     enforced /work ceiling (BookedDiskMB, the same clamped number the disk
//     watchdog enforces) plus the absolute floor, so a unit buffered while disk
//     was ample doesn't start after the disk filled up (TB-24). A refused unit
//     waits in the buffer like a memory-refused one; the head's reservation
//     expiry reclaims it if space never frees.
//  5. Running-task caps — max_running_tasks, when the volunteer set one, and
//     the volunteer's max_running for this unit's leaf (leaf_override.go).
//  6. CPU budget — the running tasks' grants plus this unit's minimum cores
//     within max_cpu_cores (and container work within the engine VM's CPUs).
//
// On refusal it returns the human-readable reason; it logs nothing itself —
// callers run it on a 1-second tick and own the throttling (TB-23).
func (d *Daemon) canAccommodateWU(wu *runtime.WorkUnit) (bool, string) {
	// One read of the slot manager: the daemon clears it when it stops, while
	// the fetcher may still be asking (it reaches here through the idle-slot
	// and fit checks).
	sm := d.slotManager
	if sm == nil {
		return true, ""
	}

	// BG-16: book this WU at BookedMemMB — the same clamped number the runtime will
	// enforce — so admission and enforcement share one denominator. A declared 0 is
	// bounded to the per-task default; a huge declaration is clamped to the budget
	// of the unit's runtime (bookedMemMB, TB-85): for a container unit the
	// configured one clipped to the container engine's VM where there is one
	// (TB-63), for a native or WASM unit the configured one.
	wuMemoryMB := d.bookedMemMB(wu)

	// 0. The declaration itself. A unit that declares more than the budget is
	// never started clamped below what its leaf asked for (TB-79): the head
	// handed it out against a stale advertisement (a limit lowered since, a
	// VM clip it has not been told yet), and the buffer sweep gives such a
	// unit back un-run. This guard keeps admission honest in the meantime.
	if ok, why := d.memoryDeclarationFits(wu); !ok {
		return false, why
	}

	// 1. Configured memory budget: everything running, whatever its runtime,
	// within max_memory_mb.
	hostMemoryMB := d.HostMemoryBudgetMB()
	if hostMemoryMB > 0 {
		activeMemoryMB := sm.TotalActiveMemoryMB(d.bookedMemMB)
		if activeMemoryMB+wuMemoryMB > hostMemoryMB {
			return false, fmt.Sprintf("configured memory budget: %d MB active + %d MB unit exceeds max_memory_mb %d",
				activeMemoryMB, wuMemoryMB, hostMemoryMB)
		}
	}
	// 1b. Container memory budget (TB-85): the container units all run inside
	// the container engine's VM, so together they stay within what it can hold.
	// A native or WASM unit runs on the machine itself and is not booked here —
	// it used to be, against the VM's figure, so a 128 MB native unit could not
	// start beside a 768 MB container on a 1,024 MB limit.
	if vmMemoryMB := d.ContainerMemoryBudgetMB(); isContainerUnit(wu) && vmMemoryMB > 0 &&
		(hostMemoryMB <= 0 || vmMemoryMB < hostMemoryMB) {
		activeContainerMB := sm.TotalActiveMemoryMB(d.bookedContainerMemMB)
		if activeContainerMB+wuMemoryMB > vmMemoryMB {
			return false, fmt.Sprintf("container memory budget: %d MB of container work active + %d MB unit exceeds the %d MB the container engine's VM can hold",
				activeContainerMB, wuMemoryMB, vmMemoryMB)
		}
	}

	// 2. Real free system RAM (already reflects memory used by active containers).
	if freeMB, ok := freeSystemMemoryMB(); ok {
		if freeMB < wuMemoryMB+freeMemoryHeadroomMB {
			return false, fmt.Sprintf("free system RAM: %d MB free, unit needs %d MB + %d MB headroom",
				freeMB, wuMemoryMB, freeMemoryHeadroomMB)
		}
	}

	// 3. GPU exclusivity: one GPU work unit per physical GPU.
	if wu.ExecutionSpec.GPURequired {
		if !d.gpuFits(wu, true) || d.vendorSlotsFull(wu.ExecutionSpec, sm) {
			return false, "no compatible GPU is free for this runtime and memory budget"
		}
		gpuCount := len(d.advertisedHardware().GetGpus())
		if gpuCount > 0 && sm.ActiveGPUCount() >= gpuCount {
			return false, fmt.Sprintf("all GPUs busy: %d of %d running GPU work units",
				sm.ActiveGPUCount(), gpuCount)
		}
	}

	// 4. Disk workspace on the data-dir volume, at the unit's enforced ceiling.
	if d.limiter != nil {
		wuDiskMB := runtime.BookedDiskMB(int(wu.ExecutionSpec.MaxDiskMB), d.cfg.ResourceLimits.MaxDiskGB*1024)
		if err := d.limiter.CheckDiskSpace(d.cfg.DataDir, wuDiskMB+DiskFloorMB); err != nil {
			return false, fmt.Sprintf("disk workspace: unit's /work ceiling is %d MB + %d MB floor, but: %v",
				wuDiskMB, DiskFloorMB, err)
		}
	}

	// 5. The optional cap on running tasks (max_running_tasks). Checked
	// before the CPU budget, so a refusal for cores means every other check
	// passed (coreWaitFor).
	if limit := d.maxRunningTasks(); limit > 0 {
		if running := sm.ActiveCount(); running >= limit {
			return false, fmt.Sprintf("running tasks cap: %d task(s) running, max_running_tasks is %d", running, limit)
		}
	}
	// 5b. The volunteer's cap on this leaf's running tasks, also before the
	// CPU budget.
	if limit := d.leafMaxRunning(wu.LeafID); limit > 0 {
		if running := sm.ActiveCountForLeaf(wu.LeafID); running >= limit {
			return false, fmt.Sprintf("leaf running limit: %d of this leaf's tasks running, and you set it to run at most %d at once", running, limit)
		}
	}

	// 6. Configured CPU budget (TB-75): the cores granted to the
	// running tasks plus this unit's minimum must stay within max_cpu_cores,
	// and a container unit's, with the other container tasks', within the
	// container engine VM's CPUs (TB-85). How many run at once follows: N
	// cores run up to N one-core tasks, fewer wider ones. Always the last
	// check (coreWaitFor).
	wuCores := d.bookedCPUCores(wu)
	hostCores := d.HostCPUBudgetCores()
	if hostCores > 0 {
		activeCores := sm.TotalActiveCPUCores(d.bookedCPUCores)
		if activeCores+wuCores > hostCores {
			return false, fmt.Sprintf("configured CPU budget: %d core(s) booked by running tasks + %d for this unit exceeds max_cpu_cores %d",
				activeCores, wuCores, hostCores)
		}
	}
	if vmCores := d.ContainerCPUBudgetCores(); isContainerUnit(wu) && vmCores > 0 &&
		(hostCores <= 0 || vmCores < hostCores) {
		activeContainerCores := sm.TotalActiveCPUCores(d.bookedContainerCPUCores)
		if activeContainerCores+wuCores > vmCores {
			return false, fmt.Sprintf("container CPU budget: %d core(s) booked by running container tasks + %d for this unit exceeds the %d CPUs of the container engine's VM",
				activeContainerCores, wuCores, vmCores)
		}
	}

	return true, ""
}

// mayDelayAdmission reports whether starting candidate now could postpone
// blocked's own future admission — the delay test the backfill starvation cap
// gates on (TB-45; EASY backfilling's rule, specialized to this admission
// model). The declared bookings decide: when both units fit the configured
// budgets TOGETHER, capacity that frees enough to admit blocked can never be
// re-consumed by candidate, so candidate is harmless whatever the current
// running set looks like. Real free system RAM is deliberately not consulted:
// it cannot be projected to blocked's future admission moment, and candidate
// already passed the live free-RAM guard (canAccommodateWU) to be startable
// at all.
//
// Unknown shapes (nil units) count as delaying, keeping the cap's protection.
func (d *Daemon) mayDelayAdmission(blocked, candidate *runtime.WorkUnit) bool {
	if blocked == nil || candidate == nil {
		return true
	}

	// Configured memory budgets: harmless iff both bookings fit them together —
	// max_memory_mb always, and the container engine VM's budget when both are
	// container units (TB-85).
	bothContainer := isContainerUnit(blocked) && isContainerUnit(candidate)
	blockedMemMB, candMemMB := d.bookedMemMB(blocked), d.bookedMemMB(candidate)
	if hostMemoryMB := d.HostMemoryBudgetMB(); hostMemoryMB > 0 && blockedMemMB+candMemMB > hostMemoryMB {
		return true
	}
	if vmMemoryMB := d.ContainerMemoryBudgetMB(); bothContainer && vmMemoryMB > 0 && blockedMemMB+candMemMB > vmMemoryMB {
		return true
	}

	// GPU exclusivity: two GPU units co-run only when two physical GPUs exist.
	if blocked.ExecutionSpec.GPURequired && candidate.ExecutionSpec.GPURequired {
		gpuCount := len(d.advertisedHardware().GetGpus())
		if gpuCount < 2 {
			return true
		}
	}

	// Disk workspace: harmless iff the volume's free space covers both units'
	// enforced /work ceilings plus the floor, so candidate running at its
	// ceiling still leaves blocked's own admission headroom.
	if d.limiter != nil {
		maxDiskMB := d.cfg.ResourceLimits.MaxDiskGB * 1024
		blockedDiskMB := runtime.BookedDiskMB(int(blocked.ExecutionSpec.MaxDiskMB), maxDiskMB)
		candDiskMB := runtime.BookedDiskMB(int(candidate.ExecutionSpec.MaxDiskMB), maxDiskMB)
		if err := d.limiter.CheckDiskSpace(d.cfg.DataDir, blockedDiskMB+candDiskMB+DiskFloorMB); err != nil {
			return true
		}
	}

	// Configured CPU budgets (TB-75, TB-85): harmless iff both bookings fit
	// them together, as for memory.
	bookedCores := d.bookedCPUCores(blocked) + d.bookedCPUCores(candidate)
	if hostCores := d.HostCPUBudgetCores(); hostCores > 0 && bookedCores > hostCores {
		return true
	}
	if vmCores := d.ContainerCPUBudgetCores(); bothContainer && vmCores > 0 && bookedCores > vmCores {
		return true
	}

	return false
}

// itemMayDelay adapts mayDelayAdmission to the prefetch queue's item type.
func (d *Daemon) itemMayDelay(blocked, candidate *PreFetchItem) bool {
	var b, c *runtime.WorkUnit
	if blocked != nil {
		b = blocked.WU
	}
	if candidate != nil {
		c = candidate.WU
	}
	return d.mayDelayAdmission(b, c)
}

// shouldFetch checks whether the fetcher should request ANY work right now.
// Returns false when the scheduler says no, when the data-dir volume is below
// the absolute free-space floor, or when no enabled leaf currently passes its
// per-leaf disk gate (TB-24 — the gate is per leaf: what a fetch requires free
// is each leaf's own declared need, never the whole max_disk_gb allowance; see
// disk_gate.go). Which specific leafs are fetchable is the fetcher's per-leaf
// skip, driven by the same leafDiskGate.
//
// Every call sweeps the gate of EVERY fetchable leaf — not just until the
// first one passes — and keeps one notice and one WARN per gated leaf current
// (noteLeafDiskGated / noteLeafDiskGatePassed). With mixed leafs the machine
// keeps fetching, so the answer here stays true, and the gated leaf used to be
// the one surface a volunteer never heard about: a tester lost a night of his
// biggest leaf's work to a gate that only the per-leaf API verdict mentioned,
// with nothing above Debug in the log and nothing in the notice ring (TB-70).
func (d *Daemon) shouldFetch() bool {
	// Check scheduler.
	if d.scheduler != nil && !d.scheduler.ShouldRun() {
		if d.scheduleClosedLogged.CompareAndSwap(false, true) {
			d.logger.Debug("shouldFetch: scheduler says don't run")
		}
		return false
	}
	if d.scheduleClosedLogged.CompareAndSwap(true, false) {
		d.logger.Debug("shouldFetch: scheduler allows running again")
	}

	if d.limiter == nil {
		return true
	}

	// The absolute floor: below this nothing runs at all.
	if err := d.limiter.CheckDiskSpace(d.cfg.DataDir, DiskFloorMB); err != nil {
		d.stallDiskGateDaemonWide(fmt.Sprintf("free space on the data dir (%s) is below the %d MB floor the fetch gate needs to run any work: %v",
			d.cfg.DataDir, DiskFloorMB, err), 0)
		return false
	}

	leafs := d.enabledLeafsByHead()
	if len(leafs) == 0 {
		// No cached leaf catalog (e.g. a head that doesn't surface GetHeadInfo):
		// gate the any-leaf request on the unknown-need fallback, since the
		// leaf's real requirement is unknowable here. No leaf is enabled, so no
		// leaf is blocked by its own gate any more either.
		d.resolveLeafDiskGatesExcept(nil)
		if ok, reason := d.leafDiskGate(anyLeafInfo); !ok {
			d.stallDiskGateDaemonWide(reason, d.leafRaiseToGB(anyLeafInfo))
			return false
		}
		d.clearDiskGateWarning()
		return true
	}

	var gatedLabel, gatedReason string
	sawFetchable, anyPasses := false, false
	swept := make(map[string]bool, len(leafs))
	for _, hl := range leafs {
		leaf := hl.leaf
		// A leaf that requires a GPU this machine does not offer is refused by
		// the head whatever its disk verdict, so it neither justifies fetching
		// nor supplies the representative disk reason — a disk remedy quoted
		// for it (raise max_disk_gb) could not change the outcome (TB-30).
		if d.leafNeedsAbsentGPU(leaf) {
			continue
		}
		sawFetchable = true
		swept[leaf.ID] = true
		ok, reason := d.leafDiskGate(leaf)
		if ok {
			anyPasses = true
			d.noteLeafDiskGatePassed(leaf)
			continue
		}
		d.noteLeafDiskGated(hl.head, leaf, reason)
		if gatedLabel == "" {
			gatedLabel = leafLabel(leaf)
			gatedReason = reason
		}
	}
	// A leaf that left the sweep — disabled by the volunteer, retired by its
	// head, or newly GPU-impossible — is no longer held back by its disk gate.
	d.resolveLeafDiskGatesExcept(swept)
	if !sawFetchable {
		// Every enabled leaf needs a GPU this machine does not offer — a
		// permanent capability mismatch, not a disk stall. `leafs list` and
		// `doctor` name it per leaf (TB-21).
		d.logger.Debug("shouldFetch: every enabled leaf requires a GPU this machine does not offer")
		return false
	}
	if anyPasses {
		d.clearDiskGateWarning()
		return true
	}
	// Every fetchable leaf is disk-gated. Each carries its own notice from the
	// sweep above; this is the log's one machine-wide WARN — the volunteer is
	// idle, not merely narrowed — naming a representative leaf (an unnamed
	// "this leaf" sent a tester hunting through the catalog for which leaf the
	// numbers belonged to, TB-30).
	d.warnDiskGateOnce(fmt.Sprintf("every enabled leaf is disk-gated — e.g. %s: %s", gatedLabel, gatedReason))
	return false
}

// leafLabel is the name a log line or notice calls a leaf by: its slug, or
// its id for a leaf the head gave no slug.
func leafLabel(leaf CachedLeafInfo) string {
	if leaf.Slug != "" {
		return leaf.Slug
	}
	return leaf.ID
}

// leafRequiresGPU reports whether this leaf's units need a GPU: either of the
// two gpu_required flags, because dispatch ORs them (TB-21).
func leafRequiresGPU(leaf CachedLeafInfo) bool {
	if leaf.ExecutionSpec != nil && leaf.ExecutionSpec.GPURequired {
		return true
	}
	return leaf.ResourceRequirements != nil && leaf.ResourceRequirements.GPURequired
}

// A GPU may still be advertised for other runtimes even when this host
// cannot pass it through to a container. Avoid fetching those units.
func (d *Daemon) leafNeedsAbsentGPU(leaf CachedLeafInfo) bool {
	leaf = leaf.fetchShape()
	if !leafRequiresGPU(leaf) {
		return false
	}
	if !d.HasGPU() {
		return true
	}
	if leaf.HasPinnedAlternatives {
		// The common requirement says a GPU is needed. Only the
		// assignment identifies which runtime must be able to bind it.
		return false
	}
	return !d.gpuFits(leafShapeUnit(leaf), false)
}

// leafRuntimeVerdict classifies a leaf against what this machine advertised to
// one head, mirroring the head's own dispatch gate: a leaf's runtime must be
// among the runtimes the volunteer advertised to that head, and what it
// advertises is the registered runtimes filtered by per-head trust
// (advertisedForServer). It returns the runtime the leaf needs — "container",
// "native", or "" for a leaf that is never refused on runtime grounds (a WASM-
// capable leaf, since WASM is always registered and always trusted, or a leaf
// with no published spec, where the per-unit gates decide) — plus whether that
// runtime is missing from this machine's registry and whether the head is
// untrusted for it. A container leaf needs a registered container runtime and
// per-head CONTAINER trust; a native-only leaf (native binaries, no wasm) needs
// per-head NATIVE trust (a trusted head implies the runtime is registered —
// buildRuntimeRegistry constructs native when any head is trusted for it). A
// nil registry reports nothing missing. Shared by the readiness banner
// (readinessCounts, PB-5) and the fetcher's pre-request skip (TB-49), so the two
// cannot disagree about which leafs this machine can be handed.
func leafRuntimeVerdict(leaf CachedLeafInfo, registry *RuntimeRegistry, srv config.ServerConfig) (rt string, missing, untrusted bool) {
	es := leaf.ExecutionSpec
	if es == nil {
		return "", false, false
	}
	if es.Image != "" {
		rt = "container"
	} else {
		wasmCapable, nativeCapable := false, false
		for k := range es.Binaries {
			if strings.EqualFold(k, "wasm") {
				wasmCapable = true
			} else {
				nativeCapable = true
			}
		}
		if !nativeCapable || wasmCapable {
			return "", false, false
		}
		rt = "native"
	}
	missing = registry != nil && registry.GetRuntime(rt) == nil
	untrusted = !srv.TrustsRuntime(rt)
	return rt, missing, untrusted
}

// headLeaf is an enabled leaf together with the name of the head it is
// enabled on, for the log lines and notices that name both.
type headLeaf struct {
	head string
	leaf CachedLeafInfo
}

// enabledLeafsByHead returns the enabled leafs across every attached head,
// each paired with its head's name.
func (d *Daemon) enabledLeafsByHead() []headLeaf {
	if d.multiClient == nil {
		return nil
	}
	var out []headLeaf
	for _, srv := range d.multiClient.Servers() {
		for _, leaf := range d.enabledLeafs(srv.Name) {
			out = append(out, headLeaf{head: srv.Name, leaf: leaf})
		}
	}
	return out
}

// allEnabledLeafs returns the enabled leafs across every attached head.
func (d *Daemon) allEnabledLeafs() []CachedLeafInfo {
	var out []CachedLeafInfo
	for _, hl := range d.enabledLeafsByHead() {
		out = append(out, hl.leaf)
	}
	return out
}

// noteUnstattableImageStore logs — once per path per daemon run — that the
// engine-reported image-store path cannot be examined from this host, so the
// disk gate does not gate on it. INFO, not WARN: on the documented
// Windows/macOS podman-machine setup this is the normal state of the world.
func (d *Daemon) noteUnstattableImageStore(path string) {
	d.diskGateMu.Lock()
	if d.unstattableStores == nil {
		d.unstattableStores = make(map[string]bool)
	}
	already := d.unstattableStores[path]
	d.unstattableStores[path] = true
	d.diskGateMu.Unlock()
	if already {
		return
	}
	d.logger.Info("image-store free space cannot be determined from this host (engine-internal path); not gating work fetching on it — the engine enforces its own storage limits",
		"path", path)
}

// The client work buffer's queue depth is the hard ceiling on the number of
// un-run descriptors it may hold. The buffer's real "full" gate is hours-based
// (workBufferFull); the depth is a safety bound, so that a misbehaving head or
// a leaf with tiny units cannot make the buffer grow without bound, and it
// scales with the machine so it is not the binding constraint on a large one:
// workBufferQueueUnitsPerSlot per execution slot, never fewer than
// minWorkBufferQueueDepth. A flat 256 bound a 256-slot machine whose two-hour
// buffer of 13-minute units is some 2,400 units. Sixteen per slot holds two
// hours of units as short as 7.5 minutes; a slot with sixteen shorter ones
// queued still has far more runway than the time between two requests. Every
// limit that can refuse a unit is one the ask obeys: the fetcher asks for no
// more than the queue has room for and nothing while it is full (Fetcher.ask).
const (
	minWorkBufferQueueDepth     = 256
	workBufferQueueUnitsPerSlot = 16
)

// workBufferQueueDepthFor is the queue depth for a machine with the given
// number of execution slots.
func workBufferQueueDepthFor(slots int) int {
	if depth := slots * workBufferQueueUnitsPerSlot; depth > minWorkBufferQueueDepth {
		return depth
	}
	return minWorkBufferQueueDepth
}

// fallbackBufferUnitsPerSlot bounds the buffer when no per-unit time estimate is
// available: the leaf has not completed here yet, the head carries no leaf-level
// estimate, and the units bring no FP-ops figure (or there is no benchmark to
// apply one to). Without a time estimate the hours-based target can't be
// computed, so we fall back to a small unit-count buffer (this many descriptors
// per slot) so the volunteer still pre-fetches a little without unboundedly
// hoarding reservations. It binds only until the leaf's first completion here
// (TB-84): from then on the learned median books every unit.
const fallbackBufferUnitsPerSlot = 2

// maxSlots is how many tasks this machine can run at once (>= 1): the most
// units of any one enabled leaf the CPU and memory budgets hold together
// (runnableAtOnce), or, when more than that, how many units of the enabled
// leafs run together when the buffer holds work of every one of them
// (runnableTogether), bounded by max_running_tasks when the volunteer set one
// and by the slot pool. The work buffer and the idle-slot diagnostics count
// in these slots — work_buffer_hours per task that can run. It used to be
// max_concurrent_tasks, which defaulted to 1 whatever the budgets allowed.
func (d *Daemon) maxSlots() int {
	n := d.runnableAtOnce()
	if together := d.runnableTogether(); together > n {
		n = together
	}
	return d.withinSlotLimits(n)
}

// withinSlotLimits bounds a count of tasks by max_running_tasks when the
// volunteer set one and by the slot pool, and keeps it at one at least.
func (d *Daemon) withinSlotLimits(n int) int {
	if limit := d.maxRunningTasks(); limit > 0 && limit < n {
		n = limit
	}
	if sm := d.slotManager; sm != nil {
		if pool := sm.Size(); pool < n {
			n = pool
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// maxRunningTasks is the volunteer's optional cap on running tasks
// (max_running_tasks); 0 when none is set.
func (d *Daemon) maxRunningTasks() int {
	if d.cfg == nil || d.cfg.MaxRunningTasks < 0 {
		return 0
	}
	return d.cfg.MaxRunningTasks
}

// runnableAtOnce is the most units of one enabled leaf the budgets run
// together: for each leaf, its runtime's CPU budget over the leaf's minimum
// cores and its memory budget over the leaf's booked memory, whichever is
// fewer; the largest of those. With no leaf known yet it is the CPU budget
// (one-core units). A mix of leafs can run fewer together than that (a
// memory-heavy leaf beside a light one), or more, when the leafs are held by
// different limits (runnableTogether).
func (d *Daemon) runnableAtOnce() int {
	best := 0
	for _, leaf := range d.allEnabledLeafs() {
		if n := d.leafRunnableAtOnce(leaf); n > best {
			best = n
		}
	}
	if best == 0 {
		best = d.HostCPUBudgetCores()
	}
	return best
}

// leafRunnableAtOnce is how many units of leaf the budgets of its runtime
// run together, each at its minimum cores (after the volunteer's cores
// override) and booked memory, and no more than the volunteer's max_running
// for the leaf (at least one).
func (d *Daemon) leafRunnableAtOnce(leaf CachedLeafInfo) int {
	n, _ := d.leafBudgetAtOnce(leaf)
	if limit := d.leafMaxRunning(leaf.ID); limit > 0 && limit < n {
		return limit
	}
	return n
}

// leafBudgetAtOnce is the scheduler's per-leaf capacity before applying any
// running-task caps. Keep its explanation alongside the arithmetic so clients
// never have to reproduce the VM and memory booking rules.
func (d *Daemon) leafBudgetAtOnce(leaf CachedLeafInfo) (int, string) {
	hostCores, hostMem := d.HostCPUBudgetCores(), d.HostMemoryBudgetMB()
	cores, memMB := hostCores, hostMem
	if requiredRuntimeForLeaf(leaf) == runtime.RuntimeContainer {
		cores, memMB = d.ContainerCPUBudgetCores(), d.ContainerMemoryBudgetMB()
	}
	n := math.MaxInt32
	limit := "CPU budget"
	if cores > 0 {
		minCores, _ := d.effectiveCoreRange(leaf)
		if minCores > cores {
			minCores = cores
		}
		n = cores / minCores
		if cores < hostCores {
			limit = "container VM CPU budget"
		}
	}
	if memMB > 0 && leaf.ExecutionSpec != nil {
		if booked := runtime.BookedMemMB(int(leaf.ExecutionSpec.MaxMemoryMB), memMB); booked > 0 && memMB/booked < n {
			n = memMB / booked
			limit = "memory budget"
			if memMB < hostMem {
				limit = "container VM memory budget"
			}
		}
	}
	return max(1, n), limit
}

// runnableTogether is how many units of the enabled leafs the budgets run at
// once when the buffer holds work of every one of them: a unit shaped like
// each leaf's declaration, one leaf after another and round after round,
// placed on an idle machine by the admission ledger (budgetLedger), each at
// the fewest cores it would be granted, up to the first that would wait only
// for cores — the "together" figure of the run preview (RunPreview), which
// places the same units the same way with their grants. A grant takes only
// cores no unit behind it could use, so the count is the same.
//
// It is what counts when the leafs are held by different limits: a leaf the
// volunteer runs one of at a time beside a container leaf the engine's VM runs
// one of at a time run two tasks between them, though each alone runs one.
// Counting the most parallel leaf alone, the machine believed it had one slot
// while it ran two, so an idle slot could not be reported and the buffer, and
// with it the fetch, were sized for one.
//
// Only leafs this machine can be handed are placed: not one that needs a GPU
// it does not offer, one that can never start here, or one whose runtime it
// does not offer that leaf's head — the fetcher never asks for those, and a
// slot counted for them would be one nothing can fill. 0 when no such leaf is
// known.
func (d *Daemon) runnableTogether() int {
	leafs := d.handableLeafs()
	if len(leafs) == 0 {
		return 0
	}
	rounds := 0
	bookings := make([]budgetBooking, len(leafs))
	for i, hl := range leafs {
		if n := d.leafRunnableAtOnce(hl.leaf); n > rounds {
			rounds = n
		}
		bookings[i] = d.bookingOf(leafShapeUnit(hl.leaf))
	}
	// No leaf runs more units than it runs alone, and a round places one of
	// each, so the most parallel leaf's figure is enough rounds.
	rounds = d.withinSlotLimits(rounds)
	ledger := d.emptyLedger()
	started := 0
	for round := 0; round < rounds; round++ {
		for _, b := range bookings {
			if !ledger.admits(b, false) {
				if ledger.admits(b, true) {
					return started // the slot filler holds the free cores for it
				}
				continue
			}
			ledger.takeBooking(b, b.cores)
			started++
		}
	}
	return started
}

// handableLeafs is the enabled leafs, each with its head, that heads can hand
// this machine and that can start on it: the run preview's runnable leafs,
// less those whose runtime this machine does not offer their head
// (leafRuntimeVerdict, the fetcher's own pre-request skip).
func (d *Daemon) handableLeafs() []headLeaf {
	if d.multiClient == nil {
		return nil
	}
	var out []headLeaf
	for _, srv := range d.multiClient.Servers() {
		for _, leaf := range d.enabledLeafs(srv.Name) {
			if d.leafNeedsAbsentGPU(leaf) || d.cannotStartReason(leaf) != "" {
				continue
			}
			if _, missing, untrusted := leafRuntimeVerdict(leaf, d.runtimeRegistry, srv.Config); missing || untrusted {
				continue
			}
			out = append(out, headLeaf{head: srv.Name, leaf: leaf})
		}
	}
	return out
}

// slotPoolSize is how many execution slots the daemon allocates at start: as
// many as the machine has CPUs, or the configured core budget or task cap if
// either is larger. Every task holds at least one core, so no more can run at
// once; admission, not the pool, decides how many do.
func slotPoolSize(cfg *config.Config) int {
	n := goruntime.NumCPU()
	if cfg != nil {
		if cfg.ResourceLimits.MaxCPUCores > n {
			n = cfg.ResourceLimits.MaxCPUCores
		}
		if cfg.MaxRunningTasks > n {
			n = cfg.MaxRunningTasks
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// slotPicker asks the slot picker's questions about buffered units, for
// PopFit and HasRunnable alike, so the watchdog asks exactly what the picker
// asks (TB-45): fits is admission (canAccommodateWU), and passes each refusal
// to onRefusal when that is set; holds is the cores veto (coreWait.holdsBack).
// One picker serves one scan, remembering which units wait only for cores, so
// each unit's admission is worked out once per scan.
type slotPicker struct {
	d         *Daemon
	onRefusal func(it *PreFetchItem, reason string)
	waits     map[*PreFetchItem]coreWait
}

func (d *Daemon) newSlotPicker(onRefusal func(it *PreFetchItem, reason string)) *slotPicker {
	return &slotPicker{d: d, onRefusal: onRefusal, waits: make(map[*PreFetchItem]coreWait)}
}

func (p *slotPicker) fits(it *PreFetchItem) bool {
	if it == nil || it.WU == nil {
		return false
	}
	ok, reason := p.d.canAccommodateWU(it.WU)
	if !ok {
		if w, forCores := p.d.coreWaitFor(it.WU, reason); forCores {
			p.waits[it] = w
		}
		if p.onRefusal != nil {
			p.onRefusal(it, reason)
		}
	}
	return ok
}

func (p *slotPicker) holds(blocked, candidate *PreFetchItem) bool {
	w, waiting := p.waits[blocked]
	return waiting && candidate != nil && candidate.WU != nil && w.holdsBack(p.d, candidate.WU)
}

// waitingForCores reports whether the scan met a unit refused only for cores.
func (p *slotPicker) waitingForCores() bool {
	return len(p.waits) > 0
}

// waitingUnits is the work units waiting in the buffer, in order — what a
// starting unit's grant sets cores aside for (grantCPU).
func (d *Daemon) waitingUnits() []*runtime.WorkUnit {
	q := d.prefetchQueue
	if q == nil {
		return nil
	}
	queued, _ := q.HeldSnapshot()
	wus := make([]*runtime.WorkUnit, 0, len(queued))
	for _, it := range queued {
		if it != nil && it.WU != nil {
			wus = append(wus, it.WU)
		}
	}
	return wus
}

// estSecondsForUnit estimates wall-clock seconds for one unit of a leaf — the
// figure every held unit is booked at (bufferedSeconds, the GPU class, the
// refill trigger, the status API's remaining time) — from the best evidence
// there is, in this order:
//
//  1. the unit's FP-ops estimate × the leaf's learned seconds per FP-op, once
//     the leaf has completed here with FP-ops figures (TB-58): the only source
//     that scales each unit by its own size;
//  2. the median seconds of the leaf's completions on this machine (TB-58's
//     UnitSeconds): the figure that carries a leaf whose units publish no
//     FP-ops estimate at all, which every leaf on the fleet heads is (TB-84);
//  3. the unit's FP-ops estimate against this host's CPU benchmark;
//  4. the leaf-level, benchmark-independent estimate the head carries on
//     CachedLeafInfo (#29) — last of the real sources because TB-34 found it
//     can sit far below the units' real size, so a per-unit FP-ops figure
//     outranks it;
//  5. 0: nothing is known, and the buffer is bounded by the unit count.
//
// Before TB-84 this returned 0 for any unit without an FP-ops figure before
// consulting anything, so on the fleet — where no leaf publishes one — the
// hours target never bound: every host held the unit-count fallback (two per
// slot) whatever work_buffer_hours said, while the ask, sized by
// leafEstSeconds (which did read the medians), was hours-sized, and the
// surplus went back to the head every round.
func (d *Daemon) estSecondsForUnit(leafID string, rscFpopsEst float64) float64 {
	if d.durations != nil {
		if rscFpopsEst > 0 {
			if rate, ok := d.durations.SecondsPerFpop(leafID); ok {
				return rscFpopsEst * rate
			}
		}
		if sec, ok := d.durations.UnitSeconds(leafID); ok {
			return sec
		}
	}
	if rscFpopsEst > 0 && d.benchmarkFPOPS > 0 {
		return rscFpopsEst / d.benchmarkFPOPS
	}
	if d.leafCache != nil {
		if leaf, ok := d.leafCache.LeafByID(leafID); ok && leaf.EstimatedDurationSeconds > 0 {
			return leaf.EstimatedDurationSeconds
		}
	}
	return 0
}

// leafEstSeconds estimates wall-clock seconds for one unit of a leaf to size the
// batch request to it (#29). Once the leaf has completed on this machine it is
// the median of those completions (TB-58); until then it is the leaf-level,
// benchmark-INDEPENDENT estimate the head carries on CachedLeafInfo. Neither
// divides by the local benchmark, so it stays non-zero on un-benchmarked hosts —
// the exact case the old FP-ops-only seam tripped to 0, leaving the flat ceiling
// to bind. Since TB-84 the per-unit estimate (estSecondsForUnit) reads the same
// sources, so the ask and the booking agree on a unit's size.
// Returns 0 only when the head supplied no estimate and nothing has been learned.
func (d *Daemon) leafEstSeconds(leaf CachedLeafInfo) float64 {
	sec := leaf.EstimatedDurationSeconds
	if d.durations != nil {
		if learned, ok := d.durations.UnitSeconds(leaf.ID); ok {
			sec = learned
		}
	}
	// TB-34: fold in what the last ARRIVED unit of this leaf implies under the
	// current per-unit estimate. Taking the max corrects the over-ask case — a
	// leaf-level estimate far below the units' real size asked for 60× what the
	// buffer could hold, and completions never correct it because the returned
	// tail never produces any. When the leaf-level figure is the larger one it
	// still wins (smaller asks are the safe direction).
	d.arrivalEstMu.Lock()
	fpops := d.arrivalFpopsEst[leaf.ID]
	d.arrivalEstMu.Unlock()
	if arr := d.estSecondsForUnit(leaf.ID, fpops); arr > sec {
		sec = arr
	}
	if sec <= 0 {
		return 0
	}
	return sec
}

// noteArrivalEstimate records the FP-ops estimate of a just-arrived unit of the
// leaf (see arrivalFpopsEst). Called by the fetcher per arrival; a unit with no
// FP-ops figure records nothing (the previous figure stands). Units of one leaf
// are near-uniform, so the latest observation is the batch signal with no
// windowing machinery.
func (d *Daemon) noteArrivalEstimate(leafID string, rscFpopsEst float64) {
	if leafID == "" || rscFpopsEst <= 0 {
		return
	}
	d.arrivalEstMu.Lock()
	if d.arrivalFpopsEst == nil {
		// Lazy init: test daemons are built as struct literals without the constructor.
		d.arrivalFpopsEst = make(map[string]float64)
	}
	d.arrivalFpopsEst[leafID] = rscFpopsEst
	d.arrivalEstMu.Unlock()
}

// bufferTargetSeconds is the total seconds of work the client work buffer aims
// to hold: work_buffer_hours hours per execution slot (bufferSecondsPerSlot).
// Sizing in hours (rather than a unit count) keeps the buffer meaningful
// across leafs whose units span seconds to hours. Returns 0 when buffering is
// disabled by config (hours == 0).
func (d *Daemon) bufferTargetSeconds() float64 {
	return d.bufferSecondsPerSlot() * float64(d.maxSlots())
}

// bufferSecondsPerSlot is the work one slot's share of the buffer holds:
// work_buffer_hours of wall-clock time, in the seconds of running that every
// unit is booked at (a unit's learned duration leaves out the time it was
// paused). Under a CPU time limit a slot runs only that share of the time
// (cpuTimeFraction), so the same hours hold that share of the work - without
// it a 50 % limit would buffer twice the hours asked for, and units would wait
// in the buffer toward their deadline. 0 when buffering is disabled.
func (d *Daemon) bufferSecondsPerSlot() float64 {
	hours := d.cfg.WorkBufferHours
	if hours <= 0 {
		return 0
	}
	return hours * 3600 * d.cpuTimeFraction()
}

// cpuTimeFraction is the share of the time work runs: max_cpu_time_pct as a
// fraction, 1 when no limit is set.
func (d *Daemon) cpuTimeFraction() float64 {
	if d.cfg == nil {
		return 1
	}
	return float64(d.cfg.ResourceLimits.CPUTimePct()) / 100
}

// gpuSlots is how many execution slots GPU-required units can occupy at once:
// one per physical GPU (canAccommodateWU's exclusivity guard), never more than
// the slot count. With no GPU detected there is no GPU-specific bound — the
// head should not be dispatching GPU work here at all (leafNeedsAbsentGPU) —
// so the slot count is returned and the GPU class collapses into the whole.
func (d *Daemon) gpuSlots() int {
	slots := d.maxSlots()
	if n := len(d.advertisedHardware().GetGpus()); n > 0 && n < slots {
		return n
	}
	return slots
}

// gpuBufferTargetSeconds is the hours target for the GPU class of buffered work:
// work_buffer_hours per GPU-capable slot (TB-48). The global target sizes the
// buffer by slots alone, but GPU-required units can only ever drain through
// gpuSlots of them, so on a one-GPU host with many CPU slots the global figure
// let the buffer hold slots × hours of GPU units of which one ran, the rest
// waiting until the 90 %-of-deadline drop. GPU units count against BOTH this
// and the global target (they occupy slots too); everything else counts against
// the global target only. Returns 0 when buffering is disabled (hours == 0).
func (d *Daemon) gpuBufferTargetSeconds() float64 {
	return d.bufferSecondsPerSlot() * float64(d.gpuSlots())
}

// bufferedGPUSeconds is bufferedSeconds restricted to GPU-required units —
// the fill measured against gpuBufferTargetSeconds. Same full-booking
// (conservative, acceptance-side) view as bufferedSeconds.
func (d *Daemon) bufferedGPUSeconds() float64 {
	var total float64
	for _, wu := range d.heldWorkUnits() {
		if wu.ExecutionSpec.GPURequired {
			total += d.estSecondsForUnit(wu.LeafID, wu.RscFpopsEst)
		}
	}
	return total
}

// bufferedGPUUnitCount counts held GPU-required units (the unit-count fallback
// view of the GPU class).
func (d *Daemon) bufferedGPUUnitCount() int {
	n := 0
	for _, wu := range d.heldWorkUnits() {
		if wu.ExecutionSpec.GPURequired {
			n++
		}
	}
	return n
}

// fallbackGPUBufferUnits is the GPU class's unit-count cap when no hours
// estimate is available: the same per-slot multiple as fallbackBufferUnits,
// over GPU-capable slots.
func (d *Daemon) fallbackGPUBufferUnits() int {
	return fallbackBufferUnitsPerSlot * d.gpuSlots()
}

// gpuBufferHoursFull is workBufferHoursFull for the GPU class (TB-48): the GPU
// units held reach the GPU hours target, or — when none of them can be
// estimated — the GPU unit-count fallback. Like its global counterpart it says
// nothing about runnability; bufferAccepts and the fetcher's pre-request skip
// apply it, and the TB-32 idle-slot escape still governs acceptance over it.
func (d *Daemon) gpuBufferHoursFull() bool {
	full, _ := d.gpuBufferFullVerdict()
	return full
}

// gpuBufferFullVerdict is gpuBufferHoursFull with the give-back wording for
// the bound that held (see workBufferFullVerdict); "" when not full.
func (d *Daemon) gpuBufferFullVerdict() (bool, string) {
	held, cap := d.bufferedGPUUnitCount(), d.fallbackGPUBufferUnits()
	target := d.gpuBufferTargetSeconds()
	if target <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("GPU work buffer full (work_buffer_hours is 0: %d of %d GPU units held for %d GPU slot(s))", held, cap, d.gpuSlots())
	}
	sec := d.bufferedGPUSeconds()
	if sec <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("GPU work buffer full (unit-count fallback: %d of %d GPU units held for %d GPU slot(s), no duration estimate yet)", held, cap, d.gpuSlots())
	}
	if sec < target {
		return false, ""
	}
	return true, fmt.Sprintf("GPU work buffer full (over the hours target for %d GPU slot(s))", d.gpuSlots())
}

// containerSlotsFor is how many container units shaped like wu can run at
// once: the slot count, bounded by the container engine VM's budgets where
// they are tighter than the configured ones — the VM's memory over the unit's
// booked memory and the VM's CPUs over its booked cores, the two guards
// canAccommodateWU applies to container work. Never below one: a unit the VM
// holds only alone still runs, one at a time. For a unit that is not a
// container unit, or on a machine whose container engine shares the host's
// memory and CPUs (Linux), it is the slot count.
func (d *Daemon) containerSlotsFor(wu *runtime.WorkUnit) int {
	slots := d.maxSlots()
	if !isContainerUnit(wu) {
		return slots
	}
	n := slots
	hostMemoryMB := d.HostMemoryBudgetMB()
	if vmMemoryMB := d.ContainerMemoryBudgetMB(); vmMemoryMB > 0 && (hostMemoryMB <= 0 || vmMemoryMB < hostMemoryMB) {
		if memMB := d.bookedMemMB(wu); memMB > 0 && vmMemoryMB/memMB < n {
			n = vmMemoryMB / memMB
		}
	}
	hostCores := d.HostCPUBudgetCores()
	if vmCores := d.ContainerCPUBudgetCores(); vmCores > 0 && (hostCores <= 0 || vmCores < hostCores) {
		if cores := d.bookedCPUCores(wu); cores > 0 && vmCores/cores < n {
			n = vmCores / cores
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// containerBufferTargetSeconds is the hours target for the container class of
// buffered work, measured for units shaped like wu: work_buffer_hours per
// container unit the VM runs at once (containerSlotsFor). The global target
// sizes the buffer by slots, but where the engine runs inside a VM that admits
// fewer container units at once than there are slots, container units drain
// through only that many — the GPU class's shape with the VM as the bound —
// so on a two-slot Mac whose VM holds one unit the global figure
// let the buffer queue about twice the buffer hours of container work, up to
// the 90 %-of-deadline drop. Container units count against BOTH this and the
// global target. Returns 0 when buffering is disabled (hours == 0).
func (d *Daemon) containerBufferTargetSeconds(wu *runtime.WorkUnit) float64 {
	return d.bufferSecondsPerSlot() * float64(d.containerSlotsFor(wu))
}

// bufferedContainerSeconds is bufferedSeconds restricted to container units —
// the fill measured against containerBufferTargetSeconds.
func (d *Daemon) bufferedContainerSeconds() float64 {
	var total float64
	for _, wu := range d.heldWorkUnits() {
		if isContainerUnit(wu) {
			total += d.estSecondsForUnit(wu.LeafID, wu.RscFpopsEst)
		}
	}
	return total
}

// bufferedContainerUnitCount counts held container units (the unit-count
// fallback view of the container class).
func (d *Daemon) bufferedContainerUnitCount() int {
	n := 0
	for _, wu := range d.heldWorkUnits() {
		if isContainerUnit(wu) {
			n++
		}
	}
	return n
}

// containerBufferFullVerdict is the container class's fullness for units
// shaped like wu, with the give-back wording for the bound that held (see
// workBufferFullVerdict); "" when not full. The class exists only where the
// VM runs fewer such units at once than there are slots: otherwise it is not
// full, and the global target alone governs container work as it always has.
func (d *Daemon) containerBufferFullVerdict(wu *runtime.WorkUnit) (bool, string) {
	slots := d.containerSlotsFor(wu)
	if !isContainerUnit(wu) || slots >= d.maxSlots() {
		return false, ""
	}
	held, cap := d.bufferedContainerUnitCount(), fallbackBufferUnitsPerSlot*slots
	target := d.containerBufferTargetSeconds(wu)
	if target <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("container work buffer full (work_buffer_hours is 0: %d of %d container units held; the container engine's VM runs %d at a time)", held, cap, slots)
	}
	sec := d.bufferedContainerSeconds()
	if sec <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("container work buffer full (unit-count fallback: %d of %d container units held, no duration estimate yet; the container engine's VM runs %d at a time)", held, cap, slots)
	}
	if sec < target {
		return false, ""
	}
	return true, fmt.Sprintf("container work buffer full (over the hours target for the %d unit(s) the container engine's VM runs at a time)", slots)
}

// leafSlotsFor is how many units of the leaf can run at once on this
// machine: the slot count, bounded by the leaf's own figure
// (leafRunnableAtOnce - its runtime's CPU budget over the cores each of its
// tasks takes, its memory budget over its booked memory, and the volunteer's
// max_running for it). At least one.
//
// The slot count is at least the most parallel enabled leaf's figure, so on
// its own it over-states how many units of a wider leaf, or of one the
// volunteer capped, run together: sizing that leaf's buffer by it would hold
// work for tasks that never start, which then sits toward its deadline. That
// is the running-task limit that makes a client fetch far more than it can
// finish, and the per-leaf buffer class below is what stops it.
func (d *Daemon) leafSlotsFor(leaf CachedLeafInfo) int {
	n := d.maxSlots()
	if m := d.leafRunnableAtOnce(leaf); m < n {
		n = m
	}
	if n < 1 {
		n = 1
	}
	return n
}

// leafOfUnit is the cached leaf a unit belongs to, or a bare descriptor with
// its id when the cache does not hold it (a pinned leaf the catalog does not
// list).
func (d *Daemon) leafOfUnit(wu *runtime.WorkUnit) CachedLeafInfo {
	if wu == nil {
		return CachedLeafInfo{}
	}
	if l, ok := d.cachedLeaf(wu.LeafID); ok {
		if l.HasPinnedAlternatives {
			return l.assignmentShape(wu)
		}
		return l
	}
	return CachedLeafInfo{ID: wu.LeafID}
}

// leafBufferTargetSeconds is the hours target for one leaf's buffered work:
// work_buffer_hours per unit of the leaf that runs at once (leafSlotsFor).
// A leaf's units count against this, the global target and their GPU or
// container class. 0 when buffering is disabled.
func (d *Daemon) leafBufferTargetSeconds(leaf CachedLeafInfo) float64 {
	return d.bufferSecondsPerSlot() * float64(d.leafSlotsFor(leaf))
}

// bufferedLeafSeconds is bufferedSeconds restricted to one leaf's units.
func (d *Daemon) bufferedLeafSeconds(leafID string) float64 {
	var total float64
	for _, wu := range d.heldWorkUnits() {
		if wu.LeafID == leafID {
			total += d.estSecondsForUnit(wu.LeafID, wu.RscFpopsEst)
		}
	}
	return total
}

// bufferedLeafUnitCount counts one leaf's held units (the unit-count fallback
// view of its class).
func (d *Daemon) bufferedLeafUnitCount(leafID string) int {
	n := 0
	for _, wu := range d.heldWorkUnits() {
		if wu.LeafID == leafID {
			n++
		}
	}
	return n
}

// leafClassExists reports whether the leaf has a buffer class of its own:
// only when fewer of its units run at once than there are slots. Otherwise
// the global target governs it, as it always has.
func (d *Daemon) leafClassExists(leaf CachedLeafInfo) bool {
	return leaf.ID != "" && d.leafSlotsFor(leaf) < d.maxSlots()
}

// leafBufferFullVerdict is the leaf's own buffer class's fullness, with the
// give-back wording for the bound that held (see workBufferFullVerdict); ""
// when not full, or when the leaf has no class of its own.
func (d *Daemon) leafBufferFullVerdict(leaf CachedLeafInfo) (bool, string) {
	if !d.leafClassExists(leaf) {
		return false, ""
	}
	slots := d.leafSlotsFor(leaf)
	held, cap := d.bufferedLeafUnitCount(leaf.ID), fallbackBufferUnitsPerSlot*slots
	target := d.leafBufferTargetSeconds(leaf)
	if target <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("leaf work buffer full (work_buffer_hours is 0: %d of %d of this leaf's units held; %d of them run at a time here)", held, cap, slots)
	}
	sec := d.bufferedLeafSeconds(leaf.ID)
	if sec <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("leaf work buffer full (unit-count fallback: %d of %d of this leaf's units held, no duration estimate yet; %d of them run at a time here)", held, cap, slots)
	}
	if sec < target {
		return false, ""
	}
	return true, fmt.Sprintf("leaf work buffer full (over the hours target for the %d of this leaf's units that run at a time here)", slots)
}

// leafShapeUnit is a work unit shaped like the leaf's declared execution spec
// — its runtime, memory, disk and GPU need — for the checks that judge a leaf
// before any of its units exists: the starved-backfill fit gate and the
// container class. The head's per-unit numbers stay authoritative once units
// arrive.
func leafShapeUnit(leaf CachedLeafInfo) *runtime.WorkUnit {
	wu := &runtime.WorkUnit{LeafID: leaf.ID, Runtime: requiredRuntimeForLeaf(leaf)}
	if leaf.ExecutionSpec != nil {
		wu.ExecutionSpec = runtime.ExecutionSpec{
			MaxMemoryMB: leaf.ExecutionSpec.MaxMemoryMB,
			MaxDiskMB:   leaf.ExecutionSpec.MaxDiskMB,
			GPUType:     leaf.ExecutionSpec.GPUType,
		}
	}
	wu.ExecutionSpec.GPURequired = leafRequiresGPU(leaf)
	if rr := leaf.ResourceRequirements; rr != nil {
		wu.ExecutionSpec.MinGPUVRAMMB = rr.MinGPUVRAMMB
		wu.ExecutionSpec.GPUComputeCapability = rr.GPUComputeCapability
		if wu.ExecutionSpec.GPUType == "" || strings.EqualFold(wu.ExecutionSpec.GPUType, "any") {
			wu.ExecutionSpec.GPUType = rr.GPUType
		}
	}
	return wu
}

// leafClassBufferFull reports whether the resource class this leaf's units
// belong to has already reached its own hours target, so the fetcher can skip
// the leaf BEFORE issuing RequestWorkUnit (TB-48). Three classes are bounded
// tighter than the slot count: GPU work, by the GPU count; container work on
// a machine whose container engine's VM runs fewer units of the leaf's shape
// at once than there are slots; and the leaf itself, when fewer of its units
// run at once than there are slots (leafSlotsFor: its cores, its memory, the
// volunteer's max_running for it). Any other leaf is never class-full here
// (the global target and workBufferFull govern it). Without this skip a
// one-GPU host under its global target asked for GPU units every round and
// returned each within seconds — the request-and-refuse churn TB-34 ended for
// the global buffer.
func (d *Daemon) leafClassBufferFull(leaf CachedLeafInfo) (bool, string) {
	if leafRequiresGPU(leaf) && d.gpuBufferHoursFull() {
		return true, fmt.Sprintf("GPU work buffer full (%.1f h of GPU units held against a target of %.1f h for %d GPU slot(s))",
			d.bufferedGPUSeconds()/3600, d.gpuBufferTargetSeconds()/3600, d.gpuSlots())
	}
	if shape := leafShapeUnit(leaf); isContainerUnit(shape) {
		if full, _ := d.containerBufferFullVerdict(shape); full {
			return true, fmt.Sprintf("container work buffer full (%.1f h of container units held against a target of %.1f h: the container engine's VM runs %d of this leaf's units at a time)",
				d.bufferedContainerSeconds()/3600, d.containerBufferTargetSeconds(shape)/3600, d.containerSlotsFor(shape))
		}
	}
	if full, _ := d.leafBufferFullVerdict(leaf); full {
		return true, fmt.Sprintf("leaf work buffer full (%.1f h of this leaf's units held against a target of %.1f h: %d of them run at a time here)",
			d.bufferedLeafSeconds(leaf.ID)/3600, d.leafBufferTargetSeconds(leaf)/3600, d.leafSlotsFor(leaf))
	}
	return false, ""
}

// bufferedSeconds sums the estimated seconds of work currently held: queued,
// mid queue→slot handoff (TB-33), and running (active slots). This is the
// "fill" measured against bufferTargetSeconds. Every unit is booked at its FULL
// estimate — including running ones — which is the right (conservative) measure
// for ACCEPTANCE: an arriving unit must fit under the target however far the
// running work has progressed. The refill trigger uses the remaining-time view
// (bufferedRemainingSeconds) instead.
func (d *Daemon) bufferedSeconds() float64 {
	var total float64
	for _, wu := range d.heldWorkUnits() {
		total += d.estSecondsForUnit(wu.LeafID, wu.RscFpopsEst)
	}
	return total
}

// bufferedRemainingSeconds is the buffer fill measured as REMAINING work: a
// running unit counts max(estimate − run time so far, 0) instead of its full
// booking (TB-34, from the tester's design input: "2 h buffered" can mean ~1 h of
// actual runway, so a refill trigger that reads full bookings starts later than
// the target implies). Queued and mid-handoff units still count in full — nothing
// has been spent on them. Only the hysteresis low-water comparison reads this;
// acceptance keeps the conservative full-booking view.
func (d *Daemon) bufferedRemainingSeconds() float64 {
	var elapsed map[string]time.Duration
	if d.slotManager != nil {
		elapsed = d.slotManager.ActiveElapsedByUnit()
	}
	var total float64
	for _, wu := range d.heldWorkUnits() {
		est := d.estSecondsForUnit(wu.LeafID, wu.RscFpopsEst)
		if ran, ok := elapsed[wu.ID]; ok {
			est -= ran.Seconds()
			if est < 0 {
				est = 0
			}
		}
		total += est
	}
	return total
}

// workBufferLowWaterFrac is the hysteresis low-water mark as a fraction of the
// hours target (TB-34): once the buffer has filled, fetching reopens only when
// the REMAINING buffered work drains below this fraction, so the interval
// between fetch rounds is about half the buffer of compute — the incumbent
// volunteer-computing platform's proven two-level ("min/max buffer") design.
// One shared threshold for fetch-gate and arrival-acceptance made the buffer
// hover at the line and request-and-refuse indefinitely.
const workBufferLowWaterFrac = 0.5

// workBufferFull reports whether the client work buffer holds enough work that
// the fetcher must issue ZERO RequestWorkUnit calls (Layer-1 DoD #2).
//
// Fullness is the hours/count verdict (workBufferHoursFull) with HYSTERESIS
// (TB-34): reaching the target latches the gate closed, and it stays closed —
// even as completions drop the fill back under the target — until the remaining
// buffered work sinks below the low-water mark (workBufferLowWaterFrac, measured
// in REMAINING time so booked-but-mostly-done running work does not overstate
// the runway). Then one refill round fills back to the target. Acceptance
// (bufferAccepts) deliberately keeps the raw single threshold: hysteresis shapes
// when we ASK, never how much we may hold.
//
// One escape, unchanged (TB-32): hours are not runnability. A buffer saturated
// with units admission refuses beside the running work — one big-memory leaf on
// a 2-slot host — used to pin the idle slot for hours while other attached
// leafs had admissible units the fetcher never asked for. So a full buffer that
// cannot occupy an idle slot does not gate fetching, latch or no latch; the
// fetcher then requests in starved-backfill mode (see starvedBackfill), which
// restricts it to leafs that could actually fill that slot.
func (d *Daemon) workBufferFull() bool {
	d.bufferFilledMu.Lock()
	if d.workBufferHoursFull() {
		d.bufferFilled = true
	} else if d.bufferFilled && d.bufferBelowLowWater() {
		d.bufferFilled = false
	}
	full := d.bufferFilled
	d.bufferFilledMu.Unlock()
	if !full {
		return false
	}
	return !d.idleSlotStarved()
}

// bufferBelowLowWater reports whether the buffer has drained enough for the
// hysteresis latch to reopen fetching: remaining buffered work under
// workBufferLowWaterFrac of the hours target. When the hours math is unusable
// (buffering disabled, or held units with no estimates) it reopens at the
// unit-count cap itself — count mode keeps its pre-hysteresis cadence, because a
// halved count threshold would idle the slot between the last spare unit
// starting and the next fetch round, and count-mode asks are bounded by the
// count's headroom (requestBatchSize, TB-84) rather than by an estimate.
func (d *Daemon) bufferBelowLowWater() bool {
	target := d.bufferTargetSeconds()
	if target <= 0 || d.bufferedSeconds() <= 0 {
		return d.bufferedUnitCount() < d.fallbackBufferUnits()
	}
	return d.bufferedRemainingSeconds() < target*workBufferLowWaterFrac
}

// workBufferHoursFull is the raw hours/count fullness verdict, with no regard
// for whether the buffered work can currently run (TB-32 splits the two).
//
// When a per-unit time estimate is available it uses the hours-based target;
// otherwise it falls back to a small per-slot unit count so the buffer can't
// grow without bound when estimates are missing.
func (d *Daemon) workBufferHoursFull() bool {
	full, _ := d.workBufferFullVerdict()
	return full
}

// workBufferFullVerdict is workBufferHoursFull with the reason: whether the
// buffer is full and, when it is, the wording bufferAccepts sends to the head
// as the give-back reason ("" otherwise). The wording names the bound that
// actually held — the hours target, the unit-count fallback, or buffering
// switched off — because a head ledger reading "over the hours target" for a
// buffer whose hours target was never consulted sent the reading of every
// give-back on the fleet the wrong way (TB-84).
func (d *Daemon) workBufferFullVerdict() (bool, string) {
	held, cap := d.bufferedUnitCount(), d.fallbackBufferUnits()
	target := d.bufferTargetSeconds()
	if target <= 0 {
		// Hours target unusable (buffering disabled) — fall back to a unit count.
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("work buffer full (work_buffer_hours is 0: %d of %d units held)", held, cap)
	}
	// If we have buffered units but can't estimate ANY of their durations, the
	// hours math is meaningless; bound by the unit-count fallback instead.
	sec := d.bufferedSeconds()
	if sec <= 0 {
		if held < cap {
			return false, ""
		}
		return true, fmt.Sprintf("work buffer full (unit-count fallback: %d of %d units held, no duration estimate yet)", held, cap)
	}
	if sec < target {
		return false, ""
	}
	return true, "work buffer full (over the hours target)"
}

// idleSlotStarved reports whether an execution slot is idle while the picker
// would start nothing from the work buffer — the TB-32 starvation state. The
// verdict is the PICKER's own reachability (PreFetchQueue.HasRunnable with the
// same predicates fillSlots hands PopFit), not a parallel scan: TB-45 froze a
// slot for 43 minutes beside a unit a whole-queue admission check found
// startable but the picker's capped scan never reached, so this returned
// false and the WARN specified for exactly that idle slot stayed silent. An
// empty buffer beside an idle slot counts: a single running unit whose
// estimate exceeds the whole hours target starves the other slot the same
// way. A slot whose unit is mid queue→slot handoff is occupied, not idle
// (TB-33). Nor is a slot whose cores are taken: when the running
// tasks' grants leave fewer cores free than any enabled leaf's minimum, or a
// buffered unit waits only for cores (the picker holds them for it), the
// machine is busy or has its next unit in hand, not starved. Cheap in the
// healthy case — when every slot is busy it returns
// false before touching the queue.
func (d *Daemon) idleSlotStarved() bool {
	q := d.prefetchQueue // one read: the daemon clears it when it stops
	if d.slotManager == nil || q == nil {
		return false
	}
	if d.occupiedSlots() >= d.maxSlots() {
		return false
	}
	if d.coresTaken() {
		return false
	}
	picker := d.newSlotPicker(nil)
	if q.HasRunnable(picker.fits, d.itemMayDelay, picker.holds) {
		return false
	}
	return !picker.waitingForCores()
}

// coresTaken reports whether the running tasks' grants leave fewer cores of
// the CPU budget free than the smallest minimum of any enabled leaf, so no
// unit could start for want of cores however many slots are counted idle.
func (d *Daemon) coresTaken() bool {
	free := d.runningLedger().hostCores
	need := 0
	for _, leaf := range d.allEnabledLeafs() {
		if minCores, _ := d.effectiveCoreRange(leaf); need == 0 || minCores < need {
			need = minCores
		}
	}
	if need == 0 {
		need = 1
	}
	return free < need
}

// occupiedSlots counts the slots running a unit or about to: a unit in the
// queue→slot handoff counts as if it already occupied its slot, minus any
// overlap with slots that just turned active.
func (d *Daemon) occupiedSlots() int {
	// One read of each: the daemon clears them when it stops.
	sm, q := d.slotManager, d.prefetchQueue
	if sm == nil || q == nil {
		return 0
	}
	_, starting := q.HeldSnapshot()
	occupied := sm.ActiveCount()
	if len(starting) > 0 {
		active := make(map[string]struct{})
		for _, wu := range sm.ActiveWorkUnits() {
			if wu != nil {
				active[wu.ID] = struct{}{}
			}
		}
		for _, item := range starting {
			if item.WU == nil {
				continue
			}
			if _, dup := active[item.WU.ID]; !dup {
				occupied++
			}
		}
	}
	return occupied
}

// starvedIdleSlots reports how many slots sit idle with nothing in the buffer
// the picker would start there (idleSlotStarved), and how many slots there
// are. A head's stated reason for sending no work is worth a warning only
// while it leaves slots like these.
func (d *Daemon) starvedIdleSlots() (idle, total int) {
	total = d.maxSlots()
	if !d.idleSlotStarved() {
		return 0, total
	}
	if idle = total - d.occupiedSlots(); idle < 0 {
		idle = 0
	}
	return idle, total
}

// heldFromHead counts the units this machine holds from the named head —
// buffered, mid-handoff or running — so a head that is holding the machine at
// its in-flight cap is asked again once one of them is done.
func (d *Daemon) heldFromHead(name string) int {
	n := 0
	for _, wu := range d.heldWorkUnits() {
		if wu.SourceHead == name {
			n++
		}
	}
	return n
}

// starvedBackfill reports whether the ONLY reason fetching is open is an idle
// slot starved by a full-by-hours buffer. The fetcher uses it to fetch
// precisely (skip leafs that could not fill the slot, see leafFitGate) instead
// of piling more inadmissible hours onto an already-full buffer.
func (d *Daemon) starvedBackfill() bool {
	return d.workBufferHoursFull() && d.idleSlotStarved()
}

// workInHandForEverySlot reports whether the machine already holds its next
// unit for every slot: at least as many units waiting in the buffer as there
// are slots, and no slot idle beside buffered work it cannot start
// (idleSlotStarved). A head that answers such a machine with nothing is not
// leaving it without work — on a fast host it is usually refusing a buffer
// deeper than its per-machine in-flight cap — so the fetcher does not count
// that answer toward the "connected but getting no work" diagnostic.
func (d *Daemon) workInHandForEverySlot() bool {
	if q := d.prefetchQueue; q == nil || q.Len() < d.maxSlots() {
		return false
	}
	return !d.idleSlotStarved()
}

// leafFitGate reports whether a unit shaped like this leaf's declared
// execution spec could currently be admitted to a slot (canAccommodateWU). In
// starved-backfill mode the fetcher skips leafs that fail it: requesting the
// big-memory leaf that saturated the buffer again cannot fill the idle slot,
// while another attached leaf's small units can (TB-32). Deliberately NOT
// applied to normal deficit fetching — buffering ahead a unit that cannot run
// beside the current mix but will run alone later is the buffer's job. A leaf
// with no published spec passes; the head's per-unit numbers stay authoritative.
func (d *Daemon) leafFitGate(leaf CachedLeafInfo) (bool, string) {
	if leaf.ExecutionSpec == nil {
		return true, ""
	}
	// The leaf's runtime decides which budgets the unit is booked against
	// (TB-85): a native leaf's small units fill a slot beside a container.
	return d.canAccommodateWU(leafShapeUnit(leaf))
}

// bufferAccepts decides whether one more ARRIVING unit may be buffered, so a
// batch reply cannot overshoot the hours target into deadline-drop territory
// (TB-32's churn half: ten units of one leaf fetched, never run, dropped at
// 90 % of deadline, re-issued elsewhere — zero compute). Under the target
// everything is accepted. Over it, a unit is accepted only to feed a starving
// idle slot — and only if it can start now; anything else is returned to the
// head immediately (abandon → instant re-dispatch) instead of being held for
// hours and dropped. Refusal reasons travel to the head as the abandon reason.
//
// A GPU-required unit is also measured against the GPU class's own target
// (gpuBufferHoursFull, TB-48): under the global target but over the GPU one it
// is refused the same way, because only gpuSlots of the slots can ever drain it
// — on a one-GPU host the global target admitted slots × hours of GPU units, of
// which one ran and the rest waited for the deadline drop. A container unit is
// likewise measured against the container class's target where the
// container engine's VM runs fewer such units at once than there are slots,
// and every unit against its leaf's own target where fewer of the leaf's
// units run at once than there are slots (leafSlotsFor).
func (d *Daemon) bufferAccepts(wu *runtime.WorkUnit) (bool, string) {
	if wu.ExecutionSpec.GPURequired && !d.gpuFits(wu, false) {
		return false, "no compatible GPU for this program"
	}
	// A unit whose declaration the budget cannot cover is returned before
	// any Prepare cost (TB-79): the head sent it against an advertisement
	// this poll has already replaced, and it can only ever run here clamped
	// below what its leaf asked for.
	if ok, why := d.memoryDeclarationFits(wu); !ok {
		return false, why
	}
	// A unit this machine cannot finish before its deadline is returned
	// before any Prepare cost, whatever the buffer holds (deadline_skip.go).
	if why := d.unitDeadlineUnfit(wu); why != "" {
		return false, why
	}
	full, reason := d.workBufferFullVerdict()
	if !full && wu.ExecutionSpec.GPURequired {
		full, reason = d.gpuBufferFullVerdict()
	}
	if !full {
		full, reason = d.containerBufferFullVerdict(wu)
	}
	if !full {
		full, reason = d.leafBufferFullVerdict(d.leafOfUnit(wu))
	}
	if !full {
		return true, ""
	}
	if !d.idleSlotStarved() {
		return false, reason
	}
	if ok, why := d.canAccommodateWU(wu); !ok {
		return false, fmt.Sprintf("work buffer full and the unit cannot start in the idle slot (%s)", why)
	}
	return true, ""
}

// memoryDeclarationFits reports whether a unit's declared memory fits this
// machine's live memory budget for its runtime (memoryBudgetFor, TB-85), with
// the reason when it does not — both figures, so the head's ledger and the
// volunteer's log say why the unit was returned (TB-79). A unit declaring
// nothing is bounded to the per-task default and always fits; with no
// configured budget everything fits. A native or WASM unit is judged against
// the configured limit, never the container engine VM's budget: it does not
// run inside the VM, and a head that knows both figures sends it on the
// larger one.
func (d *Daemon) memoryDeclarationFits(wu *runtime.WorkUnit) (bool, string) {
	if wu == nil {
		return true, ""
	}
	declared, budget := int(wu.ExecutionSpec.MaxMemoryMB), d.memoryBudgetFor(wu)
	if declared <= 0 || budget <= 0 || declared <= budget {
		return true, ""
	}
	if isContainerUnit(wu) && d.MemoryLimitedByVM() {
		return false, fmt.Sprintf("unit declares %d MB but container work on this machine is limited to %d MB by the container engine's VM; heads are told that figure for container leafs and only send ones that fit it", declared, budget)
	}
	return false, fmt.Sprintf("unit declares %d MB but this machine's memory budget is %d MB; heads are told the budget and only send leafs that fit it", declared, budget)
}

// unfitBuffered is the fetcher's buffer-sweep hook (TB-79): the reason a
// buffered unit can no longer run on this machine, or "".
func (d *Daemon) unfitBuffered(wu *runtime.WorkUnit) string {
	if ok, why := d.memoryDeclarationFits(wu); !ok {
		return why
	}
	// A container unit buffered before its engine stopped answering would
	// reach a slot only to be run-started and fail at create, billed; while
	// the outage lasts it is returned un-run instead (TB-80).
	if wu != nil && runtimeKeyForWU(wu) == runtime.RuntimeContainer && d.containerEngineDown() {
		return "container engine unreachable"
	}
	// One that can no longer finish before its deadline here goes back
	// un-run for a machine that can (deadline_skip.go).
	return d.unitDeadlineUnfit(wu)
}

// fallbackBufferUnits is the unit-count cap used when an hours estimate is
// unavailable: a small multiple of the slot count.
func (d *Daemon) fallbackBufferUnits() int {
	return fallbackBufferUnitsPerSlot * d.maxSlots()
}

// bufferedUnitCount counts held units — queued, mid queue→slot handoff
// (TB-33), and running — each exactly once (the unit-count fallback view).
func (d *Daemon) bufferedUnitCount() int {
	return len(d.heldWorkUnits())
}

// requestBatchSize returns how many assignments the fetcher should ask a head
// for on the next RequestWorkUnit, given the remaining hours deficit and an
// estimate of seconds-per-unit for the leaf it is about to request. It is
// clamped to [1, maxBatchPerRequest].
//
// When a per-unit time estimate IS available, the count is the hours-deficit
// divided by that estimate (so a leaf with long units is requested fewer at a
// time than one with short units). When no estimate is available — common before
// the first unit of a leaf has been seen, since the leaf cache carries no
// rsc_fpops_est — it falls back to averaging the seconds-per-unit of work already
// buffered; failing that, it requests a full batch whenever the buffer is below
// its hours target so batching still happens, and 1 otherwise.
//
// For a GPU-required leaf the deficit is the smaller of the global deficit and
// the GPU class's own (gpuBufferTargetSeconds − bufferedGPUSeconds, TB-48), and
// the no-estimate fallback is bounded by the GPU unit-count cap rather than a
// full batch: a one-GPU host asking a head for 64 GPU units — the ask clamp the
// head's logs showed every five minutes — can drain them only one at a time.
// A container leaf whose units the container engine's VM runs fewer of at once
// than there are slots is bounded the same way by the container class.
func (d *Daemon) requestBatchSize(leaf CachedLeafInfo, estSecondsPerUnit float64) int32 {
	return d.requestShareBatchSize(leaf, estSecondsPerUnit, 1)
}

// requestShareBatchSize is requestBatchSize for the part of the buffer the head
// and leaf weights give this request: share of the hours deficit (of the
// unit-count headroom when nothing estimates a unit's length), so the leaves
// of a head, and the heads, fill the buffer interleaved in proportion to their
// weights instead of the first one asked taking all of it. The GPU, container
// and per-leaf classes still bound the ask by their own deficits.
func (d *Daemon) requestShareBatchSize(leaf CachedLeafInfo, estSecondsPerUnit, share float64) int32 {
	if share <= 0 || share > 1 {
		share = 1
	}
	target := d.bufferTargetSeconds()
	if target <= 0 {
		// Buffering disabled (hours == 0): unit-count fallback, one at a time.
		return 1
	}
	deficit := (target - d.bufferedSeconds()) * share
	gpu := leafRequiresGPU(leaf)
	if gpu {
		if gpuDeficit := d.gpuBufferTargetSeconds() - d.bufferedGPUSeconds(); gpuDeficit < deficit {
			deficit = gpuDeficit
		}
	}
	shape := leafShapeUnit(leaf)
	containerSlots := d.containerSlotsFor(shape)
	containerClass := isContainerUnit(shape) && containerSlots < d.maxSlots()
	if containerClass {
		if containerDeficit := d.containerBufferTargetSeconds(shape) - d.bufferedContainerSeconds(); containerDeficit < deficit {
			deficit = containerDeficit
		}
	}
	leafClass := d.leafClassExists(leaf)
	if leafClass {
		if leafDeficit := d.leafBufferTargetSeconds(leaf) - d.bufferedLeafSeconds(leaf.ID); leafDeficit < deficit {
			deficit = leafDeficit
		}
	}
	if deficit <= 0 {
		return 1
	}

	per := estSecondsPerUnit
	if per <= 0 {
		per = d.avgBufferedSecondsPerUnit()
	}
	if per <= 0 {
		// No estimate at all — for this leaf or anything held — so the arriving
		// units will book no time either and the unit-count fallback is what
		// will bound acceptance: ask for the headroom under it, never a full
		// batch. The full-batch ask here was the first round of every leaf on
		// the fleet (TB-84: 5–64 asked, two kept, the rest returned within
		// seconds, and the batch-feedback cap then pinned the next ask at
		// kept + 1). The GPU class was already bounded this way (TB-48), and
		// the container class takes the smaller of its headroom and the rest.
		headroom := d.fallbackBufferUnits() - d.bufferedUnitCount()
		if gpu {
			headroom = d.fallbackGPUBufferUnits() - d.bufferedGPUUnitCount()
		}
		if containerClass {
			if h := fallbackBufferUnitsPerSlot*containerSlots - d.bufferedContainerUnitCount(); h < headroom {
				headroom = h
			}
		}
		if leafClass {
			if h := fallbackBufferUnitsPerSlot*d.leafSlotsFor(leaf) - d.bufferedLeafUnitCount(leaf.ID); h < headroom {
				headroom = h
			}
		}
		return clampBatch(int32(float64(headroom) * share))
	}
	return clampBatch(int32(deficit / per))
}

// clampBatch bounds a computed ask to [1, maxBatchPerRequest].
func clampBatch(n int32) int32 {
	if n < 1 {
		return 1
	}
	if n > maxBatchPerRequest {
		return maxBatchPerRequest
	}
	return n
}

// avgBufferedSecondsPerUnit returns the mean estimated seconds per buffered or
// running unit, or 0 if nothing is buffered or no estimate is available.
func (d *Daemon) avgBufferedSecondsPerUnit() float64 {
	total := d.bufferedSeconds()
	n := d.bufferedUnitCount()
	if total <= 0 || n <= 0 {
		return 0
	}
	return total / float64(n)
}

// Slot-starvation WARN thresholds (TB-32). With the runnability-aware buffer
// gate in place a starved slot normally refills within one fetch round, so a
// starvation that PERSISTS means no attached head is serving anything this
// machine can run right now — worth a WARN, throttled on the TB-27 pattern
// rather than once-per-episode, because the state can hold for hours and a
// single line at hour zero is easy to lose.
const (
	// slotStarveWarnAfter is how long a slot must sit idle with only
	// inadmissible work buffered before the first WARN.
	slotStarveWarnAfter = 10 * time.Minute
	// slotStarveWarnInterval is the minimum spacing between repeat WARNs while
	// the starvation persists.
	slotStarveWarnInterval = 5 * time.Minute
)

// trackSlotStarvation runs on the coordinator tick: it watches for a slot
// idling while the buffer holds only units admission refuses, and WARNs —
// throttled — naming the head-of-buffer unit's blocking reason. Before TB-32
// nothing above INFO recorded the whole condition. The empty-buffer variant of
// starvation is deliberately excluded: with nothing buffered the fetcher's own
// "connected but getting no work" WARN owns the diagnosis.
func (d *Daemon) trackSlotStarvation() {
	if d.slotManager == nil || d.prefetchQueue == nil {
		return
	}
	starved := d.prefetchQueue.Len() > 0 && d.idleSlotStarved()

	d.slotStarveMu.Lock()
	defer d.slotStarveMu.Unlock()
	if !starved {
		if !d.slotStarveWarnedAt.IsZero() {
			// The starvation this WARNed about has ended: a buffered unit
			// started, or the buffer drained.
			d.notices.Resolve("buffer_unrunnable", "", "")
		}
		d.slotStarvedSince = time.Time{}
		d.slotStarveWarnedAt = time.Time{}
		return
	}
	now := time.Now()
	if d.slotStarvedSince.IsZero() {
		d.slotStarvedSince = now
		return
	}
	if now.Sub(d.slotStarvedSince) < slotStarveWarnAfter {
		return
	}
	if !d.slotStarveWarnedAt.IsZero() && now.Sub(d.slotStarveWarnedAt) < slotStarveWarnInterval {
		return
	}
	d.slotStarveWarnedAt = now

	items := d.prefetchQueue.Items()
	reason := ""
	if len(items) > 0 && items[0].WU != nil {
		_, reason = d.canAccommodateWU(items[0].WU)
	}
	idleFor := now.Sub(d.slotStarvedSince).Round(time.Second).String()
	d.logger.Warn("an execution slot is idle but none of the buffered work units can start on this machine — requesting admissible work from the attached heads, but none has served any",
		"idle_for", idleFor,
		"buffered_units", len(items),
		"head_of_buffer_reason", reason)
	d.notices.Notify(NoticeWarn, "buffer_unrunnable",
		fmt.Sprintf("An execution slot has been idle for %s: %d work unit(s) are buffered but none can start on this machine (%s). The daemon is asking the attached heads for work that fits, but none has served any yet.",
			idleFor, len(items), reason),
		"", "")
}

// warnDiskGateOnce surfaces the machine-wide disk-space stall — nothing is
// being fetched at all. The first time it logs a single actionable WARN
// carrying the gate's own reason (which names the numbers and the setting
// involved) and reports true; subsequent blocked polls stay at Debug so the
// log isn't spammed. clearDiskGateWarning resets it so a later recovery and
// re-stall warns again.
//
// The notice for the stall is the caller's. A stall no single leaf owns (the
// absolute floor, the any-leaf fallback) raises a daemon-wide one through
// stallDiskGateDaemonWide; when every leaf is gated, each leaf's own notice
// from the shouldFetch sweep already says so, and a daemon-wide one on top
// would show the same stall twice.
func (d *Daemon) warnDiskGateOnce(reason string) bool {
	d.diskGateMu.Lock()
	already := d.diskGateWarned
	d.diskGateWarned = true
	d.diskGateMu.Unlock()

	if already {
		d.logger.Debug("shouldFetch: still disk-gated", "reason", reason)
		return false
	}

	d.logger.Warn("not fetching work: disk-gated — this volunteer stays idle until it clears",
		"reason", reason,
		"data_dir_free_mb", client.DiskAvailableMB(d.cfg.DataDir))
	return true
}

// stallDiskGateDaemonWide is warnDiskGateOnce for a stall that no single leaf
// owns, plus its daemon-wide notice (no head, no leaf) the first time.
// raiseToGB is the max_disk_gb that would cover the attached leafs on this
// machine today (0 = not applicable); the notice must name the allowance that
// clears it — a refusal that named no number sent a tester on a
// raise-and-chase (TB-41).
func (d *Daemon) stallDiskGateDaemonWide(reason string, raiseToGB int) {
	if !d.warnDiskGateOnce(reason) {
		return
	}
	msg := "Not fetching work: " + reason + "."
	if raiseToGB > 0 {
		msg += fmt.Sprintf(" The attached leafs would be covered by max_disk_gb = %d (currently %d).",
			raiseToGB, d.cfg.ResourceLimits.MaxDiskGB)
	}
	d.notices.Notify(NoticeWarn, "disk_gate_blocked", msg, "", "")
}

// clearDiskGateWarning re-arms the machine-wide disk-gate WARN once fetching
// is possible again, and resolves the daemon-wide notice — that one only: the
// floor recovering does not unblock a leaf whose own gate still refuses, so
// its notice stays live until noteLeafDiskGatePassed ends it.
func (d *Daemon) clearDiskGateWarning() {
	d.diskGateMu.Lock()
	wasWarned := d.diskGateWarned
	d.diskGateWarned = false
	d.diskGateMu.Unlock()
	if wasWarned {
		d.logger.Info("disk space recovered: resuming work fetching")
		d.notices.ResolveDaemonWide("disk_gate_blocked")
	}
}

// noteLeafDiskGated records that this leaf's own disk gate refused in the
// current shouldFetch sweep. The first refusal since the leaf last passed
// logs one WARN and raises the leaf's own disk_gate_blocked notice — naming
// the leaf, the gate's reason and the max_disk_gb that would cover it, the
// figure the per-leaf API verdict shows (TB-41) — so a gate that blocks some
// leafs while others keep fetching is as visible as one that blocks them all.
// Later sweeps that still refuse stay silent; the fetcher's per-leaf skip
// keeps the Debug trail (TB-70). noteLeafDiskGatePassed ends it.
func (d *Daemon) noteLeafDiskGated(head string, leaf CachedLeafInfo, reason string) {
	d.diskGateMu.Lock()
	already := d.diskGatedLeafs[leaf.ID]
	if d.diskGatedLeafs == nil {
		d.diskGatedLeafs = make(map[string]bool)
	}
	d.diskGatedLeafs[leaf.ID] = true
	d.diskGateMu.Unlock()
	if already {
		return
	}

	label := leafLabel(leaf)
	raiseToGB := d.leafRaiseToGB(leaf)
	d.logger.Warn("not fetching leaf: disk-gated — its units are skipped until the gate clears",
		"server", head, "leaf_slug", label, "leaf_id", leaf.ID,
		"reason", reason, "raise_to_gb", raiseToGB,
		"data_dir_free_mb", client.DiskAvailableMB(d.cfg.DataDir))

	msg := fmt.Sprintf("Not fetching leaf %q: %s.", label, reason)
	if raiseToGB > 0 {
		msg += fmt.Sprintf(" It would be covered by max_disk_gb = %d (currently %d).",
			raiseToGB, d.cfg.ResourceLimits.MaxDiskGB)
	}
	d.notices.Notify(NoticeWarn, "disk_gate_blocked", msg, head, leaf.ID)
}

// noteLeafDiskGatePassed records that this leaf's own disk gate passed in the
// current sweep; if it had been refusing, that is logged and its notice ends.
func (d *Daemon) noteLeafDiskGatePassed(leaf CachedLeafInfo) {
	d.diskGateMu.Lock()
	was := d.diskGatedLeafs[leaf.ID]
	delete(d.diskGatedLeafs, leaf.ID)
	d.diskGateMu.Unlock()
	if was {
		d.logger.Info("disk gate cleared for leaf: resuming its fetching",
			"leaf_slug", leafLabel(leaf), "leaf_id", leaf.ID)
		d.notices.Resolve("disk_gate_blocked", "", leaf.ID)
	}
}

// resolveLeafDiskGatesExcept ends the stall of every gated leaf the current
// sweep did not visit — one no longer enabled here, or one the head would now
// refuse regardless of disk — since its gate no longer keeps anything from
// fetching. swept may be nil (the sweep visited nothing).
func (d *Daemon) resolveLeafDiskGatesExcept(swept map[string]bool) {
	d.diskGateMu.Lock()
	var gone []string
	for id := range d.diskGatedLeafs {
		if !swept[id] {
			gone = append(gone, id)
			delete(d.diskGatedLeafs, id)
		}
	}
	d.diskGateMu.Unlock()
	for _, id := range gone {
		d.logger.Info("disk-gated leaf is no longer enabled here: ending its stall", "leaf_id", id)
		d.notices.Resolve("disk_gate_blocked", "", id)
	}
}

// readinessCounts tallies, per attached head, how many enabled leafs this
// volunteer can ACTUALLY receive and run — applying the same gates the fetcher
// applies (leafRuntimeVerdict): a container leaf needs a registered container
// runtime AND per-head CONTAINER trust; a native-only leaf needs per-head
// NATIVE trust (native code is always machine-runnable, so trust is its only
// gate); WASM is always trusted. Counting a leaf the per-head trust would
// refuse produced the "eligible: 1" line for a volunteer that could never
// receive work (PB-5).
func (d *Daemon) readinessCounts() (total, eligible, containerBlocked, trustBlocked int) {
	for _, srv := range d.multiClient.Servers() {
		for _, lf := range d.enabledLeafs(srv.Name) {
			total++
			rt, missing, untrusted := leafRuntimeVerdict(lf, d.runtimeRegistry, srv.Config)
			switch {
			case rt == "container" && missing:
				containerBlocked++
			case untrusted:
				trustBlocked++
			default:
				eligible++
			}
		}
	}
	return total, eligible, containerBlocked, trustBlocked
}

// logReadiness logs a one-shot startup banner: the runtimes this volunteer can
// actually run, free disk vs the configured allowance, and how many of the
// attached leafs it is eligible for (per-head trust included — see
// readinessCounts). When nothing is runnable it escalates to WARN with the
// reason and remedy, so a misconfigured volunteer learns why in seconds instead
// of sitting silently idle.
func (d *Daemon) logReadiness() {
	if d.runtimeRegistry == nil || d.multiClient == nil {
		return
	}
	runtimes := d.runtimeRegistry.AvailableRuntimes()
	hasContainer := d.runtimeRegistry.GetRuntime("container") != nil

	availableMB := client.DiskAvailableMB(d.cfg.DataDir)
	allowanceMB := d.cfg.ResourceLimits.MaxDiskGB * 1024

	totalLeafs, eligibleLeafs, containerBlocked, trustBlocked := d.readinessCounts()

	d.logger.Info("volunteer ready",
		"runtimes", runtimes,
		"data_dir", d.cfg.DataDir,
		"disk_free_mb", availableMB,
		"disk_allowance_mb", allowanceMB,
		"eligible_leafs", eligibleLeafs,
		"trust_blocked_leafs", trustBlocked,
		"total_leafs", totalLeafs,
	)

	// "Connected, but you will get no work" — the actionable case worth a WARN.
	// When every leaf is runtime-blocked the verdict, its WARN and its notice
	// are owned by refreshRuntimeBlocked (TB-60), which the fetcher keeps
	// current from here on and which resolves the notice the moment a runtime
	// registers late (TB-59).
	if totalLeafs > 0 && eligibleLeafs == 0 && !d.refreshRuntimeBlocked() {
		d.logger.Warn("no runnable leafs: none of the attached leafs match this volunteer's available runtimes",
			"runtimes", runtimes, "total_leafs", totalLeafs, "container_blocked_leafs", containerBlocked, "has_container_runtime", hasContainer)
	}
}

// imageStorePaths returns the filesystem path(s) where the container backend
// stores images and extracts layers — normally one (Docker DockerRootDir /
// Podman graphroot), but more than one under the Docker containerd snapshotter
// (DockerRootDir plus the containerd content root, a different filesystem the
// blobs and overlayfs snapshots actually land on). ok is false when there is no
// container runtime, the backend can't be queried, or it reports no path —
// callers then skip the image-store disk gate rather than block, preserving the
// pre-#31 behavior for native-only volunteers or an unreachable engine. The
// result is cached for imageCacheCheckTTL so the fetch gate doesn't issue an
// /info call on every loop iteration. (TODO #31 + containerd-snapshotter
// follow-up.)
func (d *Daemon) imageStorePaths() ([]string, bool) {
	d.imgStoreMu.Lock()
	if !d.imgStoreChecked.IsZero() && time.Since(d.imgStoreChecked) < imageCacheCheckTTL {
		paths, known := d.imgStorePaths, d.imgStoreKnown
		d.imgStoreMu.Unlock()
		return paths, known
	}
	d.imgStoreMu.Unlock()

	paths, known := d.probeImageStorePaths()

	d.imgStoreMu.Lock()
	d.imgStoreChecked = time.Now()
	d.imgStorePaths = paths
	d.imgStoreKnown = known
	d.imgStoreMu.Unlock()
	return paths, known
}

func (d *Daemon) probeImageStorePaths() ([]string, bool) {
	if d.runtimeRegistry == nil {
		return nil, false
	}
	cr, ok := d.runtimeRegistry.GetRuntime("container").(*runtime.ContainerRuntime)
	if !ok || cr == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := cr.Client().Info(ctx)
	if err != nil || info == nil {
		return nil, false
	}
	paths := info.ImageStorePaths
	if len(paths) == 0 {
		// Older engine info / a backend that reports only the single data-root:
		// fall back to it so behavior is unchanged from pre-snapshotter resolution.
		if info.StoragePath == "" {
			return nil, false
		}
		paths = []string{info.StoragePath}
	}
	return paths, true
}

// allEnabledImageRefs returns the container image references of every enabled
// leaf across all attached heads — the set of images the volunteer wants cached.
// It is the keep-set for the container runtime's stale-image reaper, so a leaf's
// image is never reaped while another active leaf still needs it (e.g. grep-cpu
// :1.2 and grep-gpu :1.3-gpu, which share one repository).
func (d *Daemon) allEnabledImageRefs() []string {
	if d.multiClient == nil {
		return nil
	}
	seen := make(map[string]bool)
	var refs []string
	for _, srv := range d.multiClient.Servers() {
		for _, lf := range d.enabledLeafs(srv.Name) {
			if lf.ExecutionSpec == nil || lf.ExecutionSpec.Image == "" || seen[lf.ExecutionSpec.Image] {
				continue
			}
			seen[lf.ExecutionSpec.Image] = true
			refs = append(refs, lf.ExecutionSpec.Image)
		}
	}
	return refs
}

// abandonItem returns an un-run prefetched unit to the head so it isn't orphaned
// as ASSIGNED. Uses a detached context with a short timeout so it still reaches
// the head during shutdown, when the run context is already cancelled. See item 4.
// Flagged unrun_giveback: every caller returns a BUFFERED unit this volunteer
// never computed (shutdown clear, failed slot start), so the head closes the copy
// RETURNED — budget-neutral (TB-35). The head verifies the copy really never
// run-started before honoring the flag, so a start that failed AFTER StartWork
// landed still closes ABANDONED.
func (d *Daemon) abandonItem(item *PreFetchItem, reason string) {
	if item == nil || item.Conn == nil || item.Conn.Client == nil || item.WU == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := item.Conn.Client.AbandonWorkUnit(ctx, &lettucev1.AbandonWorkUnitRequest{
		WorkUnitId:    item.WU.ID,
		VolunteerId:   item.Conn.VolunteerID,
		PublicKey:     d.pubKey,
		Reason:        reason,
		UnrunGiveback: true,
	}); err != nil {
		d.logger.Warn("failed to abandon un-run work unit", "work_unit_id", item.WU.ID, "error", err)
		return
	}
	d.logger.Info("abandoned un-run work unit back to head", "work_unit_id", item.WU.ID, "reason", reason)
}

// abandonReasonLogTailBytes bounds the execution-log excerpt appended to an
// abandon reason. The reason crosses the wire and is written to the head's log,
// so it has to stay one readable line — long enough for the decisive last lines
// of a failing process, short enough not to swamp the operator's log.
const abandonReasonLogTailBytes = 500

// withLogTail appends an execution-log excerpt to an abandon reason, or returns
// the reason unchanged when there was nothing to read.
func withLogTail(reason, tail string) string {
	if tail == "" {
		return reason
	}
	return reason + "; output: " + tail
}

// logTailOrNone renders an execution-log excerpt for a log field, naming the
// absence explicitly so an empty tail is not mistaken for silent output.
func logTailOrNone(tail string) string {
	if tail == "" {
		return "(none captured)"
	}
	return tail
}

// noteLeafFailure records one local failure of a work unit's leaf against the
// per-leaf breaker, and emits the single loud WARN when this failure is the one
// that trips it. The volunteer is told what is happening and what it means —
// before this, a leaf that failed on every attempt produced nothing a volunteer
// would recognize as a problem with that leaf (TB-10).
func (d *Daemon) noteLeafFailure(wu *runtime.WorkUnit, reason string) {
	if d.leafFailures == nil || wu == nil {
		return
	}
	count, tripped := d.leafFailures.RecordFailure(wu.LeafID, reason)
	if !tripped {
		return
	}
	name, slug := d.resolveLeafInfo(wu.LeafID)
	d.logger.Warn("leaf keeps failing on this machine — pausing requests for it",
		"leaf_id", wu.LeafID,
		"leaf_name", name,
		"leaf_slug", slug,
		"consecutive_failures", count,
		"last_reason", reason,
		"cooldown", leafFailureCooldown,
		"remedy", "this leaf's work fails locally every time, so requesting more of it only churns units; the daemon will retry it after the cooldown. Check the log lines above for the process output, and report it to the head's operator if it persists")
	label := name
	if label == "" {
		label = slug
	}
	if label == "" {
		label = wu.LeafID
	}
	d.notices.Notify(NoticeWarn, "leaf_failing",
		fmt.Sprintf("Leaf %q keeps failing on this machine (%d consecutive failures; last reason: %s). Requests for it are paused for %s, then retried once. If it persists, report it to the head's operator.",
			label, count, reason, leafFailureCooldown),
		"", wu.LeafID)
}

// noteLeafSuccess clears a leaf's failure streak after a clean run, marking the
// recovery in the log when it un-pauses a leaf the breaker had tripped.
func (d *Daemon) noteLeafSuccess(wu *runtime.WorkUnit) {
	if d.leafFailures == nil || wu == nil {
		return
	}
	if d.leafFailures.RecordSuccess(wu.LeafID) {
		name, slug := d.resolveLeafInfo(wu.LeafID)
		d.logger.Info("leaf recovered, resuming requests for it",
			"leaf_id", wu.LeafID, "leaf_name", name, "leaf_slug", slug)
		d.notices.Resolve("leaf_failing", "", wu.LeafID)
	}
}

// AvailableRuntimeNames returns the runtime kinds this daemon has registered and
// can execute (lowercase). Exported for the management API so a client can tell
// which leafs this machine will ever be able to run.
func (d *Daemon) AvailableRuntimeNames() []string {
	if d.runtimeRegistry == nil {
		return nil
	}
	return d.runtimeRegistry.AvailableRuntimes()
}

// HasGPU reports whether this machine has a GPU the daemon can use: one must be
// present in the hardware detected at startup, and GPU work must not be disabled
// in config. Serves the management API rather than re-running detection, which
// on Windows means another exec.
func (d *Daemon) HasGPU() bool {
	if d.cfg != nil && d.cfg.ResourceLimits.MaxGPUVRAMPct == 0 {
		return false
	}
	return len(d.advertisedHardware().GetGpus()) > 0
}

// GPUBudget reports the GPU capabilities this daemon ADVERTISED to heads, in the
// same terms dispatch matches leafs against (TB-21): the largest allowed VRAM
// across this machine's GPUs, and the vendors and compute capabilities it offers.
//
// vramMB is VRAM * max_vram_pct / 100 per card, taking the largest — deliberately
// identical to the head's own computation, because a client comparing a leaf's
// requirement against raw card capacity would report machines eligible that the
// head refuses, which is the entire bug this exists to end. Read from the cached
// advertised hardware rather than re-detecting, so the answer is what the head was
// actually told, and so Windows does not pay for another exec.
// cardVRAMMB and vramPct describe the SAME card that produced vramMB, so a caller
// explaining the allowance quotes that card's own percentage rather than the global
// default — a per-GPU override in config makes those differ.
func (d *Daemon) GPUBudget() (vramMB, cardVRAMMB, vramPct int, vendors []string, computeCapabilities []string) {
	if !d.HasGPU() {
		return 0, 0, 0, nil, nil
	}
	for _, g := range d.advertisedHardware().GetGpus() {
		if eff := int(g.GetVramMb()) * int(g.GetMaxVramPct()) / 100; eff > vramMB {
			vramMB, cardVRAMMB, vramPct = eff, int(g.GetVramMb()), int(g.GetMaxVramPct())
		}
		if v := strings.ToUpper(strings.TrimSpace(g.GetVendor())); v != "" {
			vendors = append(vendors, v)
		}
		if cc := g.GetComputeCapability(); cc != "" {
			computeCapabilities = append(computeCapabilities, cc)
		}
	}
	return vramMB, cardVRAMMB, vramPct, vendors, computeCapabilities
}

// leafFailurePaused reports whether the per-leaf breaker is holding a leaf back.
// Called from the fetcher goroutine; the tracker takes its own lock.
func (d *Daemon) leafFailurePaused(leafID string) bool {
	if d.leafFailures == nil {
		return false
	}
	return d.leafFailures.Paused(leafID)
}

// LeafFailureSnapshot reports every leaf that has failed locally since the daemon
// started, newest first. Read by the management API so `status` and `leafs list`
// can show repeated failures instead of leaving them to head-side forensics.
func (d *Daemon) LeafFailureSnapshot() []LeafFailureSummary {
	if d.leafFailures == nil {
		return nil
	}
	return d.leafFailures.Snapshot()
}

// abandonUnit closes this volunteer's live copy (RESERVED or RUNNING) of a locally
// failed unit — non-zero exit, deadline-exceeded, runtime failure — back to the head
// as ABANDONED. AbandonWorkUnit is the protocol's only failure signal (SubmitResult
// carries no status), so without it a failed unit strands until the head's fault-monitor
// deadline sweep closes it EXPIRED — a full deadline window of latency per failure.
// Abandoning requeues it immediately, and ABANDONED copies feed the max_error_copies
// dead-letter ceiling. Detached context with a short timeout so it still reaches the
// head during shutdown drain, when the run context is already cancelled.
func (d *Daemon) abandonUnit(wu *runtime.WorkUnit, conn *ServerConnection, reason string) {
	if wu == nil || conn == nil || conn.Client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := conn.Client.AbandonWorkUnit(ctx, &lettucev1.AbandonWorkUnitRequest{
		WorkUnitId:  wu.ID,
		VolunteerId: conn.VolunteerID,
		PublicKey:   d.pubKey,
		Reason:      reason,
	}); err != nil {
		d.logger.Warn("failed to abandon failed work unit", "work_unit_id", wu.ID, "error", err)
		return
	}
	d.logger.Info("abandoned failed work unit back to head", "work_unit_id", wu.ID, "reason", reason)
}

// restoreCheckpoint downloads and extracts a checkpoint for a work unit, and
// reports whether it did. Every failure leaves the unit to start fresh, and the
// slot then does not call the task resumed: before, a checkpoint that failed to
// download (one over gRPC's 4 MiB receive limit, every time) was reported as
// "resumed from checkpoint" while the unit ran from the beginning.
func (d *Daemon) restoreCheckpoint(ctx context.Context, wu *runtime.WorkUnit, prep *runtime.PrepareResult, conn *ServerConnection) bool {
	resp, getErr := conn.Client.GetCheckpoint(ctx, &lettucev1.GetCheckpointRequest{
		WorkUnitId: wu.ID,
	})
	if getErr != nil {
		d.logger.Warn("failed to download checkpoint, starting fresh",
			"work_unit_id", wu.ID,
			"error", getErr,
		)
		return false
	}
	if !resp.HasCheckpoint {
		return false
	}
	checkpointDir := filepath.Join(prep.WorkDir, "checkpoint")
	if mkErr := os.MkdirAll(checkpointDir, 0755); mkErr != nil {
		d.logger.Warn("failed to create checkpoint dir", "error", mkErr)
		return false
	}
	if exErr := extractTar(resp.CheckpointData, checkpointDir); exErr != nil {
		d.logger.Warn("failed to extract checkpoint", "error", exErr)
		return false
	}
	d.logger.Info("restored checkpoint",
		"work_unit_id", wu.ID,
		"sequence", resp.CheckpointSequence,
	)
	return true
}

// runSlotHeartbeat (per-task heartbeat loop) is removed: per-task heartbeats no
// longer exist. Run-start is now an explicit StartWork RPC issued at slot handoff
// (see SlotManager.runSlot), and liveness is deadline-based. The abort/abandon
// responsibilities the heartbeat used to carry (the #20 reassigned-out drop,
// server-requested abort) are surfaced at StartWork (Ok=false / terminal error ->
// drop the unit) and SubmitResult (FailedPrecondition -> drop) instead.

// checkPauseSignals drains pause/resume signals from all sources.
func (d *Daemon) checkPauseSignals(pauseCh chan bool) {
	for {
		select {
		case shouldPause := <-pauseCh:
			d.setAutoPause(pauseSourceResource, shouldPause)
		case shouldPause := <-d.thermalPauseCh:
			d.setAutoPause(pauseSourceThermal, shouldPause)
		case shouldPause := <-d.yieldPauseCh:
			d.setAutoPause(pauseSourceBusy, shouldPause)
		case shouldPause := <-d.cpuTimePauseCh:
			d.setAutoPause(pauseSourceCPUTime, shouldPause)
		case shouldPause := <-d.userPauseCh:
			d.mu.Lock()
			d.userPaused = shouldPause
			d.mu.Unlock()
			if shouldPause {
				d.logger.Info("daemon paused by user")
			} else {
				d.logger.Info("daemon resumed by user")
			}
		default:
			return
		}
	}
}

// waitForResume blocks until the daemon is unpaused or ctx is cancelled.
// Returns false if ctx was cancelled. onSignal, when set, runs after each
// signal received while waiting — the run loop stops the fetcher there when
// a source that stops fetching joins a pause that did not.
func (d *Daemon) waitForResume(ctx context.Context, pauseCh chan bool, onSignal func()) bool {
	for {
		d.mu.Lock()
		paused := d.paused || d.userPaused
		d.mu.Unlock()
		if !paused {
			return true
		}
		if onSignal != nil {
			onSignal()
		}

		select {
		case <-ctx.Done():
			return false
		case shouldPause := <-pauseCh:
			d.setAutoPause(pauseSourceResource, shouldPause)
		case shouldPause := <-d.thermalPauseCh:
			d.setAutoPause(pauseSourceThermal, shouldPause)
		case shouldPause := <-d.yieldPauseCh:
			d.setAutoPause(pauseSourceBusy, shouldPause)
		case shouldPause := <-d.cpuTimePauseCh:
			d.setAutoPause(pauseSourceCPUTime, shouldPause)
		case shouldPause := <-d.userPauseCh:
			d.mu.Lock()
			d.userPaused = shouldPause
			d.mu.Unlock()
			if !shouldPause {
				d.logger.Info("daemon resumed by user")
			}
		}
	}
}

// Automatic pause sources. A user pause is separate (userPaused): it is the
// one `resume` undoes.
const (
	pauseSourceResource = "scheduled" // the resource monitor: schedule window, low disk
	pauseSourceThermal  = "thermal"   // the thermal monitor
	pauseSourceBusy     = "busy"      // the yield monitor: other programs need the CPU (TB-83)
	pauseSourceCPUTime  = "cpu_time"  // the CPU time limit's paused part (cpu_time.go)
)

// pauseReasonIdleUnknown is the reason reported in place of "scheduled" while
// "run when idle" cannot read this computer's idle time (scheduleReason), and
// IdleUnavailableNoticeCode the notice raised meanwhile (noteIdleDetection),
// which `doctor` also looks for.
const (
	pauseReasonIdleUnknown    = "idle_unknown"
	IdleUnavailableNoticeCode = "idle_detection_unavailable"
)

// setAutoPause records one automatic source's pause (on) or resume (off)
// and re-derives the daemon's paused state and reported reason from ALL the
// sources. Before the yield monitor joined, one flag was overwritten by
// whichever monitor signalled last, so a source resuming could unfreeze work
// another still held paused; each source now keeps its own flag. The reason
// ranks the sources — thermal over busy over the schedule — so the most
// serious explanation is the one shown when several hold at once.
func (d *Daemon) setAutoPause(source string, on bool) {
	d.mu.Lock()
	switch source {
	case pauseSourceResource:
		d.resourcePaused = on
	case pauseSourceThermal:
		d.thermalPaused = on
	case pauseSourceBusy:
		d.busyPaused = on
	case pauseSourceCPUTime:
		d.cpuTimePaused = on
	}
	d.paused = d.resourcePaused || d.thermalPaused || d.busyPaused || d.cpuTimePaused
	d.pauseReason = d.autoPauseReasonLocked()
	stillPaused := d.paused
	stillBy := d.pauseReason
	d.mu.Unlock()

	if source == pauseSourceCPUTime {
		// Every few seconds while the limit is set: Debug, not Info.
		d.logger.Debug("CPU time limit", "paused", on, "still_paused_by", stillBy)
		return
	}
	var msg string
	switch {
	case source == pauseSourceResource && on:
		msg = "daemon paused by resource monitor"
	case source == pauseSourceResource:
		msg = "daemon resumed by resource monitor"
	case source == pauseSourceThermal && on:
		msg = "daemon paused due to thermal throttle"
	case source == pauseSourceThermal:
		msg = "daemon resumed from thermal throttle"
	case on:
		msg = "daemon paused: other programs need the CPU (yield)"
	default:
		msg = "daemon resumed: other programs' CPU use fell (yield)"
	}
	if !on && stillPaused {
		d.logger.Info(msg, "still_paused_by", stillBy)
		return
	}
	d.logger.Info(msg)
}

// autoPauseReasonLocked ranks the automatic sources currently holding a
// pause. Caller holds d.mu.
func (d *Daemon) autoPauseReasonLocked() string {
	switch {
	case d.thermalPaused:
		return pauseSourceThermal
	case d.busyPaused:
		return pauseSourceBusy
	case d.resourcePaused:
		return pauseSourceResource
	case d.cpuTimePaused:
		return pauseSourceCPUTime
	}
	return ""
}

// autoPauseReason is the automatic source holding the pause, "cpu_time"
// included (PauseReason leaves it out); "" when none holds.
func (d *Daemon) autoPauseReason() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pauseReason
}

// onlyCPUTimePaused reports whether the CPU time limit's paused part is the
// only pause holding — no other automatic source and no user pause.
func (d *Daemon) onlyCPUTimePaused() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cpuTimePaused && !d.resourcePaused && !d.thermalPaused && !d.busyPaused && !d.userPaused
}

// pauseStopsFetching reports whether a source that stops the fetcher holds a
// pause: the schedule window or low disk, heat, or other programs' CPU use.
// A user pause and the CPU time limit leave it fetching.
func (d *Daemon) pauseStopsFetching() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.resourcePaused || d.thermalPaused || d.busyPaused
}

// waitForScheduleActive blocks until the scheduler says the daemon may run, and
// returns false only if ctx is cancelled while waiting.
//
// Crucially, if the schedule is currently inactive it first SUSPENDS any active
// slots before waiting, and RESUMES them once the schedule reopens. This matters
// for tasks resumed from a previous session: such a task is adopted into a slot and
// is already executing by the time the main loop reaches this gate. The plain
// schedule gate only blocks NEW slot-filling — it does not freeze running slots, and
// while the loop is parked here it cannot observe the resource monitor's pause
// signal either. Without suspending here, a resumed task would run straight through
// the entire off-schedule (or thermal/disk/user) window, silently violating the
// schedule. The suspend/resume pair lives in this one block so it stays balanced
// regardless of how the wait ends.
func (d *Daemon) waitForScheduleActive(ctx context.Context) bool {
	if d.scheduler == nil || d.scheduler.ShouldRun() {
		return true
	}

	hadActive := d.slotManager != nil && d.slotManager.ActiveCount() > 0
	if hadActive {
		d.slotManager.SuspendAll()
		d.logger.Info("schedule inactive: suspended active tasks until it reopens",
			"active_slots", d.slotManager.ActiveCount())
	} else {
		d.logger.Debug("scheduler says not active, waiting")
	}

	err := d.scheduler.WaitUntilActive(ctx)

	if hadActive {
		// Resume even on cancellation so the suspended processes are unfrozen for the
		// shutdown path to clean up; the SuspendAll above is otherwise unbalanced.
		// On cancellation, mark the shutdown first so ResumeAll treats a container
		// already cleaned up by its executor's racing cancel path as the success it
		// is rather than WARNing (TB-29).
		if err != nil {
			d.slotManager.SetShuttingDown()
		}
		d.slotManager.ResumeAll()
		if err == nil {
			d.logger.Info("schedule active again: resumed previously suspended tasks")
		}
	}

	return err == nil
}

// Stop signals the daemon to stop. Active work units are cancelled so the
// daemon can shut down promptly. Work directories are preserved for resumption.
func (d *Daemon) Stop() {
	d.mu.Lock()
	d.stopping = true
	cancel := d.runCancel
	d.mu.Unlock()
	// Cancel the run context to interrupt all active slot execution.
	// The slot cleanup will preserve work directories (shuttingDown flag).
	if cancel != nil {
		cancel()
	}
}

// osExitFunc is the function called to exit the process. Defaults to os.Exit.
// Tests override this via SetOsExitFunc to prevent actual process termination.
var osExitFunc = os.Exit

// SetOsExitFunc overrides the os.Exit function used by SuspendAndQuit.
// Returns a restore function. Intended for testing only.
func SetOsExitFunc(fn func(int)) func() {
	prev := osExitFunc
	osExitFunc = fn
	return func() { osExitFunc = prev }
}

// SuspendAndQuit suspends all compute processes, saves their PIDs to disk,
// releases children from the process group (so they survive as frozen orphans),
// and exits the daemon process immediately. The next daemon launch will find
// the orphans by PID and resume them — zero work lost.
//
// We use os.Exit instead of d.Stop because Stop() cancels the run context,
// which causes exec.CommandContext to kill the suspended processes — defeating
// the entire purpose. os.Exit bypasses all defers, keeping orphans alive.
func (d *Daemon) SuspendAndQuit() {
	d.mu.Lock()
	if d.stopping {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	// From here no native process starts, and one already starting has
	// been handed to its slot, so the snapshot below names every worker
	// this process leaves behind.
	d.launchMu.Lock()
	d.quitting = true
	d.launchMu.Unlock()

	// Suspend all running processes (NtSuspendProcess / SIGSTOP).
	saved := true
	if d.slotManager != nil {
		d.slotManager.SuspendAll()
		d.logger.Info("suspended all processes for quit",
			"active_slots", d.slotManager.ActiveCount())

		// Persist active tasks with PIDs so next launch can resume them.
		if err := d.saveActiveTasks(); err != nil {
			// The previous file is still on disk. A GPU worker it does not
			// name is stopped: the next launch would not know of its card.
			// Every other task stays frozen, as it would have been saved.
			d.logger.Error("cannot save suspended tasks; stopping the GPU workers the saved file does not name", "error", err)
			saved = d.stopUnrecordedGPUWorkers()
		}
	}

	// Release children from process group so they survive daemon exit.
	// On Windows: removes KILL_ON_JOB_CLOSE from the Job Object.
	// On Unix: clears tracked pgids so Terminate() won't kill them.
	// Only if a GPU worker without a record could not be stopped are all of
	// them ended instead, since that one could hold a card the next launch
	// gives to another task.
	if d.processGroup != nil {
		if saved {
			d.processGroup.ReleaseChildren()
		} else {
			d.processGroup.Terminate()
		}
	}

	d.logger.Info("exiting daemon, orphan processes will survive frozen")

	// Exit immediately. Do NOT call d.Stop() — it cancels the run context,
	// which triggers exec.CommandContext to kill the suspended processes.
	// os.Exit skips all defers, which is intentional: the cleanup defer in
	// Run() would call processGroup.Terminate() and kill everything.
	osExitFunc(0)
}

// stopUnrecordedGPUWorkers stops each native GPU worker that the task file
// on disk does not name with its PID, and reports whether every one of
// them was seen to exit.
func (d *Daemon) stopUnrecordedGPUWorkers() bool {
	named := make(map[string]int)
	if state, err := LoadActiveState(d.cfg.DataDir); err == nil && state != nil {
		for _, pt := range state.Tasks {
			named[pt.WorkUnitID] = pt.PID
		}
	}
	all := true
	for _, w := range d.slotManager.nativeGPUProcesses() {
		if pid, ok := named[w.unit]; ok && pid == w.handle.PID() {
			continue
		}
		if !stopSlotProcess(w.handle) {
			d.logger.Error("could not stop a GPU worker the saved file does not name", "work_unit_id", w.unit, "pid", w.handle.PID())
			all = false
		}
	}
	return all
}

// IsRunning returns true if the daemon loop is active.
func (d *Daemon) IsRunning() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running
}

// Pause pauses the daemon from fetching new work units. Does not cancel
// the current work unit in progress.
func (d *Daemon) Pause() error {
	d.mu.Lock()
	if d.userPaused {
		d.mu.Unlock()
		return fmt.Errorf("already paused")
	}
	d.userPaused = true
	d.mu.Unlock()
	// Signal the daemon loop (non-blocking).
	select {
	case d.userPauseCh <- true:
	default:
	}
	return nil
}

// Resume resumes the daemon after a user-initiated pause.
func (d *Daemon) Resume() error {
	d.mu.Lock()
	if !d.userPaused {
		d.mu.Unlock()
		return fmt.Errorf("not paused")
	}
	d.userPaused = false
	d.mu.Unlock()
	select {
	case d.userPauseCh <- false:
	default:
	}
	return nil
}

// IsPaused returns true if the daemon is paused by any source. The schedule
// verdict comes from LIVE policy, not only the signal-driven fields: the main
// loop's gate (waitForScheduleActive) parks and suspends slots without setting
// them, and it usually beats the resource monitor's pause signal to a closing
// window — always on a daemon booted inside one — so a gate-park was
// unrepresentable here and `status` showed an active, unexplained daemon for
// the whole window (TB-44). The CPU time limit's paused part is not a pause
// here: the limit is a standing setting reported by CPUTimeLimit (cpu_time.go).
func (d *Daemon) IsPaused() bool {
	d.mu.Lock()
	paused := d.userPaused || d.resourcePaused || d.thermalPaused || d.busyPaused
	d.mu.Unlock()
	return paused || d.scheduleClosed()
}

// PauseReason returns the reason the daemon is paused, or empty string if not
// paused. A user pause outranks everything (it is the state `resume` undoes);
// then the signal-driven reason — "thermal" over "busy" over "scheduled" when
// several sources hold at once (setAutoPause); then the live schedule verdict
// (TB-44). A schedule pause is reported as "idle_unknown" instead while "run
// when idle" cannot read the idle time (scheduleReason).
func (d *Daemon) PauseReason() string {
	d.mu.Lock()
	if d.userPaused {
		d.mu.Unlock()
		return "user"
	}
	if d.paused && d.pauseReason != pauseSourceCPUTime {
		reason := d.pauseReason
		d.mu.Unlock()
		if reason == pauseSourceResource {
			return d.scheduleReason()
		}
		return reason
	}
	d.mu.Unlock()
	if d.scheduleClosed() {
		return d.scheduleReason()
	}
	return ""
}

// scheduleReason names a schedule pause: "idle_unknown" while "run when idle"
// cannot read this computer's idle time, so the pause will not end on its own
// and must not be reported as an ordinary wait for the schedule; otherwise
// "scheduled".
func (d *Daemon) scheduleReason() string {
	if d.scheduler != nil && d.scheduler.IdleDetectionError() != nil {
		return pauseReasonIdleUnknown
	}
	return pauseSourceResource
}

// PauseDetail is one sentence of detail behind PauseReason, or "" when the
// reason needs none. For "busy" it is the measured share of the CPU other
// programs are using and both thresholds, so `status` and the app can say
// what the volunteer's setting saw (TB-83). For "idle_unknown" it says what
// the failed idle reading means and what fixes it.
func (d *Daemon) PauseDetail() string {
	switch d.PauseReason() {
	case pauseSourceBusy:
		if d.yieldMonitor == nil {
			return ""
		}
		return runtime.DescribeYieldPause(d.yieldMonitor.Snapshot())
	case pauseReasonIdleUnknown:
		return resource.DescribeIdleUnavailable()
	}
	return ""
}

// noteIdleDetection keeps the idle-detection notice in step with the
// scheduler: raised when idle readings start failing in "run when idle" mode,
// resolved when they work again.
func (d *Daemon) noteIdleDetection(err error) {
	if err != nil {
		d.notices.Notify(NoticeWarn, IdleUnavailableNoticeCode, resource.DescribeIdleUnavailable(), "", "")
		return
	}
	d.notices.Resolve(IdleUnavailableNoticeCode, "", "")
}

// YieldSnapshot reports the yield monitor's state (TB-83); the zero value
// when the daemon has none.
func (d *Daemon) YieldSnapshot() runtime.YieldSnapshot {
	if d.yieldMonitor == nil {
		return runtime.YieldSnapshot{}
	}
	return d.yieldMonitor.Snapshot()
}

// ThermalCapability reports where this machine's CPU temperature comes from
// (TB-77): as the thermal monitor detected when it started, or detected now
// if the monitors have not started yet. The GPU source is known only once the
// monitor has started; before that GPUSource is empty.
func (d *Daemon) ThermalCapability() runtime.ThermalCapability {
	if d.thermalMonitor != nil {
		if cap := d.thermalMonitor.Capability(); cap.CPUSource != "" {
			return cap
		}
	}
	return runtime.ThermalCapabilityReader()
}

// ThermalReadings is what the thermal monitor's last poll read — the CPU and
// GPU temperatures the pause thresholds were judged against, and the busiest
// card's utilisation. All zero while thermal protection is off, since nothing
// is read then, and before the first poll.
func (d *Daemon) ThermalReadings() runtime.ThermalReadings {
	if d.thermalMonitor == nil {
		return runtime.ThermalReadings{}
	}
	return d.thermalMonitor.Readings()
}

// scheduleClosed reports whether the scheduler currently forbids running —
// the live-policy half of IsPaused/PauseReason. The scheduler is set once at
// construction, so it is read without d.mu; ShouldRun takes no daemon locks.
func (d *Daemon) scheduleClosed() bool {
	return d.scheduler != nil && !d.scheduler.ShouldRun()
}

// CurrentTask holds info about an in-progress work unit.
type CurrentTask struct {
	WorkUnitID            string
	LeafID                string
	StartedAt             time.Time // original (first-ever) start, for reference
	ElapsedSeconds        int       // run time accrued across sessions (excludes daemon-down gap)
	WorkDir               string
	VizBundlePath         string
	CheckpointSequence    int32
	LastCheckpointAt      time.Time
	ResumedFromCheckpoint bool
	EstimatedSeconds      float64 // expected total seconds (estSecondsForUnit; 0 = unknown)
	Suspended             bool
	UserSuspended         bool // suspended by the volunteer's per-task suspend, not an automatic pause
	TotalPausedSeconds    int
	DeadlineSeconds       int32
	RuntimeType           string // "native", "container", or "wasm"
	ContainerImage        string
	ServerName            string
	ProcessID             int
	FetchedAt             time.Time
	CPUCores              int // the cores the task was granted when it started (0 = no CPU limit)
}

// GetCurrentTasks returns info about all in-progress work units across all slots.
func (d *Daemon) GetCurrentTasks() []CurrentTask {
	if d.slotManager == nil {
		return nil
	}
	return d.slotManager.GetCurrentTasks(d.estSecondsForUnit)
}

// SuspendTask suspends a single task by work unit ID.
func (d *Daemon) SuspendTask(workUnitID string) error {
	if d.slotManager == nil {
		return ErrTaskNotFound
	}
	return d.slotManager.SuspendSlot(workUnitID)
}

// ResumeTask resumes a single suspended task by work unit ID.
// Returns ErrDaemonPaused if the daemon is paused (resume blocked at daemon level).
// During the CPU time limit's paused part the task's own suspension ends and
// it resumes with the rest of the work.
func (d *Daemon) ResumeTask(workUnitID string) error {
	sm := d.slotManager
	if sm == nil {
		return ErrTaskNotFound
	}
	if d.IsPaused() {
		return ErrDaemonPaused
	}
	if d.onlyCPUTimePaused() {
		return sm.EndUserSuspend(workUnitID)
	}
	return sm.ResumeSlot(workUnitID)
}

// AbortTask cancels a single task by work unit ID, killing its process.
func (d *Daemon) AbortTask(workUnitID string) error {
	if d.slotManager == nil {
		return ErrTaskNotFound
	}
	return d.slotManager.AbortSlot(workUnitID)
}

// RestartTask stops a running task and runs its unit again from the start
// under the settings in force now: the cores its leaf is given, the
// volunteer's override for it, the limits. A task keeps the grant it started
// with for its whole run, so this is how a changed setting reaches a task
// already running. The run is stopped and the unit goes back to the front of
// the work buffer with its work dir — and with it any checkpoint the leaf
// wrote, so a leaf that checkpoints continues from its last one and any
// other starts over. The head still holds the unit as running on this
// machine, so its deadline keeps counting from the first start and its
// result is accepted as usual.
func (d *Daemon) RestartTask(workUnitID string) error {
	if d.slotManager == nil {
		return ErrTaskNotFound
	}
	return d.slotManager.RestartSlot(workUnitID)
}

// requeueForRestart puts a unit whose run was stopped by RestartTask back at
// the front of the work buffer, to be started with a fresh grant by the slot
// filler. It is already run-started at its head, which holds it as running
// rather than reserved, so it carries no reservation window for the buffer's
// lapse sweep; its checkpoint sequence continues from the stopped run's.
func (d *Daemon) requeueForRestart(result SlotResult) {
	q := d.prefetchQueue
	wu, prep := result.WU, result.Prep
	if q == nil || wu == nil || prep == nil {
		return
	}
	wu.CPUGrant = runtime.CPUGrant{}
	wu.ReservedUntilUnix = 0
	wu.CheckpointSequence = result.CheckpointSequence
	prep.OrphanPID = 0
	prep.OrphanContainerID = ""
	prep.ElapsedAccrued = 0
	prep.PausedAccrued = 0
	prep.OriginalStartedAt = time.Time{}
	q.PushFront(&PreFetchItem{
		WU:         wu,
		Prep:       prep,
		Runtime:    result.Runtime,
		Conn:       result.Conn,
		FetchedAt:  result.FetchedAt,
		RunStarted: true,
	})
	d.logger.Info("task restarting from the start with the current settings",
		"work_unit_id", wu.ID, "leaf_id", wu.LeafID, "slot", result.SlotID)
}

// GetQueuedCount returns the number of work units in the prefetch queue.
func (d *Daemon) GetQueuedCount() int {
	if d.prefetchQueue == nil {
		return 0
	}
	return d.prefetchQueue.Len()
}

// QueuedTask describes a work unit waiting in the prefetch queue.
type QueuedTask struct {
	WorkUnitID      string
	LeafID          string
	DeadlineSeconds int32
	FetchedAt       time.Time
	// StartBy is when the buffer returns the unit to its head unrun if no
	// slot has started it (PreFetchItem.StartBy); zero when it never will.
	StartBy    time.Time
	ServerName string
}

// GetQueuedTasks returns details of all work units in the prefetch queue.
func (d *Daemon) GetQueuedTasks() []QueuedTask {
	if d.prefetchQueue == nil {
		return nil
	}
	items := d.prefetchQueue.Items()
	tasks := make([]QueuedTask, 0, len(items))
	for _, item := range items {
		serverName := ""
		if item.Conn != nil {
			serverName = item.Conn.Config.DisplayName()
		}
		tasks = append(tasks, QueuedTask{
			WorkUnitID:      item.WU.ID,
			LeafID:          item.WU.LeafID,
			DeadlineSeconds: item.WU.DeadlineSeconds,
			FetchedAt:       item.FetchedAt,
			StartBy:         item.StartBy(expiringDropThreshold, reservationDropMargin),
			ServerName:      serverName,
		})
	}
	return tasks
}

// GetStartedAt returns when the daemon started running.
func (d *Daemon) GetStartedAt() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startedAt
}

// GetConfig returns the current daemon configuration.
func (d *Daemon) GetConfig() *config.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg
}

// GetMultiClient returns the multi-server client.
func (d *Daemon) GetMultiClient() *MultiServerClient {
	return d.multiClient
}

// ApplyConfig applies new configuration to the running daemon without restart.
// A changed CPU budget or max_running_tasks bounds the tasks started
// afterwards; running tasks keep the grants they started with.
//
// The resource_limits block is live (TB-79): a change reaches, in this one
// call, the budgets admission books against (they read the configuration),
// the advertisement every poll carries as CurrentAvailable — the figure a
// head's dispatch gate compares a leaf's requirements against, so the head
// agrees with admission from the next poll — and the memory ceilings the
// runtimes enforce (they read the live budget). Before this the advertisement
// and the ceilings were the start-up figures until a restart, so a lowered
// memory limit left the head sending leafs the budget could not hold and
// the client running them above what admission had booked.
func (d *Daemon) ApplyConfig(newCfg *config.Config) {
	d.mu.Lock()
	oldCfg := d.cfg
	d.cfg = newCfg
	d.mu.Unlock()

	// Reinitialize weights from new config.
	d.initializeWeights()

	// The CPU time limit is this machine's own business: heads are not told
	// it, and its cycle picks a change up within a second (cpu_time.go).
	oldLimits, newLimits := config.ResourceLimits{}, newCfg.ResourceLimits
	if oldCfg != nil {
		oldLimits = oldCfg.ResourceLimits
	}
	if oldPct, newPct := oldLimits.CPUTimePct(), newLimits.CPUTimePct(); oldCfg != nil && oldPct != newPct {
		if newPct >= 100 {
			d.logger.Info("CPU time limit removed: work runs continuously")
		} else {
			run, pause := cpuTimeCycle(newPct)
			d.logger.Info("CPU time limit set: running work is paused and resumed in turn", "max_cpu_time_pct", newPct,
				"runs", DescribeCPUTimeLimit(newPct, run, pause))
		}
	}
	oldLimits.MaxCPUTimePct, newLimits.MaxCPUTimePct = 0, 0
	if oldCfg == nil || oldLimits != newLimits || !reflect.DeepEqual(oldCfg.GPUOverrides, newCfg.GPUOverrides) {
		d.applyBandwidthLimit(newCfg.ResourceLimits.MaxBandwidthMbps)
		d.setAdvertisedResourceLimits()
		hw := d.advertisedHardware()
		d.logger.Info("resource limits changed: heads are told the new figures from the next poll, admission books against them now, and running tasks keep the ceilings they started with",
			"max_memory_mb", newCfg.ResourceLimits.MaxMemoryMB, "advertised_max_memory_mb", hw.GetMaxMemoryMb(),
			"advertised_host_max_memory_mb", hw.GetHostMaxMemoryMb(),
			"max_cpu_cores", newCfg.ResourceLimits.MaxCPUCores, "advertised_max_cpu_cores", hw.GetMaxCpuCores(),
			"advertised_host_max_cpu_cores", hw.GetHostMaxCpuCores(),
			"max_disk_gb", newCfg.ResourceLimits.MaxDiskGB, "max_gpu_vram_pct", newCfg.ResourceLimits.MaxGPUVRAMPct,
			"advertised_gpus", len(hw.GetGpus()))
	}

	// A raised memory limit does not raise what the container engine's VM can
	// hold (TB-63): say so again against the new figure, or clear the notice
	// when the limit now fits. The CPU limit likewise (TB-75). And the
	// notices about a CPU setup that works against the volunteer.
	d.refreshContainerMemoryNotice()
	d.refreshContainerCPUNotice()
	d.refreshCPUSetupNotices()

	// The yield block is live (TB-90): the monitor judges its next sample
	// against the new thresholds, turning the setting off releases a pause it
	// holds, and turning it on starts sampling — no restart, unlike the
	// thermal block, which the monitor still copies at construction.
	if d.yieldMonitor != nil && (oldCfg == nil || oldCfg.Yield != newCfg.Yield) {
		d.yieldMonitor.SetConfig(yieldMonitorConfig(newCfg.Yield))
	}
}

// applyBandwidthLimit makes resource_limits.max_bandwidth_mbps the pace of the
// transfers this process makes itself (netlimit): artifact, input-data and viz
// downloads, result submission, checkpoints and every other RPC to a head,
// each direction held to the figure separately. It takes effect on connections
// already open. Image pulls are the container engine's own and are not
// limited, which the log line says so a volunteer watching a pull at full
// speed is not left guessing. Logged only when the figure changes.
func (d *Daemon) applyBandwidthLimit(mbps int) {
	if mbps < 0 {
		mbps = 0
	}
	if netlimit.Mbps() == mbps {
		return
	}
	netlimit.SetMbps(mbps)
	if mbps == 0 {
		d.logger.Info("network bandwidth limit removed: transfers run at the link's speed")
		return
	}
	d.logger.Info("network bandwidth limited: this client's downloads, and separately its uploads, stay under the figure; container image pulls are made by the container engine and are not limited",
		"max_bandwidth_mbps", mbps)
}

// yieldMonitorConfig maps the config file's yield block onto the monitor's
// settings; construction and a live change (TB-90) share it.
func yieldMonitorConfig(c config.YieldConfig) runtime.YieldConfig {
	return runtime.YieldConfig{
		Enabled:             c.Enabled,
		CPUPausePct:         c.CPUPausePct,
		CPUResumePct:        c.CPUResumePct,
		WindowSeconds:       c.WindowSeconds,
		PollIntervalSeconds: c.PollIntervalSeconds,
	}
}

// SetBackoff overrides backoff durations (for testing).
func (d *Daemon) SetBackoff(initial, max time.Duration) {
	d.initialBackoff = initial
	d.maxBackoff = max
}

// leafPreferences returns the leaf ID filter and block list from config.
func (d *Daemon) leafPreferences() (leafIDs, blockedIDs []string) {
	switch d.cfg.Leafs.Mode {
	case "SPECIFIC":
		leafIDs = d.cfg.Leafs.LeafIDs
	case "BLOCKLIST":
		blockedIDs = d.cfg.Leafs.BlockedIDs
	}
	return
}

// GetLeafCache returns the daemon's leaf cache (for management API access).
func (d *Daemon) GetLeafCache() *LeafCache {
	return d.leafCache
}

// GetWeightedSelector returns the daemon's weighted selector (for management API access).
func (d *Daemon) GetWeightedSelector() *WeightedSelector {
	return d.weightedSelector
}

// GetMachineManager returns the Podman machine manager, or nil if no Podman
// binary has been found. Since TB-59 the manager can appear after start (the
// detector creates it the first time a probe finds the binary), so the
// detector's is preferred over the one handed in at construction.
func (d *Daemon) GetMachineManager() *runtime.PodmanMachineManager {
	if mm := d.containerFactory.MachineManager(); mm != nil {
		return mm
	}
	return d.machineManager
}

// advertisedHardware returns the hardware capabilities this machine currently
// advertises to heads — what registration sends and what every poll carries
// as CurrentAvailable. May be nil in tests that never advertise.
func (d *Daemon) advertisedHardware() *lettucev1.HardwareCapabilities {
	d.hwMu.RLock()
	defer d.hwMu.RUnlock()
	return d.cachedHW
}

// AdvertisedHardware is advertisedHardware for the management package's tests.
func (d *Daemon) AdvertisedHardware() *lettucev1.HardwareCapabilities {
	return d.advertisedHardware()
}

// updateAdvertisedHardware replaces the advertised hardware with a copy that
// mutate has changed. A copy, not an in-place write: the fetcher hands the
// current advertisement to gRPC on its own goroutine, and a field write under
// it would be a race. mutate runs under hwMu and must not read the
// advertisement back through advertisedHardware.
func (d *Daemon) updateAdvertisedHardware(mutate func(hw *lettucev1.HardwareCapabilities)) {
	d.hwMu.Lock()
	defer d.hwMu.Unlock()
	if d.cachedHW == nil {
		return
	}
	hw := proto.Clone(d.cachedHW).(*lettucev1.HardwareCapabilities)
	mutate(hw)
	d.cachedHW = hw
}

// setAdvertisedMemoryMB replaces the advertised hardware with a copy whose
// memory budget is mb (the TB-63 late-detection clip).
func (d *Daemon) setAdvertisedMemoryMB(mb int) {
	d.updateAdvertisedHardware(func(hw *lettucev1.HardwareCapabilities) { hw.MaxMemoryMb = int32(mb) })
}

// All engine connections use the startup detection and the same outstanding
// reservations. A second probe could disagree with the advertised inventory.
func (d *Daemon) wireGPUReservations(rt runtime.Runtime) {
	if gpu, ok := rt.(gpuRuntime); ok {
		gpu.UseGPUReservations(&d.gpuReservations)
	}
}

// setAdvertisedResourceLimits rebuilds the resource_limits half of the
// advertisement from the live configuration (TB-79): the memory and CPU
// budgets — max_memory_mb / max_cpu_cores the container budgets (the
// configuration clipped to the container engine's VM where there is one —
// ContainerMemoryBudgetMB, ContainerCPUBudgetCores), host_max_memory_mb /
// host_max_cpu_cores the configuration itself, the budgets of native and WASM
// work (client.SetHostBudgets, TB-85) — the disk allowance, the bandwidth
// cap, and the GPU list with the configured share and the per-GPU overrides
// applied to the detection the start-up advertisement was built from — the
// same rules registration used (client.ApplyGPUConfig), so a changed share
// advertises exactly what a restart would. The detected figures (total
// memory, core count, free disk, the GPU models) are kept. Without a
// retained detection the GPU list is left as it is.
func (d *Daemon) setAdvertisedResourceLimits() {
	memMB, cores := d.ContainerMemoryBudgetMB(), d.ContainerCPUBudgetCores()
	d.refreshGPUInventory()
	d.updateAdvertisedHardware(func(hw *lettucev1.HardwareCapabilities) {
		hw.MaxMemoryMb = int32(memMB)
		hw.MaxCpuCores = int32(cores)
		client.SetHostBudgets(hw, d.cfg.ResourceLimits)
		hw.MaxDiskMb = int64(d.cfg.ResourceLimits.MaxDiskGB) * 1024
		hw.MaxBandwidthMbps = int32(d.cfg.ResourceLimits.MaxBandwidthMbps)
	})
}

// ContainerVMMemoryMB reports the memory of the VM the registered container
// engine runs inside (0 when there is no container runtime, the engine shares
// the host's RAM, or its VM size is unknown) — the fact behind a memory budget
// below the configuration (TB-63).
func (d *Daemon) ContainerVMMemoryMB() int {
	if d.runtimeRegistry == nil || d.runtimeRegistry.GetRuntime("container") == nil {
		return 0
	}
	_, engineMB := d.containerFactory.ContainerMemory()
	return engineMB
}

// HostMemoryBudgetMB is the whole-machine memory budget this daemon works to:
// the configured max_memory_mb. Every running unit together stays within it,
// and a unit that runs directly on the machine (native, WASM) is measured
// against it alone (TB-85). It is advertised to heads as host_max_memory_mb,
// the figure a head compares a native or WASM leaf with.
func (d *Daemon) HostMemoryBudgetMB() int {
	if d.cfg == nil {
		return 0
	}
	return d.cfg.ResourceLimits.MaxMemoryMB
}

// ContainerMemoryBudgetMB is the memory budget container work gets: the
// configured max_memory_mb, clipped to what the container engine's VM can hold
// less headroom where the engine runs inside one (runtime.ContainerMemoryBudgetMB,
// TB-63). It is the max_memory_mb advertised to heads — every runtime's work
// fits it, and a head compares a container leaf with it — the budget the
// container units are booked against together, and the container runtime's
// ceiling, so all three agree. With no container engine, or one that shares
// the host's RAM, it is the configuration.
//
// It used to be the one memory budget for everything (MemoryBudgetMB), so on a
// Mac whose VM was smaller than the limit, native and WASM work — which never
// runs inside the VM — was booked, enforced and advertised at the VM's size
// too (TB-85).
func (d *Daemon) ContainerMemoryBudgetMB() int {
	return runtime.ContainerMemoryBudgetMB(d.HostMemoryBudgetMB(), d.ContainerVMMemoryMB())
}

// memoryBudgetFor is the memory budget a unit is measured against: the
// container budget for a container unit, the host budget for any other
// (TB-85).
func (d *Daemon) memoryBudgetFor(wu *runtime.WorkUnit) int {
	if isContainerUnit(wu) {
		return d.ContainerMemoryBudgetMB()
	}
	return d.HostMemoryBudgetMB()
}

// bookedMemMB is the memory admission books for a unit: its declaration
// clamped to its runtime's budget (runtime.BookedMemMB) — the same figure that
// runtime enforces (BG-16).
func (d *Daemon) bookedMemMB(wu *runtime.WorkUnit) int {
	if wu == nil {
		return 0
	}
	return runtime.BookedMemMB(int(wu.ExecutionSpec.MaxMemoryMB), d.memoryBudgetFor(wu))
}

// bookedContainerMemMB is bookedMemMB for a container unit and 0 for any
// other — the bookings the container budget is summed from (TB-85).
func (d *Daemon) bookedContainerMemMB(wu *runtime.WorkUnit) int {
	if !isContainerUnit(wu) {
		return 0
	}
	return d.bookedMemMB(wu)
}

// MemoryLimitedByVM reports whether the container engine's VM, not the
// configuration, is what bounds container work's memory budget (TB-63).
func (d *Daemon) MemoryLimitedByVM() bool {
	if d.cfg == nil {
		return false
	}
	return d.ContainerVMMemoryMB() > 0 && d.ContainerMemoryBudgetMB() < d.cfg.ResourceLimits.MaxMemoryMB
}

// applyContainerMemoryBudget lowers the advertised memory budget to what the
// container engine's VM can hold, when that is below the configuration, and
// raises the volunteer-facing notice. Called once a container runtime is
// registered — at start (start-up clamps the advertisement it registers with
// before the daemon exists, and Run raises the notice) and on a late detection
// (registerContainerRuntime, before the heads are re-told).
func (d *Daemon) applyContainerMemoryBudget() {
	if d.MemoryLimitedByVM() {
		d.setAdvertisedMemoryMB(d.ContainerMemoryBudgetMB())
	}
	d.refreshContainerMemoryNotice()
}

// refreshContainerMemoryNotice keeps the "container_memory_clipped" notice in
// step with the facts. The VM clip is worth the volunteer's attention only when
// it costs something (TB-92): when an enabled container leaf declares more
// memory than the container engine's VM can hold, but no more than the memory
// limit — the VM, not the limit, is then what keeps heads from sending it. The
// notice and one WARN name the leaf, both figures and the remedy; the notice is
// resolved once no enabled leaf is held back (the VM was enlarged and the
// engine re-detected, or the limit or the enabled leafs changed).
//
// It used to be raised whenever the limit exceeded the VM's budget by any
// margin — 31 MB, which the app's 256 MB slider stops could never close, was
// enough to put a warning on every start — and, before TB-85, the clip was a
// real loss for native work as well. A clip that holds nothing back is now
// logged once at Info: native and WebAssembly work get the whole limit, so a
// VM smaller than the limit is an ordinary, often deliberate, setup.
func (d *Daemon) refreshContainerMemoryNotice() {
	const code = "container_memory_clipped"
	if !d.MemoryLimitedByVM() {
		d.vmNotices.forget(code)
		d.notices.Resolve(code, "", "")
		return
	}
	cfgMB := d.cfg.ResourceLimits.MaxMemoryMB
	budget := d.ContainerMemoryBudgetMB()
	engineMB := d.ContainerVMMemoryMB()
	held := d.vmHeldContainerLeafs(func(l CachedLeafInfo) int {
		if l.ExecutionSpec == nil {
			return 0
		}
		return int(l.ExecutionSpec.MaxMemoryMB)
	}, budget, cfgMB, "MB")
	if !d.vmNotices.changed(code, fmt.Sprint(budget, engineMB, cfgMB, held)) {
		return
	}
	if len(held) == 0 {
		d.notices.Resolve(code, "", "")
		d.logger.Info("container work is limited to what the container engine's VM can hold, and every enabled container leaf fits it; native and WebAssembly work use the whole memory limit",
			"engine_vm_memory_mb", engineMB, "headroom_mb", runtime.ContainerVMHeadroomMB,
			"container_memory_budget_mb", budget, "max_memory_mb", cfgMB)
		return
	}
	d.logger.Warn("container engine's VM is smaller than an enabled container leaf needs; heads do not send this machine that leaf until the VM is enlarged",
		"engine_vm_memory_mb", engineMB, "headroom_mb", runtime.ContainerVMHeadroomMB,
		"container_memory_budget_mb", budget, "max_memory_mb", cfgMB,
		"held_back_leafs", strings.Join(held, ", "),
		"remedy", "enlarge the VM's memory (Podman: `podman machine stop`, `podman machine set --memory <MB>`, `podman machine start`; Podman Desktop or Docker Desktop: Settings → Resources)")
	d.notices.Notify(NoticeWarn, code,
		fmt.Sprintf("Container work on this machine is limited to %d MB: the container engine runs inside a virtual machine with %d MB, and %d MB is kept back for the machine itself. %s, so heads will not send %s here. Native and WebAssembly work still use your full %d MB limit. To run %s, enlarge the machine's memory (Podman: `podman machine set --memory`; Podman Desktop or Docker Desktop: Settings → Resources) and restart Lettuce.",
			budget, engineMB, runtime.ContainerVMHeadroomMB, heldPhrase(held), heldObject(held), cfgMB, heldObject(held)),
		"", "")
}

// refreshContainerVMNotices re-evaluates both VM-clip notices. Called when
// what they depend on may have changed without a configuration change: the
// leaf catalog, after the fetcher refreshes it (TB-92).
func (d *Daemon) refreshContainerVMNotices() {
	d.refreshContainerMemoryNotice()
	d.refreshContainerCPUNotice()
}

// vmHeldContainerLeafs names the enabled container leafs the container
// engine's VM keeps from running on this machine (TB-92): each needs — by
// need, 0 when the leaf states nothing — more than the container budget but
// no more than the configured limit (a limit of 0 is none), so enlarging the
// VM, not raising the limit, is what would let a head send it. A leaf whose
// head is not trusted for CONTAINER, or with no container runtime registered,
// is left out: the VM is not what stops it. Each entry is "<name> needs <n>
// <unit>", sorted and without repeats (a leaf enabled on two heads is one
// entry).
func (d *Daemon) vmHeldContainerLeafs(need func(CachedLeafInfo) int, containerBudget, limit int, unit string) []string {
	if d.multiClient == nil || d.leafCache == nil {
		return nil
	}
	seen := map[string]bool{}
	var held []string
	for _, srv := range d.multiClient.Servers() {
		for _, leaf := range d.enabledLeafs(srv.Name) {
			rt, missing, untrusted := leafRuntimeVerdict(leaf, d.runtimeRegistry, srv.Config)
			if rt != runtime.RuntimeContainer || missing || untrusted {
				continue
			}
			n := need(leaf)
			if n <= containerBudget || (limit > 0 && n > limit) {
				continue
			}
			name := leaf.Name
			if name == "" {
				name = leaf.Slug
			}
			entry := fmt.Sprintf("%s needs %d %s", name, n, unit)
			if !seen[entry] {
				seen[entry] = true
				held = append(held, entry)
			}
		}
	}
	sort.Strings(held)
	return held
}

// heldPhrase joins vmHeldContainerLeafs' entries into the notice's sentence
// ("GREP f14 needs 7000 MB", "A needs 3000 MB and B needs 7000 MB").
func heldPhrase(held []string) string {
	switch len(held) {
	case 0:
		return ""
	case 1:
		return held[0]
	default:
		return strings.Join(held[:len(held)-1], ", ") + " and " + held[len(held)-1]
	}
}

// heldObject is the pronoun the notice refers back to the held leafs with.
func heldObject(held []string) string {
	if len(held) == 1 {
		return "it"
	}
	return "them"
}

// vmNoticeState remembers, per VM-clip notice code, the facts the notice was
// last raised or resolved for, so re-evaluating it — on every configuration
// change, engine detection and leaf-catalog refresh (TB-92) — logs and counts
// only a change, not every look.
type vmNoticeState struct {
	mu   sync.Mutex
	last map[string]string
}

// changed records key as code's current facts and reports whether they differ
// from the last recorded ones.
func (s *vmNoticeState) changed(code, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[string]string{}
	}
	if prev, ok := s.last[code]; ok && prev == key {
		return false
	}
	s.last[code] = key
	return true
}

// forget drops code's recorded facts: the clip is gone, and its return is
// news again whatever it looks like.
func (s *vmNoticeState) forget(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.last, code)
}

// containerKillNote explains an exit code 137 on a container unit: 137 is a
// kill, and for a container almost always the kill at its memory limit. The
// note goes into the abandon reason the head logs and into the leaf-failing
// notice the volunteer sees, so it says whose limit it was: the earlier "usually
// out of memory at its 7000 MB limit" was read as the volunteer's own machine
// running out, even on machines allowing Lettuce hundreds of gigabytes.
//
//   - The leaf's own limit: the figure the leaf declares, set by its owner and
//     the same on every machine. Not this computer running out of memory.
//   - Lettuce's default, when the leaf declares none: also the same everywhere.
//   - Lowered here: the leaf declares more than this machine gave it. The
//     container engine's VM (both figures and the VM's size, as before), or
//     this machine's memory setting for Lettuce, with both figures.
//
// The figure is the limit the container was started with, as the runtime
// reports it (ExecutionResult.MemoryLimitMB), not one recomputed at the kill
// from a budget the volunteer may have changed while the unit ran. A result
// that does not carry it (a container adopted from an earlier session) falls
// back to the limit the current budget gives. Exit 137 is any SIGKILL, so the
// note says "most likely". Empty for any other exit code or a non-container
// unit.
func (d *Daemon) containerKillNote(wu *runtime.WorkUnit, res *runtime.ExecutionResult) string {
	if wu == nil || res == nil || res.ExitCode != 137 || wu.Runtime != runtime.RuntimeContainer {
		return ""
	}
	declared := int(wu.ExecutionSpec.MaxMemoryMB)
	limit := res.MemoryLimitMB
	if limit <= 0 {
		limit = runtime.BookedMemMB(declared, d.ContainerMemoryBudgetMB())
	}
	if declared > limit {
		// This machine gave the unit less than the leaf declares. Name what did:
		// the VM, when it is what bounds container work's budget here, else the
		// volunteer's own memory setting.
		configMB := d.HostMemoryBudgetMB()
		if engineMB := d.ContainerVMMemoryMB(); engineMB > 0 && (configMB <= 0 || d.ContainerMemoryBudgetMB() < configMB) {
			return fmt.Sprintf("killed for memory: the unit declares %d MB but container work on this machine is limited to %d MB by the container engine's VM of %d MB", declared, limit, engineMB)
		}
		return fmt.Sprintf("killed, most likely for using more than its memory limit of %d MB: the leaf declares %d MB, and this machine's memory setting for Lettuce lowered that to %d MB", limit, declared, limit)
	}
	if declared <= 0 {
		return fmt.Sprintf("killed, most likely for using more than its memory limit of %d MB, Lettuce's default for a leaf that declares none, the same on every machine; it does not mean this computer ran out of memory", limit)
	}
	return fmt.Sprintf("killed, most likely for using more than the leaf's own memory limit of %d MB, which the leaf's owner sets and which is the same on every machine; it does not mean this computer ran out of memory", limit)
}

// ContainerBackend reports the engine the registered container runtime is
// connected to, and whether a container runtime is registered at all. The
// management API reports THIS — what the daemon actually runs on — rather
// than the config's backend preference, which is empty on an auto-configured
// host and said "not installed" beside running containers (TB-59).
func (d *Daemon) ContainerBackend() (runtime.BackendInfo, bool) {
	if d.runtimeRegistry == nil {
		return runtime.BackendInfo{}, false
	}
	rt := d.runtimeRegistry.GetRuntime("container")
	if rt == nil {
		return runtime.BackendInfo{}, false
	}
	if b, ok := d.containerFactory.Backend(); ok {
		return b, true
	}
	// A runtime registered without the detector (tests, a hand-built
	// registry): the runtime itself knows its backend kind at least.
	if cr, ok := rt.(*runtime.ContainerRuntime); ok && cr != nil {
		return runtime.BackendInfo{Backend: cr.Backend()}, true
	}
	return runtime.BackendInfo{}, true
}

// ContainerDetectError is why the most recent engine probe found an engine but
// could not build its runtime; empty when it could, or found nothing.
func (d *Daemon) ContainerDetectError() string {
	return d.containerFactory.LastError()
}

// TakeContainerRedetectForceForTest reads and clears the loop's force flag,
// as the loop does on a wake, for tests that drive RedetectContainerRuntime
// by hand.
func (d *Daemon) TakeContainerRedetectForceForTest() bool {
	return d.containerRedetectForce.Swap(false)
}

// ContainerRedetectWakePendingForTest reports whether a wake is queued for
// the loop, consuming it.
func (d *Daemon) ContainerRedetectWakePendingForTest() bool {
	select {
	case <-d.containerRedetectCh:
		return true
	default:
		return false
	}
}

// SetSlotManagerForTest injects a SlotManager into the daemon for testing.
// This allows external test packages (e.g., management) to exercise task
// visibility and per-task control endpoints without running the full daemon loop.
func (d *Daemon) SetSlotManagerForTest(sm *SlotManager) {
	d.slotManager = sm
}

// SetMultiClientForTest injects a MultiServerClient into the daemon for testing.
// This allows external test packages (e.g., management) to test GetHeads()
// volunteer ID population without running the full daemon loop.
func (d *Daemon) SetMultiClientForTest(mc *MultiServerClient) {
	d.multiClient = mc
}

// StartThermalMonitorForTest starts the daemon's thermal monitor as Run does,
// polling every poll, so a test (here or in an external package such as
// management) can see what it reads and signals without running the full
// daemon loop. It stops with ctx.
func (d *Daemon) StartThermalMonitorForTest(ctx context.Context, poll time.Duration) {
	d.thermalMonitor.SetPollIntervalForTest(poll)
	d.thermalMonitor.Start(ctx)
}

// RecordLeafFailureForTest drives the per-leaf failure breaker directly, so an
// external test package (e.g. management) can assert that a recorded failure
// reaches the API without running a work unit.
func (d *Daemon) RecordLeafFailureForTest(leafID, reason string) {
	d.noteLeafFailure(&runtime.WorkUnit{LeafID: leafID}, reason)
}

// initializeWeights computes effective leaf weights from cache + config preferences.
func (d *Daemon) initializeWeights() {
	headWeights := make(map[string]int)
	for _, srv := range d.cfg.Servers {
		name := srv.DisplayName()
		w := srv.Weight
		if w <= 0 {
			w = 100
		}
		headWeights[name] = w

		// Compute effective leaf weights for this server.
		defaults := d.leafCache.GetDefaultWeights(name)
		lp := srv.LeafPreferences
		mode := lp.Mode
		if mode == "" {
			mode = "ALL"
		}

		effective := make(map[string]int)
		switch mode {
		case "ALL":
			// Start with researcher defaults.
			for slug, dw := range defaults {
				effective[slug] = dw
			}
			// Overlay any custom weights.
			for slug, cw := range lp.Weights {
				effective[slug] = cw
			}
		case "SPECIFIC":
			enabledSet := make(map[string]bool, len(lp.Enabled))
			for _, slug := range lp.Enabled {
				enabledSet[slug] = true
			}
			for slug := range enabledSet {
				if cw, ok := lp.Weights[slug]; ok {
					effective[slug] = cw
				} else if dw, ok := defaults[slug]; ok {
					effective[slug] = dw
				} else {
					effective[slug] = 100
				}
			}
		case "BLOCKLIST":
			disabledSet := make(map[string]bool, len(lp.Disabled))
			for _, slug := range lp.Disabled {
				disabledSet[slug] = true
			}
			for slug, dw := range defaults {
				if disabledSet[slug] {
					continue
				}
				if cw, ok := lp.Weights[slug]; ok {
					effective[slug] = cw
				} else {
					effective[slug] = dw
				}
			}
			// Also include leafs from cache that aren't in defaults but exist.
			leafs := d.leafCache.GetLeafs(name)
			for _, leaf := range leafs {
				if disabledSet[leaf.Slug] {
					continue
				}
				if _, ok := effective[leaf.Slug]; !ok {
					if cw, ok := lp.Weights[leaf.Slug]; ok {
						effective[leaf.Slug] = cw
					} else {
						effective[leaf.Slug] = 100
					}
				}
			}
		}

		d.weightedSelector.SetLeafWeights(name, effective)
	}
	d.weightedSelector.SetHeadWeights(headWeights)
}

// availableServers returns servers not currently in backoff.
func (d *Daemon) availableServers() []*ServerConnection {
	var available []*ServerConnection
	for _, srv := range d.multiClient.Servers() {
		if srv.Available || time.Since(srv.LastError) >= srv.Backoff {
			available = append(available, srv)
		}
	}
	return available
}

// enabledLeafs returns the leafs the fetcher should poll on a head: the cached
// public catalog filtered by the server's leaf preferences, PLUS the head's
// explicitly pinned leafs (attach --leaf, PB-16). Pins are appended even when
// the catalog does not list them — UNLISTED/PRIVATE leafs are absent from
// GetHeadInfo by design and are reachable only by requesting them by id — and
// they bypass the slug-based preference filters (an explicit attach is the
// stronger signal, and an unlisted leaf has no slug to filter on anyway).
func (d *Daemon) enabledLeafs(serverName string) []CachedLeafInfo {
	leafs := d.leafCache.GetLeafs(serverName)

	// Find the server config.
	var lp config.LeafPreferences
	var pinned []string
	for _, srv := range d.cfg.Servers {
		if srv.DisplayName() == serverName {
			lp = srv.LeafPreferences
			pinned = srv.PinnedLeafIDs
			break
		}
	}

	if leafs == nil && len(pinned) == 0 {
		return nil
	}

	mode := lp.Mode
	if mode == "" {
		mode = "ALL"
	}

	var result []CachedLeafInfo
	switch mode {
	case "SPECIFIC":
		enabledSet := make(map[string]bool, len(lp.Enabled))
		for _, slug := range lp.Enabled {
			enabledSet[slug] = true
		}
		for _, leaf := range leafs {
			if enabledSet[leaf.Slug] {
				result = append(result, leaf)
			}
		}
	case "BLOCKLIST":
		disabledSet := make(map[string]bool, len(lp.Disabled))
		for _, slug := range lp.Disabled {
			disabledSet[slug] = true
		}
		for _, leaf := range leafs {
			if !disabledSet[leaf.Slug] {
				result = append(result, leaf)
			}
		}
	default: // "ALL" and anything unrecognized
		result = append(result, leafs...)
	}

	// Append pins not already present. When the catalog knows the pinned leaf
	// (a PUBLIC leaf pinned explicitly) its cached info is used; otherwise a
	// minimal descriptor carries the id — the slug doubles as the id for
	// selector bookkeeping, and the per-unit prepare/trust gates do the rest.
	for _, pin := range pinned {
		already := false
		for _, leaf := range result {
			if leaf.ID == pin {
				already = true
				break
			}
		}
		if already {
			continue
		}
		info := CachedLeafInfo{ID: pin, Slug: pin, Name: pin, State: "ACTIVE"}
		for _, leaf := range leafs {
			if leaf.ID == pin {
				info = leaf
				break
			}
		}
		result = append(result, info)
	}
	for i := range result {
		result[i] = result[i].fetchShape()
	}
	return result
}

// fetchShape keeps requirements common to every copy. During publication
// transitions the head knows which pinned programs are still assignable.
// Treat their execution settings like those of an explicitly attached
// unlisted leaf, then check the returned unit before preparing it.
func (leaf CachedLeafInfo) fetchShape() CachedLeafInfo {
	if leaf.HasPinnedAlternatives {
		leaf.ExecutionSpec = nil
		leaf.EstimatedDurationSeconds = 0
		if leaf.ResourceRequirements != nil && leaf.ResourceRequirements.GPUType != "" {
			rr := *leaf.ResourceRequirements
			rr.GPUType = "" // from the current execution config
			leaf.ResourceRequirements = &rr
		}
	}
	return leaf
}

// assignmentShape resolves a mixed queue to the program on this copy.
// The catalog still supplies the leaf's common CPU and disk requirements.
func (leaf CachedLeafInfo) assignmentShape(wu *runtime.WorkUnit) CachedLeafInfo {
	leaf = leaf.fetchShape()
	leaf.HasPinnedAlternatives = false
	spec := wu.ExecutionSpec
	leaf.ExecutionSpec = &CachedExecutionSpec{
		Binaries: spec.Binaries, Image: spec.Image, GPURequired: spec.GPURequired,
		GPUType: spec.GPUType, MaxMemoryMB: spec.MaxMemoryMB, MaxDiskMB: spec.MaxDiskMB,
		NetworkAccess: spec.NetworkAccess, SharedArtifacts: spec.SharedArtifacts,
	}
	return leaf
}

// serverBlockedLeafIDs returns the leaf IDs that a server's leaf_preferences
// exclude — every cached leaf for the server that enabledLeafs filters out
// (under SPECIFIC or BLOCKLIST mode). The steady-state fetch path already only
// requests enabled leaves by id, but the any-leaf fallback (used before the leaf
// cache is populated, or for heads that don't surface a catalog) would otherwise
// let the head dispatch a blocked leaf. Passing these as BlockedLeafIds makes the
// per-server preference authoritative at dispatch on every path. Returns nil when
// the cache is empty (nothing to translate slugs against yet).
func (d *Daemon) serverBlockedLeafIDs(serverName string) []string {
	all := d.leafCache.GetLeafs(serverName)
	if len(all) == 0 {
		return nil
	}
	enabled := make(map[string]bool, len(all))
	for _, lf := range d.enabledLeafs(serverName) {
		enabled[lf.ID] = true
	}
	var blocked []string
	for _, lf := range all {
		if lf.ID != "" && !enabled[lf.ID] {
			blocked = append(blocked, lf.ID)
		}
	}
	return blocked
}

// filterOut returns servers not in the excluded set.
func filterOut(servers []*ServerConnection, excluded map[string]bool) []*ServerConnection {
	var result []*ServerConnection
	for _, srv := range servers {
		if !excluded[srv.Name] {
			result = append(result, srv)
		}
	}
	return result
}

// buildSubmitRequest creates a SubmitResultRequest from a work unit, execution result, and server connection.
func (d *Daemon) buildSubmitRequest(wu *runtime.WorkUnit, result *runtime.ExecutionResult, conn *ServerConnection) *lettucev1.SubmitResultRequest {
	return &lettucev1.SubmitResultRequest{
		WorkUnitId:           wu.ID,
		VolunteerId:          conn.VolunteerID,
		PublicKey:            d.pubKey,
		OutputData:           result.OutputData,
		OutputChecksumSha256: result.OutputChecksum,
		Metadata:             runtime.MetricsToProto(&result.Metrics),
	}
}

// pendingResultRetryInterval is how often the retry worker resweeps persisted
// results that failed to submit.
const pendingResultRetryInterval = 60 * time.Second

// persistPendingResult marshals a completed result's submit request to disk so it
// can be retried after a submission failure. See item 6.
func (d *Daemon) persistPendingResult(wu *runtime.WorkUnit, result SlotResult, conn *ServerConnection, req *lettucev1.SubmitResultRequest) {
	blob, err := proto.Marshal(req)
	if err != nil {
		d.logger.Error("failed to marshal pending result", "work_unit_id", wu.ID, "error", err)
		return
	}
	wallClock := result.Result.Metrics.WallClockSeconds
	cpuSeconds := wallClock - int64(result.TotalPausedDur.Seconds())
	if cpuSeconds < 0 {
		cpuSeconds = 0
	}
	if err := SavePendingResult(d.cfg.DataDir, PendingResult{
		WorkUnitID:       wu.ID,
		LeafID:           wu.LeafID,
		ServerName:       conn.Name,
		RequestProto:     blob,
		WallClockSeconds: wallClock,
		CPUSeconds:       cpuSeconds,
		CPUCores:         wu.CPUGrant.Cores,
		CreatedAt:        time.Now().UTC(),
	}); err != nil {
		d.logger.Error("failed to persist pending result", "work_unit_id", wu.ID, "error", err)
		return
	}
	d.logger.Info("persisted result for retry", "work_unit_id", wu.ID, "server", conn.Name)
}

// runPendingResultRetry resubmits persisted results until the head accepts them.
// It sweeps once on start (recovering results stranded by a previous run) and
// then every pendingResultRetryInterval until ctx is cancelled.
// bufferMaintenanceInterval is how often buffered units are re-checked for
// expiry independently of the fetcher. It only has to be short relative to the
// margins the sweep enforces — 10% of a unit's deadline, and
// reservationDropMargin (60s) before the head-side reservation lapses — not to
// the deadline itself.
const bufferMaintenanceInterval = 30 * time.Second

// runBufferMaintenance ages buffered work units out on a timer that is
// independent of the fetcher and of the coordinator loop (TB-19).
//
// Both of those stop during a pause: a thermal or resource pause cancels the
// fetcher's context, and the coordinator then blocks in waitForResume. The
// buffer, however, keeps ageing — a unit's head-side reservation lapses on wall
// clock whether or not this client is doing anything — so the sweep needs an
// owner that survives a pause. It is tied to the run context, so it stops only
// when the daemon does.
func (d *Daemon) runBufferMaintenance(ctx context.Context) {
	ticker := time.NewTicker(bufferMaintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The fetcher is replaced on every pause/resume, so read it under the
			// lock rather than capturing one at start-up. A nil fetcher (pre-start
			// or post-shutdown) simply means there is nothing to sweep yet.
			d.mu.Lock()
			f := d.fetcher
			d.mu.Unlock()
			if f != nil {
				f.sweepBuffer()
			}
			d.refreshCPUSetupNotices()
		}
	}
}

func (d *Daemon) runPendingResultRetry(ctx context.Context) {
	d.retryPendingResults(ctx)
	ticker := time.NewTicker(pendingResultRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.retryPendingResults(ctx)
		}
	}
}

// retryPendingResults attempts one resubmission of each persisted result. A
// result is deleted once it reaches the head (accepted or rejected — either way
// retrying won't change the verdict); only transport failures keep it for the
// next sweep.
func (d *Daemon) retryPendingResults(ctx context.Context) {
	pending, err := ListPendingResults(d.cfg.DataDir)
	if err != nil {
		d.logger.Warn("failed to list pending results", "error", err)
		return
	}
	for _, pr := range pending {
		select {
		case <-ctx.Done():
			return
		default:
		}

		conn := d.serverByName(pr.ServerName)
		if conn == nil {
			d.logger.Debug("pending result: no connection for server, will retry later",
				"server", pr.ServerName, "work_unit_id", pr.WorkUnitID)
			continue
		}

		var req lettucev1.SubmitResultRequest
		if err := proto.Unmarshal(pr.RequestProto, &req); err != nil {
			d.logger.Error("pending result: corrupt request, dropping",
				"work_unit_id", pr.WorkUnitID, "error", err)
			_ = DeletePendingResult(d.cfg.DataDir, pr.WorkUnitID)
			continue
		}

		// A minute for the head, plus the time the stored request takes to
		// upload under the volunteer's bandwidth limit, if one is set.
		submitCtx, cancel := context.WithTimeout(ctx, netlimit.Allowance(60*time.Second, int64(len(pr.RequestProto)), 0))
		resp, err := conn.Client.SubmitResult(submitCtx, &req)
		cancel()
		if err != nil {
			// Classify the failure. A definitive (terminal) gRPC rejection means
			// the result reached the head and was rejected on its content/identity;
			// resending the identical bytes can never succeed, so drop the file to
			// stop the unbounded disk+RPC retry leak. Anything else (transport
			// failure, non-status error, or a transient/unclassified code) is kept
			// for the next sweep.
			if refusal := classifySubmitError(err); refusal != submitRetryable {
				if refusal == submitRefusedNotNeeded {
					d.noteResultNotNeeded(&runtime.WorkUnit{ID: pr.WorkUnitID, LeafID: pr.LeafID},
						pr.ServerName, pr.WallClockSeconds, pr.CPUSeconds, err)
				} else {
					st, _ := status.FromError(err)
					d.logger.Warn("pending result: rejected by head, dropping",
						"work_unit_id", pr.WorkUnitID, "server", pr.ServerName,
						"code", st.Code(), "message", st.Message())
				}
				if delErr := DeletePendingResult(d.cfg.DataDir, pr.WorkUnitID); delErr != nil {
					d.logger.Warn("pending result: failed to delete after rejection",
						"work_unit_id", pr.WorkUnitID, "error", delErr)
				}
				continue
			}
			d.logger.Warn("pending result: resubmit failed, will retry later",
				"work_unit_id", pr.WorkUnitID, "server", pr.ServerName, "error", err)
			continue
		}

		// Reached the head — stop retrying regardless of accept/reject.
		if err := DeletePendingResult(d.cfg.DataDir, pr.WorkUnitID); err != nil {
			d.logger.Warn("pending result: failed to delete after resubmit",
				"work_unit_id", pr.WorkUnitID, "error", err)
		}
		d.logger.Info("pending result resubmitted",
			"work_unit_id", pr.WorkUnitID, "accepted", resp.Accepted, "server", pr.ServerName)
		d.recordHistory(&runtime.WorkUnit{ID: pr.WorkUnitID, LeafID: pr.LeafID, CPUGrant: runtime.CPUGrant{Cores: pr.CPUCores}},
			pr.WallClockSeconds, pr.CPUSeconds, resp.Accepted, pr.ServerName)
	}
}

// isTerminalSubmitCode reports whether a gRPC status code from SubmitResult is a
// definitive, resend-invariant rejection of the result. For these codes the head
// reached a verdict on the request's fixed content or identity (parse/validation
// failure, checksum mismatch, missing entity, key mismatch, closed assignment, or
// an existing record), so resending the identical persisted bytes can never
// succeed and the file should be dropped. Every other code — transport/availability
// failures (Unavailable, DeadlineExceeded, Canceled), server-side faults (Internal,
// ResourceExhausted), and the catch-all codes.Unknown (which also covers non-status
// errors, since status.FromError yields Unknown for them) — is transient: the result
// may still land on a later sweep, so it is kept and retried.
func isTerminalSubmitCode(code codes.Code) bool {
	switch code {
	case codes.InvalidArgument,
		codes.NotFound,
		codes.PermissionDenied,
		codes.FailedPrecondition,
		codes.AlreadyExists:
		return true
	default:
		return false
	}
}

// submitRefusal is what a SubmitResult error means for the result it carried.
type submitRefusal int

const (
	// submitRetryable: the result may still land — a transport failure, a
	// non-status error, or a transient code. It is kept and resent.
	submitRetryable submitRefusal = iota
	// submitRefusedNotNeeded: the head had already finalized the work unit, so
	// it did not need this result. Final, and not a fault of this machine.
	submitRefusedNotNeeded
	// submitRefusedFinal: any other definitive rejection (isTerminalSubmitCode).
	submitRefusedFinal
)

// headUnitFinalizedRefusal is the text of the head's FailedPrecondition refusal
// of a result for a work unit that was already finalized: "work unit already
// finalized; result is too late to accept". The status carries no structured
// reason, so this text is the only way to tell it from the head's other
// FailedPrecondition answer to a submission, "no active assignment for this
// volunteer and work unit". A refusal worded otherwise is still final; it is
// only not recognised as "not needed".
const headUnitFinalizedRefusal = "already finalized"

// classifySubmitError sorts a SubmitResult error into the three cases the
// first submission and the retry worker both act on, so the two paths answer
// "is this final?" with one predicate.
func classifySubmitError(err error) submitRefusal {
	st, ok := status.FromError(err)
	if !ok || !isTerminalSubmitCode(st.Code()) {
		return submitRetryable
	}
	if st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), headUnitFinalizedRefusal) {
		return submitRefusedNotNeeded
	}
	return submitRefusedFinal
}

// noteResultNotNeeded records a run whose result the head refused because the
// work unit was already finalized: other machines' results completed it while
// this copy ran, or it was finalized after this copy's deadline lapsed. Nothing
// went wrong on this machine and nothing is lost — the head records no result,
// no credit and no penalty for it — so it is logged at Info, not as a failure,
// and it goes into the local history marked "not needed" so the run is not
// missing from the volunteer's own record.
func (d *Daemon) noteResultNotNeeded(wu *runtime.WorkUnit, serverName string, wallClockSeconds, activeSeconds int64, err error) {
	st, _ := status.FromError(err)
	d.logger.Info("result not needed: the head had already finalized this work unit (other machines' results completed it, or it was finalized after this copy's deadline); it earns no credit and is not resent",
		"work_unit_id", wu.ID,
		"leaf_id", wu.LeafID,
		"server", serverName,
		"message", st.Message(),
	)
	d.writeHistory(wu, wallClockSeconds, activeSeconds, false, HistoryOutcomeNotNeeded, serverName)
}

// serverByName returns the active server connection with the given name, or nil.
func (d *Daemon) serverByName(name string) *ServerConnection {
	if d.multiClient == nil {
		return nil
	}
	for _, srv := range d.multiClient.Servers() {
		if srv.Name == name {
			return srv
		}
	}
	return nil
}

// recordHistory appends a history entry and logs a warning on failure.
//
// The entry carries the leaf's display name alongside its id when the head cache
// knows it, so `history` can show "extract2-student-crowd" rather than a UUID
// prefix even with the daemon stopped (TB-46). resolveLeafInfo answers with the
// id itself when the leaf is unknown; that is not a name and is not recorded.
func (d *Daemon) recordHistory(wu *runtime.WorkUnit, wallClockSeconds int64, cpuSeconds int64, accepted bool, serverName string) {
	d.writeHistory(wu, wallClockSeconds, cpuSeconds, accepted, "", serverName)
}

// writeHistory appends one history entry; outcome is empty or one of the
// HistoryOutcome values. The run's active seconds replace its estimate in the
// weights' balance, whatever the head made of the result: the run used the
// machine's time.
func (d *Daemon) writeHistory(wu *runtime.WorkUnit, wallClockSeconds, cpuSeconds int64, accepted bool, outcome, serverName string) {
	if d.weightedSelector != nil {
		ran := cpuSeconds
		if ran <= 0 {
			ran = wallClockSeconds
		}
		d.weightedSelector.RecordCompletion(serverName, wu.LeafID, wu.ID, float64(ran), wu.CPUGrant.Cores)
	}
	leafName, _ := d.resolveLeafInfo(wu.LeafID)
	if leafName == wu.LeafID {
		leafName = ""
	}
	if histErr := AppendHistory(d.cfg.DataDir, HistoryEntry{
		WorkUnitID:       wu.ID,
		LeafID:           wu.LeafID,
		LeafName:         leafName,
		ServerName:       serverName,
		CompletedAt:      time.Now().UTC(),
		WallClockSeconds: wallClockSeconds,
		CPUSeconds:       cpuSeconds,
		CPUCores:         wu.CPUGrant.Cores,
		ResultAccepted:   accepted,
		Outcome:          outcome,
	}); histErr != nil {
		d.logger.Warn("failed to write history entry", "error", histErr)
	}
}

// resolveLeafInfo looks up the display name and slug for a leaf ID from the cache.
func (d *Daemon) resolveLeafInfo(leafID string) (name, slug string) {
	if d.leafCache != nil {
		for _, leafs := range d.leafCache.AllLeafs() {
			for _, l := range leafs {
				if l.ID == leafID {
					return l.Name, l.Slug
				}
			}
		}
	}
	return leafID, leafID
}

// --- PID file management ---

// WritePID writes the current process PID to {dataDir}/daemon.pid.
func WritePID(dataDir string) error {
	pidPath := filepath.Join(dataDir, "daemon.pid")
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return fmt.Errorf("creating data directory: %w", err)
	}
	return os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644)
}

// RemovePID removes the PID file.
func RemovePID(dataDir string) {
	os.Remove(filepath.Join(dataDir, "daemon.pid"))
}

// ReadPID reads the PID from {dataDir}/daemon.pid.
func ReadPID(dataDir string) (int, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, "daemon.pid"))
	if err != nil {
		return 0, fmt.Errorf("reading PID file: %w", err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		return 0, fmt.Errorf("parsing PID: %w", err)
	}
	return pid, nil
}

// Older task files omitted the runtime for native work. Resolve that
// spelling before checking the head's current grants.
func persistedRuntime(name string) string {
	if rt := runtime.NormalizeRuntimeName(name); rt != "" {
		return rt
	}
	return runtime.RuntimeNative
}

// resumePersistedTasks loads tasks saved from a previous session and resumes
// them. Work directories were preserved on shutdown; execution restarts from
// any checkpoint files found in the work dir.
func (d *Daemon) resumePersistedTasks(ctx context.Context) {
	state, err := LoadActiveState(d.cfg.DataDir)
	if err != nil {
		d.logger.Warn("failed to load persisted tasks", "error", err)
		ClearActiveState(d.cfg.DataDir)
		state = nil
	}
	// A crash can leave a GPU container that no saved task names. Its card
	// is reserved before any slot can choose one, like a saved worker's.
	known := make(map[string]bool)
	if state != nil {
		for _, pt := range state.Tasks {
			known[pt.WorkUnitID] = true
		}
	}
	stranded := d.protectStrandedGPUContainers(ctx, d.registeredContainerRuntime(), known)
	if state == nil || len(state.Tasks) == 0 {
		if stranded {
			d.persistActiveTasks()
		}
		return
	}

	d.logger.Info("found persisted tasks from previous session",
		"count", len(state.Tasks),
		"saved_at", state.SavedAt,
	)

	// Build a server lookup by gRPC address.
	serverByAddr := make(map[string]*ServerConnection)
	if mc := d.multiClient; mc != nil {
		for _, srv := range mc.Servers() {
			serverByAddr[srv.Config.GRPCAddress] = srv
		}
	}

	// Protect every possible container owner before any slot can choose
	// a device. The resume loop may skip a task or run out of slots before
	// reaching it. Only a successful handoff to RestoreContainer removes
	// the worker from the set that still needs confirmed cleanup.
	waiting := make(map[string]PersistedTask)
	d.recoveredGPUUnits = make(map[string]bool)
	runnable := state.Tasks[:0]
	for _, pt := range state.Tasks {
		d.recoveredGPUUnits[pt.WorkUnitID] = true
		conn := serverByAddr[pt.ServerGRPCAddress]
		if pt.missingGPUFields || pt.RetireGPU != nil {
			d.retireSavedGPU(ctx, pt, state.SavedAt, conn)
			continue
		}
		if pt.ExecutionSpec.GPURequired && persistedRuntime(pt.RuntimeName) == runtime.RuntimeContainer {
			if !d.protectGPUContainer(ctx, &pt) {
				if pt.GPUContainerStopped {
					d.abandonUnit(&runtime.WorkUnit{ID: pt.WorkUnitID}, conn, "cannot restart stopped GPU container")
				} else {
					d.retireSavedGPU(ctx, pt, state.SavedAt, conn)
				}
				continue
			}
			if !pt.GPUContainerStopped {
				waiting[pt.WorkUnitID] = pt
			}
		}
		// A native GPU worker that may still run keeps its card from now
		// until a slot supervises it again or its exit is confirmed. Every
		// way the loop below can pass it by leaves it in waiting.
		if pt.ExecutionSpec.GPURequired && persistedRuntime(pt.RuntimeName) == runtime.RuntimeNative && pt.PID > 0 {
			if identifySavedWorker(pt, state.SavedAt) == workerGone {
				pt.PID, pt.PIDStart = 0, ""
			} else {
				d.gpuReservations.HoldForRecovery(pt.WorkUnitID, pt.GPUDeviceID)
				waiting[pt.WorkUnitID] = pt
			}
		}
		runnable = append(runnable, pt)
	}
	state.Tasks = runnable
	d.beginRecovery(state)
	// releaseHeld ends a native worker's recovery hold once its exit is known.
	releaseHeld := func(unit string) {
		if held, ok := waiting[unit]; ok && persistedRuntime(held.RuntimeName) == runtime.RuntimeNative {
			delete(waiting, unit)
			d.gpuReservations.ReleaseAfterRecovery(unit)
		}
	}
	resumed := 0
	for _, pt := range state.Tasks {
		conn := serverByAddr[pt.ServerGRPCAddress]
		rtName := persistedRuntime(pt.RuntimeName)
		_, holding := waiting[pt.WorkUnitID]
		if conn == nil || !conn.Config.TrustsRuntime(rtName) || (pt.PID > 0 && rtName != runtime.RuntimeNative) {
			d.logger.Warn("skipping persisted task without current head trust", "work_unit_id", pt.WorkUnitID, "runtime", rtName)
			// A GPU worker is retired below and keeps its card until it exits.
			if !holding && pt.PID > 0 && isProcessAliveFunc(pt.PID) {
				if err := retireArtifactProcess(ctx, pt, state.SavedAt); err != nil {
					d.logger.Warn("could not stop suspended task", "error", err)
				}
			}
			continue
		}
		// Check original native file bindings before any GPU claim or PID wake.
		if pt.PID > 0 && len(pt.ExecutionSpec.SharedArtifacts) > 0 && isProcessAliveFunc(pt.PID) &&
			!nativeArtifactLinksCurrent(d.cfg.DataDir, pt.WorkDir, pt.ExecutionSpec.SharedArtifacts) {
			if err := retireArtifactProcess(ctx, pt, state.SavedAt); err != nil {
				d.logger.Warn("cannot retire process with stale shared files; skipping restart", "work_unit_id", pt.WorkUnitID, "error", err)
				continue
			}
			d.logger.Info("restarting from checkpoint to rebind shared files", "work_unit_id", pt.WorkUnitID)
			pt.PID, pt.PIDStart = 0, ""
			releaseHeld(pt.WorkUnitID)
		}
		// Never wake a process that is not verifiably the saved worker: its
		// PID may have been reused. A verified worker is opened once, here,
		// and from then on reached only through that handle.
		var handle *savedProcess
		if pt.PID > 0 && isProcessAliveFunc(pt.PID) {
			identity := identifySavedWorker(pt, state.SavedAt)
			if identity == workerVerified {
				var err error
				if handle, err = openSavedProcess(pt, state.SavedAt); err != nil {
					identity = identifySavedWorker(pt, state.SavedAt)
					if identity == workerVerified {
						identity = workerUnverified
					}
				}
			}
			switch identity {
			case workerGone:
				pt.PID, pt.PIDStart = 0, ""
				releaseHeld(pt.WorkUnitID)
			case workerUnverified:
				if pt.ExecutionSpec.GPURequired || len(pt.ExecutionSpec.SharedArtifacts) > 0 {
					d.logger.Warn("cannot verify saved worker identity, skipping restart", "work_unit_id", pt.WorkUnitID)
					continue
				}
				d.logger.Warn("cannot verify saved worker identity; running the task again without waking it", "work_unit_id", pt.WorkUnitID, "pid", pt.PID)
				pt.PID, pt.PIDStart = 0, ""
			}
		}
		// Try to resume a suspended orphan process by PID first.
		// This handles the "tray quit" case: processes are frozen in memory,
		// daemon exited, now we're back. Just wake them up.
		if handle != nil {
			slotID := d.slotManager.AvailableSlotID()
			if slotID < 0 {
				handle.Close()
				d.logger.Warn("no slots available for PID resume", "pid", pt.PID)
				break
			}

			// Resume the frozen process. It is still held to the CPU grant the
			// previous session gave it (the cgroup or Job Object bookkeeping
			// died with that session, so it cannot be changed), and it is
			// booked at that grant again below.
			var gpu *runtime.NativeRuntime
			// rehold returns the card to the recovery hold: the worker is
			// retired below, keeping it until the exit is confirmed.
			rehold := func() {
				if gpu != nil {
					gpu.ReleaseGPU(pt.WorkUnitID)
				}
				d.gpuReservations.HoldForRecovery(pt.WorkUnitID, pt.GPUDeviceID)
			}
			if pt.ExecutionSpec.GPURequired {
				gpu, _ = d.runtimeRegistry.GetRuntime(runtime.RuntimeNative).(*runtime.NativeRuntime)
				// Hand the card from the recovery hold to the task itself.
				// Nothing else can claim a card while recovery runs.
				d.gpuReservations.ReleaseAfterRecovery(pt.WorkUnitID)
				if gpu == nil ||
					gpu.RestoreGPU(ctx, pt.WorkUnitID, pt.ExecutionSpec, pt.GPUDeviceID, pt.GPUGrantMB) != nil {
					d.logger.Warn("cannot reclaim native GPU for suspended task", "work_unit_id", pt.WorkUnitID)
					gpu = nil
					rehold()
					handle.Close()
					d.slotManager.ReturnSlotID(slotID)
					continue
				}
			}
			// The worker is verified, so its start token describes it. A
			// record that lacked one gains it from here on.
			if pt.PIDStart == "" {
				pt.PIDStart = handle.start
			}
			if err := handle.Resume(); err != nil {
				handle.Close()
				d.slotManager.ReturnSlotID(slotID)
				if gpu != nil {
					d.logger.Warn("failed to resume GPU worker; keeping its GPU until it is confirmed stopped",
						"pid", pt.PID, "error", err)
					rehold()
					continue
				}
				d.logger.Warn("failed to resume orphan process, will re-execute",
					"pid", pt.PID, "error", err)
				// Fall through to normal re-execution below.
			} else {
				// Re-attach to process group so it's tracked.
				if d.processGroup != nil {
					_ = d.processGroup.Add(pt.PID)
				}

				// Wire up a slot to monitor this resumed process.
				rt := d.runtimeRegistry.GetRuntime(rtName)

				wu := &runtime.WorkUnit{
					ID:                        pt.WorkUnitID,
					LeafID:                    pt.LeafID,
					Runtime:                   rtName,
					CodeArtifactURL:           pt.CodeArtifactURL,
					ParametersJSON:            pt.ParametersJSON,
					DeadlineSeconds:           pt.DeadlineSeconds,
					EnvVars:                   pt.EnvVars,
					ExecutionSpec:             pt.ExecutionSpec,
					RscFpopsEst:               pt.RscFpopsEst,
					CheckpointSequence:        pt.CheckpointSequence,
					CheckpointIntervalSeconds: pt.CheckpointIntervalSecs,
					// Re-stamp the dispatching head from the re-attached connection so
					// the artifact netguard opt-in keeps its per-head scope on resume
					// (PB-31; same config-derived name the fetcher stamps).
					SourceHead: conn.Name,
				}

				prep := &runtime.PrepareResult{
					WorkDir:           pt.WorkDir,
					BinaryPath:        pt.BinaryPath,
					InputPath:         pt.InputPath,
					VizBundlePath:     pt.VizBundlePath,
					OrphanPID:         pt.PID, // Tell the slot to poll instead of executing
					OriginalStartedAt: pt.StartedAt,
					ElapsedAccrued:    time.Duration(pt.ElapsedAccruedSeconds) * time.Second,
					PausedAccrued:     time.Duration(pt.PausedAccruedSeconds) * time.Second,
				}

				item := &PreFetchItem{
					WU:        wu,
					Prep:      prep,
					Runtime:   rt,
					Conn:      conn,
					WUResp:    &lettucev1.WorkUnitAssignment{}, // heartbeat interval removed
					FetchedAt: time.Now(),
					Worker:    &savedWorker{Task: pt, SavedAt: state.SavedAt, Process: handle},
				}

				// Booked at the grant it is still held to.
				wu.CPUGrant = d.adoptedCPUGrant(wu, pt.CPUGrantCores)

				// The slot takes the process handle with the unit, so
				// suspend/resume works and every snapshot names its PID.
				if startErr := d.slotManager.StartSlot(ctx, slotID, item, d); startErr != nil {
					d.logger.Warn("failed to start slot for resumed orphan",
						"pid", pt.PID, "error", startErr)
					handle.Close()
					d.slotManager.ReturnSlotID(slotID)
					if gpu != nil {
						rehold()
					}
					continue
				}
				delete(waiting, pt.WorkUnitID)
				d.recovered(pt.WorkUnitID)

				resumed++
				d.logger.Info("resumed orphan process by PID",
					"pid", pt.PID, "work_unit_id", pt.WorkUnitID)
				continue
			}
		}

		// A native GPU worker that was not handed to a slot above runs again
		// only once its exit is confirmed; otherwise it is retired below.
		if _, held := waiting[pt.WorkUnitID]; held && rtName == runtime.RuntimeNative {
			if identifySavedWorker(pt, state.SavedAt) != workerGone {
				continue
			}
			releaseHeld(pt.WorkUnitID)
			pt.PID, pt.PIDStart = 0, ""
		}

		// Verify work directory still exists on disk.
		if _, statErr := os.Stat(pt.WorkDir); statErr != nil {
			d.logger.Warn("work directory missing, skipping persisted task",
				"work_unit_id", pt.WorkUnitID, "work_dir", pt.WorkDir)
			continue
		}

		rt := d.runtimeRegistry.GetRuntime(rtName)
		if pt.GPUEngine != nil && !pt.GPUContainerStopped {
			cr, _ := rt.(*runtime.ContainerRuntime)
			if cr == nil || cr.EngineID() != *pt.GPUEngine {
				delete(waiting, pt.WorkUnitID)
				d.retireSavedGPU(ctx, pt, state.SavedAt, conn)
				continue
			}
		}
		if rt == nil {
			d.logger.Warn("runtime not available, skipping persisted task",
				"work_unit_id", pt.WorkUnitID, "runtime", rtName)
			os.RemoveAll(pt.WorkDir)
			continue
		}

		// Reconstruct the work unit. InputData is nil — the input file is
		// already on disk in the work directory.
		wu := &runtime.WorkUnit{
			ID:                        pt.WorkUnitID,
			LeafID:                    pt.LeafID,
			Runtime:                   rtName,
			CodeArtifactURL:           pt.CodeArtifactURL,
			ParametersJSON:            pt.ParametersJSON,
			DeadlineSeconds:           pt.DeadlineSeconds,
			EnvVars:                   pt.EnvVars,
			ExecutionSpec:             pt.ExecutionSpec,
			RscFpopsEst:               pt.RscFpopsEst,
			CheckpointSequence:        pt.CheckpointSequence,
			CheckpointIntervalSeconds: pt.CheckpointIntervalSecs,
			// Re-stamp the dispatching head from the re-attached connection so the
			// artifact netguard opt-in keeps its per-head scope on resume (PB-31).
			SourceHead: conn.Name,
			// Don't set HasCheckpoint: the work dir was preserved on shutdown, so the
			// leaf's checkpoint state is still local in {workDir}/checkpoint and the
			// re-executed binary picks it up via LETTUCE_CHECKPOINT_DIR — no download
			// from the head is needed (that path is for cross-volunteer reassignment).
		}

		prep := &runtime.PrepareResult{
			WorkDir:           pt.WorkDir,
			BinaryPath:        pt.BinaryPath,
			InputPath:         pt.InputPath,
			VizBundlePath:     pt.VizBundlePath,
			OriginalStartedAt: pt.StartedAt,
			ElapsedAccrued:    time.Duration(pt.ElapsedAccruedSeconds) * time.Second,
			PausedAccrued:     time.Duration(pt.PausedAccruedSeconds) * time.Second,
		}

		// Get a slot.
		slotID := d.slotManager.AvailableSlotID()
		if slotID < 0 {
			d.logger.Warn("no slots available, cannot resume remaining tasks",
				"resumed_so_far", resumed)
			break
		}

		// A container unit whose previous session recorded its container —
		// paused at quit, or left running by a crash: unpause and adopt it
		// instead of running the unit again beside its frozen twin, the
		// container analogue of the PID resume above (TB-74). A container that
		// is gone or not resumable falls through to re-execution, whose Execute
		// removes the leftover before creating a new one.
		var adoptedBy *runtime.ContainerRuntime
		if !pt.GPUContainerStopped && (pt.ContainerID != "" || pt.GPUEngine != nil) {
			if cr, ok := rt.(*runtime.ContainerRuntime); ok && cr != nil {
				if _, held := waiting[pt.WorkUnitID]; held {
					// StartSlot reserves synchronously. No other slot can
					// request a card during this handoff to the runtime.
					delete(waiting, pt.WorkUnitID)
					d.gpuReservations.ReleaseAfterRecovery(pt.WorkUnitID)
				}
				adopted, err := cr.RestoreContainer(ctx, wu, pt.ContainerID)
				if err != nil {
					d.logger.Warn("cannot confirm old container stopped, skipping restart", "work_unit_id", wu.ID, "error", err)
					if wu.ExecutionSpec.GPURequired {
						d.keepFailedGPUAdoption(pt, state.SavedAt, cr)
					}
					d.slotManager.ReturnSlotID(slotID)
					continue
				}
				if adopted {
					prep.OrphanContainerID = pt.ContainerID
					adoptedBy = cr
				}
			}
		}

		// Build a synthetic PreFetchItem for StartSlot.
		item := &PreFetchItem{
			WU:        wu,
			Prep:      prep,
			Runtime:   rt,
			Conn:      conn,
			WUResp:    &lettucev1.WorkUnitAssignment{}, // heartbeat interval removed
			FetchedAt: time.Now(),
		}

		// The cores it runs on: an adopted container is still held to
		// the grant it started with; a unit run again from the start is given
		// a new one, beside what has resumed so far.
		if adoptedBy != nil {
			wu.CPUGrant = d.adoptedCPUGrant(wu, pt.CPUGrantCores)
		} else {
			wu.CPUGrant = d.grantCPU(wu, d.waitingUnits())
		}

		// A replacement GPU worker may choose a new card or engine. StartSlot
		// records it, beside every saved task not yet visited, before launch.
		if startErr := d.slotManager.StartSlot(ctx, slotID, item, d); startErr != nil {
			d.logger.Warn("failed to resume persisted task",
				"work_unit_id", pt.WorkUnitID, "error", startErr)
			d.slotManager.ReturnSlotID(slotID)
			if adoptedBy != nil {
				// Unpaused above and now supervised by nothing.
				if !adoptedBy.DiscardResumedUnit(ctx, pt.WorkUnitID) && pt.ExecutionSpec.GPURequired {
					d.keepFailedGPUAdoption(pt, state.SavedAt, adoptedBy)
				}
			}
			continue
		}
		if adoptedBy != nil {
			// The slot pauses and unpauses the adopted container through this
			// handle from now on, and persists its id again at the next quit.
			d.slotManager.SetProcessHandle(slotID, NewContainerProcessHandle(adoptedBy.Client(), pt.ContainerID))
		}
		d.recovered(pt.WorkUnitID)

		resumed++
		d.logger.Info("resumed persisted task",
			"work_unit_id", pt.WorkUnitID,
			"leaf_id", pt.LeafID,
			"work_dir", pt.WorkDir,
			"checkpoint_seq", pt.CheckpointSequence,
			"adopted_container", prep.OrphanContainerID,
		)
	}

	// Every GPU worker passed by above, whatever the reason, keeps its card
	// as a pending cleanup until its exit or removal is confirmed.
	for _, pt := range waiting {
		d.retireSavedGPU(ctx, pt, state.SavedAt, serverByAddr[pt.ServerGRPCAddress])
	}
	d.endRecovery()
	// An adopted worker is already running while its slot waits for
	// StartWork. Keep the live snapshot across another crash. The normal
	// writer clears the file when no slots or pending cleanups remain.
	d.persistActiveTasks()

	if resumed > 0 {
		d.logger.Info("task resumption complete", "resumed", resumed, "total", len(state.Tasks))
	}
}

// resumePrefetchBuffer re-enqueues the prefetch-buffer units persisted from a previous
// session (a non-graceful exit) so the volunteer reports them as held on its first
// request and the head keeps their reservations. Unlike resumePersistedTasks these are
// buffered, NOT started: they are pushed back into the prefetch queue and run normally
// when a slot frees. A unit whose work directory, server, or runtime is gone is dropped
// (the head reclaims it via the buffer reconcile or its deadline).
func (d *Daemon) resumePrefetchBuffer(ctx context.Context) {
	defer func() { d.recoveredGPUUnits = nil }()
	state, err := LoadBufferState(d.cfg.DataDir)
	if err != nil {
		d.logger.Warn("failed to load persisted prefetch buffer", "error", err)
		ClearBufferState(d.cfg.DataDir)
		return
	}
	if state == nil || len(state.Tasks) == 0 {
		return
	}

	d.logger.Info("found persisted prefetch buffer from previous session",
		"count", len(state.Tasks), "saved_at", state.SavedAt)

	serverByAddr := make(map[string]*ServerConnection)
	if mc := d.multiClient; mc != nil {
		for _, srv := range mc.Servers() {
			serverByAddr[srv.Config.GRPCAddress] = srv
		}
	}

	restored := 0
	for _, pt := range state.Tasks {
		if d.recoveredGPUUnits[pt.WorkUnitID] {
			continue
		}
		if pt.missingGPUFields || pt.RetireGPU != nil {
			// Return the unstarted reservation even if preparation files have
			// already gone. Startup work-dir GC will spare any live workers.
			d.abandonItem(&PreFetchItem{Conn: serverByAddr[pt.ServerGRPCAddress], WU: &runtime.WorkUnit{ID: pt.WorkUnitID}}, missingGPURequirements)
			if d.recoveredGPUUnits == nil {
				d.recoveredGPUUnits = make(map[string]bool)
			}
			d.recoveredGPUUnits[pt.WorkUnitID] = true
			continue
		}
		// The buffered unit was already prepared; its work dir must survive for us to
		// run it without re-fetching. If it is gone, drop the item.
		if _, statErr := os.Stat(pt.WorkDir); statErr != nil {
			d.logger.Warn("work directory missing, dropping buffered task",
				"work_unit_id", pt.WorkUnitID, "work_dir", pt.WorkDir)
			continue
		}
		conn := serverByAddr[pt.ServerGRPCAddress]
		if conn == nil {
			d.logger.Warn("server no longer configured, dropping buffered task",
				"work_unit_id", pt.WorkUnitID, "server", pt.ServerGRPCAddress)
			os.RemoveAll(pt.WorkDir)
			continue
		}
		rtName := persistedRuntime(pt.RuntimeName)
		if !conn.Config.TrustsRuntime(rtName) {
			d.logger.Warn("dropping buffered task without current head trust", "work_unit_id", pt.WorkUnitID, "runtime", rtName)
			continue
		}
		rt := d.runtimeRegistry.GetRuntime(rtName)
		if rt == nil {
			d.logger.Warn("runtime not available, dropping buffered task",
				"work_unit_id", pt.WorkUnitID, "runtime", rtName)
			os.RemoveAll(pt.WorkDir)
			continue
		}

		wu := &runtime.WorkUnit{
			ID:                        pt.WorkUnitID,
			LeafID:                    pt.LeafID,
			Runtime:                   rtName,
			CodeArtifactURL:           pt.CodeArtifactURL,
			ParametersJSON:            pt.ParametersJSON,
			DeadlineSeconds:           pt.DeadlineSeconds,
			EnvVars:                   pt.EnvVars,
			ExecutionSpec:             pt.ExecutionSpec,
			RscFpopsEst:               pt.RscFpopsEst,
			CheckpointIntervalSeconds: pt.CheckpointIntervalSecs,
			ReservedUntilUnix:         pt.ReservedUntilUnix,
			// Re-stamp the dispatching head from the re-attached connection so the
			// artifact netguard opt-in keeps its per-head scope on resume (PB-31).
			SourceHead: conn.Name,
		}
		prep := &runtime.PrepareResult{
			WorkDir:       pt.WorkDir,
			BinaryPath:    pt.BinaryPath,
			InputPath:     pt.InputPath,
			VizBundlePath: pt.VizBundlePath,
		}
		fetchedAt := pt.FetchedAt
		if fetchedAt.IsZero() {
			fetchedAt = time.Now()
		}
		item := &PreFetchItem{
			WU:        wu,
			Prep:      prep,
			Runtime:   rt,
			Conn:      conn,
			WUResp:    &lettucev1.WorkUnitAssignment{},
			FetchedAt: fetchedAt,
		}
		if pushErr := d.prefetchQueue.Push(item); pushErr != nil {
			d.logger.Warn("prefetch buffer full while restoring; dropping task",
				"work_unit_id", pt.WorkUnitID, "error", pushErr)
			os.RemoveAll(pt.WorkDir)
			continue
		}
		restored++
		d.logger.Info("restored buffered task",
			"work_unit_id", pt.WorkUnitID, "leaf_id", pt.LeafID, "work_dir", pt.WorkDir)
	}

	// Consume the file now that it has been processed.
	ClearBufferState(d.cfg.DataDir)
	if restored > 0 {
		d.logger.Info("prefetch buffer restoration complete", "restored", restored, "total", len(state.Tasks))
	}
}

// workDirTrees are the per-runtime work-dir trees under the data dir, each holding one
// `<work-unit-uuid>` subdir per prepared unit: native (work/), container (container-work/),
// wasm (wasm-work/). See runtime/{native,container,wasm}.go.
var workDirTrees = []string{"work", "container-work", "wasm-work"}

// gcOrphanedWorkDirs reaps per-unit work directories left behind by an unclean exit and
// never reclaimed by the resume loops (TODO #58): a SIGKILL / crash / power loss (cleanup
// defers don't run), the tray-quit fast-exit path (SuspendAndQuit -> os.Exit, which skips
// defers by design), a crash between Prepare creating the dir and the unit being persisted,
// or more persisted tasks than slots on resume. Nothing else ever scans these trees, so such
// dirs leak forever on the same volume shouldFetch measures and can silently trip the disk
// gate.
//
// It MUST run AFTER resumePersistedTasks + resumePrefetchBuffer: at that point the ONLY
// owned dirs are those of the active slots (resumed running tasks) and the prefetch queue
// (restored buffered units), so any other `<uuid>` dir is an orphan. Running it before the
// resumers would delete a dir that is about to be re-attached. Best-effort: read/remove
// failures are logged, never fatal.
// ownedWorkUnitIDs returns the set of work-unit IDs the volunteer currently owns
// — every active execution slot plus every buffered (un-run) prefetch unit. It
// is the spare-set for the startup stranded-container reaper, mirroring the
// owned-dir set gcOrphanedWorkDirs builds, so a just-resumed unit's freshly
// created container is never mistaken for a crash leftover and removed.
func (d *Daemon) ownedWorkUnitIDs() map[string]bool {
	owned := make(map[string]bool)
	for _, pt := range d.pendingGPURetirements() {
		owned[pt.WorkUnitID] = true
	}
	for _, wu := range d.slotManager.ActiveWorkUnits() {
		if wu != nil && wu.ID != "" {
			owned[wu.ID] = true
		}
	}
	for _, it := range d.prefetchQueue.Items() {
		if it != nil && it.WU != nil && it.WU.ID != "" {
			owned[it.WU.ID] = true
		}
	}
	return owned
}

func (d *Daemon) gcOrphanedWorkDirs() {
	owned := make(map[string]struct{})
	for _, pt := range d.pendingGPURetirements() {
		owned[filepath.Clean(pt.WorkDir)] = struct{}{}
	}
	for _, dir := range d.slotManager.ActiveWorkDirs() {
		if dir != "" {
			owned[filepath.Clean(dir)] = struct{}{}
		}
	}
	for _, it := range d.prefetchQueue.Items() {
		if it != nil && it.Prep != nil && it.Prep.WorkDir != "" {
			owned[filepath.Clean(it.Prep.WorkDir)] = struct{}{}
		}
	}
	reapOrphanWorkDirs(d.cfg.DataDir, owned, d.logger)
}

// reapOrphanWorkDirs is the IO core of the startup work-dir GC (#58): it removes every
// `<uuid>`-named child of the work-dir trees under dataDir that is not in owned. Returns the
// number of dirs removed. A child whose name is not a valid UUID is left untouched (a
// conservative guard so the sweep can never delete anything other than a per-unit work dir),
// as is a missing tree. Split out so it can be tested against a real temp dir with no slot
// manager.
func reapOrphanWorkDirs(dataDir string, owned map[string]struct{}, logger *slog.Logger) int {
	removed := 0
	for _, tree := range workDirTrees {
		treePath := filepath.Join(dataDir, tree)
		entries, err := os.ReadDir(treePath)
		if err != nil {
			if !os.IsNotExist(err) {
				logger.Warn("work-dir GC: failed to read tree", "tree", treePath, "error", err)
			}
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			// Only ever touch `<uuid>` dirs — the exact shape the runtimes create. Anything
			// else (a stray file-as-dir, an operator's manual dir) is left alone.
			if _, perr := uuid.Parse(e.Name()); perr != nil {
				continue
			}
			dirPath := filepath.Clean(filepath.Join(treePath, e.Name()))
			if _, ok := owned[dirPath]; ok {
				continue
			}
			if err := os.RemoveAll(dirPath); err != nil {
				logger.Warn("work-dir GC: failed to remove orphan work dir", "dir", dirPath, "error", err)
				continue
			}
			removed++
			logger.Debug("work-dir GC: removed orphan work dir", "dir", dirPath)
		}
	}
	if removed > 0 {
		logger.Info("work-dir GC: removed orphaned work directories", "removed", removed)
	}
	return removed
}
