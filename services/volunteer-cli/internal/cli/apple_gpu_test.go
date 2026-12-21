package cli

import (
	"testing"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/daemon"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

func TestOfflineAppleUnifiedMemory(t *testing.T) {
	req := leafRequirements{name: "render", nativeCapable: true, needsGPU: true, gpuVRAMMB: 4096, gpuType: "METAL"}
	cfg := &config.Config{}
	cfg.ResourceLimits.MaxGPUVRAMPct = 50
	detected := []*runtime.GpuDetectionResult{{Vendor: "apple", DeviceID: "apple:0"}}
	cards := doctorGPUCards(daemon.NewRuntimeRegistry(), cfg, detected, 16384)
	if len(cards) != 1 || cards[0].VramMb != 16384 || cards[0].MaxVramPct != 50 {
		t.Fatalf("offline inventory: %+v", cards)
	}
	for _, mb := range []int32{cards[0].VramMb, 16384} {
		c := volunteerCaps{hasGPU: true, hostMaxMemoryMB: 8192, gpuCards: []*lettucev1.GpuInfo{{Vendor: "apple", VramMb: mb, MaxVramPct: 50, SupportedRuntimes: []string{"NATIVE"}}}}
		le, reason := classifyLeaf(req, c, config.ServerConfig{TrustedRuntimes: []string{"NATIVE"}})
		t.Logf("apple raw VramMB=%d eligible=%t reason=%s", mb, le.eligible, reason)
		if !le.eligible {
			t.Error("16 GiB Apple unified memory should qualify")
		}
	}
}
