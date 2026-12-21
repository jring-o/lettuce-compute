package daemon

import (
	"testing"
)

func TestDiskBudgetVerdictWithCachedArtifacts_CreditsCachedFiles(t *testing.T) {
	// Native or container LLM leaf declaring 10 GB min_disk_mb (8 GB shared file + 2 GB workspace)
	// on a volunteer with a 12 GB disk allowance where the 8 GB shared file is already in
	// {dataDir}/cache/artifacts (counted inside usedMB = 8192).
	const (
		needMB           = 10 * 1024 // 10240 MB declared
		cachedArtifactMB = 8 * 1024  // 8192 MB already in {dataDir}/cache/artifacts
		usedMB           = 8 * 1024  // 8192 MB measured under dataDir
		allowanceMB      = 12 * 1024 // 12288 MB configured
	)

	// Without crediting cached shared_artifacts, 8192 + 10240 = 18432 > 12288 (self-gated!).
	if ok, _ := DiskBudgetVerdict(needMB, false, false, usedMB, allowanceMB); ok {
		t.Fatal("baseline DiskBudgetVerdict(uncached) unexpectedly allowed 8192+10240 under 12288")
	}

	// With cachedArtifactMB credited, incremental need is 10240 - 8192 = 2048 MB;
	// 8192 + 2048 = 10240 <= 12288 -> allowed!
	ok, reason := DiskBudgetVerdictWithCachedArtifacts(needMB, false, false, cachedArtifactMB, usedMB, allowanceMB)
	if !ok {
		t.Fatalf("DiskBudgetVerdictWithCachedArtifacts blocked cached-model leaf: %s", reason)
	}

	// Covering allowance must still be at least raw needMB (10 GB) so the head's
	// dispatch gate (volunteer.max_disk_mb >= leaf.min_disk_mb) stays satisfied.
	if got := DiskAllowanceGBToCoverWithCachedArtifacts(needMB, false, false, cachedArtifactMB, 0); got != 10 {
		t.Errorf("DiskAllowanceGBToCoverWithCachedArtifacts(used=0) = %d GB, want 10 GB", got)
	}

	// Free-space threshold on dataDir drops from 10240+2048=12288 MB to 2048+2048=4096 MB.
	dataDirMB, storeMB := LeafDiskThresholdsWithCachedArtifacts(needMB, false, false, cachedArtifactMB)
	if dataDirMB != 2048+DiskFloorMB || storeMB != 0 {
		t.Errorf("LeafDiskThresholdsWithCachedArtifacts = (%d, %d), want (%d, 0)", dataDirMB, storeMB, 2048+DiskFloorMB)
	}
}
