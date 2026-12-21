//go:build integration

package e2e_test

import (
	"strings"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The client that opens a saved assignment can be older than the one
// that fetched it. A release that predates shared files sends only IDs.
func TestStartWorkRequiresPinnedSharedFiles(t *testing.T) {
	for _, mode := range []string{"direct", "cached"} {
		for _, pin := range []string{"snapshot", "version"} {
			t.Run(mode+"/"+pin, func(t *testing.T) {
				t.Chdir(t.TempDir())
				setup := setupHeadsLeafsServer
				if mode == "cached" {
					setup = setupHeadsLeafsServerWithCache
				}
				env, cleanup := setup(t)
				defer cleanup()
				ctx := t.Context()
				opts := hlDefaultLeafOpts("Pinned files")
				// A valid assignment can contain a URL larger than the
				// per-method request limit for StartWork.
				opts.ExecConfig.SharedArtifacts = []leaf.SharedArtifact{
					{Name: "mesh", URL: "https://example.org/mesh#" + strings.Repeat("x", 1<<20), SHA256: wasmTestChecksum, SizeBytes: 4096},
					{Name: "index", URL: "https://example.org/index", SHA256: strings.Repeat("b", 64), SizeBytes: 128},
				}
				lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "pin-owner"), opts)
				repo := leaf.NewPgxRepository(env.pool)
				publish := func(label string, config leaf.ExecutionConfig) {
					t.Helper()
					v := &leaf.ArtifactVersion{LeafID: lf.ID, VersionLabel: label, RuntimeType: config.Runtime, ExecutionConfig: config}
					if err := repo.PublishVersion(ctx, v); err != nil {
						t.Fatal(err)
					}
					if err := repo.SetCurrentVersion(ctx, lf.ID, v.ID); err != nil {
						t.Fatal(err)
					}
				}
				if pin == "version" {
					publish("files", lf.ExecutionConfig)
				}
				generateLeafWUs(t, env, lf.ID, 1)
				pub := genVolunteerKey(t)
				vol := registerHLVolunteer(t, env, ctx, pub, "holder")
				req := &lettucev1.RequestWorkUnitRequest{
					VolunteerId: vol, PublicKey: pub, LeafIds: []string{lf.ID.String()}, SupportsSharedArtifacts: true,
				}
				var unit *lettucev1.WorkUnitAssignment
				until := time.Now().Add(6 * time.Second)
				for unit == nil && time.Now().Before(until) {
					resp, err := env.grpc.RequestWorkUnit(signFor(t, ctx, pub), req)
					if err != nil {
						t.Fatal(err)
					}
					if len(resp.Assignments) > 0 {
						unit = resp.Assignments[0]
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
				if len(unit.GetExecutionSpec().GetSharedArtifacts()) != 2 {
					t.Fatalf("expected a reservation with two files, got %v", unit)
				}
				old := &lettucev1.StartWorkRequest{WorkUnitId: unit.WorkUnitId, VolunteerId: vol}
				reject := func(req *lettucev1.StartWorkRequest) {
					t.Helper()
					sw, err := env.grpc.StartWork(signFor(t, ctx, pub), req)
					if sw.GetOk() || status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "lettuce-volunteer update") {
						t.Errorf("start without pinned files: ok=%v err=%v, want refusal with update hint", sw.GetOk(), err)
					}
				}
				reject(old)
				// Even a subsequent publication without files cannot change this unit.
				publish("plain", defaultExecConfig())
				reject(old)
				files := unit.GetExecutionSpec().GetSharedArtifacts()
				start := &lettucev1.StartWorkRequest{WorkUnitId: unit.WorkUnitId, VolunteerId: vol}
				start.SharedArtifactsSha256 = lettucev1.SharedArtifactsDigest(files[:1])
				reject(start)
				start.SharedArtifactsSha256 = lettucev1.SharedArtifactsDigest([]*lettucev1.SharedArtifact{files[0], files[0]})
				reject(start)
				start.SharedArtifactsSha256 = lettucev1.SharedArtifactsDigest([]*lettucev1.SharedArtifact{files[1], files[0]})
				reject(start)
				for _, change := range []func(*lettucev1.SharedArtifact){
					func(f *lettucev1.SharedArtifact) { f.Name = "other" },
					func(f *lettucev1.SharedArtifact) { f.Url += "/other" },
					func(f *lettucev1.SharedArtifact) { f.Sha256 = strings.Repeat("c", 64) },
					func(f *lettucev1.SharedArtifact) { f.SizeBytes++ },
				} {
					changed := proto.Clone(files[1]).(*lettucev1.SharedArtifact)
					change(changed)
					start.SharedArtifactsSha256 = lettucev1.SharedArtifactsDigest([]*lettucev1.SharedArtifact{files[0], changed})
					reject(start)
				}
				start.SharedArtifactsSha256 = lettucev1.SharedArtifactsDigest(files)
				clock := func() *time.Time {
					t.Helper()
					var started *time.Time
					if err := env.pool.QueryRow(ctx, `SELECT started_at FROM work_unit_assignment_history
						WHERE work_unit_id=$1 AND volunteer_id=$2 AND outcome IS NULL`, unit.WorkUnitId, vol).Scan(&started); err != nil {
						t.Fatal(err)
					}
					return started
				}
				if clock() != nil {
					t.Error("refusal started the deadline clock")
				}
				accept := func() {
					t.Helper()
					sw, err := env.grpc.StartWork(signFor(t, ctx, pub), start)
					if err != nil || !sw.GetOk() {
						t.Fatalf("start with original files: %v, %v", sw, err)
					}
				}
				accept()
				first := clock()
				reject(old)
				accept()
				if again := clock(); first == nil || again == nil || !again.Equal(*first) {
					t.Errorf("resume changed first start time from %v to %v", first, again)
				}
			})
		}
	}
}

func TestSharedArtifactDispatch(t *testing.T) {
	for _, mode := range []string{"direct", "cached"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setup := setupHeadsLeafsServer
			if mode == "cached" {
				setup = setupHeadsLeafsServerWithCache
			}
			env, cleanup := setup(t)
			defer cleanup()
			ctx := t.Context()
			owner := createTestUser(t, env.pool, ctx, "artifact-owner")
			opts := hlDefaultLeafOpts("Files required")
			opts.ExecConfig.SharedArtifacts = []leaf.SharedArtifact{
				{Name: "mesh", URL: "https://example.org/mesh", SHA256: wasmTestChecksum, SizeBytes: 4096},
				{Name: "index", URL: "https://example.org/index", SHA256: strings.Repeat("b", 64), SizeBytes: 128},
			}
			files := createHLLeaf(t, env, ctx, owner, opts)

			key := genVolunteerKey(t)
			hw := &lettucev1.HardwareCapabilities{
				Os: "linux", CpuArch: "amd64", CpuCores: 8, MaxCpuCores: 4,
				MemoryTotalMb: 32768, MaxMemoryMb: 16384, DiskAvailableMb: 102400, MaxDiskMb: 51200,
			}
			register := func(version string) *lettucev1.RequestWorkUnitRequest {
				t.Helper()
				reg, err := env.grpc.RegisterVolunteer(signFor(t, ctx, key), &lettucev1.RegisterVolunteerRequest{
					PublicKey: key, DisplayName: "tester", ClientVersion: version,
					Hardware: hw, AvailableRuntimes: []string{"NATIVE"}, SchedulingMode: "ALWAYS",
				})
				if err != nil {
					t.Fatal(err)
				}
				return &lettucev1.RequestWorkUnitRequest{VolunteerId: reg.VolunteerId, PublicKey: key,
					HostId: reg.HostId, CurrentAvailable: hw, LeafIds: []string{files.ID.String()}}
			}
			// The ready pool can be cold. An empty first response proves nothing.
			poll := func(req *lettucev1.RequestWorkUnitRequest) (*lettucev1.RequestWorkUnitResponse, error) {
				t.Helper()
				until := time.Now().Add(6 * time.Second)
				for {
					resp, err := env.grpc.RequestWorkUnit(signFor(t, ctx, key), req)
					if err != nil || len(resp.GetAssignments()) != 0 || mode == "direct" || time.Now().After(until) {
						return resp, err
					}
					time.Sleep(120 * time.Millisecond)
				}
			}
			old := register("0.14.1")
			other := register("99.0.0")
			if old.HostId == "" || other.HostId == "" || old.HostId == other.HostId || old.VolunteerId != other.VolunteerId {
				t.Fatal("expected two distinct machines on one account")
			}
			// Support on an earlier request must not transfer to a sibling
			// machine, or even to a later request on the same host.
			other.SupportsSharedArtifacts = true
			if _, err := env.grpc.RequestWorkUnit(signFor(t, ctx, key), other); err != nil {
				t.Fatal(err)
			}
			other.SupportsSharedArtifacts = false
			generateLeafWUs(t, env, files.ID, 1)
			for _, req := range []*lettucev1.RequestWorkUnitRequest{old, other} {
				resp, err := poll(req)
				if len(resp.GetAssignments()) != 0 || status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "outdated") ||
					!strings.Contains(err.Error(), "lettuce-volunteer update") || !strings.Contains(err.Error(), "shared files") {
					t.Errorf("without support: got %d assignments, error %v, want only an update hint", len(resp.GetAssignments()), err)
				}
			}
			var copies, pins int
			if err := env.pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM work_unit_assignment_history),
				(SELECT count(*) FROM work_units WHERE pinned_execution_config IS NOT NULL OR pinned_artifact_version_id IS NOT NULL)`).Scan(&copies, &pins); err != nil {
				t.Fatal(err)
			}
			if copies != 0 || pins != 0 {
				t.Fatalf("unsupported client left %d copies and %d program pins", copies, pins)
			}

			plain := createHLLeaf(t, env, ctx, owner, hlDefaultLeafOpts("Ordinary work"))
			generateLeafWUs(t, env, plain.ID, 1)
			// Released clients poll one leaf at a time. An update error on the
			// first one would keep them from trying the other leaf this round.
			resp, err := env.grpc.RequestWorkUnit(signFor(t, ctx, key), old)
			if err != nil || len(resp.GetAssignments()) != 0 {
				t.Fatalf("file leaf while ordinary work is available: %v, %v", resp, err)
			}
			old.LeafIds = append(old.LeafIds, plain.ID.String())
			old.MaxAssignments = 3
			resp, err = poll(old)
			if err != nil || len(resp.GetAssignments()) != 1 || resp.Assignments[0].LeafId != plain.ID.String() {
				t.Fatalf("mixed request: %v, %v, want only the ordinary job", resp, err)
			}
			started, err := env.grpc.StartWork(signFor(t, ctx, key), &lettucev1.StartWorkRequest{
				WorkUnitId: resp.Assignments[0].WorkUnitId, VolunteerId: old.VolunteerId,
			})
			if err != nil || !started.GetOk() {
				t.Fatalf("ordinary job with old client: %v, %v", started, err)
			}

			old.SupportsSharedArtifacts = true
			old.LeafIds = []string{files.ID.String()}
			old.HeldWorkUnitIds = []string{resp.Assignments[0].WorkUnitId}
			resp, err = poll(old)
			if err != nil || len(resp.GetAssignments()) != 1 {
				t.Fatalf("updated client: %v, %v", resp, err)
			}
			got := resp.Assignments[0].ExecutionSpec.SharedArtifacts
			if len(got) != len(opts.ExecConfig.SharedArtifacts) {
				t.Fatalf("updated client received %d files", len(got))
			}
			for i, want := range opts.ExecConfig.SharedArtifacts {
				file := got[i]
				if file.Name != want.Name || file.Url != want.URL || file.Sha256 != want.SHA256 || file.SizeBytes != want.SizeBytes {
					t.Errorf("file %d: got %v, want %+v", i, file, want)
				}
			}
		})
	}
}
