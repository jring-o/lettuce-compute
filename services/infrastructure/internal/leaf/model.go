package leaf

import (
	"encoding/json"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/types"
)

// LeafState represents the lifecycle state of a leaf.
type LeafState string

const (
	StateDraft       LeafState = "DRAFT"
	StateConfiguring LeafState = "CONFIGURING"
	StateActive      LeafState = "ACTIVE"
	StatePaused      LeafState = "PAUSED"
	StateCompleted   LeafState = "COMPLETED"
	StateArchived    LeafState = "ARCHIVED"
)

// TaskPattern represents the computational pattern of a leaf.
type TaskPattern string

const (
	PatternParameterSweep TaskPattern = "PARAMETER_SWEEP"
	PatternMapReduce      TaskPattern = "MAP_REDUCE"
	PatternMonteCarlo     TaskPattern = "MONTE_CARLO"
	PatternCustom         TaskPattern = "CUSTOM"
)

// LeafVisibility controls discoverability.
type LeafVisibility string

const (
	VisibilityPublic   LeafVisibility = "PUBLIC"
	VisibilityUnlisted LeafVisibility = "UNLISTED"
	VisibilityPrivate  LeafVisibility = "PRIVATE"
)

// ResultsVisibility is the per-leaf results-visibility policy (design §4.7).
// It governs who may view the leaf's RESULTS (output_data replay — the
// dashboard's visualization surfaces), which are leaf CONTENTS and therefore
// owner-only by default regardless of the leaf's catalog Visibility (design
// §1.3, BG-07). PUBLIC is the additive per-leaf opt-in those surfaces honor;
// it never overrides Visibility — a PRIVATE leaf stays hidden regardless.
type ResultsVisibility string

const (
	ResultsVisibilityOwnerOnly ResultsVisibility = "OWNER_ONLY"
	ResultsVisibilityPublic    ResultsVisibility = "PUBLIC"
)

// Runtime type constants.
const (
	RuntimeNative    = "NATIVE"
	RuntimeContainer = "CONTAINER"
	RuntimeWasm      = "WASM"
	RuntimeScript    = "SCRIPT"
)

// GPU type constants.
const (
	GPUTypeAny    = "ANY"
	GPUTypeNvidia = "NVIDIA"
	GPUTypeAMD    = "AMD"
	GPUTypeApple  = "APPLE"
	GPUTypeMetal  = "METAL"
	GPUTypeWebGPU = "WEBGPU"
)

// MaxSharedArtifactBytes is the head-side maximum declared byte size for a single
// shared artifact (64 GiB).
const MaxSharedArtifactBytes int64 = 64 * 1024 * 1024 * 1024

// SharedArtifact is a reusable file pinned with the execution configuration.
type SharedArtifact struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// Script language constants.
const (
	LangPython = "PYTHON"
	LangR      = "R"
	LangJulia  = "JULIA"
)

// Comparison mode constants.
const (
	ComparisonExact            = "EXACT"
	ComparisonNumericTolerance = "NUMERIC_TOLERANCE"
	ComparisonNone             = "NONE"
	ComparisonCustom           = "CUSTOM"
)

const MaxOutputSchemaBytes = 256 * 1024 // compact schema bytes

// Transfer strategy constants.
const (
	TransferInline            = "INLINE"
	TransferPlatformManaged   = "PLATFORM_MANAGED"
	TransferExternalReference = "EXTERNAL_REFERENCE"
)

// Aggregation format constants.
const (
	AggregationJSON    = "JSON"
	AggregationCSV     = "CSV"
	AggregationParquet = "PARQUET"
	AggregationCustom  = "CUSTOM"
)

// ExecutionConfig defines runtime type, binaries, resource limits.
type ExecutionConfig struct {
	Runtime  string            `json:"runtime"`
	Binaries map[string]string `json:"binaries,omitempty"`
	// BinaryChecksums maps each platform key in Binaries to the lowercase hex
	// SHA-256 of the artifact at that URL. Volunteers verify downloaded bytes
	// against this before execution. Required for every Binaries entry when
	// Runtime is NATIVE and for the "wasm" entry when Runtime is WASM.
	BinaryChecksums map[string]string `json:"binary_checksums,omitempty"`
	SharedArtifacts []SharedArtifact  `json:"shared_artifacts,omitempty"`
	Image           *string           `json:"image"`
	Dockerfile      *string           `json:"dockerfile"`
	Language        *string           `json:"language"`
	EntryPoint      *string           `json:"entry_point"`
	Dependencies    *string           `json:"dependencies"`
	GPURequired     bool              `json:"gpu_required"`
	GPUType         string            `json:"gpu_type"`
	// A leaf's VRAM requirement lives in ResourceRequirements.MinGPUVRAMMB, the
	// field dispatch gates on. There was a second, parallel min_vram_gb here that
	// nothing enforced; it was deleted in TB-20 after a leaf set the two
	// independently and the public catalog published the inert one. Any min_vram_gb
	// still present in a stored execution_config is ignored on read.
	NetworkAccess bool              `json:"network_access"`
	MaxMemoryMB   int               `json:"max_memory_mb"`
	MaxDiskMB     int               `json:"max_disk_mb"`
	MaxCPUSeconds int               `json:"max_cpu_seconds"`
	EnvVars       map[string]string `json:"env_vars,omitempty"`
	RscFpopsEst   float64           `json:"rsc_fpops_est,omitempty"` // estimated FP ops per work unit (for time estimates)
}

// ValidationConfig defines redundancy and comparison settings.
type ValidationConfig struct {
	RedundancyFactor    int      `json:"redundancy_factor"`
	AgreementThreshold  float64  `json:"agreement_threshold"`
	ComparisonMode      string   `json:"comparison_mode"`
	NumericTolerance    *float64 `json:"numeric_tolerance"`
	CustomComparatorRef *string  `json:"custom_comparator_ref"`
	MaxRetries          int      `json:"max_retries"`
	SpotCheckEnabled    bool     `json:"spot_check_enabled"`
	SpotCheckPercentage float64  `json:"spot_check_percentage"`

	// TargetCopies / MinQuorum split the conflated redundancy_factor (TODO #50):
	// target_copies is how many copies to dispatch concurrently; min_quorum is how many
	// agreeing results validate the unit. Invariant: 1 <= min_quorum <= target_copies.
	// Both omitempty with a 0 sentinel meaning "= redundancy_factor" — so a leaf that only
	// sets redundancy_factor behaves byte-for-byte as before (target == quorum ==
	// redundancy_factor). Setting target_copies > min_quorum lets a leaf over-dispatch and
	// validate at quorum without waiting for stragglers (removes the serial-reassignment
	// latency tail). redundancy_factor remains the back-compat alias for target == quorum.
	TargetCopies int `json:"target_copies,omitempty"`
	MinQuorum    int `json:"min_quorum,omitempty"`

	// MaxTotalCopies / MaxErrorCopies are the hard caps that bound a non-converging unit
	// (TODO #50, reconciling #40). Both 0 = the documented default:
	//   MaxTotalCopies 0 -> target_copies + a retry margin (the dead-letter ceiling,
	//                       previously only the inert per-WU column EffectiveMaxTotalCopies)
	//   MaxErrorCopies 0 -> unlimited (only MaxTotalCopies bounds errors, as today); when set
	//                       it must be >= target_copies (validation floor, design §4.9)
	// Stamped per-unit at generation; resolved through transition.RedundancyPolicy.
	// (max_success_copies was removed in migration 00025: a success ceiling had no coherent
	// semantics and was read by nothing — leaf create/update now rejects the key. Design §4.9.)
	MaxTotalCopies int `json:"max_total_copies,omitempty"`
	MaxErrorCopies int `json:"max_error_copies,omitempty"`

	// IgnoreFields lists output JSON field paths to EXCLUDE from result comparison —
	// volatile provenance like a wall-clock "compute_time_ms" that legitimately differs
	// run-to-run and would otherwise break agreement. A path matches a field iff it
	// equals the field's dotted path, or is a dot-boundary prefix of it (subtree match);
	// inside arrays the index is elided, so "fights.compute_time_ms" drops that key from
	// every element. Honored by EXACT (the comparison checksum is recomputed from the
	// stored output with these fields stripped + keys sorted) and by NUMERIC_TOLERANCE.
	// Requires INLINE output (the head must have the bytes); ignored for EXTERNAL_REFERENCE.
	IgnoreFields []string `json:"ignore_fields,omitempty"`
	// CompareFields, when non-empty, RESTRICTS NUMERIC_TOLERANCE comparison to exactly
	// these output JSON field paths (numeric leaves compared within numeric_tolerance,
	// non-numeric leaves compared for equality). Use it to verify only aggregate science
	// (e.g. ["a_win_rate","knockout_rate","mean_duration_s"]) on a chaotic sim whose raw
	// per-fight trajectories legitimately diverge across volunteers. Empty = compare all
	// numeric leaves (minus IgnoreFields). No effect on EXACT.
	CompareFields []string `json:"compare_fields,omitempty"`
	// CompareAllFields is the explicit determinism assertion for NUMERIC_TOLERANCE
	// (PB-36): "every field of my output is deterministic — compare all of them within
	// numeric_tolerance." It satisfies the redundant-leaf comparison-scoping gate
	// without naming any field, for leaves whose output carries no runtime metadata at
	// all. It is an ASSERTION, not a scope: setting it alongside compare_fields or
	// ignore_fields is rejected (a field list contradicts "all fields"), and it is
	// rejected outside NUMERIC_TOLERANCE (EXACT with no ignore_fields already compares
	// the whole output by checksum, so the knob would be vestigial there).
	CompareAllFields bool `json:"compare_all_fields,omitempty"`
	// HomogeneousRedundancy, when true, pins every copy of a work unit to volunteers of a
	// single hardware class (CPU vendor + OS + arch), so bit-for-bit agreement is
	// achievable even for engines that are not portably deterministic. See dispatch.
	HomogeneousRedundancy bool `json:"homogeneous_redundancy,omitempty"`

	// AllowExternalOutput permits a volunteer to submit a result as an external
	// reference (output_data_url) instead of inline bytes. A reference is held out of
	// validation while the head fetches the URL and hashes the served bytes itself
	// (design doc §10; requires the head-wide LETTUCE_HEAD_CONTENT_FETCH_ENABLED knob
	// — with it off, references are refused at submit even for opted-in leaves). The
	// opt-in stays required because an external reference is an operator-visible
	// external dependency with real fetch cost. Off by default. Requires a non-empty
	// ExternalOutputHosts allowlist and is rejected on NUMERIC_TOLERANCE leaves (ref
	// bytes are hashed and discarded, so numeric comparison is impossible).
	AllowExternalOutput bool `json:"allow_external_output,omitempty"`
	// ExternalOutputHosts is the leaf's URL host allowlist for external output
	// references (D10): a submitted output_data_url must be https, without userinfo,
	// on port 443, and its lowercased host must EXACTLY match an entry here —
	// checked at submit and re-checked at fetch time against the CURRENT config.
	// Entries are bare lowercase FQDNs (no scheme/port/path/wildcard/IP); 1-16
	// entries; required non-empty when AllowExternalOutput is set, refused when it
	// is not (no vestigial config).
	ExternalOutputHosts []string `json:"external_output_hosts,omitempty"`

	// MinTrustedCorroborators is the per-leaf trust-gate override: how many DISTINCT
	// trusted subjects the agreeing group must contain to validate. 0 = inherit the head
	// default (the gate itself is enabled head-wide by config; this only overrides K).
	MinTrustedCorroborators int `json:"min_trusted_corroborators,omitempty"`
	// TrustFloor is the per-leaf trust-floor override: the snapshot score at or above
	// which a subject counts as trusted. 0 = inherit the head default. TIGHTEN-ONLY:
	// the effective floor is max(this, head default) — a leaf may demand a higher
	// floor, never redefine the head's trust currency downward.
	TrustFloor int `json:"trust_floor,omitempty"`

	// AuditRate is the per-leaf post-hoc result-audit sampling override, a fraction
	// in [0, 1]. 0 = no override. RAISE-ONLY: the effective rate is
	// max(this, head default) — leaf creation is self-service and the leaf owner is
	// the threat model's primary adversary, so a leaf can volunteer for MORE
	// scrutiny but never dodge the head's sampling floor.
	AuditRate float64 `json:"audit_rate,omitempty"`

	// OutputSchema checks each inline submission before comparison. It is
	// optional for exact and numeric comparisons and required for NONE.
	OutputSchema   json.RawMessage `json:"output_schema,omitempty"`
}

// EffectiveTargetCopies resolves the target_copies 0 sentinel (TODO #50): the configured
// target_copies if set, else redundancy_factor (floored at 1). This is the leaf-config
// layer of the resolution; transition.ResolvePolicy layers the per-unit stamp on top.
func (c ValidationConfig) EffectiveTargetCopies() int {
	if c.TargetCopies > 0 {
		return c.TargetCopies
	}
	if c.RedundancyFactor < 1 {
		return 1
	}
	return c.RedundancyFactor
}

// EffectiveMinQuorum resolves the min_quorum 0 sentinel (TODO #50): the configured
// min_quorum if set, else redundancy_factor (floored at 1, and defensively clamped to not
// exceed the effective target — the validator rejects min_quorum > target_copies up front).
func (c ValidationConfig) EffectiveMinQuorum() int {
	q := c.MinQuorum
	if q <= 0 {
		q = c.RedundancyFactor
	}
	if q < 1 {
		q = 1
	}
	if t := c.EffectiveTargetCopies(); q > t {
		q = t
	}
	return q
}

// FaultToleranceConfig defines deadline-based reassignment settings.
type FaultToleranceConfig struct {
	// HeartbeatIntervalSeconds and MissedHeartbeatsThreshold are DEPRECATED and
	// INERT: v0.3.0 removed per-task heartbeats in favour of deadline-based
	// reassignment (the StartWork-stamped reclaim deadline). They are no longer
	// required, range-checked, or read by any liveness logic. The fields are
	// retained only so older callers that still send them do not break; new
	// callers should omit them.
	HeartbeatIntervalSeconds  int `json:"heartbeat_interval_seconds"`
	MissedHeartbeatsThreshold int `json:"missed_heartbeats_threshold"`
	// DeadlineSeconds is the leaf's own per-work-unit deadline in seconds. When set
	// (> 0) it is the deadline every unit of this leaf is stamped with; omitted (or
	// null) means the leaf sets none and its units get the head's default deadline
	// (head.default_deadline_seconds, 6h unless the operator changes it). Those are
	// the only two sources: a unit always carries a positive deadline, which the
	// volunteer enforces as an execution timeout from run start and the head
	// enforces by expiring the copy, so no unit runs without one.
	//
	// The retired deadline_multiplier and no_deadline keys are no longer fields
	// here; a config update that still sends them is translated onto this field by
	// TranslateRetiredDeadlineKeys.
	DeadlineSeconds           *int  `json:"deadline_seconds,omitempty"`
	MaxReassignments          int   `json:"max_reassignments"`
	CheckpointingEnabled      bool  `json:"checkpointing_enabled"`
	CheckpointIntervalSeconds *int  `json:"checkpoint_interval_seconds"`
	MaxCheckpointSizeBytes    int64 `json:"max_checkpoint_size_bytes"`
}

// BuiltinDefaultDeadlineSeconds is the head's default work-unit deadline (6h) when
// the operator has not set head.default_deadline_seconds. It mirrors
// config.defaultDefaultDeadlineSeconds.
const BuiltinDefaultDeadlineSeconds = 21600

// headDefaultDeadlineSeconds is the deadline stamped on a unit whose leaf sets no
// deadline_seconds. main.go sets it once at startup from
// head.default_deadline_seconds via SetHeadDefaultDeadlineSeconds, before any
// generation path runs (eager HTTP generation, the lazy generation manager and
// custom bulk upload are all wired afterwards), so no synchronization is needed.
var headDefaultDeadlineSeconds = BuiltinDefaultDeadlineSeconds

// SetHeadDefaultDeadlineSeconds sets the head's default work-unit deadline, the
// one a unit gets when its leaf sets no deadline_seconds. A non-positive value
// leaves the current default in place. Call it before serving any generation
// request.
func SetHeadDefaultDeadlineSeconds(seconds int) {
	if seconds > 0 {
		headDefaultDeadlineSeconds = seconds
	}
}

// HeadDefaultDeadlineSeconds returns the head's default work-unit deadline.
func HeadDefaultDeadlineSeconds() int {
	return headDefaultDeadlineSeconds
}

// Deadline sources reported by DeadlineSource.
const (
	DeadlineSourceLeaf        = "leaf"
	DeadlineSourceHeadDefault = "head_default"
)

// ResolveDeadlineSeconds returns the deadline a work unit of this leaf is stamped
// with: the leaf's deadline_seconds when set (> 0), else the head's default. There
// is no other source.
func (c FaultToleranceConfig) ResolveDeadlineSeconds() int {
	if c.hasLeafDeadline() {
		return *c.DeadlineSeconds
	}
	return headDefaultDeadlineSeconds
}

// DeadlineSource reports where ResolveDeadlineSeconds takes the deadline from:
// DeadlineSourceLeaf or DeadlineSourceHeadDefault.
func (c FaultToleranceConfig) DeadlineSource() string {
	if c.hasLeafDeadline() {
		return DeadlineSourceLeaf
	}
	return DeadlineSourceHeadDefault
}

func (c FaultToleranceConfig) hasLeafDeadline() bool {
	return c.DeadlineSeconds != nil && *c.DeadlineSeconds > 0
}

// Generation mode constants.
const (
	GenerationModeEager = "eager"
	GenerationModeLazy  = "lazy"
)

// DataConfig defines data transfer and splitting settings.
type DataConfig struct {
	TransferStrategy   string         `json:"transfer_strategy"`
	StorageBucket      *string        `json:"storage_bucket"`
	ExternalBaseURL    *string        `json:"external_base_url"`
	SplittingStrategy  *string        `json:"splitting_strategy"`
	SplittingConfig    map[string]any `json:"splitting_config,omitempty"`
	AggregationFormat  string         `json:"aggregation_format"`
	AggregationConfig  map[string]any `json:"aggregation_config,omitempty"`
	MaxInputSizeBytes  int64          `json:"max_input_size_bytes"`
	MaxOutputSizeBytes int64          `json:"max_output_size_bytes"`
	GenerationMode     string         `json:"generation_mode"`
	LazyThreshold      int            `json:"lazy_threshold"`
	LazyBatchSize      int            `json:"lazy_batch_size"`
}

// CreditConfig defines credit calculation parameters.
type CreditConfig struct {
	CreditPerValidatedWorkUnit float64 `json:"credit_per_validated_work_unit"`
}

// HealthConfig defines configurable health metric alert thresholds.
type HealthConfig struct {
	ContributionFlowAlertHours  int     `json:"contribution_flow_alert_hours"`  // default: 48
	WorkAvailabilityAlertRatio  float64 `json:"work_availability_alert_ratio"`  // default: 0.1
	VolunteerActivityAlertCount int     `json:"volunteer_activity_alert_count"` // default: 0
}

// DefaultHealthConfig returns the default health thresholds.
func DefaultHealthConfig() HealthConfig {
	return HealthConfig{
		ContributionFlowAlertHours:  48,
		WorkAvailabilityAlertRatio:  0.1,
		VolunteerActivityAlertCount: 0,
	}
}

// ResourceRequirements defines minimum volunteer hardware.
type ResourceRequirements struct {
	MinCPUCores int `json:"min_cpu_cores"`
	// MaxCPUCores is the most cores one unit can use. MinCPUCores stays the
	// dispatch gate; a volunteer's client grants each task a figure between the
	// two, holds it there and tells the task (LETTUCE_CPU_LIMIT). 0 means the
	// leaf declares none: its units get exactly MinCPUCores (ResolveMaxCPUCores).
	MaxCPUCores int `json:"max_cpu_cores"`
	// Memory has no separate minimum: it is governed solely by
	// ExecutionConfig.MaxMemoryMB (the container limit), which is also what the
	// scheduler matches against — a single memory bound for the whole task.
	MinDiskMB            int     `json:"min_disk_mb"`
	MinGPUVRAMMB         int     `json:"min_gpu_vram_mb"`
	GPURequired          bool    `json:"gpu_required"`
	GPUComputeCapability *string `json:"gpu_compute_capability"`
	MinBandwidthMbps     int     `json:"min_bandwidth_mbps"`
}

// ResolveMaxCPUCores is the most cores one unit of the leaf is granted: the
// declared MaxCPUCores, or MinCPUCores when the leaf declares none (or less).
func (r ResourceRequirements) ResolveMaxCPUCores() int {
	if r.MaxCPUCores > r.MinCPUCores {
		return r.MaxCPUCores
	}
	return r.MinCPUCores
}

// Leaf is a computation within a head (server) — the fundamental entity of Lettuce.
type Leaf struct {
	ID                   types.ID             `json:"id"`
	Name                 string               `json:"name"`
	Slug                 string               `json:"slug"`
	Description          string               `json:"description"`
	ResearchArea         []string             `json:"research_area"`
	CreatorID            *types.ID            `json:"creator_id"`
	CreatorPublicKey     []byte               `json:"creator_public_key,omitempty"`
	State                LeafState            `json:"state"`
	TaskPattern          TaskPattern          `json:"task_pattern"`
	ExecutionConfig      ExecutionConfig      `json:"execution_config"`
	ValidationConfig     ValidationConfig     `json:"validation_config"`
	FaultToleranceConfig FaultToleranceConfig `json:"fault_tolerance_config"`
	DataConfig           DataConfig           `json:"data_config"`
	CreditConfig         CreditConfig         `json:"credit_config"`
	ResourceRequirements ResourceRequirements `json:"resource_requirements"`
	HealthConfig         HealthConfig         `json:"health_config"`
	IsOngoing            bool                 `json:"is_ongoing"`
	Visibility           LeafVisibility       `json:"visibility"`
	// ResultsVisibility is the per-leaf public-visualization opt-in (design
	// §4.7): OWNER_ONLY (the database default) keeps results owner/admin-only;
	// PUBLIC opts this leaf's visualize page and replay results into anonymous
	// viewing. Set through the leaf-update API only — creation always starts
	// OWNER_ONLY, so publishing results is a separate, audited decision (TB-38).
	ResultsVisibility ResultsVisibility `json:"results_visibility"`
	StatsCacheSeconds int               `json:"stats_cache_seconds"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
	// CurrentArtifactVersionID points at the leaf_artifact_versions row this leaf
	// currently dispatches (TODO #38). Nil = no published version yet: the legacy
	// path, where assignments build from ExecutionConfig directly. Owned by
	// ArtifactVersionRepository.SetCurrentVersion; never written by Update.
	CurrentArtifactVersionID *types.ID `json:"current_artifact_version_id,omitempty"`
	// GenerationCursor is the durable lazy-generation cursor for this leaf (design
	// §4.8, BG-22c): how far generation has advanced into the declared parameter
	// space (seed/combination offset, total generated, exhaustion). It is scanned
	// from the dedicated leafs.generation_cursor jsonb column (migration 00026) and
	// is written ONLY by the generation path's guarded, optimistic cursor advance —
	// never by Update. An empty/zero value ({} or nil) means "not yet generated".
	// Held opaque here (the generate package owns its schema) so an owner config
	// edit cannot roll it back.
	GenerationCursor json.RawMessage `json:"generation_cursor,omitempty"`
}

// SortField specifies which column to sort by.
type SortField string

const (
	SortCreatedAt SortField = "created_at"
	SortUpdatedAt SortField = "updated_at"
	SortName      SortField = "name"
)

// SortOrder specifies ascending or descending.
type SortOrder string

const (
	OrderAsc  SortOrder = "ASC"
	OrderDesc SortOrder = "DESC"
)

// LeafListFilters controls filtering, sorting, and searching for List queries.
type LeafListFilters struct {
	State        *LeafState      `json:"state,omitempty"`
	CreatorID    *types.ID       `json:"creator_id,omitempty"`
	Visibility   *LeafVisibility `json:"visibility,omitempty"`
	ResearchArea *string         `json:"research_area,omitempty"`
	Search       *string         `json:"search,omitempty"`
	Sort         SortField       `json:"sort"`
	Order        SortOrder       `json:"order"`
}
