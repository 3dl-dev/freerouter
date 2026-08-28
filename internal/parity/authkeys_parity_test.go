package parity_test

// authkeys_parity_test.go proves ORACLE-DERIVED conformance for the OAuth PKCE key-authorization
// flow (freerouter-fe1): the request + response shapes freerouter emits at POST /auth/keys/code
// (authorize) and POST /auth/keys (exchange) conform, field-by-field, to the schemas DERIVED from
// the captured OpenRouter OpenAPI (no hand-written expected values). The oracle DOES declare both
// paths (tag "OAuth"), so these are Class-A oracle-derived assertions.
//
// The response-shape assertions drive a REAL PKCE round trip through freerouter's gateway (issue a
// code bound to a code_challenge → exchange code+verifier → a minted key), then compare the emitted
// envelopes to the oracle inline path schemas.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/internal/authcode"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/parity"
	"github.com/3dl-dev/freerouter/internal/prefstore"
	"github.com/3dl-dev/freerouter/internal/provision"
)

func authKeysServer(t *testing.T) *httptest.Server {
	t.Helper()
	f := metertest.New(t)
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
		AuthCodes:   authcode.NewStore(),
		Now:         func() time.Time { return time.Unix(1700000000, 0) },
	}))
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, url, bearer, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var obj map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&obj)
	return resp, obj
}

// TestAuthKeys_RequestShapeParity: the requests freerouter accepts on both legs conform to the
// oracle request schemas (all fields oracle-known + correctly typed; oracle-required present).
func TestAuthKeys_RequestShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}

	// Exchange (POST /auth/keys) request.
	exSchema := openapi.NodeSchema(openapi.RequestSchemaNode("/auth/keys", "post"))
	if len(exSchema) == 0 {
		t.Fatal("oracle /auth/keys request schema derived empty")
	}
	exObj := map[string]any{
		"code":                  "auth_code_abc123",
		"code_verifier":         "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk",
		"code_challenge_method": "S256",
	}
	assertRatchet(t, parity.Compare("POST /auth/keys request vs oracle", exObj, exSchema), nil)

	// Authorize (POST /auth/keys/code) request.
	codeSchema := openapi.NodeSchema(openapi.RequestSchemaNode("/auth/keys/code", "post"))
	if len(codeSchema) == 0 {
		t.Fatal("oracle /auth/keys/code request schema derived empty")
	}
	codeObj := map[string]any{
		"callback_url":          "https://app.example/callback",
		"code_challenge":        "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		"code_challenge_method": "S256",
		"limit":                 float64(25),
	}
	assertRatchet(t, parity.Compare("POST /auth/keys/code request vs oracle", codeObj, codeSchema), nil)
}

// TestAuthKeys_ResponseShapeParity: a real PKCE round trip's create-code + exchange responses
// conform to the oracle inline path response schemas.
func TestAuthKeys_ResponseShapeParity(t *testing.T) {
	openapi, err := parity.LoadOpenAPI()
	if err != nil {
		t.Fatalf("load oracle openapi: %v", err)
	}
	srv := authKeysServer(t)

	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	// ── AUTHORIZE: create-code response envelope + its data item. ──
	resp, codeObj := post(t, srv.URL+"/api/v1/auth/keys/code", metertest.DevKey,
		`{"callback_url":"https://app.example/cb","code_challenge":"`+challenge+`","code_challenge_method":"S256","limit":25}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create-code status = %d, want 200", resp.StatusCode)
	}
	codeRespNode := openapi.ResponseSchemaNode("/auth/keys/code", "post")
	if codeRespNode == nil {
		t.Fatal("oracle /auth/keys/code response schema node absent")
	}
	assertRatchet(t, parity.Compare("create-code response vs oracle", codeObj, openapi.NodeSchema(codeRespNode)), nil)

	dataObj, ok := codeObj["data"].(map[string]any)
	if !ok {
		t.Fatalf("create-code response.data is not an object: %T", codeObj["data"])
	}
	assertRatchet(t, parity.Compare("create-code data vs oracle", dataObj, openapi.NodeSchema(openapi.PropNode(codeRespNode, "data"))), nil)

	code, _ := dataObj["id"].(string)
	if code == "" {
		t.Fatalf("create-code returned no id: %v", dataObj)
	}

	// ── EXCHANGE: the exchange response envelope. ──
	resp, exObj := post(t, srv.URL+"/api/v1/auth/keys", "",
		`{"code":"`+code+`","code_verifier":"`+verifier+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange status = %d, want 200; body=%v", resp.StatusCode, exObj)
	}
	exRespNode := openapi.ResponseSchemaNode("/auth/keys", "post")
	if exRespNode == nil {
		t.Fatal("oracle /auth/keys response schema node absent")
	}
	assertRatchet(t, parity.Compare("exchange response vs oracle", exObj, openapi.NodeSchema(exRespNode)), nil)
}
