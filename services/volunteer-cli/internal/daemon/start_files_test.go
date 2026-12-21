package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
	"google.golang.org/protobuf/proto"
)

func TestSavedTaskStartsWithItsSharedFiles(t *testing.T) {
	for _, state := range []string{"active", "buffered"} {
		t.Run(state, func(t *testing.T) {
			files := []*lettucev1.SharedArtifact{
				{Name: "mesh", Url: "https://example.org/mesh#" + strings.Repeat("x", 1<<20), Sha256: strings.Repeat("a", 64), SizeBytes: 4096},
				{Name: "index", Url: "https://example.org/index", Sha256: strings.Repeat("b", 64), SizeBytes: 128},
			}
			wu := runtime.WorkUnitFromProto(&lettucev1.WorkUnitAssignment{
				WorkUnitId: "7b8c9dae-1f20-4132-8455-66778899aabb", LeafId: "leaf",
				ExecutionSpec: &lettucev1.ExecutionSpec{SharedArtifacts: files},
			})
			mc := &mockClient{startWorkFn: func(_ context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				want := &lettucev1.StartWorkRequest{
					WorkUnitId: wu.ID, VolunteerId: "test-volunteer-id",
					SharedArtifactsSha256: lettucev1.SharedArtifactsDigest(files),
				}
				if size := proto.Size(req); size > 256 {
					t.Errorf("StartWork carried %d bytes for two IDs and a file digest", size)
					return &lettucev1.StartWorkResponse{Ok: false}, nil
				}
				if !proto.Equal(req, want) {
					t.Errorf("StartWork for saved task = %v, want %v", req, want)
					return &lettucev1.StartWorkResponse{Ok: false}, nil
				}
				return &lettucev1.StartWorkResponse{Ok: true}, nil
			}}
			rt := &mockRuntime{canHandle: true}
			d := newTestDaemon(mc, rt)
			d.cfg.DataDir = t.TempDir()
			d.slotManager = NewSlotManager(1, d.logger)
			d.prefetchQueue = NewPreFetchQueue(1, d.logger)
			d.runtimeRegistry = NewRuntimeRegistry()
			d.runtimeRegistry.Register(rt)
			srv := d.multiClient.Servers()[0]
			task := PersistedTask{
				WorkUnitID: wu.ID, LeafID: wu.LeafID, ExecutionSpec: wu.ExecutionSpec,
				ServerGRPCAddress: srv.Config.GRPCAddress, VolunteerID: srv.VolunteerID,
				RuntimeName: rt.Name(), WorkDir: t.TempDir(), DeadlineSeconds: 3600,
				FetchedAt: time.Now(), ReservedUntilUnix: time.Now().Add(time.Hour).Unix(),
			}
			if state == "active" {
				task.StartedAt = time.Now()
				if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{task}); err != nil {
					t.Fatal(err)
				}
				d.resumePersistedTasks(t.Context())
			} else {
				if err := SaveBufferState(d.cfg.DataDir, []PersistedTask{task}); err != nil {
					t.Fatal(err)
				}
				d.resumePrefetchBuffer(t.Context())
				d.fillSlots(t.Context())
			}
			select {
			case res := <-d.slotManager.results:
				if res.Err != nil || mc.getStartWorkCalls() != 1 || rt.getExecuteCalls() != 1 {
					t.Fatalf("start calls=%d executions=%d err=%v", mc.getStartWorkCalls(), rt.getExecuteCalls(), res.Err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("saved task did not finish")
			}
		})
	}
}
