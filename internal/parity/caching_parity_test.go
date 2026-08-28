package parity_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// cacheParityPrice carries a cache-read rate so a cached prompt settles at the discount; it is
// wired as BOTH the meter's settle price (via WithPrice) and the catalog list price.
var cacheParityPrice = metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0, CacheReadPerMTok: 0.3, CacheWritePerMTok: 3.75}

// cachingChatServer stands up the real metered handler over a mock upstream that REPORTS a
// cached prompt prefix (usage.prompt_tokens_details.cached_tokens), so the emitted usage
// carries the cache split to shape-check against the oracle.
func cachingChatServer(t *testing.T) *httptest.Server {
	t.Helper()
	f := metertest.New(t, metertest.WithPrice(cacheParityPrice))
	f.Upstream.CachedTokens = 800 // of the default 1000 prompt tokens
	h := core.NewHandler(core.Config{
		Meter:   f.Meter,
		Catalog: f.Catalog(t),
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		NewID:   func() string { return "chatcmpl-cache-parity" },
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// caching_parity_test.go ratchets parity epic #4 against the CAPTURED oracle (never
// hand-written expectations):
//
//   - the metered response usage envelope, INCLUDING the cache split it now emits
//     (prompt_tokens_details.cached_tokens / cache_write_tokens), conforms field-by-field to
//     the oracle ChatUsage schema and its inline prompt_tokens_details object; and
//   - a strict json_schema response_format REQUEST shape conforms to the oracle
//     ChatFormatJsonSchemaConfig / ChatJsonSchemaConfig schemas.
//
// All expected fields/types are DERIVED from test/oracle/openrouter/openapi.json.

// TestCaching_UsageCacheFieldsConformToOracle drives a metered chat whose upstream reports a
// cached prompt prefix, then asserts the emitted usage — with the cache split — conforms to the
// oracle ChatUsage schema, and its prompt_tokens_details conforms to the oracle's inline
// prompt_tokens_details object (cached_tokens / cache_write_tokens are oracle-declared fields).
func TestCaching_UsageCacheFieldsConformToOracle(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	srv := cachingChatServer(t)

	body := `{"model":"` + metertest.DefaultModel + `","messages":[{"role":"user","content":"hello cached parity"}]}`
	resp := postChat(t, srv, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	usage, ok := obj["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage is not an object: %T", obj["usage"])
	}

	// The upstream reported a cached prefix → the cache split MUST be surfaced.
	details, ok := usage["prompt_tokens_details"].(map[string]any)
	if !ok {
		t.Fatalf("usage.prompt_tokens_details absent — cache split not surfaced: %v", usage)
	}
	if _, ok := details["cached_tokens"]; !ok {
		t.Fatalf("prompt_tokens_details missing cached_tokens: %v", details)
	}

	// Usage envelope (with cache fields) vs oracle ChatUsage.
	ru := parity.Compare("cached usage vs oracle `ChatUsage`", usage, openapi.ObjectSchema("ChatUsage"))
	assertCachingRatchet(t, ru)

	// prompt_tokens_details vs the oracle's INLINE prompt_tokens_details object (no $ref).
	rd := parity.Compare("prompt_tokens_details vs oracle `ChatUsage.prompt_tokens_details`",
		details, openapi.ComponentPropSchema("ChatUsage", "prompt_tokens_details"))
	assertCachingRatchet(t, rd)
}

// TestStructured_RequestFormatConformsToOracle asserts a strict json_schema response_format
// REQUEST object conforms to the oracle ChatFormatJsonSchemaConfig schema, and its nested
// json_schema to the oracle ChatJsonSchemaConfig schema — the shape freerouter accepts and
// forwards is exactly the oracle's declared contract.
func TestStructured_RequestFormatConformsToOracle(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	// A representative strict json_schema response_format, shaped as a drop-in client sends it.
	rf := map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "answer_schema",
			"strict": true,
			"schema": map[string]any{
				"type":       "object",
				"required":   []string{"answer"},
				"properties": map[string]any{"answer": map[string]any{"type": "string"}},
			},
		},
	}

	rTop := parity.Compare("response_format vs oracle `ChatFormatJsonSchemaConfig`",
		rf, openapi.ObjectSchema("ChatFormatJsonSchemaConfig"))
	assertCachingRatchet(t, rTop)

	js, ok := rf["json_schema"].(map[string]any)
	if !ok {
		t.Fatalf("json_schema is not an object: %T", rf["json_schema"])
	}
	rJS := parity.Compare("response_format.json_schema vs oracle `ChatJsonSchemaConfig`",
		js, openapi.ObjectSchema(openapi.RefComponent("ChatFormatJsonSchemaConfig", "json_schema")))
	assertCachingRatchet(t, rJS)
}

// assertCachingRatchet fails on ANY divergent field name or type, and on ANY missing
// oracle-required field (no accepted-gap baseline — these shapes must be fully conformant).
func assertCachingRatchet(t *testing.T, r parity.Report) {
	t.Helper()
	t.Log(r.String())
	if !r.DropInParseable() {
		t.Fatalf("%s: NOT drop-in parseable (extra=%v, type-mismatch=%v)", r.Subject, r.Extra, r.TypeMismatch)
	}
	if miss := r.MissingRequired(); len(miss) > 0 {
		t.Fatalf("%s: missing oracle-required fields %v", r.Subject, miss)
	}
}
