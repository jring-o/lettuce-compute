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

// A container owns a physical device until supervision (including removal)
// finishes. Reservations survive both a settings refresh and reconnection
// to the engine. Only the local container label uses the device identity.
type ContainerGPUs struct {
	mu      sync.Mutex
	cards   []containerGPU
	held    map[string]containerGPU // work unit ID -> physical device
	changed chan struct{}
}

type containerGPU struct {
	card       *GpuDetectionResult
	renderNode string
}

// UseContainerGPUs wires a daemon's reservations before publishing a runtime.
func (c *ContainerRuntime) UseContainerGPUs(pool *ContainerGPUs) { c.gpuPool = pool }

// ContainerBackendSupportsGPU is independent of detection. Detecting a card
// such as an Apple GPU does not imply it is visible inside a Linux VM.
func ContainerBackendSupportsGPU(goos string, backend ContainerBackend, engine, vendor string) bool {
	switch goos {
	case "linux":
		return vendor == "nvidia" || vendor == "amd"
	case "windows":
		return backend == BackendDocker && !strings.EqualFold(engine, "podman") && vendor == "nvidia"
	default:
		return false
	}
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
	var cards []containerGPU
	for _, g := range IndexedGPUs(gpus) {
		if !ContainerBackendSupportsGPU(goos, c.backend, c.engine, g.Vendor) {
			c.logger.Warn("GPU passthrough unavailable on this container backend", "vendor", g.Vendor, "platform", goos, "backend", c.backend, "engine", c.engine)
			continue
		}
		device := containerGPU{card: g}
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

func (p *ContainerGPUs) notify() {
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

// find returns a free device and whether a suitable device exists at all.
// Callers hold mu. A resume requires the exact device on the container label.
func (p *ContainerGPUs) find(vendor, id string) (containerGPU, bool) {
	vendor = strings.TrimSpace(vendor)
	matched := false
	for _, d := range p.cards {
		if id != "" && d.card.DeviceID != id {
			continue
		}
		if vendor != "" && !strings.EqualFold(vendor, "any") && !strings.EqualFold(vendor, d.card.Vendor) {
			continue
		}
		matched = true
		busy := false
		for _, h := range p.held {
			if h.card.DeviceID == d.card.DeviceID {
				busy = true
				break
			}
		}
		if !busy {
			return d, true
		}
	}
	return containerGPU{}, matched
}

// CanPassGPU ignores current occupancy at fetch time. Admission can additionally
// require a free card, e.g. when only the machine's other vendor is idle.
func (c *ContainerRuntime) CanPassGPU(vendor string, requireFree bool) bool {
	p := c.gpuPool
	p.mu.Lock()
	defer p.mu.Unlock()
	device, matched := p.find(vendor, "")
	return matched && (!requireFree || device.card != nil)
}

// acquire serializes selection with reservation. Two slots can pass admission
// together, so wait for a matching card rather than failing the second unit.
func (p *ContainerGPUs) acquire(ctx context.Context, unit, vendor, id string) (containerGPU, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return containerGPU{}, err
		}
		if _, ok := p.held[unit]; ok {
			return containerGPU{}, fmt.Errorf("GPU already assigned to this work unit")
		}
		device, matched := p.find(vendor, id)
		if device.card != nil {
			if p.held == nil {
				p.held = make(map[string]containerGPU)
			}
			p.held[unit] = device
			return device, nil
		}
		if !matched {
			return containerGPU{}, fmt.Errorf("work unit requires GPU but no matching GPU found with container passthrough (type %q)", vendor)
		}
		if id != "" {
			return containerGPU{}, fmt.Errorf("persisted GPU is already in use")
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

func (p *ContainerGPUs) assigned(unit string) containerGPU {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[unit]
}

func (p *ContainerGPUs) release(unit string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.held[unit]; ok {
		delete(p.held, unit)
		p.notify()
	}
}
