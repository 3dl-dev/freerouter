package parity_test

// features_parity_test.go ratchets the epic #4 request-feature SHAPES against the CAPTURED
// oracle (test/oracle/openrouter/openapi.json) — never hand-written expectations:
//
//   - MULTIMODAL: the content-part objects freerouter forwards verbatim (ChatContentImage /
//     ChatContentText / ChatContentFile) conform field-by-field to their oracle schemas.
//   - WEB SEARCH: the `plugins:[{id:"web"}]` config freerouter recognizes conforms to the oracle
//     WebSearchPlugin schema; the file-parser plugin config conforms to FileParserPlugin.
//   - TRANSFORMS: the oracle expresses middle-out as the ContextCompressionPlugin (id
//     "context-compression", engine "middle-out") — freerouter's plugin form is shape-checked
//     against it; and the assertion that the legacy top-level `transforms` field is NOT a
//     declared ChatRequest property in this capture (documenting why freerouter carries it via
//     the unknown-field-tolerant Extra long tail for drop-in compatibility).
//
// All expected fields/types are DERIVED from the openapi fixture; the ratchet fails on any
// divergent field name, divergent type, or missing oracle-required field.

import (
	"encoding/json"
	"testing"

	"github.com/3dl-dev/freerouter/internal/parity"
)

// obj decodes a JSON literal into a generic object, mirroring how a real request/response field
// arrives on the wire (numbers → float64, arrays → []any) so the comparator's type vocabulary
// matches. Building fixtures as Go literals would mis-type slices/ints for jsonType.
func obj(t *testing.T, jsonLit string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(jsonLit), &m); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return m
}

// assertFullyConformant fails on ANY divergent field name/type and ANY missing oracle-required field.
func assertFullyConformant(t *testing.T, r parity.Report) {
	t.Helper()
	t.Log(r.String())
	if !r.DropInParseable() {
		t.Fatalf("%s: NOT drop-in parseable (extra=%v, type-mismatch=%v)", r.Subject, r.Extra, r.TypeMismatch)
	}
	if miss := r.MissingRequired(); len(miss) > 0 {
		t.Fatalf("%s: missing oracle-required fields %v", r.Subject, miss)
	}
}

func TestMultimodal_ContentPartsConformToOracle(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	// A vision image content part, as a drop-in client sends it (data: or https url + detail).
	image := obj(t, `{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA","detail":"high"}}`)
	assertFullyConformant(t, parity.Compare("image content part vs oracle `ChatContentImage`",
		image, openapi.ObjectSchema("ChatContentImage")))

	// A text content part.
	text := obj(t, `{"type":"text","text":"what is in this image?"}`)
	assertFullyConformant(t, parity.Compare("text content part vs oracle `ChatContentText`",
		text, openapi.ObjectSchema("ChatContentText")))

	// A file content part (the PDF/document request shape; server-side parsing is deferred).
	file := obj(t, `{"type":"file","file":{"file_data":"data:application/pdf;base64,AAAA","filename":"doc.pdf"}}`)
	assertFullyConformant(t, parity.Compare("file content part vs oracle `ChatContentFile`",
		file, openapi.ObjectSchema("ChatContentFile")))
}

func TestWebSearch_PluginConformsToOracle(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	// The web-search plugin config freerouter recognizes (id:"web" + caps).
	web := obj(t, `{"id":"web","enabled":true,"max_results":5,"search_prompt":"recent news","include_domains":["example.com"],"exclude_domains":["spam.example"]}`)
	assertFullyConformant(t, parity.Compare("web plugin vs oracle `WebSearchPlugin`",
		web, openapi.ObjectSchema("WebSearchPlugin")))

	// The file-parser plugin config (deferred backend; request shape conforms today).
	fileParser := obj(t, `{"id":"file-parser","enabled":true}`)
	assertFullyConformant(t, parity.Compare("file-parser plugin vs oracle `FileParserPlugin`",
		fileParser, openapi.ObjectSchema("FileParserPlugin")))
}

func TestTransforms_MiddleOutShapeAndField(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	// The oracle expresses middle-out as the context-compression plugin — freerouter's current
	// plugin form conforms to it.
	cc := obj(t, `{"id":"context-compression","engine":"middle-out","enabled":true}`)
	assertFullyConformant(t, parity.Compare("context-compression plugin vs oracle `ContextCompressionPlugin`",
		cc, openapi.ObjectSchema("ContextCompressionPlugin")))

	// The legacy top-level `transforms` field is NOT a declared ChatRequest property in this
	// oracle capture — which is exactly why freerouter accepts it via the unknown-field-tolerant
	// Extra long tail (drop-in compatibility) rather than as a typed wire field. This grounds the
	// deferral note: if a future capture DECLARES `transforms`, this test flips and tells us to
	// type it.
	chatReq := openapi.ObjectSchema("ChatRequest")
	if chatReq == nil {
		t.Fatal("oracle ChatRequest schema missing")
	}
	if _, declared := chatReq["transforms"]; declared {
		t.Fatal("oracle now DECLARES ChatRequest.transforms — type it as a first-class field and shape-check it")
	}
}
