package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	stdruntime "runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/client"
	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/daemon"
	"github.com/lettuce-compute/volunteer-cli/internal/identity"
	"github.com/lettuce-compute/volunteer-cli/internal/management"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"github.com/spf13/cobra"
)

func newStartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the volunteer daemon",
		RunE:  runStart,
	}
}

func runStart(cmd *cobra.Command, args []string) error {
	// Check if daemon is already running.
	pid, err := daemon.ReadPID(cfg.DataDir)
	if err == nil && daemon.IsProcessRunning(pid) {
		return fmt.Errorf("daemon is already running (PID: %d). Use 'lettuce-volunteer stop' to stop it", pid)
	}

	// Refuse a schedule the daemon could never act on, rather than starting and
	// waiting forever. An unparseable cron expression used to reach the scheduler,
	// fail to parse on every 10-second poll, log a warn nobody reads, and leave the
	// volunteer contributing nothing while looking configured (TB-3). Only a
	// provably dead schedule is refused (NeverRuns, not the stricter Validate), so
	// nothing that runs today is newly blocked.
	if err := cfg.Scheduling.NeverRuns(); err != nil {
		return fmt.Errorf("this schedule can never become active, so the daemon would never do any work: %w\n"+
			"Set a daily window:  lettuce-volunteer schedule set --from 20:00 --to 06:00\n"+
			"Or run always:       lettuce-volunteer schedule clear", err)
	}

	// Enforce the 0o700 data dir the sandbox containment model assumes (PB-30):
	// the world-writable container bind dirs below are shielded from other local
	// users ONLY by this mode, and MkdirAll never tightens a pre-existing looser
	// dir (e.g. --data-dir pointed at an existing 0755 directory). Refusing to
	// start is correct when it cannot be enforced. Done before anything touches
	// the data dir; the WARN lands after the logger exists.
	dataDirTightened, err := daemon.EnsureDataDirPrivate(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("securing data directory: %w", err)
	}

	// Load identity keypair.
	pub, priv, err := identity.LoadKeyPair(cfg.KeyFilePath(), cfg.PubKeyFilePath())
	if err != nil {
		// If the key files are present but won't load (the data-dir-relocation
		// failure mode — TODO #25: copied to another user without fixing ownership,
		// or a partial copy), surface an actionable ownership/re-copy remedy. The
		// generic "run init" advice is harmful here: it would mint a NEW identity
		// and abandon this account's accrued credit.
		if identity.KeyPairExists(cfg.KeyFilePath(), cfg.PubKeyFilePath()) {
			return fmt.Errorf("loading identity: %w\n%s", err, identity.LoadFailureRemedy(err, cfg.KeyFilePath(), cfg.PubKeyFilePath()))
		}
		return fmt.Errorf("loading identity: %w (run 'lettuce-volunteer init' first)", err)
	}

	// Per-head host-id store (BG-25). Host identity is HEAD-ISSUED: each head mints a
	// per-machine id at registration and the client persists it keyed by that head's
	// gRPC address (empty on first contact => the head mints one). The keypair is the
	// account (same key everywhere); the head-issued id distinguishes this machine under
	// it so the head meters work per machine while credit pools per account.
	hostIDStore := identity.NewHostIDStore(cfg.HostIDsPath())

	// Verify at least one server is configured.
	if len(cfg.Servers) == 0 {
		return fmt.Errorf("no servers configured. Run `lettuce-volunteer attach --server <host>` first")
	}

	// File-backed logger for the whole daemon lifetime: JSON to both stderr and
	// a size-rotated file under <DataDir>/logs/. Deferred first so it closes the
	// log file last, after all other shutdown logging has flushed.
	logger, closeLogger := newLogger(cfg)
	defer closeLogger()

	// Run-start banner: the first line in every daemon log, so a pasted log is
	// self-identifying. version is the single most diagnostic field given the
	// head<->volunteer protocol-version coupling (an out-of-date build is
	// rejected fleet-wide with "volunteer too old for this head"); os/arch is
	// load-bearing for the Hackintosh/OCLP population whose runtime quirks track
	// the patched platform they report.
	logger.Info("volunteer starting",
		"version", version,
		"os", stdruntime.GOOS,
		"arch", stdruntime.GOARCH,
		"data_dir", cfg.DataDir,
		"log_level", cfg.EffectiveLogLevel(),
	)

	logger.Info("logging to file", "path", cfg.LogFilePath(), "enabled", cfg.LogToFile)

	if dataDirTightened {
		logger.Warn("data directory had group/other access; tightened to 0700 — the sandbox dirs beneath it rely on this mode to keep other local users out (PB-30)",
			"data_dir", cfg.DataDir)
	}

	// Record which identity + config this daemon is running under: a SHORT public-key
	// fingerprint (first 8 hex chars of the Ed25519 PUBLIC key — never the private
	// key), the config path, and the data dir. Makes "which volunteer is this log
	// from" answerable from the log alone.
	pubFP := "unknown"
	if len(pub) >= 4 {
		pubFP = fmt.Sprintf("%x", pub[:4])
	}
	logger.Info("identity loaded",
		"pubkey_fp", pubFP,
		"config_path", cfgPath,
		"data_dir", cfg.DataDir,
	)

	// A head entry an older build stored as a URL (desktop-v2.0.0, `init
	// --server https://…` before v0.12.0) was rewritten to a dialable target
	// when the config loaded (TB-62). Say so once per start, so the log
	// explains why the address dialled differs from the file's until the
	// next config write persists the repair.
	for _, repair := range cfg.ServerAddressRepairs() {
		logger.Info("repaired stored head address", "repair", repair)
	}

	// Artifact netguard opt-in (loud, off by default): if the operator listed heads
	// in LETTUCE_VOLUNTEER_ALLOW_PRIVATE_ARTIFACTS, say so at startup — once per
	// head, plus a loud flag for entries that match no configured head (a typo
	// would otherwise silently keep the guard on and the volunteer idle-looping on
	// prepare failures, which is exactly the failure mode the knob exists to fix).
	if optedIn := runtime.PrivateArtifactHeads(); len(optedIn) > 0 {
		configured := make(map[string]bool)
		for _, srv := range cfg.Servers {
			configured[strings.ToLower(srv.DisplayName())] = true
		}
		for _, h := range optedIn {
			if configured[strings.ToLower(h)] {
				logger.Warn("SECURITY: "+runtime.AllowPrivateArtifactsEnv+" is set — artifact downloads for this head may reach private/loopback addresses",
					"head", h)
			} else {
				logger.Warn(runtime.AllowPrivateArtifactsEnv+" names a head that is not configured; entry has no effect",
					"head", h)
			}
		}
	}

	// Build the runtime registry up front — before registering with any head — so
	// we advertise the runtimes this box can ACTUALLY run, not whatever config
	// lists. A machine that lists CONTAINER but has no working Docker/Podman then
	// never gets container work it can only abandon (which would churn units to
	// FAILED on the head). native/wasm are always registered; container only when
	// a backend is detected and initializes.
	registry, containerFactory := buildRuntimeRegistry(cfg, logger)
	machineRuntimes := advertisedRuntimes(registry)
	logger.Info("runtimes available on this machine", "runtimes", machineRuntimes)

	// Undo a daemon-started Podman machine on exit. Registered here (right after
	// setup, before the connect loop) so it also fires on the early "could not
	// connect to any server" return below — otherwise a failed startup would leak
	// the VM it started. The ownership check lives inside the helper and is
	// evaluated AT SHUTDOWN, so a machine that was already running when the
	// daemon came up — a host-wide singleton every other container on the box
	// depends on — is left exactly as it was found (PB-27). The manager is read
	// at shutdown too, not captured now: the daemon keeps probing for an engine
	// while it has none (TB-59), and a later probe may be the one that finds
	// Podman and starts its machine.
	defer func() { stopMachineIfDaemonStarted(containerFactory.MachineManager(), logger) }()

	// Connect to all configured servers — one gRPC connection per head address.
	// One entry per head is guaranteed by config.Load's entry migration (PB-16):
	// legacy duplicate entries — the old attach flow appended one per leaf pin —
	// are merged at load, with the pins preserved on the surviving entry, so the
	// startup-time duplicate collapse that used to silently DISCARD leaf pins is
	// gone.
	var connections []*daemon.ServerConnection
	var stateServers []daemon.ServerState

	// Detect hardware exactly once per start. Detection launches vendor tools
	// and reads platform registries; registration used to run it again for
	// every head and the daemon a further time, so a single start probed the
	// machine at least twice — and on Windows each probe could raise its own
	// UAC prompt. The one result is advertised to every head and handed to the
	// daemon.
	hardware, detectedGPUs := client.DetectHardwareWithGPUs(cfg)
	hardware.Gpus = daemon.ConfigureGPUs(registry, cfg, detectedGPUs)

	// On macOS/Windows the container engine runs inside a VM whose memory is
	// the real ceiling for container work; when it is smaller than the memory
	// limit, heads are told the smaller figure so they only send leafs the VM
	// can hold (TB-63). The daemon logs the WARN and raises the notice once it
	// runs; this is the one place the advertisement registration sends is built.
	if containerFactory.ClampAdvertisedMemory(hardware) {
		budget, engineMB := containerFactory.ContainerMemory()
		logger.Info("advertising the container memory budget instead of the memory limit: the container engine's VM is smaller",
			"advertised_max_memory_mb", budget, "engine_vm_memory_mb", engineMB, "max_memory_mb", cfg.ResourceLimits.MaxMemoryMB)
	}
	// The VM's vCPU count bounds the CPU budget the same way (TB-75).
	if containerFactory.ClampAdvertisedCPU(hardware) {
		budget, engineCPUs := containerFactory.ContainerCPUs()
		logger.Info("advertising the VM's CPU count instead of the CPU limit: the container engine's VM has fewer CPUs",
			"advertised_max_cpu_cores", budget, "engine_vm_cpus", engineCPUs, "max_cpu_cores", cfg.ResourceLimits.MaxCPUCores)
	}

	// Volunteer-facing notices and per-head version/update state are created
	// here, before the daemon exists, because registration below is one of the
	// two places a head can reject this build as too old — and a head that does
	// so never becomes a connection the daemon could report on. Both are handed
	// to the daemon so the management API serves what start-up observed.
	notices := daemon.NewNoticeLog()
	headStatus := daemon.NewHeadStatusTracker()

	for _, srv := range cfg.Servers {
		name := srv.Name
		if name == "" {
			name = srv.GRPCAddress
		}

		grpcClient, err := client.ConnectWithRetry(cmd.Context(), client.ClientConfig{
			ServerURL:     srv.GRPCAddress,
			Insecure:      srv.Insecure,
			TLSCertFile:   srv.CACertPath,
			TLSClientCert: srv.CertPath,
			TLSClientKey:  srv.KeyPath,
			Identity:      &client.Identity{PublicKey: pub, PrivateKey: priv},
		}, client.RetryConfig{
			MaxRetries: 3,
		}, logger)
		if err != nil {
			// Log warning but continue — don't fail if one server is down.
			logger.Warn("failed to connect to server, skipping",
				"server", name, "address", srv.GRPCAddress, "error", err)
			stateServers = append(stateServers, daemon.ServerState{
				Name:        name,
				GRPCAddress: srv.GRPCAddress,
				Connected:   false,
			})
			continue
		}

		// Read the head's build version over the unauthenticated GetServerStatus RPC.
		// It is stamped on the registration log below and drives the version-mismatch
		// warning: head and volunteers are protocol-version coupled (an out-of-date
		// build is rejected fleet-wide with "volunteer too old for this head"), so a
		// mismatch is the single most useful thing to spot at startup. A status error
		// must never block startup — fall back to an unknown head version.
		var headVersion string
		if statusResp, statusErr := grpcClient.GetServerStatus(cmd.Context()); statusErr != nil {
			logger.Debug("could not read head version (GetServerStatus failed)",
				"server", name, "error", statusErr)
		} else {
			headVersion = statusResp.Version
		}
		headStatus.SetVersion(srv.GRPCAddress, headVersion)

		// Advertise per-head: only the runtimes this machine can run AND this head is
		// trusted to run (WASM always; CONTAINER/NATIVE per the attach-time trust choice).
		advertised := advertisedForServer(registry, srv)
		logger.Info("advertising runtimes to head", "server", name, "advertised", advertised)
		volID, isNew, issuedHostID, err := client.Register(cmd.Context(), grpcClient, pub, hostIDStore, srv.GRPCAddress, cfg, cfgPath, version, hardware, advertised...)
		if err != nil {
			if client.IsVolunteerTooOldError(err) {
				logger.Warn("this volunteer build is too old for the head; run 'lettuce-volunteer update'",
					"server", name, "error", err)
				headStatus.MarkUpdateRequired(srv.GRPCAddress)
				notices.Notify(daemon.NoticeWarn, "update_required",
					fmt.Sprintf("Head %q rejected this volunteer build as too old at registration; it will not serve work until the volunteer is updated. Run 'lettuce-volunteer update'. (%v)", name, err),
					name, "")
			}
			logger.Warn("failed to register with server, skipping",
				"server", name, "error", err)
			grpcClient.Close()
			stateServers = append(stateServers, daemon.ServerState{
				Name:        name,
				GRPCAddress: srv.GRPCAddress,
				Connected:   false,
			})
			continue
		}

		connections = append(connections, &daemon.ServerConnection{
			Config:      srv,
			Client:      grpcClient,
			VolunteerID: volID,
			// Per-head, head-issued host id (BG-25): exactly what THIS head returned
			// (empty => host-less this session, retry the mint on a later register).
			HostID:    issuedHostID,
			Name:      name,
			Available: true,
		})

		stateServers = append(stateServers, daemon.ServerState{
			Name:        name,
			GRPCAddress: srv.GRPCAddress,
			VolunteerID: volID,
			Connected:   true,
		})

		if isNew {
			logger.Info("registered as new volunteer", "server", name, "volunteer_id", volID, "head_version", headVersion)
		} else {
			logger.Info("re-registered with server", "server", name, "volunteer_id", volID, "head_version", headVersion)
		}

		// Version-skew note (TB-36): a newer volunteer against an older head is the
		// project's NORMAL state after every client-only release, so a mere
		// version-string difference is worth an Info line, never a WARN — the old WARN
		// asserted "must run matching builds", a requirement that does not exist and
		// that fired on every volunteer at every boot for as long as a client-only
		// release was current. The REAL compatibility gate is the head actively
		// rejecting a too-old client, which has its own loud, actionable WARN on the
		// work path ("run 'lettuce-volunteer update'"). "dev" builds are local and
		// never coupled, so they are excluded. Compare NORMALIZED versions: the
		// volunteer release stamps a bare "0.5.2" (release.yml strips the leading v)
		// while the head, built from `git describe --tags`, stamps "v0.5.2".
		logVersionSkew(logger, name, headVersion, version)
	}

	if len(connections) == 0 {
		return fmt.Errorf("could not connect to any configured server")
	}

	// Print startup summary.
	fmt.Printf("Volunteer daemon started. Connected to %d server(s):\n", len(connections))
	for _, conn := range connections {
		fmt.Printf("  - %s (volunteer ID: %s)\n", conn.Name, conn.VolunteerID)
	}
	if cfg.LogToFile {
		fmt.Printf("Logs: %s (rotating; also on stderr)\n", cfg.LogFilePath())
	}

	// Persist daemon state so the status command can read it.
	if err := daemon.WriteDaemonState(cfg.DataDir, &daemon.DaemonState{
		Servers: stateServers,
	}); err != nil {
		logger.Warn("failed to write daemon state", "error", err)
	}

	// Close all gRPC connections and remove state on exit.
	defer func() {
		for _, conn := range connections {
			conn.Client.Close()
		}
		daemon.RemoveDaemonState(cfg.DataDir)
	}()

	// Create daemon with runtime registry.
	d := daemon.NewDaemon(daemon.DaemonConfig{
		Config:           cfg,
		PubKey:           pub,
		PrivKey:          priv,
		HostIDStore:      hostIDStore,
		Servers:          connections,
		RuntimeRegistry:  registry,
		ContainerFactory: containerFactory,
		Logger:           logger,
		Hardware:         hardware,
		DetectedGPUs:     detectedGPUs,
		ClientVersion:    version,
		Notices:          notices,
		HeadStatus:       headStatus,
	})

	// Start management API server.
	mgmtServer := management.NewServer(cfg.DataDir, logger)
	bridge := management.NewDaemonBridge(d, cfgPath)
	if err := mgmtServer.Start(bridge); err != nil {
		logger.Warn("failed to start management API", "error", err)
	} else {
		fmt.Printf("Management API listening on http://127.0.0.1:%d\n", mgmtServer.Port())
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()
			mgmtServer.Shutdown(shutdownCtx)
		}()
	}

	// Set up signal handling.
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	// Graceful stop channel for `lettuce-volunteer stop`: on Windows a per-PID
	// named event (no cross-process SIGTERM exists there); a nil no-op channel on
	// Unix, where stop delivers SIGTERM through sigCh above.
	stopCh, stopErr := daemon.ListenForStopRequests()
	if stopErr != nil {
		logger.Warn("graceful stop listener unavailable; 'lettuce-volunteer stop' cannot reach this daemon (stop --force still works)",
			"error", stopErr)
	}

	go func() {
		select {
		case sig := <-sigCh:
			logger.Info("received signal, shutting down gracefully", "signal", sig)
			fmt.Fprintf(os.Stderr, "\nReceived %s. Finishing current work unit before exiting...\n", sig)
		case <-stopCh:
			logger.Info("received stop request, shutting down gracefully")
			fmt.Fprintf(os.Stderr, "\nReceived stop request. Finishing current work unit before exiting...\n")
		}
		cancel()
	}()

	// Run daemon loop — blocks until shutdown.
	return d.Run(ctx)
}

// stopMachineIfDaemonStarted stops the Podman machine at daemon shutdown ONLY
// when this daemon process actually started it (PB-27). The machine is a
// host-wide singleton: stopping one the operator (or another tool) was already
// running tears down every co-tenant container on the box, so a machine found
// running is always left running.
func stopMachineIfDaemonStarted(mm *runtime.PodmanMachineManager, logger *slog.Logger) {
	if mm == nil {
		return
	}
	if !mm.StartedByThisProcess() {
		if mm.NeedsMachine() {
			logger.Info("leaving podman machine running on daemon shutdown (this daemon did not start it)")
		}
		return
	}
	logger.Info("stopping podman machine on daemon shutdown (this daemon started it)")
	if err := mm.Stop(); err != nil {
		logger.Warn("failed to stop podman machine", "error", err)
	}
}

// buildRuntimeRegistry constructs the runtime registry. native and wasm are
// always registered; the container runtime is added only when CONTAINER is
// configured AND a working backend (Docker/Podman, setting up a Podman machine
// if needed) is detected and initializes. The detector that did (or failed to
// do) that is returned: the daemon keeps probing with it while no container
// runtime is registered (TB-59), and it owns the Podman machine manager so the
// caller can undo a daemon-started machine on shutdown (the manager itself
// tracks whether this process started it — see StartedByThisProcess).
func buildRuntimeRegistry(cfg *config.Config, logger *slog.Logger) (*daemon.RuntimeRegistry, *daemon.ContainerRuntimeFactory) {
	registry := daemon.NewRuntimeRegistry()

	// SECURITY (BG-12, per-head trust): build native ONLY when at least one attached head
	// is trusted to run it (ServerConfig.TrustedRuntimes contains NATIVE — chosen at
	// attach). Native runs an untrusted leaf binary directly on the host with no sandbox,
	// so a head must have been explicitly trusted for it. Building it here only makes it
	// POSSIBLE; advertisedForServer decides which heads hear NATIVE, and the fetcher's
	// per-head execute gate refuses a native unit from any head not trusted for it (even a
	// malicious one). A machine with no native-trusted head never constructs the runtime.
	if anyServerTrusts(cfg.Servers, "NATIVE") {
		nativeRuntime := runtime.NewNativeRuntime(cfg.DataDir, logger)
		registry.Register(nativeRuntime)
		logger.Info("native runtime registered (at least one attached head is trusted for NATIVE)")
	} else {
		logger.Info("native runtime NOT registered (no attached head is trusted for NATIVE; native leaves will be refused)")
	}

	// Always register WASM runtime (wazero is embedded, no external dependencies).
	wasmRuntime := runtime.NewWasmRuntime(cfg.DataDir, logger)
	wasmRuntime.SetMemoryCeilingMB(cfg.ResourceLimits.MaxMemoryMB) // BG-16 booked-memory clamp
	registry.Register(wasmRuntime)

	// Register container runtime if configured. The detector builds it exactly
	// as the daemon's later re-detection does (backend preference, Podman
	// machine bring-up, BG-16 clamps, BG-13 hardening, GPUs); the two log
	// lines below are the start-up tells the operator guides quote.
	containerFactory := daemon.NewContainerRuntimeFactory(cfg, logger)
	if anyServerTrusts(cfg.Servers, "CONTAINER") {
		cr, _, err := containerFactory.Build(true)
		switch {
		case cr != nil:
			registry.Register(cr)
		case err != nil:
			logger.Warn("container runtime unavailable", "error", err)
		default:
			logger.Warn("container runtime configured but no backend available")
		}
	}

	return registry, containerFactory
}

// advertisedRuntimes returns the UPPERCASE runtime enum names the volunteer can
// actually run, derived from what's actually registered (registry Name()s are
// lowercase: native/wasm/container). This is what we send the head at
// registration instead of cfg.AvailableRuntimes, so the advertised capabilities
// reflect reality and a backend-less box never gets container work.
func advertisedRuntimes(registry *daemon.RuntimeRegistry) []string {
	names := registry.AvailableRuntimes()
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, strings.ToUpper(n))
	}
	sort.Strings(out)
	return out
}

// anyServerTrusts reports whether any configured head is trusted to run the given runtime
// kind on this machine. Used to decide whether to CONSTRUCT a runtime at all — a machine
// with no head trusted for native never builds the native runtime, and container-backend
// setup is skipped unless a head is trusted for CONTAINER.
func anyServerTrusts(servers []config.ServerConfig, runtimeKind string) bool {
	for _, s := range servers {
		if s.TrustsRuntime(runtimeKind) {
			return true
		}
	}
	return false
}

// advertisedForServer returns the UPPERCASE runtimes to advertise to a specific head: the
// intersection of what this machine can actually run (the built registry) and what the
// volunteer trusts this head to run (srv.EffectiveTrustedRuntimes). A backend-less machine
// never advertises CONTAINER even to a head trusted for it; a head not trusted for NATIVE
// never hears NATIVE even on a native-capable machine.
func advertisedForServer(registry *daemon.RuntimeRegistry, srv config.ServerConfig) []string {
	capable := make(map[string]bool)
	for _, n := range registry.AvailableRuntimes() {
		capable[strings.ToUpper(n)] = true
	}
	var out []string
	for _, r := range srv.EffectiveTrustedRuntimes() {
		if capable[r] {
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

// parseSlogLevel maps a configured log level to its slog equivalent, folding
// case so a value that reached the config by hand ("DEBUG") means what it says.
// An unrecognized value still falls back to info — this renders a stored value
// and must not fail; flags are refused up front by normalizeLogLevel instead.
func parseSlogLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// normalizeVersion strips surrounding whitespace and a single leading "v" so the
// volunteer's release stamp ("0.5.2", v-less per release.yml) compares equal to the
// head's stamp ("v0.5.2" when built from `git describe --tags`). Used only for the
// version-skew note, not for display.
func normalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

// logVersionSkew emits the boot-time note for a head/volunteer release-version
// difference — at INFO, because a version skew is informational, not actionable
// (TB-36): volunteers cannot upgrade heads, most releases are client-only, and the
// head enforces real compatibility itself by rejecting a too-old client with its
// own WARN and an update hint. Nothing is logged for matching, empty, or "dev"
// versions.
func logVersionSkew(logger *slog.Logger, server, headVersion, volunteerVersion string) {
	if headVersion == "" || volunteerVersion == "" || headVersion == "dev" || volunteerVersion == "dev" {
		return
	}
	if normalizeVersion(headVersion) == normalizeVersion(volunteerVersion) {
		return
	}
	logger.Info("volunteer and head run different releases; this is normal after a client-only release — the head will say so itself if this build is ever too old for it",
		"server", server, "head_version", headVersion, "volunteer_version", volunteerVersion)
}
