//go:build integration

package leaf

import (
	"context"
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/types"
)

func publishTestVersion(t *testing.T, repo *PgxRepository, leafID types.ID, label string) *ArtifactVersion {
	t.Helper()
	v := &ArtifactVersion{
		LeafID:       leafID,
		VersionLabel: label,
		RuntimeType:  "NATIVE",
		ExecutionConfig: ExecutionConfig{
			Runtime:         "NATIVE",
			BinaryChecksums: map[string]string{"linux_amd64": label + "-checksum"},
		},
	}
	if err := repo.PublishVersion(context.Background(), v); err != nil {
		t.Fatalf("PublishVersion(%s): %v", label, err)
	}
	return v
}

// TestArtifactVersionRegistry covers publish (with immutable-label dedup), activate,
// supersede + execution_config denormalization, history order, rollback, and the
// delete guard for the current version (TODO #38).
func TestArtifactVersionRegistry(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewPgxRepository(pool)

	userID := createTestUser(t, pool, "artifactowner")
	lf := newTestLeaf(&userID)
	if err := repo.Create(ctx, lf); err != nil {
		t.Fatalf("create leaf: %v", err)
	}

	v1 := publishTestVersion(t, repo, lf.ID, "v1")
	if err := repo.SetCurrentVersion(ctx, lf.ID, v1.ID); err != nil {
		t.Fatalf("SetCurrentVersion v1: %v", err)
	}
	cur, err := repo.GetCurrentVersion(ctx, lf.ID)
	if err != nil || cur == nil || cur.ID != v1.ID {
		t.Fatalf("GetCurrentVersion: want v1, got %v err=%v", cur, err)
	}

	// Immutable labels: re-publishing a used label is rejected.
	dup := &ArtifactVersion{LeafID: lf.ID, VersionLabel: "v1", RuntimeType: "NATIVE"}
	if err := repo.PublishVersion(ctx, dup); err == nil {
		t.Fatal("expected duplicate version_label to be rejected")
	}

	// Publish + activate v2 -> v1 superseded, leaf execution_config denormalized to v2.
	v2 := publishTestVersion(t, repo, lf.ID, "v2")
	if err := repo.SetCurrentVersion(ctx, lf.ID, v2.ID); err != nil {
		t.Fatalf("SetCurrentVersion v2: %v", err)
	}
	reread, err := repo.GetByID(ctx, lf.ID)
	if err != nil {
		t.Fatalf("re-read leaf: %v", err)
	}
	if reread.CurrentArtifactVersionID == nil || *reread.CurrentArtifactVersionID != v2.ID {
		t.Fatalf("leaf current pointer not moved to v2")
	}
	if got := reread.ExecutionConfig.BinaryChecksums["linux_amd64"]; got != "v2-checksum" {
		t.Fatalf("execution_config not denormalized to v2: got %q", got)
	}

	// History newest-first.
	versions, err := repo.ListVersions(ctx, lf.ID)
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	if len(versions) != 2 || versions[0].ID != v2.ID {
		t.Fatalf("history: want [v2,v1], got %d entries (first=%v)", len(versions), versions[0].ID)
	}

	// Rollback to v1.
	if err := repo.SetCurrentVersion(ctx, lf.ID, v1.ID); err != nil {
		t.Fatalf("rollback to v1: %v", err)
	}
	if cur, _ = repo.GetCurrentVersion(ctx, lf.ID); cur == nil || cur.ID != v1.ID {
		t.Fatalf("after rollback: want v1, got %v", cur)
	}

	// The current version cannot be deleted; a non-current/unpinned one can.
	if err := repo.DeleteVersion(ctx, lf.ID, v1.ID); err == nil {
		t.Fatal("expected delete of current version to be refused")
	}
	if err := repo.DeleteVersion(ctx, lf.ID, v2.ID); err != nil {
		t.Fatalf("delete non-current v2: %v", err)
	}
}

// TestDeleteVersionIsLeafScoped is the BG-11c object-scoping regression at the
// repository layer: DeleteVersion must act ONLY on a version of the named leaf.
// A version id from a DIFFERENT leaf resolves to NotFound and is never touched,
// even though it is non-current and unpinned (i.e. would otherwise be
// deletable). This is what makes the authOwner wrapper on the route sufficient:
// the wrapper authorizes {leaf_id}, and the SQL acts on that same leaf only.
func TestDeleteVersionIsLeafScoped(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewPgxRepository(pool)

	ownerA := createTestUser(t, pool, "scopeowner-a")
	ownerB := createTestUser(t, pool, "scopeowner-b")
	leafA := newTestLeaf(&ownerA)
	leafB := newTestLeaf(&ownerB)
	if err := repo.Create(ctx, leafA); err != nil {
		t.Fatalf("create leaf A: %v", err)
	}
	if err := repo.Create(ctx, leafB); err != nil {
		t.Fatalf("create leaf B: %v", err)
	}

	// A non-current, never-pinned version of victim leaf B.
	vB := publishTestVersion(t, repo, leafB.ID, "victim-v1")

	// Attacker owns leaf A and names B's version under A's id.
	err := repo.DeleteVersion(ctx, leafA.ID, vB.ID)
	if err == nil {
		t.Fatal("cross-leaf DeleteVersion must be refused, but it succeeded")
	}

	// B's version must still exist.
	if _, err := repo.GetVersionByID(ctx, vB.ID); err != nil {
		t.Fatalf("victim version was removed by a cross-leaf delete: %v", err)
	}

	// The legitimate owner (correct leaf id) can still delete it.
	if err := repo.DeleteVersion(ctx, leafB.ID, vB.ID); err != nil {
		t.Fatalf("owner delete of own version: %v", err)
	}
}

func TestUnversionedArtifactPin(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewPgxRepository(pool)
	userID := createTestUser(t, pool, "snapshotowner")
	lf := newTestLeaf(&userID)
	lf.ExecutionConfig.BinaryChecksums = map[string]string{"linux_amd64": "original"}
	file := SharedArtifact{
		Name: "weights", URL: "https://example.com/original.bin", SizeBytes: 4096,
		SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	lf.ExecutionConfig.SharedArtifacts = []SharedArtifact{file}
	if err := repo.Create(ctx, lf); err != nil {
		t.Fatal(err)
	}
	id := types.NewID()
	if _, err := pool.Exec(ctx, `
		INSERT INTO work_units (id, leaf_id, state, code_artifact_ref, deadline_seconds)
		VALUES ($1, $2, 'QUEUED', 'na', 600)`, id, lf.ID); err != nil {
		t.Fatal(err)
	}

	// A new reader must see exactly what the first one froze, even after
	// the editable config changes and a named version goes live.
	check := func() string {
		t.Helper()
		pin, err := NewPgxRepository(pool).EnsureWorkUnitPin(ctx, id)
		if err != nil || pin.VersionID != nil || pin.Config == nil || pin.Config.BinaryChecksums["linux_amd64"] != "original" {
			t.Fatalf("unexpected anonymous pin: %+v err=%v", pin, err)
		}
		if got := pin.Config.SharedArtifacts; len(got) != 1 || got[0] != file {
			t.Fatalf("assignment lost its original shared file: %+v", got)
		}
		var revision string
		if err := pool.QueryRow(ctx, "SELECT xmin::text FROM work_units WHERE id = $1", id).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	first := check()
	lf.ExecutionConfig.BinaryChecksums["linux_amd64"] = "draft"
	lf.ExecutionConfig.SharedArtifacts[0].URL = "https://example.com/draft.bin"
	if err := repo.Update(ctx, lf); err != nil {
		t.Fatal(err)
	}
	if check() != first {
		t.Fatal("second anonymous handout rewrote the pin")
	}
	v := publishTestVersion(t, repo, lf.ID, "first")
	if err := repo.SetCurrentVersion(ctx, lf.ID, v.ID); err != nil {
		t.Fatal(err)
	}
	if check() != first {
		t.Fatal("handout after first publication rewrote the pin")
	}
}

// TestArtifactVersionPinning covers EnsureWorkUnitPin (first-writer-wins),
// ResolveWorkUnitVersion, and the delete guard for a version pinned by a live unit.
func TestArtifactVersionPinning(t *testing.T) {
	pool, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewPgxRepository(pool)

	userID := createTestUser(t, pool, "pinowner")
	lf := newTestLeaf(&userID)
	if err := repo.Create(ctx, lf); err != nil {
		t.Fatalf("create leaf: %v", err)
	}
	v1 := publishTestVersion(t, repo, lf.ID, "v1")
	if err := repo.SetCurrentVersion(ctx, lf.ID, v1.ID); err != nil {
		t.Fatalf("activate v1: %v", err)
	}
	v2 := publishTestVersion(t, repo, lf.ID, "v2")

	wuID := types.NewID()
	if _, err := pool.Exec(ctx, `
		INSERT INTO work_units (id, leaf_id, state, code_artifact_ref, deadline_seconds)
		VALUES ($1, $2, 'QUEUED', 'na', 600)`, wuID, lf.ID); err != nil {
		t.Fatalf("insert work unit: %v", err)
	}

	if got, err := repo.ResolveWorkUnitVersion(ctx, wuID); err != nil || got != nil {
		t.Fatalf("unpinned unit must not inherit the leaf's current version: got=%v err=%v", got, err)
	}

	// First pin wins; a later pin to a different version is ignored.
	if got, err := repo.EnsureWorkUnitPin(ctx, wuID); err != nil || got.VersionID == nil || *got.VersionID != v1.ID || got.Config != nil {
		t.Fatalf("EnsureWorkUnitPin first: got=%v err=%v", got, err)
	}
	if err := repo.SetCurrentVersion(ctx, lf.ID, v2.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.EnsureWorkUnitPin(ctx, wuID); err != nil || got.VersionID == nil || *got.VersionID != v1.ID || got.Config != nil {
		t.Fatalf("EnsureWorkUnitPin second must stay v1: got=%v err=%v", got, err)
	}

	// ResolveWorkUnitVersion returns the pin.
	if rv, err := repo.ResolveWorkUnitVersion(ctx, wuID); err != nil || rv == nil || *rv != v1.ID {
		t.Fatalf("ResolveWorkUnitVersion: got=%v err=%v", rv, err)
	}

	// A version pinned by a non-terminal unit cannot be deleted.
	if err := repo.DeleteVersion(ctx, lf.ID, v1.ID); err == nil {
		t.Fatal("expected delete of a live-pinned version to be refused")
	}
}
