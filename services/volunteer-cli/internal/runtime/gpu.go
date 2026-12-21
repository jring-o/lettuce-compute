package runtime

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// GpuDetectionResult holds detected GPU information.
type GpuDetectionResult struct {
	Model             string
	Vendor            string // "nvidia", "amd", "intel", "apple"
	VRAMMB            int32
	ComputeCapability string

	// These addresses are local to this host. Only capabilities travel to heads.
	VendorIndex int    // ordinal in the vendor tool, before filtering
	DeviceID    string // stable override key, also used for container ownership
	PCIBus      string // AMD render-node lookup
	MaxVRAMPct  int    // configured per-card budget
}

// CommandExecutor runs an external command and returns its output.
// Override in tests for mocking. The default is set per-platform
// (cmd_default.go / cmd_windows.go) to suppress console popups on Windows.
//
// This variable is the legacy seam. New code paths should prefer
// CommandExecutorCtx so the caller controls the timeout — see
// DetectionCommandTimeout for the value used by hardware detection.
var CommandExecutor = defaultCommandExecutor

// CommandExecutorCtx runs an external command with an explicit context.
// Detection code uses this with a short per-command timeout
// (DetectionCommandTimeout) so a hung CLI like a broken amd-smi cannot block
// volunteer registration. Override in tests for mocking.
var CommandExecutorCtx = defaultCommandExecutorCtx

// runDetectionCommand invokes CommandExecutorCtx with the standard per-command
// detection timeout. Returns ("", true) when the command failed for any reason
// (not installed, timed out, non-zero exit) so callers can degrade to "tool
// unavailable" instead of propagating the error.
func runDetectionCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DetectionCommandTimeout)
	defer cancel()
	return CommandExecutorCtx(ctx, name, args...)
}

// gpuDetector is one vendor- or platform-specific GPU probe. The set that runs
// is chosen per platform (platformGPUDetectors): the vendor command-line tools
// are safe to launch on Linux and macOS, but on Windows AMD's amd-smi requests
// UAC elevation the moment it starts — so Windows enumerates display adapters
// from the registry instead and launches only nvidia-smi.
type gpuDetector struct {
	label string
	fn    func() ([]*GpuDetectionResult, error)
}

// DetectGPUs discovers all available GPUs across vendors.
//
// The platform's sub-detections run in parallel under an aggregate timeout
// (DetectHardwareTimeout) so a single hung CLI cannot serialize the others
// and so the total wall time is bounded even if every sub-call hits its own
// per-command timeout. Any sub-detection that errors or times out is treated
// as "no GPUs of that vendor" and logged — never propagated.
func DetectGPUs() []*GpuDetectionResult {
	if SkipHardwareDetection() {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), DetectHardwareTimeout)
	defer cancel()

	return collectGPUs(ctx, platformGPUDetectors())
}

// Probe concurrently but concatenate in detector order. The resulting machine
// indices must not depend on which vendor's command happened to finish first.
func collectGPUs(ctx context.Context, detectors []gpuDetector) []*GpuDetectionResult {
	var wg sync.WaitGroup
	batches := make([][]*GpuDetectionResult, len(detectors))
	collect := func(i int, label string, fn func() ([]*GpuDetectionResult, error)) {
		defer wg.Done()
		done := make(chan struct{})
		var (
			detected []*GpuDetectionResult
			err      error
		)
		go func() {
			defer close(done)
			detected, err = fn()
		}()
		select {
		case <-done:
		case <-ctx.Done():
			slog.Warn("GPU detection timed out, skipping", "vendor", label)
			return
		}
		if err != nil {
			slog.Warn("GPU detection failed", "vendor", label, "error", err)
		}
		batches[i] = detected
	}

	wg.Add(len(detectors))
	for i, d := range detectors {
		go collect(i, d.label, d.fn)
	}
	wg.Wait()

	var results []*GpuDetectionResult
	for _, batch := range batches {
		results = append(results, batch...)
	}
	return IndexedGPUs(results)
}

// IndexedGPUs copies the inventory before applying overrides. Preserve vendor
// ordinals even when a disabled card will be removed from the middle of it.
func IndexedGPUs(raw []*GpuDetectionResult) []*GpuDetectionResult {
	var out []*GpuDetectionResult
	next := make(map[string]int)
	for _, g := range raw {
		if g == nil {
			continue
		}
		card := *g
		card.Vendor = strings.ToLower(strings.TrimSpace(card.Vendor))
		if card.DeviceID == "" {
			card.VendorIndex = next[card.Vendor]
			card.DeviceID = card.Vendor + ":" + strconv.Itoa(card.VendorIndex)
			if card.Vendor == "amd" && card.PCIBus != "" {
				card.DeviceID = "amd:" + card.PCIBus
			}
		}
		next[card.Vendor] = card.VendorIndex + 1
		out = append(out, &card)
	}
	return out
}

// detectNVIDIAGPUs uses nvidia-smi to detect NVIDIA GPUs. nvidia-smi ships
// with NVIDIA's driver on every platform, runs unelevated, and is the only
// source of CUDA compute capability, so it is used everywhere.
func detectNVIDIAGPUs() ([]*GpuDetectionResult, error) {
	out, err := runDetectionCommand("nvidia-smi",
		"--query-gpu=name,memory.total,compute_cap,index,uuid",
		"--format=csv,noheader,nounits")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, nil
		}
		slog.Warn("nvidia-smi command failed", "error", err)
		return nil, nil
	}

	return parseNvidiaSmiCSV(string(out)), nil
}

// parseNvidiaSmiCSV parses nvidia-smi CSV output.
// Expected columns: name, VRAM MB, compute capability, vendor index, UUID.
func parseNvidiaSmiCSV(output string) []*GpuDetectionResult {
	var results []*GpuDetectionResult
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 3 {
			slog.Warn("malformed nvidia-smi output line", "line", line)
			continue
		}

		model := strings.TrimSpace(fields[0])
		vramStr := strings.TrimSpace(fields[1])
		cc := strings.TrimSpace(fields[2])

		vram, err := strconv.ParseInt(vramStr, 10, 32)
		if err != nil || vram <= 0 {
			slog.Warn("invalid VRAM from nvidia-smi, skipping GPU", "value", vramStr)
			continue
		}

		var id string
		index := len(results)
		if len(fields) >= 5 {
			index, err = strconv.Atoi(strings.TrimSpace(fields[3]))
			if err != nil || index < 0 {
				continue
			}
			id = "nvidia:" + strconv.Itoa(index)
			if uuid := strings.TrimSpace(fields[4]); strings.HasPrefix(uuid, "GPU-") {
				id = "nvidia:" + uuid
			}
		}
		results = append(results, &GpuDetectionResult{
			DeviceID:          id,
			VendorIndex:       index,
			Model:             model,
			Vendor:            "nvidia",
			VRAMMB:            int32(vram),
			ComputeCapability: cc,
		})
	}
	return results
}

// parseRocmSmiCSV parses rocm-smi --csv output (also the shape of
// amd-smi list --csv). The command itself is only launched on non-Windows
// platforms — see gpu_amd_cli.go.
func parseRocmSmiCSV(output string) []*GpuDetectionResult {
	var results []*GpuDetectionResult
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return nil
	}

	header := strings.Split(lines[0], ",")
	nameIdx := -1
	vramIdx := -1
	busIdx := -1
	for i, col := range header {
		col = strings.TrimSpace(strings.ToLower(col))
		if nameIdx == -1 && (strings.Contains(col, "card series") || strings.Contains(col, "name") || strings.Contains(col, "product")) {
			nameIdx = i
		}
		if col == "pci bus" || col == "bdf" || col == "pci bus id" || col == "pci bus address" {
			busIdx = i
		}
		if strings.Contains(col, "vram total") {
			vramIdx = i
		}
	}

	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")

		model := "AMD GPU"
		if nameIdx >= 0 && nameIdx < len(fields) {
			m := strings.TrimSpace(fields[nameIdx])
			if m != "" {
				model = m
			}
		}

		var vramMB int32
		if vramIdx >= 0 && vramIdx < len(fields) {
			vramStr := strings.TrimSpace(fields[vramIdx])
			vramBytes, err := strconv.ParseInt(vramStr, 10, 64)
			if err == nil && vramBytes > 0 {
				vramMB = int32(vramBytes / (1024 * 1024))
			}
		}

		if vramMB <= 0 {
			slog.Warn("skipping AMD GPU with 0 VRAM", "model", model)
			continue
		}

		var bus string
		if busIdx >= 0 && busIdx < len(fields) {
			bus = strings.ToLower(strings.TrimSpace(fields[busIdx]))
		}
		results = append(results, &GpuDetectionResult{
			PCIBus: bus,
			Model:  model,
			Vendor: "amd",
			VRAMMB: vramMB,
		})
	}
	return results
}

// applyGfxVersions merges GFX versions from rocm-smi --showgfxversion into results.
func applyGfxVersions(results []*GpuDetectionResult, output string) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return
	}

	header := strings.Split(lines[0], ",")
	gfxIdx := -1
	for i, col := range header {
		if strings.Contains(strings.ToLower(strings.TrimSpace(col)), "gfx") {
			gfxIdx = i
			break
		}
	}
	if gfxIdx < 0 {
		return
	}

	for i, line := range lines[1:] {
		if i >= len(results) {
			break
		}
		fields := strings.Split(strings.TrimSpace(line), ",")
		if gfxIdx < len(fields) {
			results[i].ComputeCapability = strings.TrimSpace(fields[gfxIdx])
		}
	}
}
