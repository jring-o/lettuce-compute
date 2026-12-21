//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
)

// --- v0.9.3 Comprehensive E2E: CLI WASM + Browser Volunteering ---

// browserClient wraps Ed25519-authenticated HTTP calls against browser volunteer endpoints.
type browserClient struct {
	baseURL    string
	publicKey  ed25519.PublicKey
	privateKey ed25519.PrivateKey
}

func newBrowserClient(baseURL string) *browserClient {
	pub, priv, _ := ed25519.GenerateKey(nil)
	return &browserClient{baseURL: baseURL, publicKey: pub, privateKey: priv}
}

func (c *browserClient) pubKeyB64url() string {
	return base64.RawURLEncoding.EncodeToString(c.publicKey)
}

func (c *browserClient) signedPost(t *testing.T, path string, body any) *http.Response {
	t.Helper()
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	ts := fmt.Sprintf("%d", time.Now().Unix())
	bodyHash := sha256Hex(bodyBytes)
	message := fmt.Sprintf("%s:%s:%s:%s", ts, "POST", path, bodyHash)
	sig := ed25519.Sign(c.privateKey, []byte(message))
	sigB64url := base64.RawURLEncoding.EncodeToString(sig)
	authHeader := fmt.Sprintf("Ed25519 %s:%s:%s", c.pubKeyB64url(), sigB64url, ts)

	req, err := http.NewRequest("POST", c.baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authHeader)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

// signedPostWithKey does a signed POST using a specific private key (for testing bad signatures).
func signedPostWithKey(t *testing.T, baseURL, path string, body any, pub ed25519.PublicKey, priv ed25519.PrivateKey) *http.Response {
	t.Helper()
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	ts := fmt.Sprintf("%d", time.Now().Unix())
	bodyHash := sha256Hex(bodyBytes)
	message := fmt.Sprintf("%s:%s:%s:%s", ts, "POST", path, bodyHash)
	sig := ed25519.Sign(priv, []byte(message))
	sigB64url := base64.RawURLEncoding.EncodeToString(sig)
	authHeader := fmt.Sprintf("Ed25519 %s:%s:%s", base64.RawURLEncoding.EncodeToString(pub), sigB64url, ts)

	req, err := http.NewRequest("POST", baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authHeader)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

func (c *browserClient) register(t *testing.T, runtimes []string, hasGPU bool, gpuVendors []string) string {
	t.Helper()
	body := map[string]any{
		"public_key": c.pubKeyB64url(),
		"hardware": map[string]any{
			"cpu_cores":          4,
			"memory_mb":          8192,
			"has_gpu":            hasGPU,
			"gpu_vendors":        gpuVendors,
			"available_runtimes": runtimes,
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/volunteers/register", bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		bodyOut, _ := io.ReadAll(resp.Body)
		t.Fatalf("register failed: status=%d body=%s", resp.StatusCode, bodyOut)
	}

	var result struct {
		VolunteerID string `json:"volunteer_id"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	return result.VolunteerID
}

func (c *browserClient) requestWork(t *testing.T, leafIDs []string) *browserWorkResponse {
	t.Helper()
	return c.requestWorkWithGPU(t, leafIDs, false, nil)
}

func (c *browserClient) requestWorkGPU(t *testing.T, leafIDs []string) *browserWorkResponse {
	t.Helper()
	return c.requestWorkWithGPU(t, leafIDs, true, []string{"WEBGPU"})
}

func (c *browserClient) requestWorkWithGPU(t *testing.T, leafIDs []string, hasGPU bool, gpuVendors []string) *browserWorkResponse {
	t.Helper()
	if gpuVendors == nil {
		gpuVendors = []string{}
	}
	body := map[string]any{
		"leaf_ids":      leafIDs,
		"max_memory_mb": 4096,
		"max_disk_mb":   51200,
		"has_gpu":       hasGPU,
		"gpu_vendors":   gpuVendors,
	}
	resp := c.signedPost(t, "/api/v1/volunteers/request-work", body)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		bodyOut, _ := io.ReadAll(resp.Body)
		t.Fatalf("request-work failed: status=%d body=%s", resp.StatusCode, bodyOut)
	}
	var wr browserWorkResponse
	json.NewDecoder(resp.Body).Decode(&wr)
	return &wr
}

func (c *browserClient) submitResult(t *testing.T, wuID string, output []byte) {
	t.Helper()
	outputB64 := base64.StdEncoding.EncodeToString(output)
	hash := sha256.Sum256(output)
	checksum := hex.EncodeToString(hash[:])
	body := map[string]any{
		"work_unit_id":    wuID,
		"output_data":     outputB64,
		"output_checksum": checksum,
		"exit_code":       0,
		"metrics": map[string]any{
			"wall_clock_seconds": 10,
			"cpu_seconds_user":   8.0,
			"peak_memory_mb":     256,
		},
	}
	resp := c.signedPost(t, "/api/v1/volunteers/submit-result", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyOut, _ := io.ReadAll(resp.Body)
		t.Fatalf("submit-result failed: status=%d body=%s", resp.StatusCode, bodyOut)
	}
}

type browserWorkResponse struct {
	WorkUnitID    string `json:"work_unit_id"`
	LeafID        string `json:"leaf_id"`
	Runtime       string `json:"runtime"`
	ExecutionSpec struct {
		Binaries        map[string]string `json:"binaries"`
		BinaryChecksums map[string]string `json:"binary_checksums"`
		GPURequired     bool              `json:"gpu_required"`
		GPUType         string            `json:"gpu_type"`
	} `json:"execution_spec"`
}

// --- Scenario 1: CLI Volunteer Executes WASM Leaf ---

func TestV093E2E_CLIVolunteerWASM(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	userID := createTestUser(t, env.pool, ctx, "v093-cli-wasm")

	// Create WASM leaf with redundancy=2.
	wasmLeaf := createHLLeaf(t, env, ctx, userID, hlLeafOpts{
		Name:        "CLI WASM Leaf",
		TaskPattern: leaf.PatternParameterSweep,
		ExecConfig: leaf.ExecutionConfig{
			Runtime:         "WASM",
			BinaryChecksums: map[string]string{"wasm": wasmTestChecksum},
			Binaries:        map[string]string{"wasm": "https://example.com/bin/module.wasm"},
			MaxMemoryMB:     2048,
			MaxDiskMB:       5120,
			MaxCPUSeconds:   1800,
		},
		ValConfig: leaf.ValidationConfig{
			RedundancyFactor:   2,
			AgreementThreshold: 1.0,
			ComparisonMode:     "EXACT",
			MaxRetries:         3,
		},
		FTConfig:     defaultFTConfig(),
		DataConfig:   defaultDataConfig(),
		CreditConfig: leaf.CreditConfig{CreditPerValidatedWorkUnit: 1.0},
	})

	generateLeafWUs(t, env, wasmLeaf.ID, 3)

	// Register CLI volunteer 1 with NATIVE + WASM.
	vol1Pub := genVolunteerKey(t)
	vol1ID := registerHLVolunteerWithRuntimes(t, env, ctx, vol1Pub, "CLI WASM Vol 1", []string{"NATIVE", "WASM"})

	// Volunteer 1 requests work via gRPC.
	wuResp1 := requestWUFromLeafs(t, env, ctx, vol1ID, vol1Pub, []string{wasmLeaf.ID.String()})
	if wuResp1.WorkUnitId == "" {
		t.Fatal("CLI volunteer 1 should have received a work unit")
	}
	if wuResp1.Runtime != "WASM" {
		t.Errorf("work unit runtime = %q, want WASM", wuResp1.Runtime)
	}
	es := wuResp1.GetExecutionSpec()
	if es == nil || es.Binaries["wasm"] == "" {
		t.Error("execution_spec should have wasm binary")
	}

	// Submit result.
	output := []byte(`{"result":"cli-wasm-v093"}`)
	submitWUResult(t, env, ctx, vol1ID, vol1Pub, wuResp1.WorkUnitId, output)

	// Register CLI volunteer 2.
	vol2Pub := genVolunteerKey(t)
	vol2ID := registerHLVolunteerWithRuntimes(t, env, ctx, vol2Pub, "CLI WASM Vol 2", []string{"NATIVE", "WASM"})

	// Volunteer 2 corroborates the SAME WU (redundancy_factor=2). The scheduler moves
	// a WU out of QUEUED on first assignment, so the second assignment is created
	// directly (mirrors the maintained alpha/beta suites).
	createRedundantAssignment(t, env.pool, ctx, wuResp1.WorkUnitId, types.MustParseID(vol2ID))

	// Submit matching result for the same work unit.
	submitWUResult(t, env, ctx, vol2ID, vol2Pub, wuResp1.WorkUnitId, output)

	// Verify credit granted.
	assertCreditExists(t, env.pool, ctx, types.MustParseID(vol1ID), wasmLeaf.ID, 1)
	assertCreditExists(t, env.pool, ctx, types.MustParseID(vol2ID), wasmLeaf.ID, 1)
}

// --- Scenario 2: Browser Volunteer Executes WASM Leaf via REST ---

func TestV093E2E_BrowserVolunteerWASM(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	userID := createTestUser(t, env.pool, ctx, "v093-browser-wasm")

	// Create WASM leaf with redundancy=1 (single result accepted).
	wasmLeaf := createHLLeaf(t, env, ctx, userID, hlLeafOpts{
		Name:        "Browser WASM Leaf",
		TaskPattern: leaf.PatternParameterSweep,
		ExecConfig: leaf.ExecutionConfig{
			Runtime:         "WASM",
			BinaryChecksums: map[string]string{"wasm": wasmTestChecksum},
			Binaries:        map[string]string{"wasm": "https://example.com/bin/module.wasm"},
			MaxMemoryMB:     2048,
			MaxDiskMB:       5120,
			MaxCPUSeconds:   1800,
		},
		ValConfig:    defaultHLValConfig(),
		FTConfig:     defaultFTConfig(),
		DataConfig:   defaultDataConfig(),
		CreditConfig: leaf.CreditConfig{CreditPerValidatedWorkUnit: 1.0},
	})

	generateLeafWUs(t, env, wasmLeaf.ID, 3)

	// Create browser volunteer client.
	bc := newBrowserClient(env.httpURL)

	// Register via REST with available_runtimes: ["WASM"].
	volID := bc.register(t, []string{"WASM"}, false, nil)
	if volID == "" {
		t.Fatal("browser volunteer should have received an ID")
	}

	// Request work via REST with Ed25519 auth.
	wu := bc.requestWork(t, []string{wasmLeaf.ID.String()})
	if wu == nil {
		t.Fatal("browser volunteer should have received work")
	}
	if wu.Runtime != "WASM" {
		t.Errorf("work unit runtime = %q, want WASM", wu.Runtime)
	}
	if wu.ExecutionSpec.Binaries["wasm"] == "" {
		t.Error("execution_spec should have wasm binary URL")
	}

	// Submit result via REST with Ed25519 auth.
	output := []byte(`{"result":"browser-wasm-result"}`)
	bc.submitResult(t, wu.WorkUnitID, output)
}

// --- Scenario 3: Browser WebGPU Volunteer ---

func TestV093E2E_BrowserWebGPUVolunteer(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	userID := createTestUser(t, env.pool, ctx, "v093-browser-gpu")

	// Create WASM leaf with GPU required and both wasm + wgsl binaries.
	const shaderChecksum = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	gpuLeaf := createHLLeaf(t, env, ctx, userID, hlLeafOpts{
		Name:        "GPU WASM Leaf",
		TaskPattern: leaf.PatternParameterSweep,
		ExecConfig: leaf.ExecutionConfig{
			Runtime:         "WASM",
			BinaryChecksums: map[string]string{"wasm": wasmTestChecksum, "wgsl": shaderChecksum},
			Binaries: map[string]string{
				"wasm": "https://example.com/bin/module.wasm",
				"wgsl": "https://example.com/shader.wgsl",
			},
			GPURequired:   true,
			GPUType:       "WEBGPU",
			MaxMemoryMB:   4096,
			MaxDiskMB:     10240,
			MaxCPUSeconds: 3600,
		},
		ValConfig:    defaultHLValConfig(),
		FTConfig:     defaultFTConfig(),
		DataConfig:   defaultDataConfig(),
		CreditConfig: leaf.CreditConfig{CreditPerValidatedWorkUnit: 2.0},
	})

	generateLeafWUs(t, env, gpuLeaf.ID, 2)

	// Register browser volunteer with GPU capabilities.
	bc := newBrowserClient(env.httpURL)
	volID := bc.register(t, []string{"WASM"}, true, []string{"WEBGPU"})
	if volID == "" {
		t.Fatal("GPU browser volunteer should have received an ID")
	}

	// Request work with GPU capabilities.
	wu := bc.requestWorkGPU(t, []string{gpuLeaf.ID.String()})
	if wu == nil {
		t.Fatal("GPU browser volunteer should have received work")
	}

	// Verify execution spec has GPU fields.
	if hashes := wu.ExecutionSpec.BinaryChecksums; hashes["wasm"] != wasmTestChecksum || hashes["wgsl"] != shaderChecksum {
		t.Fatalf("wrong checksums for browser GPU unit: %v", hashes)
	}
	if !wu.ExecutionSpec.GPURequired {
		t.Error("execution_spec.gpu_required should be true")
	}
	if wu.ExecutionSpec.Binaries["wasm"] == "" {
		t.Error("execution_spec should have wasm binary")
	}
	if wu.ExecutionSpec.Binaries["wgsl"] == "" {
		t.Error("execution_spec should have wgsl shader URL")
	}
}

// --- Scenario 4: Mixed CLI + Browser Volunteers on Same Leaf ---

func mixedWASMLeaf(t *testing.T, env *headsLeafsEnv, ctx context.Context) leaf.Leaf {
	t.Helper()
	userID := createTestUser(t, env.pool, ctx, "v093-mixed")

	// Create WASM leaf with redundancy=2 for cross-validation.
	return createHLLeaf(t, env, ctx, userID, hlLeafOpts{
		Name:        "Mixed Validation Leaf",
		TaskPattern: leaf.PatternParameterSweep,
		ExecConfig: leaf.ExecutionConfig{
			Runtime:         "WASM",
			BinaryChecksums: map[string]string{"wasm": wasmTestChecksum},
			Binaries:        map[string]string{"wasm": "https://example.com/bin/module.wasm"},
			MaxMemoryMB:     2048,
			MaxDiskMB:       5120,
			MaxCPUSeconds:   1800,
		},
		ValConfig: leaf.ValidationConfig{
			RedundancyFactor:   2,
			AgreementThreshold: 1.0,
			ComparisonMode:     "EXACT",
			MaxRetries:         3,
		},
		FTConfig:     defaultFTConfig(),
		DataConfig:   defaultDataConfig(),
		CreditConfig: leaf.CreditConfig{CreditPerValidatedWorkUnit: 1.0},
	})
}

func TestV093E2E_MixedCLIBrowserVolunteers(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	mixedLeaf := mixedWASMLeaf(t, env, ctx)
	generateLeafWUs(t, env, mixedLeaf.ID, 1)

	output := []byte(`{"result":"cross-validated"}`)

	// CLI volunteer requests work via gRPC.
	cliPub := genVolunteerKey(t)
	cliVolID := registerHLVolunteerWithRuntimes(t, env, ctx, cliPub, "CLI Mixed Vol", []string{"NATIVE", "WASM"})
	cliWU := requestWUFromLeafs(t, env, ctx, cliVolID, cliPub, []string{mixedLeaf.ID.String()})
	if cliWU.WorkUnitId == "" {
		t.Fatal("CLI volunteer should have received work")
	}

	// CLI submits via gRPC.
	submitWUResult(t, env, ctx, cliVolID, cliPub, cliWU.WorkUnitId, output)

	// Browser volunteer registers via REST.
	bc := newBrowserClient(env.httpURL)
	browserVolID := bc.register(t, []string{"WASM"}, false, nil)
	if browserVolID == "" {
		t.Fatal("browser volunteer should have received an ID")
	}

	// The CLI volunteer's request moved the WU out of QUEUED (Alpha scheduling), so the
	// browser volunteer corroborates the same WU via a direct redundant assignment
	// rather than requestWork (which would find no QUEUED work). This mirrors the
	// redundancy setup used by the maintained alpha/beta suites.
	createRedundantAssignment(t, env.pool, ctx, cliWU.WorkUnitId, types.MustParseID(browserVolID))

	// Browser submits via REST for the same work unit.
	bc.submitResult(t, cliWU.WorkUnitId, output)

	// Verify both volunteers got credit (cross-validation worked).
	assertCreditExists(t, env.pool, ctx, types.MustParseID(cliVolID), mixedLeaf.ID, 1)
	assertCreditExists(t, env.pool, ctx, types.MustParseID(browserVolID), mixedLeaf.ID, 1)
}

// A second publication cannot change what a corroborating volunteer runs.
// Both copies go through the actual request and submission handlers.
func TestMixedVersionedWASM(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		browserFirst, differentVersions, cache, initialPublish bool
	}{
		{name: "CLI first"},
		{name: "browser first", browserFirst: true},
		{name: "cached CLI first", cache: true},
		{name: "browser then cached CLI", browserFirst: true, cache: true},
		{name: "first publication after CLI", initialPublish: true},
		{name: "first publication after browser", initialPublish: true, browserFirst: true},
		{name: "first publication after cached CLI", initialPublish: true, cache: true},
		{name: "first publication before cached CLI", initialPublish: true, browserFirst: true, cache: true},
		{name: "different versions cannot corroborate", differentVersions: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := setupHeadsLeafsServer
			if tc.cache {
				setup = setupHeadsLeafsServerWithCache
			}
			env, cleanup := setup(t)
			defer cleanup()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			lf := mixedWASMLeaf(t, env, ctx)
			repo := leaf.NewPgxRepository(env.pool)
			publish := func(label string) leaf.ArtifactVersion {
				t.Helper()
				ec := lf.ExecutionConfig
				ec.Binaries = map[string]string{"wasm": "https://example.com/bin/" + label + ".wasm"}
				ec.BinaryChecksums = map[string]string{"wasm": sha256Hex([]byte(label))}
				v := leaf.ArtifactVersion{LeafID: lf.ID, VersionLabel: label, ExecutionConfig: ec, RuntimeType: "WASM"}
				if err := repo.PublishVersion(ctx, &v); err != nil {
					t.Fatal(err)
				}
				if err := repo.SetCurrentVersion(ctx, lf.ID, v.ID); err != nil {
					t.Fatal(err)
				}
				return v
			}
			v1 := leaf.ArtifactVersion{VersionLabel: "unversioned", ExecutionConfig: lf.ExecutionConfig}
			if !tc.initialPublish {
				v1 = publish("v1")
			}
			generateLeafWUs(t, env, lf.ID, 1)
			pub := genVolunteerKey(t)
			cli := registerHLVolunteerWithRuntimes(t, env, ctx, pub, "CLI", []string{"WASM"})
			bc := newBrowserClient(env.httpURL)
			browser := bc.register(t, []string{"WASM"}, false, nil)
			ids := []string{lf.ID.String()}
			out := []byte(`{"result":"same"}`)
			var unit string
			assign := func(browser bool, want leaf.ArtifactVersion) {
				t.Helper()
				var id, url, checksum string
				if browser {
					w := bc.requestWork(t, ids)
					if w == nil {
						t.Fatal("no browser assignment")
					}
					id, url, checksum = w.WorkUnitID, w.ExecutionSpec.Binaries["wasm"], w.ExecutionSpec.BinaryChecksums["wasm"]
				} else {
					// The cache refills asynchronously. Poll until it has staged the
					// copy, then start it explicitly even if its flush is still due.
					var w *lettucev1.WorkUnitAssignment
					for w == nil {
						resp, err := env.grpc.RequestWorkUnit(signFor(t, ctx, pub), &lettucev1.RequestWorkUnitRequest{
							VolunteerId: cli, PublicKey: pub, LeafIds: ids, MaxAssignments: 1,
						})
						if err != nil {
							t.Fatal(err)
						}
						if len(resp.Assignments) == 0 {
							time.Sleep(100 * time.Millisecond)
							continue
						}
						w = resp.Assignments[0]
					}
					id, url, checksum = w.WorkUnitId, w.ExecutionSpec.Binaries["wasm"], w.ExecutionSpec.BinaryChecksums["wasm"]
					start, err := env.grpc.StartWork(signFor(t, ctx, pub), &lettucev1.StartWorkRequest{WorkUnitId: id, VolunteerId: cli})
					if err != nil || !start.GetOk() {
						t.Fatalf("StartWork: %v %v", start, err)
					}
				}
				if unit != "" && unit != id {
					t.Fatalf("got a different work unit %s", id)
				}
				unit = id
				if url != want.ExecutionConfig.Binaries["wasm"] || checksum != want.ExecutionConfig.BinaryChecksums["wasm"] {
					t.Errorf("received %s with checksum %s, want the %s module", url, checksum, want.VersionLabel)
				}
			}
			submit := func(browser bool) {
				t.Helper()
				if browser {
					bc.submitResult(t, unit, out)
				} else {
					submitWUResult(t, env, ctx, cli, pub, unit, out)
				}
			}
			assign(tc.browserFirst, v1)
			v2 := publish("v2")
			if tc.differentVersions {
				submit(tc.browserFirst)
				// Simulate inconsistent historical dispatch. After the first v1
				// result, force the next assignment to use v2.
				if _, err := env.pool.Exec(ctx, "UPDATE work_units SET pinned_artifact_version_id=$1 WHERE id=$2", v2.ID, unit); err != nil {
					t.Fatal(err)
				}
				assign(!tc.browserFirst, v2)
			} else {
				assign(!tc.browserFirst, v1)
				submit(tc.browserFirst)
			}
			submit(!tc.browserFirst)
			var total, stamped, agreed, credits, accounts, distinct int
			if err := env.pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT artifact_version_id), count(*) FILTER (WHERE artifact_version_id=$2),
				count(*) FILTER (WHERE validation_status='AGREED') FROM results WHERE work_unit_id=$1`,
				unit, v1.ID).Scan(&total, &distinct, &stamped, &agreed); err != nil {
				t.Fatal(err)
			}
			if err := env.pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT volunteer_id) FILTER (WHERE volunteer_id IN ($2,$3) AND credit_amount > 0)
				FROM credit_ledger WHERE leaf_id=$1`, lf.ID, cli, browser).Scan(&credits, &accounts); err != nil {
				t.Fatal(err)
			}
			wantStamped, wantAgreed, wantDistinct := 2, 2, 1
			if tc.differentVersions {
				wantStamped, wantAgreed, wantDistinct = 1, 0, 2
			}
			if tc.initialPublish {
				wantStamped, wantDistinct = 0, 0
			}
			if distinct != wantDistinct {
				t.Errorf("got %d distinct versions, want %d", distinct, wantDistinct)
			}
			var state string
			if err := env.pool.QueryRow(ctx, "SELECT state FROM work_units WHERE id=$1", unit).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if (state == "VALIDATED") != (wantAgreed == 2) {
				t.Errorf("got work unit state %s with %d distinct versions", state, distinct)
			}
			if total != 2 || stamped != wantStamped || agreed != wantAgreed || credits != wantAgreed || accounts != wantAgreed {
				t.Errorf("rows=%d v1=%d agreed=%d credits=%d accounts=%d, want 2/%d/%d/%d/%d", total, stamped, agreed, credits, accounts, wantStamped, wantAgreed, wantAgreed, wantAgreed)
			}
		})
	}
}

// --- Scenario 5: Non-WASM Volunteer Excluded ---

func TestV093E2E_NonWASMVolunteerExcluded(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	userID := createTestUser(t, env.pool, ctx, "v093-excl")

	// Create WASM-only leaf.
	wasmLeaf := createHLLeaf(t, env, ctx, userID, hlLeafOpts{
		Name:        "WASM Exclusion Leaf",
		TaskPattern: leaf.PatternParameterSweep,
		ExecConfig: leaf.ExecutionConfig{
			Runtime:         "WASM",
			BinaryChecksums: map[string]string{"wasm": wasmTestChecksum},
			Binaries:        map[string]string{"wasm": "https://example.com/bin/module.wasm"},
			MaxMemoryMB:     2048,
			MaxDiskMB:       5120,
			MaxCPUSeconds:   1800,
		},
		ValConfig:    defaultHLValConfig(),
		FTConfig:     defaultFTConfig(),
		DataConfig:   defaultDataConfig(),
		CreditConfig: leaf.CreditConfig{CreditPerValidatedWorkUnit: 1.0},
	})

	generateLeafWUs(t, env, wasmLeaf.ID, 5)

	// Register NATIVE-only volunteer via gRPC.
	volPub := genVolunteerKey(t)
	volID := registerHLVolunteer(t, env, ctx, volPub, "Native Only Vol")

	// Request work → should get NO_WORK_AVAILABLE (server returns NotFound).
	requestWUExpectNone(t, env, ctx, volID, volPub, []string{wasmLeaf.ID.String()})
}

// --- Scenario 6: Ed25519 Auth Verification ---

func TestV093E2E_Ed25519AuthVerification(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()

	// Register a valid browser volunteer.
	bc := newBrowserClient(env.httpURL)
	volID := bc.register(t, []string{"WASM"}, false, nil)
	if volID == "" {
		t.Fatal("registration should succeed")
	}

	// Subtest: valid signature → 200 or 404 (no work, but auth passes).
	t.Run("valid_signature", func(t *testing.T) {
		body := map[string]any{
			"leaf_ids":      []string{},
			"max_memory_mb": 4096,
			"max_disk_mb":   51200,
			"has_gpu":       false,
			"gpu_vendors":   []string{},
		}
		resp := bc.signedPost(t, "/api/v1/volunteers/request-work", body)
		defer resp.Body.Close()
		// 200 (got work) or 404 (no work available) — both mean auth passed.
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
			t.Errorf("valid signature: want 200 or 404, got %d", resp.StatusCode)
		}
	})

	// Subtest: wrong signature → 401.
	t.Run("wrong_signature", func(t *testing.T) {
		// Sign with a different key than the one in the auth header.
		_, wrongPriv, _ := ed25519.GenerateKey(nil)
		body := map[string]any{
			"leaf_ids":      []string{},
			"max_memory_mb": 4096,
			"max_disk_mb":   51200,
		}
		// Use bc's public key but wrong private key to sign.
		resp := signedPostWithKey(t, env.httpURL, "/api/v1/volunteers/request-work", body, bc.publicKey, wrongPriv)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("wrong signature: want 401, got %d", resp.StatusCode)
		}
	})

	// Subtest: expired timestamp → 401.
	t.Run("expired_timestamp", func(t *testing.T) {
		body := map[string]any{
			"leaf_ids":      []string{},
			"max_memory_mb": 4096,
			"max_disk_mb":   51200,
		}
		bodyBytes, _ := json.Marshal(body)
		// Use a timestamp 10 minutes in the past.
		ts := fmt.Sprintf("%d", time.Now().Add(-10*time.Minute).Unix())
		bodyHash := sha256Hex(bodyBytes)
		message := fmt.Sprintf("%s:%s:%s:%s", ts, "POST", "/api/v1/volunteers/request-work", bodyHash)
		sig := ed25519.Sign(bc.privateKey, []byte(message))
		authHeader := fmt.Sprintf("Ed25519 %s:%s:%s",
			base64.RawURLEncoding.EncodeToString(bc.publicKey),
			base64.RawURLEncoding.EncodeToString(sig),
			ts)

		req, _ := http.NewRequest("POST", env.httpURL+"/api/v1/volunteers/request-work",
			bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("expired timestamp request: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("expired timestamp: want 401, got %d", resp.StatusCode)
		}
	})

	// Subtest: no auth header → 401.
	t.Run("no_auth_header", func(t *testing.T) {
		body := map[string]any{
			"leaf_ids":      []string{},
			"max_memory_mb": 4096,
			"max_disk_mb":   51200,
		}
		bodyBytes, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", env.httpURL+"/api/v1/volunteers/request-work",
			bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		// Deliberately omit Authorization header.
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("no auth header request: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("no auth header: want 401, got %d", resp.StatusCode)
		}
	})
}
