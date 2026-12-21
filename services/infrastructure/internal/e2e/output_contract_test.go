//go:build integration

package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const measurementSchema = `{"type":"object","required":["value"],"properties":{"value":{"type":"integer"}}}`

func TestStaleSamplingCannotReduceThreeCopyQuorum(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx := t.Context()
	o := hlDefaultLeafOpts("Three independent readings")
	o.ValConfig.RedundancyFactor = 3
	lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "three"), o)
	generateLeafWUs(t, env, lf.ID, 1)
	var id types.ID
	if err := env.pool.QueryRow(ctx, "SELECT id FROM work_units WHERE leaf_id=$1", lf.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	pins, err := leaf.NewPgxRepository(env.pool).PreviewWorkUnitPins(ctx, []types.ID{id})
	if err != nil {
		t.Fatal(err)
	}
	pin := pins[id]
	pub := genVolunteerKey(t)
	v, err := types.ParseID(registerHLVolunteer(t, env, ctx, pub, "cached"))
	if err != nil {
		t.Fatal(err)
	}
	// A stale head still samples first copies under the old single-copy policy.
	repo := workunit.NewPgxWorkUnitRepository(env.pool)
	landed, err := repo.FlushReservations(ctx, []workunit.FlushReservation{{
		WorkUnitID: id, VolunteerID: v, SpotCheck: true, Program: &pin,
		DeadlineSeconds: 60, ReservedUntil: time.Now().Add(time.Minute),
	}}, types.NilID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkSpotCheck(ctx, id); err == nil {
		t.Error("direct spot check succeeded on a three-copy unit")
	}
	wu, err := repo.GetByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(landed) != 0 || wu.SpotCheck {
		t.Fatalf("stale sample: landed=%d, stored spot_check=%t", len(landed), wu.SpotCheck)
	}
	for _, name := range []string{"first", "second", "third"} {
		key := genVolunteerKey(t)
		vol := registerHLVolunteer(t, env, ctx, key, name)
		w := requestWUFromLeafs(t, env, ctx, vol, key, []string{lf.ID.String()})
		submitWUResult(t, env, ctx, vol, key, w.WorkUnitId, []byte(`{"value":1}`))
	}
	var state string
	var credits int
	if err := env.pool.QueryRow(ctx, `SELECT state,
		(SELECT count(*) FROM credit_ledger WHERE work_unit_id=wu.id)
		FROM work_units wu WHERE id=$1`, id).Scan(&state, &credits); err != nil {
		t.Fatal(err)
	}
	if state != "VALIDATED" || credits != 3 {
		t.Fatalf("three submissions: state %s, credits %d", state, credits)
	}
}

func TestOutputContractWireLimit(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx := t.Context()
	o := hlDefaultLeafOpts("Bounded measurement")
	o.ValConfig.ComparisonMode = leaf.ComparisonNone
	o.ValConfig.OutputSchema = json.RawMessage(measurementSchema)
	o.DataConfig.MaxOutputSizeBytes = 11
	lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "bounded"), o)
	generateLeafWUs(t, env, lf.ID, 1)
	pub := genVolunteerKey(t)
	v := registerHLVolunteer(t, env, ctx, pub, "Instrument")
	w := requestWUFromLeafs(t, env, ctx, v, pub, []string{lf.ID.String()})
	ensureRunStart(t, env.pool, env.grpc, ctx, v, pub, w.WorkUnitId)
	for _, raw := range []string{`{"value":10}`, `{"value":0}` + " ", `{}`} {
		_, err := env.grpc.SubmitResult(signFor(t, ctx, pub), &lettucev1.SubmitResultRequest{
			WorkUnitId: w.WorkUnitId, VolunteerId: v, PublicKey: pub, OutputData: []byte(raw),
			OutputChecksumSha256: sha256Hex([]byte(raw)), Metadata: &lettucev1.ExecutionMetadata{WallClockSeconds: 1},
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("submission %q: %v, want InvalidArgument", raw, err)
		}
	}
	submitWUResult(t, env, ctx, v, pub, w.WorkUnitId, []byte(`{"value":1}`))
	var state, outcome string
	var n, credits int
	err := env.pool.QueryRow(ctx, `SELECT w.state,r.validation_status,octet_length(r.output_data::text),
		(SELECT count(*) FROM credit_ledger WHERE work_unit_id=w.id)
		FROM work_units w JOIN results r ON w.id=r.work_unit_id WHERE w.id=$1`, w.WorkUnitId).Scan(&state, &outcome, &n, &credits)
	if err != nil {
		t.Fatal(err)
	}
	if state != "VALIDATED" || outcome != "AGREED" || n != 12 || credits != 1 {
		t.Fatalf("11 submitted bytes, %d stored, state %s result %s credit rows %d", n, state, outcome, credits)
	}
}

func TestOutputContractSwitch(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx := t.Context()
	o := hlDefaultLeafOpts("Editable contract")
	o.ValConfig.ComparisonMode = leaf.ComparisonNone
	o.ValConfig.OutputSchema = json.RawMessage(measurementSchema)
	lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "editable"), o)
	path := env.httpURL + "/api/v1/leafs/" + lf.ID.String()
	resp := httpReq(t, "POST", path+"/pause", nil)
	requireStatus(t, resp, http.StatusOK, "pause")
	resp.Body.Close()
	for _, tc := range []struct {
		config       map[string]any
		code         int
		expectSchema bool
	}{
		{map[string]any{"output_schema": map[string]any{"type": "integer", "multipleOf": 2}}, 400, true},
		{map[string]any{"comparison_mode": "EXACT"}, 200, true},
		{map[string]any{"comparison_mode": "EXACT", "output_schema": nil, "max_output_bytes": 0}, 200, false},
	} {
		resp = httpReq(t, "PUT", path, map[string]any{"validation_config": tc.config})
		requireStatus(t, resp, tc.code, "schema update")
		resp.Body.Close()
		saved, err := leaf.NewPgxRepository(env.pool).GetByID(ctx, lf.ID)
		if err != nil {
			t.Fatal(err)
		}
		vc := saved.ValidationConfig
		if (len(vc.OutputSchema) > 0) != tc.expectSchema || (tc.code == 200 && vc.ComparisonMode != leaf.ComparisonExact) {
			t.Fatalf("unexpected persisted validation config %+v", vc)
		}
	}
}

func TestOutputContractAndAgreement(t *testing.T) {
	for _, mode := range []string{leaf.ComparisonExact, leaf.ComparisonNumericTolerance, leaf.ComparisonNone} {
		t.Run(mode, func(t *testing.T) {
			env, cleanup := setupHeadsLeafsServer(t)
			defer cleanup()
			ctx := t.Context()
			o := hlDefaultLeafOpts("Instrument readings " + mode)
			o.ValConfig.ComparisonMode = mode
			o.ValConfig.OutputSchema = json.RawMessage(measurementSchema)
			if mode != leaf.ComparisonNone {
				o.ValConfig.RedundancyFactor = 2
			}
			if mode == leaf.ComparisonNumericTolerance {
				tol := 2.0
				o.ValConfig.NumericTolerance = &tol
				o.ValConfig.CompareAllFields = true
			}
			lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "instrument"), o)
			generateLeafWUs(t, env, lf.ID, 1)
			for i, name := range []string{"first", "second"} {
				pub := genVolunteerKey(t)
				v := registerHLVolunteer(t, env, ctx, pub, name)
				if i == 0 && mode == leaf.ComparisonNone {
					if _, err := env.pool.Exec(ctx, "UPDATE volunteers SET standing='PROBATION' WHERE id=$1", v); err != nil {
						t.Fatal(err)
					}
				}
				w := requestWUFromLeafs(t, env, ctx, v, pub, []string{lf.ID.String()})
				raw := []byte(`{"value":1}`)
				if i > 0 && mode != leaf.ComparisonExact {
					raw = []byte(`{"value":2}`)
				}
				submitWUResult(t, env, ctx, v, pub, w.WorkUnitId, raw)
				var state string
				var paid, superseded, rejected int
				err := env.pool.QueryRow(ctx, `SELECT w.state,(SELECT count(*) FROM credit_ledger WHERE work_unit_id=w.id),
					count(*) FILTER(WHERE validation_status='SUPERSEDED'),count(*) FILTER (WHERE validation_status='DISAGREED')
					FROM work_units w JOIN results r ON w.id=r.work_unit_id WHERE w.id=$1 GROUP BY w.id`, w.WorkUnitId).Scan(&state, &paid, &superseded, &rejected)
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					if state != "QUEUED" || paid != 0 {
						t.Fatalf("first copy: state %s, paid %d", state, paid)
					}
					continue
				}
				want := o.ValConfig.RedundancyFactor
				if state != "VALIDATED" || paid != want || rejected != 0 || superseded != 2-want {
					t.Fatalf("state %s credits %d superseded %d rejected %d", state, paid, superseded, rejected)
				}
			}
		})
	}
}

func TestOutputContractDuringSpotCheck(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx := t.Context()
	o := hlDefaultLeafOpts("Checked sample")
	o.ValConfig.SpotCheckEnabled = true
	o.ValConfig.SpotCheckPercentage = 20
	o.ValConfig.OutputSchema = json.RawMessage(measurementSchema)
	lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "contract"), o)
	generateLeafWUs(t, env, lf.ID, 1)
	// Force the same spot_check flag normally stamped by random sampling.
	if _, err := env.pool.Exec(ctx, "UPDATE work_units SET spot_check=true WHERE leaf_id=$1", lf.ID); err != nil {
		t.Fatal(err)
	}
	p, q := genVolunteerKey(t), genVolunteerKey(t)
	a := registerHLVolunteer(t, env, ctx, p, "first")
	b := registerHLVolunteer(t, env, ctx, q, "second")
	w := requestWUFromLeafs(t, env, ctx, a, p, []string{lf.ID.String()})
	ensureRunStart(t, env.pool, env.grpc, ctx, a, p, w.WorkUnitId)
	u := requestWUFromLeafs(t, env, ctx, b, q, []string{lf.ID.String()})
	ensureRunStart(t, env.pool, env.grpc, ctx, b, q, u.WorkUnitId)
	submitWUResult(t, env, ctx, a, p, w.WorkUnitId, []byte(`{"value":1}`))
	path := env.httpURL + "/api/v1/leafs/" + lf.ID.String()
	change := map[string]any{"validation_config": map[string]any{"comparison_mode": "NONE", "spot_check_enabled": false}}
	res := httpReq(t, "PUT", path, change)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Errorf("changed comparison between returns: HTTP %d, want 409", res.StatusCode)
	}
	submitWUResult(t, env, ctx, b, q, u.WorkUnitId, []byte(`{"value":1}`))
	var state string
	var pending, credits int
	err := env.pool.QueryRow(ctx, `SELECT state,
		(SELECT count(*) FROM results WHERE work_unit_id=w.id AND validation_status='PENDING'),
		(SELECT count(*) FROM credit_ledger WHERE work_unit_id=w.id)
		FROM work_units w WHERE id=$1`, w.WorkUnitId).Scan(&state, &pending, &credits)
	if err != nil {
		t.Fatal(err)
	}
	if state != "VALIDATED" || pending != 0 || credits != 2 {
		t.Fatalf("matching returns: state %s, pending %d, credits %d", state, pending, credits)
	}
	// The same update is safe once the outstanding check has finished.
	res = httpReq(t, "PUT", path, change)
	defer res.Body.Close()
	requireStatus(t, res, http.StatusOK, "change after validation")
}

func TestOutputContractDecimalRoundTrip(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx := t.Context()
	o := hlDefaultLeafOpts("Measurement")
	const raw = `{"value":1e-520}`
	o.DataConfig.MaxOutputSizeBytes = int64(len(raw))
	o.ValConfig.ComparisonMode = leaf.ComparisonNone
	o.ValConfig.OutputSchema = json.RawMessage(`{"type":"object","required":["value"],"properties":{"value":{"type":"number"}}}`)
	lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "sci"), o)
	generateLeafWUs(t, env, lf.ID, 1)
	p := genVolunteerKey(t)
	v := registerHLVolunteer(t, env, ctx, p, "measurement")
	w := requestWUFromLeafs(t, env, ctx, v, p, []string{lf.ID.String()})
	submitWUResult(t, env, ctx, v, p, w.WorkUnitId, []byte(raw))
	var state, verdict string
	var n, credits int
	err := env.pool.QueryRow(ctx, `SELECT w.state,r.validation_status,length(r.output_data->>'value'),
		(SELECT count(*) FROM credit_ledger WHERE work_unit_id=w.id)
		FROM work_units w JOIN results r ON w.id=r.work_unit_id WHERE w.id=$1`, w.WorkUnitId).Scan(&state, &verdict, &n, &credits)
	if err != nil {
		t.Fatal(err)
	}
	if state != "VALIDATED" || verdict != "AGREED" || n != 522 || credits != 1 {
		t.Fatalf("stored length %d: state %s, verdict %s, credits %d", n, state, verdict, credits)
	}
}

func TestOutputContractPausedWithQueuedWork(t *testing.T) {
	env, cleanup := setupHeadsLeafsServer(t)
	defer cleanup()
	ctx := t.Context()
	o := hlDefaultLeafOpts("Paused measurement")
	o.ValConfig.OutputSchema = json.RawMessage(measurementSchema)
	lf := createHLLeaf(t, env, ctx, createTestUser(t, env.pool, ctx, "paused"), o)
	generateLeafWUs(t, env, lf.ID, 1)
	path := env.httpURL + "/api/v1/leafs/" + lf.ID.String()
	res := httpReq(t, "POST", path+"/pause", nil)
	requireStatus(t, res, http.StatusOK, "pause")
	res.Body.Close()
	for _, tc := range []struct {
		body map[string]any
		code int
	}{
		{map[string]any{"validation_config": map[string]any{"output_schema": nil}}, http.StatusConflict},
		{map[string]any{"validation_config": map[string]any{"redundancy_factor": 2}}, http.StatusConflict},
		{map[string]any{"data_config": map[string]any{"max_output_size_bytes": 1}}, http.StatusConflict},
		{map[string]any{"description": "A more detailed description of the measurement."}, http.StatusOK},
		{map[string]any{"validation_config": map[string]any{"output_schema": json.RawMessage(measurementSchema)}}, http.StatusOK},
	} {
		res = httpReq(t, "PUT", path, tc.body)
		res.Body.Close()
		if res.StatusCode != tc.code {
			t.Errorf("update %v: HTTP %d, want %d", tc.body, res.StatusCode, tc.code)
		}
	}
}
