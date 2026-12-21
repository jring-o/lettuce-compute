package client

import (
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/config"
	gpudetect "github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// SkipHardwareDetectionEnv re-exports the runtime package's env var name so
// callers that only depend on this package can set it without an extra
// import. The actual check lives in runtime.SkipHardwareDetection() so
// DetectHardware and DetectGPUs share one source of truth.
const SkipHardwareDetectionEnv = gpudetect.SkipHardwareDetectionEnv

// Platform detection functions — overridable for testing.
// Defaults are set to platform-specific implementations in hardware_{linux,darwin,windows}.go.
var (
	detectCPUModel        = defaultDetectCPUModel
	detectTotalMemoryMB   = defaultDetectTotalMemoryMB
	detectDiskAvailableMB = defaultDetectDiskAvailableMB
	// cpuidVendor reads the CPU vendor ID from CPUID leaf 0 on x86, or "" on
	// architectures without CPUID (see cpuid_{amd64,other}.go). Overridable so
	// detectCPUVendor's fallback chain can be exercised deterministically in tests.
	cpuidVendor = cpuidVendorString
)

// DiskAvailableMB returns the disk space (in MB) available to the current user
// on the filesystem that contains path, or 0 if it can't be determined. It
// reuses the same platform detection as hardware registration, so callers (the
// daemon's disk gate, the startup readiness banner) can report real free space
// without duplicating the per-OS syscalls.
func DiskAvailableMB(path string) int64 {
	return detectDiskAvailableMB(path)
}

// TotalMemoryMB returns the machine's total physical RAM in MB, or 0 if it can't
// be determined. It reuses the same platform detection as hardware registration, so
// callers (init's resource-limit proposal) can size defaults from real hardware
// without duplicating the per-OS syscalls.
func TotalMemoryMB() int64 {
	return int64(detectTotalMemoryMB())
}

// DetectHardware detects system hardware and builds a HardwareCapabilities proto.
// Config-specified limits override detected hardware maximums.
// Platform-specific detection is in hardware_{linux,darwin,windows}.go.
//
// Sub-detections (CPU model, memory, disk, GPUs) run in parallel and the total
// wall time is capped at gpudetect.DetectHardwareTimeout. Any sub-detection
// that hangs past the cap is treated as "unavailable" and the corresponding
// field falls back to its zero value (e.g. "unknown" CPU model, 0 MB memory,
// no GPUs). This is required so that quirky vendor CLIs (the canonical
// offender: amd-smi taking minutes on hosts without a working ROCm driver)
// cannot block volunteer Register past its RPC deadline.
func DetectHardware(cfg *config.Config) *lettucev1.HardwareCapabilities {
	hw, _ := DetectHardwareWithGPUs(cfg)
	return hw
}

// DetectHardwareWithGPUs is DetectHardware returning, beside the
// advertisement, the raw GPU detection it was built from — the input
// ApplyGPUConfig turns into the advertised GPU list. The daemon keeps it so a
// changed GPU share can be re-advertised without probing the vendor tools
// again (TB-79); it is an empty, non-nil slice when detection ran and found
// nothing, and nil when detection was skipped.
func DetectHardwareWithGPUs(cfg *config.Config) (*lettucev1.HardwareCapabilities, []*gpudetect.GpuDetectionResult) {
	if gpudetect.SkipHardwareDetection() {
		hw := &lettucev1.HardwareCapabilities{
			CpuCores:         int32(runtime.NumCPU()),
			CpuModel:         "unknown",
			MaxCpuCores:      int32(cfg.ResourceLimits.MaxCPUCores),
			MaxMemoryMb:      int32(cfg.ResourceLimits.MaxMemoryMB),
			MaxDiskMb:        int64(cfg.ResourceLimits.MaxDiskGB) * 1024,
			MaxBandwidthMbps: int32(cfg.ResourceLimits.MaxBandwidthMbps),
			Gpus:             []*lettucev1.GpuInfo{},
			Os:               runtime.GOOS,
			CpuArch:          runtime.GOARCH,
		}
		SetHostBudgets(hw, cfg.ResourceLimits)
		return hw, nil
	}

	var (
		resMu    sync.Mutex
		cpuModel = "unknown"
		memMB    int32
		diskMB   int64
		detected []*gpudetect.GpuDetectionResult
	)

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		v := runWithFallback("cpu_model", detectCPUModel, "unknown")
		resMu.Lock()
		cpuModel = v
		resMu.Unlock()
	}()
	go func() {
		defer wg.Done()
		v := runWithFallback("memory_mb", detectTotalMemoryMB, int32(0))
		resMu.Lock()
		memMB = v
		resMu.Unlock()
	}()
	go func() {
		defer wg.Done()
		v := runWithFallback("disk_mb", func() int64 { return detectDiskAvailableMB(cfg.DataDir) }, int64(0))
		resMu.Lock()
		diskMB = v
		resMu.Unlock()
	}()
	go func() {
		defer wg.Done()
		v := runWithFallback("gpus", gpudetect.DetectGPUs, []*gpudetect.GpuDetectionResult{})
		resMu.Lock()
		detected = v
		resMu.Unlock()
	}()

	// Wait with an overall ceiling — individual sub-detections each have their
	// own per-command timeout, but this is the hard outer wall.
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(gpudetect.DetectHardwareTimeout):
		slog.Warn("DetectHardware exceeded aggregate timeout, returning partial results",
			"timeout", gpudetect.DetectHardwareTimeout)
	}

	resMu.Lock()
	curCPUModel := cpuModel
	curMemMB := memMB
	curDiskMB := diskMB
	curDetected := detected
	resMu.Unlock()

	if curDetected == nil {
		curDetected = []*gpudetect.GpuDetectionResult{}
	}
	NormalizeGPUMemory(curDetected, curMemMB)
	gpus := ApplyGPUConfig(cfg, curDetected)
	if gpus == nil {
		gpus = []*lettucev1.GpuInfo{}
	}

	hw := &lettucev1.HardwareCapabilities{
		CpuCores:         int32(runtime.NumCPU()),
		CpuModel:         curCPUModel,
		MaxCpuCores:      int32(cfg.ResourceLimits.MaxCPUCores),
		MemoryTotalMb:    curMemMB,
		MaxMemoryMb:      int32(cfg.ResourceLimits.MaxMemoryMB),
		DiskAvailableMb:  curDiskMB,
		MaxDiskMb:        int64(cfg.ResourceLimits.MaxDiskGB) * 1024,
		MaxBandwidthMbps: int32(cfg.ResourceLimits.MaxBandwidthMbps),
		Gpus:             gpus,
		// Hardware-class inputs for Homogeneous Redundancy. OS/arch come straight from the
		// Go runtime; vendor is read from CPUID on x86 (exact, even for renamed/virtualized
		// parts whose brand string omits the vendor) and falls back to the CPU model string
		// on architectures without CPUID — which is how Apple Silicon (arm64) is classified.
		Os:        runtime.GOOS,
		CpuArch:   runtime.GOARCH,
		CpuVendor: detectCPUVendor(curCPUModel),
	}
	SetHostBudgets(hw, cfg.ResourceLimits)
	return hw, curDetected
}

// SetHostBudgets fills an advertisement's host budgets (TB-85) from the
// configured limits: host_max_memory_mb and host_max_cpu_cores are the
// budgets of work that runs directly on this machine — native and WASM units —
// which, unlike container work, is not bounded by a container engine's VM. A
// head compares a native or WASM leaf with them, and a container leaf with
// max_memory_mb / max_cpu_cores, which the daemon clips to that VM. Each is
// capped at the machine's detected total where the total is known: a head
// refuses a registration claiming more than the machine has, and a limit set
// above the machine buys nothing.
func SetHostBudgets(hw *lettucev1.HardwareCapabilities, rl config.ResourceLimits) {
	if hw == nil {
		return
	}
	mem, cores := int32(rl.MaxMemoryMB), int32(rl.MaxCPUCores)
	if hw.MemoryTotalMb > 0 && mem > hw.MemoryTotalMb {
		mem = hw.MemoryTotalMb
	}
	if hw.CpuCores > 0 && cores > hw.CpuCores {
		cores = hw.CpuCores
	}
	hw.HostMaxMemoryMb = mem
	hw.HostMaxCpuCores = cores
}

// detectCPUVendor returns the CPU vendor token used by the head's HRClass
// ("GenuineIntel", "AuthenticAMD", "Apple", ...; "" if unknown). On x86 it reads
// the vendor directly from CPUID leaf 0 — the canonical, exact source — and only
// falls back to the model-string heuristic when CPUID yields nothing (non-x86
// arches, where cpuidVendor returns ""). This makes the HR fingerprint exact for
// CPUs whose brand string doesn't name the vendor (common under hypervisors and
// for odd/renamed parts), which the heuristic alone could not classify.
func detectCPUVendor(model string) string {
	// Trim the NUL/space padding some emulated vendors leave in the CPUID field
	// (the real probe trims too; this keeps the seam clean for any source).
	if v := strings.Trim(cpuidVendor(), " \x00"); v != "" {
		return v
	}
	return cpuVendorFromModel(model)
}

// cpuVendorFromModel derives a coarse CPU vendor token from the detected CPU model/brand
// string (and the runtime arch for Apple Silicon). It is the fallback used by
// detectCPUVendor on architectures without CPUID (notably arm64 / Apple Silicon);
// on x86 the exact CPUID vendor is preferred. Returns "" when unknown; the head's
// HRClass() then collapses that to "unknown" so the class stays well-formed.
func cpuVendorFromModel(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "intel"):
		return "GenuineIntel"
	case strings.Contains(m, "amd"):
		return "AuthenticAMD"
	case strings.Contains(m, "apple"):
		return "Apple"
	case runtime.GOOS == "darwin" && runtime.GOARCH == "arm64":
		// Apple Silicon brand strings are sometimes just "Apple Mx".
		return "Apple"
	default:
		return ""
	}
}

// runWithFallback invokes fn and recovers from any panic, returning fallback
// instead. Sub-detections call into platform CLIs and DLLs, and we never want
// a misbehaving tool to take down the whole registration flow.
func runWithFallback[T any](label string, fn func() T, fallback T) (out T) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("hardware detection panicked, using fallback", "step", label, "panic", r)
			out = fallback
		}
	}()
	return fn()
}

// ApplyGPUConfig turns detected GPUs into what this volunteer ADVERTISES: the
// global max_gpu_vram_pct, per-GPU overrides, and disabled cards applied. Exported
// and separated from detection so `doctor` can answer "which leafs will this
// machine be sent?" from exactly the numbers the head receives, without a second
// hardware probe. Keeping one copy of the override rules is deliberate: a
// diagnostic that computed a budget differently from the one advertised would
// report machines eligible that the head refuses, which is the defect class this
// belongs to (TB-21).
func ApplyGPUConfig(cfg *config.Config, detected []*gpudetect.GpuDetectionResult) []*lettucev1.GpuInfo {
	cards := ConfiguredGPUs(cfg, detected)
	gpus := make([]*lettucev1.GpuInfo, 0, len(cards))
	for _, g := range cards {
		gpus = append(gpus, &lettucev1.GpuInfo{
			Model:             g.Model,
			Vendor:            g.Vendor,
			VramMb:            g.VRAMMB,
			MaxVramPct:        int32(g.MaxVRAMPct),
			ComputeCapability: g.ComputeCapability,
		})
	}
	return gpus
}

// ConfiguredGPUs supplies the same filtered cards to registration and the
// executor. Keep physical addresses local, including for live config changes.
func ConfiguredGPUs(cfg *config.Config, detected []*gpudetect.GpuDetectionResult) []*gpudetect.GpuDetectionResult {
	if cfg.ResourceLimits.MaxGPUVRAMPct == 0 {
		return nil
	}
	var gpus []*gpudetect.GpuDetectionResult
	for i, g := range gpudetect.IndexedGPUs(detected) {
		maxVRAMPct := cfg.ResourceLimits.MaxGPUVRAMPct
		disabled := false

		for _, ov := range cfg.GPUOverrides {
			// Windows registry fallback can identify a card's vendor but
			// lacks the UUID. Never guess which card the volunteer withheld.
			if ov.Disabled && g.Vendor == "nvidia" &&
				strings.HasPrefix(strings.ToLower(ov.DeviceID), "nvidia:gpu-") &&
				!strings.HasPrefix(strings.ToLower(g.DeviceID), "nvidia:gpu-") {
				disabled = true
				break
			}
			if (ov.DeviceID != "" && strings.EqualFold(ov.DeviceID, g.DeviceID)) || (ov.DeviceID == "" && ov.Index == i) {
				if ov.Disabled {
					disabled = true
					break
				} else if ov.MaxVRAMPct > 0 {
					maxVRAMPct = ov.MaxVRAMPct
				}
			}
		}

		if disabled {
			continue
		}

		g.MaxVRAMPct = maxVRAMPct
		gpus = append(gpus, g)
	}
	return gpus
}

// NormalizeGPUMemory fills missing Apple unified memory before applying a volunteer's GPU share.
func NormalizeGPUMemory(detected []*gpudetect.GpuDetectionResult, memoryMB int32) {
	// Apple Silicon uses unified memory (gpu_darwin.go reports VRAMMB == 0).
	// Backfill physical unified memory so min_gpu_vram_mb and max_gpu_vram_pct
	// work for macOS Metal leaves without changing parseSystemProfilerGPUs.
	for _, g := range detected {
		if g != nil && strings.EqualFold(g.Vendor, "apple") && g.VRAMMB <= 0 && memoryMB > 0 {
			g.VRAMMB = memoryMB
		}
	}
}
