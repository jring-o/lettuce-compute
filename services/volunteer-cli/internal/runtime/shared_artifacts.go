package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/netlimit"
)

// UnmarshalJSON preserves file pins when resuming state written before the
// execution field was renamed. New state always writes SharedArtifacts.
func (s *ExecutionSpec) UnmarshalJSON(data []byte) error {
	type current ExecutionSpec
	var old struct {
		current
		ModelArtifacts []SharedArtifact
	}
	if err := json.Unmarshal(data, &old); err != nil {
		return err
	}
	if old.SharedArtifacts == nil {
		old.SharedArtifacts = old.ModelArtifacts
	}
	*s = ExecutionSpec(old.current)
	return nil
}

// DefaultMaxSharedArtifactBytes is the hard limit for one named input.
const DefaultMaxSharedArtifactBytes int64 = 64 << 30

var (
	safeArtifactName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	artifactDigest   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// Serialize writers for the same content, including canceled transfers,
	// without allocating a permanent lock for every distinct file ever used.
	artifactLocks = sync.OnceValue(func() []chan struct{} {
		locks := make([]chan struct{}, 256)
		for i := range locks {
			locks[i] = make(chan struct{}, 1)
		}
		return locks
	})
)

func SharedArtifactCacheDir(dataDir string) string {
	return filepath.Join(dataDir, "cache", "artifacts")
}

func ValidateSharedArtifact(a SharedArtifact) error {
	if !safeArtifactName.MatchString(a.Name) || strings.Contains(a.Name, "..") || !filepath.IsLocal(a.Name) || strings.HasSuffix(a.Name, ".") {
		return fmt.Errorf("invalid shared artifact name %q", a.Name)
	}
	if strings.TrimSpace(a.URL) == "" || !artifactDigest.MatchString(a.SHA256) {
		return fmt.Errorf("shared artifact %q requires a URL and lowercase SHA-256", a.Name)
	}
	if a.SizeBytes < 0 || a.SizeBytes > DefaultMaxSharedArtifactBytes {
		return fmt.Errorf("shared artifact %q size_bytes out of range", a.Name)
	}
	return nil
}

func validateArtifactSet(files []SharedArtifact) error {
	if len(files) > 16 {
		return fmt.Errorf("at most 16 shared artifacts are allowed")
	}
	seen := make(map[string]bool, len(files))
	sizes := make(map[string]int64, len(files))
	for _, a := range files {
		if err := ValidateSharedArtifact(a); err != nil {
			return err
		}
		key := strings.ToLower(a.Name)
		if seen[key] {
			return fmt.Errorf("duplicate shared artifact name %q", a.Name)
		}
		seen[key] = true
		if size, ok := sizes[a.SHA256]; ok && size != a.SizeBytes {
			return fmt.Errorf("inconsistent size for shared artifact %q", a.Name)
		}
		sizes[a.SHA256] = a.SizeBytes
	}
	return nil
}

func (a SharedArtifact) MaxBytes() int64 {
	if a.SizeBytes > 0 && a.SizeBytes <= DefaultMaxSharedArtifactBytes {
		return a.SizeBytes
	}
	return DefaultMaxSharedArtifactBytes
}

// Cache the last verified file identity for free-space checks, which run on
// every scheduler tick. Never use a filename or a length alone as proof.
var verifiedArtifacts sync.Map // cache path -> os.FileInfo

func matchesArtifact(info os.FileInfo, a SharedArtifact) bool {
	return info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= a.MaxBytes() && (a.SizeBytes == 0 || info.Size() == a.SizeBytes)
}

func sameArtifactFile(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func verifyArtifact(path string, a SharedArtifact, allowMemo bool) bool {
	ok, _ := checkArtifact(path, a, allowMemo)
	return ok
}

// Only missing or corrupt bytes warrant a download. A bad declaration or
// a read error must not evict content that other computations rely on.
func checkArtifact(path string, a SharedArtifact, allowMemo bool) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		verifiedArtifacts.Delete(path)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("unexpected cache entry")
	}
	if info.Size() == 0 || info.Size() > DefaultMaxSharedArtifactBytes {
		verifiedArtifacts.Delete(path)
		return false, nil
	}
	prev, ok := verifiedArtifacts.Load(path)
	if !allowMemo || !ok || !sameArtifactFile(info, prev.(os.FileInfo)) {
		hash, err := fileChecksumSHA256(path)
		if err != nil {
			return false, err
		}
		after, err := os.Lstat(path)
		if err != nil || !sameArtifactFile(info, after) {
			return false, fmt.Errorf("shared artifact changed during verification")
		}
		if hash != a.SHA256 {
			verifiedArtifacts.Delete(path)
			return false, nil
		}
		verifiedArtifacts.Store(path, after)
	}
	if !matchesArtifact(info, a) {
		return false, fmt.Errorf("size mismatch: got %d, expected %d", info.Size(), a.SizeBytes)
	}
	return true, nil
}

// SharedArtifactSpace returns unique verified bytes and the upper bound on
// missing bytes. A declaration without a size reserves the full file limit.
func SharedArtifactSpace(dataDir string, files []SharedArtifact) (cached, missing int64) {
	cached, _, missing = SharedArtifactStorage(dataDir, files)
	return
}

// SharedArtifactStorage separates verified cache hits from partial files.
// Both already occupy disk, but only a verified hit is ready for execution.
func SharedArtifactStorage(dataDir string, files []SharedArtifact) (cached, partial, missing int64) {
	seen := make(map[string]bool, len(files))
	for _, a := range files {
		if !artifactDigest.MatchString(a.SHA256) || seen[a.SHA256] {
			continue
		}
		seen[a.SHA256] = true
		path := filepath.Join(SharedArtifactCacheDir(dataDir), a.SHA256)
		if verifyArtifact(path, a, true) {
			if info, err := os.Lstat(path); err == nil && matchesArtifact(info, a) {
				cached += info.Size()
				continue
			}
		}
		extra := a.MaxBytes()
		// A resumed file appends the remaining bytes or truncates its partial
		// before restarting. Count that prefix as disk in use, never as verified.
		if part, err := os.Lstat(path + ".part"); err == nil && part.Mode().IsRegular() {
			reused := min(part.Size(), extra)
			partial += reused
			extra -= reused
		}
		missing += extra
	}
	return
}

func CachedSharedArtifactBytes(dataDir string, files []SharedArtifact) int64 {
	cached, _ := SharedArtifactSpace(dataDir, files)
	return cached
}

// ArtifactBudget checks the actual pinned assignment after the image pull.
// Re-measure the budget under the same lock used for downloading because the
// catalog may be stale and several jobs can ask for the same free space.
type ArtifactBudget func(missingBytes int64, workspaceMB int32, image string) error

func (n *NativeRuntime) SetArtifactBudget(check ArtifactBudget)    { n.artifactBudget = check }
func (c *ContainerRuntime) SetArtifactBudget(check ArtifactBudget) { c.artifactBudget = check }

// ErrArtifactSpace marks a local capacity refusal before work starts.
var ErrArtifactSpace = errors.New("insufficient disk budget for shared files")

var artifactPreparation = make(chan struct{}, 1)

func executionArtifacts(ctx context.Context, wu *WorkUnit, dataDir string, client *http.Client, logger *slog.Logger, check ArtifactBudget) (map[string]string, error) {
	if paths, err := ResolveCachedArtifactPaths(dataDir, wu.ExecutionSpec.SharedArtifacts); err == nil {
		return paths, nil
	}
	// A resume can follow eviction or an interrupted download. Run-start has
	// already consumed the reservation, so the execution deadline now applies.
	return checkedArtifacts(ctx, wu, dataDir, client, logger, check)
}

func prepareSharedArtifacts(ctx context.Context, wu *WorkUnit, dataDir string, client *http.Client, logger *slog.Logger, check ArtifactBudget) (map[string]string, error) {
	if wu.ReservedUntilUnix > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(wu.ReservedUntilUnix, 0))
		defer cancel()
	}
	return checkedArtifacts(ctx, wu, dataDir, client, logger, check)
}

func checkedArtifacts(ctx context.Context, wu *WorkUnit, dataDir string, client *http.Client, logger *slog.Logger, check ArtifactBudget) (map[string]string, error) {
	files := wu.ExecutionSpec.SharedArtifacts
	if err := validateArtifactSet(files); err != nil {
		return nil, err
	}
	if check != nil {
		select {
		case artifactPreparation <- struct{}{}:
			defer func() { <-artifactPreparation }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		_, missing := SharedArtifactSpace(dataDir, files)
		if err := check(missing, wu.ExecutionSpec.MaxDiskMB, wu.ExecutionSpec.Image); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrArtifactSpace, err)
		}
	}
	return EnsureSharedArtifacts(ctx, dataDir, client, files, logger)
}

// EnsureSharedArtifacts retrieves all named inputs before execution. Interrupted
// downloads can be resumed, but partial files are never returned to a task.
func EnsureSharedArtifacts(ctx context.Context, dataDir string, client *http.Client, files []SharedArtifact, logger *slog.Logger) (map[string]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := validateArtifactSet(files); err != nil {
		return nil, err
	}
	dir := SharedArtifactCacheDir(dataDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create shared artifact cache: %w", err)
	}
	if client == nil {
		client = NewGuardedHTTPClient()
	}
	paths := make(map[string]string, len(files))
	for _, a := range files {
		p := filepath.Join(dir, a.SHA256)
		if err := ensureArtifact(ctx, client, p, a, logger); err != nil {
			return nil, fmt.Errorf("shared artifact %q: %w", a.Name, err)
		}
		paths[a.Name] = p
	}
	return paths, nil
}

func ensureArtifact(ctx context.Context, client *http.Client, p string, a SharedArtifact, logger *slog.Logger) error {
	prefix, _ := hex.DecodeString(a.SHA256[:2])
	lock := artifactLocks()[prefix[0]]
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if hit, err := checkArtifact(p, a, false); err != nil || hit {
		return err
	}
	if fi, err := os.Lstat(p); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("unexpected cache entry")
		}
		// Removing the stale name leaves any existing hard links attached to
		// the old inode. Native staging must check the link on every execution.
		if err := os.Chmod(p, 0600); err != nil {
			return err
		}
		if err := os.Remove(p); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	partial := p + ".part"
	// A slow but active stream has a size-aware budget. Cancellation or
	// reservation expiry always wins, including while a transfer is idle.
	budget := netlimit.Allowance(DefaultDownloadTimeout+time.Duration(a.MaxBytes()>>20)*time.Second, 0, a.MaxBytes())
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if err := downloadArtifact(ctx, client, partial, a); err != nil {
		return err
	}
	if err := os.Chmod(partial, 0444); err != nil {
		return err
	}
	if err := os.Rename(partial, p); err != nil {
		if verifyArtifact(p, a, false) {
			return nil
		}
		return err
	}
	if logger != nil {
		logger.Info("cached shared file", "name", a.Name, "digest_prefix", a.SHA256[:12])
	}
	return nil
}

func downloadArtifact(ctx context.Context, client *http.Client, partial string, a SharedArtifact) error {
	var offset int64
	if info, err := os.Lstat(partial); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected partial file")
		}
		offset = info.Size()
		if offset >= a.MaxBytes() {
			if verifyArtifact(partial, a, false) {
				verifiedArtifacts.Delete(partial)
				return nil
			}
			if err := os.Remove(partial); err != nil {
				return err
			}
			offset = 0
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Retry once from scratch if the server refuses the requested range or
	// the stored prefix belongs to a different version of the file.
	for {
		retry, err := transferArtifact(ctx, client, partial, a, offset)
		if !retry {
			return err
		}
		if removeErr := os.Remove(partial); removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
		if offset == 0 {
			return err
		}
		offset = 0
	}
}

type progressWriter struct {
	dst   io.Writer
	timer *time.Timer
	idle  time.Duration
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		w.timer.Reset(w.idle)
	}
	return n, err
}

// transferArtifact asks to discard the partial file only when it cannot be
// reused. A 200 response to Range restarts from zero with the same response.
func transferArtifact(parent context.Context, client *http.Client, partial string, a SharedArtifact, offset int64) (discard bool, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	c := *client
	c.Timeout = 0 // parent bounds the whole transfer, the timer bounds stalls
	c.CheckRedirect = boundedRedirect
	idle := netlimit.Allowance(DefaultDownloadTimeout, 0, 1<<20)
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()
	resp, err := c.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		offset = 0
	case http.StatusPartialContent:
		if offset == 0 || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", offset)) {
			return true, fmt.Errorf("invalid artifact range response")
		}
	case http.StatusRequestedRangeNotSatisfiable:
		return true, fmt.Errorf("artifact range unavailable")
	default:
		return false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > a.MaxBytes()-offset {
		return true, fmt.Errorf("artifact content-length exceeds size limit")
	}
	flags := os.O_CREATE | os.O_RDWR
	if offset == 0 {
		flags |= os.O_TRUNC
	}
	file, err := os.OpenFile(partial, flags, 0600)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
	}()
	h := sha256.New()
	if offset > 0 {
		if _, err = io.CopyN(h, file, offset); err != nil {
			return true, err
		}
	}
	dst := &progressWriter{dst: io.MultiWriter(file, h), timer: timer, idle: idle}
	n, err := copyCapped(dst, resp.Body, a.MaxBytes()-offset)
	if err != nil {
		return n+offset > a.MaxBytes(), err
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if n+offset == 0 || a.SizeBytes > 0 && n+offset != a.SizeBytes {
		return true, fmt.Errorf("size mismatch: got %d, expected %d", offset+n, a.SizeBytes)
	}
	if hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return true, fmt.Errorf("sha256 mismatch")
	}
	return false, nil
}

// ResolveCachedArtifactPaths also covers a resumed task whose Prepare ran
// in an earlier process. Never use a saved path as the source of truth.
func ResolveCachedArtifactPaths(dataDir string, files []SharedArtifact) (map[string]string, error) {
	if err := validateArtifactSet(files); err != nil {
		return nil, err
	}
	paths := make(map[string]string, len(files))
	for _, a := range files {
		p := filepath.Join(SharedArtifactCacheDir(dataDir), a.SHA256)
		if !verifyArtifact(p, a, false) {
			return nil, fmt.Errorf("missing or damaged shared artifact %q", a.Name)
		}
		paths[a.Name] = p
	}
	return paths, nil
}

func sharedArtifactEnv(dir string, paths map[string]string) ([]string, error) {
	manifest, err := json.Marshal(paths)
	if err != nil {
		return nil, err
	}
	env := []string{"LETTUCE_ARTIFACTS_JSON=" + string(manifest)}
	if dir != "" {
		env = append(env, "LETTUCE_ARTIFACTS_DIR="+dir)
	}
	return env, nil
}

// Expose names on filesystems with hard links. Otherwise the manifest
// still maps every declared name to a verified cache path.
func nativeArtifactEnv(workDir string, paths map[string]string) ([]string, error) {
	dir := filepath.Join(workDir, "artifacts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return sharedArtifactEnv("", paths)
	}
	exposed := make(map[string]string, len(paths))
	for name, src := range paths {
		dst := filepath.Join(dir, name)
		si, err := os.Stat(src)
		if err != nil {
			return nil, err
		}
		if di, err := os.Lstat(dst); err == nil {
			if di.Mode().IsRegular() && os.SameFile(si, di) {
				exposed[name] = dst
				continue
			}
			if err := os.Remove(dst); err != nil {
				// A read-only hard link can be undeletable on Windows. Do not
				// change permissions on its target or expose the stale directory.
				return sharedArtifactEnv("", paths)
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if err := os.Link(src, dst); err != nil {
			return sharedArtifactEnv("", paths)
		}
		exposed[name] = dst
	}
	return sharedArtifactEnv(dir, exposed)
}
