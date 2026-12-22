package daemon

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"sync"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// CheckpointManager periodically saves checkpoint data from the work directory
// to the infrastructure server via gRPC.
type CheckpointManager struct {
	client   WorkClient
	logger   *slog.Logger
	workDir  string
	wu       *runtime.WorkUnit
	volID    string
	pubKey   ed25519.PublicKey
	interval time.Duration
	// sequence is the latest sequence the head confirmed or reported storing,
	// or the one the manager started from, and a restarted run starts from it.
	// sent is the highest sequence this run put on the wire. A failed upload
	// may still have been stored, so this run never sends its number again;
	// a restarted run may, and the head's refusal then lifts sequence.
	sequence int32
	sent     int32

	stopCh chan struct{}
	doneCh chan struct{}

	mu              sync.Mutex
	lastSaveSuccess bool
	lastSaveAt      time.Time
}

// Run starts the checkpoint loop. It saves checkpoints at the configured
// interval and performs one final save when ctx is cancelled (graceful shutdown).
func (cm *CheckpointManager) Run(ctx context.Context) {
	ticker := time.NewTicker(cm.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Final checkpoint on shutdown.
			cm.saveOnce(context.Background())
			return
		case <-cm.stopCh:
			// Final checkpoint before stopping (use Background since ctx may
			// already be cancelled).
			cm.saveOnce(context.Background())
			return
		case <-ticker.C:
			cm.saveOnce(ctx)
		}
	}
}

// Stop signals the checkpoint manager to stop and waits for it to finish.
func (cm *CheckpointManager) Stop() {
	close(cm.stopCh)
	<-cm.doneCh
}

// LastSaveSuccess returns true if the most recent checkpoint save succeeded.
func (cm *CheckpointManager) LastSaveSuccess() bool {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.lastSaveSuccess
}

// LastSaveAt returns the timestamp of the last successful checkpoint save.
func (cm *CheckpointManager) LastSaveAt() time.Time {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.lastSaveAt
}

// Sequence returns the sequence of the latest checkpoint the head confirmed
// or reported storing, or the sequence the manager started from.
func (cm *CheckpointManager) Sequence() int32 {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.sequence
}

// nextSequence reserves a number above every one this run has sent and the
// head is known to store. It stops at the largest int32 rather than wrap.
func (cm *CheckpointManager) nextSequence() int32 {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.sent = max(cm.sequence, cm.sent); cm.sent < math.MaxInt32 {
		cm.sent++
	}
	return cm.sent
}

// headSequence reads the sequence the head reported it already stores from a
// refused upload, and makes the next number go above it.
func (cm *CheckpointManager) headSequence(err error) (int32, bool) {
	latest, ok := lettucev1.LatestCheckpointSequence(err)
	if ok {
		cm.mu.Lock()
		cm.sequence = max(cm.sequence, latest)
		cm.mu.Unlock()
	}
	return latest, ok
}

// saveOnce tars the checkpoint directory and uploads it to the server.
func (cm *CheckpointManager) saveOnce(ctx context.Context) {
	checkpointDir := filepath.Join(cm.workDir, "checkpoint")

	blob, err := tarDirectory(checkpointDir)
	if err != nil {
		cm.logger.Warn("failed to tar checkpoint directory",
			"work_unit_id", cm.wu.ID,
			"error", err,
		)
		cm.mu.Lock()
		cm.lastSaveSuccess = false
		cm.mu.Unlock()
		return
	}

	if blob == nil {
		// Empty or nonexistent checkpoint dir — nothing to upload.
		return
	}

	seq := cm.nextSequence()
	err = cm.upload(ctx, blob, seq)
	if latest, ok := cm.headSequence(err); ok {
		// The head already stores this number or a later one, from an upload
		// whose reply was lost before this run started. Send this progress once
		// more above the stored number.
		cm.logger.Info("head holds a later checkpoint sequence, retrying above it",
			"work_unit_id", cm.wu.ID,
			"sequence", seq,
			"head_sequence", latest,
		)
		seq = cm.nextSequence()
		err = cm.upload(ctx, blob, seq)
		cm.headSequence(err)
	}
	if err != nil {
		cm.logger.Warn("failed to save checkpoint",
			"work_unit_id", cm.wu.ID,
			"sequence", seq,
			"error", err,
		)
		cm.mu.Lock()
		cm.lastSaveSuccess = false
		cm.mu.Unlock()
		return
	}

	cm.logger.Info("checkpoint saved",
		"work_unit_id", cm.wu.ID,
		"sequence", seq,
		"size_bytes", len(blob),
	)
	cm.mu.Lock()
	cm.sequence = seq
	cm.lastSaveSuccess = true
	cm.lastSaveAt = time.Now()
	cm.mu.Unlock()
}

// upload sends one checkpoint and returns nil only when the head confirmed
// that it stored it.
func (cm *CheckpointManager) upload(ctx context.Context, blob []byte, seq int32) error {
	resp, err := cm.client.SaveCheckpoint(ctx, &lettucev1.SaveCheckpointRequest{
		WorkUnitId:         cm.wu.ID,
		VolunteerId:        cm.volID,
		PublicKey:          base64.RawURLEncoding.EncodeToString(cm.pubKey),
		CheckpointData:     blob,
		CheckpointSequence: seq,
	})
	if err != nil {
		return err
	}
	if !resp.GetAccepted() {
		return fmt.Errorf("checkpoint rejected by server: %s", resp.GetMessage())
	}
	return nil
}
