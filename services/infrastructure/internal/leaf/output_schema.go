package leaf

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lettuce-compute/infrastructure/internal/apierror"
)

const (
	maxOutputSchemaDepth   = 32
	maxJSONSchemaEvalDepth = 64
	maxSchemaChecks        = 2_000_000
	maxCompiledSchemaCache = 512
	maxDecimalDigits       = 512
	maxDecimalScale        = 1024
)

var (
	compiledSchemaCacheMu sync.RWMutex
	compiledSchemaCache   = make(map[[32]byte]*CompiledJSONSchema)
)

// CompiledJSONSchema is an immutable, pre-compiled JSON Schema evaluator safe for
// concurrent validation across goroutines.
type CompiledJSONSchema struct {
	root *schemaNode
	defs map[string]*schemaNode
}

type schemaNode struct {
	boolSchema    *bool
	ref           string
	types         []string
	required      []string
	properties    map[string]*schemaNode
	addlPropsBool *bool
	addlPropsNode *schemaNode
	itemsSingle   *schemaNode
	itemsTuple    []*schemaNode
	minItems      *int
	maxItems      *int
	uniqueItems   bool
	minLength     *int
	maxLength     *int
	pattern       *regexp.Regexp
	patternRaw    string
	hasConst      bool
	constVal      any
	hasEnum       bool
	enumVals      []any
	minimum       *big.Rat
	maximum       *big.Rat
	exclMinimum   *big.Rat
	exclMaximum   *big.Rat
	anyOf         []*schemaNode
	oneOf         []*schemaNode
	allOf         []*schemaNode
}

// ValidateOutputSchemaConfig uses the same compiler as the submission path.
func ValidateOutputSchemaConfig(raw json.RawMessage) *apierror.APIError {
	if _, err := compileSchemaCached(raw); err != nil {
		return apierror.ValidationError("invalid output_schema: "+err.Error(),
			validationDetail{Field: "output_schema", Reason: "invalid_schema"})
	}
	return nil
}

// CompileJSONSchema parses and compiles a JSON Schema document (Draft-07 / 2020-12 subset:
// type, required, properties, additionalProperties, items, minItems, maxItems, uniqueItems,
// minLength, maxLength, pattern, enum, const, minimum, maximum, exclusiveMinimum,
// exclusiveMaximum, anyOf, oneOf, allOf, $defs/definitions, and local $ref).
func CompileJSONSchema(raw []byte) (*CompiledJSONSchema, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("JSON schema must be non-empty")
	}
	if len(raw) > MaxOutputSchemaBytes {
		// JSONB adds whitespace on readback. Apply the schema limit to compact
		// JSON so that a stored schema can still be compiled after a restart.
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		if compact.Len() > MaxOutputSchemaBytes {
			return nil, fmt.Errorf("JSON schema exceeds maximum size (%d > %d bytes)", compact.Len(), MaxOutputSchemaBytes)
		}
		raw = compact.Bytes()
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("JSON schema contains invalid UTF-8 bytes")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var rootRaw any
	if err := dec.Decode(&rootRaw); err != nil {
		return nil, fmt.Errorf("decode JSON schema: %w", err)
	}
	if extra, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing JSON token in schema: %v", extra)
	}
	var expansion int
	if err := checkDecimalBounds(rootRaw, &expansion); err != nil {
		return nil, err
	}
	// JSONB prints decimals without exponents. Account for those bytes
	// before accepting the schema, without constructing the expanded text.
	if len(raw)+expansion > MaxOutputSchemaBytes {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		if compact.Len()+expansion > MaxOutputSchemaBytes {
			return nil, fmt.Errorf("JSON schema exceeds maximum size after decimal expansion (%d bytes)", MaxOutputSchemaBytes)
		}
	}

	compiled := &CompiledJSONSchema{
		defs: make(map[string]*schemaNode),
	}
	if rootMap, ok := rootRaw.(map[string]any); ok {
		for _, defKey := range []string{"$defs", "definitions"} {
			if rawDefs, present := rootMap[defKey]; present {
				defMap, ok := rawDefs.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("$.%s must be an object", defKey)
				}
				for name := range defMap {
					compiled.defs["#/"+defKey+"/"+name] = nil // reserve key before compiling refs
				}
			}
		}
		for _, defKey := range []string{"$defs", "definitions"} {
			if defMap, ok := rootMap[defKey].(map[string]any); ok {
				for name, subRaw := range defMap {
					n, err := compileSchemaNode(subRaw, "$."+defKey+"."+name, 1, compiled.defs)
					if err != nil {
						return nil, err
					}
					compiled.defs["#/"+defKey+"/"+name] = n
				}
			}
		}
	}

	rootNode, err := compileSchemaNode(rootRaw, "$", 0, compiled.defs)
	if err != nil {
		return nil, err
	}
	compiled.root = rootNode
	return compiled, nil
}

func compileSchemaCached(raw []byte) (*CompiledJSONSchema, error) {
	key := sha256.Sum256(raw)
	compiledSchemaCacheMu.RLock()
	cached := compiledSchemaCache[key]
	compiledSchemaCacheMu.RUnlock()
	if cached != nil {
		return cached, nil
	}

	compiled, err := CompileJSONSchema(raw)
	if err != nil {
		return nil, err
	}

	compiledSchemaCacheMu.Lock()
	if len(compiledSchemaCache) >= maxCompiledSchemaCache {
		compiledSchemaCache = make(map[[32]byte]*CompiledJSONSchema)
	}
	compiledSchemaCache[key] = compiled
	compiledSchemaCacheMu.Unlock()
	return compiled, nil
}

// ValidateJSONSchemaOutput checks the JSON value. Only the submit handlers
// see the original bytes and can apply data_config.max_output_size_bytes.
func ValidateJSONSchemaOutput(vc ValidationConfig, raw []byte) error {
	if len(raw) == 0 {
		return fmt.Errorf("JSON output must be non-empty")
	}
	if !utf8.Valid(raw) {
		return fmt.Errorf("JSON output contains invalid UTF-8 bytes")
	}
	if len(bytes.TrimSpace(vc.OutputSchema)) == 0 {
		return fmt.Errorf("leaf validation_config.output_schema is empty")
	}

	schema, err := compileSchemaCached(vc.OutputSchema)
	if err != nil {
		return fmt.Errorf("invalid leaf output_schema: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("JSON output is not well-formed JSON: %w", err)
	}
	if extra, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON token %v", extra)
	}

	return schema.ValidateValue(doc)
}

// ValidateValue validates an already-decoded JSON value against the compiled schema.
func (s *CompiledJSONSchema) ValidateValue(val any) error {
	if err := checkDecimalBounds(val, nil); err != nil {
		return err
	}
	run := schemaEvaluation{CompiledJSONSchema: s, remaining: maxSchemaChecks}
	err := run.eval(s.root, val, "$", 0)
	// A limit reached in one branch cannot be interpreted as a simple
	// mismatch, e.g. counting just the other branch of a oneOf as a match.
	if run.exhausted != nil {
		return run.exhausted
	}
	return err
}

// The budget belongs to a single evaluation, never to the cached schema.
type schemaEvaluation struct {
	*CompiledJSONSchema
	remaining int
	exhausted error
}

func (s *schemaEvaluation) check() error {
	s.remaining--
	if s.remaining < 0 && s.exhausted == nil {
		s.exhausted = fmt.Errorf("output schema exceeded %d validation checks", maxSchemaChecks)
	}
	return s.exhausted
}

func (s *schemaEvaluation) eval(node *schemaNode, val any, path string, depth int) error {
	if err := s.check(); err != nil {
		return err
	}
	if depth > maxJSONSchemaEvalDepth {
		s.exhausted = fmt.Errorf("%s: maximum evaluation depth (%d) exceeded", path, maxJSONSchemaEvalDepth)
		return s.exhausted
	}
	if node == nil {
		return nil
	}
	if node.boolSchema != nil {
		if !*node.boolSchema {
			return fmt.Errorf("%s: disallowed by false boolean schema", path)
		}
		return nil
	}

	if node.ref != "" {
		var target *schemaNode
		if node.ref == "#" {
			target = s.root
		} else {
			target = s.defs[node.ref]
		}
		if target == nil {
			return fmt.Errorf("%s: unresolved $ref %q", path, node.ref)
		}
		if err := s.eval(target, val, path, depth+1); err != nil {
			return err
		}
	}

	if len(node.types) > 0 {
		matchedType := false
		for _, t := range node.types {
			if matchesJSONType(val, t) {
				matchedType = true
				break
			}
		}
		if !matchedType {
			return fmt.Errorf("%s: value does not match expected type %v", path, node.types)
		}
	}

	if node.hasConst && !jsonValuesEqual(val, node.constVal) {
		return fmt.Errorf("%s: value does not match const constraint", path)
	}

	if node.hasEnum {
		found := false
		for _, candidate := range node.enumVals {
			if err := s.check(); err != nil {
				return err
			}
			if jsonValuesEqual(val, candidate) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value is not one of the allowed enum values", path)
		}
	}

	switch v := val.(type) {
	case string:
		runeLen := utf8.RuneCountInString(v)
		if node.minLength != nil && runeLen < *node.minLength {
			return fmt.Errorf("%s: string length %d is less than minLength %d", path, runeLen, *node.minLength)
		}
		if node.maxLength != nil && runeLen > *node.maxLength {
			return fmt.Errorf("%s: string length %d exceeds maxLength %d", path, runeLen, *node.maxLength)
		}
		if node.pattern != nil && !node.pattern.MatchString(v) {
			return fmt.Errorf("%s: string %q does not match pattern %q", path, v, node.patternRaw)
		}

	case json.Number:
		if node.minimum != nil || node.maximum != nil || node.exclMinimum != nil || node.exclMaximum != nil {
			r, ok := parseJSONRat(v)
			if !ok {
				return fmt.Errorf("%s: invalid numeric literal %q", path, v.String())
			}
			if node.minimum != nil && r.Cmp(node.minimum) < 0 {
				return fmt.Errorf("%s: number %s is less than minimum", path, v.String())
			}
			if node.maximum != nil && r.Cmp(node.maximum) > 0 {
				return fmt.Errorf("%s: number %s exceeds maximum", path, v.String())
			}
			if node.exclMinimum != nil && r.Cmp(node.exclMinimum) <= 0 {
				return fmt.Errorf("%s: number %s must be > exclusiveMinimum", path, v.String())
			}
			if node.exclMaximum != nil && r.Cmp(node.exclMaximum) >= 0 {
				return fmt.Errorf("%s: number %s must be < exclusiveMaximum", path, v.String())
			}
		}

	case float64:
		if node.minimum != nil || node.maximum != nil || node.exclMinimum != nil || node.exclMaximum != nil {
			r := new(big.Rat).SetFloat64(v)
			if r == nil {
				return fmt.Errorf("%s: non-finite number", path)
			}
			if node.minimum != nil && r.Cmp(node.minimum) < 0 {
				return fmt.Errorf("%s: number %v is less than minimum", path, v)
			}
			if node.maximum != nil && r.Cmp(node.maximum) > 0 {
				return fmt.Errorf("%s: number %v exceeds maximum", path, v)
			}
			if node.exclMinimum != nil && r.Cmp(node.exclMinimum) <= 0 {
				return fmt.Errorf("%s: number %v must be > exclusiveMinimum", path, v)
			}
			if node.exclMaximum != nil && r.Cmp(node.exclMaximum) >= 0 {
				return fmt.Errorf("%s: number %v must be < exclusiveMaximum", path, v)
			}
		}

	case []any:
		if node.minItems != nil && len(v) < *node.minItems {
			return fmt.Errorf("%s: array length %d is less than minItems %d", path, len(v), *node.minItems)
		}
		if node.maxItems != nil && len(v) > *node.maxItems {
			return fmt.Errorf("%s: array length %d exceeds maxItems %d", path, len(v), *node.maxItems)
		}
		if node.itemsSingle != nil {
			for i, elem := range v {
				if err := s.eval(node.itemsSingle, elem, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
		} else if len(node.itemsTuple) > 0 {
			for i, elem := range v {
				if i >= len(node.itemsTuple) {
					break
				}
				if err := s.eval(node.itemsTuple[i], elem, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
		}
		if node.uniqueItems {
			// Lists of identifiers are common. Check them in linear time;
			// preserve exact JSON equality for complex and numeric items.
			seen := make(map[string]int)
			var other []int
			for j, item := range v {
				if str, ok := item.(string); ok {
					if i, dup := seen[str]; dup {
						return fmt.Errorf("%s: duplicate array items at indices %d and %d violate uniqueItems", path, i, j)
					}
					seen[str] = j
					continue
				}
				for _, i := range other {
					if err := s.check(); err != nil {
						return err
					}
					if jsonValuesEqual(v[i], item) {
						return fmt.Errorf("%s: duplicate array items at indices %d and %d violate uniqueItems", path, i, j)
					}
				}
				other = append(other, j)
			}
		}

	case map[string]any:
		for _, reqKey := range node.required {
			if _, exists := v[reqKey]; !exists {
				return fmt.Errorf("%s: missing required property %q", path, reqKey)
			}
		}
		for k, propVal := range v {
			if propSchema, declared := node.properties[k]; declared {
				if err := s.eval(propSchema, propVal, path+"."+k, depth+1); err != nil {
					return err
				}
				continue
			}
			if node.addlPropsBool != nil && !*node.addlPropsBool {
				return fmt.Errorf("%s: unexpected additional property %q", path, k)
			}
			if node.addlPropsNode != nil {
				if err := s.eval(node.addlPropsNode, propVal, path+"."+k, depth+1); err != nil {
					return err
				}
			}
		}
	}

	for i, sub := range node.allOf {
		if err := s.eval(sub, val, fmt.Sprintf("%s(allOf[%d])", path, i), depth+1); err != nil {
			return err
		}
	}

	if len(node.anyOf) > 0 {
		matchedAny := false
		var firstErr error
		for i, sub := range node.anyOf {
			if s.exhausted != nil {
				return s.exhausted
			}
			if err := s.eval(sub, val, fmt.Sprintf("%s(anyOf[%d])", path, i), depth+1); err == nil {
				matchedAny = true
				break
			} else if firstErr == nil {
				firstErr = err
			}
		}
		if !matchedAny {
			return fmt.Errorf("%s: failed all anyOf branches (first error: %v)", path, firstErr)
		}
	}

	if len(node.oneOf) > 0 {
		matches := 0
		var firstErr error
		for i, sub := range node.oneOf {
			if s.exhausted != nil {
				return s.exhausted
			}
			if err := s.eval(sub, val, fmt.Sprintf("%s(oneOf[%d])", path, i), depth+1); err == nil {
				matches++
			} else if firstErr == nil {
				firstErr = err
			}
		}
		if matches == 0 {
			return fmt.Errorf("%s: matched 0 oneOf branches (first error: %v)", path, firstErr)
		}
		if matches > 1 {
			return fmt.Errorf("%s: matched %d oneOf branches, expected exactly 1", path, matches)
		}
	}

	return nil
}

func compileSchemaNode(raw any, path string, depth int, defs map[string]*schemaNode) (*schemaNode, error) {
	if depth > maxOutputSchemaDepth {
		return nil, fmt.Errorf("%s: exceeds maximum schema nesting depth", path)
	}
	switch v := raw.(type) {
	case bool:
		b := v
		return &schemaNode{boolSchema: &b}, nil
	case map[string]any:
		return compileSchemaObject(v, path, depth, defs)
	default:
		return nil, fmt.Errorf("%s: schema must be a JSON object or boolean", path)
	}
}

func compileSchemaObject(obj map[string]any, path string, depth int, defs map[string]*schemaNode) (*schemaNode, error) {
	// Only check schema positions. Names in properties, definition names,
	// examples and literal enum or const values belong to the application.
	var unsupported []string
	for keyword := range obj {
		switch keyword {
		case "type", "properties", "required", "additionalProperties", "items", "uniqueItems",
			"minItems", "maxItems", "minLength", "maxLength", "pattern", "enum", "const",
			"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "allOf", "anyOf", "oneOf", "$ref":
		case "$schema", "$comment", "title", "description", "default", "examples", "deprecated", "readOnly", "writeOnly":
		case "$defs", "definitions", "$id":
			if depth != 0 {
				return nil, fmt.Errorf("%s.%s is only supported at the schema root", path, keyword)
			}
		default:
			unsupported = append(unsupported, keyword)
		}
	}
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return nil, fmt.Errorf("%s.%s: unsupported schema keyword", path, unsupported[0])
	}
	n := &schemaNode{}

	if rawRef, present := obj["$ref"]; present {
		refStr, ok := rawRef.(string)
		if !ok || strings.TrimSpace(refStr) == "" {
			return nil, fmt.Errorf("%s.$ref must be a non-empty string", path)
		}
		if refStr != "#" {
			if _, exists := defs[refStr]; !exists {
				return nil, fmt.Errorf("%s.$ref %q not found in root $defs/definitions", path, refStr)
			}
		}
		n.ref = refStr
	}

	if rawType, present := obj["type"]; present {
		switch t := rawType.(type) {
		case string:
			if !isAllowedSchemaType(t) {
				return nil, fmt.Errorf("%s.type: unsupported type %q", path, t)
			}
			n.types = []string{t}
		case []any:
			if len(t) == 0 {
				return nil, fmt.Errorf("%s.type: array must be non-empty", path)
			}
			n.types = make([]string, 0, len(t))
			for i, elem := range t {
				ts, ok := elem.(string)
				if !ok || !isAllowedSchemaType(ts) {
					return nil, fmt.Errorf("%s.type[%d]: unsupported type %v", path, i, elem)
				}
				for _, prev := range n.types {
					if prev == ts {
						return nil, fmt.Errorf("%s.type contains duplicate entry %q", path, ts)
					}
				}
				n.types = append(n.types, ts)
			}
		default:
			return nil, fmt.Errorf("%s.type must be a string or array of strings", path)
		}
	}

	if rawReq, present := obj["required"]; present {
		arr, ok := rawReq.([]any)
		if !ok {
			return nil, fmt.Errorf("%s.required must be an array of strings", path)
		}
		n.required = make([]string, 0, len(arr))
		for i, elem := range arr {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("%s.required[%d] must be a string", path, i)
			}
			n.required = append(n.required, s)
		}
	}

	if rawProps, present := obj["properties"]; present {
		propsMap, ok := rawProps.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s.properties must be an object", path)
		}
		n.properties = make(map[string]*schemaNode, len(propsMap))
		for k, subRaw := range propsMap {
			subNode, err := compileSchemaNode(subRaw, path+".properties."+k, depth+1, defs)
			if err != nil {
				return nil, err
			}
			n.properties[k] = subNode
		}
	}

	if rawAddl, present := obj["additionalProperties"]; present {
		if b, isBool := rawAddl.(bool); isBool {
			bc := b
			n.addlPropsBool = &bc
		} else {
			subNode, err := compileSchemaNode(rawAddl, path+".additionalProperties", depth+1, defs)
			if err != nil {
				return nil, err
			}
			n.addlPropsNode = subNode
		}
	}

	if rawItems, present := obj["items"]; present {
		if arr, isArr := rawItems.([]any); isArr {
			n.itemsTuple = make([]*schemaNode, 0, len(arr))
			for i, subRaw := range arr {
				subNode, err := compileSchemaNode(subRaw, fmt.Sprintf("%s.items[%d]", path, i), depth+1, defs)
				if err != nil {
					return nil, err
				}
				n.itemsTuple = append(n.itemsTuple, subNode)
			}
		} else {
			subNode, err := compileSchemaNode(rawItems, path+".items", depth+1, defs)
			if err != nil {
				return nil, err
			}
			n.itemsSingle = subNode
		}
	}

	var err error
	if n.minItems, err = compileNonNegIntPtr(obj, "minItems", path); err != nil {
		return nil, err
	}
	if n.maxItems, err = compileNonNegIntPtr(obj, "maxItems", path); err != nil {
		return nil, err
	}
	if n.minItems != nil && n.maxItems != nil && *n.minItems > *n.maxItems {
		return nil, fmt.Errorf("%s: minItems (%d) > maxItems (%d)", path, *n.minItems, *n.maxItems)
	}

	if rawUniq, present := obj["uniqueItems"]; present {
		b, ok := rawUniq.(bool)
		if !ok {
			return nil, fmt.Errorf("%s.uniqueItems must be a boolean", path)
		}
		n.uniqueItems = b
	}

	if n.minLength, err = compileNonNegIntPtr(obj, "minLength", path); err != nil {
		return nil, err
	}
	if n.maxLength, err = compileNonNegIntPtr(obj, "maxLength", path); err != nil {
		return nil, err
	}
	if n.minLength != nil && n.maxLength != nil && *n.minLength > *n.maxLength {
		return nil, fmt.Errorf("%s: minLength (%d) > maxLength (%d)", path, *n.minLength, *n.maxLength)
	}

	if rawPat, present := obj["pattern"]; present {
		pat, ok := rawPat.(string)
		if !ok {
			return nil, fmt.Errorf("%s.pattern must be a string", path)
		}
		if len(pat) > 1024 {
			return nil, fmt.Errorf("%s.pattern exceeds 1024 characters", path)
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("%s.pattern: %w", path, err)
		}
		n.pattern = re
		n.patternRaw = pat
	}

	if constVal, present := obj["const"]; present {
		n.hasConst = true
		n.constVal = constVal
	}

	if rawEnum, present := obj["enum"]; present {
		arr, ok := rawEnum.([]any)
		if !ok || len(arr) == 0 {
			return nil, fmt.Errorf("%s.enum must be a non-empty array", path)
		}
		n.hasEnum = true
		n.enumVals = arr
	}

	if n.minimum, err = compileRatPtr(obj, "minimum", path); err != nil {
		return nil, err
	}
	if n.maximum, err = compileRatPtr(obj, "maximum", path); err != nil {
		return nil, err
	}
	if n.minimum != nil && n.maximum != nil && n.minimum.Cmp(n.maximum) > 0 {
		return nil, fmt.Errorf("%s: minimum > maximum", path)
	}
	if n.exclMinimum, err = compileRatPtr(obj, "exclusiveMinimum", path); err != nil {
		return nil, err
	}
	if n.exclMaximum, err = compileRatPtr(obj, "exclusiveMaximum", path); err != nil {
		return nil, err
	}

	if n.anyOf, err = compileCombinatorSlice(obj, "anyOf", path, depth, defs); err != nil {
		return nil, err
	}
	if n.oneOf, err = compileCombinatorSlice(obj, "oneOf", path, depth, defs); err != nil {
		return nil, err
	}
	if n.allOf, err = compileCombinatorSlice(obj, "allOf", path, depth, defs); err != nil {
		return nil, err
	}

	return n, nil
}

func compileCombinatorSlice(obj map[string]any, key, path string, depth int, defs map[string]*schemaNode) ([]*schemaNode, error) {
	raw, present := obj[key]
	if !present {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%s.%s must be a non-empty array", path, key)
	}
	out := make([]*schemaNode, 0, len(arr))
	for i, sub := range arr {
		sn, err := compileSchemaNode(sub, fmt.Sprintf("%s.%s[%d]", path, key, i), depth+1, defs)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, nil
}

func compileNonNegIntPtr(obj map[string]any, key, path string) (*int, error) {
	raw, present := obj[key]
	if !present {
		return nil, nil
	}
	num, ok := raw.(json.Number)
	if !ok {
		return nil, fmt.Errorf("%s.%s must be a non-negative integer", path, key)
	}
	r, ok := parseJSONRat(num)
	if !ok || !r.IsInt() || r.Sign() < 0 {
		return nil, fmt.Errorf("%s.%s must be a non-negative integer", path, key)
	}
	if !r.Num().IsInt64() || r.Num().Int64() > math.MaxInt32 {
		return nil, fmt.Errorf("%s.%s exceeds maximum integer bound", path, key)
	}
	v := int(r.Num().Int64())
	return &v, nil
}

func compileRatPtr(obj map[string]any, key, path string) (*big.Rat, error) {
	raw, present := obj[key]
	if !present {
		return nil, nil
	}
	num, ok := raw.(json.Number)
	if !ok {
		return nil, fmt.Errorf("%s.%s must be a number", path, key)
	}
	r, ok := parseJSONRat(num)
	if !ok {
		return nil, fmt.Errorf("%s.%s must be a finite number", path, key)
	}
	return r, nil
}

func isAllowedSchemaType(t string) bool {
	switch t {
	case "object", "array", "string", "number", "integer", "boolean", "null":
		return true
	default:
		return false
	}
}

func matchesJSONType(val any, t string) bool {
	switch t {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "number":
		switch n := val.(type) {
		case json.Number:
			_, ok := parseJSONRat(n)
			return ok
		case float64:
			return !math.IsNaN(n) && !math.IsInf(n, 0)
		default:
			return false
		}
	case "integer":
		switch n := val.(type) {
		case json.Number:
			r, ok := parseJSONRat(n)
			return ok && r.IsInt()
		case float64:
			return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
		default:
			return false
		}
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return false
	}
}

// Check numbers before evaluating any branches. Otherwise a decimal
// outside the supported range can turn a type failure into a successful
// oneOf, or slip through in a nested enum or const value.
func checkDecimalBounds(v any, expansion *int) error {
	switch x := v.(type) {
	case json.Number:
		size, ok := decimalSize(x)
		if !ok {
			return fmt.Errorf("JSON number exceeds %d significant digits, %d integer digits, or %d decimal places",
				maxDecimalDigits, maxDecimalDigits, maxDecimalScale)
		}
		if expansion != nil {
			*expansion += max(0, size-len(x))
		}
	case []any:
		for _, item := range x {
			if err := checkDecimalBounds(item, expansion); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range x {
			if err := checkDecimalBounds(item, expansion); err != nil {
				return err
			}
		}
	}
	return nil
}

func decimalSize(n json.Number) (int, bool) {
	// JSONB expands exponents. Bound the significant digits, integer
	// width, and scale of that decimal before allocating a rational.
	// The expanded form can also include a sign and decimal point.
	s := n.String()
	if len(s) == 0 || len(s) > maxDecimalDigits+maxDecimalScale+2 {
		return 0, false
	}
	mantissa := strings.TrimPrefix(s, "-")
	var exponent int64
	if i := strings.IndexAny(mantissa, "eE"); i != -1 {
		var err error
		exponent, err = strconv.ParseInt(mantissa[i+1:], 10, 32)
		if err != nil {
			return 0, false
		}
		mantissa = mantissa[:i]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	scale := int64(len(fraction)) - exponent
	integerDigits := int64(len(digits)) - scale
	if scale > maxDecimalScale || integerDigits > maxDecimalDigits ||
		len(strings.TrimRight(digits, "0")) > maxDecimalDigits {
		return 0, false
	}
	size := max(1, int(integerDigits))
	if len(digits) == 0 {
		size = 1
	} else if s[0] == '-' {
		size++
	}
	if scale > 0 {
		size += 1 + int(scale)
	}
	return size, true
}

func parseJSONRat(n json.Number) (*big.Rat, bool) {
	if _, ok := decimalSize(n); !ok {
		return nil, false
	}
	return new(big.Rat).SetString(n.String())
}

func jsonValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ar, aNum := asRat(a); aNum {
		br, bNum := asRat(b)
		return bNum && ar.Cmp(br) == 0
	}
	switch av := a.(type) {
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonValuesEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			other, exists := bv[k]
			if !exists || !jsonValuesEqual(v, other) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func asRat(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case json.Number:
		return parseJSONRat(n)
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(n), true
	default:
		return nil, false
	}
}
