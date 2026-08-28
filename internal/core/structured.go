package core

// structured.go implements freerouter's first-class handling of the OpenAI/OpenRouter
// `response_format` structured-output directive (parity epic #4). Today response_format is
// forwarded to the upstream verbatim (toAdapterRequest threads the raw JSON unchanged); this
// file adds the two pieces that make it MORE than opaque passthrough:
//
//  1. INGRESS request-shape validation — a malformed json_schema config is a client 400,
//     caught before any reservation is taken (parseResponseFormat). This now includes
//     COMPILING the declared JSON Schema: a structurally-broken schema (e.g. `properties`
//     that is not an object, a `required` that is not a string array, a nested `type` that
//     is neither a string nor a string array) is rejected here, so a drop-in client learns
//     its schema is unusable pre-metering rather than paying for a response it can't validate.
//  2. EGRESS strict conformance — when the client set json_schema.strict, the served content
//     is validated as valid JSON and, recursively, against the compiled schema
//     (validateStrictResponse → validateStrictContent → schemaNode.validate).
//
// RECURSIVE VALIDATION (this file's substance). validateStrictContent walks the served JSON
// document against the compiled schema, honoring, at every nesting depth:
//   - `type`   — string / number / integer / boolean / object / array / null (and a type
//                UNION, e.g. ["string","null"], as the oracle's own schemas use).
//   - `properties` + `required` — recursively, so a required key nested inside a required
//                object inside a required array-of-objects is enforced all the way down.
//   - `items`  — every element of an array is validated against the item schema.
//   - `enum`   — the value must equal one of the declared members (deep-equal on decoded JSON).
//   - `additionalProperties:false` — a served object may carry no key the schema did not
//                declare; when it is a SCHEMA, extra keys are validated against that schema.
//   - `format` — the cheap, dependency-free string formats (date-time, date, time, email,
//                uuid, ipv4, uri). Exotic/expensive formats are intentionally NOT enforced
//                (documented at validateFormat) — an unknown format is an annotation, not a
//                gate, matching JSON Schema's default-annotation posture and the no-heavy-deps
//                rule of this codebase.
//
// A strict violation at ANY depth is surfaced, on the NON-STREAM path, by the caller
// (routing.go) as a 502 upstream fault, POST-settle: the provider already consumed tokens, so
// exactly one Settle stands and the metering invariants are untouched — validation NEVER
// touches the money path. Non-strict json_schema, and every other format, stay pure passthrough.
//
// STREAMING (freerouter-e42, BEST-EFFORT-DETECT). The streaming path CANNOT 502 a strict
// violation the way the non-stream path can, because SSE flushes content per event for latency
// and validation needs the WHOLE assembled document — by the time the last byte is seen, the
// content bytes have ALREADY reached the client and cannot be recalled. So streaming strict
// validation is honest best-effort DETECTION, not prevention: streamMetered (routing.go)
// ACCUMULATES the assistant content deltas as they flush (never buffer-then-dump — the user
// still sees the live stream), and AT STREAM END, on the committed+settled path, validates the
// assembled JSON via validateStrictStreamedContent (reusing this file's compiled schema +
// recursive validator). A violation is surfaced as a TRAILING SSE error event (an
// OpenRouter-style error chunk) followed by [DONE], and logged — matching how a mid-stream
// error is conveyed over an already-committed stream. The settle STILL STANDS (the tokens were
// delivered and billed; exactly one Settle, invariants intact): the client is told, after the
// fact, that the upstream broke the strict contract it opted into. This is the correct
// semantics — a stream that already flushed can be reported on, never un-sent. Malformed
// REQUEST schema on a streaming request is still a 400 pre-reservation (routeMetered), before
// the stream opens, exactly as on the non-stream path.
//
// The wire shape mirrors the oracle ChatFormatJsonSchemaConfig / ChatJsonSchemaConfig
// (docs/design/openrouter-parity.md epic #4; test/oracle/openrouter/openapi.json): the
// top-level object is {type, json_schema:{name, schema, strict?, description?}}.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// responseFormatSpec is the parsed, validated view of a request's response_format. It carries
// only what freerouter acts on: the format type, and (for json_schema) the schema name, the
// strict flag, and the COMPILED schema (nil for non-object or absent schemas) used to validate
// a strict response recursively.
type responseFormatSpec struct {
	Type       string      // "", "text", "json_object", "json_schema", or a passthrough type
	SchemaName string      // json_schema.name (json_schema only)
	Strict     bool        // json_schema.strict
	Schema     *schemaNode // compiled json_schema.schema (json_schema only; nil if unparsable-but-forwarded)
}

// parseResponseFormat validates and parses the request's response_format. It returns
// (nil, nil) when absent. It errors (a client 400 message) when a json_schema config is
// STRUCTURALLY malformed — the type is json_schema but json_schema.name or json_schema.schema
// is missing, OR the declared schema itself is not a well-formed JSON Schema — so a drop-in
// client that under-specifies (or mis-shapes) a structured request is told exactly what the
// oracle requires. Other format types (text / json_object / grammar / python) parse to a bare
// spec and are forwarded unchanged.
func parseResponseFormat(raw json.RawMessage) (*responseFormatSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Strict      *bool           `json:"strict"`
			Schema      json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &rf); err != nil {
		return nil, errors.New("malformed response_format")
	}

	switch rf.Type {
	case "json_schema":
		if rf.JSONSchema == nil {
			return nil, errors.New("response_format type is json_schema but json_schema is missing")
		}
		if rf.JSONSchema.Name == "" {
			return nil, errors.New("response_format json_schema requires a non-empty name")
		}
		if len(rf.JSONSchema.Schema) == 0 {
			return nil, errors.New("response_format json_schema requires a schema")
		}
		spec := &responseFormatSpec{Type: "json_schema", SchemaName: rf.JSONSchema.Name}
		if rf.JSONSchema.Strict != nil {
			spec.Strict = *rf.JSONSchema.Strict
		}
		// Compile the declared schema. A malformed schema is a client 400 here (pre-metering) —
		// the request is unusable, whether or not strict is set.
		node, err := compileSchema(rf.JSONSchema.Schema)
		if err != nil {
			return nil, fmt.Errorf("response_format json_schema has a malformed schema: %v", err)
		}
		spec.Schema = node
		return spec, nil
	default:
		// "", "text", "json_object", "grammar", "python", … — nothing to validate; forwarded.
		return &responseFormatSpec{Type: rf.Type}, nil
	}
}

// validateStrictResponse enforces strict json_schema conformance on the served choices. It is
// a no-op unless the request set json_schema.strict (non-strict json_schema, and every other
// format, stay pure passthrough). Under strict mode it verifies each assistant message's
// content is valid JSON and conforms RECURSIVELY to the compiled schema. It returns the first
// violation, or nil when every choice conforms. It NEVER touches the metering path — the
// caller has already settled.
//
// This is the NON-STREAM path (a violation becomes a 502). The STREAM path assembles content
// as it flushes and validates at stream end via validateStrictStreamedContent — best-effort
// DETECT, since flushed bytes can't be recalled (see the file header + streamMetered).
func validateStrictResponse(raw json.RawMessage, choices []adapter.Choice) error {
	spec, ok := strictJSONSchemaSpec(raw)
	if !ok {
		return nil
	}
	for _, c := range choices {
		if err := validateStrictContent(spec, c.Message.Content); err != nil {
			return err
		}
	}
	return nil
}

// strictJSONSchemaSpec returns the parsed spec and true IFF the request demanded STRICT
// json_schema validation (type json_schema + strict:true). A malformed request was already
// rejected at ingress, so a parse error here is treated as "no strict validation" (never
// re-fail). Shared by the non-stream and stream paths to decide whether to validate at all.
func strictJSONSchemaSpec(raw json.RawMessage) (*responseFormatSpec, bool) {
	spec, err := parseResponseFormat(raw)
	if err != nil || spec == nil || spec.Type != "json_schema" || !spec.Strict {
		return nil, false
	}
	return spec, true
}

// validateStrictStreamedContent validates the fully-ASSEMBLED streamed assistant content of one
// choice against the strict spec. Unlike validateStrictContent (non-stream), the input is the
// raw JSON document text ALREADY — a stream delivers the content value directly across deltas,
// not as a JSON-quoted `content` string — so it is parsed as JSON in one step. It returns the
// first violation or nil.
//
// This runs AT STREAM END, after the bytes have flushed: it can only DETECT and report a
// violation (via a trailing SSE error event), never prevent it. That best-effort-detect posture
// is the honest streaming counterpart to the non-stream 502 (see the file header).
func validateStrictStreamedContent(spec *responseFormatSpec, assembled string) error {
	if spec == nil {
		return nil
	}
	if strings.TrimSpace(assembled) == "" {
		return errors.New("strict response_format: empty streamed content")
	}
	var v any
	if err := json.Unmarshal([]byte(assembled), &v); err != nil {
		return errors.New("streamed content is not valid JSON")
	}
	if spec.Schema == nil {
		return nil // schema carried no constraints
	}
	return spec.Schema.validate(v, "$")
}

// validateStrictContent checks one assistant message's content against the strict spec. The
// content is the OpenAI `content` field, which for a structured response is a JSON STRING
// whose value is the JSON document. If content is not a plain string (e.g. a multimodal
// content-part array), validation is skipped — strict structured output is a text modality.
func validateStrictContent(spec *responseFormatSpec, content json.RawMessage) error {
	if len(content) == 0 {
		return errors.New("strict response_format: empty content")
	}
	var s string
	if err := json.Unmarshal(content, &s); err != nil {
		// Non-string content (array / object) — not a text structured response; skip.
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return errors.New("content is not valid JSON")
	}
	if spec.Schema == nil {
		return nil // no compiled schema to check against (schema had no constraints)
	}
	return spec.Schema.validate(v, "$")
}

// ── Compact recursive JSON-Schema validator ──────────────────────────────────────────────────
//
// schemaNode is the compiled form of a (subset of) JSON Schema. Only the keywords freerouter
// enforces are modeled; unknown keywords are ignored (annotation, not gate). Compilation
// happens once per request at ingress (well-formedness → 400); validation walks a served
// document against it post-settle (violation → 502).

type schemaNode struct {
	types        []string               // normalized allowed JSON types ("string","number",…); empty = any
	properties   map[string]*schemaNode // object property schemas
	required     []string               // object required keys
	items        *schemaNode            // array item schema
	enum         []any                  // decoded enum members; nil = no enum constraint
	hasEnum      bool                   // an enum keyword was present (even if a caller passes [])
	addlProps    *schemaNode            // additionalProperties schema (when it is a schema)
	addlPropsSet bool                   // additionalProperties keyword present as a bool
	addlPropsOK  bool                   // value of additionalProperties when it is a bool
	format       string                 // string `format` annotation
}

// compileSchema parses one JSON Schema object into a schemaNode, recursively. It errors only on
// STRUCTURAL malformity of a keyword we model (so valid schemas carrying keywords we don't model
// still compile). A `true`/`false` boolean schema compiles to an always-pass / always-fail node.
func compileSchema(raw json.RawMessage) (*schemaNode, error) {
	// Boolean schemas (JSON Schema allows `true`/`false` in place of an object).
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		if b {
			return &schemaNode{}, nil // always pass
		}
		return &schemaNode{types: []string{"__never__"}}, nil // always fail
	}

	var s struct {
		Type                 json.RawMessage            `json:"type"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             json.RawMessage            `json:"required"`
		Items                json.RawMessage            `json:"items"`
		Enum                 json.RawMessage            `json:"enum"`
		AdditionalProperties json.RawMessage            `json:"additionalProperties"`
		Format               string                     `json:"format"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, errors.New("schema is not a JSON object")
	}

	node := &schemaNode{format: s.Format}

	// type: a string or an array of strings.
	if len(s.Type) > 0 {
		types, err := parseTypeKeyword(s.Type)
		if err != nil {
			return nil, err
		}
		node.types = types
	}

	// required: an array of strings.
	if len(s.Required) > 0 {
		var req []string
		if err := json.Unmarshal(s.Required, &req); err != nil {
			return nil, errors.New("`required` must be an array of strings")
		}
		node.required = req
	}

	// properties: an object of name → schema.
	if len(s.Properties) > 0 {
		node.properties = make(map[string]*schemaNode, len(s.Properties))
		for name, psub := range s.Properties {
			child, err := compileSchema(psub)
			if err != nil {
				return nil, fmt.Errorf("property %q: %v", name, err)
			}
			node.properties[name] = child
		}
	}

	// items: a single item schema (tuple-form arrays are not modeled — ignored if an array).
	if len(s.Items) > 0 {
		// Only compile the object/boolean form; a tuple `items: [ … ]` is left unmodeled.
		if s.Items[0] == '{' || s.Items[0] == 't' || s.Items[0] == 'f' {
			child, err := compileSchema(s.Items)
			if err != nil {
				return nil, fmt.Errorf("items: %v", err)
			}
			node.items = child
		}
	}

	// enum: an array of allowed values.
	if len(s.Enum) > 0 {
		var vals []any
		if err := json.Unmarshal(s.Enum, &vals); err != nil {
			return nil, errors.New("`enum` must be an array")
		}
		node.enum = vals
		node.hasEnum = true
	}

	// additionalProperties: a bool or a schema.
	if len(s.AdditionalProperties) > 0 {
		var ap bool
		if err := json.Unmarshal(s.AdditionalProperties, &ap); err == nil {
			node.addlPropsSet = true
			node.addlPropsOK = ap
		} else {
			child, err := compileSchema(s.AdditionalProperties)
			if err != nil {
				return nil, fmt.Errorf("additionalProperties: %v", err)
			}
			node.addlProps = child
		}
	}

	return node, nil
}

// parseTypeKeyword normalizes a `type` keyword (a JSON string or array of strings) to a list
// of allowed type names, validating each is a known JSON Schema primitive type.
func parseTypeKeyword(raw json.RawMessage) ([]string, error) {
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if !knownType(one) {
			return nil, fmt.Errorf("unknown type %q", one)
		}
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		if len(many) == 0 {
			return nil, errors.New("`type` array is empty")
		}
		for _, t := range many {
			if !knownType(t) {
				return nil, fmt.Errorf("unknown type %q", t)
			}
		}
		return many, nil
	}
	return nil, errors.New("`type` must be a string or array of strings")
}

func knownType(t string) bool {
	switch t {
	case "string", "number", "integer", "boolean", "object", "array", "null":
		return true
	}
	return false
}

// validate walks a decoded JSON value against the compiled schema, returning the first
// violation (with a JSON-path-ish location) or nil. path is a human-readable pointer like
// "$.items[0].name" used only in error messages.
func (n *schemaNode) validate(v any, path string) error {
	if n == nil {
		return nil
	}
	// __never__ is the compiled form of a `false` schema — nothing conforms.
	if len(n.types) == 1 && n.types[0] == "__never__" {
		return fmt.Errorf("%s: schema forbids any value", path)
	}

	// type
	if len(n.types) > 0 && !n.typeMatches(v) {
		return fmt.Errorf("%s: value is %s, schema requires type %s", path, jsonTypeOf(v), strings.Join(n.types, "|"))
	}

	// enum
	if n.hasEnum && !enumContains(n.enum, v) {
		return fmt.Errorf("%s: value is not one of the schema's enum members", path)
	}

	switch tv := v.(type) {
	case map[string]any:
		return n.validateObject(tv, path)
	case []any:
		return n.validateArray(tv, path)
	case string:
		return n.validateFormat(tv, path)
	}
	return nil
}

func (n *schemaNode) validateObject(obj map[string]any, path string) error {
	// required
	for _, k := range n.required {
		if _, present := obj[k]; !present {
			return fmt.Errorf("%s: missing required key %q", path, k)
		}
	}
	// properties (recurse) + additionalProperties gating
	for k, val := range obj {
		if child, ok := n.properties[k]; ok {
			if err := child.validate(val, path+"."+k); err != nil {
				return err
			}
			continue
		}
		// key not declared in properties → governed by additionalProperties
		if n.addlPropsSet && !n.addlPropsOK {
			return fmt.Errorf("%s: additional property %q is not allowed (additionalProperties:false)", path, k)
		}
		if n.addlProps != nil {
			if err := n.addlProps.validate(val, path+"."+k); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *schemaNode) validateArray(arr []any, path string) error {
	if n.items == nil {
		return nil
	}
	for i, el := range arr {
		if err := n.items.validate(el, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// typeMatches reports whether v satisfies at least one of the node's allowed types. JSON
// numbers decode to float64; `integer` requires an integral value, `number` accepts any.
func (n *schemaNode) typeMatches(v any) bool {
	for _, t := range n.types {
		switch t {
		case "null":
			if v == nil {
				return true
			}
		case "string":
			if _, ok := v.(string); ok {
				return true
			}
		case "boolean":
			if _, ok := v.(bool); ok {
				return true
			}
		case "number":
			if _, ok := v.(float64); ok {
				return true
			}
			if _, ok := v.(json.Number); ok {
				return true
			}
		case "integer":
			if f, ok := v.(float64); ok && f == float64(int64(f)) {
				return true
			}
		case "object":
			if _, ok := v.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := v.([]any); ok {
				return true
			}
		}
	}
	return false
}

func jsonTypeOf(v any) string {
	switch tv := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		if tv == float64(int64(tv)) {
			return "integer/number"
		}
		return "number"
	case string:
		return "string"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	return "unknown"
}

func enumContains(members []any, v any) bool {
	for _, m := range members {
		if reflect.DeepEqual(m, v) {
			return true
		}
	}
	return false
}

// validateFormat enforces the cheap, dependency-free string formats. It is deliberately
// conservative: only well-known, standard-library-checkable formats are gated; any other
// `format` value is treated as an annotation (JSON Schema's default) and passes. This matches
// the codebase's no-heavy-deps posture — we do NOT pull in a format-assertion library for
// exotic formats (duration, idn-email, iri, regex, relative-json-pointer, …).
func (n *schemaNode) validateFormat(s, path string) error {
	switch n.format {
	case "":
		return nil
	case "date-time":
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			return fmt.Errorf("%s: %q is not an RFC3339 date-time", path, s)
		}
	case "date":
		if _, err := time.Parse("2006-01-02", s); err != nil {
			return fmt.Errorf("%s: %q is not a date (YYYY-MM-DD)", path, s)
		}
	case "time":
		if _, err := time.Parse("15:04:05Z07:00", s); err != nil {
			if _, err2 := time.Parse("15:04:05", s); err2 != nil {
				return fmt.Errorf("%s: %q is not a time", path, s)
			}
		}
	case "email":
		if _, err := mail.ParseAddress(s); err != nil {
			return fmt.Errorf("%s: %q is not an email address", path, s)
		}
	case "uuid":
		if !isUUID(s) {
			return fmt.Errorf("%s: %q is not a UUID", path, s)
		}
	case "ipv4":
		if ip := net.ParseIP(s); ip == nil || ip.To4() == nil {
			return fmt.Errorf("%s: %q is not an IPv4 address", path, s)
		}
	case "ipv6":
		if ip := net.ParseIP(s); ip == nil || strings.Count(s, ":") < 2 {
			return fmt.Errorf("%s: %q is not an IPv6 address", path, s)
		}
	case "uri":
		if u, err := url.Parse(s); err != nil || !u.IsAbs() {
			return fmt.Errorf("%s: %q is not an absolute URI", path, s)
		}
	default:
		// Unknown/exotic format → annotation only; do not gate.
		return nil
	}
	return nil
}

// isUUID checks the canonical 8-4-4-4-12 hex form without pulling in a UUID library.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
			if !isHex {
				return false
			}
		}
	}
	return true
}
