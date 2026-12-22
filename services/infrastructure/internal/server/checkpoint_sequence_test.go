//go:build integration

package server_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lettuce-compute/infrastructure/internal/checkpoint"
	"github.com/lettuce-compute/infrastructure/internal/types"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
)

// staleCheckRepo answers the RPC's sequence check with 0, as a check that ran
// before an overlapping save of the same copy committed would. The
// repository's own check under the work unit lock is then the one that holds.
type staleCheckRepo struct{ checkpoint.Repository }

func (staleCheckRepo) LatestSequenceForVolunteer(context.Context, types.ID, types.ID) (int, error) {
	return 0, nil
}

func saveCPSequence(ctx context.Context, client lettucev1.VolunteerServiceClient, key cpKey, wuID, volID types.ID, seq int32, data string) error {
	_, err := client.SaveCheckpoint(signCP(ctx, key), &lettucev1.SaveCheckpointRequest{
		WorkUnitId:         wuID.String(),
		VolunteerId:        volID.String(),
		CheckpointData:     []byte(data),
		CheckpointSequence: seq,
	})
	return err
}

// wantStaleSequence fails unless err is the head's answer to a sequence that
// does not advance, reporting latest the way clients read it.
func wantStaleSequence(t *testing.T, err error, latest int32) {
	t.Helper()
	if got, ok := lettucev1.LatestCheckpointSequence(err); !ok || got != latest {
		t.Errorf("got %v; want ALREADY_EXISTS reporting stored sequence %d", err, latest)
	}
}

// storedCPSequence returns how many checkpoint rows the volunteer has for the
// unit and the highest sequence among them.
func storedCPSequence(t *testing.T, ctx context.Context, pool *pgxpool.Pool, wuID, volID types.ID) (rows, latest int) {
	t.Helper()
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(MAX(checkpoint_sequence), 0) FROM file_uploads
		WHERE work_unit_id = $1 AND volunteer_id = $2 AND file_type = 'CHECKPOINT'`,
		wuID, volID).Scan(&rows, &latest); err != nil {
		t.Fatalf("read stored checkpoint: %v", err)
	}
	return rows, latest
}

// wantStoredCheckpoint checks what the volunteer gets back from the head.
func wantStoredCheckpoint(t *testing.T, ctx context.Context, client lettucev1.VolunteerServiceClient, key cpKey, wuID types.ID, seq int32, data string) {
	t.Helper()
	resp, err := client.GetCheckpoint(signCP(ctx, key), &lettucev1.GetCheckpointRequest{WorkUnitId: wuID.String()})
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if !resp.HasCheckpoint || resp.CheckpointSequence != seq || string(resp.CheckpointData) != data {
		t.Errorf("head returns sequence %d with %q (present %t); want %d with %q",
			resp.CheckpointSequence, resp.CheckpointData, resp.HasCheckpoint, seq, data)
	}
}

// A client that resends a stored number, or falls several numbers behind,
// learns the stored sequence from the refusal. Numbers skipped by uploads
// that failed leave no trace in what the head keeps or returns.
func TestSaveCheckpoint_StaleSequenceReportsStoredSequence(t *testing.T) {
	pool, client, cleanup := setupCheckpointServer(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	userID := createCPTestUser(t, pool)
	leafID := createCPTestProject(t, pool, &userID, true)
	key, volID := registerCPVolunteer(t, ctx, client)
	wuID := createCPAssignedWorkUnit(t, pool, leafID, volID)
	save := func(seq int32, data string) error { return saveCPSequence(ctx, client, key, wuID, volID, seq, data) }

	// The head stores sequence 1; suppose the reply never reaches the volunteer.
	if err := save(1, "progress1"); err != nil {
		t.Fatalf("save 1: %v", err)
	}
	// The same number with newer progress, as a volunteer that restarted from
	// an older saved number sends it.
	wantStaleSequence(t, save(1, "progress2"), 1)
	if err := save(2, "progress2"); err != nil {
		t.Fatalf("save 2: %v", err)
	}
	// Sequences 3 and 4 were spent on uploads that failed.
	if err := save(5, "progress3"); err != nil {
		t.Fatalf("save 5: %v", err)
	}
	wantStaleSequence(t, save(3, "progress4"), 5)
	if err := save(6, "progress4"); err != nil {
		t.Fatalf("save 6: %v", err)
	}

	if rows, latest := storedCPSequence(t, ctx, pool, wuID, volID); rows != 1 || latest != 6 {
		t.Errorf("volunteer has %d checkpoint rows, latest %d; want 1 row at 6", rows, latest)
	}
	wantStoredCheckpoint(t, ctx, client, key, wuID, 6, "progress4")
	var unitSeq int
	if err := pool.QueryRow(ctx, "SELECT last_checkpoint_sequence FROM work_units WHERE id = $1", wuID).Scan(&unitSeq); err != nil {
		t.Fatal(err)
	}
	if unitSeq != 6 {
		t.Errorf("work unit records sequence %d, want 6", unitSeq)
	}
}

// The stored sequence a refusal reports is the volunteer's own, so one copy
// of a unit never moves another copy's numbers.
func TestSaveCheckpoint_StaleSequenceIsPerVolunteer(t *testing.T) {
	pool, client, cleanup := setupCheckpointServer(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	userID := createCPTestUser(t, pool)
	leafID := createCPTestProject(t, pool, &userID, true)
	keyA, volA := registerCPVolunteer(t, ctx, client)
	keyB, volB := registerCPVolunteer(t, ctx, client)
	wuID := createCPAssignedWorkUnit(t, pool, leafID, volA)
	addOpenCopy(t, pool, wuID, volB)

	if err := saveCPSequence(ctx, client, keyA, wuID, volA, 3, "A3"); err != nil {
		t.Fatalf("A save 3: %v", err)
	}
	if err := saveCPSequence(ctx, client, keyB, wuID, volB, 1, "B1"); err != nil {
		t.Fatalf("B save 1 beside A's 3: %v", err)
	}
	wantStaleSequence(t, saveCPSequence(ctx, client, keyB, wuID, volB, 1, "B1 again"), 1)
	wantStaleSequence(t, saveCPSequence(ctx, client, keyA, wuID, volA, 2, "A2"), 3)

	wantStoredCheckpoint(t, ctx, client, keyA, wuID, 3, "A3")
	wantStoredCheckpoint(t, ctx, client, keyB, wuID, 1, "B1")
}

// Two saves of one copy can both pass the RPC's sequence check before either
// commits. The one that commits second must neither replace a newer
// checkpoint nor surface as an internal error: it gets the same answer as any
// stale sequence.
func TestSaveCheckpoint_OverlappingSaveReportsStoredSequence(t *testing.T) {
	pool, client, cleanup := setupCheckpointServerWithRepo(t, func(r checkpoint.Repository) checkpoint.Repository {
		return staleCheckRepo{r}
	})
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	userID := createCPTestUser(t, pool)
	leafID := createCPTestProject(t, pool, &userID, true)
	key, volID := registerCPVolunteer(t, ctx, client)
	wuID := createCPAssignedWorkUnit(t, pool, leafID, volID)
	save := func(seq int32, data string) error { return saveCPSequence(ctx, client, key, wuID, volID, seq, data) }

	if err := save(2, "newer"); err != nil {
		t.Fatalf("save 2: %v", err)
	}
	wantStaleSequence(t, save(1, "older"), 2)
	wantStaleSequence(t, save(2, "duplicate"), 2)
	if rows, latest := storedCPSequence(t, ctx, pool, wuID, volID); rows != 1 || latest != 2 {
		t.Errorf("volunteer has %d checkpoint rows, latest %d; want 1 row at 2", rows, latest)
	}
	wantStoredCheckpoint(t, ctx, client, key, wuID, 2, "newer")

	if err := save(3, "newest"); err != nil {
		t.Fatalf("save 3: %v", err)
	}
	wantStoredCheckpoint(t, ctx, client, key, wuID, 3, "newest")
}

// Many saves of one copy at once: the stored sequence only ever rises, the
// highest one wins with its own content, and every refusal reports a stored
// sequence at or above the refused one.
func TestSaveCheckpoint_ConcurrentSavesNeverGoBackwards(t *testing.T) {
	pool, client, cleanup := setupCheckpointServer(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	userID := createCPTestUser(t, pool)
	leafID := createCPTestProject(t, pool, &userID, true)
	key, volID := registerCPVolunteer(t, ctx, client)
	wuID := createCPAssignedWorkUnit(t, pool, leafID, volID)

	const n = 12
	errs := make([]error, n+1)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for seq := 1; seq <= n; seq++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[seq] = saveCPSequence(ctx, client, key, wuID, volID, int32(seq), fmt.Sprintf("progress%d", seq))
		}()
	}

	done := make(chan struct{})
	watched := make(chan []int)
	var watchErr error
	go func() {
		var seen []int
		for {
			var latest int
			if watchErr = pool.QueryRow(ctx, `
				SELECT COALESCE(MAX(checkpoint_sequence), 0) FROM file_uploads
				WHERE work_unit_id = $1 AND volunteer_id = $2 AND file_type = 'CHECKPOINT'`,
				wuID, volID).Scan(&latest); watchErr != nil {
				watched <- seen
				return
			}
			if len(seen) == 0 || seen[len(seen)-1] != latest {
				seen = append(seen, latest)
			}
			select {
			case <-done:
				watched <- seen
				return
			default:
			}
		}
	}()
	close(start)
	wg.Wait()
	close(done)
	seen := <-watched
	if watchErr != nil {
		t.Fatalf("watch stored sequence: %v", watchErr)
	}

	for i := 1; i < len(seen); i++ {
		if seen[i] < seen[i-1] {
			t.Errorf("stored sequence went back from %d to %d (observed %v)", seen[i-1], seen[i], seen)
		}
	}
	for seq := 1; seq <= n; seq++ {
		if errs[seq] == nil {
			continue
		}
		if latest, ok := lettucev1.LatestCheckpointSequence(errs[seq]); !ok || latest < int32(seq) {
			t.Errorf("save %d: %v; want success or a refusal reporting a stored sequence of at least %d", seq, errs[seq], seq)
		}
	}
	if errs[n] != nil {
		t.Errorf("save %d, the highest, failed: %v", n, errs[n])
	}
	if rows, latest := storedCPSequence(t, ctx, pool, wuID, volID); rows != 1 || latest != n {
		t.Errorf("volunteer has %d checkpoint rows, latest %d; want 1 row at %d", rows, latest, n)
	}
	wantStoredCheckpoint(t, ctx, client, key, wuID, n, fmt.Sprintf("progress%d", n))
	t.Logf("stored sequences observed: %v", seen)
}
