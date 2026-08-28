package core_test

// Ground-source integration test for the self-serve onboarding routes (freerouter-ecb):
// POST /api/v1/signup provisions a nested tenant + key through the in-repo metering dev
// harness (nothing mocked at the meter boundary), the minted key signs in and reads an
// empty wallet, POST /api/v1/credits/topup credits TEST funds to the linked ledger, and
// GET /api/v1/credits reads the credited balance back. Asserts the full onboarding loop
// over a real gateway + real linked meter — no freerouter tenant table, no real payment.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// newOnboardingServer wires a gateway with the linked meter AND a self-serve provisioner
// over the same in-memory dev harness — the real signup + top-up surface.
func newOnboardingServer(t *testing.T) *httptest.Server {
	t.Helper()
	d := bootMeter(t) // op-root → team-a → dev-1 seeded; also serves as the signup parent
	p := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: p}))
	t.Cleanup(srv.Close)
	return srv
}

func postJSON(t *testing.T, srv *httptest.Server, path, bearer string, body any) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

// TestSelfServeOnboardingLoop — signup → sign in → empty wallet → top-up → credited
// wallet, all through the real gateway and linked meter.
func TestSelfServeOnboardingLoop(t *testing.T) {
	srv := newOnboardingServer(t)

	// 1. A new visitor self-provisions a tenant + key (unauthenticated).
	resp := postJSON(t, srv, "/api/v1/signup", "", core.SignupRequest{DisplayName: "New Co"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("signup status = %d, want 201", resp.StatusCode)
	}
	var signup core.SignupResponse
	if err := json.NewDecoder(resp.Body).Decode(&signup); err != nil {
		t.Fatalf("decode signup: %v", err)
	}
	resp.Body.Close()
	key := signup.Data.APIKey
	if key == "" || signup.Data.AccountID == "" {
		t.Fatalf("signup returned empty key/account: %+v", signup.Data)
	}
	if signup.Data.ParentAccountID != "op-root" {
		t.Fatalf("parent = %q, want op-root", signup.Data.ParentAccountID)
	}

	// 2. The minted key resolves through the linked meter (real sign-in).
	sess := get(t, srv, "/api/v1/session", key)
	if sess.StatusCode != http.StatusOK {
		t.Fatalf("session status = %d, want 200 for the minted key", sess.StatusCode)
	}
	var id core.SessionIdentity
	_ = json.NewDecoder(sess.Body).Decode(&id)
	sess.Body.Close()
	if !id.Authenticated || id.AccountID != signup.Data.AccountID {
		t.Fatalf("session identity = %+v, want authenticated %q", id, signup.Data.AccountID)
	}

	// 3. The fresh wallet reads empty via GET /credits (from the linked ledger).
	if got := readCredits(t, srv, key); got != 0 {
		t.Fatalf("fresh balance = %v, want 0", got)
	}

	// 4. Top up TEST funds; the response carries the credited balance from the ledger.
	tu := postJSON(t, srv, "/api/v1/credits/topup", key, core.TopUpRequest{AmountUSD: 5})
	if tu.StatusCode != http.StatusOK {
		t.Fatalf("top-up status = %d, want 200", tu.StatusCode)
	}
	var credited core.CreditsResponse
	if err := json.NewDecoder(tu.Body).Decode(&credited); err != nil {
		t.Fatalf("decode top-up: %v", err)
	}
	tu.Body.Close()
	if credited.Data.TotalCredits != 5.0 {
		t.Fatalf("balance after top-up = %v, want 5.0", credited.Data.TotalCredits)
	}
	if credited.Data.BillingAccountID != signup.Data.AccountID {
		t.Fatalf("credited terminus = %q, want the tenant's own account %q", credited.Data.BillingAccountID, signup.Data.AccountID)
	}

	// 5. GET /credits reads the same credited balance straight from the ledger.
	if got := readCredits(t, srv, key); got != 5.0 {
		t.Fatalf("balance via GET /credits = %v, want 5.0", got)
	}
}

// TestProviderSignupMintsProviderTenant — the become-a-provider path (freerouter-6ff):
// POST /api/v1/providers/signup is UNAUTHENTICATED (open self-register) and mints a tenant
// for which IsProvider is TRUE, reachable end-to-end through the real gateway + linked meter.
// The minted key signs in and the session reports is_provider=true (the SAME marker
// RequireProvider enforces), so the tenant can now onboard — while a consumer signup is NOT a
// provider. freerouter stands up no provider table; the marker is the metering-library tenant's own.
func TestProviderSignupMintsProviderTenant(t *testing.T) {
	srv := newOnboardingServer(t)

	// 1. A new visitor becomes a provider (unauthenticated, open self-register).
	resp := postJSON(t, srv, "/api/v1/providers/signup", "", core.SignupRequest{DisplayName: "Acme Inference"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("provider signup status = %d, want 201", resp.StatusCode)
	}
	var signup core.SignupResponse
	if err := json.NewDecoder(resp.Body).Decode(&signup); err != nil {
		t.Fatalf("decode provider signup: %v", err)
	}
	resp.Body.Close()
	key := signup.Data.APIKey
	if key == "" || signup.Data.AccountID == "" {
		t.Fatalf("provider signup returned empty key/account: %+v", signup.Data)
	}
	if signup.Data.ParentAccountID != "op-root" {
		t.Fatalf("parent = %q, want op-root", signup.Data.ParentAccountID)
	}

	// 2. The minted key resolves AND the session reports the provider marker (is_provider).
	sess := get(t, srv, "/api/v1/session", key)
	if sess.StatusCode != http.StatusOK {
		t.Fatalf("session status = %d, want 200 for the minted provider key", sess.StatusCode)
	}
	var id core.SessionIdentity
	_ = json.NewDecoder(sess.Body).Decode(&id)
	sess.Body.Close()
	if !id.Authenticated || id.AccountID != signup.Data.AccountID {
		t.Fatalf("session identity = %+v, want authenticated %q", id, signup.Data.AccountID)
	}
	if !id.IsProvider {
		t.Fatalf("is_provider = false for a provider-signed-up tenant %q, want true", id.AccountID)
	}

	// 3. Contrast: a plain consumer signup is NOT a provider (same server, same seam).
	cResp := postJSON(t, srv, "/api/v1/signup", "", core.SignupRequest{DisplayName: "Buyer Co"})
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("consumer signup status = %d, want 201", cResp.StatusCode)
	}
	var consumer core.SignupResponse
	_ = json.NewDecoder(cResp.Body).Decode(&consumer)
	cResp.Body.Close()
	cSess := get(t, srv, "/api/v1/session", consumer.Data.APIKey)
	var cID core.SessionIdentity
	_ = json.NewDecoder(cSess.Body).Decode(&cID)
	cSess.Body.Close()
	if cID.IsProvider {
		t.Fatalf("consumer signup tenant %q reported is_provider=true, want false", cID.AccountID)
	}
}

// TestProviderSignupRoutesAbsentWithoutProvisioner — the become-a-provider route is not
// mounted when no Provisioner is wired (a read-only gateway self-serves no accounts).
func TestProviderSignupRoutesAbsentWithoutProvisioner(t *testing.T) {
	d := bootMeter(t)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/providers/signup", "", core.SignupRequest{})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("provider signup status = %d, want 404 (route absent without a provisioner)", resp.StatusCode)
	}
}

// TestTopUpRejectsBadInput — an unauthenticated top-up is 401; a non-positive amount is 400.
func TestTopUpRejectsBadInput(t *testing.T) {
	srv := newOnboardingServer(t)

	t.Run("unauthenticated", func(t *testing.T) {
		resp := postJSON(t, srv, "/api/v1/credits/topup", "", core.TopUpRequest{AmountUSD: 5})
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("non-positive amount", func(t *testing.T) {
		resp := postJSON(t, srv, "/api/v1/credits/topup", validKey, core.TopUpRequest{AmountUSD: 0})
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
	})
}

// TestOnboardingRoutesAbsentWithoutProvisioner — signup/top-up are not mounted when no
// Provisioner is wired, even with a meter (a read-only gateway does not self-serve).
func TestOnboardingRoutesAbsentWithoutProvisioner(t *testing.T) {
	d := bootMeter(t)
	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/signup", "", core.SignupRequest{})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("signup status = %d, want 404 (route absent without a provisioner)", resp.StatusCode)
	}
}

func readCredits(t *testing.T, srv *httptest.Server, key string) float64 {
	t.Helper()
	resp := get(t, srv, "/api/v1/credits", key)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("credits status = %d, want 200", resp.StatusCode)
	}
	var c core.CreditsResponse
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		t.Fatalf("decode credits: %v", err)
	}
	return c.Data.TotalCredits
}
