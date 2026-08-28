package core_test

// Ground-source e2e for the OAuth PKCE key-authorization flow (freerouter-fe1), driven over a
// REAL gateway wired to the linked metering library (nothing mocked at the meter boundary). It
// proves the full "connect app" loop:
//
//   1. AUTHORIZE — the signed-in user issues a code bound to a PKCE code_challenge (401 unauth).
//   2. EXCHANGE  — an UNAUTHENTICATED app redeems {code, code_verifier} for a NEW key ONCE (C-19).
//   3. AUTHENTICATE — the minted key authenticates a metered chat (it belongs to the user's account).
//   4. PKCE correctness — wrong verifier → 400; reused code → 400; expired code → 400; malformed → 400.
//   5. NO READBACK — the key never appears on GET /keys.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/authcode"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

type createCodeJSON struct {
	Data struct {
		ID        string `json:"id"`
		AppID     int    `json:"app_id"`
		CreatedAt string `json:"created_at"`
	} `json:"data"`
}
type exchangeJSON struct {
	Key    string  `json:"key"`
	UserID *string `json:"user_id"`
}

// pkceS256 derives the S256 code_challenge from a verifier (base64url(sha256(verifier)), no pad).
func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authServer wires a REAL gateway over the fixture's meter + catalog + provisioner + product
// store, plus a PKCE code store on an injectable clock so expiry is deterministic. The returned
// *atomic.Int64 holds the store's current unix-nanos; advance it to age codes.
func authServer(t *testing.T, f *metertest.Fixture) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)
	prov := provision.NewDev(f.Runtime, f.Meter)

	var nowNanos atomic.Int64
	nowNanos.Store(time.Unix(1_700_000_000, 0).UnixNano())
	clock := func() time.Time { return time.Unix(0, nowNanos.Load()) }
	store := authcode.NewStoreWithClock(authcode.DefaultTTL, clock)

	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:       f.Meter,
		Catalog:     cat,
		Provisioner: prov,
		Products:    prefstore.NewMemory(),
		AuthCodes:   store,
	}))
	t.Cleanup(srv.Close)
	return srv, &nowNanos
}

// issueCode drives the authorize leg and returns the fresh authorization code.
func issueCode(t *testing.T, srv *httptest.Server, bearer, challenge, method string) string {
	t.Helper()
	body := core.CreateAuthCodeRequest{
		CallbackURL:         "https://app.example/callback",
		CodeChallenge:       challenge,
		CodeChallengeMethod: method,
		Limit:               fptr(25),
	}
	resp, raw := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys/code", bearer, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/keys/code = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	var cc createCodeJSON
	if err := json.Unmarshal([]byte(raw), &cc); err != nil {
		t.Fatalf("decode create-code: %v", err)
	}
	if cc.Data.ID == "" || cc.Data.CreatedAt == "" {
		t.Fatalf("create-code returned empty id/created_at: %s", raw)
	}
	return cc.Data.ID
}

func TestOAuthPKCEFlow(t *testing.T) {
	f := metertest.New(t)
	srv, _ := authServer(t, f)

	// ── 1. AUTHORIZE requires a tenant. ──
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys/code", "",
		core.CreateAuthCodeRequest{CallbackURL: "x", CodeChallenge: "y"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth create-code = %d, want 401", resp.StatusCode)
	}

	// ── 2. Full S256 round trip: issue → exchange → key ONCE. ──
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk" // RFC 7636 test vector
	challenge := pkceS256(verifier)
	code := issueCode(t, srv, f.Dev1.Bearer, challenge, "S256")

	resp, raw := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: code, CodeVerifier: verifier})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	var ex exchangeJSON
	if err := json.Unmarshal([]byte(raw), &ex); err != nil {
		t.Fatalf("decode exchange: %v", err)
	}
	rawKey := ex.Key
	if rawKey == "" || !strings.HasPrefix(rawKey, "fr-sk-") {
		t.Fatalf("exchange did not return a well-formed one-time key: %q", rawKey)
	}
	if ex.UserID == nil || *ex.UserID != f.Dev1.AccountID {
		t.Fatalf("exchange user_id = %v, want %q", ex.UserID, f.Dev1.AccountID)
	}

	// ── 3. AUTHENTICATE: the minted key authenticates a metered chat (it belongs to dev-1). ──
	f.Upstream.PromptTokens, f.Upstream.CompletionTokens = 1000, 500
	chat := core.ChatCompletionRequest{
		Model:    f.Model,
		Messages: []core.ChatMessage{{Role: "user", Content: core.TextContent("hello from the PKCE key")}},
	}
	if resp, body := doReq(t, srv, http.MethodPost, "/api/v1/chat/completions", rawKey, chat); resp.StatusCode != http.StatusOK {
		t.Fatalf("metered chat with PKCE-minted key = %d, want 200; body=%s", resp.StatusCode, body)
	}

	// ── 4. NO READBACK: the key never appears on GET /keys (C-19). ──
	if resp, body := doReq(t, srv, http.MethodGet, "/api/v1/keys", f.Dev1.Bearer, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /keys = %d, want 200", resp.StatusCode)
	} else if strings.Contains(body, rawKey) {
		t.Fatalf("C-19 VIOLATION: GET /keys leaked the PKCE-minted secret: %s", body)
	}

	// ── 5. REUSED code (same code from step 2) → 400 (single-use). ──
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: code, CodeVerifier: verifier}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("reused code exchange = %d, want 400", resp.StatusCode)
	}
}

func TestOAuthPKCERejections(t *testing.T) {
	f := metertest.New(t)
	srv, nowNanos := authServer(t, f)

	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := pkceS256(verifier)

	// Wrong verifier → 400 (and the code is spent).
	code := issueCode(t, srv, f.Dev1.Bearer, challenge, "S256")
	if resp, body := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: code, CodeVerifier: "the-wrong-verifier"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong-verifier exchange = %d, want 400; body=%s", resp.StatusCode, body)
	}

	// Missing code_verifier on a valid code → 400.
	code = issueCode(t, srv, f.Dev1.Bearer, challenge, "S256")
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: code}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing-verifier exchange = %d, want 400", resp.StatusCode)
	}

	// Missing code → 400.
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{CodeVerifier: verifier}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing-code exchange = %d, want 400", resp.StatusCode)
	}

	// Unknown code → 400.
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: "auth_code_deadbeef", CodeVerifier: verifier}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown-code exchange = %d, want 400", resp.StatusCode)
	}

	// EXPIRED code → 400 (advance the store clock past the TTL).
	code = issueCode(t, srv, f.Dev1.Bearer, challenge, "S256")
	nowNanos.Add(int64(authcode.DefaultTTL) + int64(time.Second))
	if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: code, CodeVerifier: verifier}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expired-code exchange = %d, want 400", resp.StatusCode)
	}
	nowNanos.Store(time.Unix(1_700_000_000, 0).UnixNano()) // reset clock for subsequent issues

	// AUTHORIZE-leg validation: missing callback_url, missing challenge, bad method → 400.
	for _, tc := range []struct {
		name string
		body core.CreateAuthCodeRequest
	}{
		{"no callback_url", core.CreateAuthCodeRequest{CodeChallenge: challenge, CodeChallengeMethod: "S256"}},
		{"no code_challenge", core.CreateAuthCodeRequest{CallbackURL: "https://a/cb", CodeChallengeMethod: "S256"}},
		{"bad method", core.CreateAuthCodeRequest{CallbackURL: "https://a/cb", CodeChallenge: challenge, CodeChallengeMethod: "RS256"}},
	} {
		if resp, _ := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys/code", f.Dev1.Bearer, tc.body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("create-code %q = %d, want 400", tc.name, resp.StatusCode)
		}
	}
}

// TestOAuthPKCEPlain proves the "plain" transform round-trips (verifier == challenge).
func TestOAuthPKCEPlain(t *testing.T) {
	f := metertest.New(t)
	srv, _ := authServer(t, f)

	const secret = "a-high-entropy-plain-verifier-value-0123456789"
	code := issueCode(t, srv, f.Dev1.Bearer, secret, "plain") // challenge == verifier for plain

	resp, raw := doReq(t, srv, http.MethodPost, "/api/v1/auth/keys", "",
		core.ExchangeAuthCodeRequest{Code: code, CodeVerifier: secret})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain exchange = %d, want 200; body=%s", resp.StatusCode, raw)
	}
	var ex exchangeJSON
	if err := json.Unmarshal([]byte(raw), &ex); err != nil {
		t.Fatalf("decode plain exchange: %v", err)
	}
	if ex.Key == "" || !strings.HasPrefix(ex.Key, "fr-sk-") {
		t.Fatalf("plain exchange key malformed: %q", ex.Key)
	}
}
