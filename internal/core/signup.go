package core

// signup.go serves freerouter's SELF-SERVE MARKETPLACE ONBOARDING (freerouter-ecb):
// two write endpoints mirroring the OpenRouter oracle's signup + credits top-up UX
// (oracle §1.7 /keys provisioning, §2.5 credits/wallet top-up). Both delegate to the
// in-repo metering library through the meter.Provisioner seam — product code provisions NO
// tenant and holds NO balance; it relays the library's account minting and ledger credit.
//
//   - POST /api/v1/signup    — UNAUTHENTICATED. A new visitor self-provisions a nested
//     tenant + Bearer key. Returns the one-time key the SPA immediately signs in with.
//   - POST /api/v1/providers/signup — UNAUTHENTICATED, OPEN self-register (freerouter-6ff).
//     Mints a fresh PROVIDER-flagged tenant (SignupProvider) so a new participant can BECOME
//     a provider and reach the auth-gated onboarding surface (RequireProvider). Same envelope
//     as consumer signup; the only difference is the provider marker on the minted
//     metering-library tenant. Trust is enforced at PAYOUT (0.4), not at signup — see providerSignupAdmission.
//   - POST /api/v1/credits/topup — tenant-authenticated. Credits the resolved tenant's
//     sub-wallet with TEST funds (no real payment — that is a later, reserved milestone).
//
// Both are stateless: signup mints through the metering library's stores and returns; top-up
// re-resolves the Bearer key (requireTenant) and credits the resolved node. Product code
// stands up no usage/balance/tenant table (CONTRACT boundary).

import (
	"encoding/json"
	"net/http"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// SignupRequest is the optional body for POST /api/v1/signup. display_name is a human
// label for the new tenant; the metering library's store derives the account id. An empty/absent
// body provisions an unnamed tenant.
type SignupRequest struct {
	DisplayName string `json:"display_name"`
}

// SignupResponse returns the freshly provisioned tenant inside a `data` envelope
// (oracle key-object shape). api_key is the ONE-TIME plaintext forge key — returned
// once at mint, never stored by freerouter; the client signs in with it immediately.
type SignupResponse struct {
	Data SignupData `json:"data"`
}

// SignupData carries the minted tenant identity + key.
type SignupData struct {
	AccountID       string `json:"account_id"`
	ParentAccountID string `json:"parent_account_id"`
	APIKey          string `json:"api_key"`
}

// handleSignup provisions a new nested tenant + key through the linked provisioner.
// It is unauthenticated by design (a new visitor holds no key). The response carries
// the one-time key; the SPA signs in with it on the next request.
func handleSignup(p frmeter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req SignupRequest
		if r.Body != nil {
			// A missing/empty body is fine (unnamed tenant); only a malformed body is a 400.
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
				writeAPIError(w, http.StatusBadRequest, "invalid signup body")
				return
			}
		}
		res, err := p.Signup(r.Context(), req.DisplayName)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not provision tenant")
			return
		}
		writeJSON(w, http.StatusCreated, SignupResponse{Data: SignupData{
			AccountID:       res.AccountID,
			ParentAccountID: res.ParentAccountID,
			APIKey:          res.Bearer,
		}})
	}
}

// providerSignupAdmission is the SINGLE swappable mint gate for becoming a provider
// (freerouter-6ff, the operator-flagged product decision). TODAY it is OPEN self-register
// (the DEFAULT): anyone may become a provider — trust is enforced at PAYOUT (the reserved
// 0.4 disbursement rail), NOT at signup. Flipping the marketplace to operator-approved is a
// one-function change: replace this body with an approval/allowlist/authenticated-operator
// check and return (false, reason) to refuse. No other code path mints a provider, so this
// is the only place admission is decided. It never provisions — it only ADMITS; the mint is
// Provisioner.SignupProvider, kept distinct so the gate and the tenancy write stay separable.
func providerSignupAdmission(_ *http.Request) (ok bool, reason string) {
	return true, ""
}

// handleProviderSignup mints a fresh PROVIDER-flagged tenant + key through the linked
// provisioner (SignupProvider), gated by providerSignupAdmission (open self-register today).
// It is unauthenticated by design — a new participant becoming a provider holds no key — and
// returns the same one-time-key envelope as consumer signup; the SPA signs in with the key,
// and the minted tenant's provider marker (IsProvider) then lets it pass RequireProvider on
// the onboarding surface. Product code stands up no provider table: provider-ness is the
// metering-library tenant's OWN marker (two-sided-supply §3.1 / §4.2 step 1).
func handleProviderSignup(p frmeter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, reason := providerSignupAdmission(r); !ok {
			if reason == "" {
				reason = "provider registration is not open"
			}
			writeAPIError(w, http.StatusForbidden, reason)
			return
		}
		var req SignupRequest
		if r.Body != nil {
			// A missing/empty body is fine (unnamed provider tenant); only a malformed body is a 400.
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err.Error() != "EOF" {
				writeAPIError(w, http.StatusBadRequest, "invalid signup body")
				return
			}
		}
		res, err := p.SignupProvider(r.Context(), req.DisplayName)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not provision provider tenant")
			return
		}
		writeJSON(w, http.StatusCreated, SignupResponse{Data: SignupData{
			AccountID:       res.AccountID,
			ParentAccountID: res.ParentAccountID,
			APIKey:          res.Bearer,
		}})
	}
}

// TopUpRequest is the body for POST /api/v1/credits/topup. amount_usd is the TEST
// funds to credit (USD). No payment token — this milestone credits test funds only.
type TopUpRequest struct {
	AmountUSD float64 `json:"amount_usd"`
}

// handleTopUp credits the resolved tenant's sub-wallet with TEST funds through the
// linked provisioner and returns the new balance in the same `data`/credits envelope
// GET /credits uses, so the client refreshes its wallet from one shape. The number
// comes from the linked ledger — freerouter computes none of it.
func handleTopUp(p frmeter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var req TopUpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid top-up body")
			return
		}
		if req.AmountUSD <= 0 {
			writeAPIError(w, http.StatusBadRequest, "amount_usd must be positive")
			return
		}
		amountMicro := int64(req.AmountUSD * 1_000_000)
		if amountMicro <= 0 {
			writeAPIError(w, http.StatusBadRequest, "amount_usd too small to credit")
			return
		}
		bal, err := p.TopUp(r.Context(), t, amountMicro)
		if err != nil {
			writeMeterError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, CreditsResponse{Data: CreditsData{
			TotalCredits:     microToUSD(bal.BalanceMicro),
			BalanceMicro:     bal.BalanceMicro,
			BillingAccountID: bal.BillingAccountID,
			Pools:            bal.Pools,
		}})
	}
}
