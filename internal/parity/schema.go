package parity

import (
	"encoding/json"
	"sort"
)

// JSON type vocabulary, normalized so BOTH sides of a comparison speak one dialect:
// OpenAPI's "integer"→"number" and "boolean"→"bool"; encoding/json's float64→"number".
const (
	TNull   = "null"
	TBool   = "bool"
	TNumber = "number"
	TString = "string"
	TArray  = "array"
	TObject = "object"
)

// jsonType classifies a decoded (encoding/json) value into the normalized vocabulary.
func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return TNull
	case bool:
		return TBool
	case float64, json.Number, int, int64:
		return TNumber
	case string:
		return TString
	case []any:
		return TArray
	case map[string]any:
		return TObject
	default:
		return "unknown"
	}
}

// normalizeOracleType maps OpenAPI type names into the shared vocabulary.
func normalizeOracleType(t string) string {
	switch t {
	case "integer":
		return TNumber
	case "boolean":
		return TBool
	default:
		return t
	}
}

// FieldSpec is the oracle's expectation for one field: the JSON types it may hold and
// whether the oracle declares it required. An empty AllowedTypes means "oracle type is
// open/underivable" — the comparator accepts any type there rather than false-failing.
type FieldSpec struct {
	AllowedTypes map[string]bool
	Required     bool
}

// Schema is an oracle object schema: field name → its spec. Derived from a captured
// fixture (OpenAPI component and/or live-observed objects), never hand-authored.
type Schema map[string]FieldSpec

// allowed returns a sorted list of the field's allowed types (for reporting).
func (fs FieldSpec) allowed() []string {
	out := make([]string, 0, len(fs.AllowedTypes))
	for t := range fs.AllowedTypes {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// ── OpenAPI-derived schema ───────────────────────────────────────────────────────────

// ObjectSchema derives a Schema from an OpenAPI component's properties + required[]. Each
// property's allowed JSON types are resolved through $ref / type / enum / oneOf, so the
// spec reflects the oracle's own declared contract.
func (o *OpenAPI) ObjectSchema(component string) Schema {
	comp := o.schema(component)
	if comp == nil {
		return nil
	}
	props, _ := comp["properties"].(map[string]any)
	required := map[string]bool{}
	if reqList, ok := comp["required"].([]any); ok {
		for _, r := range reqList {
			if s, ok := r.(string); ok {
				required[s] = true
			}
		}
	}
	s := Schema{}
	for name, node := range props {
		s[name] = FieldSpec{
			AllowedTypes: o.resolveTypes(node, map[string]bool{}),
			Required:     required[name],
		}
	}
	return s
}

// ── inline-node schema derivation (path responses with no named component) ────────────
//
// Some oracle endpoints declare their 200 response schema INLINE under the path (no named
// component to feed ObjectSchema), e.g. GET /providers and GET /key. These helpers derive
// the same oracle Schema from an arbitrary schema NODE, so those surfaces are compared
// against fixture-derived truth exactly like the named-component ones — never hand-written.

// ResponseSchemaNode returns the inline JSON-schema node of a path+method's 200
// application/json response (or nil). The entry point for deriving a Schema from an endpoint
// whose response is declared inline rather than as a named component.
func (o *OpenAPI) ResponseSchemaNode(path, method string) map[string]any {
	paths, _ := o.doc["paths"].(map[string]any)
	p, _ := paths[path].(map[string]any)
	m, _ := p[method].(map[string]any)
	responses, _ := m["responses"].(map[string]any)
	r, _ := responses["200"].(map[string]any)
	content, _ := r["content"].(map[string]any)
	aj, _ := content["application/json"].(map[string]any)
	s, _ := aj["schema"].(map[string]any)
	return s
}

// RequestSchemaNode returns the inline JSON-schema node of a path+method's
// application/json requestBody (or nil). The request analogue of ResponseSchemaNode — the entry
// point for deriving a Schema from an endpoint whose request body is declared inline (e.g.
// POST /embeddings, whose request schema has no named component).
func (o *OpenAPI) RequestSchemaNode(path, method string) map[string]any {
	paths, _ := o.doc["paths"].(map[string]any)
	p, _ := paths[path].(map[string]any)
	m, _ := p[method].(map[string]any)
	rb, _ := m["requestBody"].(map[string]any)
	content, _ := rb["content"].(map[string]any)
	aj, _ := content["application/json"].(map[string]any)
	s, _ := aj["schema"].(map[string]any)
	return s
}

// PropNode returns the named property's schema node from a node's `properties` (following the
// node's own $ref first), or nil.
func (o *OpenAPI) PropNode(node map[string]any, name string) map[string]any {
	node = o.resolveNodeRef(node)
	if node == nil {
		return nil
	}
	props, _ := node["properties"].(map[string]any)
	p, _ := props[name].(map[string]any)
	return p
}

// ItemsNode returns an array node's `items` schema node (following $ref first), or nil.
func (o *OpenAPI) ItemsNode(node map[string]any) map[string]any {
	node = o.resolveNodeRef(node)
	if node == nil {
		return nil
	}
	it, _ := node["items"].(map[string]any)
	return it
}

// resolveNodeRef follows a node's $ref to its component (one hop), else returns it unchanged.
func (o *OpenAPI) resolveNodeRef(node map[string]any) map[string]any {
	if node == nil {
		return nil
	}
	if name := refName(node); name != "" {
		if c := o.schema(name); c != nil {
			return c
		}
	}
	return node
}

// NodeSchema derives a Schema (field → spec) from an arbitrary schema NODE's properties +
// required, merging allOf branches and following $ref — the node-level analogue of
// ObjectSchema (which first resolves a named component). Used for inline path-response
// schemas that have no named component.
func (o *OpenAPI) NodeSchema(node map[string]any) Schema {
	node = o.resolveNodeRef(node)
	if node == nil {
		return nil
	}
	s := Schema{}
	required := map[string]bool{}
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		n = o.resolveNodeRef(n)
		if n == nil {
			return
		}
		if req, ok := n["required"].([]any); ok {
			for _, r := range req {
				if str, ok := r.(string); ok {
					required[str] = true
				}
			}
		}
		if props, ok := n["properties"].(map[string]any); ok {
			for name, pnode := range props {
				s[name] = FieldSpec{AllowedTypes: o.resolveTypes(pnode, map[string]bool{})}
			}
		}
		if list, ok := n["allOf"].([]any); ok {
			for _, sub := range list {
				if sm, ok := sub.(map[string]any); ok {
					walk(sm)
				}
			}
		}
	}
	walk(node)
	for name, fs := range s {
		fs.Required = required[name]
		s[name] = fs
	}
	return s
}

// ComponentPropSchema derives a Schema from a named component's INLINE object property — a
// property whose schema is spelled out in place rather than via a $ref (e.g.
// ChatUsage.prompt_tokens_details, whose {cached_tokens, cache_write_tokens, …} object is
// declared inline). It is the inline-property analogue of ObjectSchema+RefComponent: use
// RefComponent when the property $ref-points to a named component, this when it does not.
// Returns nil if the component or property is absent.
func (o *OpenAPI) ComponentPropSchema(component, property string) Schema {
	comp := o.schema(component)
	if comp == nil {
		return nil
	}
	node := o.PropNode(comp, property)
	if node == nil {
		return nil
	}
	return o.NodeSchema(node)
}

// RefComponent returns the component name a property $ref-points to (directly, or through
// an array's items), or "" — used to recurse the comparison into a nested object/array.
func (o *OpenAPI) RefComponent(component, property string) string {
	comp := o.schema(component)
	if comp == nil {
		return ""
	}
	props, _ := comp["properties"].(map[string]any)
	node, _ := props[property].(map[string]any)
	if node == nil {
		return ""
	}
	if name := refName(node); name != "" {
		return name
	}
	if items, ok := node["items"].(map[string]any); ok {
		return refName(items)
	}
	return ""
}

// refName extracts the trailing component name from a "$ref": "#/components/schemas/X".
func refName(node map[string]any) string {
	ref, _ := node["$ref"].(string)
	if ref == "" {
		return ""
	}
	for i := len(ref) - 1; i >= 0; i-- {
		if ref[i] == '/' {
			return ref[i+1:]
		}
	}
	return ref
}

// resolveTypes computes the set of JSON types a schema node permits, following $ref (with
// cycle protection), type (string or array), enum (inferred), and oneOf/anyOf/allOf. An
// empty result means "underivable" → the comparator treats it as accept-any.
func (o *OpenAPI) resolveTypes(node any, seen map[string]bool) map[string]bool {
	out := map[string]bool{}
	m, ok := node.(map[string]any)
	if !ok {
		return out
	}
	if name := refName(m); name != "" {
		if seen[name] {
			return out
		}
		seen[name] = true
		return o.resolveTypes(o.schema(name), seen)
	}
	switch t := m["type"].(type) {
	case string:
		out[normalizeOracleType(t)] = true
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok {
				out[normalizeOracleType(s)] = true
			}
		}
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		if list, ok := m[key].([]any); ok {
			for _, sub := range list {
				for tt := range o.resolveTypes(sub, seen) {
					out[tt] = true
				}
			}
		}
	}
	if len(out) == 0 {
		if enum, ok := m["enum"].([]any); ok {
			for _, e := range enum {
				out[jsonType(e)] = true
			}
		}
	}
	if len(out) == 0 {
		if _, ok := m["properties"]; ok {
			out[TObject] = true
		} else if _, ok := m["items"]; ok {
			out[TArray] = true
		}
	}
	return out
}

// ── live-observed enrichment ─────────────────────────────────────────────────────────

// EnrichTypes widens the allowed-type sets of EXISTING schema fields with the JSON types
// actually observed across the captured live objects. It never adds new field names (so a
// freerouter-invented field still surfaces as an extra) and never changes required-ness —
// it only teaches the OpenAPI-declared contract the real-world type variance the live
// oracle exhibits (e.g. a nullable field the spec typed narrowly). This is what keeps the
// comparison grounded in captured truth rather than a possibly-incomplete spec node.
func (s Schema) EnrichTypes(objs []map[string]any) Schema {
	for _, o := range objs {
		for k, v := range o {
			fs, ok := s[k]
			if !ok {
				continue
			}
			if fs.AllowedTypes == nil {
				fs.AllowedTypes = map[string]bool{}
			}
			fs.AllowedTypes[jsonType(v)] = true
			s[k] = fs
		}
	}
	return s
}

// collectNested pulls the value of `field` from each object as a nested object map — the
// corpus for enriching/observing a nested component (architecture, pricing, …).
func collectNested(objs []map[string]any, field string) []map[string]any {
	var out []map[string]any
	for _, o := range objs {
		if m, ok := o[field].(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
