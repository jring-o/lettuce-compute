package runtime

import (
	"context"
	"fmt"
	"runtime"
	"strings"
)

// Both runtimes reserve the same physical devices. Native CUDA tasks are
// bound by UUID, since CUDA ordinals need not agree with the device probe.
// On Apple Silicon only the single integrated Metal device is supported.
// Native applications are trusted to honor visibility and memory settings.
func (n *NativeRuntime) UseGPUReservations(pool *GPUReservations) { n.gpuPool = pool }

func (n *NativeRuntime) SetGPUs(cards []*GpuDetectionResult) {
	n.setNativeGPUs(cards, runtime.GOOS, runtime.GOARCH)
}

func (n *NativeRuntime) setNativeGPUs(cards []*GpuDetectionResult, goos, arch string) {
	var devices []gpuDevice
	for _, g := range IndexedGPUs(cards) {
		switch {
		case (goos == "linux" || goos == "windows") && g.Vendor == "nvidia" && strings.HasPrefix(g.DeviceID, "nvidia:GPU-"):
		case goos == "darwin" && arch == "arm64" && len(cards) == 1 && g.Vendor == "apple":
		default:
			continue
		}
		devices = append(devices, gpuDevice{card: g})
	}
	p := n.gpuPool
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nativeCards = devices
	p.notify()
}

func (n *NativeRuntime) SupportsGPU(id string) bool {
	return n.gpuPool.canRun(RuntimeNative, ExecutionSpec{}, id, false)
}

func (n *NativeRuntime) CanRunGPU(spec ExecutionSpec, requireFree bool) bool {
	return n.gpuPool.canRun(RuntimeNative, spec, "", requireFree)
}

// GPUGrant is persisted alongside the PID, never sent to the head.
func (n *NativeRuntime) GPUGrant(unit string) (string, int64) {
	d := n.gpuPool.assigned(unit)
	if d.card == nil {
		return "", 0
	}
	return d.card.DeviceID, d.grantMB
}

// RestoreGPU runs before a suspended native process can be woken. Its
// environment cannot be changed, so a reduced allowance requires a new run.
func (n *NativeRuntime) RestoreGPU(ctx context.Context, unit string, spec ExecutionSpec, id string, grant int64) error {
	if id == "" {
		return fmt.Errorf("missing device identity for native GPU resume")
	}
	if grant <= 0 {
		return fmt.Errorf("unverified native GPU allowance")
	}
	_, err := n.gpuPool.claim(ctx, unit, RuntimeNative, spec, id, false, grant)
	return err
}

func (n *NativeRuntime) ReleaseGPU(unit string) { n.gpuPool.release(unit) }

func (g *GpuDetectionResult) nativeEnv() []string {
	env := []string{"LETTUCE_GPU_ENABLED=true", "LETTUCE_GPU_VENDOR=" + g.Vendor, fmt.Sprintf("LETTUCE_GPU_VRAM_LIMIT_MB=%d", g.allowedVRAMMB())}
	if g.Vendor == "nvidia" {
		env = append(env, "CUDA_VISIBLE_DEVICES="+strings.TrimPrefix(g.DeviceID, "nvidia:"))
	}
	return env
}
