package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newTestCheckpointManager(t *testing.T, client WorkClient, workDir string) *CheckpointManager {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	return &CheckpointManager{
		client:   client,
		logger:   logger,
		workDir:  workDir,
		wu:       &runtime.WorkUnit{ID: "dc5ff9da-f084-4dd7-86b8-e829669814f8", LeafID: "proj-1"},
		volID:    "vol-1",
		pubKey:   pub,
		interval: 50 * time.Millisecond,
		sequence: 0,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

func TestSaveOnce_Success(t *testing.T) {
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "state.bin"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var savedReq *lettucev1.SaveCheckpointRequest
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			mu.Lock()
			savedReq = req
			mu.Unlock()
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(context.Background())

	if !cm.LastSaveSuccess() {
		t.Error("expected LastSaveSuccess to be true")
	}
	if cm.Sequence() != 1 {
		t.Errorf("expected sequence 1, got %d", cm.Sequence())
	}

	mu.Lock()
	req := savedReq
	mu.Unlock()
	if req == nil {
		t.Fatal("SaveCheckpoint was not called")
	}
	if req.WorkUnitId != "dc5ff9da-f084-4dd7-86b8-e829669814f8" {
		t.Errorf("expected work_unit_id 'wu-1', got %q", req.WorkUnitId)
	}
	if req.VolunteerId != "vol-1" {
		t.Errorf("expected volunteer_id 'vol-1', got %q", req.VolunteerId)
	}
	if req.CheckpointSequence != 1 {
		t.Errorf("expected sequence 1, got %d", req.CheckpointSequence)
	}
	if len(req.CheckpointData) == 0 {
		t.Error("expected non-empty checkpoint data")
	}
}

func TestSaveOnce_EmptyCheckpointDir(t *testing.T) {
	workDir := t.TempDir()
	// No checkpoint directory â€” nothing to save.

	saveCalled := false
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			saveCalled = true
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(context.Background())

	if saveCalled {
		t.Error("SaveCheckpoint should not be called when checkpoint dir doesn't exist")
	}
	if cm.Sequence() != 0 {
		t.Errorf("sequence should remain 0, got %d", cm.Sequence())
	}
}

func TestSaveOnce_EmptyCheckpointDirExists(t *testing.T) {
	workDir := t.TempDir()
	// Create empty checkpoint directory.
	if err := os.MkdirAll(filepath.Join(workDir, "checkpoint"), 0755); err != nil {
		t.Fatal(err)
	}

	saveCalled := false
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			saveCalled = true
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(context.Background())

	if saveCalled {
		t.Error("SaveCheckpoint should not be called for empty checkpoint dir")
	}
}

func TestSaveOnce_RPCFailure(t *testing.T) {
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "data.bin"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			return nil, fmt.Errorf("network error")
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(context.Background())

	if cm.LastSaveSuccess() {
		t.Error("expected LastSaveSuccess to be false after failure")
	}
	// The head may or may not have stored the upload: the sequence stays at
	// the last confirmed one.
	if cm.Sequence() != 0 {
		t.Errorf("sequence = %d after a failed save, want 0", cm.Sequence())
	}
	if !cm.LastSaveAt().IsZero() {
		t.Errorf("LastSaveAt = %v after a failed save, want zero", cm.LastSaveAt())
	}
}

func TestSaveOnce_Rejected(t *testing.T) {
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "data.bin"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			return &lettucev1.SaveCheckpointResponse{Accepted: false, Message: "stale sequence"}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(context.Background())

	if cm.LastSaveSuccess() {
		t.Error("expected LastSaveSuccess to be false after rejection")
	}
}

func TestCheckpointManagerRun_PeriodicSaves(t *testing.T) {
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "state.bin"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	saveCount := 0
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			mu.Lock()
			saveCount++
			mu.Unlock()
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.interval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(cm.doneCh)
		cm.Run(ctx)
	}()

	// Wait for at least 2 saves.
	time.Sleep(80 * time.Millisecond)
	cancel()
	<-cm.doneCh

	mu.Lock()
	count := saveCount
	mu.Unlock()

	// At least 2 periodic saves + 1 final save on context cancellation.
	if count < 2 {
		t.Errorf("expected at least 2 saves, got %d", count)
	}
}

func TestCheckpointManagerRun_FinalSaveOnShutdown(t *testing.T) {
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "state.bin"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	saveCount := 0
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			mu.Lock()
			saveCount++
			mu.Unlock()
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.interval = 10 * time.Second // long interval so periodic save doesn't fire

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(cm.doneCh)
		cm.Run(ctx)
	}()

	// Cancel immediately â€” should trigger final save.
	time.Sleep(10 * time.Millisecond)
	cancel()
	<-cm.doneCh

	mu.Lock()
	count := saveCount
	mu.Unlock()

	if count != 1 {
		t.Errorf("expected exactly 1 final save, got %d", count)
	}
}

func TestSaveOnce_SequenceRecoveryAfterFailure(t *testing.T) {
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "state.bin"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	callCount := 0
	var sent []int32
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			callCount++
			sent = append(sent, req.CheckpointSequence)
			if callCount == 2 {
				// Second call fails.
				return nil, fmt.Errorf("network error")
			}
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)

	// First save: success.
	cm.saveOnce(context.Background())
	if cm.Sequence() != 1 {
		t.Errorf("after first save: sequence = %d, want 1", cm.Sequence())
	}
	if !cm.LastSaveSuccess() {
		t.Error("after first save: expected success")
	}

	// Second save: failure. The sequence stays at the confirmed 1.
	cm.saveOnce(context.Background())
	if cm.Sequence() != 1 {
		t.Errorf("after failed save: sequence = %d, want 1", cm.Sequence())
	}
	if cm.LastSaveSuccess() {
		t.Error("after failed save: expected failure")
	}

	// Third save: success (recovery). The failed upload may have been stored,
	// so the run does not send its number again.
	cm.saveOnce(context.Background())
	if cm.Sequence() != 3 {
		t.Errorf("after recovery save: sequence = %d, want 3", cm.Sequence())
	}
	if !cm.LastSaveSuccess() {
		t.Error("after recovery save: expected success")
	}
	if want := []int32{1, 2, 3}; !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
}

// sequenceHead stands in for the head's SaveCheckpoint. Each volunteer's
// copy keeps its own chain, a save must carry a sequence above the stored one,
// and a refusal reports the stored sequence the way the head does. fault can
// fail an attempt before the save commits, or lose the reply after it.
type sequenceHead struct {
	mu     sync.Mutex
	stored map[string]*lettucev1.SaveCheckpointRequest
	sent   []int32
	fault  func(attempt int) (commit bool, err error)
}

func newSequenceHead() *sequenceHead {
	return &sequenceHead{stored: map[string]*lettucev1.SaveCheckpointRequest{}}
}

func (h *sequenceHead) saveCheckpoint(_ context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sent = append(h.sent, req.CheckpointSequence)
	commit, err := true, error(nil)
	if h.fault != nil {
		commit, err = h.fault(len(h.sent))
	}
	if !commit {
		return nil, err
	}
	if latest := h.stored[req.VolunteerId].GetCheckpointSequence(); req.CheckpointSequence <= latest {
		return nil, lettucev1.StaleCheckpointSequenceError(latest)
	}
	h.stored[req.VolunteerId] = req
	if err != nil {
		return nil, err
	}
	return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
}

// storedProgress returns the progress file inside the checkpoint the head
// stores for the volunteer, with its sequence.
func (h *sequenceHead) storedProgress(t *testing.T, volID string) (string, int32) {
	t.Helper()
	h.mu.Lock()
	req := h.stored[volID]
	h.mu.Unlock()
	if req == nil {
		return "", 0
	}
	out := t.TempDir()
	if err := extractTar(req.CheckpointData, out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "progress"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data), req.CheckpointSequence
}

// taskSlot holds the manager in an execution slot, as a running task does.
func taskSlot(cm *CheckpointManager) *ExecutionSlot {
	return &ExecutionSlot{active: true, wu: cm.wu, checkpoint: cm, prep: &runtime.PrepareResult{WorkDir: cm.workDir}, conn: &ServerConnection{VolunteerID: cm.volID}}
}

// shownSequence is the checkpoint sequence the volunteer shows for the task.
func shownSequence(t *testing.T, cm *CheckpointManager) int32 {
	t.Helper()
	tasks := (&SlotManager{slots: []*ExecutionSlot{taskSlot(cm)}}).GetCurrentTasks(nil)
	if len(tasks) != 1 {
		t.Fatalf("got %d current tasks, want 1", len(tasks))
	}
	return tasks[0].CheckpointSequence
}

// saveTaskState writes the state file the daemon keeps for a running task.
func saveTaskState(t *testing.T, cm *CheckpointManager, dataDir string) {
	t.Helper()
	if err := SaveActiveState(dataDir, []PersistedTask{taskSlot(cm).persistedTask()}); err != nil {
		t.Fatal(err)
	}
}

// resumeTask reads that state file back and builds the checkpoint manager the
// resumed task runs with, as the daemon does after a restart.
func resumeTask(t *testing.T, client WorkClient, dataDir string) *CheckpointManager {
	t.Helper()
	state, err := LoadActiveState(dataDir)
	if err != nil || state == nil || len(state.Tasks) != 1 {
		t.Fatalf("load task state: %+v, %v", state, err)
	}
	pt := state.Tasks[0]
	cm := newTestCheckpointManager(t, client, pt.WorkDir)
	cm.volID = pt.VolunteerID
	cm.sequence = pt.CheckpointSequence
	return cm
}

// Each case saves four versions of the progress file in turn. An upload that
// failed, or whose outcome is unknown, must not stop a later save of newer
// progress, and must not be reported as saved.
func TestSaveOnce_NewerProgressAfterInterruptedUpload(t *testing.T) {
	// The first upload fails, after the head committed it or before.
	failFirst := func(commit bool, err error) func(int) (bool, error) {
		return func(attempt int) (bool, error) {
			if attempt == 1 {
				return commit, err
			}
			return true, nil
		}
	}
	lostReply := func(err error) func(int) (bool, error) { return failFirst(true, err) }
	for _, tc := range []struct {
		name string
		// headStart is this volunteer's sequence on the head from earlier
		// uploads; start is the sequence the manager begins with.
		headStart, start int32
		fault            func(attempt int) (commit bool, err error)
		// before runs ahead of save i and can return a replacement manager.
		before func(t *testing.T, i int, cm *CheckpointManager, head *sequenceHead, dataDir string) *CheckpointManager
		failed []int
		sent   []int32
	}{
		{
			name:   "ErrorBeforeCommit",
			fault:  failFirst(false, status.Error(codes.Unavailable, "connection refused")),
			failed: []int{1},
			sent:   []int32{1, 2, 3, 4},
		},
		{name: "ReplyLostAfterCommit", fault: lostReply(status.Error(codes.Unavailable, "connection reset")), failed: []int{1}, sent: []int32{1, 2, 3, 4}},
		{name: "DeadlineAfterCommit", fault: lostReply(status.Error(codes.DeadlineExceeded, "context deadline exceeded")), failed: []int{1}, sent: []int32{1, 2, 3, 4}},
		{
			// The restarted run starts from the confirmed 0 and sends 1 once
			// more; the head's refusal moves it above the stored 1.
			name:  "ReplyLostThenRestart",
			fault: lostReply(status.Error(codes.Unavailable, "connection reset")),
			before: func(t *testing.T, i int, cm *CheckpointManager, head *sequenceHead, dataDir string) *CheckpointManager {
				if i != 2 {
					return nil
				}
				saveTaskState(t, cm, dataDir)
				return resumeTask(t, cm.client, dataDir)
			},
			failed: []int{1},
			sent:   []int32{1, 1, 2, 3, 4},
		},
		{
			// The state file is written when the task starts, the first save
			// succeeds, and the volunteer stops before writing the file again.
			name: "CrashBeforeSequenceSaved",
			before: func(t *testing.T, i int, cm *CheckpointManager, head *sequenceHead, dataDir string) *CheckpointManager {
				switch i {
				case 1:
					saveTaskState(t, cm, dataDir)
				case 2:
					return resumeTask(t, cm.client, dataDir)
				}
				return nil
			},
			sent: []int32{1, 1, 2, 3, 4},
		},
		{name: "SeveralNumbersBehind", headStart: 5, start: 2, sent: []int32{3, 6, 7, 8, 9}},
		{
			// Another volunteer takes the unit over and resumes from the
			// head's checkpoint, starting from the sequence the head sends.
			name:  "ReassignedAfterReplyLost",
			fault: lostReply(status.Error(codes.Unavailable, "connection reset")),
			before: func(t *testing.T, i int, cm *CheckpointManager, head *sequenceHead, dataDir string) *CheckpointManager {
				if i != 2 {
					return nil
				}
				_, latest := head.storedProgress(t, cm.volID)
				next := newTestCheckpointManager(t, cm.client, cm.workDir)
				next.volID = "vol-2"
				next.sequence = latest
				return next
			},
			failed: []int{1},
			sent:   []int32{1, 2, 3, 4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, dataDir := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(workDir, "checkpoint"), 0o700); err != nil {
				t.Fatal(err)
			}
			head := newSequenceHead()
			head.fault = tc.fault
			if tc.headStart > 0 {
				earlier := t.TempDir()
				if err := os.WriteFile(filepath.Join(earlier, "progress"), []byte("progress0"), 0o600); err != nil {
					t.Fatal(err)
				}
				blob, err := tarDirectory(earlier)
				if err != nil {
					t.Fatal(err)
				}
				head.stored["vol-1"] = &lettucev1.SaveCheckpointRequest{VolunteerId: "vol-1", CheckpointData: blob, CheckpointSequence: tc.headStart}
			}
			cm := newTestCheckpointManager(t, &mockClient{saveCheckpointFn: head.saveCheckpoint}, workDir)
			cm.sequence = tc.start
			for i := 1; i <= 4; i++ {
				if tc.before != nil {
					if next := tc.before(t, i, cm, head, dataDir); next != nil {
						cm = next
					}
				}
				progress := fmt.Sprintf("progress%d", i)
				if err := os.WriteFile(filepath.Join(workDir, "checkpoint", "progress"), []byte(progress), 0o600); err != nil {
					t.Fatal(err)
				}
				savedAt := cm.LastSaveAt()
				cm.saveOnce(t.Context())
				wantSaved := !slices.Contains(tc.failed, i)
				if cm.LastSaveSuccess() != wantSaved {
					t.Errorf("save %d: LastSaveSuccess = %t, want %t", i, cm.LastSaveSuccess(), wantSaved)
				}
				if !wantSaved {
					if !cm.LastSaveAt().Equal(savedAt) {
						t.Errorf("save %d was not confirmed but LastSaveAt moved to %v", i, cm.LastSaveAt())
					}
					continue
				}
				if at := cm.LastSaveAt(); at.IsZero() || at.Before(savedAt) {
					t.Errorf("save %d: LastSaveAt = %v, want the time of this save", i, at)
				}
				if got, _ := head.storedProgress(t, cm.volID); got != progress {
					t.Errorf("save %d: head stores %q, want %q", i, got, progress)
				}
			}
			if !slices.Equal(head.sent, tc.sent) {
				t.Errorf("sent %v, want %v", head.sent, tc.sent)
			}
			got, seq := head.storedProgress(t, cm.volID)
			if got != "progress4" || seq != cm.Sequence() {
				t.Errorf("head stores %q at sequence %d, volunteer is at %d; want progress4 at the volunteer's sequence (sent %v)",
					got, seq, cm.Sequence(), head.sent)
			}
		})
	}
}

// A head that keeps refusing costs one retry per save, not a loop, and the
// next save starts above the highest sequence it reported.
func TestSaveOnce_StaleRetryIsBounded(t *testing.T) {
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "checkpoint"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "checkpoint", "state.bin"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent []int32
	mc := &mockClient{saveCheckpointFn: func(_ context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
		sent = append(sent, req.CheckpointSequence)
		return nil, lettucev1.StaleCheckpointSequenceError(req.CheckpointSequence + 10)
	}}
	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(t.Context())

	if want := []int32{1, 12}; !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
	if cm.LastSaveSuccess() || !cm.LastSaveAt().IsZero() {
		t.Errorf("refused save reported as saved: success=%t at %v", cm.LastSaveSuccess(), cm.LastSaveAt())
	}
	if cm.Sequence() != 22 {
		t.Errorf("Sequence = %d, want 22, the head's last answer", cm.Sequence())
	}
}

// restartTask stops the task and runs it again in the same process: the new
// run starts from the stopped run's sequence, as RestartSlot carries it.
func restartTask(t *testing.T, cm *CheckpointManager, _ string) (*CheckpointManager, int32) {
	t.Helper()
	next := newTestCheckpointManager(t, cm.client, cm.workDir)
	next.volID = cm.volID
	next.sequence = cm.Sequence()
	return next, next.sequence
}

// restartVolunteer saves the task state, stops the volunteer, and resumes the
// task from the state file.
func restartVolunteer(t *testing.T, cm *CheckpointManager, dataDir string) (*CheckpointManager, int32) {
	t.Helper()
	saveTaskState(t, cm, dataDir)
	next := resumeTask(t, cm.client, dataDir)
	return next, next.sequence
}

// A restarted task starts from the sequence the head confirmed. It never shows
// or saves a number the head may not store, and the next save of newer
// progress is stored at the cost of at most one refused upload.
func TestSaveOnce_RestartStartsFromStoredSequence(t *testing.T) {
	for _, tc := range []struct {
		name string
		// confirmed saves succeed, then failed uploads fail before or after
		// the head commits them.
		confirmed, failed int
		committed         bool
		restart           func(*testing.T, *CheckpointManager, string) (*CheckpointManager, int32)
	}{
		{name: "RefusedBeforeCommitThenTaskRestart", confirmed: 4, failed: 1, restart: restartTask},
		{name: "RefusedBeforeCommitThenVolunteerRestart", confirmed: 4, failed: 1, restart: restartVolunteer},
		{name: "ReplyLostThenTaskRestart", confirmed: 4, failed: 1, committed: true, restart: restartTask},
		{name: "ReplyLostThenVolunteerRestart", confirmed: 4, failed: 1, committed: true, restart: restartVolunteer},
		{name: "SeveralUnconfirmedThenVolunteerRestart", confirmed: 2, failed: 3, committed: true, restart: restartVolunteer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, dataDir := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(workDir, "checkpoint"), 0o700); err != nil {
				t.Fatal(err)
			}
			head := newSequenceHead()
			head.fault = func(attempt int) (bool, error) {
				if attempt > tc.confirmed && attempt <= tc.confirmed+tc.failed {
					return tc.committed, status.Error(codes.Unavailable, "connection reset")
				}
				return true, nil
			}
			save := func(cm *CheckpointManager, i int) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(workDir, "checkpoint", "progress"), []byte(fmt.Sprintf("progress%d", i)), 0o600); err != nil {
					t.Fatal(err)
				}
				cm.saveOnce(t.Context())
			}
			cm := newTestCheckpointManager(t, &mockClient{saveCheckpointFn: head.saveCheckpoint}, workDir)
			last := tc.confirmed + tc.failed
			for i := 1; i <= last; i++ {
				save(cm, i)
			}
			if got := shownSequence(t, cm); got != int32(tc.confirmed) {
				t.Errorf("before the restart the task shows sequence %d, want the confirmed %d", got, tc.confirmed)
			}

			_, stored := head.storedProgress(t, cm.volID)
			next, carried := tc.restart(t, cm, dataDir)
			shown := shownSequence(t, next)
			if carried > stored || shown > stored {
				t.Errorf("after the restart the task carries %d and shows %d, but the head stores %d", carried, shown, stored)
			}
			if !tc.committed && (carried != stored || shown != stored) {
				t.Errorf("after the restart the task carries %d and shows %d; want %d, which the head stores", carried, shown, stored)
			}

			calls := len(head.sent)
			save(next, last+1)
			got, seq := head.storedProgress(t, next.volID)
			if want := fmt.Sprintf("progress%d", last+1); !next.LastSaveSuccess() || got != want {
				t.Errorf("first save after the restart: success=%t, head stores %q; want %q", next.LastSaveSuccess(), got, want)
			}
			if shown := shownSequence(t, next); shown != seq || next.Sequence() != seq {
				t.Errorf("after the next save the task shows %d and carries %d, the head stores %d", shown, next.Sequence(), seq)
			}
			if uploads := len(head.sent) - calls; uploads > 2 {
				t.Errorf("the first save after the restart took %d uploads (sent %v), want at most 2", uploads, head.sent)
			}
			t.Logf("sequences sent: %v", head.sent)
		})
	}
}

// The sequence never wraps to a negative number, and a reported stored
// sequence of the largest int32 is not followed.
func TestSaveOnce_SequenceDoesNotWrap(t *testing.T) {
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "checkpoint"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "checkpoint", "state.bin"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent []int32
	mc := &mockClient{saveCheckpointFn: func(_ context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
		sent = append(sent, req.CheckpointSequence)
		return nil, lettucev1.StaleCheckpointSequenceError(math.MaxInt32)
	}}
	cm := newTestCheckpointManager(t, mc, workDir)
	cm.sequence = math.MaxInt32 - 1
	cm.saveOnce(t.Context())
	cm.saveOnce(t.Context())

	if want := []int32{math.MaxInt32, math.MaxInt32}; !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
	if cm.LastSaveSuccess() || cm.Sequence() != math.MaxInt32-1 {
		t.Errorf("success=%t, sequence %d; want a failed save at %d", cm.LastSaveSuccess(), cm.Sequence(), math.MaxInt32-1)
	}
}

func TestSaveOnce_TarError(t *testing.T) {
	workDir := t.TempDir()
	// Create a file (not a directory) at the checkpoint path.
	checkpointPath := filepath.Join(workDir, "checkpoint")
	if err := os.WriteFile(checkpointPath, []byte("not-a-dir"), 0644); err != nil {
		t.Fatal(err)
	}

	saveCalled := false
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			saveCalled = true
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.saveOnce(context.Background())

	if saveCalled {
		t.Error("SaveCheckpoint should not be called when tarDirectory fails")
	}
	if cm.LastSaveSuccess() {
		t.Error("LastSaveSuccess should be false when tarDirectory fails")
	}
	if cm.Sequence() != 0 {
		t.Errorf("sequence should remain 0, got %d", cm.Sequence())
	}
}

func TestSaveOnce_ResumedSequence(t *testing.T) {
	// When resuming from a checkpoint, sequence starts at the resumed value.
	workDir := t.TempDir()
	checkpointDir := filepath.Join(workDir, "checkpoint")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "state.bin"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var lastSeq int32
	mc := &mockClient{
		saveCheckpointFn: func(ctx context.Context, req *lettucev1.SaveCheckpointRequest) (*lettucev1.SaveCheckpointResponse, error) {
			mu.Lock()
			lastSeq = req.CheckpointSequence
			mu.Unlock()
			return &lettucev1.SaveCheckpointResponse{Accepted: true}, nil
		},
	}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.sequence = 5 // Simulating resumption from checkpoint sequence 5.

	cm.saveOnce(context.Background())

	if cm.Sequence() != 6 {
		t.Errorf("sequence = %d, want 6 (resumed from 5)", cm.Sequence())
	}
	mu.Lock()
	seq := lastSeq
	mu.Unlock()
	if seq != 6 {
		t.Errorf("request sequence = %d, want 6", seq)
	}
}

func TestCheckpointManagerStop(t *testing.T) {
	workDir := t.TempDir()
	mc := &mockClient{}

	cm := newTestCheckpointManager(t, mc, workDir)
	cm.interval = 10 * time.Second

	ctx := context.Background()
	go func() {
		defer close(cm.doneCh)
		cm.Run(ctx)
	}()

	// Stop should return quickly.
	done := make(chan struct{})
	go func() {
		cm.Stop()
		close(done)
	}()

	select {
	case <-done:
		// OK
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not return in time")
	}
}
