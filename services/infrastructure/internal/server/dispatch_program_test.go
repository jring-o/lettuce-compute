package server

import (
	"context"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

type switchedProgram struct {
	leaf.ArtifactVersionRepository
	files            bool
	cache            *dispatchCache
	pendingDuringPin int
}

func (s *switchedProgram) PreviewWorkUnitPins(_ context.Context, ids []types.ID) (map[types.ID]leaf.WorkUnitPin, error) {
	s.pendingDuringPin = s.cache.pendingWriteCount() + s.cache.pendingSpotCheckCount()
	if s.files {
		return map[types.ID]leaf.WorkUnitPin{ids[0]: {Config: &leaf.ExecutionConfig{
			Runtime: "NATIVE", Binaries: map[string]string{"linux_amd64": "https://example.org/app"},
			SharedArtifacts: []leaf.SharedArtifact{{Name: "mesh"}},
		}}}, nil
	}
	return map[types.ID]leaf.WorkUnitPin{ids[0]: {Config: &leaf.ExecutionConfig{Runtime: "NATIVE", Binaries: map[string]string{"linux_amd64": "https://example.org/app"}, GPURequired: true, GPUType: "NVIDIA"}}}, nil
}

func TestPinnedSharedArtifactsCheckedBeforeReservation(t *testing.T) {
	testIncompatibleProgramBeforeReservation(t, true)
}

func TestSharedArtifactRequirementFollowsStagedCopy(t *testing.T) {
	repo, leaves := &fakeWURepo{}, &fakeLeafRepo{}
	c := newTestCache(repo, leaves, &fakeAssignRepo{})
	id, unit, vol := types.NewID(), types.NewID(), types.NewID()
	c.warm(nativeLeaf(id, 2, false, 0), leaves)
	c.stageUnit(unit, id, 2, 0)
	c.deps.artifactVersionRepo = &switchedProgram{cache: c, files: true}
	opts := pinnedOpts(vol, id, nil)
	opts.SupportsSharedArtifacts = true
	if got, _ := c.HandOut(vol, opts, 1); len(got) != 1 || len(got[0].execConfig.SharedArtifacts) != 1 {
		t.Fatal("capable client did not get the file-dependent assignment")
	}
	other := types.NewID()
	if why := candidateRefusal(c, other, pinnedOpts(other, id, nil), unit); why != rejectSharedArtifacts.String() {
		t.Fatalf("second copy lost the pinned file requirement: %q", why)
	}
}

func TestPinnedDeviceCheckedBeforeReservation(t *testing.T) {
	testIncompatibleProgramBeforeReservation(t, false)
}

func testIncompatibleProgramBeforeReservation(t *testing.T, files bool) {
	for _, mode := range []string{"staged", "grouped", "spot-check", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			repo, leaves := &fakeWURepo{}, &fakeLeafRepo{}
			c := newTestCache(repo, leaves, &fakeAssignRepo{})
			id, vol := types.NewID(), types.NewID()
			c.warm(nativeLeaf(id, 1, mode == "spot-check", 100), leaves)
			pin := &switchedProgram{cache: c, files: files}
			c.deps.artifactVersionRepo = pin
			opts := pinnedOpts(vol, id, nil)
			var got []handOutResult
			if mode == "fallback" {
				repo.assignableFn = func(workunit.AssignmentOptions, int, []types.ID, types.ID, time.Duration) ([]*workunit.WorkUnit, error) {
					return freshUnits(id, 1), nil
				}
				got, _ = c.handOutFromDB(t.Context(), vol, vol, "", opts, fallbackPlan{limit: 1})
			} else {
				if mode == "grouped" {
					row := corrRefillRow(types.NewID(), id, "related", workunit.WorkUnitPriorityNormal)
					stageThroughRefill(t, c, repo, row)
				} else {
					c.stageUnit(types.NewID(), id, 1, 0)
				}
				got, _ = c.HandOut(vol, opts, 1)
			}
			if len(got) != 0 || c.inflightFor(vol) != 0 || c.pendingWriteCount() != 0 || c.pendingSpotCheckCount() != 0 || repo.flushedBatches != 0 || pin.pendingDuringPin != 0 {
				t.Errorf("incompatible pin: assignments=%d holds=%d pending=%d spots=%d flushes=%d queued before pin=%d", len(got), c.inflightFor(vol), c.pendingWriteCount(), c.pendingSpotCheckCount(), repo.flushedBatches, pin.pendingDuringPin)
			}
		})
	}
}

func TestStagedDeviceRequirementsFollowUnit(t *testing.T) {
	for _, gpuFirst := range []bool{true, false} {
		repo, leaves := &fakeWURepo{}, &fakeLeafRepo{}
		c := newTestCache(repo, leaves, &fakeAssignRepo{})
		id, vol := types.NewID(), types.NewID()
		current := nativeLeaf(id, 1, false, 0)
		current.ExecutionConfig.GPURequired = !gpuFirst
		c.warm(current, leaves)
		row := refillRow(types.NewID(), id, 1, 0)
		row.ProgramRequirements = &leaf.ExecutionConfig{Runtime: "NATIVE", Binaries: map[string]string{"linux_amd64": "https://example.org/app"}, GPURequired: gpuFirst, GPUType: "NVIDIA"}
		stageThroughRefill(t, c, repo, row)
		opts := pinnedOpts(vol, id, nil)
		if got := candidateRefusal(c, vol, opts, row.WorkUnit.ID); (got == rejectCapabilityMismatch.String()) != gpuFirst {
			t.Errorf("GPU pin %t, CPU offer: %s", gpuFirst, got)
		}
		opts.GPUOffers = []workunit.GPUOffer{{Vendor: "NVIDIA", Runtime: "NATIVE", AllowedVRAMMB: 8192}}
		if got, _ := c.HandOut(vol, opts, 1); len(got) != 1 || c.pendingWriteCount() != 1 {
			t.Errorf("matching offer: %d copies, %d pending writes", len(got), c.pendingWriteCount())
		}
	}
}

func TestFirstDispatchPinsRemainingStagedCopy(t *testing.T) {
	repo, leaves := &fakeWURepo{}, &fakeLeafRepo{}
	c := newTestCache(repo, leaves, &fakeAssignRepo{})
	id, unit, vol := types.NewID(), types.NewID(), types.NewID()
	c.warm(nativeLeaf(id, 2, false, 0), leaves)
	c.stageUnit(unit, id, 2, 0)
	c.deps.artifactVersionRepo = &switchedProgram{cache: c}
	opts := pinnedOpts(vol, id, nil)
	opts.GPUOffers = []workunit.GPUOffer{{Vendor: "NVIDIA", Runtime: "NATIVE", AllowedVRAMMB: 8192}}
	if got, _ := c.HandOut(vol, opts, 1); len(got) != 1 || c.pendingWriteCount() != 1 {
		t.Fatalf("matching first copy was not queued")
	}
	// A later publication no longer requires the device. This staged copy does.
	c.warm(nativeLeaf(id, 2, false, 0), leaves)
	other := types.NewID()
	if why := candidateRefusal(c, other, pinnedOpts(other, id, nil), unit); why != rejectCapabilityMismatch.String() {
		t.Fatalf("CPU-only volunteer still eligible for staged GPU copy: %q", why)
	}
}
