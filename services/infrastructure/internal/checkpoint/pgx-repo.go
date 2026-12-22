package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lettuce-compute/infrastructure/internal/apierror"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

// PgxRepository implements Repository using pgx and a filesystem shared by head replicas.
type PgxRepository struct {
	pool       *pgxpool.Pool
	storageDir string
}

// NewPgxRepository creates a new PgxRepository.
// storageDir is the root directory for checkpoint file storage.
func NewPgxRepository(pool *pgxpool.Pool, storageDir string) *PgxRepository {
	return &PgxRepository{pool: pool, storageDir: storageDir}
}

// Save stores a checkpoint, replacing any existing checkpoint for the work unit.
// It writes the data to the filesystem and records metadata in file_uploads.
func (r *PgxRepository) Save(ctx context.Context, cp *Checkpoint, data []byte) error {
	// Verify checksum.
	hash := sha256.Sum256(data)
	computed := hex.EncodeToString(hash[:])
	if computed != cp.ChecksumSHA256 {
		return apierror.ValidationError("checkpoint checksum mismatch",
			map[string]string{"computed": computed, "provided": cp.ChecksumSHA256})
	}

	// Publish an immutable file before committing its name. A unique name keeps a
	// retry, an interrupted save, or cleanup from overwriting another replica's
	// bytes. Older sequence-only names remain readable through their stored keys.
	dir := fmt.Sprintf("checkpoints/%s/%s/%s", cp.LeafID, cp.WorkUnitID, cp.VolunteerID)
	absDir := filepath.Join(r.storageDir, dir)
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return apierror.Internal("failed to create checkpoint directory", err)
	}
	file, err := os.CreateTemp(absDir, fmt.Sprintf("%d-*.tar", cp.CheckpointSequence))
	if err != nil {
		return apierror.Internal("failed to create checkpoint file", err)
	}
	var keepFile bool
	defer func() {
		if !keepFile {
			removeFile(ctx, file.Name())
		}
	}()
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return apierror.Internal("failed to write checkpoint file", err)
	}
	storageKey := dir + "/" + filepath.Base(file.Name())
	cp.StorageKey = storageKey
	cp.SizeBytes = int64(len(data))

	// Begin transaction for atomic DB operations.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return apierror.Internal("failed to begin transaction", err)
	}
	defer tx.Rollback(ctx)

	// Two replicas can pass the RPC's sequence check together. Lock the unit
	// before comparing and swapping the published row, after the file I/O.
	var terminal bool
	if err := tx.QueryRow(ctx, "SELECT state IN ('VALIDATED','FAILED') FROM work_units WHERE id=$1 FOR UPDATE",
		cp.WorkUnitID).Scan(&terminal); err != nil {
		return apierror.Internal("failed to lock checkpoint work unit", err)
	}
	if terminal {
		return apierror.Conflict("work unit finished during checkpoint upload", nil)
	}

	// Only replace this volunteer's checkpoint. Rolling back a stale upload
	// restores the row as well as protecting the existing file.
	rows, err := tx.Query(ctx, `
		DELETE FROM file_uploads
		WHERE work_unit_id = $1 AND volunteer_id = $2 AND file_type = 'CHECKPOINT'
		RETURNING storage_key, checkpoint_sequence`, cp.WorkUnitID, cp.VolunteerID)
	if err != nil {
		return apierror.Internal("failed to replace old checkpoint records", err)
	}
	defer rows.Close()
	var oldKeys []string
	var latest int
	for rows.Next() {
		var key string
		var seq int
		if err := rows.Scan(&key, &seq); err != nil {
			return apierror.Internal("failed to scan old checkpoint", err)
		}
		latest = max(latest, seq)
		oldKeys = append(oldKeys, key)
	}
	if err := rows.Err(); err != nil {
		return apierror.Internal("failed to replace old checkpoint records", err)
	}
	// This is the check that holds when overlapping saves of one copy both
	// passed the RPC's check. Report the stored sequence to the caller.
	if len(oldKeys) > 0 && latest >= cp.CheckpointSequence {
		return &StaleSequenceError{Latest: latest}
	}

	// Insert new checkpoint record.
	filename := fmt.Sprintf("checkpoint-%s-%s-%d.tar", cp.WorkUnitID, cp.VolunteerID, cp.CheckpointSequence)
	now := time.Now().UTC()
	err = tx.QueryRow(ctx, `
		INSERT INTO file_uploads (
			leaf_id, file_type, filename, storage_key, size_bytes,
			content_type, checksum_sha256, work_unit_id,
			checkpoint_sequence, volunteer_id, created_at
		) VALUES ($1, 'CHECKPOINT', $2, $3, $4, 'application/x-tar', $5, $6, $7, $8, $9)
		RETURNING id, created_at`,
		cp.LeafID, filename, storageKey, cp.SizeBytes,
		cp.ChecksumSHA256, cp.WorkUnitID,
		cp.CheckpointSequence, cp.VolunteerID, now,
	).Scan(&cp.ID, &cp.CreatedAt)
	if err != nil {
		return apierror.Internal("failed to insert checkpoint record", err)
	}

	// Update work unit checkpoint tracking. With per-(work_unit, volunteer)
	// sequences this column no longer authorizes saves (LatestSequenceForVolunteer
	// does); it only drives the coarse "a checkpoint exists" gate on the
	// assignment, so keep it monotonic across volunteers via GREATEST.
	_, err = tx.Exec(ctx, `
		UPDATE work_units SET
			last_checkpoint_at = $2,
			last_checkpoint_sequence = GREATEST(last_checkpoint_sequence, $3)
		WHERE id = $1`,
		cp.WorkUnitID, now, cp.CheckpointSequence)
	if err != nil {
		return apierror.Internal("failed to update work unit checkpoint metadata", err)
	}

	// A lost commit reply can mean the row is already visible to other
	// replicas. Only remove the new file on a definite rollback.
	keepFile = true
	if err := tx.Commit(ctx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			keepFile = false
		} else {
			slog.WarnContext(ctx, "checkpoint commit outcome unknown, keeping file for reconciliation",
				"work_unit_id", cp.WorkUnitID, "storage_key", cp.StorageKey)
		}
		return apierror.Internal("failed to commit checkpoint", err)
	}

	// Clean up old checkpoint files (best effort, after commit).
	for _, key := range oldKeys {
		removeFile(ctx, filepath.Join(r.storageDir, key))
	}

	return nil
}

// GetLatest returns the latest checkpoint and its data for a work unit.
// Returns nil, nil, nil if no checkpoint exists.
func (r *PgxRepository) GetLatest(ctx context.Context, workUnitID types.ID) (*Checkpoint, []byte, error) {
	var cp Checkpoint
	err := r.pool.QueryRow(ctx, `
		SELECT id, leaf_id, work_unit_id, volunteer_id,
			checkpoint_sequence, storage_key, size_bytes,
			checksum_sha256, created_at
		FROM file_uploads
		WHERE work_unit_id = $1 AND file_type = 'CHECKPOINT'
		ORDER BY checkpoint_sequence DESC
		LIMIT 1`, workUnitID).Scan(
		&cp.ID, &cp.LeafID, &cp.WorkUnitID, &cp.VolunteerID,
		&cp.CheckpointSequence, &cp.StorageKey, &cp.SizeBytes,
		&cp.ChecksumSHA256, &cp.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, apierror.Internal("failed to query checkpoint", err)
	}

	return r.readFile(ctx, &cp)
}

// LatestSequenceForVolunteer returns the highest checkpoint sequence this
// volunteer has stored for the work unit, or 0 if it has none. Sequences are
// scoped per (work_unit, volunteer) so concurrent redundancy copies — each an
// independent computation — never collide on a shared counter.
func (r *PgxRepository) LatestSequenceForVolunteer(ctx context.Context, workUnitID, volunteerID types.ID) (int, error) {
	var seq int
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(checkpoint_sequence), 0)
		FROM file_uploads
		WHERE work_unit_id = $1 AND volunteer_id = $2 AND file_type = 'CHECKPOINT'`,
		workUnitID, volunteerID).Scan(&seq)
	if err != nil {
		return 0, apierror.Internal("failed to query volunteer checkpoint sequence", err)
	}
	return seq, nil
}

// GetLatestForVolunteer returns this volunteer's own latest checkpoint and its
// data for the work unit. Returns nil, nil, nil if this volunteer has none.
func (r *PgxRepository) GetLatestForVolunteer(ctx context.Context, workUnitID, volunteerID types.ID) (*Checkpoint, []byte, error) {
	var cp Checkpoint
	err := r.pool.QueryRow(ctx, `
		SELECT id, leaf_id, work_unit_id, volunteer_id,
			checkpoint_sequence, storage_key, size_bytes,
			checksum_sha256, created_at
		FROM file_uploads
		WHERE work_unit_id = $1 AND volunteer_id = $2 AND file_type = 'CHECKPOINT'
		ORDER BY checkpoint_sequence DESC
		LIMIT 1`, workUnitID, volunteerID).Scan(
		&cp.ID, &cp.LeafID, &cp.WorkUnitID, &cp.VolunteerID,
		&cp.CheckpointSequence, &cp.StorageKey, &cp.SizeBytes,
		&cp.ChecksumSHA256, &cp.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, apierror.Internal("failed to query volunteer checkpoint", err)
	}

	return r.readFile(ctx, &cp)
}

// A missing mount or incomplete restore must not hand a volunteer damaged
// progress. Keep the database record: another replica may still have the
// file, and a restored volume should immediately make it usable again.
func (r *PgxRepository) readFile(ctx context.Context, cp *Checkpoint) (*Checkpoint, []byte, error) {
	data, err := os.ReadFile(filepath.Join(r.storageDir, cp.StorageKey))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, apierror.Internal("failed to read checkpoint file", err)
	}
	if err == nil {
		hash := sha256.Sum256(data)
		if int64(len(data)) == cp.SizeBytes && hex.EncodeToString(hash[:]) == cp.ChecksumSHA256 {
			return cp, data, nil
		}
		err = errors.New("checkpoint size or checksum mismatch")
	}
	slog.WarnContext(ctx, "checkpoint unavailable; check the shared checkpoint mount and restore the matching file from backup",
		"work_unit_id", cp.WorkUnitID, "storage_key", cp.StorageKey, "error", err)
	return nil, nil, nil
}

func removeFile(ctx context.Context, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.WarnContext(ctx, "failed to remove checkpoint file", "path", path, "error", err)
	}
}

// Delete removes all checkpoints for a work unit from both DB and filesystem.
func (r *PgxRepository) Delete(ctx context.Context, workUnitID types.ID) error {
	// Return exactly the files whose rows were removed, even if another
	// replica saves a checkpoint concurrently.
	rows, err := r.pool.Query(ctx, `
		DELETE FROM file_uploads
		WHERE work_unit_id = $1 AND file_type = 'CHECKPOINT' RETURNING storage_key`,
		workUnitID)
	if err != nil {
		return apierror.Internal("failed to query checkpoints for deletion", err)
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return apierror.Internal("failed to scan checkpoint key", err)
		}
		keys = append(keys, key)
	}
	rows.Close()

	if err := rows.Err(); err != nil {
		return apierror.Internal("failed to delete checkpoint records", err)
	}

	// Remove files (best effort).
	for _, key := range keys {
		removeFile(ctx, filepath.Join(r.storageDir, key))
	}

	return nil
}
