package core_test

// Ground-source integration test for the PRESETS surface (OpenRouter-parity #298), driven over a
// REAL gateway wired to the linked metering library + the two-endpoint catalog fixture
// (fbCatalog/fbEnv + the capturingProvider from structured_output_test.go). It proves, end to end:
//
//   1. CRUD — create a preset (POST), list it (GET), read it back (GET /{slug}); unauth → 401.
//   2. APPLY — a chat referencing the preset (model "@preset/<slug>") applies the preset's
//      model + params (temperature/max_tokens) + system prompt + provider prefs, asserted via the
//      request the served provider actually received AND the vendor that served (provider prefs).
//   3. REQUEST WINS — an explicit request field (temperature, provider) overrides the preset's.
//   4. PRESET FIELD FORM — a top-level "preset" field applies the same, and is not forwarded.
//   5. UNKNOWN — a chat referencing a non-existent preset is a clean 404 (no reservation involved).
//   6. DURABLE — a preset written through the API is read back after a fresh store over the same
//      SQLite file (survives a restart). The six metering invariants live in fallback_test.go and
//      are unaffected — preset apply is request-prep only (rewrites req before the reservation).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

func TestPresetsSurface(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true) // prices + operator creds for primary + backup on fbModel

	primary := &capturingProvider{vendor: primaryVendor, content: "ok"}
	backup := &capturingProvider{vendor: backupVendor, content: "ok"}
	cat := fbCatalog(t, primary, backup)

	products := prefstore.NewMemory()
	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:       f.Meter,
		Catalog:     cat,
		Provisioner: provision.NewDev(f.Runtime, f.Meter),
		Products:    products,
		Now:         func() time.Time { return time.Unix(1700000000, 0) },
		NewID:       func() string { return "chatcmpl-test" },
	}))
	defer srv.Close()

	// ── 1. AUTH: CRUD requires a tenant. ──
	if resp, _ := doReq(t, srv, http.MethodGet, "/api/v1/presets", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /presets = %d, want 401", resp.StatusCode)
	}
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/presets", "", map[string]any{"name": "x"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /presets = %d, want 401", resp.StatusCode)
	}

	// ── 1. CREATE: a preset pinning model + params + system + provider prefs (order:[backup]). ──
	createBody := map[string]any{
		"name":          "Fast & terse",
		"model":         fbModel,
		"temperature":   0.2,
		"max_tokens":    64,
		"system_prompt": "be terse",
		"provider":      map[string]any{"order": []string{backupVendor}},
	}
	resp, body := doReq(t, srv, http.MethodPost, "/api/v1/presets", metertest.DevKey, createBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /presets = %d, want 201; body=%s", resp.StatusCode, body)
	}
	var created struct {
		Data core.Preset `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	slug := created.Data.Slug
	if slug != "fast-terse" {
		t.Fatalf("derived slug = %q, want %q (slugified from name)", slug, "fast-terse")
	}

	// ── 1. LIST + GET the preset back. ──
	resp, body = doReq(t, srv, http.MethodGet, "/api/v1/presets", metertest.DevKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /presets = %d; body=%s", resp.StatusCode, body)
	}
	var list struct {
		Data []core.Preset `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &list)
	if len(list.Data) != 1 || list.Data[0].Slug != slug {
		t.Fatalf("list did not return the created preset: %s", body)
	}
	resp, body = doReq(t, srv, http.MethodGet, "/api/v1/presets/"+slug, metertest.DevKey, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "be terse") {
		t.Fatalf("GET /presets/%s = %d; body=%s", slug, resp.StatusCode, body)
	}

	// ── 2. APPLY: a chat referencing @preset/<slug> with NO params/provider of its own. ──
	applyBody := map[string]any{
		"model":    "@preset/" + slug,
		"messages": []map[string]any{{"role": "user", "content": "hello preset world"}},
	}
	resp, body = doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", metertest.DevKey, applyBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preset-applied chat = %d, want 200; body=%s", resp.StatusCode, body)
	}
	// Provider prefs applied → the backup endpoint (the preset's ordered vendor) served.
	if backup.gotCount != 1 || primary.gotCount != 0 {
		t.Fatalf("served primary=%d backup=%d, want backup (the preset's provider order) to serve", primary.gotCount, backup.gotCount)
	}
	served := backup.gotReq
	if served.Model != fbModel {
		t.Fatalf("served model = %q, want %q (from the preset)", served.Model, fbModel)
	}
	if served.Temperature == nil || *served.Temperature != 0.2 {
		t.Fatalf("served temperature = %v, want 0.2 (from the preset)", served.Temperature)
	}
	if served.MaxTokens == nil || *served.MaxTokens != 64 {
		t.Fatalf("served max_tokens = %v, want 64 (from the preset)", served.MaxTokens)
	}
	// System prompt prepended as the first message.
	if len(served.Messages) < 2 || served.Messages[0].Role != "system" || !strings.Contains(string(served.Messages[0].Content), "be terse") {
		t.Fatalf("served messages did not carry the preset system prompt first: %+v", served.Messages)
	}

	// ── 3. REQUEST WINS: an explicit temperature + provider override the preset's. ──
	overrideBody := map[string]any{
		"model":       "@preset/" + slug,
		"messages":    []map[string]any{{"role": "user", "content": "route me to primary"}},
		"temperature": 0.9,
		"provider":    map[string]any{"order": []string{primaryVendor}},
	}
	resp, body = doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", metertest.DevKey, overrideBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("override chat = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if primary.gotCount != 1 {
		t.Fatalf("explicit provider order:[primary] did not route to primary (calls=%d): the request must win over the preset", primary.gotCount)
	}
	served = primary.gotReq
	if served.Temperature == nil || *served.Temperature != 0.9 {
		t.Fatalf("served temperature = %v, want 0.9 (the request's explicit value wins over the preset's 0.2)", served.Temperature)
	}
	// The preset's other fields (max_tokens, system) still fill in where the request was silent.
	if served.MaxTokens == nil || *served.MaxTokens != 64 {
		t.Fatalf("served max_tokens = %v, want 64 (preset fills in where the request is silent)", served.MaxTokens)
	}

	// ── 4. PRESET FIELD FORM: a top-level "preset" field applies the same, model stays explicit. ──
	fieldBody := map[string]any{
		"model":    fbModel,
		"preset":   slug,
		"messages": []map[string]any{{"role": "user", "content": "via preset field"}},
		"provider": map[string]any{"order": []string{primaryVendor}}, // pin serving vendor for capture
	}
	resp, body = doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", metertest.DevKey, fieldBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preset-field chat = %d, want 200; body=%s", resp.StatusCode, body)
	}
	served = primary.gotReq
	if served.Temperature == nil || *served.Temperature != 0.2 {
		t.Fatalf("preset-field form did not apply the preset temperature: %v", served.Temperature)
	}
	// The consumed "preset" field must NOT be forwarded to the upstream (not a provider param).
	if _, forwarded := served.Extra["preset"]; forwarded {
		t.Fatalf("the consumed preset field leaked into the served request Extra: %+v", served.Extra)
	}

	// ── 5. UNKNOWN preset → clean 404, no reservation involved. ──
	unknownBody := map[string]any{
		"model":    "@preset/does-not-exist",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}
	if resp, ubody := doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", metertest.DevKey, unknownBody); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown-preset chat = %d, want 404; body=%s", resp.StatusCode, ubody)
	}

	// ── 6. DELETE then GET → 404. ──
	if resp, _ := doReq(t, srv, http.MethodDelete, "/api/v1/presets/"+slug, metertest.DevKey, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /presets/%s = %d, want 200", slug, resp.StatusCode)
	}
	if resp, _ := doReq(t, srv, http.MethodGet, "/api/v1/presets/"+slug, metertest.DevKey, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted preset = %d, want 404", resp.StatusCode)
	}
}

// TestPresetDurableAcrossRestart proves a preset written through the gateway API survives a
// restart: a SECOND product store opened over the SAME SQLite file after the first is closed
// reads it back. A memory map cannot survive the reopen — this is the durability point of #298.
func TestPresetDurableAcrossRestart(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true)
	dbPath := filepath.Join(t.TempDir(), "prefs.db")

	// ---- process 1: create a preset over the gateway wired to the durable store ----
	store1, err := prefstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open store1: %v", err)
	}
	cat := fbCatalog(t, &capturingProvider{vendor: primaryVendor, content: "ok"}, &capturingProvider{vendor: backupVendor, content: "ok"})
	srv1 := httptest.NewServer(core.NewHandler(core.Config{
		Meter:       f.Meter,
		Catalog:     cat,
		Provisioner: provision.NewDev(f.Runtime, f.Meter),
		Products:    store1,
		Now:         func() time.Time { return time.Unix(1700000000, 0) },
		NewID:       func() string { return "chatcmpl-test" },
	}))
	createBody := map[string]any{"name": "durable one", "model": fbModel, "temperature": 0.33, "system_prompt": "persist me"}
	if resp, body := doReq(t, srv1, http.MethodPost, "/api/v1/presets", metertest.DevKey, createBody); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create preset = %d; body=%s", resp.StatusCode, body)
	}
	srv1.Close()
	if err := store1.Close(); err != nil {
		t.Fatalf("close store1: %v", err)
	}

	// ---- process 2: RESTART — a fresh store over the SAME file reads the preset back ----
	store2, err := prefstore.Open(metering.BackendSQLite, dbPath)
	if err != nil {
		t.Fatalf("open store2: %v", err)
	}
	defer store2.Close()
	srv2 := httptest.NewServer(core.NewHandler(core.Config{
		Meter:    f.Meter,
		Catalog:  cat,
		Products: store2,
		Now:      func() time.Time { return time.Unix(1700000000, 0) },
		NewID:    func() string { return "chatcmpl-test" },
	}))
	defer srv2.Close()

	resp, body := doReq(t, srv2, http.MethodGet, "/api/v1/presets/durable-one", metertest.DevKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET preset after restart = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var got struct {
		Data core.Preset `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Data.Model != fbModel || got.Data.SystemPrompt != "persist me" || got.Data.Temperature == nil || *got.Data.Temperature != 0.33 {
		t.Fatalf("preset did not survive restart: %+v", got.Data)
	}
}
