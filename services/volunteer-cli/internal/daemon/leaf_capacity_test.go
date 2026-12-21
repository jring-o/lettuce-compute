package daemon

import (
	"testing"

	"github.com/lettuce-compute/volunteer-cli/internal/config"
)

func TestLeafCPUStatusReportsTaskLimits(t *testing.T) {
	for _, tt := range []struct {
		name                                       string
		memMB, vmMB, vmCores, slots, maxTasks, cap int
		runs, uncapped                             int
		limit                                      string
	}{
		{"CPU", 16384, 0, 0, 8, 0, 0, 4, 4, "CPU budget"},
		{"memory", 2048, 0, 0, 8, 0, 3, 2, 2, "memory budget"},
		{"VM CPUs", 16384, 0, 4, 8, 0, 0, 2, 2, "container VM CPU budget"},
		{"VM memory", 16384, 1280, 4, 8, 0, 2, 1, 1, "container VM memory budget"},
		{"per-leaf cap", 16384, 0, 0, 8, 0, 1, 1, 4, "leaf cap"},
		{"running task limit", 16384, 0, 0, 8, 2, 3, 2, 2, "running task limit"},
		{"slot count", 16384, 0, 0, 2, 0, 3, 2, 2, "slot count"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, _, _, _ := tb85Mini(t, tt.memMB, 8, tt.vmMB, tt.vmCores)
			d.cfg.MaxRunningTasks = tt.maxTasks
			d.slotManager = NewSlotManager(tt.slots, d.logger)
			container := tb85Leafs(1)[0]
			container.ResourceRequirements = &CachedResourceRequirements{MinCPUCores: 2}
			srv := d.multiClient.Servers()[0]
			srv.Config.Name = srv.Name
			d.cfg.Servers = []config.ServerConfig{srv.Config}
			if tt.cap > 0 {
				d.cfg.Servers[0].LeafPreferences.MaxRunning = map[string]int{container.Slug: tt.cap}
			}
			d.leafCache.PopulateForTest(srv.Name, &CachedHeadInfo{Name: srv.Name, Leafs: []CachedLeafInfo{container}})
			d.weightedSelector.SetLeafWeights(srv.Name, map[string]int{container.Slug: 100})
			status := d.LeafCPUStatus(container)
			if status.RunsAtOnce != tt.runs || status.UncappedRunsAtOnce != tt.uncapped || status.RunsAtOnceLimit != tt.limit {
				t.Errorf("got %+v, want %d running, %d uncapped, limited by %s", status, tt.runs, tt.uncapped, tt.limit)
			}
			if n := d.leafSlotsFor(container); n != status.RunsAtOnce {
				t.Errorf("reported %d but scheduler buffers for %d", status.RunsAtOnce, n)
			}
		})
	}
}
