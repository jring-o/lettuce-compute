package leaf

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/apierror"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

func assertValidationResult(t *testing.T, err *apierror.APIError, wantErr bool, errMsg string) {
	t.Helper()
	if wantErr && err == nil {
		t.Fatal("expected error, got nil")
	}
	if !wantErr && err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wantErr && err != nil && errMsg != "" {
		if !strings.Contains(strings.ToLower(err.Message), strings.ToLower(errMsg)) {
			t.Errorf("error message %q should contain %q", err.Message, errMsg)
		}
	}
}

// --- Metadata Validation Tests ---

func TestValidateMetadata(t *testing.T) {
	validID := types.NewID()

	validProject := func() *Leaf {
		return &Leaf{
			Name:        "Test Project",
			Description: "A valid leaf description for testing purposes.",
			TaskPattern: PatternParameterSweep,
			Visibility:  VisibilityPrivate,
			CreatorID:   &validID,
		}
	}

	tests := []struct {
		name    string
		modify  func(p *Leaf)
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid project",
			modify:  func(p *Leaf) {},
			wantErr: false,
		},
		{
			name:    "valid public project with research area",
			modify:  func(p *Leaf) { p.Visibility = VisibilityPublic; p.ResearchArea = []string{"biology"} },
			wantErr: false,
		},
		{
			name:    "valid project with creator public key",
			modify:  func(p *Leaf) { p.CreatorID = nil; p.CreatorPublicKey = []byte("some-key-bytes") },
			wantErr: false,
		},
		{
			name:    "name too short",
			modify:  func(p *Leaf) { p.Name = "ab" },
			wantErr: true,
			errMsg:  "name",
		},
		{
			name:    "name too long",
			modify:  func(p *Leaf) { p.Name = strings.Repeat("a", 101) },
			wantErr: true,
			errMsg:  "name",
		},
		{
			name:    "description too short",
			modify:  func(p *Leaf) { p.Description = "short" },
			wantErr: true,
			errMsg:  "description",
		},
		{
			name:    "description too long",
			modify:  func(p *Leaf) { p.Description = strings.Repeat("a", 10001) },
			wantErr: true,
			errMsg:  "description",
		},
		{
			name:    "research area empty when public",
			modify:  func(p *Leaf) { p.Visibility = VisibilityPublic; p.ResearchArea = nil },
			wantErr: true,
			errMsg:  "research_area",
		},
		{
			name:    "supported task pattern MAP_REDUCE",
			modify:  func(p *Leaf) { p.TaskPattern = PatternMapReduce },
			wantErr: false,
		},
		{
			name:    "supported task pattern MONTE_CARLO",
			modify:  func(p *Leaf) { p.TaskPattern = PatternMonteCarlo },
			wantErr: false,
		},
		{
			name:    "supported task pattern CUSTOM",
			modify:  func(p *Leaf) { p.TaskPattern = PatternCustom },
			wantErr: false,
		},
		{
			name:    "invalid task pattern",
			modify:  func(p *Leaf) { p.TaskPattern = "INVALID" },
			wantErr: true,
			errMsg:  "task_pattern",
		},
		{
			name:    "invalid visibility",
			modify:  func(p *Leaf) { p.Visibility = "INVALID" },
			wantErr: true,
			errMsg:  "visibility",
		},
		{
			name: "both creator_id and creator_public_key set",
			modify: func(p *Leaf) {
				p.CreatorID = &validID
				p.CreatorPublicKey = []byte("some-key")
			},
			wantErr: true,
			errMsg:  "mutually exclusive",
		},
		{
			name:    "neither creator_id nor creator_public_key set",
			modify:  func(p *Leaf) { p.CreatorID = nil; p.CreatorPublicKey = nil },
			wantErr: true,
			errMsg:  "creator",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validProject()
			tt.modify(p)
			err := ValidateMetadata(p)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// --- ExecutionConfig Validation Tests ---

func TestValidateExecutionConfig(t *testing.T) {
	validConfig := func() *ExecutionConfig {
		return &ExecutionConfig{
			Runtime:         "NATIVE",
			Binaries:        map[string]string{"linux_amd64": "https://example.com/bin"},
			BinaryChecksums: map[string]string{"linux_amd64": "0000000000000000000000000000000000000000000000000000000000000000"},
			GPURequired:     false,
			GPUType:         "ANY",
			MaxMemoryMB:     4096,
			MaxDiskMB:       10240,
			MaxCPUSeconds:   86400,
		}
	}

	tests := []struct {
		name    string
		modify  func(c *ExecutionConfig)
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid native config",
			modify:  func(c *ExecutionConfig) {},
			wantErr: false,
		},
		{
			name:    "missing runtime",
			modify:  func(c *ExecutionConfig) { c.Runtime = "" },
			wantErr: true,
			errMsg:  "runtime",
		},
		{
			name: "valid container with image",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "nginx:latest"
				c.Image = &img
			},
			wantErr: false,
		},
		{
			name: "valid container with dockerfile",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				df := "storage://dockerfiles/my-project"
				c.Dockerfile = &df
			},
			wantErr: false,
		},
		{
			name: "container without image or dockerfile",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
			},
			wantErr: true,
			errMsg:  "image or dockerfile",
		},
		{
			name: "container with invalid OCI image reference",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "INVALID IMAGE!"
				c.Image = &img
			},
			wantErr: true,
			errMsg:  "OCI image reference",
		},
		{
			name: "container with valid registry image",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "registry.io/org/repo:v1"
				c.Image = &img
			},
			wantErr: false,
		},
		{
			name: "container with digest reference",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "repo@sha256:a3ed95caeb02ffe68cdd9fd84406680ae93d633cb16422d00e8a7c22955b46d4"
				c.Image = &img
			},
			wantErr: false,
		},
		{
			name: "GPU with native runtime",
			modify: func(c *ExecutionConfig) {
				c.GPURequired = true
				c.GPUType = "NVIDIA"
			},
			wantErr: false,
		},
		{
			name: "GPU with container runtime valid",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "nvidia/cuda:12.0-base"
				c.Image = &img
				c.GPURequired = true
				c.GPUType = "NVIDIA"
			},
			wantErr: false,
		},
		{
			name: "GPU with empty gpu_type valid (defaults applied separately)",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "myimage:latest"
				c.Image = &img
				c.GPURequired = true
				c.GPUType = ""
			},
			wantErr: false,
		},
		// The VRAM requirement no longer lives in ExecutionConfig at all (TB-20):
		// min_vram_gb was a parallel, unenforced copy of
		// resource_requirements.min_gpu_vram_mb. Its validation moved with it —
		// see TestValidateResourceRequirements_VRAMWholeGiB.
		{
			name: "GPU with AMD type valid",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "rocm/pytorch:latest"
				c.Image = &img
				c.GPURequired = true
				c.GPUType = "AMD"
			},
			wantErr: false,
		},
		{
			name: "valid WASM leaf",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"wasm": strings.Repeat("a", 64)}
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
			},
			wantErr: false,
		},
		{
			name:    "unsupported runtime script",
			modify:  func(c *ExecutionConfig) { c.Runtime = "SCRIPT" },
			wantErr: true,
			errMsg:  "not yet supported",
		},
		{
			name:    "invalid runtime value",
			modify:  func(c *ExecutionConfig) { c.Runtime = "invalid" },
			wantErr: true,
			errMsg:  "runtime",
		},
		{
			name:    "missing binaries for native",
			modify:  func(c *ExecutionConfig) { c.Binaries = nil },
			wantErr: true,
			errMsg:  "binaries",
		},
		{
			name:    "empty binaries map for native",
			modify:  func(c *ExecutionConfig) { c.Binaries = map[string]string{} },
			wantErr: true,
			errMsg:  "binaries",
		},
		// --- Native binary checksum (C2) validation tests ---
		{
			name:    "native missing checksum rejected",
			modify:  func(c *ExecutionConfig) { c.BinaryChecksums = nil },
			wantErr: true,
			errMsg:  "binary_checksums",
		},
		{
			name: "native checksum missing for one platform rejected",
			modify: func(c *ExecutionConfig) {
				c.Binaries = map[string]string{
					"linux_amd64":  "https://example.com/bin-amd64",
					"darwin_arm64": "https://example.com/bin-arm64",
				}
				// Only one of the two platforms has a checksum.
				c.BinaryChecksums = map[string]string{
					"linux_amd64": "0000000000000000000000000000000000000000000000000000000000000000",
				}
			},
			wantErr: true,
			errMsg:  "binary_checksums",
		},
		{
			name: "native checksum malformed (too short) rejected",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"linux_amd64": "deadbeef"}
			},
			wantErr: true,
			errMsg:  "64-character lowercase hex",
		},
		{
			name: "native checksum malformed (uppercase) rejected",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"linux_amd64": "ABCDEF0000000000000000000000000000000000000000000000000000000000"}
			},
			wantErr: true,
			errMsg:  "64-character lowercase hex",
		},
		{
			name: "native with valid checksums for all platforms",
			modify: func(c *ExecutionConfig) {
				c.Binaries = map[string]string{
					"linux_amd64":  "https://example.com/bin-amd64",
					"darwin_arm64": "https://example.com/bin-arm64",
				}
				c.BinaryChecksums = map[string]string{
					"linux_amd64":  "0000000000000000000000000000000000000000000000000000000000000000",
					"darwin_arm64": "1111111111111111111111111111111111111111111111111111111111111111",
				}
			},
			wantErr: false,
		},
		{
			name: "wasm with malformed checksum rejected",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.BinaryChecksums = map[string]string{"wasm": "not-hex"}
			},
			wantErr: true,
			errMsg:  "64-character lowercase hex",
		},
		{
			name: "wasm without checksum rejected",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.BinaryChecksums = nil
			},
			wantErr: true,
			errMsg:  `binary_checksums["wasm"] is required`,
		},
		{
			name: "shader checksum cannot replace module checksum",
			modify: func(c *ExecutionConfig) {
				c.Runtime = RuntimeWasm
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm", "wgsl": "https://example.com/shader.wgsl"}
				c.BinaryChecksums = map[string]string{"wgsl": strings.Repeat("b", 64)}
			},
			wantErr: true,
			errMsg:  `binary_checksums["wasm"] is required`,
		},
		{
			name: "invalid gpu_type",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "myimage:latest"
				c.Image = &img
				c.GPURequired = true
				c.GPUType = "intel"
			},
			wantErr: true,
			errMsg:  "gpu_type",
		},
		{
			name:    "invalid gpu_type with native",
			modify:  func(c *ExecutionConfig) { c.GPURequired = true; c.GPUType = "WEBGPU" },
			wantErr: true,
			errMsg:  "native gpu_type",
		},
		{
			name:    "max_memory_mb zero",
			modify:  func(c *ExecutionConfig) { c.MaxMemoryMB = 0 },
			wantErr: true,
			errMsg:  "max_memory_mb",
		},
		{
			name:    "max_disk_mb zero",
			modify:  func(c *ExecutionConfig) { c.MaxDiskMB = 0 },
			wantErr: true,
			errMsg:  "max_disk_mb",
		},
		{
			name:    "max_cpu_seconds zero",
			modify:  func(c *ExecutionConfig) { c.MaxCPUSeconds = 0 },
			wantErr: true,
			errMsg:  "max_cpu_seconds",
		},
		// --- WASM-specific validation tests ---
		{
			name: "WASM missing binaries[wasm]",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{}
			},
			wantErr: true,
			errMsg:  "binaries[\"wasm\"]",
		},
		{
			name: "WASM binaries[wasm] not ending in .wasm",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.js"}
			},
			wantErr: true,
			errMsg:  "must end in .wasm",
		},
		{
			name: "WASM with image set",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				img := "nginx:latest"
				c.Image = &img
			},
			wantErr: true,
			errMsg:  "image must be empty",
		},
		{
			name: "WASM with dockerfile set",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				df := "storage://dockerfiles/my-project"
				c.Dockerfile = &df
			},
			wantErr: true,
			errMsg:  "dockerfile must be empty",
		},
		{
			name: "WASM with language set",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				lang := "PYTHON"
				c.Language = &lang
			},
			wantErr: true,
			errMsg:  "language must be empty",
		},
		{
			name: "WASM with entry_point set",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				ep := "main.py"
				c.EntryPoint = &ep
			},
			wantErr: true,
			errMsg:  "entry_point must be empty",
		},
		{
			name: "WASM with dependencies set",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				deps := "requirements.txt"
				c.Dependencies = &deps
			},
			wantErr: true,
			errMsg:  "dependencies must be empty",
		},
		{
			name: "WASM with nil binaries map",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = nil
			},
			wantErr: true,
			errMsg:  "binaries[\"wasm\"]",
		},
		{
			name: "WASM with gpu_required and empty gpu_type valid",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"wasm": strings.Repeat("a", 64)}
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.GPURequired = true
				c.GPUType = ""
			},
			wantErr: false,
		},
		{
			name: "WASM with network_access true",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.NetworkAccess = true
			},
			wantErr: true,
			errMsg:  "network_access must be false",
		},
		{
			name: "WASM with gpu_required and gpu_type WEBGPU",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"wasm": strings.Repeat("a", 64)}
				c.Runtime = "WASM"
				c.Binaries = map[string]string{
					"wasm": "https://example.com/compute.wasm",
					"wgsl": "https://example.com/shader.wgsl",
				}
				c.GPURequired = true
				c.GPUType = "WEBGPU"
			},
			wantErr: false,
		},
		{
			name: "WASM with gpu_required and gpu_type NVIDIA rejected",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.GPURequired = true
				c.GPUType = "NVIDIA"
			},
			wantErr: true,
			errMsg:  "WASM leafs only support gpu_type WEBGPU or ANY",
		},
		{
			name: "WASM with gpu_required and gpu_type AMD rejected",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.GPURequired = true
				c.GPUType = "AMD"
			},
			wantErr: true,
			errMsg:  "WASM leafs only support gpu_type WEBGPU or ANY",
		},
		{
			name: "WASM with gpu_required and gpu_type ANY valid",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"wasm": strings.Repeat("a", 64)}
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.GPURequired = true
				c.GPUType = "ANY"
			},
			wantErr: false,
		},
		{
			name: "WASM with MaxMemoryMB > 4096 passes (warn only)",
			modify: func(c *ExecutionConfig) {
				c.BinaryChecksums = map[string]string{"wasm": strings.Repeat("a", 64)}
				c.Runtime = "WASM"
				c.Binaries = map[string]string{"wasm": "https://example.com/compute.wasm"}
				c.MaxMemoryMB = 8192
			},
			wantErr: false,
		},
		{
			name: "WEBGPU gpu_type accepted for container runtime too",
			modify: func(c *ExecutionConfig) {
				c.Runtime = "CONTAINER"
				c.Binaries = nil
				img := "myimage:latest"
				c.Image = &img
				c.GPURequired = true
				c.GPUType = "WEBGPU"
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.modify(c)
			err := ValidateExecutionConfig(c)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// --- ValidationConfig Tests ---

func TestValidateValidationConfig(t *testing.T) {
	validConfig := func() *ValidationConfig {
		return &ValidationConfig{
			RedundancyFactor:   2,
			AgreementThreshold: 1.0,
			ComparisonMode:     "EXACT",
			MaxRetries:         3,
		}
	}

	tolerance := 0.001
	zeroTolerance := 0.0
	comparatorRef := "custom-comparator-v1"

	tests := []struct {
		name    string
		modify  func(c *ValidationConfig)
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid defaults",
			modify:  func(c *ValidationConfig) {},
			wantErr: false,
		},
		{
			name:    "redundancy_factor zero",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 0 },
			wantErr: true,
			errMsg:  "redundancy_factor",
		},
		{
			name:    "redundancy_factor high value accepted (no upper bound)",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 50 },
			wantErr: false,
		},
		{
			name:    "agreement_threshold negative",
			modify:  func(c *ValidationConfig) { c.AgreementThreshold = -0.1 },
			wantErr: true,
			errMsg:  "agreement_threshold",
		},
		{
			name:    "agreement_threshold greater than 1",
			modify:  func(c *ValidationConfig) { c.AgreementThreshold = 1.1 },
			wantErr: true,
			errMsg:  "agreement_threshold",
		},
		{
			name:    "agreement_threshold 0.5 rejected on redundant leaf",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 2; c.AgreementThreshold = 0.5 },
			wantErr: true,
			errMsg:  "greater than 0.5",
		},
		{
			name:    "agreement_threshold 0.4 rejected on redundant leaf",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 3; c.AgreementThreshold = 0.4 },
			wantErr: true,
			errMsg:  "greater than 0.5",
		},
		{
			name:    "agreement_threshold just above 0.5 ok on redundant leaf",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 2; c.AgreementThreshold = 0.51 },
			wantErr: false,
		},
		{
			name:    "agreement_threshold 0.5 allowed on single-copy leaf",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 1; c.AgreementThreshold = 0.5 },
			wantErr: false,
		},
		{
			name:    "agreement_threshold 0 sentinel accepted on redundant leaf (coerced to 1.0 by defaults)",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 2; c.AgreementThreshold = 0 },
			wantErr: false,
		},
		{
			name:    "invalid comparison_mode",
			modify:  func(c *ValidationConfig) { c.ComparisonMode = "fuzzy" },
			wantErr: true,
			errMsg:  "comparison_mode",
		},
		{
			name: "numeric_tolerance missing when mode is numeric_tolerance",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = nil
			},
			wantErr: true,
			errMsg:  "numeric_tolerance",
		},
		{
			name: "numeric_tolerance zero when mode is numeric_tolerance",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &zeroTolerance
			},
			wantErr: true,
			errMsg:  "numeric_tolerance",
		},
		{
			name: "valid numeric_tolerance config",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				// PB-10: a redundant NUMERIC_TOLERANCE leaf must scope its comparison.
				c.CompareFields = []string{"result"}
			},
			wantErr: false,
		},
		{
			// PB-10: the comparator flattens the whole output JSON, so an unscoped
			// redundant NUMERIC_TOLERANCE config makes honest volunteers disagree on
			// nondeterministic fields (timing metadata). Refused at configure.
			name: "numeric_tolerance without comparison scope rejected on redundant leaf",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				c.CompareFields = nil
				c.IgnoreFields = nil
			},
			wantErr: true,
			errMsg:  "requires comparison scoping",
		},
		{
			// PB-36: a leaf whose ENTIRE output is deterministic has no field to name;
			// compare_all_fields is the explicit whole-output assertion that satisfies
			// the scoping gate. Built via JSON exactly as the configure path receives it.
			name: "numeric_tolerance with compare_all_fields allowed on redundant leaf (explicit determinism opt-in)",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				if err := json.Unmarshal([]byte(`{"compare_all_fields": true}`), c); err != nil {
					panic(err)
				}
			},
			wantErr: false,
		},
		{
			// PB-36: compare_all_fields is an assertion, not a scope — combining it with
			// a field list is contradictory and refused.
			name: "compare_all_fields combined with compare_fields rejected",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				c.CompareFields = []string{"result"}
				if err := json.Unmarshal([]byte(`{"compare_all_fields": true}`), c); err != nil {
					panic(err)
				}
			},
			wantErr: true,
			errMsg:  "cannot be combined",
		},
		{
			name: "compare_all_fields combined with ignore_fields rejected",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				c.IgnoreFields = []string{"compute_time_ms"}
				if err := json.Unmarshal([]byte(`{"compare_all_fields": true}`), c); err != nil {
					panic(err)
				}
			},
			wantErr: true,
			errMsg:  "cannot be combined",
		},
		{
			// PB-36: on EXACT the knob would be vestigial (an unscoped EXACT leaf already
			// compares the whole output by checksum), so it is refused, not ignored.
			name: "compare_all_fields rejected outside NUMERIC_TOLERANCE",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "EXACT"
				if err := json.Unmarshal([]byte(`{"compare_all_fields": true}`), c); err != nil {
					panic(err)
				}
			},
			wantErr: true,
			errMsg:  "only valid when comparison_mode is NUMERIC_TOLERANCE",
		},
		{
			// PB-10 control: a SINGLE-copy NUMERIC_TOLERANCE leaf (no spot-check) never
			// compares two results, so no scoping is demanded.
			name: "numeric_tolerance without scope allowed on single-copy leaf",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				c.RedundancyFactor = 1
				c.AgreementThreshold = 1.0
			},
			wantErr: false,
		},
		{
			// PB-10: ignore_fields alone is a valid scoping choice too.
			name: "numeric_tolerance with ignore_fields allowed on redundant leaf",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "NUMERIC_TOLERANCE"
				c.NumericTolerance = &tolerance
				c.IgnoreFields = []string{"compute_time_ms"}
			},
			wantErr: false,
		},
		{
			name: "custom mode rejected as not yet supported",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "CUSTOM"
				c.CustomComparatorRef = nil
			},
			wantErr: true,
			errMsg:  "not yet supported",
		},
		{
			name: "custom mode rejected even with comparator ref",
			modify: func(c *ValidationConfig) {
				c.ComparisonMode = "CUSTOM"
				c.CustomComparatorRef = &comparatorRef
			},
			wantErr: true,
			errMsg:  "not yet supported",
		},
		{
			name:    "max_retries zero",
			modify:  func(c *ValidationConfig) { c.MaxRetries = 0 },
			wantErr: true,
			errMsg:  "max_retries",
		},
		// Target/quorum split + caps (TODO #50)
		{
			name:    "target_copies set alone (quorum derives from redundancy_factor) ok",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 2; c.TargetCopies = 3 },
			wantErr: false,
		},
		{
			name:    "target_copies > min_quorum ok (over-dispatch, validate at quorum)",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MinQuorum = 2 },
			wantErr: false,
		},
		{
			name:    "min_quorum equals target_copies ok",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 2; c.MinQuorum = 2 },
			wantErr: false,
		},
		{
			name:    "min_quorum greater than target_copies rejected",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 2; c.MinQuorum = 3 },
			wantErr: true,
			errMsg:  "min_quorum must be less than or equal to target_copies",
		},
		{
			name:    "min_quorum greater than derived target (redundancy_factor) rejected",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 2; c.MinQuorum = 3 },
			wantErr: true,
			errMsg:  "min_quorum must be less than or equal to target_copies",
		},
		{
			name:    "max_total_copies below target rejected",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MaxTotalCopies = 2 },
			wantErr: true,
			errMsg:  "max_total_copies must be at least target_copies",
		},
		{
			name:    "max_total_copies at/above target ok",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MaxTotalCopies = 10 },
			wantErr: false,
		},
		{
			name:    "max_error_copies below target rejected",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MinQuorum = 2; c.MaxErrorCopies = 2 },
			wantErr: true,
			errMsg:  "max_error_copies must be at least target_copies",
		},
		{
			name:    "max_error_copies equal to target ok",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MinQuorum = 2; c.MaxErrorCopies = 3 },
			wantErr: false,
		},
		{
			name:    "max_error_copies above target ok",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MinQuorum = 2; c.MaxErrorCopies = 9 },
			wantErr: false,
		},
		{
			name:    "max_error_copies unset (0) ok — unlimited",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 3; c.MinQuorum = 2; c.MaxErrorCopies = 0 },
			wantErr: false,
		},
		{
			name:    "max_error_copies below derived target (redundancy_factor) rejected",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 3; c.MaxErrorCopies = 2 },
			wantErr: true,
			errMsg:  "max_error_copies must be at least target_copies",
		},
		{
			name:    "caps unset (0) ok — defaults",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 0; c.MinQuorum = 0; c.MaxTotalCopies = 0 },
			wantErr: false,
		},
		{
			name:    "spot_check rejected when target_copies > 1 (explicit)",
			modify:  func(c *ValidationConfig) { c.TargetCopies = 2; c.SpotCheckEnabled = true; c.SpotCheckPercentage = 5.0 },
			wantErr: true,
			errMsg:  "spot-check validation is only for single-copy leafs",
		},
		{
			name:    "max_retries too high",
			modify:  func(c *ValidationConfig) { c.MaxRetries = 11 },
			wantErr: true,
			errMsg:  "max_retries",
		},
		// Spot-check tests
		{
			name: "spot_check_enabled with redundancy_factor=1",
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 1
				c.SpotCheckEnabled = true
				c.SpotCheckPercentage = 5.0
			},
			wantErr: false,
		},
		{
			name: "spot_check_enabled rejected when redundancy_factor > 1",
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 2
				c.SpotCheckEnabled = true
				c.SpotCheckPercentage = 5.0
			},
			wantErr: true,
			errMsg:  "spot-check validation is only for single-copy leafs",
		},
		{
			name: "spot_check_percentage too low",
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 1
				c.SpotCheckEnabled = true
				c.SpotCheckPercentage = 0.5
			},
			wantErr: true,
			errMsg:  "spot_check_percentage",
		},
		{
			name: "spot_check_percentage too high",
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 1
				c.SpotCheckEnabled = true
				c.SpotCheckPercentage = 25.0
			},
			wantErr: true,
			errMsg:  "spot_check_percentage",
		},
		{
			name: "spot_check_percentage at boundaries",
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 1
				c.SpotCheckEnabled = true
				c.SpotCheckPercentage = 1.0
			},
			wantErr: false,
		},
		{
			name: "spot_check_percentage at upper boundary",
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 1
				c.SpotCheckEnabled = true
				c.SpotCheckPercentage = 20.0
			},
			wantErr: false,
		},
		{
			name: "spot_check_disabled ignores percentage",
			modify: func(c *ValidationConfig) {
				c.SpotCheckEnabled = false
				c.SpotCheckPercentage = 999.0 // invalid but ignored
			},
			wantErr: false,
		},
		{
			name:    "min_trusted_corroborators negative rejected",
			modify:  func(c *ValidationConfig) { c.MinTrustedCorroborators = -1 },
			wantErr: true,
			errMsg:  "min_trusted_corroborators",
		},
		{
			name:    "trust_floor negative rejected",
			modify:  func(c *ValidationConfig) { c.TrustFloor = -5 },
			wantErr: true,
			errMsg:  "trust_floor",
		},
		{
			name:    "min_trusted_corroborators zero inherits (accepted)",
			modify:  func(c *ValidationConfig) { c.MinTrustedCorroborators = 0; c.TrustFloor = 0 },
			wantErr: false,
		},
		{
			name: "min_trusted_corroborators within quorum accepted",
			// validConfig has RedundancyFactor 2 -> effective min_quorum 2.
			modify:  func(c *ValidationConfig) { c.MinTrustedCorroborators = 2; c.TrustFloor = 25 },
			wantErr: false,
		},
		{
			name:    "min_trusted_corroborators above quorum rejected",
			modify:  func(c *ValidationConfig) { c.RedundancyFactor = 2; c.MinTrustedCorroborators = 3 },
			wantErr: true,
			errMsg:  "min_trusted_corroborators",
		},
		{
			name: "min_trusted_corroborators respects target/quorum split",
			// target_copies 5 but min_quorum 2 -> K must be <= 2, so 3 is rejected.
			modify: func(c *ValidationConfig) {
				c.RedundancyFactor = 2
				c.TargetCopies = 5
				c.MinQuorum = 2
				c.MinTrustedCorroborators = 3
			},
			wantErr: true,
			errMsg:  "min_trusted_corroborators",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.modify(c)
			err := ValidateValidationConfig(c)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// TestRejectRemovedValidationConfigKeys covers the raw-block probe that keeps a removed config
// key from being silently dropped (E1-C config honesty). max_success_copies was removed in
// migration 00025; leaf create/update decodes validation_config with a plain json.Unmarshal, so
// without this probe an explicit max_success_copies would vanish before validation could see it.
func TestRejectRemovedValidationConfigKeys(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "empty block rejects nothing", raw: "", wantErr: false},
		{name: "no removed keys ok", raw: `{"redundancy_factor":2,"max_error_copies":3}`, wantErr: false},
		{name: "explicit non-zero max_success_copies rejected", raw: `{"max_success_copies":5}`, wantErr: true},
		{name: "explicit zero max_success_copies rejected", raw: `{"max_success_copies":0}`, wantErr: true},
		// Hardening note (d): the probe must be KEY-PRESENCE, not a typed pointer — a typed
		// *int probe fails the whole unmarshal on a type-mismatched value and the guard fails
		// OPEN (key silently dropped by the typed merge, 200 returned, accepted-and-ignored).
		{name: "string-typed max_success_copies rejected (type mismatch must not fail open)", raw: `{"max_success_copies":"5"}`, wantErr: true},
		{name: "float-typed max_success_copies rejected", raw: `{"max_success_copies":5.5}`, wantErr: true},
		{name: "object-typed max_success_copies rejected", raw: `{"max_success_copies":{"v":5}}`, wantErr: true},
		{name: "null max_success_copies rejected (the key itself is gone)", raw: `{"max_success_copies":null}`, wantErr: true},
		{name: "malformed block deferred to typed unmarshal", raw: `{not json`, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var raw json.RawMessage
			if tt.raw != "" {
				raw = json.RawMessage(tt.raw)
			}
			err := RejectRemovedValidationConfigKeys(raw)
			if tt.wantErr && err == nil {
				t.Fatalf("expected rejection for %q, got nil", tt.raw)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected rejection for %q: %v", tt.raw, err)
			}
			if tt.wantErr && err != nil && !strings.Contains(err.Message, "max_success_copies is no longer supported") {
				t.Errorf("message = %q, want it to mention max_success_copies removal", err.Message)
			}
		})
	}
}

// --- FaultToleranceConfig Tests ---

func TestValidateFaultToleranceConfig(t *testing.T) {
	validConfig := func() *FaultToleranceConfig {
		return &FaultToleranceConfig{
			HeartbeatIntervalSeconds:  300,
			MissedHeartbeatsThreshold: 3,
			MaxReassignments:          3,
			CheckpointingEnabled:      false,
		}
	}

	tests := []struct {
		name    string
		modify  func(c *FaultToleranceConfig)
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid defaults",
			modify:  func(c *FaultToleranceConfig) {},
			wantErr: false,
		},
		{
			// Deprecated/inert: heartbeat_interval_seconds is no longer range-checked.
			// Omitting it (0) must be accepted, not rejected.
			name:    "heartbeat omitted is accepted (deprecated field)",
			modify:  func(c *FaultToleranceConfig) { c.HeartbeatIntervalSeconds = 0 },
			wantErr: false,
		},
		{
			// Deprecated/inert: any heartbeat value, even out of the old 60-3600
			// range, is now ignored rather than rejected.
			name:    "heartbeat out-of-old-range is ignored (deprecated field)",
			modify:  func(c *FaultToleranceConfig) { c.HeartbeatIntervalSeconds = 3601 },
			wantErr: false,
		},
		{
			// Deprecated/inert: missed_heartbeats_threshold is no longer range-checked.
			name:    "missed threshold omitted is accepted (deprecated field)",
			modify:  func(c *FaultToleranceConfig) { c.MissedHeartbeatsThreshold = 0 },
			wantErr: false,
		},
		{
			// Deprecated/inert: any missed_heartbeats_threshold value is now ignored.
			name:    "missed threshold out-of-old-range is ignored (deprecated field)",
			modify:  func(c *FaultToleranceConfig) { c.MissedHeartbeatsThreshold = 11 },
			wantErr: false,
		},
		{
			name:    "no deadline_seconds accepted (the head's default applies)",
			modify:  func(c *FaultToleranceConfig) { c.DeadlineSeconds = nil },
			wantErr: false,
		},
		{
			name:    "explicit deadline_seconds high value accepted (no upper bound)",
			modify:  func(c *FaultToleranceConfig) { d := 864000; c.DeadlineSeconds = &d },
			wantErr: false,
		},
		{
			name:    "explicit deadline_seconds positive accepted",
			modify:  func(c *FaultToleranceConfig) { d := 7200; c.DeadlineSeconds = &d },
			wantErr: false,
		},
		{
			name:    "explicit deadline_seconds zero rejected",
			modify:  func(c *FaultToleranceConfig) { d := 0; c.DeadlineSeconds = &d },
			wantErr: true,
			errMsg:  "deadline_seconds",
		},
		{
			name:    "explicit deadline_seconds negative rejected",
			modify:  func(c *FaultToleranceConfig) { d := -5; c.DeadlineSeconds = &d },
			wantErr: true,
			errMsg:  "deadline_seconds",
		},
		{
			name:    "max_reassignments too low",
			modify:  func(c *FaultToleranceConfig) { c.MaxReassignments = 0 },
			wantErr: true,
			errMsg:  "max_reassignments",
		},
		{
			name:    "max_reassignments high value accepted (no upper bound)",
			modify:  func(c *FaultToleranceConfig) { c.MaxReassignments = 100 },
			wantErr: false,
		},
		{
			name: "checkpointing enabled with valid interval",
			modify: func(c *FaultToleranceConfig) {
				c.CheckpointingEnabled = true
				interval := 300
				c.CheckpointIntervalSeconds = &interval
			},
			wantErr: false,
		},
		{
			name: "checkpointing enabled without interval",
			modify: func(c *FaultToleranceConfig) {
				c.CheckpointingEnabled = true
			},
			wantErr: true,
			errMsg:  "checkpoint_interval_seconds",
		},
		{
			name: "checkpointing enabled with interval too low",
			modify: func(c *FaultToleranceConfig) {
				c.CheckpointingEnabled = true
				interval := 59
				c.CheckpointIntervalSeconds = &interval
			},
			wantErr: true,
			errMsg:  "checkpoint_interval_seconds",
		},
		{
			name: "checkpointing enabled with interval at minimum",
			modify: func(c *FaultToleranceConfig) {
				c.CheckpointingEnabled = true
				interval := 60
				c.CheckpointIntervalSeconds = &interval
			},
			wantErr: false,
		},
		{
			name:    "negative max_checkpoint_size_bytes",
			modify:  func(c *FaultToleranceConfig) { c.MaxCheckpointSizeBytes = -1 },
			wantErr: true,
			errMsg:  "max_checkpoint_size_bytes",
		},
		{
			name: "checkpointing disabled with interval set (no error)",
			modify: func(c *FaultToleranceConfig) {
				interval := 30
				c.CheckpointIntervalSeconds = &interval
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.modify(c)
			err := ValidateFaultToleranceConfig(c)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// --- DataConfig Tests ---

func TestValidateDataConfig(t *testing.T) {
	validConfig := func() *DataConfig {
		return &DataConfig{
			TransferStrategy:   "INLINE",
			AggregationFormat:  "JSON",
			MaxInputSizeBytes:  1048576,
			MaxOutputSizeBytes: 104857600,
		}
	}

	bucket := "my-bucket"
	extURL := "https://example.com/data"
	splitStrategy := "by_line_count"

	tests := []struct {
		name        string
		taskPattern TaskPattern
		isOngoing   bool
		modify      func(c *DataConfig)
		wantErr     bool
		errMsg      string
	}{
		{
			name:        "valid defaults",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) {},
			wantErr:     false,
		},
		{
			name:        "invalid transfer_strategy",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.TransferStrategy = "carrier_pigeon" },
			wantErr:     true,
			errMsg:      "transfer_strategy",
		},
		{
			name:        "platform_managed rejected for self-hosted",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.TransferStrategy = "PLATFORM_MANAGED" },
			wantErr:     true,
			errMsg:      "hosted platform",
		},
		{
			name:        "platform_managed rejected even with storage_bucket",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.TransferStrategy = "PLATFORM_MANAGED"; c.StorageBucket = &bucket },
			wantErr:     true,
			errMsg:      "hosted platform",
		},
		{
			name:        "missing external_base_url for external_reference",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.TransferStrategy = "EXTERNAL_REFERENCE" },
			wantErr:     true,
			errMsg:      "external_base_url",
		},
		{
			name:        "valid external_reference config",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.TransferStrategy = "EXTERNAL_REFERENCE"; c.ExternalBaseURL = &extURL },
			wantErr:     false,
		},
		{
			name:        "splitting_strategy should be null for parameter_sweep",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.SplittingStrategy = &splitStrategy },
			wantErr:     true,
			errMsg:      "splitting_strategy",
		},
		{
			name:        "invalid aggregation_format",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.AggregationFormat = "xml" },
			wantErr:     true,
			errMsg:      "aggregation_format",
		},
		{
			name:        "valid csv aggregation format",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.AggregationFormat = "CSV" },
			wantErr:     false,
		},
		{
			name:        "max_input_size_bytes zero",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.MaxInputSizeBytes = 0 },
			wantErr:     true,
			errMsg:      "max_input_size_bytes",
		},
		{
			name:        "max_output_size_bytes zero",
			taskPattern: PatternParameterSweep,
			modify:      func(c *DataConfig) { c.MaxOutputSizeBytes = 0 },
			wantErr:     true,
			errMsg:      "max_output_size_bytes",
		},
		// --- MAP_REDUCE data_config validation ---
		{
			name:        "map_reduce missing splitting_strategy",
			taskPattern: PatternMapReduce,
			modify:      func(c *DataConfig) { c.SplittingStrategy = nil },
			wantErr:     true,
			errMsg:      "splitting_strategy",
		},
		{
			name:        "map_reduce valid by_line_count",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_line_count"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"lines_per_chunk": float64(500)}
			},
			wantErr: false,
		},
		{
			name:        "map_reduce valid by_byte_size",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_byte_size"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"bytes_per_chunk": float64(1048576)}
			},
			wantErr: false,
		},
		{
			name:        "map_reduce valid by_record",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_record"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"record_delimiter": "\n---\n", "records_per_chunk": float64(50)}
			},
			wantErr: false,
		},
		{
			name:        "map_reduce invalid splitting_strategy",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_magic"
				c.SplittingStrategy = &s
			},
			wantErr: true,
			errMsg:  "splitting_strategy",
		},
		{
			name:        "map_reduce by_line_count invalid lines_per_chunk",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_line_count"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"lines_per_chunk": float64(0)}
			},
			wantErr: true,
			errMsg:  "lines_per_chunk",
		},
		{
			name:        "map_reduce by_byte_size invalid bytes_per_chunk",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_byte_size"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"bytes_per_chunk": float64(100)}
			},
			wantErr: true,
			errMsg:  "bytes_per_chunk",
		},
		{
			name:        "map_reduce by_record empty delimiter",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_record"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"record_delimiter": ""}
			},
			wantErr: true,
			errMsg:  "record_delimiter",
		},
		{
			name:        "map_reduce by_record invalid records_per_chunk",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_record"
				c.SplittingStrategy = &s
				c.SplittingConfig = map[string]any{"records_per_chunk": float64(-1)}
			},
			wantErr: true,
			errMsg:  "records_per_chunk",
		},
		{
			name:        "map_reduce defaults when no splitting_config",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_line_count"
				c.SplittingStrategy = &s
				c.SplittingConfig = nil
			},
			wantErr: false,
		},
		// --- MONTE_CARLO data_config validation ---
		{
			name:        "monte_carlo valid minimal config",
			taskPattern: PatternMonteCarlo,
			modify:      func(c *DataConfig) {},
			wantErr:     false,
		},
		{
			name:        "monte_carlo splitting_strategy must be nil",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				s := "by_line_count"
				c.SplittingStrategy = &s
			},
			wantErr: true,
			errMsg:  "splitting_strategy",
		},
		{
			name:        "monte_carlo valid splitting_config num_trials",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{"num_trials": float64(1000)}
			},
			wantErr: false,
		},
		{
			name:        "monte_carlo num_trials zero",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{"num_trials": float64(0)}
			},
			wantErr: true,
			errMsg:  "num_trials",
		},
		{
			name:        "monte_carlo num_trials exceeds max",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{"num_trials": float64(10_000_001)}
			},
			wantErr: true,
			errMsg:  "num_trials",
		},
		{
			name:        "monte_carlo valid seed_strategy sequential",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{
					"num_trials":    float64(100),
					"seed_strategy": "sequential",
				}
			},
			wantErr: false,
		},
		{
			name:        "monte_carlo valid seed_strategy hash",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{
					"num_trials":    float64(100),
					"seed_strategy": "hash",
				}
			},
			wantErr: false,
		},
		{
			name:        "monte_carlo invalid seed_strategy",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{
					"num_trials":    float64(100),
					"seed_strategy": "random",
				}
			},
			wantErr: true,
			errMsg:  "seed_strategy",
		},
		{
			name:        "monte_carlo seed_offset negative",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{
					"num_trials":  float64(100),
					"seed_offset": float64(-1),
				}
			},
			wantErr: true,
			errMsg:  "seed_offset",
		},
		{
			name:        "monte_carlo valid seed_offset",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.SplittingConfig = map[string]any{
					"num_trials":  float64(100),
					"seed_offset": float64(500),
				}
			},
			wantErr: false,
		},
		{
			name:        "monte_carlo valid aggregation_config",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{
					"aggregator_type":  "all",
					"confidence_level": float64(0.95),
				}
			},
			wantErr: false,
		},
		{
			name:        "monte_carlo invalid aggregator_type",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"aggregator_type": "median"}
			},
			wantErr: true,
			errMsg:  "aggregator_type",
		},
		{
			name:        "monte_carlo confidence_level too low",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"confidence_level": float64(0.1)}
			},
			wantErr: true,
			errMsg:  "confidence_level",
		},
		{
			name:        "monte_carlo confidence_level too high",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"confidence_level": float64(1.0)}
			},
			wantErr: true,
			errMsg:  "confidence_level",
		},
		// --- CUSTOM data_config validation ---
		{
			name:        "custom valid minimal config",
			taskPattern: PatternCustom,
			modify:      func(c *DataConfig) {},
			wantErr:     false,
		},
		{
			name:        "custom splitting_strategy must be nil",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				s := "by_line_count"
				c.SplittingStrategy = &s
			},
			wantErr: true,
			errMsg:  "splitting_strategy",
		},
		{
			name:        "custom valid reducer_type sum",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": "sum"}
			},
			wantErr: false,
		},
		{
			name:        "custom valid reducer_type average",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": "average"}
			},
			wantErr: false,
		},
		{
			name:        "custom valid reducer_type concatenate",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": "concatenate"}
			},
			wantErr: false,
		},
		{
			name:        "custom valid reducer_type merge",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": "merge"}
			},
			wantErr: false,
		},
		{
			name:        "custom valid reducer_type null",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": nil}
			},
			wantErr: false,
		},
		{
			name:        "custom invalid reducer_type",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": "median"}
			},
			wantErr: true,
			errMsg:  "reducer_type",
		},
		{
			name:        "custom reducer_type non-string type",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = map[string]any{"reducer_type": float64(42)}
			},
			wantErr: true,
			errMsg:  "reducer_type",
		},
		{
			name:        "custom no aggregation_config valid",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.AggregationConfig = nil
			},
			wantErr: false,
		},
		// --- Lazy generation config validation ---
		{
			name:        "valid lazy generation config",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 100
				c.LazyBatchSize = 1000
			},
			wantErr: false,
		},
		{
			name:        "valid eager generation mode (default)",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "eager"
			},
			wantErr: false,
		},
		{
			name:        "invalid generation_mode",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "turbo"
			},
			wantErr: true,
			errMsg:  "generation_mode",
		},
		{
			name:        "lazy not supported for custom pattern",
			taskPattern: PatternCustom,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 100
				c.LazyBatchSize = 1000
			},
			wantErr: true,
			errMsg:  "lazy generation is not supported for custom pattern",
		},
		{
			name:        "lazy threshold too low",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 0
				c.LazyBatchSize = 1000
			},
			wantErr: true,
			errMsg:  "lazy_threshold",
		},
		{
			name:        "lazy threshold too high",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 10001
				c.LazyBatchSize = 1000
			},
			wantErr: true,
			errMsg:  "lazy_threshold",
		},
		{
			name:        "lazy batch_size too low",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 100
				c.LazyBatchSize = 0
			},
			wantErr: true,
			errMsg:  "lazy_batch_size",
		},
		{
			name:        "lazy batch_size too high",
			taskPattern: PatternParameterSweep,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 100
				c.LazyBatchSize = 100001
			},
			wantErr: true,
			errMsg:  "lazy_batch_size",
		},
		{
			name:        "lazy valid for finite monte_carlo with num_trials",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 50
				c.LazyBatchSize = 500
				c.SplittingConfig = map[string]any{"num_trials": float64(1000)}
			},
			wantErr: false,
		},
		{
			name:        "lazy finite monte_carlo requires num_trials",
			taskPattern: PatternMonteCarlo,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 50
				c.LazyBatchSize = 500
			},
			wantErr: true,
			errMsg:  "num_trials",
		},
		{
			name:        "lazy ongoing monte_carlo valid without num_trials",
			taskPattern: PatternMonteCarlo,
			isOngoing:   true,
			modify: func(c *DataConfig) {
				c.GenerationMode = "lazy"
				c.LazyThreshold = 50
				c.LazyBatchSize = 500
			},
			wantErr: false,
		},
		{
			name:        "lazy rejected for map_reduce",
			taskPattern: PatternMapReduce,
			modify: func(c *DataConfig) {
				s := "by_line_count"
				c.SplittingStrategy = &s
				c.GenerationMode = "lazy"
				c.LazyThreshold = 50
				c.LazyBatchSize = 500
			},
			wantErr: true,
			errMsg:  "MAP_REDUCE",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.modify(c)
			err := ValidateDataConfig(c, tt.taskPattern, tt.isOngoing)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// --- CreditConfig Tests ---

func TestValidateCreditConfig(t *testing.T) {
	tests := []struct {
		name    string
		config  CreditConfig
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid default",
			config:  CreditConfig{CreditPerValidatedWorkUnit: 1.0},
			wantErr: false,
		},
		{
			name:    "valid custom credit",
			config:  CreditConfig{CreditPerValidatedWorkUnit: 5.5},
			wantErr: false,
		},
		{
			name:    "credit zero",
			config:  CreditConfig{CreditPerValidatedWorkUnit: 0},
			wantErr: true,
			errMsg:  "credit_per_validated_work_unit",
		},
		{
			name:    "credit negative",
			config:  CreditConfig{CreditPerValidatedWorkUnit: -1.0},
			wantErr: true,
			errMsg:  "credit_per_validated_work_unit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCreditConfig(&tt.config)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// --- ResourceRequirements Tests ---

func TestValidateResourceRequirements(t *testing.T) {
	validReqs := func() *ResourceRequirements {
		return &ResourceRequirements{
			MinCPUCores:      1,
			MinDiskMB:        1024,
			MinGPUVRAMMB:     0,
			GPURequired:      false,
			MinBandwidthMbps: 0,
		}
	}

	tests := []struct {
		name    string
		modify  func(r *ResourceRequirements)
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid defaults",
			modify:  func(r *ResourceRequirements) {},
			wantErr: false,
		},
		{
			name:    "min_cpu_cores zero",
			modify:  func(r *ResourceRequirements) { r.MinCPUCores = 0 },
			wantErr: true,
			errMsg:  "min_cpu_cores",
		},
		{
			name:    "min_disk_mb zero",
			modify:  func(r *ResourceRequirements) { r.MinDiskMB = 0 },
			wantErr: true,
			errMsg:  "min_disk_mb",
		},
		{
			name:    "min_gpu_vram_mb negative",
			modify:  func(r *ResourceRequirements) { r.MinGPUVRAMMB = -1 },
			wantErr: true,
			errMsg:  "min_gpu_vram_mb",
		},
		{
			name:    "min_bandwidth_mbps negative",
			modify:  func(r *ResourceRequirements) { r.MinBandwidthMbps = -1 },
			wantErr: true,
			errMsg:  "min_bandwidth_mbps",
		},
		{
			name:    "valid with gpu required",
			modify:  func(r *ResourceRequirements) { r.GPURequired = true; r.MinGPUVRAMMB = 4096 },
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validReqs()
			tt.modify(r)
			err := ValidateResourceRequirements(r)
			assertValidationResult(t, err, tt.wantErr, tt.errMsg)
		})
	}
}

// --- Default-Filling Tests ---

func TestApplyExecutionConfigDefaults(t *testing.T) {
	t.Run("fills zero values", func(t *testing.T) {
		c := &ExecutionConfig{}
		ApplyExecutionConfigDefaults(c)
		if c.GPUType != "ANY" {
			t.Errorf("expected gpu_type 'ANY', got %q", c.GPUType)
		}
		if c.MaxMemoryMB != 4096 {
			t.Errorf("expected max_memory_mb 4096, got %d", c.MaxMemoryMB)
		}
		if c.MaxDiskMB != 10240 {
			t.Errorf("expected max_disk_mb 10240, got %d", c.MaxDiskMB)
		}
		if c.MaxCPUSeconds != 86400 {
			t.Errorf("expected max_cpu_seconds 86400, got %d", c.MaxCPUSeconds)
		}
	})

	t.Run("does not overwrite non-zero values", func(t *testing.T) {
		c := &ExecutionConfig{
			GPUType:       "NVIDIA",
			MaxMemoryMB:   8192,
			MaxDiskMB:     20480,
			MaxCPUSeconds: 172800,
		}
		ApplyExecutionConfigDefaults(c)
		if c.GPUType != "NVIDIA" {
			t.Errorf("expected gpu_type 'NVIDIA', got %q", c.GPUType)
		}
		if c.MaxMemoryMB != 8192 {
			t.Errorf("expected max_memory_mb 8192, got %d", c.MaxMemoryMB)
		}
		if c.MaxDiskMB != 20480 {
			t.Errorf("expected max_disk_mb 20480, got %d", c.MaxDiskMB)
		}
		if c.MaxCPUSeconds != 172800 {
			t.Errorf("expected max_cpu_seconds 172800, got %d", c.MaxCPUSeconds)
		}
	})
}

func TestApplyValidationConfigDefaults(t *testing.T) {
	t.Run("fills zero values", func(t *testing.T) {
		c := &ValidationConfig{}
		ApplyValidationConfigDefaults(c)
		if c.RedundancyFactor != 2 {
			t.Errorf("expected redundancy_factor 2, got %d", c.RedundancyFactor)
		}
		if c.AgreementThreshold != 1.0 {
			t.Errorf("expected agreement_threshold 1.0, got %f", c.AgreementThreshold)
		}
		if c.ComparisonMode != "EXACT" {
			t.Errorf("expected comparison_mode 'EXACT', got %q", c.ComparisonMode)
		}
		if c.MaxRetries != 3 {
			t.Errorf("expected max_retries 3, got %d", c.MaxRetries)
		}
	})

	t.Run("does not overwrite non-zero values", func(t *testing.T) {
		c := &ValidationConfig{
			RedundancyFactor:   4,
			AgreementThreshold: 0.67,
			ComparisonMode:     "NUMERIC_TOLERANCE",
			MaxRetries:         5,
		}
		ApplyValidationConfigDefaults(c)
		if c.RedundancyFactor != 4 {
			t.Errorf("expected redundancy_factor 4, got %d", c.RedundancyFactor)
		}
		if c.AgreementThreshold != 0.67 {
			t.Errorf("expected agreement_threshold 0.67, got %f", c.AgreementThreshold)
		}
		if c.ComparisonMode != "NUMERIC_TOLERANCE" {
			t.Errorf("expected comparison_mode 'NUMERIC_TOLERANCE', got %q", c.ComparisonMode)
		}
		if c.MaxRetries != 5 {
			t.Errorf("expected max_retries 5, got %d", c.MaxRetries)
		}
	})

	t.Run("spot_check_percentage defaults to 5.0 when enabled", func(t *testing.T) {
		c := &ValidationConfig{
			SpotCheckEnabled: true,
		}
		ApplyValidationConfigDefaults(c)
		if c.SpotCheckPercentage != 5.0 {
			t.Errorf("expected spot_check_percentage 5.0, got %f", c.SpotCheckPercentage)
		}
	})

	t.Run("spot_check_percentage not overwritten when set", func(t *testing.T) {
		c := &ValidationConfig{
			SpotCheckEnabled:    true,
			SpotCheckPercentage: 10.0,
		}
		ApplyValidationConfigDefaults(c)
		if c.SpotCheckPercentage != 10.0 {
			t.Errorf("expected spot_check_percentage 10.0, got %f", c.SpotCheckPercentage)
		}
	})

	t.Run("spot_check_percentage not set when disabled", func(t *testing.T) {
		c := &ValidationConfig{
			SpotCheckEnabled: false,
		}
		ApplyValidationConfigDefaults(c)
		if c.SpotCheckPercentage != 0 {
			t.Errorf("expected spot_check_percentage 0 when disabled, got %f", c.SpotCheckPercentage)
		}
	})
}

func TestApplyFaultToleranceConfigDefaults(t *testing.T) {
	t.Run("fills zero values", func(t *testing.T) {
		c := &FaultToleranceConfig{}
		ApplyFaultToleranceConfigDefaults(c)
		if c.HeartbeatIntervalSeconds != 300 {
			t.Errorf("expected heartbeat_interval_seconds 300, got %d", c.HeartbeatIntervalSeconds)
		}
		if c.MissedHeartbeatsThreshold != 3 {
			t.Errorf("expected missed_heartbeats_threshold 3, got %d", c.MissedHeartbeatsThreshold)
		}
		if c.DeadlineSeconds != nil {
			t.Errorf("expected no deadline_seconds default (the head's default applies), got %d", *c.DeadlineSeconds)
		}
		if c.MaxReassignments != 3 {
			t.Errorf("expected max_reassignments 3, got %d", c.MaxReassignments)
		}
	})

	t.Run("does not overwrite non-zero values", func(t *testing.T) {
		c := &FaultToleranceConfig{
			HeartbeatIntervalSeconds:  600,
			MissedHeartbeatsThreshold: 5,
			DeadlineSeconds:           intPtr(18000),
			MaxReassignments:          5,
		}
		ApplyFaultToleranceConfigDefaults(c)
		if c.HeartbeatIntervalSeconds != 600 {
			t.Errorf("expected heartbeat_interval_seconds 600, got %d", c.HeartbeatIntervalSeconds)
		}
		if c.MissedHeartbeatsThreshold != 5 {
			t.Errorf("expected missed_heartbeats_threshold 5, got %d", c.MissedHeartbeatsThreshold)
		}
		if c.DeadlineSeconds == nil || *c.DeadlineSeconds != 18000 {
			t.Errorf("expected deadline_seconds 18000 kept, got %v", c.DeadlineSeconds)
		}
		if c.MaxReassignments != 5 {
			t.Errorf("expected max_reassignments 5, got %d", c.MaxReassignments)
		}
	})
}

func TestApplyDataConfigDefaults(t *testing.T) {
	t.Run("fills zero values", func(t *testing.T) {
		c := &DataConfig{}
		ApplyDataConfigDefaults(c)
		if c.TransferStrategy != "INLINE" {
			t.Errorf("expected transfer_strategy 'INLINE', got %q", c.TransferStrategy)
		}
		if c.AggregationFormat != "JSON" {
			t.Errorf("expected aggregation_format 'JSON', got %q", c.AggregationFormat)
		}
		if c.MaxInputSizeBytes != 1048576 {
			t.Errorf("expected max_input_size_bytes 1048576, got %d", c.MaxInputSizeBytes)
		}
		if c.MaxOutputSizeBytes != 104857600 {
			t.Errorf("expected max_output_size_bytes 104857600, got %d", c.MaxOutputSizeBytes)
		}
	})

	t.Run("does not overwrite non-zero values", func(t *testing.T) {
		c := &DataConfig{
			TransferStrategy:   "PLATFORM_MANAGED",
			AggregationFormat:  "CSV",
			MaxInputSizeBytes:  2097152,
			MaxOutputSizeBytes: 209715200,
		}
		ApplyDataConfigDefaults(c)
		if c.TransferStrategy != "PLATFORM_MANAGED" {
			t.Errorf("expected transfer_strategy 'PLATFORM_MANAGED', got %q", c.TransferStrategy)
		}
		if c.AggregationFormat != "CSV" {
			t.Errorf("expected aggregation_format 'CSV', got %q", c.AggregationFormat)
		}
		if c.MaxInputSizeBytes != 2097152 {
			t.Errorf("expected max_input_size_bytes 2097152, got %d", c.MaxInputSizeBytes)
		}
		if c.MaxOutputSizeBytes != 209715200 {
			t.Errorf("expected max_output_size_bytes 209715200, got %d", c.MaxOutputSizeBytes)
		}
	})

	t.Run("defaults generation_mode to eager", func(t *testing.T) {
		c := &DataConfig{}
		ApplyDataConfigDefaults(c)
		if c.GenerationMode != "eager" {
			t.Errorf("expected generation_mode 'eager', got %q", c.GenerationMode)
		}
	})

	t.Run("lazy defaults threshold and batch_size", func(t *testing.T) {
		c := &DataConfig{GenerationMode: "lazy"}
		ApplyDataConfigDefaults(c)
		if c.LazyThreshold != 100 {
			t.Errorf("expected lazy_threshold 100, got %d", c.LazyThreshold)
		}
		if c.LazyBatchSize != 1000 {
			t.Errorf("expected lazy_batch_size 1000, got %d", c.LazyBatchSize)
		}
	})

	t.Run("lazy does not overwrite non-zero values", func(t *testing.T) {
		c := &DataConfig{GenerationMode: "lazy", LazyThreshold: 50, LazyBatchSize: 500}
		ApplyDataConfigDefaults(c)
		if c.LazyThreshold != 50 {
			t.Errorf("expected lazy_threshold 50, got %d", c.LazyThreshold)
		}
		if c.LazyBatchSize != 500 {
			t.Errorf("expected lazy_batch_size 500, got %d", c.LazyBatchSize)
		}
	})
}

func TestApplyCreditConfigDefaults(t *testing.T) {
	t.Run("fills zero values", func(t *testing.T) {
		c := &CreditConfig{}
		ApplyCreditConfigDefaults(c)
		if c.CreditPerValidatedWorkUnit != 1.0 {
			t.Errorf("expected credit_per_validated_work_unit 1.0, got %f", c.CreditPerValidatedWorkUnit)
		}
	})

	t.Run("does not overwrite non-zero values", func(t *testing.T) {
		c := &CreditConfig{CreditPerValidatedWorkUnit: 5.0}
		ApplyCreditConfigDefaults(c)
		if c.CreditPerValidatedWorkUnit != 5.0 {
			t.Errorf("expected credit_per_validated_work_unit 5.0, got %f", c.CreditPerValidatedWorkUnit)
		}
	})
}

func TestApplyResourceRequirementsDefaults(t *testing.T) {
	t.Run("fills zero values", func(t *testing.T) {
		r := &ResourceRequirements{}
		ApplyResourceRequirementsDefaults(r)
		if r.MinCPUCores != 1 {
			t.Errorf("expected min_cpu_cores 1, got %d", r.MinCPUCores)
		}
		if r.MinDiskMB != 1024 {
			t.Errorf("expected min_disk_mb 1024, got %d", r.MinDiskMB)
		}
	})

	t.Run("does not overwrite non-zero values", func(t *testing.T) {
		r := &ResourceRequirements{
			MinCPUCores: 4,
			MinDiskMB:   4096,
		}
		ApplyResourceRequirementsDefaults(r)
		if r.MinCPUCores != 4 {
			t.Errorf("expected min_cpu_cores 4, got %d", r.MinCPUCores)
		}
		if r.MinDiskMB != 4096 {
			t.Errorf("expected min_disk_mb 4096, got %d", r.MinDiskMB)
		}
	})
}

func TestValidateExecutionConfig_NativeMetalGPUWithSharedArtifacts(t *testing.T) {
	digest := strings.Repeat("c", 64)
	validNativeGPU := &ExecutionConfig{
		Runtime:         RuntimeNative,
		Binaries:        map[string]string{"darwin_arm64": "https://cdn.example.org/bin/renderer-darwin-arm64"},
		BinaryChecksums: map[string]string{"darwin_arm64": digest},
		GPURequired:     true,
		GPUType:         GPUTypeMetal,
		MaxMemoryMB:     16384,
		MaxDiskMB:       12288,
		MaxCPUSeconds:   3600,
		SharedArtifacts: []SharedArtifact{{
			Name:      "reference.bin",
			URL:       "https://cdn.example.org/artifacts/reference.bin",
			SHA256:    strings.Repeat("d", 64),
			SizeBytes: 8 * 1024 * 1024 * 1024, // 8 GiB (> 2 GiB binary cap)
		}},
	}
	if err := ValidateExecutionConfig(validNativeGPU); err != nil {
		t.Fatalf("expected signed native Metal leaf with shared_artifacts to be accepted, got %v", err)
	}

	// Native device support is independent of auxiliary files.
	noModels := *validNativeGPU
	noModels.SharedArtifacts = nil
	if err := ValidateExecutionConfig(&noModels); err != nil {
		t.Fatalf("native GPU calculation should not require files: %v", err)
	}

	// Path traversal in shared artifact name must be rejected.
	badName := *validNativeGPU
	badName.SharedArtifacts = []SharedArtifact{{
		Name:   "../escape.gguf",
		URL:    "https://cdn.example.org/artifacts/m.gguf",
		SHA256: strings.Repeat("d", 64),
	}}
	if err := ValidateExecutionConfig(&badName); err == nil {
		t.Fatal("expected invalid shared_artifacts.name to be rejected")
	}
}

func TestValidateValidationConfig_JSONSchema(t *testing.T) {
	validSchema := json.RawMessage(`{
		"type": "object",
		"required": ["job_id", "measurements"],
		"properties": {
			"job_id": {"type": "string", "pattern": "^job-[0-9]{1,8}$"},
			"measurements": {
				"type": "array",
				"minItems": 1,
				"items": {
					"type": "object",
					"required": ["sensor", "value"],
					"properties": {
						"sensor": {"type": "string", "minLength": 1},
						"value": {"type": "number", "minimum": -273.15}
					},
					"additionalProperties": false
				}
			}
		}
	}`)
	valid := &ValidationConfig{
		RedundancyFactor:   1,
		TargetCopies:       1,
		MinQuorum:          1,
		AgreementThreshold: 1.0,
		ComparisonMode:     ComparisonNone,
		MaxRetries:         3,
		OutputSchema:       validSchema,
	}
	if err := ValidateValidationConfig(valid); err != nil {
		t.Fatalf("expected valid NONE config to pass, got %v", err)
	}

	// Missing output_schema must be rejected.
	missingSchema := *valid
	missingSchema.OutputSchema = nil
	if err := ValidateValidationConfig(&missingSchema); err == nil {
		t.Fatal("expected NONE without output_schema to be rejected")
	}

	// target_copies > 1 must be rejected for NONE.
	multiCopy := *valid
	multiCopy.RedundancyFactor = 2
	multiCopy.TargetCopies = 2
	if err := ValidateValidationConfig(&multiCopy); err == nil {
		t.Fatal("expected NONE with target_copies=2 to be rejected")
	}

	// spot_check_enabled must be rejected for NONE.
	spot := *valid
	spot.SpotCheckEnabled = true
	spot.SpotCheckPercentage = 5.0
	if err := ValidateValidationConfig(&spot); err == nil {
		t.Fatal("expected NONE with spot_check_enabled to be rejected")
	}

	// Invalid pattern regex inside nested schema must be rejected at leaf configuration time.
	badRegex := *valid
	badRegex.OutputSchema = json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","pattern":"[unclosed"}}}`)
	if err := ValidateValidationConfig(&badRegex); err == nil {
		t.Fatal("expected invalid pattern regex in output_schema to be rejected")
	}
}
