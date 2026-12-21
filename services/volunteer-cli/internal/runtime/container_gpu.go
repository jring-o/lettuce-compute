package runtime

import (
	"context"
	"fmt"
	"os"
	"path"
	"regexp"
	goruntime "runtime"
	"strings"
	"sync"
)

const gpuDeviceLabel = "lettuce.gpu-device"
const gpuGrantLabel = "lettuce.gpu-vram-mb"

// A native process or container owns its physical device until supervision
// finishes. Reservations survive both a settings refresh and reconnection
// to the engine. Device identities never travel to a head.
type GPUReservations struct {
	mu          sync.Mutex
	cards       []gpuDevice
	nativeCards []gpuDevice
	held        map[string]gpuDevice // work unit ID -> physical device
	changed     chan struct{}
	// A failed removal must outlive the slot and its deferred release.
	// Only the same engine can confirm what happened to the container.
	retiring map[string]ContainerEngineID // work unit ID -> original engine
	retireMu sync.Mutex                   // serialize retries without holding mu over I/O
}

type gpuDevice struct {
	card       *GpuDetectionResult
	renderNode string
	grantMB    int64 // actual allowance recorded at launch, including on resume
}

// UseGPUReservations wires a daemon's reservations before publishing a runtime.
func (c *ContainerRuntime) UseGPUReservations(pool *GPUReservations) { c.gpuPool = pool }

// GPUDeviceID identifies the card to protect if the engine is unavailable
// when a saved container is recovered.
func (c *ContainerRuntime) GPUDeviceID(unit string) string {
	if d := c.gpuPool.assigned(unit); d.card != nil {
		return d.card.DeviceID
	}
	return ""
}

var pciBusPattern = regexp.MustCompile("^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}[.][0-7]$")
var renderNodePattern = regexp.MustCompile("^renderD[0-9]+$")

// Match the GPU's PCI address, never its ordinal. Unprobed integrated cards
// may occupy lower render nodes. Only accept direct links to render devices.
func amdRenderNode(bus string, readlink func(string) (string, error)) (string, error) {
	if !pciBusPattern.MatchString(bus) {
		return "", fmt.Errorf("invalid or missing AMD PCI address %q", bus)
	}
	link := "/dev/dri/by-path/pci-" + bus + "-render"
	dst, err := readlink(link)
	if err != nil {
		return "", err
	}
	if !path.IsAbs(dst) {
		dst = path.Join(path.Dir(link), dst)
	}
	if path.Dir(dst) != "/dev/dri" || !renderNodePattern.MatchString(path.Base(dst)) {
		return "", fmt.Errorf("invalid AMD render target %q", dst)
	}
	return dst, nil
}

// SetGPUs installs the same configured inventory used for registration,
// retaining only cards this backend can actually pass to a container.
func (c *ContainerRuntime) SetGPUs(gpus []*GpuDetectionResult) {
	goos := goruntime.GOOS
	if c.gpuOS != "" {
		goos = c.gpuOS
	}
	readlink := os.Readlink
	if c.gpuReadlink != nil {
		readlink = c.gpuReadlink
	}
	var cards []gpuDevice
	for _, g := range IndexedGPUs(gpus) {
		if !ContainerBackendSupportsGPU(goos, c.backend, c.engine, g.Vendor) {
			c.logger.Warn("GPU passthrough unavailable on this container backend", "vendor", g.Vendor, "platform", goos, "backend", c.backend, "engine", c.engine)
			continue
		}
		device := gpuDevice{card: g}
		if g.Vendor == "amd" {
			render, err := amdRenderNode(g.PCIBus, readlink)
			if err != nil {
				c.logger.Warn("cannot identify AMD render device; skipping GPU", "error", err)
				continue
			}
			device.renderNode = render
		}
		cards = append(cards, device)
	}
	p := c.gpuPool
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cards = cards
	p.notify()
}

func (p *GPUReservations) notify() {
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func (g *GpuDetectionResult) allowedVRAMMB() int64 {
	if g.MaxVRAMPct <= 0 || g.MaxVRAMPct > 100 || g.VRAMMB <= 0 {
		return 0
	}
	return int64(g.VRAMMB) * int64(g.MaxVRAMPct) / 100
}

// find returns a free device and whether any card satisfies all constraints.
// Callers hold mu. A resume also requires the exact original device.
func (p *GPUReservations) find(kind string, spec ExecutionSpec, id string) (gpuDevice, bool) {
	vendor := strings.TrimSpace(spec.GPUType)
	if strings.EqualFold(vendor, "metal") {
		vendor = "apple"
	}
	cards := p.cards
	if kind == RuntimeNative {
		cards = p.nativeCards
	}
	matched := false
	for _, d := range cards {
		if spec.MinGPUVRAMMB < 0 || d.card.allowedVRAMMB() < int64(spec.MinGPUVRAMMB) {
			continue
		}
		if spec.GPUComputeCapability != "" && d.card.ComputeCapability != spec.GPUComputeCapability {
			continue
		}
		if id != "" && d.card.DeviceID != id {
			continue
		}
		if vendor != "" && !strings.EqualFold(vendor, "any") && !strings.EqualFold(vendor, d.card.Vendor) {
			continue
		}
		matched = true
		busy := false
		for _, h := range p.held {
			if h.card.DeviceID == "" || h.card.DeviceID == d.card.DeviceID {
				busy = true
				break
			}
		}
		if !busy {
			return d, true
		}
	}
	return gpuDevice{}, matched
}

// CanPassGPU ignores current occupancy at fetch time. Admission can additionally
// require a free card, e.g. when only the machine's other vendor is idle.
func (c *ContainerRuntime) CanPassGPU(vendor string, requireFree bool) bool {
	return c.CanRunGPU(ExecutionSpec{GPUType: vendor}, requireFree)
}

func (c *ContainerRuntime) CanRunGPU(spec ExecutionSpec, requireFree bool) bool {
	return c.gpuPool.canRun(RuntimeContainer, spec, "", requireFree)
}

func (c *ContainerRuntime) SupportsGPU(id string) bool {
	return c.gpuPool.canRun(RuntimeContainer, ExecutionSpec{}, id, false)
}

func (p *GPUReservations) canRun(kind string, spec ExecutionSpec, id string, requireFree bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	device, matched := p.find(kind, spec, id)
	return matched && (!requireFree || device.card != nil)
}

// ReserveGPU binds a fresh slot before it asks the head to start its
// deadline. A resumed process or container already owns a specific card.
// Never wait here: a busy device must not block the scheduler.
func ReserveGPU(ctx context.Context, rt Runtime, wu *WorkUnit, prep *PrepareResult) (func(), error) {
	if !wu.ExecutionSpec.GPURequired || prep.OrphanPID > 0 || prep.OrphanContainerID != "" {
		return nil, nil
	}
	var pool *GPUReservations
	switch r := rt.(type) {
	case *NativeRuntime:
		pool = r.gpuPool
	case *ContainerRuntime:
		pool = r.gpuPool
	default:
		return nil, nil
	}
	device, err := pool.claim(ctx, wu.ID, rt.Name(), wu.ExecutionSpec, "", false, 0)
	if err != nil {
		return nil, err
	}
	prep.gpu = device
	return func() {
		prep.gpu = gpuDevice{}
		pool.release(wu.ID)
	}, nil
}

// Standalone executions acquire their own devices. The slot owns its
// reservation through every exit, including refusals before Execute.
func (p *GPUReservations) executionDevice(ctx context.Context, kind string, wu *WorkUnit, prep *PrepareResult) (gpuDevice, func(), error) {
	if prep.gpu.card != nil {
		return prep.gpu, func() {}, ctx.Err()
	}
	device, err := p.acquire(ctx, wu.ID, kind, wu.ExecutionSpec, "")
	return device, func() { p.release(wu.ID) }, err
}

func (p *GPUReservations) acquire(ctx context.Context, unit, kind string, spec ExecutionSpec, id string) (gpuDevice, error) {
	return p.claim(ctx, unit, kind, spec, id, true, 0)
}

func (p *GPUReservations) claim(ctx context.Context, unit, kind string, spec ExecutionSpec, id string, wait bool, restoredGrant int64) (gpuDevice, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return gpuDevice{}, err
		}
		if _, ok := p.held[unit]; ok {
			return gpuDevice{}, fmt.Errorf("GPU already assigned to this work unit")
		}
		device, matched := p.find(kind, spec, id)
		if device.card != nil {
			if p.held == nil {
				p.held = make(map[string]gpuDevice)
			}
			device.grantMB = device.card.allowedVRAMMB()
			if restoredGrant != 0 {
				if restoredGrant < 0 || restoredGrant < int64(spec.MinGPUVRAMMB) || restoredGrant > device.grantMB {
					return gpuDevice{}, fmt.Errorf("incompatible native GPU allowance")
				}
				device.grantMB = restoredGrant
			}
			p.held[unit] = device
			return device, nil
		}
		if !matched {
			return gpuDevice{}, fmt.Errorf("work unit requires GPU but no matching GPU found for %s (type %q, minimum %d MB, capability %q)", kind, spec.GPUType, spec.MinGPUVRAMMB, spec.GPUComputeCapability)
		}
		if id != "" {
			return gpuDevice{}, fmt.Errorf("persisted GPU is already in use")
		}
		if !wait {
			return gpuDevice{}, fmt.Errorf("no compatible GPU is free")
		}
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		p.mu.Lock()
	}
}

func (p *GPUReservations) assigned(unit string) gpuDevice {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[unit]
}

func (p *GPUReservations) release(unit string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, pending := p.retiring[unit]; pending {
		return
	}
	if _, ok := p.held[unit]; ok {
		delete(p.held, unit)
		p.notify()
	}
}

// HoldForRecovery blocks reuse while a saved worker cannot be stopped.
// If the old client recorded no device identity, any card could be busy.
func (p *GPUReservations) HoldForRecovery(unit, deviceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held == nil {
		p.held = make(map[string]gpuDevice)
	}
	if device, held := p.held[unit]; !held || (device.card.DeviceID == "" && deviceID != "") {
		p.held[unit] = gpuDevice{card: &GpuDetectionResult{DeviceID: deviceID}}
		p.notify()
	}
}

func (p *GPUReservations) ReleaseAfterRecovery(unit string) { p.release(unit) }

func (p *GPUReservations) updateRecoveryDevice(unit, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if old, held := p.held[unit]; held && old.card.DeviceID != id {
		p.held[unit] = gpuDevice{card: &GpuDetectionResult{DeviceID: id}}
		p.notify()
	}
}

// PendingGPUCleanup identifies an unresolved container after supervision.
func (p *GPUReservations) PendingGPUCleanup(unit string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, pending := p.retiring[unit]
	if d := p.held[unit]; d.card != nil {
		return d.card.DeviceID, pending
	}
	return "", pending
}
