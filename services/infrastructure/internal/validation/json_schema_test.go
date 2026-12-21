package validation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/result"
	"github.com/lettuce-compute/infrastructure/internal/transition"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

func sampleWeatherSchema() json.RawMessage {
	return json.RawMessage(`{
		"$defs": {
			"reading": {
				"type": "object",
				"required": ["station_id", "temp_c", "quality_flag"],
				"properties": {
					"station_id": {"type": "string", "pattern": "^WX-[0-9]{4}$", "minLength": 7, "maxLength": 7},
					"temp_c": {"type": "number", "minimum": -90.0, "maximum": 65.0},
					"quality_flag": {"enum": ["GOOD", "SUSPECT", "CALIBRATED"]},
					"notes": {"type": ["string", "null"], "maxLength": 64}
				},
				"additionalProperties": false
			}
		},
		"type": "object",
		"required": ["schema_version", "batch_id", "sample_count", "tags", "readings", "summary"],
		"properties": {
			"schema_version": {"const": 2},
			"batch_id": {"type": "string", "minLength": 3, "maxLength": 32},
			"sample_count": {"type": "integer", "minimum": 1, "maximum": 1000},
			"tags": {
				"type": "array",
				"minItems": 1,
				"maxItems": 4,
				"uniqueItems": true,
				"items": {"type": "string", "minLength": 2}
			},
			"readings": {
				"type": "array",
				"minItems": 1,
				"items": {"$ref": "#/$defs/reading"}
			},
			"summary": {
				"allOf": [
					{"type": "object", "required": ["mode"]},
					{
						"oneOf": [
							{
								"type": "object",
								"properties": {
									"mode": {"const": "nominal"},
									"mean_temp_c": {"type": "number"}
								},
								"required": ["mode", "mean_temp_c"]
							},
							{
								"type": "object",
								"properties": {
									"mode": {"const": "degraded"},
									"reason": {"type": "string", "minLength": 3}
								},
								"required": ["mode", "reason"]
							}
						]
					}
				]
			},
			"alert": {
				"anyOf": [
					{"type": "null"},
					{"type": "string", "minLength": 4}
				]
			}
		},
		"additionalProperties": false
	}`)
}

func TestValidateJSONSchemaOutput_ComprehensiveDraftKeywords(t *testing.T) {
	vc := leaf.ValidationConfig{
		ComparisonMode: leaf.ComparisonNone,
		TargetCopies:   1,
		OutputSchema:   sampleWeatherSchema(),
	}

	validDoc := []byte(`{
		"schema_version": 2,
		"batch_id": "arctic-grid-07",
		"sample_count": 2,
		"tags": ["polar", "surface"],
		"readings": [
			{"station_id": "WX-0104", "temp_c": -18.5, "quality_flag": "GOOD", "notes": null},
			{"station_id": "WX-0209", "temp_c": -14.2, "quality_flag": "CALIBRATED", "notes": "windshield active"}
		],
		"summary": {"mode": "nominal", "mean_temp_c": -16.35},
		"alert": null
	}`)
	if err := leaf.ValidateJSONSchemaOutput(vc, validDoc); err != nil {
		t.Fatalf("expected valid weather document to pass NONE validation, got %v", err)
	}

	cases := []struct {
		name    string
		payload []byte
		errSub  string
	}{
		{
			name:    "empty bytes",
			payload: nil,
			errSub:  "non-empty",
		},
		{
			name:    "invalid utf8",
			payload: append(append([]byte(`{"batch_id":"`), 0xff, 0xfe), []byte(`"}`)...),
			errSub:  "UTF-8",
		},
		{
			name:    "trailing json token",
			payload: append(append([]byte(nil), validDoc...), []byte(`{"extra":true}`)...),
			errSub:  "trailing",
		},
		{
			name: "const mismatch",
			payload: []byte(`{
				"schema_version": 1,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0}
			}`),
			errSub: "const",
		},
		{
			name: "integer rejects fractional float",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1.5,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0}
			}`),
			errSub: "type",
		},
		{
			name: "uniqueItems violation",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar", "polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0}
			}`),
			errSub: "uniqueItems",
		},
		{
			name: "pattern violation in nested $ref",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "BAD-ID!", "temp_c": 1.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0}
			}`),
			errSub: "pattern",
		},
		{
			name: "enum violation",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "UNKNOWN"}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0}
			}`),
			errSub: "enum",
		},
		{
			name: "minimum violation",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": -120.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "nominal", "mean_temp_c": -120.0}
			}`),
			errSub: "minimum",
		},
		{
			name: "additionalProperties false violation",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "GOOD", "unexpected": 1}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0}
			}`),
			errSub: "additional property",
		},
		{
			name: "oneOf violation",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "degraded"}
			}`),
			errSub: "oneOf",
		},
		{
			name: "anyOf violation",
			payload: []byte(`{
				"schema_version": 2,
				"batch_id": "arctic-grid-07",
				"sample_count": 1,
				"tags": ["polar"],
				"readings": [{"station_id": "WX-0104", "temp_c": 1.0, "quality_flag": "GOOD"}],
				"summary": {"mode": "nominal", "mean_temp_c": 1.0},
				"alert": "no"
			}`),
			errSub: "anyOf",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := leaf.ValidateJSONSchemaOutput(vc, tc.payload)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errSub)
			}
			if !strings.Contains(err.Error(), tc.errSub) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.errSub)
			}
		})
	}

	// The schema is checked before accepting a result.
	if err := ValidateSubmittedOutput(vc, json.RawMessage(validDoc)); err != nil {
		t.Fatalf("ValidateSubmittedOutput(valid): %v", err)
	}
	if err := ValidateSubmittedOutput(vc, json.RawMessage(`{"schema_version":99}`)); err == nil {
		t.Fatal("ValidateSubmittedOutput(invalid) must fail")
	}
}

func TestOutputSchemaAtSubmissionAcrossModes(t *testing.T) {
	for _, mode := range []string{leaf.ComparisonExact, leaf.ComparisonNumericTolerance, leaf.ComparisonNone} {
		t.Run(mode, func(t *testing.T) {
			cfg := leaf.ValidationConfig{ComparisonMode: mode, OutputSchema: json.RawMessage(`{"type":"object","required":["reading"],"properties":{"reading":{"type":"integer"}}}`)}
			if err := ValidateSubmittedOutput(cfg, json.RawMessage(`{"reading":3}`)); err != nil {
				t.Fatal(err)
			}
			if err := ValidateSubmittedOutput(cfg, json.RawMessage(`{"reading":3.5}`)); err == nil {
				t.Fatal("accepted a fractional reading")
			}
		})
	}
}

func TestEngine_TryValidate_JSONSchema_SingleCopyValidatesAndSkipsAudit(t *testing.T) {
	leafID := types.NewID()
	wuID := types.NewID()
	volID := types.NewID()

	proj := makeLeaf(leafID, 1, 1.0, leaf.ComparisonNone, nil, 2.5)
	proj.ValidationConfig.TargetCopies = 1
	proj.ValidationConfig.MinQuorum = 1
	proj.ValidationConfig.OutputSchema = json.RawMessage(`{
		"type": "object",
		"required": ["protein_id", "docking_score"],
		"properties": {
			"protein_id": {"type": "string", "pattern": "^PROT-[0-9]{4}$"},
			"docking_score": {"type": "number", "maximum": 0.0}
		},
		"additionalProperties": false
	}`)

	payload := json.RawMessage(`{"protein_id":"PROT-0042","docking_score":-9.84}`)
	wu := makeWorkUnit(wuID, leafID, workunit.WorkUnitStateCompleted)
	wu.TargetCopies = 1
	wu.MinQuorum = 1
	r1 := makeResult(wuID, volID, sha256hex(payload), payload)

	resultRepo := newMockResultRepo()
	resultRepo.addResult(r1)
	wuRepo := newMockWorkUnitRepo()
	wuRepo.addWorkUnit(wu)
	leafRepo := newMockLeafRepo()
	leafRepo.addLeaf(proj)
	creditRepo := newMockCreditRepo()
	volRepo := newMockVolunteerRepo()
	volRepo.addVolunteer(makeVolunteer(volID))
	assignRepo := newMockAssignmentRepo()

	enq := &fakeEnqueuer{}
	engine := NewEngine(resultRepo, wuRepo, leafRepo, creditRepo, nil, volRepo, assignRepo, nil, nil, nil, testLogger(), nil, transition.TrustPolicy{}).
		WithResultAudits(enq, true, 1.0, nil)

	vr, err := engine.TryValidate(context.Background(), wuID)
	if err != nil {
		t.Fatalf("TryValidate: %v", err)
	}
	if vr == nil || vr.Outcome != OutcomeValidated {
		t.Fatalf("Outcome = %+v, want VALIDATED", vr)
	}
	if resultRepo.updated[r1.ID] != result.ValidationAgreed {
		t.Errorf("result status = %s, want AGREED", resultRepo.updated[r1.ID])
	}
	if len(creditRepo.entries) != 1 {
		t.Errorf("credit entries = %d, want 1", len(creditRepo.entries))
	}
	if wu.State != workunit.WorkUnitStateValidated {
		t.Errorf("work unit state = %s, want VALIDATED", wu.State)
	}
	if len(enq.enqueued) != 0 {
		t.Errorf("audit enqueued = %d, want 0 for non-deterministic NONE leaf", len(enq.enqueued))
	}
}
