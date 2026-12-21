package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type artifactTestTransport func(*http.Request) (*http.Response, error)

func (f artifactTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestArtifactDownloadAllowsLargeTransfer(t *testing.T) {
	c := NewGuardedHTTPClient()
	var allowed time.Duration
	c.Transport = artifactTestTransport(func(r *http.Request) (*http.Response, error) {
		if deadline, ok := r.Context().Deadline(); ok {
			allowed = time.Until(deadline)
		}
		return nil, fmt.Errorf("fixture stops before any transfer")
	})
	a := SharedArtifact{Name: "weights", URL: "https://example.org/model", SHA256: strings.Repeat("a", 64), SizeBytes: 5 << 30}
	_, _ = EnsureSharedArtifacts(t.Context(), t.TempDir(), c, []SharedArtifact{a}, nil)
	if allowed < 430*time.Second {
		t.Errorf("whole transfer timeout %s for 5 GiB", allowed.Round(time.Second))
	}
}
func TestArtifactCacheRechecksContentAndRejectsTruncatedResume(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	c := &http.Client{Transport: artifactTestTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("one")), ContentLength: 3}, nil
	})}
	a := []SharedArtifact{{Name: "weights", URL: "https://example.org/model", SHA256: sha256HexBytes([]byte("one")), SizeBytes: 3}}
	fetch := func() string {
		p, err := EnsureSharedArtifacts(t.Context(), dir, c, a, nil)
		if err != nil {
			t.Fatal(err)
		}
		return p["weights"]
	}
	p := fetch()
	if err := os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(fetch()); err != nil || string(data) != "one" {
		t.Errorf("wrong cached content %q after %d fetches", data, calls)
	}
	if err := os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveCachedArtifactPaths(dir, a); err == nil {
		t.Errorf("truncated file accepted on resume")
	}
}

func TestArtifactRangeRecovery(t *testing.T) {
	for _, mode := range []string{"resume", "restart", "bad prefix", "wrong range"} {
		t.Run(mode, func(t *testing.T) {
			data := t.TempDir()
			dir := SharedArtifactCacheDir(data)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			a := SharedArtifact{Name: "mesh", URL: "https://example.org/mesh", SHA256: sha256HexBytes([]byte("abcdef")), SizeBytes: 6}
			partial := filepath.Join(dir, a.SHA256+".part")
			prefix := "abc"
			if mode == "bad prefix" {
				prefix = "xyz"
			}
			if err := os.WriteFile(partial, []byte(prefix), 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			client := &http.Client{Transport: artifactTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				payload := "abcdef"
				code := 200
				header := http.Header{}
				if calls == 1 {
					if r.Header.Get("Range") != "bytes=3-" {
						t.Errorf("no resume: %v", r.Header)
					}
					if mode != "restart" {
						payload = "def"
						code = 206
						header.Set("Content-Range", "bytes 3-5/6")
						if mode == "wrong range" {
							header.Set("Content-Range", "bytes 1-3/6")
						}
					}
				} else if r.Header.Get("Range") != "" {
					t.Error("second request must restart")
				}
				return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(payload)), ContentLength: int64(len(payload))}, nil
			})}
			b := a
			b.Name = "alternate"
			cached, missing := SharedArtifactSpace(data, []SharedArtifact{a, b})
			if cached != 0 || missing != 3 {
				t.Fatalf("partial cached=%d missing=%d", cached, missing)
			}
			paths, err := EnsureSharedArtifacts(t.Context(), data, client, []SharedArtifact{a, b}, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if mode == "wrong range" || mode == "bad prefix" {
				want = 2
			}
			if calls != want || paths["mesh"] != paths["alternate"] {
				t.Errorf("calls=%d paths=%v", calls, paths)
			}
			cached, missing = SharedArtifactSpace(data, []SharedArtifact{a, b})
			if cached != 6 || missing != 0 {
				t.Fatalf("warm cached=%d missing=%d", cached, missing)
			}
			if _, err := os.Stat(partial); !os.IsNotExist(err) {
				t.Fatal("partial not consumed")
			}
		})
	}
}

func TestSharedArtifactReservationAndBudget(t *testing.T) {
	var spec ExecutionSpec
	if err := json.Unmarshal([]byte(`{"ModelArtifacts":[{"Name":"mesh","URL":"https://example.org/mesh","SHA256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","SizeBytes":4097}],"MaxDiskMB":256}`), &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.SharedArtifacts) != 1 || spec.MaxDiskMB != 256 {
		t.Fatalf("lost old file pin %+v", spec)
	}
	wu := &WorkUnit{ExecutionSpec: spec}
	data := t.TempDir()
	client := &http.Client{Transport: artifactTestTransport(func(*http.Request) (*http.Response, error) {
		t.Error("download started before capacity check or after expiry")
		return nil, errors.New("unexpected transfer")
	})}
	_, err := prepareSharedArtifacts(t.Context(), wu, data, client, nil, func(bytes int64, workspace int32, _ string) error {
		if bytes != 4097 || workspace != 256 {
			t.Fatalf("bytes=%d workspace=%d", bytes, workspace)
		}
		return errors.New("budget exceeded")
	})
	if !errors.Is(err, ErrArtifactSpace) {
		t.Errorf("got %v", err)
	}
	wu.ReservedUntilUnix = time.Now().Add(-time.Second).Unix()
	_, err = prepareSharedArtifacts(t.Context(), wu, data, client, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired lease: %v", err)
	}
}

func TestSharedArtifactInterruptedConnection(t *testing.T) {
	data := t.TempDir()
	a := SharedArtifact{Name: "mesh", URL: "https://example.org/mesh", SHA256: sha256HexBytes([]byte("abcdef")), SizeBytes: 6}
	calls := 0
	client := &http.Client{Transport: artifactTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			reader, writer := io.Pipe()
			go func() { _, _ = writer.Write([]byte("abc")); _ = writer.CloseWithError(io.ErrUnexpectedEOF) }()
			return &http.Response{StatusCode: 200, Body: reader, ContentLength: 6}, nil
		}
		if r.Header.Get("Range") != "bytes=3-" {
			t.Errorf("resume header=%v", r.Header)
		}
		header := http.Header{}
		header.Set("Content-Range", "bytes 3-5/6")
		return &http.Response{StatusCode: 206, Header: header, Body: io.NopCloser(strings.NewReader("def")), ContentLength: 3}, nil
	})}
	files := []SharedArtifact{a}
	if _, err := EnsureSharedArtifacts(t.Context(), data, client, files, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("interrupted=%v", err)
	}
	if _, err := ResolveCachedArtifactPaths(data, files); err == nil {
		t.Error("partial exposed")
	}
	_, err := executionArtifacts(t.Context(), &WorkUnit{ExecutionSpec: ExecutionSpec{SharedArtifacts: files}}, data, client, nil, nil)
	if err != nil || calls != 2 {
		t.Fatalf("resume=%v calls=%d", err, calls)
	}
}
