package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestSharedArtifactAssignmentVerifiesEveryFile(t *testing.T) {
	payload := map[string]string{"mesh": "points", "index": "offsets"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload[strings.TrimPrefix(r.URL.Path, "/")]))
	}))
	defer srv.Close()
	spec := &lettucev1.ExecutionSpec{}
	for _, name := range []string{"mesh", "index"} {
		spec.SharedArtifacts = append(spec.SharedArtifacts, &lettucev1.SharedArtifact{
			Name: name, Url: srv.URL + "/" + name, Sha256: sha256HexBytes([]byte(payload[name])), SizeBytes: int64(len(payload[name])),
		})
	}
	files := WorkUnitFromProto(&lettucev1.WorkUnitAssignment{ExecutionSpec: spec}).ExecutionSpec.SharedArtifacts
	paths, err := EnsureSharedArtifacts(t.Context(), t.TempDir(), srv.Client(), files, newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range payload {
		got, err := os.ReadFile(paths[name])
		if err != nil || string(got) != want {
			t.Fatalf("file %q: got %q, %v, want %q", name, got, err, want)
		}
	}
	files[1].SHA256 = strings.Repeat("a", 64)
	if _, err := EnsureSharedArtifacts(t.Context(), t.TempDir(), srv.Client(), files, newTestLogger()); err == nil || !strings.Contains(strings.ToLower(err.Error()), "sha256 mismatch") {
		t.Errorf("bad digest on the second file: %v, want verification failure", err)
	}
}

func TestEnsureSharedArtifacts_CachesAcrossWorkUnitsAndVerifiesSHA256(t *testing.T) {
	payload := []byte("fake-gguf-weights-payload-v1")
	digest := sha256HexBytes(payload)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	arts := []SharedArtifact{{
		Name:      "table.bin",
		URL:       srv.URL + "/artifacts/table.bin",
		SHA256:    digest,
		SizeBytes: int64(len(payload)),
	}}

	// First unit downloads and verifies.
	paths1, err := EnsureSharedArtifacts(context.Background(), dataDir, srv.Client(), arts, logger)
	if err != nil {
		t.Fatalf("first EnsureSharedArtifacts: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("HTTP hits after first unit = %d, want 1", got)
	}

	// Second unit reuses {dataDir}/cache/artifacts/<sha256> with zero network traffic.
	paths2, err := EnsureSharedArtifacts(context.Background(), dataDir, srv.Client(), arts, logger)
	if err != nil {
		t.Fatalf("second EnsureSharedArtifacts: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("HTTP hits after cached second unit = %d, want 1", got)
	}
	if paths1["table.bin"] != paths2["table.bin"] {
		t.Errorf("cache path mismatch: %q vs %q", paths1, paths2)
	}
	if gotBytes := CachedSharedArtifactBytes(dataDir, arts); gotBytes != int64(len(payload)) {
		t.Errorf("CachedSharedArtifactBytes = %d, want %d", gotBytes, len(payload))
	}
}

func TestConflictingSizePreservesVerifiedArtifact(t *testing.T) {
	dir := t.TempDir()
	data := []byte("hello")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	a := SharedArtifact{Name: "original", URL: srv.URL, SHA256: sha256HexBytes(data), SizeBytes: int64(len(data))}
	fetch := func(a SharedArtifact) error {
		_, err := EnsureSharedArtifacts(t.Context(), dir, srv.Client(), []SharedArtifact{a}, nil)
		return err
	}
	if err := fetch(a); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{6, 4} {
		b := a
		b.Name = "conflicting"
		b.SizeBytes = size
		if err := fetch(b); err == nil {
			t.Fatal("accepted incorrect size")
		}
		if _, err := ResolveCachedArtifactPaths(dir, []SharedArtifact{a}); err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("downloaded %d times", hits.Load())
	}
}

func TestRefusedArtifactPreparationPreservesOnlyPriorInputs(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	data := []byte("hello")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	defer srv.Close()
	for _, kind := range []string{"container", "native"} {
		t.Run(kind, func(t *testing.T) {
			a := SharedArtifact{Name: "mesh", URL: srv.URL, SHA256: sha256HexBytes(data), SizeBytes: int64(len(data))}
			wu := &WorkUnit{ID: id, InputData: make([]byte, 2<<20), ParametersJSON: `{"run":2}`, ExecutionSpec: ExecutionSpec{SharedArtifacts: []SharedArtifact{a}}}
			var rt Runtime
			var root, work, input, params string
			allow := false
			refuse := func(int64, int32, string) error {
				if allow {
					return nil
				}
				return errors.New("disk refused")
			}
			if kind == "container" {
				cr, dir := newTestContainerRuntime(t, &MockDockerClient{})
				cr.httpClient = srv.Client()
				cr.SetArtifactBudget(refuse)
				wu.ExecutionSpec.Image = "example/runner:1"
				root = dir
				work = filepath.Join(root, "container-work", id)
				input = filepath.Join(work, "input")
				params = "parameters.json"
				rt = cr
			} else {
				root = t.TempDir()
				nr := NewNativeRuntime(root, newTestLogger())
				nr.httpClient = srv.Client()
				nr.SetArtifactBudget(refuse)
				wu.ExecutionSpec.Binaries = map[string]string{platformKey(): srv.URL}
				wu.ExecutionSpec.BinaryChecksums = map[string]string{platformKey(): a.SHA256}
				work = filepath.Join(root, "work", id)
				input = work
				params = "params.json"
				rt = nr
			}
			prior := []string{filepath.Join(work, "checkpoint", "state"), filepath.Join(SharedArtifactCacheDir(root), a.SHA256+".part")}
			for _, path := range prior {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 0; attempt < 3; attempt++ {
				if attempt == 2 {
					wu.InputData = nil
					wu.InputDataURL = srv.URL
					for _, name := range []string{"input.dat", params} {
						path := filepath.Join(input, name)
						if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
							t.Fatal(err)
						}
						prior = append(prior, path)
					}
				}
				if prep, err := rt.Prepare(t.Context(), wu); prep != nil || !errors.Is(err, ErrArtifactSpace) {
					t.Fatalf("unexpected prep=%v, err=%v", prep, err)
				}
				if staged, err := filepath.Glob(filepath.Join(input, ".inputs-*")); err != nil || len(staged) != 0 {
					t.Fatalf("staging left on disk: %v (%v)", staged, err)
				}
				if attempt < 2 {
					for _, name := range []string{"input.dat", params} {
						if st, err := os.Stat(filepath.Join(input, name)); err == nil {
							t.Errorf("%s retained %d bytes", name, st.Size())
						} else if !os.IsNotExist(err) {
							t.Fatal(err)
						}
					}
				}
				for _, path := range prior {
					if got, err := os.ReadFile(path); err != nil || string(got) != "old" {
						t.Errorf("changed %s (%d bytes, %v)", path, len(got), err)
					}
				}
			}
			// A successful retry still publishes both files in their normal locations.
			allow = true
			prep, err := rt.Prepare(t.Context(), wu)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Cleanup(prep)
			for name, want := range map[string]string{"input.dat": string(data), params: wu.ParametersJSON} {
				got, err := os.ReadFile(filepath.Join(input, name))
				if err != nil || string(got) != want {
					t.Errorf("%s after retry = %q, %v", name, got, err)
				}
			}
		})
	}
}

func TestTaskInputsRollBackFailedInstall(t *testing.T) {
	for _, prior := range []bool{true, false} {
		dir := t.TempDir()
		wu := &WorkUnit{InputData: []byte("new"), ParametersJSON: "{}", ExecutionSpec: ExecutionSpec{SharedArtifacts: []SharedArtifact{{Name: "mesh"}}}}
		target := filepath.Join(dir, "input.dat")
		if prior {
			if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(dir, "parameters.json"), 0700); err != nil {
			t.Fatal(err)
		}
		inputs, err := stageTaskInputs(dir, wu)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inputs.path("input.dat"), wu.InputData, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inputs.path("parameters.json"), []byte(wu.ParametersJSON), 0600); err != nil {
			t.Fatal(err)
		}
		if err := inputs.install(); err == nil {
			t.Fatal("installed over a directory")
		}
		inputs.cleanup(slog.Default())
		b, err := os.ReadFile(target)
		if prior && (err != nil || string(b) != "old") || !prior && !os.IsNotExist(err) {
			t.Errorf("prior=%t, input after failure %q, %v", prior, b, err)
		}
		if st, err := os.Stat(filepath.Join(dir, "parameters.json")); err != nil || !st.IsDir() {
			t.Fatal("changed existing directory")
		}
	}
}

func TestEnsureSharedArtifacts_RejectsDigestAndSizeMismatch(t *testing.T) {
	payload := []byte("tampered-model-weights")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	// Wrong SHA-256 fails closed and leaves nothing in cache.
	wrongDigest := strings.Repeat("a", 64)
	dataDir := t.TempDir()
	_, err := EnsureSharedArtifacts(context.Background(), dataDir, srv.Client(), []SharedArtifact{{
		Name:   "bad.gguf",
		URL:    srv.URL + "/bad.gguf",
		SHA256: wrongDigest,
	}}, logger)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(SharedArtifactCacheDir(dataDir), wrongDigest)); !os.IsNotExist(statErr) {
		t.Fatalf("tampered download must not be committed to cache: %v", statErr)
	}

	// Wrong declared SizeBytes fails closed even if SHA-256 matches.
	_, err = EnsureSharedArtifacts(context.Background(), t.TempDir(), srv.Client(), []SharedArtifact{{
		Name:      "size.gguf",
		URL:       srv.URL + "/size.gguf",
		SHA256:    sha256HexBytes(payload),
		SizeBytes: int64(len(payload) + 10),
	}}, logger)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch error, got %v", err)
	}
}

func TestContainerRuntime_SharedArtifactsMountedReadOnlyAndProtectedFromImageVolume(t *testing.T) {
	weights := []byte("gguf-model-bytes")
	digest := sha256HexBytes(weights)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(weights)
	}))
	defer srv.Close()

	mock := &MockDockerClient{
		ImageDeclaredVolumesFn: func(ctx context.Context, ref string) ([]string, error) {
			return []string{"/artifacts", "/scratch"}, nil
		},
	}
	cr, _ := newTestContainerRuntime(t, mock)
	cr.httpClient = srv.Client()

	wu := &WorkUnit{
		ID:     "22222222-3333-4444-8555-666666666666",
		LeafID: "leaf-llm",
		ExecutionSpec: ExecutionSpec{
			Image: "ghcr.io/example/inference-runner:v1",
			SharedArtifacts: []SharedArtifact{{
				Name:      "model.gguf",
				URL:       srv.URL + "/model.gguf",
				SHA256:    digest,
				SizeBytes: int64(len(weights)),
			}},
		},
	}

	prep, err := cr.Prepare(context.Background(), wu)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer cr.Cleanup(prep)

	_ = os.WriteFile(filepath.Join(prep.WorkDir, "output", "output.dat"), []byte(`{"status":"ok"}`), 0o644)

	if _, err := cr.Execute(context.Background(), wu, prep); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	cfg := mock.LastCreateConfig
	wantBindSuffix := ":/artifacts/model.gguf:ro"
	foundBind := false
	for _, b := range cfg.Binds {
		if strings.HasSuffix(b, wantBindSuffix) {
			foundBind = true
		}
	}
	if !foundBind {
		t.Errorf("container Binds = %v, missing read-only mount %s", cfg.Binds, wantBindSuffix)
	}
	if _, bounded := cfg.TmpfsMounts["/artifacts"]; !bounded {
		t.Error("unbound parent volume must remain bounded")
	}
	if _, ok := cfg.TmpfsMounts["/scratch"]; !ok {
		t.Errorf("expected unrelated VOLUME /scratch to still be neutralized: %v", cfg.TmpfsMounts)
	}

	envMap := make(map[string]string, len(cfg.Env))
	for _, kv := range cfg.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if got := envMap["LETTUCE_ARTIFACTS_DIR"]; got != "/artifacts" {
		t.Errorf("unexpected artifact directory: %q", got)
	}
	if envMap["LETTUCE_ARTIFACTS_JSON"] != `{"model.gguf":"/artifacts/model.gguf"}` {
		t.Errorf("unexpected manifest %v", envMap)
	}
	if _, exists := envMap["LETTUCE_MODEL_PATH"]; exists {
		t.Error("unexpected default file")
	}
}

func TestNativeRuntime_SharedArtifactsExposedViaEnvAndSurviveCleanup(t *testing.T) {
	const modelReaderSource = `package main

import (
 "encoding/json"
	"os"
)

func main() {
	var files map[string]string
 if err:=json.Unmarshal([]byte(os.Getenv("LETTUCE_ARTIFACTS_JSON")),&files);err!=nil{os.Exit(1)}
 modelPath := files["reference.bin"]
	data, err := os.ReadFile(modelPath)
	if err != nil {
		os.Exit(2)
	}
	outFile := os.Getenv("LETTUCE_OUTPUT_FILE")
	_ = os.WriteFile(outFile, data, 0o644)
}
`
	binPath := buildTestBinary(t, "file-reader", modelReaderSource)
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read test binary: %v", err)
	}
	binDigest := sha256HexBytes(binBytes)

	modelPayload := []byte("READ-ONLY-INPUT")
	modelDigest := sha256HexBytes(modelPayload)

	var modelDownloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bin":
			_, _ = w.Write(binBytes)
		case "/weights.gguf":
			modelDownloads.Add(1)
			_, _ = w.Write(modelPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	nr := NewNativeRuntime(dataDir, logger)
	nr.httpClient = srv.Client()

	pk := platformKey()
	makeWU := func(id string) *WorkUnit {
		return &WorkUnit{
			ID:     id,
			LeafID: "leaf-metal-llm",
			ExecutionSpec: ExecutionSpec{
				Binaries:        map[string]string{pk: srv.URL + "/bin"},
				BinaryChecksums: map[string]string{pk: binDigest},
				SharedArtifacts: []SharedArtifact{{
					Name:      "reference.bin",
					URL:       srv.URL + "/weights.gguf",
					SHA256:    modelDigest,
					SizeBytes: int64(len(modelPayload)),
				}},
			},
		}
	}

	// The native task reads a named file from the shared directory.
	wu1 := makeWU("33333333-4444-4555-8666-777777777771")
	prep1, err := nr.Prepare(context.Background(), wu1)
	if err != nil {
		t.Fatalf("Prepare unit 1: %v", err)
	}
	res1, err := nr.Execute(context.Background(), wu1, prep1)
	if err != nil {
		t.Fatalf("Execute unit 1: %v", err)
	}
	if res1.ExitCode != 0 || string(res1.OutputData) != string(modelPayload) {
		t.Fatalf("unit 1 exit=%d output=%q, want %q", res1.ExitCode, res1.OutputData, modelPayload)
	}
	if err := nr.Cleanup(prep1); err != nil {
		t.Fatalf("Cleanup unit 1: %v", err)
	}

	// Unit 2: cache hit on GGUF after unit 1's workDir cleanup (zero extra GGUF downloads).
	wu2 := makeWU("33333333-4444-4555-8666-777777777772")
	prep2, err := nr.Prepare(context.Background(), wu2)
	if err != nil {
		t.Fatalf("Prepare unit 2: %v", err)
	}
	defer nr.Cleanup(prep2)
	res2, err := nr.Execute(context.Background(), wu2, prep2)
	if err != nil {
		t.Fatalf("Execute unit 2: %v", err)
	}
	if res2.ExitCode != 0 || string(res2.OutputData) != string(modelPayload) {
		t.Fatalf("unit 2 exit=%d output=%q, want %q", res2.ExitCode, res2.OutputData, modelPayload)
	}
	if got := modelDownloads.Load(); got != 1 {
		t.Errorf("model HTTP downloads across 2 units = %d, want 1", got)
	}
}
