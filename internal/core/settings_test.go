package core_test

// Ground-source integration test for the ACCOUNT SETTINGS surface (OpenRouter-parity epic #8),
// driven over a REAL gateway wired to the linked metering library + a two-endpoint catalog (the
// same fakeProvider/fbCatalog/fbEnv fixtures fallback_test.go uses). It proves:
//
//   1. AUTH — GET/PUT /api/v1/settings require a tenant (401 unauthenticated).
//   2. SAVE — PUT stores an account-default `provider` object; GET reads it back.
//   3. ROUTING EFFECT — a chat that carries NO `provider` object routes per the SAVED default
//      (served vendor == the default's ordered vendor), proven by which endpoint served.
//   4. REQUEST WINS — a chat that DOES carry its own `provider` object ignores the account
//      default (the request's own prefs take precedence), so defaults never override an explicit
//      per-request choice.
//   5. VALIDATION — a malformed default `provider` object is a 400 (never silently stored).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

func TestAccountSettingsSurface(t *testing.T) {
	f := metertest.New(t)
	fbEnv(t, f, true, true) // prices + operator creds for primary + backup on fbModel

	primary := &fakeProvider{vendor: primaryVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	backup := &fakeProvider{vendor: backupVendor, chatResp: goodResp(fbPromptTok, fbComplTok)}
	cat := fbCatalog(t, primary, backup)

	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:       f.Meter,
		Catalog:     cat,
		Provisioner: provision.NewDev(f.Runtime, f.Meter),
		Products:    prefstore.NewMemory(),
		Now:         func() time.Time { return time.Unix(1700000000, 0) },
		NewID:       func() string { return "chatcmpl-test" },
	}))
	defer srv.Close()

	// ── 1. AUTH: both routes require a tenant. ──
	if resp, _ := doReq(t, srv, http.MethodGet, "/api/v1/settings", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /settings = %d, want 401", resp.StatusCode)
	}
	if resp, _ := doReq(t, srv, http.MethodPut, "/api/v1/settings", "", map[string]any{}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth PUT /settings = %d, want 401", resp.StatusCode)
	}

	// ── 5. VALIDATION: a malformed default provider object is a 400. ──
	if resp, _ := doReq(t, srv, http.MethodPut, "/api/v1/settings", metertest.DevKey, map[string]any{"provider": "not-an-object"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT malformed provider = %d, want 400", resp.StatusCode)
	}

	// ── 2. SAVE: default provider prefs → order:[backup] so the backup endpoint is preferred. ──
	putBody := map[string]any{
		"provider":        map[string]any{"order": []string{backupVendor}},
		"data_collection": "deny",
	}
	if resp, body := doReq(t, srv, http.MethodPut, "/api/v1/settings", metertest.DevKey, putBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /settings = %d, want 200; body=%s", resp.StatusCode, body)
	}
	resp, body := doReq(t, srv, http.MethodGet, "/api/v1/settings", metertest.DevKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /settings = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var got struct {
		Data struct {
			Provider       json.RawMessage `json:"provider"`
			DataCollection string          `json:"data_collection"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode GET /settings: %v", err)
	}
	if len(got.Data.Provider) == 0 || got.Data.DataCollection != "deny" {
		t.Fatalf("GET /settings did not round-trip the saved default: %s", body)
	}

	// ── 3. ROUTING EFFECT: a chat with NO provider prefs routes per the saved default (backup). ──
	chat := core.ChatCompletionRequest{
		Model:    fbModel,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello default-routed world")}},
	}
	if resp, cbody := doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", metertest.DevKey, chat); resp.StatusCode != http.StatusOK {
		t.Fatalf("default-routed chat = %d, want 200; body=%s", resp.StatusCode, cbody)
	}
	if backup.callCount() != 1 || primary.callCount() != 0 {
		t.Fatalf("served via primary=%d backup=%d, want backup (the saved default's ordered vendor) to serve", primary.callCount(), backup.callCount())
	}
	events := f.Runtime.RecordedEvents()
	if len(events) != 1 || events[0].Provider != backupVendor {
		t.Fatalf("settled provider = %+v, want the default vendor %q", events, backupVendor)
	}

	// ── 4. REQUEST WINS: a chat carrying its OWN provider prefs ignores the account default. ──
	chatWithPrefs := core.ChatCompletionRequest{
		Model:    fbModel,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("route me to primary")}},
		Provider: json.RawMessage(`{"order":["` + primaryVendor + `"]}`),
	}
	if resp, cbody := doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", metertest.DevKey, chatWithPrefs); resp.StatusCode != http.StatusOK {
		t.Fatalf("explicit-prefs chat = %d, want 200; body=%s", resp.StatusCode, cbody)
	}
	if primary.callCount() != 1 {
		t.Fatalf("explicit order:[primary] did not route to primary (calls=%d): the request's own prefs must win over the account default", primary.callCount())
	}
	if backup.callCount() != 1 {
		t.Fatalf("backup call count changed to %d — the explicit-prefs request should not have hit backup", backup.callCount())
	}
}
