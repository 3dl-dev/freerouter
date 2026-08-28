package core

// authkeys.go serves freerouter's OAuth PKCE KEY-AUTHORIZATION flow (OpenRouter-parity, the
// oracle "connect app" API: POST /auth/keys/code + POST /auth/keys). It is how a THIRD-PARTY app
// obtains a user-scoped API key without ever seeing the user's credentials — the OpenRouter
// "sign in with OpenRouter" flow:
//
//  1. AUTHORIZE — the signed-in user approves, issuing a short-lived authorization CODE bound to
//     a PKCE code_challenge (S256/plain). POST /api/v1/auth/keys/code is TENANT-AUTHENTICATED:
//     the code is bound to the caller's resolved account, so the key it later mints belongs to
//     that account. (OpenRouter hosts a consent PAGE here; freerouter exposes the code-issuing
//     endpoint the page would call — a headless e2e drives it directly. No consent UI is built:
//     the PKCE exchange + key mint is the parity essential.)
//  2. EXCHANGE — the app POSTs {code, code_verifier} to POST /api/v1/auth/keys (UNAUTHENTICATED:
//     the app holds no key — it holds the code + verifier). freerouter verifies the PKCE
//     challenge, and on success mints a NEW API key under the code's account and returns it
//     EXACTLY ONCE.
//
// PKCE (RFC 7636) — the code_challenge is fixed at issue; the exchange proves possession of the
// matching code_verifier. S256: base64url(sha256(verifier)) == challenge, compared in constant
// time. plain: verifier == challenge (constant-time). The method stored at issue is the
// authority; a redeemer cannot downgrade it.
//
// SINGLE-USE / REPLAY / EXPIRY — the pending code lives in the injected AuthCodeStore
// (internal/authcode: in-memory, restart-resetting, single-use). A presented code is BURNED on
// consume, so replay is rejected; an expired code is rejected; a mismatched verifier is rejected
// (and the code is spent). All of these are a 400.
//
// C-19 — NO SECRET READ-BACK: the minted key is returned ONLY in the exchange response's `key`
// field, and never again. freerouter stands up NO key table — the key is minted through the
// Provisioner seam (MintSubKey → metering library, which stores only the SHA-256 hash), exactly
// like signup/keys. Every later read surface (GET /keys, GET /key) returns non-secret posture only.
//
// ORACLE SHAPE (test/oracle/openrouter/openapi.json, tag "OAuth"): create-code takes
// {callback_url*, code_challenge, code_challenge_method, limit?, …} and returns
// {data:{id, app_id, created_at}} (id is the authorization code); exchange takes
// {code*, code_verifier?, code_challenge_method?} and returns {key, user_id}. Verified against
// the oracle by internal/parity/authkeys_parity_test.go (Class-A, oracle carries both paths).

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"time"

	"github.com/3dl-dev/freerouter/internal/authcode"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// The PKCE pending-code store is the injected *authcode.Store (in-memory, restart-resetting,
// single-use). freerouter keeps NO durable auth-code state of its own; the store is a concrete,
// injected dependency exactly like Config.Health (internal/catalog/health) — a leaf store with a
// single implementation, so the core handler holds no in-process state itself.

// CreateAuthCodeRequest is the body for POST /api/v1/auth/keys/code (the authorize leg). The
// oracle requires callback_url; freerouter also requires a PKCE code_challenge (this flow is
// PKCE-only — a codeless grant is intentionally unsupported). Limit is an optional per-key USD
// cap the minted key will carry. Fields the oracle declares but freerouter does not yet act on
// (key_label, expires_at, workspace_id, usage_limit_type) are accepted and ignored.
type CreateAuthCodeRequest struct {
	CallbackURL         string   `json:"callback_url"`
	CodeChallenge       string   `json:"code_challenge"`
	CodeChallengeMethod string   `json:"code_challenge_method"`
	Limit               *float64 `json:"limit"`
	KeyLabel            string   `json:"key_label"`
}

// AuthCodeData is the oracle create-code `data` object: id is the authorization code to redeem;
// app_id is the registered application id (freerouter has no app registry — it emits 0, a
// documented non-sourced parity field); created_at is the RFC3339 issue time.
type AuthCodeData struct {
	ID        string `json:"id"`
	AppID     int    `json:"app_id"`
	CreatedAt string `json:"created_at"`
}

// CreateAuthCodeResponse mirrors the oracle create-code envelope {"data":<auth code data>}.
type CreateAuthCodeResponse struct {
	Data AuthCodeData `json:"data"`
}

// ExchangeAuthCodeRequest is the body for POST /api/v1/auth/keys (the exchange leg). The oracle
// requires only `code`; freerouter's issued codes always carry a PKCE challenge, so code_verifier
// is required too. CodeChallengeMethod is accepted for oracle shape but the method BOUND AT ISSUE
// is the verification authority (a redeemer cannot downgrade it).
type ExchangeAuthCodeRequest struct {
	Code                string `json:"code"`
	CodeVerifier        string `json:"code_verifier"`
	CodeChallengeMethod string `json:"code_challenge_method"`
}

// ExchangeAuthCodeResponse mirrors the oracle exchange response {"key":…,"user_id":…}. key is the
// newly minted API key, returned EXACTLY ONCE (C-19). user_id is the account the key resolves to
// (the oracle types it string|null; freerouter always sets it to the minting account id).
type ExchangeAuthCodeResponse struct {
	Key    string  `json:"key"`
	UserID *string `json:"user_id"`
}

// handleCreateAuthCode issues an authorization code bound to the caller's account + the request's
// PKCE challenge (the authorize leg). Tenant-authenticated: the resolved tenant is the account the
// redeemed key will belong to. Product code holds no auth-code table — the pending binding lives in
// the injected AuthCodeStore.
func handleCreateAuthCode(store *authcode.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var req CreateAuthCodeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
			writeAPIError(w, http.StatusBadRequest, "invalid create-auth-code body")
			return
		}
		if req.CallbackURL == "" {
			writeAPIError(w, http.StatusBadRequest, "callback_url is required")
			return
		}
		if req.CodeChallenge == "" {
			writeAPIError(w, http.StatusBadRequest, "code_challenge is required (this flow is PKCE-only)")
			return
		}
		method, ok := normalizePKCEMethod(req.CodeChallengeMethod)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, "code_challenge_method must be S256 or plain")
			return
		}
		if req.Limit != nil && *req.Limit < 0 {
			writeAPIError(w, http.StatusBadRequest, "limit must not be negative")
			return
		}
		limitUSD := limitToMonthlyUSD(req.Limit)
		code, createdAt, err := store.Issue(req.CodeChallenge, method, t.AccountID(), t.ParentAccountID(), limitUSD)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not issue authorization code")
			return
		}
		writeJSON(w, http.StatusOK, CreateAuthCodeResponse{Data: AuthCodeData{
			ID:        code,
			AppID:     0,
			CreatedAt: createdAt.UTC().Format(time.RFC3339),
		}})
	}
}

// handleExchangeAuthCode redeems an authorization code + code_verifier for a NEW API key (the
// exchange leg). UNAUTHENTICATED by design — the third-party app holds the code, not a key. It
// verifies the PKCE challenge bound at issue and, on success, mints a key under the code's account
// through the Provisioner seam, returning it EXACTLY ONCE (C-19). The code is single-use: it is
// burned on consume, so a replayed/expired/mismatched exchange is a 400 and the code is spent.
func handleExchangeAuthCode(prov frmeter.Provisioner, store *authcode.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req ExchangeAuthCodeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid auth-code exchange body")
			return
		}
		if req.Code == "" {
			writeAPIError(w, http.StatusBadRequest, "code is required")
			return
		}
		// Single-use: the code is spent here whether or not PKCE verifies below — a replayed or
		// expired code is a not-found (400), and a wrong verifier cannot be retried against a live code.
		pending, ok := store.Consume(req.Code)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, "invalid, expired, or already-used authorization code")
			return
		}
		if req.CodeVerifier == "" {
			writeAPIError(w, http.StatusBadRequest, "code_verifier is required")
			return
		}
		if !verifyPKCE(pending.Method, pending.Challenge, req.CodeVerifier) {
			writeAPIError(w, http.StatusBadRequest, "PKCE verification failed")
			return
		}
		rawKey, _, err := prov.MintSubKey(r.Context(), pending.AccountID, pending.ParentAccountID, pending.LimitUSD)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		// C-19: the raw key is returned ONLY here, ONCE. user_id is the minting account.
		acct := pending.AccountID
		writeJSON(w, http.StatusOK, ExchangeAuthCodeResponse{Key: rawKey, UserID: &acct})
	}
}

// normalizePKCEMethod validates and normalizes the PKCE transform. An empty method defaults to
// S256 (the OpenRouter default). Returns ok=false for any unsupported method.
func normalizePKCEMethod(method string) (string, bool) {
	switch method {
	case "", "S256":
		return "S256", true
	case "plain":
		return "plain", true
	default:
		return "", false
	}
}

// verifyPKCE checks a code_verifier against the challenge bound at issue, per RFC 7636. S256:
// base64url(sha256(verifier)) (no padding) == challenge. plain: verifier == challenge. Both use a
// CONSTANT-TIME compare so a mismatch leaks no timing. An unknown method fails closed.
func verifyPKCE(method, challenge, verifier string) bool {
	switch method {
	case "", "S256":
		sum := sha256.Sum256([]byte(verifier))
		got := base64.RawURLEncoding.EncodeToString(sum[:])
		return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
	case "plain":
		return subtle.ConstantTimeCompare([]byte(verifier), []byte(challenge)) == 1
	default:
		return false
	}
}
