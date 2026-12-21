import { invoke } from "@tauri-apps/api/core";

/**
 * Client for the volunteer daemon's local management API.
 *
 * Every call is relayed through the Rust host process (the `mgmt_request`
 * Tauri command). The daemon accepts only loopback Host headers and sets no
 * CORS headers, so a browser `fetch` from this web view is refused at the
 * preflight, while the Rust process reaches it directly. The Rust side reads
 * `~/.lettuce/daemon.json` (port and bearer token) on every call, so nothing
 * here needs to know either, and a restarted daemon is picked up automatically.
 *
 * The types below mirror the daemon's response structs in
 * `services/volunteer-cli/internal/management/daemon_bridge.go` (routes in
 * `handlers.go`). A Go `omitempty` field is optional here; a Go pointer field
 * without `omitempty` is `T | null`. Where the daemon may send `null` for a
 * list, the client normalises it to `[]` so callers never branch on null.
 *
 * "`~/.lettuce`" below means the data directory, which `LETTUCE_DATA_DIR`
 * can relocate; the Rust host resolves it (`getDataDir()`).
 */

// ---------------------------------------------------------------------------
// GET /api/v1/status
// ---------------------------------------------------------------------------

export type DaemonState = "active" | "paused" | "stopped";

/**
 * Why the daemon is paused: "user" (pause button or CLI), "thermal" (CPU or
 * GPU over the configured temperature), "busy" (other programs are using
 * more of the CPU than the yield setting allows), "scheduled" (outside the
 * configured computing hours), "idle_unknown" (a "When Idle" schedule on a
 * computer whose idle time cannot be read, so it never starts on its own).
 */
export type PausedReason = "user" | "thermal" | "busy" | "scheduled" | "idle_unknown";

/**
 * "suspended" (without a suffix) is a task frozen while the daemon is paused
 * for a reason it did not report; the suffixed values name the cause.
 */
export type TaskStatus =
  | "running"
  | "suspended"
  | "suspended_user"
  | "suspended_thermal"
  | "suspended_busy"
  | "suspended_scheduled";

export type RuntimeType = "native" | "container" | "wasm";

export interface ActiveTaskInfo {
  work_unit_id: string;
  /** Stable even if two heads publish leaves with the same name. */
  leaf_id?: string;
  leaf_name: string;
  progress_pct: number;
  /** Seconds actually run under a live daemon (excludes time the daemon was stopped). */
  elapsed_seconds: number;
  estimated_remaining_seconds?: number;
  work_dir: string;
  viz_bundle_path: string | null;
  checkpoint_sequence?: number;
  last_checkpoint_at?: string;
  resumed_from_checkpoint?: boolean;
  cpu_seconds: number;
  task_status: TaskStatus;
  status_reason: string | null;
  /** Seconds left before the work unit's deadline; 0 when the unit has none. */
  deadline_seconds: number;
  head_name: string;
  runtime_type: RuntimeType;
  process_id: number | null;
  /**
   * Cores the task was given when it started and is held to for its run.
   * 0 or absent: no CPU limit, or a daemon older than per-task grants.
   */
  cpu_cores?: number;
}

export interface QueuedTaskInfo {
  work_unit_id: string;
  leaf_name: string;
  deadline_seconds: number;
  fetched_at: string;
  /**
   * Seconds a slot has left to start the unit before the daemon returns it to
   * its head unrun, so another volunteer can still finish it in time. Absent
   * when the unit has neither a deadline nor a reservation window. The
   * deadline itself is counted afresh once a slot starts the unit, so this is
   * the countdown for a queued unit.
   */
  start_within_seconds?: number;
  server_name: string;
}

/**
 * A leaf whose work units have failed on this machine since the daemon
 * started. Also carried per leaf on `HeadInfo.leafs[].failures`.
 */
export interface FailingLeaf {
  leaf_id: string;
  leaf_name: string;
  consecutive_failures: number;
  total_failures: number;
  last_reason?: string;
  last_failed_at?: string;
  /** The per-leaf breaker has stopped requesting this leaf until `paused_until`. */
  paused: boolean;
  paused_until?: string;
}

export interface StatusResponse {
  state: DaemonState;
  uptime_seconds: number;
  connected_servers: number;
  active_tasks: ActiveTaskInfo[];
  queued_tasks: QueuedTaskInfo[];
  paused_reason: PausedReason | null;
  /**
   * One sentence behind `paused_reason` when it has one: for "busy", the
   * share of the CPU other programs are using and the two thresholds.
   * Absent on older daemons and for reasons that need none.
   */
  paused_detail?: string;
  /** Newest failure first. Empty when nothing has failed. */
  failing_leafs: FailingLeaf[];
  /** Version of the running daemon (being added by the CLI; absent on older builds). */
  client_version?: string;
  /**
   * The CPU time limit in force (`resource_limits.max_cpu_time_pct` below
   * 100): work runs `pct` percent of the time, `run_seconds` of every
   * `period_seconds`. Absent when there is none. Its paused part is not
   * reported as the daemon being paused — the limit is a standing setting.
   */
  cpu_time_limit?: CPUTimeLimit;
}

export interface CPUTimeLimit {
  pct: number;
  run_seconds: number;
  period_seconds: number;
  /** One line saying so, e.g. "Runs 50 % of the time (5 s of every 10 s): CPU time limit". */
  description: string;
}

// ---------------------------------------------------------------------------
// GET /api/v1/metrics
// ---------------------------------------------------------------------------

/**
 * CPU and memory use are reported as 0 by the daemon; use `getSystemMetrics()`
 * for host CPU and memory. `cpu_temp_c`, `gpu_temp_c` and `gpu_usage_pct` are
 * the thermal monitor's last reading — what the pause thresholds are judged
 * against — and 0 when nothing is read: no sensor on this machine, or thermal
 * protection is off. The disk figures are the fetch gate's own: `disk_used_mb` is
 * Lettuce's measured footprint (data directory plus cached container images)
 * and `disk_allowance_mb` the configured `max_disk_gb` it is budgeted
 * against. When `disk_usage_known` is false, `disk_used_mb` is not a
 * measurement and must be shown as unknown, never as 0.
 */
export interface MetricsResponse {
  cpu_usage_pct: number;
  gpu_usage_pct: number;
  memory_used_mb: number;
  memory_total_mb: number;
  cpu_temp_c: number;
  gpu_temp_c: number;
  disk_used_mb: number;
  disk_allowance_mb: number;
  disk_usage_known: boolean;
}

// ---------------------------------------------------------------------------
// GET /api/v1/history
// ---------------------------------------------------------------------------

export interface HistoryEntry {
  work_unit_id: string;
  leaf_name: string;
  completed_at: string;
  duration_seconds: number;
  cpu_seconds: number;
  /** Always 0 today: per-unit credit is not tracked locally. */
  credit_earned: number;
  /**
   * The head's answer to the submission when it arrived. "not_needed": the
   * head had already finalized the unit (other machines' results completed
   * it, or it was finalized after this copy's deadline), so it did not need
   * this result and gives no credit for it.
   */
  validation_status: "accepted" | "rejected" | "not_needed";
  head_name: string;
}

export interface HistoryResponse {
  entries: HistoryEntry[];
  pagination: {
    next_cursor: string;
    has_more: boolean;
  };
  /**
   * Every distinct leaf name in the whole history file, sorted, whatever
   * page or filter this response answers. The History page's leaf filter is
   * built from it, so a leaf whose last unit is older than the newest page
   * can be selected before a row of it has loaded (TB-71).
   */
  leaf_names: string[];
}

export interface HistoryParams {
  cursor?: string;
  /** 1–200, default 50. */
  limit?: number;
  leaf_id?: string;
  /** RFC 3339. */
  from?: string;
  /** RFC 3339. */
  to?: string;
}

// ---------------------------------------------------------------------------
// GET /api/v1/tasks/{work_unit_id}/details
// ---------------------------------------------------------------------------

export interface TaskDetail extends ActiveTaskInfo {
  memory_rss_mb: number | null;
  virtual_memory_mb: number | null;
  cpu_usage_pct: number | null;
  disk_read_mb: number | null;
  disk_written_mb: number | null;
  time_since_checkpoint_seconds: number | null;
  estimated_completion_at: string | null;
  progress_rate_pct_per_hour: number | null;
  /** Same figure as `progress_pct` (0–100), not a 0–1 fraction. */
  fraction_done: number;
  container_image: string | null;
}

// ---------------------------------------------------------------------------
// GET /api/v1/config and PUT /api/v1/config
// ---------------------------------------------------------------------------

export interface ResourceLimits {
  max_cpu_cores: number;
  max_memory_mb: number;
  max_disk_gb: number;
  /** 0 = unlimited. */
  max_bandwidth_mbps: number;
  /** 0–100; 0 disables GPU tasks. */
  max_gpu_vram_pct: number;
  /** Max processes per container; <= 0 uses the built-in default. */
  max_pids: number;
  /**
   * Share of the time Lettuce's work runs, 5–100 percent: below 100 running
   * tasks are paused and resumed in turn. Live. Absent from a daemon older
   * than the setting; 0 reads as 100.
   */
  max_cpu_time_pct?: number;
}

export interface ScheduleRange {
  /** 0 = Monday … 6 = Sunday. */
  days: number[];
  /** 0–23. */
  start_hour: number;
  /** 0–23; may be less than `start_hour` for a window that wraps midnight. */
  end_hour: number;
}

export interface Scheduling {
  /** "ALWAYS", "WHEN_IDLE" or "SCHEDULED". */
  mode: string;
  idle_threshold_mins: number;
  cron_expression?: string;
  /** SCHEDULED mode: active windows. Take precedence over `cron_expression`. */
  schedule_ranges?: ScheduleRange[];
}

export interface LeafFilter {
  /** "ALL", "SPECIFIC" or "BLOCKLIST". */
  mode: string;
  leaf_ids?: string[];
  blocked_ids?: string[];
}

export interface ThermalConfig {
  enabled: boolean;
  cpu_pause_threshold: number;
  cpu_resume_threshold: number;
  gpu_pause_threshold: number;
  gpu_resume_threshold: number;
  poll_interval_seconds: number;
  /** Longest single throttle in minutes; 0 = default (30), negative = unbounded. */
  max_throttle_minutes: number;
}

/**
 * Yielding to other programs: pause ALL work while programs other than
 * Lettuce use more than `cpu_pause_pct` of the CPU (averaged over
 * `window_seconds`), resume once they use less than `cpu_resume_pct`.
 * Percentages are of all cores; Lettuce's own tasks never count. Off by
 * default.
 */
export interface YieldConfig {
  enabled: boolean;
  cpu_pause_pct: number;
  cpu_resume_pct: number;
  window_seconds: number;
  poll_interval_seconds: number;
}

export interface NotificationConfig {
  credit_milestones: boolean;
  credit_milestone_threshold: number;
  work_unit_completed: boolean;
  errors: boolean;
  updates: boolean;
}

export interface LeafPreferences {
  /** "ALL" (head defaults), "SPECIFIC" (only `enabled`) or "BLOCKLIST" (all but `disabled`). */
  mode: "ALL" | "SPECIFIC" | "BLOCKLIST";
  /** Leaf slug -> weight override. */
  weights?: Record<string, number>;
  /** Leaf slugs, SPECIFIC mode. */
  enabled?: string[];
  /** Leaf slugs, BLOCKLIST mode. */
  disabled?: string[];
  /**
   * Leaf slug -> cores each of the leaf's tasks is given on this machine,
   * kept within the leaf's declared range and the CPU limit. Replaced
   * wholesale by an update; an empty map clears it.
   */
  cores?: Record<string, number>;
  /** Leaf slug -> most of the leaf's tasks that run at once here. */
  max_running?: Record<string, number>;
}

/** One configured head, as stored in config.yaml. */
export interface ServerConfig {
  grpc_address: string;
  http_address?: string;
  /** Leaf IDs explicitly attached on this head (fetched by ID even if unlisted). */
  pinned_leaf_ids?: string[];
  name: string;
  insecure?: boolean;
  ca_cert?: string;
  cert?: string;
  key?: string;
  /** Head-level share of this machine's work; absent = 100. */
  weight?: number;
  leaf_preferences: LeafPreferences;
  /**
   * Runtimes this head is trusted to run here, uppercase ("CONTAINER",
   * "NATIVE"). Always present; `[]` means WASM only (WASM is always allowed).
   */
  trusted_runtimes: string[];
}

export interface ConfigResponse {
  data_dir: string;
  public_key?: string;
  resource_limits: ResourceLimits;
  scheduling: Scheduling;
  leafs: LeafFilter;
  thermal: ThermalConfig;
  /** Absent from a daemon older than the yield setting. */
  yield?: YieldConfig;
  notifications: NotificationConfig;
  servers: ServerConfig[];
  log_level: string;
  /**
   * Optional cap on how many tasks run at once; 0 = none (as many run as the
   * CPU and memory limits hold). Absent from a daemon older than the setting.
   */
  max_running_tasks?: number;
  /**
   * Hours of work kept buffered per task that can run at once (daemon default 2).
   * 0 means the daemon's small fixed unit-count fallback.
   */
  work_buffer_hours: number;
}

/** Per-head fields `PUT /api/v1/config` merges, matched by `name`. */
export interface ServerConfigUpdate {
  name: string;
  weight?: number;
  leaf_preferences?: LeafPreferences;
  /** Uppercase runtime names; being added by the CLI alongside the GET field. */
  trusted_runtimes?: string[];
}

/**
 * Body of `PUT /api/v1/config`: a partial update. Only the listed keys are
 * applied; anything else is ignored.
 */
export interface ConfigUpdate {
  resource_limits?: Partial<ResourceLimits>;
  scheduling?: Partial<Scheduling>;
  thermal?: Partial<ThermalConfig>;
  yield?: Partial<YieldConfig>;
  notifications?: Partial<NotificationConfig>;
  leafs?: Partial<LeafFilter>;
  log_level?: string;
  max_running_tasks?: number;
  /** Hours of work to keep buffered per task that can run at once (daemon default 2). */
  work_buffer_hours?: number;
  servers?: ServerConfigUpdate[];
}

/**
 * Response of `PUT /api/v1/config`. The daemon echoes the saved config and
 * adds `restart_required` so the app can tell when a change (for example
 * runtime trust) needs `restartDaemon()` to take effect.
 */
export interface ConfigUpdateResponse {
  status?: string;
  restart_required?: boolean;
}

// ---------------------------------------------------------------------------
// GET /api/v1/heads
// ---------------------------------------------------------------------------

export interface ExecutionSpec {
  binaries?: Record<string, string>;
  image?: string;
  gpu_required?: boolean;
  gpu_type?: string;
  max_memory_mb?: number;
  max_disk_mb?: number;
  network_access?: boolean;
}

/**
 * What the head requires of this machine before it dispatches this leaf's
 * work. Compare against `MachineCapabilities`. Absent from heads too old to
 * report it.
 */
export interface LeafResourceRequirements {
  min_disk_mb?: number;
  min_cpu_cores?: number;
  /** The most cores one unit can use; a task is granted between the two. Absent from older heads. */
  max_cpu_cores?: number;
  /** Compared against the machine's ALLOWED VRAM (`max_gpu_vram_mb`), not the card size. */
  min_gpu_vram_mb?: number;
  gpu_type?: string;
  gpu_compute_capability?: string;
  /** A GPU is required when this OR `execution_spec.gpu_required` is set. */
  gpu_required?: boolean;
}

/**
 * The running daemon's live verdict on whether its fetcher is skipping this
 * leaf for disk reasons, and the `max_disk_gb` that would clear it.
 */
export interface LeafDiskGate {
  blocked: boolean;
  reason?: string;
  raise_to_gb?: number;
}

export interface LeafInfo {
  id: string;
  slug: string;
  name: string;
  description?: string;
  /** Normalised: `[]` when the head reports none. */
  research_area: string[];
  task_pattern: string;
  state: string;
  queued_work_units: number;
  active_volunteers: number;
  active_hosts: number;
  /** Whether this machine's leaf preferences allow the leaf. */
  enabled: boolean;
  effective_weight: number;
  execution_spec?: ExecutionSpec;
  resource_requirements?: LeafResourceRequirements;
  /** Present only when the leaf has failed on this machine. */
  failures?: FailingLeaf;
  disk_gate?: LeafDiskGate;
  /** This machine's CPU arrangement for the leaf; absent from an older daemon. */
  cpu?: LeafCPU;
  /**
   * Whether the daemon skips the leaf because its units cannot finish before
   * their deadline on this machine; absent from an older daemon.
   */
  deadline?: LeafDeadline;
}

export interface LeafDeadline {
  blocked: boolean;
  reason?: string;
}

/** One task the preview starts: its leaf, its head and the cores it is given. */
export interface PreviewTask {
  leaf_id: string;
  leaf_name: string;
  head: string;
  cores: number;
}

/** One enabled leaf on its own: the cores of each task that starts, or why none can. */
export interface PreviewLeaf {
  leaf_id: string;
  leaf_name: string;
  head: string;
  tasks: number[];
  cores_used: number;
  cannot_start?: string;
}

/**
 * `GET /api/v1/run-preview`: what would run together on this machine under
 * the current settings, worked out by the scheduler's own arithmetic.
 */
export interface RunPreview {
  cpu_limit: number;
  alone: PreviewLeaf[];
  together: PreviewTask[];
  together_cores: number;
  waiting_for_cores?: PreviewTask | null;
}

/**
 * This machine's CPU arrangement for a leaf: the volunteer's overrides (0 =
 * not set), the range each of its tasks is given cores from here, and the
 * most of its tasks that run at once (also how many tasks' worth of it the
 * work buffer holds).
 */
export interface LeafCPU {
  cores_override: number;
  max_running_override: number;
  task_cores_min: number;
  task_cores_max: number;
  runs_at_once: number;
  /** Includes the machine's limits, excluding this leaf's own running cap. */
  uncapped_runs_at_once?: number;
  /** The daemon's explanation for the effective count. */
  runs_at_once_limit?: string;
}

export interface HeadInfo {
  name: string;
  description?: string;
  url?: string;
  grpc_address: string;
  status: "connected" | "disconnected";
  weight: number;
  volunteer_id?: string;
  leafs: LeafInfo[];
  /**
   * When the leaf figures were last fetched (RFC 3339). Absent when nothing
   * has been cached yet — show as unknown, never as "now".
   */
  leafs_refreshed_at?: string;
  /** Head software version (being added by the CLI). */
  head_version?: string;
  /** The head requires a newer volunteer client (being added by the CLI). */
  update_required?: boolean;
  /** Why the head is sending no work, when it said; absent otherwise. */
  no_work?: HeadNoWork;
}

/**
 * A head's stated reason for sending no work (`no_work` on `GET /api/v1/heads`),
 * until it sends work again. `reason` is one of inflight_cap, account_benched,
 * infeasible_deadline, already_contributed and bench_cooldown. The last two ask
 * nothing of the volunteer: they come as one line for the head naming every
 * leaf it answers that way (`leaves`), and are `already_contributed` only when
 * that covers every one of them. `message` names no command.
 */
export interface HeadNoWork {
  reason: string;
  message: string;
  leaf?: string;
  leaves?: string[];
  /** When the head last said it (RFC 3339). */
  at: string;
}

/** Runtime and memory limits advertised together for one enabled device. */
export interface GpuCard {
  vendor: string;
  vram_mb: number;
  max_vram_pct: number;
  compute_capability: string;
  supported_runtimes: string[];
}

/** This machine's capabilities as the running daemon sees them. */
export interface MachineCapabilities {
  /** Runtime kinds the daemon registered, lowercase (e.g. ["container","wasm"]). */
  runtimes: string[];
  has_gpu: boolean;
  /**
   * The memory budget of container work, advertised to heads as
   * `max_memory_mb`: the Settings allowance, clipped to what the container
   * engine's virtual machine can hold where there is one (TB-63). A container
   * leaf is compared with this figure.
   */
  max_memory_mb: number;
  /**
   * The memory budget of native and WebAssembly work: the Settings allowance.
   * That work runs on the machine itself, not inside the container engine's
   * virtual machine, so the machine does not bound it (TB-85). A native or
   * WebAssembly leaf is compared with this figure; heads are told it beside
   * `max_memory_mb`.
   */
  host_max_memory_mb: number;
  /**
   * The memory of the virtual machine the container engine runs inside
   * (macOS/Windows: a Podman machine, Docker Desktop's engine VM); 0 when the
   * engine shares the host's RAM or no container runtime is registered.
   */
  container_vm_memory_mb: number;
  /**
   * True when that virtual machine, not the Settings allowance, is what
   * bounds `max_memory_mb` — raising the allowance then changes nothing; the
   * machine has to be enlarged (TB-63).
   */
  memory_limited_by_vm: boolean;
  /** `max_disk_gb` as advertised to heads, in MB. */
  max_disk_mb: number;
  /**
   * The CPU budget of container work, advertised to heads as `max_cpu_cores`:
   * the Settings allowance, clipped to the container engine's virtual
   * machine CPU count where there is one (TB-75).
   */
  max_cpu_cores: number;
  /**
   * The whole-machine CPU budget the running tasks' grants together stay
   * within, and the budget of native and WebAssembly work: the Settings
   * allowance (TB-85).
   */
  host_max_cpu_cores: number;
  /**
   * The CPU count of the virtual machine the container engine runs inside;
   * 0 when the engine shares the host's CPUs or no container runtime is
   * registered.
   */
  container_vm_cpus: number;
  /**
   * True when that virtual machine, not the Settings allowance, is what
   * bounds `max_cpu_cores` — raising the allowance then changes nothing; the
   * machine needs more CPUs (TB-75).
   */
  cpu_limited_by_vm: boolean;
  /** ALLOWED VRAM: card size × `max_gpu_vram_pct` / 100 — the figure dispatch compares against. */
  max_gpu_vram_mb: number;
  gpu_card_vram_mb: number;
  gpu_vram_pct: number;
  /** Uppercase, e.g. "NVIDIA". */
  gpu_vendors: string[];
  gpu_compute_capabilities: string[];
  /** Older daemons omit the inventory. An empty list means no enabled cards. */
  gpu_cards?: GpuCard[];
  /**
   * Where the thermal CPU thresholds get their reading: "sysfs" (Linux),
   * "osx-cpu-temp" (a macOS helper tool) or "none". When
   * `cpu_temp_readable` is false the CPU thresholds have no effect on this
   * machine — `cpu_temp_detail` says why and `cpu_temp_remedy` what the
   * volunteer can do, if anything (TB-77).
   */
  cpu_temp_source: string;
  cpu_temp_readable: boolean;
  cpu_temp_detail: string;
  cpu_temp_remedy: string;
  /**
   * The same for the GPU thresholds: "nvidia-smi", "rocm-smi", "sysfs" (Linux
   * GPU sensors), a "+"-joined combination, or "none". Empty while the daemon
   * has not detected it yet, and from older daemons — not known, so assume
   * nothing. When `gpu_temp_readable` is false with a source, the GPU
   * thresholds have no effect on this machine — `gpu_temp_detail` says why.
   */
  gpu_temp_source: string;
  gpu_temp_readable: boolean;
  gpu_temp_detail: string;
  /**
   * Whether the yield setting can measure other programs' CPU use here.
   * True while the setting is off (nothing has tried); false only once
   * sampling has failed, with `yield_unavailable` saying why.
   */
  yield_measurable: boolean;
  yield_unavailable: string;
}

export interface HeadsResponse {
  heads: HeadInfo[];
  machine: MachineCapabilities;
}

/**
 * Shape of the head's public `GET /api/v1/head` as returned by the
 * `fetch_head_info` command. Heads send `research_area` as a single string or
 * as a list; callers must accept both.
 */
export interface HeadPreview {
  name: string;
  description: string;
  leafs: Array<{ slug: string; name: string; research_area: string | string[] }>;
}

/**
 * One leaf in `fetchHeadInfo()`'s result. The head sends `research_area` as a
 * list of strings; it is joined here so callers can render it directly.
 * `state` is the leaf lifecycle state (`ACTIVE`, `PAUSED`, ...).
 */
export interface HeadInfoLeaf {
  slug: string;
  name: string;
  research_area: string;
  state: string;
}

export interface HeadInfoResponse {
  name: string;
  description: string;
  leafs: HeadInfoLeaf[];
}

/**
 * Probe a head's `GET /api/v1/health` through the Rust host (the `test_server_connection`
 * command). Resolves to `{ status: "healthy" }` on success; rejects with the
 * command's message otherwise. `url` may omit the scheme (https is assumed).
 */
export async function testServerConnection(url: string): Promise<{ status: string }> {
  return invoke("test_server_connection", { url });
}

/** The head's public `GET /api/v1/head` (the `fetch_head_info` command), with fields normalised. */
export async function fetchHeadInfo(url: string): Promise<HeadInfoResponse> {
  const raw = await invoke<{
    name?: string;
    description?: string;
    leafs?: Array<{ slug?: string; name?: string; research_area?: unknown; state?: string }> | null;
  }>("fetch_head_info", { url });
  return {
    name: raw.name ?? "",
    description: raw.description ?? "",
    leafs: (raw.leafs ?? []).map((l) => ({
      slug: l.slug ?? "",
      name: l.name ?? "",
      research_area: Array.isArray(l.research_area)
        ? l.research_area.filter((s): s is string => typeof s === "string").join(", ")
        : typeof l.research_area === "string"
          ? l.research_area
          : "",
      state: l.state ?? "",
    })),
  };
}

// ---------------------------------------------------------------------------
// GET /api/v1/credit
// ---------------------------------------------------------------------------

export interface LeafCredit {
  leaf_id: string;
  leaf_name: string;
  credit: number;
}

export interface HeadCredit {
  head_name: string;
  volunteer_id: string;
  total_credit: number;
  /** False when the head was unreachable or too old to report credit. */
  available: boolean;
  /**
   * The account's results by validation state and copies in progress on this
   * head. Null (or absent) when the head did not report them — it was
   * unreachable, or it predates the figures — which is not the same as zero.
   */
  work_status?: HeadWorkStatus | null;
}

/** One head's count of the account's results and copies, leaf by leaf. */
export interface HeadWorkStatus {
  by_leaf: LeafWorkStatus[];
}

/**
 * The account's results on one leaf by validation state, and its copies of that
 * leaf's work units by progress. Only agreed results earn credit.
 */
export interface LeafWorkStatus {
  leaf_id: string;
  leaf_name: string;
  /** Waiting for validation; on a leaf that needs agreeing results, for a different account's result. */
  results_pending: number;
  results_agreed: number;
  results_disagreed: number;
  /** The head has not yet fetched and checked the uploaded output. */
  results_awaiting_content_verification: number;
  /** The uploaded output could not be fetched or checked. */
  results_content_verification_failed: number;
  /** Never compared: the work unit was retired first. */
  results_superseded: number;
  /** Runs stopped because enough results arrived while they ran; they leave no result. */
  runs_stopped: number;
  copies_running: number;
  copies_waiting_to_start: number;
}

/**
 * Credit for the volunteer ACCOUNT, summed over all of its machines. Numbers
 * are decimals. `source` is "head" when at least one head answered
 * (authoritative) or "local" when derived from local history because no head
 * could be reached (one accepted unit counted as one credit).
 */
export interface CreditSummary {
  total_credit: number;
  today: number;
  this_week: number;
  this_month: number;
  by_leaf: LeafCredit[];
  by_head: HeadCredit[];
  source: "head" | "local";
  /**
   * The calendar rule behind `today`, `this_week` and `this_month`. "utc" when
   * they come from the head's daily timeline (the head records credit by UTC
   * date, so the buckets cannot follow this machine's clock); "local" when they
   * were cut from the local history file by this machine's day, the same rule
   * the History page groups by.
   */
  day_boundary: "utc" | "local";
}

// ---------------------------------------------------------------------------
// POST /api/v1/leafs/attach and /detach
// ---------------------------------------------------------------------------

export interface AttachRequest {
  server_address: string;
  leaf_id?: string;
  name?: string;
  /** Uppercase runtime names to trust the head with (being added by the CLI; omitted = WASM only). */
  trusted_runtimes?: string[];
}

export interface DetachRequest {
  server_name?: string;
  server_address?: string;
}

// ---------------------------------------------------------------------------
// GET /api/v1/results
// ---------------------------------------------------------------------------

export interface ResultEntry {
  work_unit_id: string;
  leaf_name: string;
  leaf_slug: string;
  head_name: string;
  completed_at: string;
  viz_bundle_path: string;
  size_bytes: number;
}

export interface ResultsResponse {
  results: ResultEntry[];
}

// ---------------------------------------------------------------------------
// POST /api/v1/identity/sign
// ---------------------------------------------------------------------------

export interface SignChallengeResponse {
  public_key: string;
  signature: string;
}

// ---------------------------------------------------------------------------
// GET /api/v1/notices?since=<id> (being added by the CLI)
// ---------------------------------------------------------------------------

export type NoticeLevel = "info" | "warn" | "error";

export interface Notice {
  id: number;
  level: NoticeLevel;
  code: string;
  message: string;
  head?: string;
  leaf?: string;
  /** Times this notice repeated; `first_at` is the first occurrence, `at` the latest. */
  count: number;
  first_at: string;
  at: string;
  /**
   * When the daemon observed the condition end (work arrived after a no-work
   * streak, the disk gate cleared, a leaf recovered). Absent while it is live.
   */
  resolved_at?: string;
}

export interface NoticesResponse {
  notices: Notice[];
  latest_id: number;
}

// ---------------------------------------------------------------------------
// Container runtime (dedicated Rust commands, used before the daemon exists)
// ---------------------------------------------------------------------------

export interface ContainerRuntimeStatus {
  backend: "podman" | "docker" | "none";
  /**
   * The engine answering the socket `backend` was reached through: "podman"
   * when Podman serves the Docker-compatible socket (Podman Desktop's Docker
   * compatibility, podman-mac-helper), "docker" for Docker itself, "" when
   * unknown. With `backend` "docker" and `engine` "podman" the machine is
   * Podman's, managed outside this app (TB-73).
   */
  engine: "podman" | "docker" | "";
  /**
   * "unreachable": an engine that was in service stopped answering (a Podman
   * machine whose API socket died behind a VM that still says running, Docker
   * Desktop quit). Container work is paused, buffered container units were
   * returned to their heads, and the daemon re-checks the engine every minute
   * and resumes by itself when it answers (TB-80). `error` carries the
   * transport error.
   *
   * "starting" / "stopping": a start, stop or setup accepted through the API
   * is running (TB-87: the verbs answer at once and this route reports the
   * outcome). A failed one leaves the machine's own state — "stopped" after a
   * failed start — with the failure in `error`.
   */
  status:
    | "running"
    | "stopped"
    | "not_initialized"
    | "not_installed"
    | "starting"
    | "stopping"
    | "error"
    | "unreachable";
  version: string;
  socket_path: string;
  machine_required: boolean;
  machine_name: string;
  machine_cpus: number;
  machine_memory_mb: number;
  machine_disk_gb: number;
  error: string | null;
  /**
   * The daemon has no container runtime but keeps probing for an engine
   * (a head is trusted for container work), so an engine started now is
   * picked up within a minute without a restart (TB-59). Absent on daemons
   * older than the route's redetect support.
   */
  redetecting?: boolean;
  /**
   * The Podman machine was running under this daemon and was then stopped by
   * the volunteer — `machine_stop_source` says from where: "app" (this app's
   * Stop Machine button) or "outside" (`podman machine stop`, Podman Desktop)
   * — so the daemon leaves it stopped: container work waits until the machine
   * is started again, here or by hand (TB-88). `status` is then the machine's
   * own state (stopped, or stopping while the stop runs).
   */
  machine_held_stopped?: boolean;
  machine_stop_source?: "app" | "outside" | "";
}

export interface ContainerRuntimeSetupResponse {
  status: string;
  message: string;
}

export async function getContainerRuntimeStatus(): Promise<ContainerRuntimeStatus> {
  return invoke("get_container_runtime_status");
}

export async function setupContainerRuntime(
  cpus?: number,
  memoryMb?: number,
  diskGb?: number
): Promise<ContainerRuntimeSetupResponse> {
  return invoke("setup_container_runtime", {
    cpus,
    memory_mb: memoryMb,
    disk_gb: diskGb,
  });
}

/**
 * Start the Podman machine. Resolves as soon as the daemon has accepted the
 * start (TB-87): `podman machine start` takes a minute or more on an Intel
 * Mac. The runtime status reports "starting", then "running" or the machine's
 * state with the failure in `error`.
 */
export async function startContainerRuntime(): Promise<ContainerRuntimeSetupResponse> {
  return invoke("start_container_runtime");
}

/**
 * Stop the Podman machine. Resolves as soon as the stop is accepted; the
 * runtime status reports "stopping", then "stopped". The daemon leaves a
 * machine stopped this way stopped until it is started again (TB-88).
 */
export async function stopContainerRuntime(): Promise<ContainerRuntimeSetupResponse> {
  return invoke("stop_container_runtime");
}

/**
 * Ask the daemon to probe for a container engine now instead of at its next
 * periodic check (TB-59). Resolves as soon as the probe is queued; the status
 * reports the outcome on its next poll.
 */
export async function redetectContainerRuntime(): Promise<ContainerRuntimeSetupResponse> {
  return invoke("redetect_container_runtime");
}

export interface PodmanPrerequisites {
  wsl_available: boolean;
  podman_installed: boolean;
  podman_path: string | null;
  needs_install: boolean;
}

export async function checkPodmanPrerequisites(): Promise<PodmanPrerequisites> {
  return invoke("check_podman_prerequisites");
}

export async function installPodman(
  cpus?: number,
  memoryMb?: number,
  diskGb?: number
): Promise<string> {
  return invoke("install_podman", {
    cpus,
    memory_mb: memoryMb,
    disk_gb: diskGb,
  });
}

/**
 * What the `detect_container_runtime` command found on this machine. Unlike
 * `getContainerRuntimeStatus` it needs no daemon, so the setup wizard can use
 * it before `init` has run. `responding` means the engine answers: a running
 * Podman machine (Windows/macOS), a Podman API socket (Linux), or a Docker
 * server that replied. `detail` says why not, in plain language.
 */
export interface ContainerRuntimeDetection {
  backend: "podman" | "docker" | "none";
  version: string;
  binary_path: string;
  responding: boolean;
  detail: string;
}

export async function detectContainerRuntime(): Promise<ContainerRuntimeDetection> {
  return invoke("detect_container_runtime");
}

// ---------------------------------------------------------------------------
// Host-side commands (Rust, no daemon involved)
// ---------------------------------------------------------------------------

/** Names accepted by `schedule set --days`. */
export type ScheduleWeekday = "mon" | "tue" | "wed" | "thu" | "fri" | "sat" | "sun";

/** A daily window for `run_init` (`from_hour`/`to_hour` are 0–23; `to <= from` wraps midnight). */
export interface InitScheduleWindow {
  from_hour: number;
  to_hour: number;
  days: ScheduleWeekday[];
}

/**
 * The `run_init` payload. `schedule_mode` is the CLI's `init --schedule-mode`
 * value; `schedule_window` makes the Rust side run `schedule set` after
 * `init`. `trust` lists the runtimes the head at `server_url` may run beyond
 * the always-allowed WASM sandbox (`"container"`, `"native"`); it is sent as
 * `--trust` and an empty list records an explicit WASM-only decision.
 */
export interface InitRequest {
  cpu_cores: number | null;
  memory_mb: number | null;
  gpu_vram_pct: number | null;
  disk_gb: number | null;
  schedule_mode: "always" | "idle" | "scheduled" | null;
  idle_threshold_mins: number | null;
  schedule_window: InitScheduleWindow | null;
  server_url: string | null;
  trust: Array<"container" | "native">;
  enabled_leafs: string[] | null;
}

/**
 * Run `lettuce-volunteer init` with the wizard's choices, apply any schedule
 * window, then start the daemon and return without waiting for it (see
 * `waitForDaemon`). Rejects with the CLI's error text when any step fails.
 * Once this resolves the install is set up: `config.yaml` exists.
 */
export async function runInit(config: InitRequest): Promise<void> {
  await invoke("run_init", { config });
}

/**
 * The outcome of waiting for the daemon `runInit` started: `ready` when its
 * management API is up; `starting` when it is still alive at the host's
 * deadline (registering with the head, or waiting on the container engine —
 * a cold Podman machine can take minutes) and the app will connect once it
 * listens. A daemon that exits instead rejects, quoting the daemon's own
 * reason ("Lettuce could not start: …").
 */
export interface DaemonStartResult {
  state: "ready" | "starting";
}

export async function waitForDaemon(): Promise<DaemonStartResult> {
  return invoke("wait_for_daemon");
}

/**
 * The daemon process as the Rust host sees it. `running`: daemon.json names
 * a live process. `starting`: the daemon this app started is alive but not
 * yet listening. `exited`: the daemon this app started has exited, with its
 * own last words as `reason` when it printed any. `stopped`: nothing.
 */
export type DaemonProcessState =
  | { state: "running" }
  | { state: "starting" }
  | { state: "exited"; reason: string | null; code: number | null }
  | { state: "stopped" };

export async function getDaemonProcessState(): Promise<DaemonProcessState> {
  return invoke("get_daemon_process_state");
}

/**
 * Total physical system memory in MB, read from the OS by the Rust backend.
 * Used by the setup wizard to size the memory slider to real hardware.
 * Returns 0 if detection fails (caller should fall back to a default).
 */
export async function getSystemMemoryMb(): Promise<number> {
  return invoke("get_system_memory_mb");
}

/**
 * Logical CPUs available on this machine, read from the OS by the Rust host.
 * The web view cannot be trusted for this: WebKit (Linux and macOS) caps
 * `navigator.hardwareConcurrency` at 8, and the number ends up as the daemon's
 * hard container CPU quota (TB-47). Sizes the CPU-cores sliders and the wizard
 * default. Returns 0 if detection fails (caller should fall back).
 */
export async function getSystemCpuCount(): Promise<number> {
  return invoke("get_system_cpu_count");
}

/** Host CPU and memory usage measured by the app itself (the daemon reports zeros). */
export interface SystemMetrics {
  cpu_usage_pct: number;
  memory_used_mb: number;
  memory_total_mb: number;
}

export async function getSystemMetrics(): Promise<SystemMetrics> {
  return invoke("system_metrics");
}

/**
 * Stop the daemon (gracefully, forced after 30 s) and start a fresh one.
 * Resolves once the new daemon has written daemon.json; may take up to about
 * a minute. Callers should re-run their queries afterwards.
 */
export async function restartDaemon(): Promise<void> {
  await invoke("restart_daemon");
}

/** Version of the bundled `lettuce-volunteer` CLI (`--version`). */
export async function getClientVersion(): Promise<string> {
  return invoke("get_client_version");
}

/**
 * The data directory the app and its bundled client use: `~/.lettuce`, or
 * the `LETTUCE_DATA_DIR` override for a second, isolated profile (see the
 * README). Absolute.
 */
export async function getDataDir(): Promise<string> {
  return invoke("get_data_dir");
}

/**
 * The folder holding this app's log (`desktop.log`) and the daemon's
 * (`volunteer.log`): `logs` under the data directory. Absolute.
 */
export async function getLogDir(): Promise<string> {
  return invoke("get_log_dir");
}

/** Show the log folder in the system file manager, with `desktop.log` selected. */
export async function openLogFolder(): Promise<void> {
  await invoke("open_log_folder");
}

/**
 * Turn start-at-login on or off (the login entry that starts the app in the
 * tray). Switching it off when there is no entry succeeds.
 */
export async function setAutostart(enabled: boolean): Promise<void> {
  await invoke("set_autostart", { enabled });
}

// ---------------------------------------------------------------------------
// Transport
// ---------------------------------------------------------------------------

/**
 * A failed management-API call. `code` is the daemon's own error code
 * (`VALIDATION_ERROR`, `NOT_FOUND`, `CONFLICT`, `INTERNAL_ERROR`, ...),
 * `UNKNOWN` when the response carried no parseable error envelope, or
 * `DAEMON_UNREACHABLE` when no request reached the daemon (not running,
 * still starting, or timed out). `status` is the HTTP status, 0 when there
 * was no response.
 */
export class ApiError extends Error {
  code: string;
  status: number;

  constructor(code: string, message: string, status: number = 0) {
    super(message);
    this.code = code;
    this.status = status;
    this.name = "ApiError";
  }
}

/** Shape of the rejection value the `mgmt_request` command produces. */
interface MgmtErrorShape {
  code: string;
  message: string;
  status?: number;
}

function isMgmtError(err: unknown): err is MgmtErrorShape {
  return (
    typeof err === "object" &&
    err !== null &&
    typeof (err as MgmtErrorShape).code === "string" &&
    typeof (err as MgmtErrorShape).message === "string"
  );
}

function toApiError(err: unknown): ApiError {
  if (err instanceof ApiError) return err;
  if (isMgmtError(err)) {
    return new ApiError(
      err.code,
      err.message,
      typeof err.status === "number" ? err.status : 0
    );
  }
  return new ApiError("UNKNOWN", typeof err === "string" ? err : String(err));
}

type HttpMethod = "GET" | "POST" | "PUT" | "DELETE";

function withQuery(path: string, query: URLSearchParams): string {
  const qs = query.toString();
  return qs ? `${path}?${qs}` : path;
}

function list<T>(value: T[] | null | undefined): T[] {
  return Array.isArray(value) ? value : [];
}

/** `LeafInfo` as the daemon sends it: `research_area` may be absent. */
type RawLeafInfo = Omit<LeafInfo, "research_area"> & {
  research_area?: string[] | null;
};

type RawHeadInfo = Omit<HeadInfo, "leafs"> & { leafs?: RawLeafInfo[] | null };

type RawGpuCard = Omit<Partial<GpuCard>, "supported_runtimes"> & {
  supported_runtimes?: string[] | null;
};

type RawMachineCapabilities = Omit<
  MachineCapabilities,
  | "runtimes"
  | "gpu_vendors"
  | "gpu_compute_capabilities"
  | "gpu_cards"
  | "container_vm_memory_mb"
  | "memory_limited_by_vm"
  | "container_vm_cpus"
  | "cpu_limited_by_vm"
  | "host_max_memory_mb"
  | "host_max_cpu_cores"
> & {
  runtimes?: string[] | null;
  gpu_vendors?: string[] | null;
  gpu_compute_capabilities?: string[] | null;
  gpu_cards?: (RawGpuCard | null)[] | null;
  // Absent from a daemon older than TB-63: no VM figure, not limited.
  container_vm_memory_mb?: number | null;
  memory_limited_by_vm?: boolean | null;
  // Absent from a daemon older than TB-75: likewise for the VM's CPUs.
  container_vm_cpus?: number | null;
  cpu_limited_by_vm?: boolean | null;
  // Absent from a daemon older than TB-85: its single figures bounded every
  // runtime's work.
  host_max_memory_mb?: number | null;
  host_max_cpu_cores?: number | null;
  // Absent from a daemon older than TB-77 / TB-83: assume the thresholds
  // work and the load can be measured, as before.
  cpu_temp_source?: string | null;
  cpu_temp_readable?: boolean | null;
  cpu_temp_detail?: string | null;
  cpu_temp_remedy?: string | null;
  // Absent from a daemon that does not read GPU temperatures: not known.
  gpu_temp_source?: string | null;
  gpu_temp_readable?: boolean | null;
  gpu_temp_detail?: string | null;
  yield_measurable?: boolean | null;
  yield_unavailable?: string | null;
};

interface RawHeadsResponse {
  heads?: RawHeadInfo[] | null;
  machine?: RawMachineCapabilities | null;
}

function normaliseLeaf(leaf: RawLeafInfo): LeafInfo {
  return { ...leaf, research_area: list(leaf.research_area) };
}

function normaliseHead(head: RawHeadInfo): HeadInfo {
  return { ...head, leafs: list(head.leafs).map(normaliseLeaf) };
}

function normaliseMachine(
  machine: RawMachineCapabilities | null | undefined
): MachineCapabilities {
  const m = machine ?? ({} as RawMachineCapabilities);
  return {
    runtimes: list(m.runtimes),
    has_gpu: m.has_gpu ?? false,
    max_memory_mb: m.max_memory_mb ?? 0,
    host_max_memory_mb: m.host_max_memory_mb ?? m.max_memory_mb ?? 0,
    container_vm_memory_mb: m.container_vm_memory_mb ?? 0,
    memory_limited_by_vm: m.memory_limited_by_vm ?? false,
    max_disk_mb: m.max_disk_mb ?? 0,
    max_cpu_cores: m.max_cpu_cores ?? 0,
    host_max_cpu_cores: m.host_max_cpu_cores ?? m.max_cpu_cores ?? 0,
    container_vm_cpus: m.container_vm_cpus ?? 0,
    cpu_limited_by_vm: m.cpu_limited_by_vm ?? false,
    cpu_temp_source: m.cpu_temp_source ?? "",
    cpu_temp_readable: m.cpu_temp_readable ?? true,
    cpu_temp_detail: m.cpu_temp_detail ?? "",
    cpu_temp_remedy: m.cpu_temp_remedy ?? "",
    gpu_temp_source: m.gpu_temp_source ?? "",
    gpu_temp_readable: m.gpu_temp_readable ?? true,
    gpu_temp_detail: m.gpu_temp_detail ?? "",
    yield_measurable: m.yield_measurable ?? true,
    yield_unavailable: m.yield_unavailable ?? "",
    max_gpu_vram_mb: m.max_gpu_vram_mb ?? 0,
    gpu_card_vram_mb: m.gpu_card_vram_mb ?? 0,
    gpu_vram_pct: m.gpu_vram_pct ?? 0,
    gpu_vendors: list(m.gpu_vendors),
    gpu_compute_capabilities: list(m.gpu_compute_capabilities),
    gpu_cards: m.gpu_cards?.map((card) => ({
      vendor: card?.vendor ?? "",
      vram_mb: card?.vram_mb ?? 0,
      max_vram_pct: card?.max_vram_pct ?? 0,
      compute_capability: card?.compute_capability ?? "",
      supported_runtimes: list(card?.supported_runtimes),
    })),
  };
}

type RawServerConfig = Omit<ServerConfig, "trusted_runtimes"> & {
  trusted_runtimes?: string[] | null;
};

type RawConfigResponse = Omit<ConfigResponse, "servers"> & {
  servers?: RawServerConfig[] | null;
};

/**
 * Daemons before the client's TB-76 fix report `runtime_type` in upper case
 * ("CONTAINER", the head's spelling); later ones report the canonical
 * lower-case form. The app keys its badges and filters on the lower-case
 * form. Normalise once, at the edge, whichever build answers.
 */
function normalizeTask<T extends { runtime_type: string }>(task: T): T {
  return { ...task, runtime_type: String(task.runtime_type ?? "").toLowerCase() };
}

export class ManagementClient {
  private constructor() {}

  /**
   * Resolves once the daemon answers. Rejects with `ApiError`
   * (`DAEMON_UNREACHABLE`) while the daemon is not running or still starting,
   * so `useClient` keeps retrying until it is up.
   */
  static async create(): Promise<ManagementClient> {
    const client = new ManagementClient();
    await client.request("GET", "/api/v1/status");
    return client;
  }

  /**
   * Relay one request through the Rust host. A 204 / empty response resolves
   * to `undefined`; any failure rejects with `ApiError`.
   */
  private async request<T>(
    method: HttpMethod,
    path: string,
    body?: unknown
  ): Promise<T> {
    let result: unknown;
    try {
      result = await invoke<unknown>("mgmt_request", {
        method,
        path,
        body: body ?? null,
      });
    } catch (err) {
      throw toApiError(err);
    }
    return (result === null ? undefined : result) as T;
  }

  // --- daemon ---

  async status(): Promise<StatusResponse> {
    const resp = await this.request<StatusResponse>("GET", "/api/v1/status");
    return {
      ...resp,
      active_tasks: list(resp.active_tasks).map(normalizeTask),
      queued_tasks: list(resp.queued_tasks),
      failing_leafs: list(resp.failing_leafs),
    };
  }

  async pause(): Promise<void> {
    await this.request("POST", "/api/v1/daemon/pause");
  }

  async resume(): Promise<void> {
    await this.request("POST", "/api/v1/daemon/resume");
  }

  async metrics(): Promise<MetricsResponse> {
    return this.request("GET", "/api/v1/metrics");
  }

  /** Notices newer than `since` (omit for all retained notices). */
  async notices(since?: number): Promise<NoticesResponse> {
    const query = new URLSearchParams();
    if (since !== undefined) query.set("since", String(since));
    const resp = await this.request<NoticesResponse>(
      "GET",
      withQuery("/api/v1/notices", query)
    );
    return { notices: list(resp.notices), latest_id: resp.latest_id ?? 0 };
  }

  // --- heads and leafs ---

  /** Configured heads with their leafs, plus this machine's capabilities. */
  async headsAndMachine(): Promise<HeadsResponse> {
    const resp = await this.request<RawHeadsResponse>("GET", "/api/v1/heads");
    return {
      heads: list(resp.heads).map(normaliseHead),
      machine: normaliseMachine(resp.machine),
    };
  }

  async attachHead(req: AttachRequest): Promise<void> {
    await this.request("POST", "/api/v1/leafs/attach", req);
  }

  async detachHead(req: DetachRequest): Promise<void> {
    await this.request("POST", "/api/v1/leafs/detach", req);
  }

  // --- history, credit, results ---

  async history(params?: HistoryParams): Promise<HistoryResponse> {
    const query = new URLSearchParams();
    if (params?.cursor) query.set("cursor", params.cursor);
    if (params?.limit) query.set("limit", params.limit.toString());
    if (params?.leaf_id) query.set("leaf_id", params.leaf_id);
    if (params?.from) query.set("from", params.from);
    if (params?.to) query.set("to", params.to);
    const resp = await this.request<HistoryResponse>(
      "GET",
      withQuery("/api/v1/history", query)
    );
    return { ...resp, entries: list(resp.entries) };
  }

  async credit(): Promise<CreditSummary> {
    const resp = await this.request<CreditSummary>("GET", "/api/v1/credit");
    return {
      ...resp,
      by_leaf: list(resp.by_leaf),
      by_head: list(resp.by_head).map((h) =>
        h.work_status ? { ...h, work_status: { by_leaf: list(h.work_status.by_leaf) } } : h
      ),
    };
  }

  async results(): Promise<ResultsResponse> {
    const resp = await this.request<ResultsResponse>("GET", "/api/v1/results");
    return { results: list(resp.results) };
  }

  async resultData(workUnitId: string): Promise<Record<string, unknown>> {
    return this.request("GET", `/api/v1/results/${workUnitId}`);
  }

  // --- config ---

  async config(): Promise<ConfigResponse> {
    const resp = await this.request<RawConfigResponse>("GET", "/api/v1/config");
    return {
      ...resp,
      servers: list(resp.servers).map((s) => ({
        ...s,
        trusted_runtimes: list(s.trusted_runtimes),
      })),
    };
  }

  async updateConfig(partial: ConfigUpdate): Promise<ConfigUpdateResponse> {
    return this.request("PUT", "/api/v1/config", partial);
  }

  // --- identity ---

  async signChallenge(challengeHex: string): Promise<SignChallengeResponse> {
    return this.request("POST", "/api/v1/identity/sign", {
      challenge_hex: challengeHex,
    });
  }

  // --- tasks ---

  async suspendTask(workUnitId: string): Promise<void> {
    await this.request("POST", `/api/v1/tasks/${workUnitId}/suspend`);
  }

  async resumeTask(workUnitId: string): Promise<void> {
    await this.request("POST", `/api/v1/tasks/${workUnitId}/resume`);
  }

  async abortTask(workUnitId: string): Promise<void> {
    await this.request("POST", `/api/v1/tasks/${workUnitId}/abort`);
  }

  /** What would run together on this machine under the current settings. */
  async runPreview(): Promise<RunPreview> {
    const resp = await this.request<RunPreview>("GET", "/api/v1/run-preview");
    return {
      ...resp,
      alone: list(resp.alone).map((a) => ({ ...a, tasks: list(a.tasks) })),
      together: list(resp.together),
    };
  }

  /**
   * Stop a running task and run its unit again from the start with the
   * current settings. Rejects with a 409 while the task is still starting.
   */
  async restartTask(workUnitId: string): Promise<void> {
    await this.request("POST", `/api/v1/tasks/${workUnitId}/restart`);
  }

  async taskDetails(workUnitId: string): Promise<TaskDetail> {
    const detail = await this.request<TaskDetail>("GET", `/api/v1/tasks/${workUnitId}/details`);
    return normalizeTask(detail);
  }
}
