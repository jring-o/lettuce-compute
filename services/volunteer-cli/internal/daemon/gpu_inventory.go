package daemon

import (
	"strings"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/client"
	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

type gpuRuntime interface {
	UseGPUReservations(*runtime.GPUReservations)
	SetGPUs([]*runtime.GpuDetectionResult)
	SupportsGPU(string) bool
	CanRunGPU(runtime.ExecutionSpec, bool) bool
}

// ConfigureGPUs keeps physical IDs local. Advertise capabilities for each
// card and only the runtimes that can address that card on this machine.
func ConfigureGPUs(registry *RuntimeRegistry, cfg *config.Config, detected []*runtime.GpuDetectionResult) []*lettucev1.GpuInfo {
	cards := client.ConfiguredGPUs(cfg, detected)
	advertised := client.ApplyGPUConfig(cfg, detected)
	if registry == nil {
		return advertised
	}
	for _, kind := range []string{runtime.RuntimeNative, runtime.RuntimeContainer} {
		r, ok := registry.GetRuntime(kind).(gpuRuntime)
		if !ok {
			continue
		}
		r.SetGPUs(cards)
		for idx, card := range cards {
			if r.SupportsGPU(card.DeviceID) {
				advertised[idx].SupportedRuntimes = append(advertised[idx].SupportedRuntimes, strings.ToUpper(kind))
			}
		}
	}
	return advertised
}

func (d *Daemon) refreshGPUInventory() {
	d.hwMu.RLock()
	detected := d.detectedGPUs
	d.hwMu.RUnlock()
	if detected == nil {
		return
	}
	cards := ConfigureGPUs(d.runtimeRegistry, d.GetConfig(), detected)
	d.updateAdvertisedHardware(func(hw *lettucev1.HardwareCapabilities) { hw.Gpus = cards })
}

func (d *Daemon) gpuFits(wu *runtime.WorkUnit, free bool) bool {
	if d.runtimeRegistry == nil {
		return true
	}
	kind := runtime.NormalizeRuntimeName(wu.Runtime)
	if isContainerUnit(wu) {
		kind = runtime.RuntimeContainer
	}
	if rt, ok := d.runtimeRegistry.GetRuntime(kind).(gpuRuntime); ok {
		return rt.CanRunGPU(wu.ExecutionSpec, free)
	}
	return true
}

// A slot counts immediately, even while StartWork is outstanding and the
// executor has not yet reserved a device. Do not promise another slot the
// same last card of a requested vendor. The pool arbitrates ANY requests.
func (d *Daemon) vendorSlotsFull(spec runtime.ExecutionSpec, sm *SlotManager) bool {
	vendor := strings.ToUpper(spec.GPUType)
	if vendor == "" || vendor == "ANY" {
		return false
	}
	if vendor == "METAL" {
		vendor = "APPLE"
	}
	n := 0
	for _, gpu := range d.advertisedHardware().GetGpus() {
		if strings.EqualFold(gpu.GetVendor(), vendor) {
			n++
		}
	}
	if n == 0 {
		return false
	}
	for _, wu := range sm.ActiveWorkUnits() {
		used := strings.ToUpper(wu.ExecutionSpec.GPUType)
		if used == "METAL" {
			used = "APPLE"
		}
		if wu.ExecutionSpec.GPURequired && used == vendor {
			n--
		}
	}
	return n <= 0
}
