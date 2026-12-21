//go:build integration

package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/checkpoint"
)

func TestCheckpointReplicaRecovery(t *testing.T) {
	ctx := t.Context()
	pool := newBG17SingleConnPool(t)
	leaf, unit, vol, _ := bg17Seed(t, pool)
	root := t.TempDir()
	a := checkpoint.NewPgxRepository(pool, root)
	b := checkpoint.NewPgxRepository(pool, root)
	empty := checkpoint.NewPgxRepository(pool, t.TempDir())
	data := []byte("saved progress")
	digest := sha256.Sum256(data)
	cp := checkpoint.Checkpoint{LeafID: leaf, WorkUnitID: unit, VolunteerID: vol.ID, CheckpointSequence: 1, SizeBytes: int64(len(data)), ChecksumSHA256: hex.EncodeToString(digest[:])}
	if err := a.Save(ctx, &cp, data); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, cp.StorageKey)
	read := func(r *checkpoint.PgxRepository, want []byte) {
		t.Helper()
		for _, own := range []bool{true, false} {
			var got *checkpoint.Checkpoint
			var buf []byte
			var err error
			if own {
				got, buf, err = r.GetLatestForVolunteer(ctx, unit, vol.ID)
			} else {
				got, buf, err = r.GetLatest(ctx, unit)
			}
			if err != nil || (got == nil) != (want == nil) || !bytes.Equal(buf, want) {
				t.Errorf("own=%t: restored %q, want %q, err=%v", own, buf, want, err)
			}
		}
	}
	read(b, data)
	// Simulate a replaced replica with an empty root. Do not discard the row
	// another replica still uses, or return a failed RPC to the volunteer.
	read(empty, nil)
	read(checkpoint.NewPgxRepository(pool, root), data)
	// A same-size corruption must also be treated as unavailable.
	if err := os.WriteFile(file, bytes.Repeat([]byte{'x'}, len(data)), 0600); err != nil {
		t.Fatal(err)
	}
	read(b, nil)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	read(b, data)
	cp.CheckpointSequence++
	if err := b.Save(ctx, &cp, data); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("superseded checkpoint still present: %v", err)
	}
	// A retry that raced another replica must not overwrite or remove its file.
	retry := cp
	if err := a.Save(ctx, &retry, data); err == nil {
		t.Error("duplicate save replaced a committed sequence")
	}
	read(a, data)
	if err := a.Delete(ctx, unit); err != nil {
		t.Fatal(err)
	}
	read(b, nil)
	if _, err := os.Stat(filepath.Join(root, cp.StorageKey)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("deleted checkpoint still present: %v", err)
	}
	// An in-flight upload can reach the database after another replica
	// finished the unit and cleaned up all its checkpoint files.
	for _, state := range []string{"VALIDATED", "FAILED"} {
		if _, err := pool.Exec(ctx, "UPDATE work_units SET state=$1 WHERE id=$2", state, unit); err != nil {
			t.Fatal(err)
		}
		cp.CheckpointSequence++
		if err := b.Save(ctx, &cp, data); err == nil {
			t.Errorf("late checkpoint accepted for %s unit", state)
		}
		read(a, nil)
		if _, err := os.Stat(filepath.Join(root, cp.StorageKey)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("late checkpoint left a file after cleanup: %v", err)
		}
	}
}
