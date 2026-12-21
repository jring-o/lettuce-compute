package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/resource"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// The disk gate (TB-24).
//
// max_disk_gb is a capacity OFFER: the head only dispatches leafs whose
// declared min_disk_mb fits under it, and Lettuce keeps its own footprint (work
// folders under the data dir plus cached container images) within it. It is NOT
// a free-space floor: what a fetch requires free is the LEAF's declared need,
// not the whole allowance. The old gate demanded the entire allowance free for
// any fresh image pull, with no credit for space the allowance had already
// spent — so pulling an image (the thing the allowance permits) pushed the
// machine toward failing its own gate, and raising the allowance to qualify
// for a big leaf made fetching strictly harder.
//
// Per leaf, the gate now asks three questions:
//
//  1. Free space on the data-dir volume >= the leaf's workspace need + a small
//     absolute floor. For a fresh pull the workspace need is the full declared
//     min_disk_mb (conservative: the declared need bundles image + workspace
//     and the split is not published). For an already-cached image it is the
//     declared need bounded by cachedImageWorkspaceHeadroomMB — a rerun writes
//     a workspace, not the image.
//  2. Lettuce's measured usage + the leaf's incremental need <= the allowance
//     (skipped when usage cannot be measured — unknown is not full).
//  3. For a fresh pull only: free space on every container image-store volume
//     >= the declared need + the floor (the image lands in the engine's store,
//     not the data dir; an unstattable store is noted and not gated on).
//
// doctor derives its disk verdicts from these same functions so the diagnostic
// and the live gate can never disagree (TODO #24).

// DiskFloorMB is the absolute free-space floor: below this on the data-dir
// volume nothing is fetched at all, and every per-leaf requirement adds it on
// top so a fetch can never aim the volume at zero bytes free.
const DiskFloorMB = 2048

// cachedImageWorkspaceHeadroomMB bounds the workspace requirement for a unit
// whose image is already pulled. A rerun only writes a workspace — the image is
// already on disk — so the requirement is the leaf's declared need bounded by
// this, never the full allowance.
const cachedImageWorkspaceHeadroomMB = 10 * 1024 // 10 GB

// Deduct only bytes already on disk. LocalDiskNeedMB separately reserves
// the task's booked workspace and all remaining downloads.
func adjustNeedForCachedArtifacts(needMB, cachedArtifactMB int64) int64 {
	return max(0, needMB-max(0, cachedArtifactMB))
}

// imageCacheCheckTTL bounds how often the disk gate probes the container
// backend for image presence, so a disk-gated daemon doesn't spawn an "image
// exists" call on every loop iteration.
const imageCacheCheckTTL = 30 * time.Second

// diskUsageCheckTTL bounds how often Lettuce's own usage is re-measured; the
// measurement walks the data-dir tree, which is not free on big work dirs.
const diskUsageCheckTTL = 60 * time.Second

// UnknownLeafDiskNeedMB is the disk need assumed for a leaf that does not
// declare resource_requirements.min_disk_mb. It used to be the per-task /work
// ceiling default (runtime.DefaultPerTaskDiskMB, 10 GB), which exactly equals
// the default max_disk_gb allowance — usage + need could then only fit at zero
// measured usage, so a default-configured volunteer was silently disk-gated on
// every undeclared leaf the moment the daemon had written a log file (TB-31).
// 2 GB keeps "unknown is not needs-nothing" while leaving the default
// allowance ~8 GB of usage headroom; heads stamp min_disk_mb = 1024 at leaf
// creation (and migration 00029 backfills legacy leafs), so this fallback only
// governs heads that publish no requirements at all.
const UnknownLeafDiskNeedMB = 2048

// EffectiveLeafDiskNeedMB returns the disk need the gate uses for a leaf
// declaring declaredMB (resource_requirements.min_disk_mb; 0 = the head did
// not say). Exported because doctor's per-leaf verdicts must apply the same
// fallback, or the diagnostic and the live gate disagree on undeclared leafs.
func EffectiveLeafDiskNeedMB(declaredMB int64) int64 {
	if declaredMB > 0 {
		return declaredMB
	}
	return UnknownLeafDiskNeedMB
}

// leafDiskNeedMB returns the disk the leaf declares it needs on this machine
// (resource_requirements.min_disk_mb, the same number the head's dispatch gate
// compares against the advertised allowance), or the unknown-need fallback
// when the head did not say.
func leafDiskNeedMB(leaf CachedLeafInfo) int64 {
	var declared int64
	if leaf.ResourceRequirements != nil {
		declared = leaf.ResourceRequirements.MinDiskMB
	}
	return EffectiveLeafDiskNeedMB(declared)
}

// LeafDiskThresholds returns the free-space thresholds (MB) the fetch gate
// applies for one leaf: dataDirMB on the data-dir volume, and storeMB on each
// container image-store volume (0 = the store is not gated, i.e. no fresh pull
// is needed). Shared with doctor (TODO #24).
func LeafDiskThresholds(needMB int64, isContainer, imageCached bool) (dataDirMB, storeMB int64) {
	return LeafDiskThresholdsWithCachedArtifacts(needMB, isContainer, imageCached, 0)
}

// LeafDiskThresholdsWithCachedArtifacts computes free-space thresholds after
// crediting shared_artifacts bytes already cached in {dataDir}/cache/artifacts.
func LeafDiskThresholdsWithCachedArtifacts(needMB int64, isContainer, imageCached bool, cachedArtifactMB int64) (dataDirMB, storeMB int64) {
	effNeed := adjustNeedForCachedArtifacts(needMB, cachedArtifactMB)
	if isContainer && imageCached {
		ws := effNeed
		if ws > cachedImageWorkspaceHeadroomMB {
			ws = cachedImageWorkspaceHeadroomMB
		}
		return ws + DiskFloorMB, 0
	}
	if isContainer {
		return effNeed + DiskFloorMB, effNeed + DiskFloorMB
	}
	return effNeed + DiskFloorMB, 0
}

// leafIncrementalNeedMB is the budget-side counterpart of LeafDiskThresholds:
// how much NEW space running this leaf can consume. A cached image is already
// counted inside the measured usage, so only the workspace is incremental.
func leafIncrementalNeedMB(needMB int64, isContainer, imageCached bool) int64 {
	return leafIncrementalNeedWithCachedArtifacts(needMB, isContainer, imageCached, 0)
}

func leafIncrementalNeedWithCachedArtifacts(needMB int64, isContainer, imageCached bool, cachedArtifactMB int64) int64 {
	effNeed := adjustNeedForCachedArtifacts(needMB, cachedArtifactMB)
	if isContainer && imageCached {
		if effNeed > cachedImageWorkspaceHeadroomMB {
			return cachedImageWorkspaceHeadroomMB
		}
	}
	return effNeed
}

// DiskBudgetVerdict applies the allowance budget: Lettuce's measured usage plus
// the leaf's incremental need must fit under max_disk_gb. Returns ok and, when
// blocked, a reason naming the numbers, the setting, AND the value that clears
// it (the refusal must name every operand of its own arithmetic or the
// confusion outlives the fix — TB-24's prior-art lesson; a refusal without the
// covering value sent a tester on a raise-and-chase, TB-41).
func DiskBudgetVerdict(needMB int64, isContainer, imageCached bool, usedMB, allowanceMB int64) (bool, string) {
	return DiskBudgetVerdictWithCachedArtifacts(needMB, isContainer, imageCached, 0, usedMB, allowanceMB)
}

// DiskBudgetVerdictWithCachedArtifacts applies DiskBudgetVerdict while crediting
// already-cached shared_artifacts under {dataDir}/cache/artifacts.
func DiskBudgetVerdictWithCachedArtifacts(needMB int64, isContainer, imageCached bool, cachedArtifactMB, usedMB, allowanceMB int64) (bool, string) {
	incr := leafIncrementalNeedWithCachedArtifacts(needMB, isContainer, imageCached, cachedArtifactMB)
	if usedMB+incr <= allowanceMB {
		return true, ""
	}
	return false, fmt.Sprintf(
		"disk budget: Lettuce already uses %d MB (work folders + cached images) and this leaf needs %d MB more, exceeding the %d MB max_disk_gb allowance — free space (superseded images are reclaimed automatically), disable an unused leaf, or raise resource_limits.max_disk_gb to %d",
		usedMB, incr, allowanceMB, DiskAllowanceGBToCoverWithCachedArtifacts(needMB, isContainer, imageCached, cachedArtifactMB, usedMB))
}

// DiskAllowanceGBToCover returns the whole max_disk_gb value that clears BOTH
// gates standing between this machine and this leaf: the head's dispatch gate
// (the declared need must fit under the advertised allowance) and this
// machine's own budget (usage + incremental need must fit under it too).
// Computed from today's usage, because a number covering the leaf requirement
// alone leaves the volunteer still gated after pasting it — the observed
// 20 → 27 → 43 → 53 GB chase (TB-41).
func DiskAllowanceGBToCover(needMB int64, isContainer, imageCached bool, usedMB int64) int {
	return DiskAllowanceGBToCoverWithCachedArtifacts(needMB, isContainer, imageCached, 0, usedMB)
}

// DiskAllowanceGBToCoverWithCachedArtifacts computes the covering max_disk_gb
// preserving raw needMB for the head's dispatch gate while crediting cached
// shared_artifacts on the local incremental budget side.
func DiskAllowanceGBToCoverWithCachedArtifacts(needMB int64, isContainer, imageCached bool, cachedArtifactMB, usedMB int64) int {
	cover := needMB
	if withUsage := usedMB + leafIncrementalNeedWithCachedArtifacts(needMB, isContainer, imageCached, cachedArtifactMB); withUsage > cover {
		cover = withUsage
	}
	return int((cover + 1023) / 1024)
}

// leafIsContainer reports whether the leaf executes as a container, and whether
// that is even knowable. A nil execution spec (a head that doesn't publish it,
// or the synthetic any-leaf request) is unknown — the caller treats unknown as
// container iff a container runtime is registered, which is the conservative
// reading (gates the image store it might fill).
func leafIsContainer(leaf CachedLeafInfo) (isContainer, known bool) {
	if leaf.ExecutionSpec == nil {
		return false, false
	}
	return leaf.ExecutionSpec.Image != "", true
}

// leafDiskGateInputs derives the three inputs every disk-gate computation
// takes for one leaf: its effective need, whether it runs as a container
// (unknown read as container iff a container runtime is registered — the
// conservative reading), and whether its image is already cached.
func (d *Daemon) leafDiskGateInputs(leaf CachedLeafInfo) (need int64, isContainer, cached bool) {
	need = leafDiskNeedMB(leaf)
	isContainer, known := leafIsContainer(leaf)
	if !known {
		isContainer = d.runtimeRegistry != nil && d.runtimeRegistry.GetRuntime("container") != nil
	}
	if isContainer && known {
		cached = d.leafImageCached(leaf)
	}
	return need, isContainer, cached
}

// LeafDiskGateStatus is the live gate's answer for one leaf, exposed over the
// management API so `leafs list` and doctor can quote the daemon's own verdict
// instead of recomputing it with inputs they cannot know — image cachedness
// above all (TB-41, TB-42). RaiseToGB is the max_disk_gb that would clear both
// the head's dispatch gate and this machine's current budget for this leaf.
type LeafDiskGateStatus struct {
	Blocked   bool
	Reason    string
	RaiseToGB int
}

// LeafDiskGateStatus reports the live per-leaf disk gate's verdict plus the
// covering-allowance arithmetic, for the management API.
func (d *Daemon) LeafDiskGateStatus(leaf CachedLeafInfo) LeafDiskGateStatus {
	ok, reason := d.leafDiskGate(leaf)
	return LeafDiskGateStatus{
		Blocked:   !ok,
		Reason:    reason,
		RaiseToGB: d.leafRaiseToGB(leaf),
	}
}

// LocalDiskNeedMB separates known file bytes from the combined leaf estimate.
// A hot container image can reduce the image estimate only. The workspace and
// every missing file must still fit, even if the leaf understated min_disk_mb.
func LocalDiskNeedMB(dataDir string, need int64, container, imageCached bool, files []runtime.SharedArtifact, workspace int32, allowanceMB int64) (data, store int64) {
	if len(files) == 0 {
		return LeafDiskThresholds(need, container, imageCached)
	}
	bytes, store := sharedDiskNeed(dataDir, need, container, imageCached, files, workspace, allowanceMB)
	return roundUpMB(bytes) + DiskFloorMB, store
}

func roundUpMB(bytes int64) int64 { return (bytes + (1 << 20) - 1) >> 20 }

// Keep the incremental data volume cost in bytes until the allowance check.
// The image store has a separate free-space threshold measured in MiB.
func sharedDiskNeed(dataDir string, need int64, container, imageCached bool, files []runtime.SharedArtifact, workspace int32, allowanceMB int64) (dataBytes, storeMB int64) {
	cached, partial, missing := runtime.SharedArtifactStorage(dataDir, files)
	required := artifactSpaceBytes(missing, workspace, allowanceMB)
	if container && imageCached {
		return required, 0
	}
	estimate := max(0, (need<<20)-cached-partial)
	if container {
		storeMB = roundUpMB(estimate) + DiskFloorMB
	}
	return max(estimate, required), storeMB
}

func artifactSpaceBytes(missing int64, workspace int32, allowanceMB int64) int64 {
	return missing + int64(runtime.BookedDiskMB(int(workspace), int(allowanceMB)))<<20
}

// Round the combined footprint up once. Rounding an interrupted file and
// its remainder separately can charge an extra MiB or hide a one-byte excess.
func diskBudgetParts(used, extra int64) (usedMB, extraMB int64) {
	return used >> 20, roundUpMB(used+extra) - (used >> 20)
}

type diskDemand struct {
	dataMB, storeMB int64
	usedMB, extraMB int64
	measured        bool
}

func (d *Daemon) localDiskNeed(leaf CachedLeafInfo, need int64, container, cached bool) diskDemand {
	var cost diskDemand
	var usedBytes int64
	cost.usedMB, usedBytes, cost.measured = d.lettuceDiskUsage()
	if spec := leaf.ExecutionSpec; spec != nil && len(spec.SharedArtifacts) > 0 {
		extra, store := sharedDiskNeed(d.cfg.DataDir, need, container, cached, spec.SharedArtifacts, spec.MaxDiskMB, int64(d.cfg.ResourceLimits.MaxDiskGB)*1024)
		cost.dataMB, cost.storeMB = roundUpMB(extra)+DiskFloorMB, store
		cost.usedMB, cost.extraMB = diskBudgetParts(usedBytes, extra)
	} else {
		cost.dataMB, cost.storeMB = LeafDiskThresholds(need, container, cached)
		cost.extraMB = cost.dataMB - DiskFloorMB
	}
	return cost
}

// WireArtifactBudget installs the same final check for daemon jobs and audits.
// It runs after the image pull on the actual assigned version. The scheduler's
// cached usage can predate a concurrent download, so measure again here.
func WireArtifactBudget(rt runtime.Runtime, registry *RuntimeRegistry, limiter resource.Limiter, dir string, maxGB func() int) {
	target, ok := rt.(interface{ SetArtifactBudget(runtime.ArtifactBudget) })
	if !ok {
		return
	}
	target.SetArtifactBudget(func(missing int64, workspace int32, image string) error {
		allowance := int64(maxGB()) * 1024
		extra := artifactSpaceBytes(missing, workspace, allowance)
		if err := limiter.CheckDiskSpace(dir, int(roundUpMB(extra)+DiskFloorMB)); err != nil {
			return err
		}
		data, images, ok := measureStorageBytes(dir, registry, image)
		if !ok {
			return errors.New("cannot measure local file usage")
		}
		usedMB, extraMB := diskBudgetParts(data+images, extra)
		if fits, reason := DiskBudgetVerdict(extraMB, false, false, usedMB, allowance); !fits {
			return errors.New(reason)
		}
		return nil
	})
}

func (d *Daemon) wireArtifactBudget(rt runtime.Runtime) {
	WireArtifactBudget(rt, d.runtimeRegistry, d.limiter, d.cfg.DataDir, func() int { return d.GetConfig().ResourceLimits.MaxDiskGB })
}

// leafRaiseToGB is the max_disk_gb that would cover this leaf on this machine
// today (see DiskAllowanceGBToCover), computed from the gate's own inputs so
// the API verdict and the disk-gate notice quote the same figure.
func (d *Daemon) leafRaiseToGB(leaf CachedLeafInfo) int {
	if leaf.HasPinnedAlternatives {
		return int((leafDiskNeedMB(leaf) + 1023) / 1024)
	}
	need, isContainer, cached := d.leafDiskGateInputs(leaf)
	cost := d.localDiskNeed(leaf, need, isContainer, cached)
	return int((max(need, cost.usedMB+cost.extraMB) + 1023) / 1024)
}

// leafDiskGate is the live per-leaf disk gate: whether fetching work for this
// leaf is currently allowed, and if not, why. Called by shouldFetch (fetch iff
// at least one enabled leaf passes) and by the fetcher (skip exactly the leafs
// that don't).
func (d *Daemon) leafDiskGate(leaf CachedLeafInfo) (bool, string) {
	if d.limiter == nil {
		return true, ""
	}
	if leaf.HasPinnedAlternatives {
		// The leaf estimate includes files we may already have. Only the
		// actual assignment can tell us which bytes to deduct. Keep the
		// absolute free-space floor and the common capacity requirement.
		if err := d.limiter.CheckDiskSpace(d.cfg.DataDir, DiskFloorMB); err != nil {
			return false, err.Error()
		}
		if rr := leaf.ResourceRequirements; rr != nil && rr.MinDiskMB > int64(d.cfg.ResourceLimits.MaxDiskGB)*1024 {
			return false, fmt.Sprintf("leaf requires %d MB of disk allowance", rr.MinDiskMB)
		}
		return true, ""
	}

	need, isContainer, cached := d.leafDiskGateInputs(leaf)
	cost := d.localDiskNeed(leaf, need, isContainer, cached)
	dataDirMB, storeMB := cost.dataMB, cost.storeMB

	if err := d.limiter.CheckDiskSpace(d.cfg.DataDir, int(dataDirMB)); err != nil {
		return false, fmt.Sprintf("data dir %s: %v (leaf needs %d MB + %d MB floor)", d.cfg.DataDir, err, dataDirMB-DiskFloorMB, DiskFloorMB)
	}

	if cost.measured {
		if ok, reason := DiskBudgetVerdict(cost.extraMB, false, false, cost.usedMB, int64(d.cfg.ResourceLimits.MaxDiskGB)*1024); !ok {
			return false, reason
		}
	}

	if storeMB > 0 {
		if paths, ok := d.imageStorePaths(); ok {
			for _, path := range paths {
				if err := d.limiter.CheckDiskSpace(path, int(storeMB)); err != nil {
					// Unknown is not "full" — see noteUnstattableImageStore.
					if errors.Is(err, resource.ErrDiskSpaceUnknown) {
						d.noteUnstattableImageStore(path)
						continue
					}
					return false, fmt.Sprintf("image store %s: %v (a fresh pull of this leaf's image needs %d MB + %d MB floor there)", path, err, need, DiskFloorMB)
				}
			}
		}
	}

	return true, ""
}

// leafImageCached reports whether this leaf's container image is already in the
// engine's store, from the TTL-cached per-image sweep.
func (d *Daemon) leafImageCached(leaf CachedLeafInfo) bool {
	if leaf.ExecutionSpec == nil || leaf.ExecutionSpec.Image == "" {
		return false
	}
	image := leaf.ExecutionSpec.Image
	if cached, known := d.enabledImagesCached()[image]; known {
		return cached
	}
	// An older pinned image may not appear in the public catalog.
	if d.runtimeRegistry != nil {
		if cr, ok := d.runtimeRegistry.GetRuntime("container").(*runtime.ContainerRuntime); ok && cr.Client() != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			exists, err := cr.Client().ImageExists(ctx, image)
			return err == nil && exists
		}
	}
	return false
}

// enabledImagesCached returns image ref -> already-pulled for every enabled
// leaf's image, cached for imageCacheCheckTTL. Empty when no container runtime
// is registered (native-only volunteers, or tests using mock runtimes — which
// keeps the disk gate from ever shelling out under test).
func (d *Daemon) enabledImagesCached() map[string]bool {
	d.imgCacheMu.Lock()
	if !d.imgCacheChecked.IsZero() && time.Since(d.imgCacheChecked) < imageCacheCheckTTL {
		m := d.imgCached
		d.imgCacheMu.Unlock()
		return m
	}
	d.imgCacheMu.Unlock()

	result := d.checkEnabledImagesCached()

	d.imgCacheMu.Lock()
	d.imgCacheChecked = time.Now()
	d.imgCached = result
	d.imgCacheMu.Unlock()
	return result
}

func (d *Daemon) checkEnabledImagesCached() map[string]bool {
	result := make(map[string]bool)
	if d.runtimeRegistry == nil || d.multiClient == nil {
		return result
	}
	cr, ok := d.runtimeRegistry.GetRuntime("container").(*runtime.ContainerRuntime)
	if !ok || cr == nil {
		return result
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range d.multiClient.Servers() {
		for _, lf := range d.enabledLeafs(srv.Name) {
			if lf.ExecutionSpec == nil || lf.ExecutionSpec.Image == "" {
				continue
			}
			img := lf.ExecutionSpec.Image
			if _, seen := result[img]; seen {
				continue
			}
			exists, err := cr.Client().ImageExists(ctx, img)
			result[img] = err == nil && exists
		}
	}
	return result
}

// lettuceDiskUsage measures Lettuce's own disk footprint: everything under
// the data dir (work dirs, checkpoints, artifact caches, logs, identity) plus
// the cached container images of the wanted repositories — superseded copies
// included, because they occupy the allowance until the image reaper reclaims
// them. TTL-cached. ok=false means the measurement failed; callers must treat
// that as unknown, never as zero.
func (d *Daemon) lettuceDiskUsage() (displayMB, bytes int64, ok bool) {
	d.diskUsageMu.Lock()
	if !d.diskUsageChecked.IsZero() && time.Since(d.diskUsageChecked) < diskUsageCheckTTL {
		displayMB, bytes, ok = d.diskUsageMB, d.diskUsageBytes, d.diskUsageOK
		d.diskUsageMu.Unlock()
		return
	}
	d.diskUsageMu.Unlock()

	data, images, ok := measureStorageBytes(d.cfg.DataDir, d.runtimeRegistry, "")
	// Keep the whole-MiB diagnostic separate from exact transfer costs.
	displayMB, bytes = (data>>20)+roundUpMB(images), data+images

	d.diskUsageMu.Lock()
	d.diskUsageChecked = time.Now()
	d.diskUsageMB, d.diskUsageBytes, d.diskUsageOK = displayMB, bytes, ok
	d.diskUsageMu.Unlock()
	return
}

func measureStorageBytes(dir string, registry *RuntimeRegistry, image string) (int64, int64, bool) {
	wsBytes, err := uniqueStorageBytes(dir)
	if err != nil {
		return 0, 0, false
	}
	if registry != nil {
		if cr, ok := registry.GetRuntime("container").(*runtime.ContainerRuntime); ok && cr != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if bytes, ok := cr.WantedImageBytesIncluding(ctx, image); ok {
				return wsBytes, bytes, true
			} else if image != "" {
				// A just-pulled image must be included in the final allowance.
				return 0, 0, false
			}
			// Image bytes unknown (engine unreachable): report the workspace part
			// alone — an underestimate fails open, matching unknown-is-not-full.
		}
	}
	return wsBytes, 0, true
}

// DiskUsage returns Lettuce's measured disk usage and the configured allowance,
// both in MB, for the management metrics endpoint. ok=false when usage cannot
// be measured right now.
func (d *Daemon) DiskUsage() (usedMB, allowanceMB int64, ok bool) {
	usedMB, _, ok = d.lettuceDiskUsage()
	return usedMB, int64(d.cfg.ResourceLimits.MaxDiskGB) * 1024, ok
}

// DirSizeMB counts each regular file once, including a cached artifact
// linked into several work directories. If identity lookup fails, count
// the path so independent copies never disappear from the budget. Unreadable
// entries are skipped rather than failing the whole walk — a work dir being
// deleted mid-walk must not turn the measurement into an error.
func DirSizeMB(root string) (int64, error) {
	bytes, err := uniqueStorageBytes(root)
	return bytes >> 20, err
}

func uniqueStorageBytes(root string) (int64, error) {
	var bytes int64
	seen := make(map[[2]uint64]struct{}) // filesystem and file index, only for hard links
	err := filepath.WalkDir(root, func(path string, de fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err // an unreadable root is a failed measurement, not zero usage
			}
			return fs.SkipDir
		}
		if de.Type().IsRegular() {
			if info, ierr := de.Info(); ierr == nil {
				if info.Size() == 0 {
					return nil
				}
				if id, linked := linkedFileID(path, info); linked {
					if _, counted := seen[id]; counted {
						return nil
					}
					seen[id] = struct{}{}
				}
				bytes += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return bytes, nil
}
