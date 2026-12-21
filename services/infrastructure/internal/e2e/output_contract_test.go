//go:build integration

package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const measurementSchema = `{"type":"object","required":["value"],"properties":{"value":{"type":"integer"}}}`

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
