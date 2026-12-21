package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// EngineInfo carries the bits of the container backend's daemon info the
// volunteer needs to gate disk space correctly.
//
// StoragePath is the engine's primary reported data-root — Docker's
// DockerRootDir (e.g. /var/lib/docker), which Podman's Docker-compatible /info
// also reports (its graphroot, e.g. ~/.local/share/containers/storage or
// /var/lib/containers/storage). The image does NOT live under the lettuce data
// dir, so a disk gate that only checked the data dir would pass on a host with a
// roomy data-dir volume but a small image-store volume — and the pull would then
// die with ENOSPC on a filesystem the gate never looked at (TODO #31).
//
// CAVEAT — the Docker containerd snapshotter: when Docker uses the containerd
// image store (default on fresh Docker 29; `docker info` shows
// `driver-type: io.containerd.snapshotter.v1`), the image content store AND the
// extracted overlayfs snapshots live under the containerd root (e.g.
// /var/lib/containerd), NOT under DockerRootDir — confirmed in the field, where
// /var/lib/docker held ~1 MB while /var/lib/containerd held the multi-GB blobs +
// snapshots. DockerRootDir alone is therefore the wrong filesystem to gate on.
// ImageStorePaths captures every filesystem the engine may actually write image
// data to (always StoragePath, plus the containerd root under the snapshotter);
// the disk gate checks them all so it never under-protects.
type EngineInfo struct {
	StoragePath string
	// ImageStorePaths is the set of filesystem paths the disk gate should check
	// for pull headroom. It always includes StoragePath and, under the Docker
	// containerd snapshotter, the containerd content root. Only paths that exist
	// on disk are included, so a wrong default guess degrades to the prior
	// DockerRootDir-only behavior rather than falsely blocking the gate.
	ImageStorePaths []string
	// Snapshotter is true when the engine reports the containerd snapshotter image
	// store, where StoragePath (DockerRootDir) is not the image-store filesystem.
	Snapshotter bool
	// MemTotalMB is the total memory of the machine the engine daemon runs on,
	// as the engine reports it (Docker's MemTotal; Podman's Docker-compatible
	// /info reports the same field). On Linux that is the host's RAM. On macOS
	// and Windows the engine runs inside a virtual machine — a Podman machine,
	// Docker Desktop's engine VM — and this is THAT machine's memory: the real
	// ceiling for every container, whatever the host has and whatever the
	// configuration allows (TB-63). It is read from the engine rather than from
	// `podman machine inspect`, because on a WSL-backed machine the inspect
	// figure is the size Podman recorded at init while WSL sizes the VM by its
	// own rules (half the host's RAM by default): on the operator's box inspect
	// said 2048 MB while the engine reported 48 GB. 0 when the engine did not
	// report it.
	MemTotalMB int64
	// NCPU is the number of CPUs the machine the engine daemon runs on has, as
	// the engine reports it — on macOS and Windows the VM's vCPU count, the
	// real ceiling for every container's CPU use whatever the host has and
	// whatever the configuration allows (TB-75, the CPU twin of MemTotalMB).
	// 0 when the engine did not report it.
	NCPU int
}

// DockerClient abstracts the Docker Engine API operations needed by ContainerRuntime.
type DockerClient interface {
	Ping(ctx context.Context) error
	// Info reports the backend's daemon info, including where it stores images
	// (so the disk gate can check free space on the right filesystem).
	Info(ctx context.Context) (*EngineInfo, error)
	ImagePull(ctx context.Context, ref string) error
	ImageExists(ctx context.Context, ref string) (bool, error)
	// ImageID resolves a reference to its content image ID, or "" if not present.
	ImageID(ctx context.Context, ref string) (string, error)
	// ImageDeclaredVolumes returns the absolute container paths an image declares as
	// VOLUME (from its config). The container runtime neutralizes these with bounded
	// tmpfs mounts so an image VOLUME cannot open a writable, host-backed path that
	// escapes ReadonlyRootfs and the /work disk watchdog (BG-13b).
	ImageDeclaredVolumes(ctx context.Context, ref string) ([]string, error)
	// ImageList returns every cached image (used by the stale-image reaper).
	ImageList(ctx context.Context) ([]ImageSummary, error)
	// ImageRemove deletes a cached image by ID. It is non-force, so the backend
	// refuses to delete an image still referenced by any container.
	ImageRemove(ctx context.Context, imageID string) error
	// ContainerList returns every container carrying labelKey, in any state
	// (running or stopped). Used by the stranded-container reaper to find this
	// volunteer's leftover work-unit containers.
	ContainerList(ctx context.Context, labelKey string) ([]ContainerSummary, error)
	ContainerCreate(ctx context.Context, cfg *ContainerConfig) (string, error)
	ContainerStart(ctx context.Context, containerID string) error
	ContainerWait(ctx context.Context, containerID string) (int64, error)
	ContainerLogs(ctx context.Context, containerID string) (io.ReadCloser, error)
	// ContainerUsage is one stats reading of a running container: its CPU
	// time so far and its working set now. The engine answers only while the
	// container runs; afterwards it returns errContainerNotRunning.
	ContainerUsage(ctx context.Context, containerID string) (*ContainerStats, error)
	// ContainerStop requests a graceful stop: the backend sends the entrypoint a
	// termination signal and kills it only if it does not exit within timeout. Used
	// on cancellation so a leaf can flush a final checkpoint before it is killed.
	ContainerStop(ctx context.Context, containerID string, timeout time.Duration) error
	ContainerRemove(ctx context.Context, containerID string) error
	ContainerPause(ctx context.Context, containerID string) error
	ContainerUnpause(ctx context.Context, containerID string) error
	// ContainerCPUNanos is the CPU time a container has used so far, in
	// nanoseconds, from one stats sample. Read every few seconds while the
	// yield monitor runs, so Lettuce's own containers are never mistaken for
	// other programs' load (TB-83). On macOS and Windows this is time on the
	// engine VM's CPUs, which the caller converts against the host's.
	ContainerCPUNanos(ctx context.Context, containerID string) (uint64, error)
	// ContainerExecOutput runs cmd inside a running container and returns its
	// standard output; a command that exits non-zero is an error carrying its
	// standard error. Used to read the container's own cgroup files where the
	// engine's stats leave a figure out (see ContainerCPUThrottling).
	ContainerExecOutput(ctx context.Context, containerID string, cmd []string) ([]byte, error)
	Close() error
}

// ImageSummary is a backend-agnostic view of a cached image, used by the
// stale-image reaper. RepoTags entries look like "repo:tag" ("<none>:<none>"
// when untagged); RepoDigests entries look like "repo@sha256:…". A superseded
// copy left by a re-pushed mutable tag typically has no tag but keeps a repo
// digest — exactly the copy plain `image prune` will not reclaim.
type ImageSummary struct {
	ID          string
	RepoTags    []string
	RepoDigests []string
	Size        int64 // bytes
	// SharedSize is the bytes shared with other images in the store as reported by
	// Docker/Podman (`ImageList` with `SharedSize: true`), or <= 0 when not reported.
	SharedSize int64
}

// ContainerSummary is a backend-agnostic view of a container, used by the
// stranded-container reaper. State is the lifecycle state as the engine reports
// it ("running", "exited", "created", "paused", "dead", "restarting", …); Labels
// carries the lettuce.* identification set at creation.
type ContainerSummary struct {
	ID     string
	State  string
	Labels map[string]string
}

// ContainerConfig holds the configuration for creating a Docker container.
type ContainerConfig struct {
	Image       string
	Cmd         []string
	Env         []string          // KEY=value format
	WorkDir     string            // container working directory
	Binds       []string          // host:container volume mounts
	MemoryBytes int64             // memory limit
	CPUQuota    int64             // CPU quota (microseconds per period)
	CPUPeriod   int64             // CPU period (default 100000)
	CPUShares   int64             // relative CPU weight (LowestCPUShares for task containers); <=0 leaves the engine default
	DiskQuota   int64             // not enforced by Docker directly; use tmpfs size
	NetworkMode string            // "none", "bridge", "host"
	Labels      map[string]string // for identification/cleanup
	Backend     ContainerBackend  // which container backend is in use
	Engine      string            // underlying daemon engine ("docker", "podman", or "")

	// BG-13 hardening posture. Empty/zero values leave the corresponding Docker
	// default in place (so an un-hardened caller is unaffected), but the container
	// runtime always populates these via applyHardening.
	SecurityOpt    []string          // e.g. ["no-new-privileges"]
	CapDrop        []string          // e.g. ["ALL"]
	CapAdd         []string          // explicit capability re-adds (default none)
	ReadonlyRootfs bool              // read-only container root filesystem
	PidsLimit      int64             // max PIDs (fork-bomb cap); <=0 leaves it unset
	User           string            // container user "uid:gid" (e.g. "65534:65534"); empty = image default
	TmpfsMounts    map[string]string // container path -> mount options, e.g. {"/tmp": "rw,noexec,nosuid,size=64m"}
	StorageOpt     map[string]string // backend storage quotas, e.g. {"size": "10240m"} (best-effort; xfs pquota / btrfs)

	// GPU support
	GPUDeviceIDs   []string        // NVIDIA: GPU device IDs for DeviceRequest
	GPUCount       int             // NVIDIA: number of GPUs (-1 = all, 0 = none)
	DeviceMappings []DeviceMapping // host device passthrough (e.g., AMD GPUs)
}

// LowestCPUShares is the CPU weight every task container is created with: the
// smallest the engines accept, which cgroup v2 maps to cpu.weight 1 (the
// default is 100). The container keeps its CPU quota; the weight only decides
// who yields when the machine's CPUs are contended, so the owner's own programs
// run first and Lettuce's work takes what they leave. Under a rootful engine
// the weight is relative to the engine's other containers only, since its
// containers do not share a cgroup parent with the owner's programs.
const LowestCPUShares int64 = 2

// DeviceMapping maps a host device into a container.
type DeviceMapping struct {
	PathOnHost      string
	PathInContainer string
	Permissions     string // e.g., "rwm"
}

// ContainerStats is one stats reading of a running container.
type ContainerStats struct {
	CPUUsageUser   uint64 // nanoseconds since the container started
	CPUUsageKernel uint64 // nanoseconds since the container started
	MemoryBytes    uint64 // working set at the reading
	// ThrottlePeriods and ThrottledPeriods count, since the container
	// started, the CPU quota periods in which it ran and those in which its
	// quota stopped it. Docker reports them; Podman's compatibility API sends
	// zeros.
	ThrottlePeriods  uint64
	ThrottledPeriods uint64
}

// errContainerNotRunning is a stats request the engine could not answer
// because the container is not running. Docker replies with an empty reading
// and Podman with an error body, both as a success.
var errContainerNotRunning = errors.New("container is not running")

// dockerClientWrapper wraps the Docker SDK client to implement DockerClient.
type dockerClientWrapper struct {
	cli    *client.Client
	logger *slog.Logger
}

// NewDockerClientWrapper connects to the Docker daemon via the default socket.
func NewDockerClientWrapper(logger *slog.Logger) (DockerClient, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("create docker client: %w", err)
	}
	return &dockerClientWrapper{cli: cli, logger: logger}, nil
}

// NewDockerClientWrapperWithHost connects to a Docker-compatible API at the given host.
// host is a Docker client host string: "unix:///path/to/socket" or "npipe:////./pipe/name".
func NewDockerClientWrapperWithHost(host string, logger *slog.Logger) (DockerClient, error) {
	cli, err := client.NewClientWithOpts(
		client.WithHost(host),
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("create docker client for host %s: %w", host, err)
	}
	return &dockerClientWrapper{cli: cli, logger: logger}, nil
}

func (d *dockerClientWrapper) Ping(ctx context.Context) error {
	_, err := d.cli.Ping(ctx)
	if err != nil {
		return fmt.Errorf("docker ping: %w", err)
	}
	return nil
}

func (d *dockerClientWrapper) Info(ctx context.Context) (*EngineInfo, error) {
	info, err := d.cli.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker info: %w", err)
	}
	return buildEngineInfo(info.DockerRootDir, info.DriverStatus, info.MemTotal, info.NCPU), nil
}

// pathExistsFunc reports whether a filesystem path exists. A package-level seam
// so buildEngineInfo's candidate-path probing can be unit-tested without
// touching the real filesystem.
var pathExistsFunc = func(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// buildEngineInfo assembles an EngineInfo from the engine's reported data-root
// and storage-driver status. It is split out from Info so the image-store path
// resolution — including the Docker containerd-snapshotter special case — is
// testable without a live daemon.
//
// Under the containerd snapshotter the image content store and snapshots do NOT
// live under DockerRootDir; the daemon reports `driver-type:
// io.containerd.snapshotter.v1` in DriverStatus but exposes no path for the
// containerd root. We therefore probe the known defaults — the system containerd
// root (/var/lib/containerd) and the daemon's bundled <data-root>/containerd —
// and include whichever exist, so the disk gate checks the filesystem the blobs
// actually land on. Including only existing paths means a wrong guess degrades
// to the prior DockerRootDir-only behavior rather than falsely blocking.
func buildEngineInfo(dockerRootDir string, driverStatus [][2]string, memTotalBytes int64, ncpu int) *EngineInfo {
	ei := &EngineInfo{StoragePath: dockerRootDir}
	if memTotalBytes > 0 {
		ei.MemTotalMB = memTotalBytes / (1024 * 1024)
	}
	if ncpu > 0 {
		ei.NCPU = ncpu
	}
	seen := make(map[string]bool)
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		ei.ImageStorePaths = append(ei.ImageStorePaths, p)
	}
	add(dockerRootDir)
	if usesContainerdSnapshotter(driverStatus) {
		ei.Snapshotter = true
		for _, cand := range containerdRootCandidates(dockerRootDir) {
			if pathExistsFunc(cand) {
				add(cand)
			}
		}
	}
	return ei
}

// usesContainerdSnapshotter reports whether the engine's storage-driver status
// indicates the containerd snapshotter image store (Docker `docker info` shows
// `driver-type: io.containerd.snapshotter.v1`). Matched on the substring so a
// future driver-type spelling still trips it.
func usesContainerdSnapshotter(driverStatus [][2]string) bool {
	for _, kv := range driverStatus {
		for _, field := range kv {
			if strings.Contains(field, "containerd.snapshotter") {
				return true
			}
		}
	}
	return false
}

// containerdRootCandidates returns the default filesystem locations the
// containerd image store may use, most-common first: the system containerd root
// and the Docker daemon's bundled containerd root under its data-root. A
// non-default `root` set in /etc/containerd/config.toml is not discoverable via
// the Docker API and is not covered.
func containerdRootCandidates(dockerRootDir string) []string {
	cands := []string{"/var/lib/containerd"}
	if dockerRootDir != "" {
		cands = append(cands, filepath.Join(dockerRootDir, "containerd"))
	}
	return cands
}

func (d *dockerClientWrapper) ImagePull(ctx context.Context, ref string) error {
	d.logger.Info("pulling docker image", "image", ref)
	reader, err := d.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("image pull %s: %w", ref, err)
	}
	defer reader.Close()
	// The Docker/Podman API reports pull failures (e.g. a manifest-unknown for a
	// superseded/removed digest) INSIDE the progress stream — the call above only
	// surfaces request-level failures. Discarding the stream would treat a failed
	// pull as success, and the failure would resurface much later as a confusing
	// "no such image" at container-create. Scan the stream and surface any error.
	if err := checkPullStream(reader); err != nil {
		return fmt.Errorf("image pull %s: %w", ref, err)
	}
	d.logger.Debug("image pull complete", "image", ref)
	return nil
}

// checkPullStream drains a docker/podman image-pull progress stream and returns
// the first in-stream error it reports (the `error`/`errorDetail` JSON fields),
// or nil once the stream ends cleanly.
func checkPullStream(r io.Reader) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if decErr := dec.Decode(&msg); decErr != nil {
			if errors.Is(decErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("decode pull progress stream: %w", decErr)
		}
		if detail := msg.ErrorDetail.Message; detail != "" {
			return errors.New(detail)
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
	}
}

func (d *dockerClientWrapper) ImageExists(ctx context.Context, ref string) (bool, error) {
	_, _, err := d.cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		if client.IsErrNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("image inspect %s: %w", ref, err)
	}
	return true, nil
}

func (d *dockerClientWrapper) ImageID(ctx context.Context, ref string) (string, error) {
	inspect, _, err := d.cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		if client.IsErrNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("image inspect %s: %w", ref, err)
	}
	return inspect.ID, nil
}

func (d *dockerClientWrapper) ImageDeclaredVolumes(ctx context.Context, ref string) ([]string, error) {
	inspect, _, err := d.cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		if client.IsErrNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("image inspect %s: %w", ref, err)
	}
	if inspect.Config == nil || len(inspect.Config.Volumes) == 0 {
		return nil, nil
	}
	vols := make([]string, 0, len(inspect.Config.Volumes))
	for v := range inspect.Config.Volumes {
		vols = append(vols, v)
	}
	return vols, nil
}

func (d *dockerClientWrapper) ImageList(ctx context.Context) ([]ImageSummary, error) {
	summaries, err := d.cli.ImageList(ctx, image.ListOptions{SharedSize: true})
	if err != nil {
		return nil, fmt.Errorf("image list: %w", err)
	}
	out := make([]ImageSummary, 0, len(summaries))
	for _, s := range summaries {
		out = append(out, ImageSummary{
			ID:          s.ID,
			RepoTags:    s.RepoTags,
			RepoDigests: s.RepoDigests,
			Size:        s.Size,
			SharedSize:  s.SharedSize,
		})
	}
	return out, nil
}

func (d *dockerClientWrapper) ContainerList(ctx context.Context, labelKey string) ([]ContainerSummary, error) {
	list, err := d.cli.ContainerList(ctx, container.ListOptions{
		All:     true, // include stopped/created containers, not just running ones
		Filters: filters.NewArgs(filters.Arg("label", labelKey)),
	})
	if err != nil {
		return nil, fmt.Errorf("container list: %w", err)
	}
	out := make([]ContainerSummary, 0, len(list))
	for _, c := range list {
		out = append(out, ContainerSummary{ID: c.ID, State: c.State, Labels: c.Labels})
	}
	return out, nil
}

func (d *dockerClientWrapper) ImageRemove(ctx context.Context, imageID string) error {
	// Non-force: the backend refuses to delete an image still referenced by any
	// container (running or stopped), so an in-use image is never pulled out from
	// under a workload — the reaper just skips it. PruneChildren reclaims layers
	// orphaned by the removal.
	_, err := d.cli.ImageRemove(ctx, imageID, image.RemoveOptions{Force: false, PruneChildren: true})
	if err != nil {
		return fmt.Errorf("image remove %s: %w", imageID, err)
	}
	return nil
}

// buildGPUDeviceRequests translates a ContainerConfig's GPU settings into Docker
// DeviceRequests. It prefers CDI device names (Driver "cdi", e.g.
// "nvidia.com/gpu=0") when CDI is available — always for Podman (whose
// Docker-compatible API ignores Driver "nvidia", upstream containers/podman#22645),
// and for Docker when an NVIDIA CDI spec is present on the host. CDI works under
// the NVIDIA Container Toolkit's default CDI/auto mode (>=1.17) with no host
// runtime reconfiguration. When no CDI spec exists, it falls back to the legacy
// Driver "nvidia" request, which requires the nvidia runtime in legacy mode.
// Returns nil when the config requests no GPU.
func buildGPUDeviceRequests(cfg *ContainerConfig, cdiAvailable bool) []container.DeviceRequest {
	if len(cfg.GPUDeviceIDs) == 0 && cfg.GPUCount == 0 {
		return nil
	}

	useCDI := cfg.Backend == BackendPodman || strings.EqualFold(cfg.Engine, "podman") || cdiAvailable
	if useCDI {
		var cdiDevices []string
		if len(cfg.GPUDeviceIDs) > 0 {
			for _, id := range cfg.GPUDeviceIDs {
				cdiDevices = append(cdiDevices, "nvidia.com/gpu="+id)
			}
		} else {
			cdiDevices = []string{"nvidia.com/gpu=all"}
		}
		return []container.DeviceRequest{{
			Driver:    "cdi",
			DeviceIDs: cdiDevices,
		}}
	}

	// Legacy fallback: standard NVIDIA DeviceRequest.
	dr := container.DeviceRequest{
		Driver:       "nvidia",
		Capabilities: [][]string{{"gpu"}},
	}
	if len(cfg.GPUDeviceIDs) > 0 {
		dr.DeviceIDs = cfg.GPUDeviceIDs
	} else {
		dr.Count = cfg.GPUCount
	}
	return []container.DeviceRequest{dr}
}

func (d *dockerClientWrapper) ContainerCreate(ctx context.Context, cfg *ContainerConfig) (string, error) {
	containerCfg := &container.Config{
		Image:  cfg.Image,
		Cmd:    cfg.Cmd,
		Env:    cfg.Env,
		Labels: cfg.Labels,
	}
	if cfg.WorkDir != "" {
		containerCfg.WorkingDir = cfg.WorkDir
	}
	// BG-13: run as a non-root user when one is set (CPU leaves).
	if cfg.User != "" {
		containerCfg.User = cfg.User
	}

	hostCfg := &container.HostConfig{
		Binds:       cfg.Binds,
		NetworkMode: container.NetworkMode(cfg.NetworkMode),
		Resources: container.Resources{
			Memory:    cfg.MemoryBytes,
			CPUQuota:  cfg.CPUQuota,
			CPUPeriod: cfg.CPUPeriod,
		},
	}
	if cfg.CPUShares > 0 {
		hostCfg.Resources.CPUShares = cfg.CPUShares
	}

	// BG-13 hardening posture. Each field is applied only when set, so a caller that
	// does not populate them keeps the previous (unhardened) behavior.
	if len(cfg.SecurityOpt) > 0 {
		hostCfg.SecurityOpt = cfg.SecurityOpt
	}
	if len(cfg.CapDrop) > 0 {
		hostCfg.CapDrop = cfg.CapDrop
	}
	if len(cfg.CapAdd) > 0 {
		hostCfg.CapAdd = cfg.CapAdd
	}
	if cfg.ReadonlyRootfs {
		hostCfg.ReadonlyRootfs = true
	}
	if cfg.PidsLimit > 0 {
		pids := cfg.PidsLimit
		hostCfg.Resources.PidsLimit = &pids
	}
	if len(cfg.TmpfsMounts) > 0 {
		hostCfg.Tmpfs = cfg.TmpfsMounts
	}
	if len(cfg.StorageOpt) > 0 {
		hostCfg.StorageOpt = cfg.StorageOpt
	}

	// NVIDIA GPU passthrough (Linux CDI or Docker Engine `--gpus` Driver "nvidia" on Linux/Windows WSL2).
	if reqs := buildGPUDeviceRequests(cfg, nvidiaCDIAvailableForOS(goruntime.GOOS)); reqs != nil {
		hostCfg.DeviceRequests = reqs
	}

	// Device mappings (AMD GPUs, etc).
	for _, dm := range cfg.DeviceMappings {
		hostCfg.Devices = append(hostCfg.Devices, container.DeviceMapping{
			PathOnHost:        dm.PathOnHost,
			PathInContainer:   dm.PathInContainer,
			CgroupPermissions: dm.Permissions,
		})
	}

	resp, err := d.cli.ContainerCreate(ctx, containerCfg, hostCfg, nil, nil, "")
	if err != nil {
		return "", fmt.Errorf("container create: %w", err)
	}
	return resp.ID, nil
}

func (d *dockerClientWrapper) ContainerStart(ctx context.Context, containerID string) error {
	if err := d.cli.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		return fmt.Errorf("container start: %w", err)
	}
	return nil
}

func (d *dockerClientWrapper) ContainerWait(ctx context.Context, containerID string) (int64, error) {
	statusCh, errCh := d.cli.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		if err != nil {
			return -1, fmt.Errorf("container wait: %w", err)
		}
		// errCh closed without error; wait for status.
		status := <-statusCh
		if status.Error != nil {
			return status.StatusCode, fmt.Errorf("container exited with error: %s", status.Error.Message)
		}
		return status.StatusCode, nil
	case status := <-statusCh:
		if status.Error != nil {
			return status.StatusCode, fmt.Errorf("container exited with error: %s", status.Error.Message)
		}
		return status.StatusCode, nil
	}
}

func (d *dockerClientWrapper) ContainerLogs(ctx context.Context, containerID string) (io.ReadCloser, error) {
	reader, err := d.cli.ContainerLogs(ctx, containerID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("container logs: %w", err)
	}
	return reader, nil
}

func (d *dockerClientWrapper) ContainerUsage(ctx context.Context, containerID string) (*ContainerStats, error) {
	resp, err := d.cli.ContainerStatsOneShot(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("container stats: %w", err)
	}
	defer resp.Body.Close()
	var stats container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, fmt.Errorf("decode container stats: %w", err)
	}
	// A reading always carries the time it was taken; the answers for a
	// container that is not running carry none.
	if stats.Read.IsZero() {
		return nil, errContainerNotRunning
	}
	return &ContainerStats{
		CPUUsageUser:     stats.CPUStats.CPUUsage.UsageInUsermode,
		CPUUsageKernel:   stats.CPUStats.CPUUsage.UsageInKernelmode,
		MemoryBytes:      workingSetBytes(stats.MemoryStats),
		ThrottlePeriods:  stats.CPUStats.ThrottlingData.Periods,
		ThrottledPeriods: stats.CPUStats.ThrottlingData.ThrottledPeriods,
	}, nil
}

// workingSetBytes is a container's memory use without the inactive page
// cache the kernel can reclaim, as `docker stats` shows it: Docker's usage
// counts that cache and reports it apart in memory.stat (total_inactive_file
// on cgroup v1, inactive_file on v2). Podman's compatibility API sends no
// breakdown, so its usage is taken as reported.
func workingSetBytes(m container.MemoryStats) uint64 {
	if v, ok := m.Stats["total_inactive_file"]; ok && v < m.Usage {
		return m.Usage - v
	}
	if v := m.Stats["inactive_file"]; v < m.Usage {
		return m.Usage - v
	}
	return m.Usage
}

func (d *dockerClientWrapper) ContainerStop(ctx context.Context, containerID string, timeout time.Duration) error {
	secs := int(timeout.Seconds())
	if err := d.cli.ContainerStop(ctx, containerID, container.StopOptions{Timeout: &secs}); err != nil {
		return fmt.Errorf("container stop: %w", err)
	}
	return nil
}

func (d *dockerClientWrapper) ContainerRemove(ctx context.Context, containerID string) error {
	// BG-13b: RemoveVolumes reclaims the container's ANONYMOUS volumes (those an
	// image VOLUME declaration creates, plus any we did not explicitly mount).
	// Without it every such container leaked an unreferenced host-backed volume that
	// accumulated on the volunteer's disk until the free-space gate tripped. Named
	// volumes are unaffected (we create none).
	if err := d.cli.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
		return fmt.Errorf("container remove: %w", err)
	}
	return nil
}

func (d *dockerClientWrapper) ContainerPause(ctx context.Context, containerID string) error {
	return d.cli.ContainerPause(ctx, containerID)
}

// A force-remove can fail after the worker has already exited. Ask the
// original engine for the exact container's current state before reusing
// its GPU. A paused or restarting worker can still own the device.
func (d *dockerClientWrapper) ContainerStopped(ctx context.Context, id string) (bool, error) {
	info, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return false, err
	}
	s := info.State
	return s != nil && !s.Running && !s.Paused && !s.Restarting && (s.Status == "exited" || s.Status == "dead"), nil
}

func (d *dockerClientWrapper) ContainerUnpause(ctx context.Context, containerID string) error {
	return d.cli.ContainerUnpause(ctx, containerID)
}

// IsContainerNotFound reports whether err is the engine saying the container
// no longer exists — a task that finished and was removed between one look
// and the next, not a failure.
func IsContainerNotFound(err error) bool {
	return err != nil && client.IsErrNotFound(err)
}

func (d *dockerClientWrapper) ContainerCPUNanos(ctx context.Context, containerID string) (uint64, error) {
	resp, err := d.cli.ContainerStatsOneShot(ctx, containerID)
	if err != nil {
		return 0, fmt.Errorf("container stats: %w", err)
	}
	defer resp.Body.Close()
	var stats container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return 0, fmt.Errorf("decode container stats: %w", err)
	}
	return stats.CPUStats.CPUUsage.TotalUsage, nil
}

func (d *dockerClientWrapper) Close() error {
	return d.cli.Close()
}

// IsDockerAvailable returns true if the Docker daemon is running and accessible.
func IsDockerAvailable() bool {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return false
	}
	defer cli.Close()
	_, err = cli.Ping(context.Background())
	return err == nil
}

// DockerEngine reports which engine serves the Docker-compatible API the
// default client reaches (the Docker socket, or DOCKER_HOST), and its version:
// "podman" when the server's version components name Podman — its
// compatibility API reports a "Podman Engine" component — "docker" otherwise,
// and "" when the API could not be asked. The Docker probe only checks that
// something answers on the Docker socket; on a Podman Desktop or
// podman-mac-helper host that something is Podman, and the backend used to be
// labelled "Docker" regardless (TB-54). The version is the server's own
// (Podman's on that host), so the app's runtime card can show it (TB-73).
func DockerEngine() (engine, version string) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return "", ""
	}
	defer cli.Close()
	v, err := cli.ServerVersion(context.Background())
	if err != nil {
		return "", ""
	}
	names := make([]string, 0, len(v.Components))
	for _, c := range v.Components {
		names = append(names, c.Name)
	}
	return engineNameFromVersion(v.Platform.Name, names), v.Version
}

// engineNameFromVersion classifies a Docker-compatible server from its version
// report: any component or platform naming Podman means Podman; otherwise the
// server is taken to be Docker.
func engineNameFromVersion(platform string, components []string) string {
	for _, c := range components {
		if strings.Contains(strings.ToLower(c), "podman") {
			return "podman"
		}
	}
	if strings.Contains(strings.ToLower(platform), "podman") {
		return "podman"
	}
	return "docker"
}

func (d *dockerClientWrapper) ContainerExecOutput(ctx context.Context, containerID string, cmd []string) ([]byte, error) {
	created, err := d.cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{Cmd: cmd, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	attached, err := d.cli.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	defer attached.Close()
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attached.Reader); err != nil {
		return nil, fmt.Errorf("exec output: %w", err)
	}
	inspected, err := d.cli.ContainerExecInspect(ctx, created.ID)
	if err != nil {
		return nil, fmt.Errorf("exec inspect: %w", err)
	}
	if inspected.ExitCode != 0 {
		return nil, fmt.Errorf("%s exited %d: %s", strings.Join(cmd, " "), inspected.ExitCode, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
