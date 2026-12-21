package leaf

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOutputSchemaRejectsUnimplementedRequirements(t *testing.T) {
	for keyword, raw := range map[string]string{
		"multipleOf":    `{"properties":{"value":{"type":"integer","multipleOf":2}}}`,
		"if":            `{"if":{"required":["value"]},"then":{"required":["evidence"]}}`,
		"minProperties": `{"type":"object","minProperties":1}`,
		"contains":      `{"type":"array","contains":{"const":"ok"}}`,
		"minContains":   `{"$defs":{"sample":{"minContains":2}}}`,
		"not":           `{"anyOf":[{"not":{"type":"null"}}]}`,
	} {
		t.Run(keyword, func(t *testing.T) {
			err := ValidateOutputSchemaConfig(json.RawMessage(raw))
			if err == nil || !strings.Contains(err.Message, "$") || !strings.Contains(err.Message, keyword) {
				t.Fatalf("want a configuration error naming the unsupported keyword and path, got %v", err)
			}
		})
	}
}

func TestSchemaComposesWithComparison(t *testing.T) {
	raw := json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"Example","description":"Measurements","examples":[{"contains":1}],"type":"object","properties":{"contains":{"type":"integer","default":1},"if":{"const":{"not":3}}}}`)
	tol := 0.1
	for _, vc := range []ValidationConfig{
		{ComparisonMode: ComparisonExact, RedundancyFactor: 2},
		{ComparisonMode: ComparisonExact, RedundancyFactor: 1, SpotCheckEnabled: true},
		{ComparisonMode: ComparisonNumericTolerance, NumericTolerance: &tol, CompareAllFields: true, RedundancyFactor: 2},
		{ComparisonMode: "NONE", RedundancyFactor: 1},
	} {
		vc.OutputSchema = raw
		ApplyValidationConfigDefaults(&vc)
		if err := ValidateValidationConfig(&vc); err != nil {
			t.Errorf("%s: %s", vc.ComparisonMode, err)
		}
	}
}

func TestSchemaUpdateAndRetiredOptions(t *testing.T) {
	lf := newUpdateTestLeaf()
	h := &LeafHandler{repo: &mockUpdateRepo{leaf: lf}, logger: slog.Default()}
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"comparison_mode":"JSON_SCHEMA","redundancy_factor":1,"output_schema":{"type":"object"}}`, 400},
		{`{"max_output_bytes":20}`, 400},
		{`{"comparison_mode":"NONE","redundancy_factor":1}`, 400},
		{`{"comparison_mode":"NONE","redundancy_factor":1,"output_schema":{"type":"object"}}`, 200},
		{`{"comparison_mode":"NONE","spot_check_enabled":true}`, 400},
		{`{"comparison_mode":"EXACT"}`, 200},
		{`{"allow_external_output":true,"external_output_hosts":["example.org"]}`, 400},
		{`{"output_schema":null,"max_output_bytes":0}`, 200},
	} {
		rec := doUpdate(t, h, lf.ID, `{"validation_config":`+tc.body+`}`)
		if rec.Code != tc.code {
			t.Errorf("%s: want %d, got %d", tc.body, tc.code, rec.Code)
		}
	}
	if lf.ValidationConfig.ComparisonMode != ComparisonExact || lf.ValidationConfig.OutputSchema != nil {
		t.Error("schema did not clear")
	}
	if rec := doUpdate(t, h, lf.ID, `{"validation_config":{"output_schema":{"properties":{"n":{"multipleOf":3}}}}}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "$.properties.n") {
		t.Fatalf("invalid nested keyword: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSchemaEvaluationBoundsAndLiteralNames(t *testing.T) {
	vc := ValidationConfig{OutputSchema: json.RawMessage(`{"oneOf":[{"$ref":"#"},{"type":"string"}]}`)}
	if err := ValidateJSONSchemaOutput(vc, []byte(`"test"`)); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("recursive branch must stop evaluation, got %v", err)
	}
	vc.OutputSchema = json.RawMessage(`{"type":"array","uniqueItems":true}`)
	if err := ValidateJSONSchemaOutput(vc, []byte(`["1",1,1.0]`)); err == nil {
		t.Fatal("1 and 1.0 must compare equal")
	}
	if err := ValidateJSONSchemaOutput(vc, []byte(`["1",1,{"if":true}]`)); err != nil {
		t.Fatal(err)
	}
}

func TestHeadRequiresComparison(t *testing.T) {
	lf := newUpdateTestLeaf()
	h := &LeafHandler{repo: &mockUpdateRepo{leaf: lf}, logger: slog.Default(), RequireResultComparison: true}
	body := `{"validation_config":{"comparison_mode":"NONE","redundancy_factor":1,"output_schema":{"type":"object"}}}`
	if rec := doUpdate(t, h, lf.ID, body); rec.Code != 400 || !strings.Contains(rec.Body.String(), "requires a comparison") {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if lf.ValidationConfig.ComparisonMode != ComparisonExact {
		t.Fatal("rejected change applied")
	}
	lf.State = StatePaused
	lf.ValidationConfig.ComparisonMode = ComparisonNone
	req := httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("leaf_id", lf.ID.String())
	rec := httptest.NewRecorder()
	h.HandleResume(rec, req)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "requires a comparison") {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body.String())
	}
}
