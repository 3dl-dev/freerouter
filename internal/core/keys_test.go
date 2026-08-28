package core_test

// Ground-source integration test for the API-KEY management surface (OpenRouter-parity epic #8),
// driven over a REAL gateway wired to the linked metering library (nothing mocked at the meter
// boundary; only the provider upstream is a stand-in). It proves the full loop the epic mandates:
//
//   1. AUTH — every /keys route requires a tenant (401 unauthenticated).
//   2. CREATE — a named sub-key is minted under the caller's account; the raw key is returned
//      EXACTLY ONCE (C-19) and the response carries the non-secret hash + name + limit.
//   3. LIST — GET /keys lists the key by name + usage, and NEVER the secret (C-19).
//   4. AUTHENTICATE — the newly created key authenticates a metered chat (it shares the caller's
//      account/sub-wallet), and that spend shows up as the key's per-key usage.
//   5. DISABLE — PATCH disabled:true revokes the key; it no longer authenticates (chat + /keys 401).
//   6. DELETE — removes the key from the listing.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// Local mirrors of the (unexported) oracle key-object wire shapes, for decoding in this test.
type keyObjJSON struct {
	Hash      string   `json:"hash"`
	Name      string   `json:"name"`
	Label     string   `json:"label"`
	Limit     *float64 `json:"limit"`
	Usage     float64  `json:"usage"`
	Disabled  bool     `json:"disabled"`
	CreatedAt *string  `json:"created_at"`
}
type keyCreateJSON struct {
	Data keyObjJSON `json:"data"`
	Key  string     `json:"key"`
}
type keyListJSON struct {
	Data []keyObjJSON `json:"data"`
}
type keyObjEnvJSON struct {
	Data keyObjJSON `json:"data"`
}

// keysServer wires a REAL gateway over the fixture's linked meter + catalog + provisioner + a
// product store (per-key names), the same way the marketplace gateway composes it.
func keysServer(t *testing.T, f *metertest.Fixture) *httptest.Server {
	t.Helper()
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)
	prov := provision.NewDev(f.Runtime, f.Meter)
	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:       f.Meter,
		Catalog:     cat,
		Provisioner: prov,
		Products:    prefstore.NewMemory(),
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestKeyManagementSurface(t *testing.T) {
	f := metertest.New(t) // vendor "openai", model "gpt-x", dev-1 leaf on a $5 op-root wallet
	srv := keysServer(t, f)

	// ── 1. AUTH: every route requires a tenant. ──
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/keys"},
		{http.MethodPost, "/api/v1/keys"},
		{http.MethodPatch, "/api/v1/keys/deadbeef"},
		{http.MethodDelete, "/api/v1/keys/deadbeef"},
	} {
		if resp, _ := doReq(t, srv, tc.method, tc.path, "", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// ── 2. CREATE: a named sub-key; the raw key is returned exactly once (C-19). ──
	resp, body := doReq(t, srv, http.MethodPost, "/api/v1/keys", f.Dev1.Bearer, core.CreateKeyRequest{Name: "ci-bot", Limit: fptr(50)})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /keys = %d, want 201; body=%s", resp.StatusCode, body)
	}
	var created keyCreateJSON
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode POST /keys: %v", err)
	}
	rawKey := created.Key
	hash := created.Data.Hash
	if rawKey == "" || !strings.HasPrefix(rawKey, "fr-sk-") {
		t.Fatalf("POST /keys did not return a well-formed one-time key: %q", rawKey)
	}
	if hash == "" {
		t.Fatalf("POST /keys returned no key hash; body=%s", body)
	}
	if created.Data.Name != "ci-bot" {
		t.Fatalf("created name = %q, want ci-bot", created.Data.Name)
	}
	if created.Data.Limit == nil || *created.Data.Limit != 50 {
		t.Fatalf("created limit = %v, want 50", created.Data.Limit)
	}
	if created.Data.Disabled {
		t.Fatalf("newly created key is disabled, want enabled")
	}
	// The raw key must NOT equal the hash (the hash is a one-way digest, safe to expose).
	if rawKey == hash {
		t.Fatalf("hash equals the raw key — the id must be a non-secret digest")
	}

	// ── 3. LIST: the key is listed by name; the secret is NEVER returned (C-19). ──
	resp, body = doReq(t, srv, http.MethodGet, "/api/v1/keys", f.Dev1.Bearer, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /keys = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if strings.Contains(body, rawKey) {
		t.Fatalf("C-19 VIOLATION: GET /keys leaked the secret: %s", body)
	}
	listed := findKey(t, srv, f.Dev1.Bearer, hash)
	if listed.Name != "ci-bot" {
		t.Fatalf("listed name = %q, want ci-bot", listed.Name)
	}
	if listed.Label == "" || listed.Label == rawKey {
		t.Fatalf("listed label %q must be a masked, non-secret handle (never the raw key)", listed.Label)
	}

	// ── 4. AUTHENTICATE: the new key authenticates a metered chat, and the spend is attributed
	//       to THIS key's per-key usage. ──
	f.Upstream.PromptTokens, f.Upstream.CompletionTokens = 1000, 500
	chatBody := core.ChatCompletionRequest{
		Model:    f.Model,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello from the new key")}},
	}
	resp, body = doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", rawKey, chatBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metered chat with new key = %d, want 200; body=%s", resp.StatusCode, body)
	}
	after := findKey(t, srv, f.Dev1.Bearer, hash)
	if after.Usage <= 0 {
		t.Fatalf("per-key usage = %v, want > 0 after a metered chat on the key", after.Usage)
	}

	// ── 5. DISABLE: PATCH disabled:true revokes the key; it no longer authenticates. ──
	resp, body = doReq(t, srv, http.MethodPatch, "/api/v1/keys/"+hash, f.Dev1.Bearer, core.PatchKeyRequest{Disabled: bptr(true)})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH disable = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var patched keyObjEnvJSON
	if err := json.Unmarshal([]byte(body), &patched); err != nil {
		t.Fatalf("decode PATCH: %v", err)
	}
	if !patched.Data.Disabled {
		t.Fatalf("PATCH result disabled = false, want true")
	}
	// The disabled key can no longer authenticate — a metered chat 401s.
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", rawKey, chatBody); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("chat with disabled key = %d, want 401", resp.StatusCode)
	}
	// ...and it can no longer read the keys surface either.
	if resp, _ := doReq(t, srv, http.MethodGet, "/api/v1/keys", rawKey, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /keys with disabled key = %d, want 401", resp.StatusCode)
	}

	// ── 6. DELETE: removes the key from the listing. ──
	if resp, _ := doReq(t, srv, http.MethodDelete, "/api/v1/keys/"+hash, f.Dev1.Bearer, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /keys = %d, want 200", resp.StatusCode)
	}
	if k, ok := lookupKey(t, srv, f.Dev1.Bearer, hash); ok {
		t.Fatalf("key still listed after delete: %+v", k)
	}

	// A PATCH/DELETE on a hash the caller does not own is a 404 (cross-tenant isolation).
	if resp, _ := doReq(t, srv, http.MethodDelete, "/api/v1/keys/not-a-real-hash", f.Dev1.Bearer, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE unknown hash = %d, want 404", resp.StatusCode)
	}
}

// findKey lists the caller's keys and returns the one matching hash, failing if absent.
func findKey(t *testing.T, srv *httptest.Server, bearer, hash string) keyObjJSON {
	t.Helper()
	k, ok := lookupKey(t, srv, bearer, hash)
	if !ok {
		t.Fatalf("key %s not found in listing", hash)
	}
	return k
}

// lookupKey lists the caller's keys and returns the one matching hash (ok=false if absent).
func lookupKey(t *testing.T, srv *httptest.Server, bearer, hash string) (keyObjJSON, bool) {
	t.Helper()
	resp, body := doReq(t, srv, http.MethodGet, "/api/v1/keys", bearer, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /keys = %d; body=%s", resp.StatusCode, body)
	}
	var list keyListJSON
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode GET /keys: %v", err)
	}
	for _, k := range list.Data {
		if k.Hash == hash {
			return k, true
		}
	}
	return keyObjJSON{}, false
}

func fptr(v float64) *float64 { return &v }
func bptr(v bool) *bool       { return &v }
