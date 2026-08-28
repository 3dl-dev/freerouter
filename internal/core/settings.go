package core

// settings.go serves freerouter's ACCOUNT SETTINGS surface (OpenRouter-parity epic #8):
// GET/PUT /api/v1/settings — an account's default provider routing preferences (the oracle
// request `provider` object applied as account defaults: order/only/ignore/sort/data_collection/…)
// plus a privacy / data-policy default. Both are PRODUCT preferences (routing policy + UX), stored
// in the injected ProductStore (products.go), NOT in the metering library.
//
// ROUTING EFFECT: the saved default provider prefs are threaded into the metered path (routing.go)
// so a chat that omits its own `provider` object routes per the account's saved defaults. That is
// the ONLY place settings touch routing, and it is applied MINIMALLY (a request's own prefs always
// win; the metering/fallback invariants are untouched).
//
// VALIDATION: PUT validates the provider object by handing it to the SAME parser a request's own
// `provider` uses (catalog.ParseProviderPrefs) — a malformed object is a 400, never silently
// stored — so a saved default can never desync from the request-time wire shape.

import (
	"encoding/json"
	"net/http"

	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/meter"
)

// settingsResponse mirrors the settings envelope {"data": <settings>}.
type settingsResponse struct {
	Data AccountSettings `json:"data"`
}

// handleGetSettings returns the caller's saved account settings (the zero value when none saved).
func handleGetSettings(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		s, err := products.GetSettings(r.Context(), t.AccountID())
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not read settings")
			return
		}
		writeJSON(w, http.StatusOK, settingsResponse{Data: s})
	}
}

// handlePutSettings replaces the caller's account settings. The provider object is validated with
// the request-time parser (malformed → 400) and data_collection is constrained to allow/deny.
func handlePutSettings(products ProductStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var s AccountSettings
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil && err.Error() != "EOF" {
			writeAPIError(w, http.StatusBadRequest, "invalid settings body")
			return
		}
		// Validate the default provider prefs against the SAME parser routing uses.
		if len(s.Provider) > 0 {
			if _, err := catalog.ParseProviderPrefs(s.Provider); err != nil {
				writeAPIError(w, http.StatusBadRequest, "malformed default provider preferences")
				return
			}
		}
		switch s.DataCollection {
		case "", "allow", "deny":
		default:
			writeAPIError(w, http.StatusBadRequest, "data_collection must be \"allow\" or \"deny\"")
			return
		}
		if err := products.PutSettings(r.Context(), t.AccountID(), s); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "could not save settings")
			return
		}
		writeJSON(w, http.StatusOK, settingsResponse{Data: s})
	}
}

// accountDefaultPrefs returns the effective account-default ProviderPrefs to apply to a metered
// request that carries NO `provider` object of its own, plus ok=false when there is no usable
// default (nil store, no saved settings, or an empty/malformed saved object). It is the seam the
// metered router (routing.go) calls; it reads the SAME product store the settings surface writes,
// and parses the saved default with the SAME parser a request's own prefs use — so a saved default
// behaves identically to inline prefs. A malformed saved object degrades to "no default" (ok=false)
// rather than failing the request: settings validation already rejected malformed input at PUT.
func accountDefaultPrefs(r *http.Request, products ProductStore, t meter.TenantRef) (catalog.ProviderPrefs, bool) {
	if products == nil {
		return catalog.ProviderPrefs{}, false
	}
	s, err := products.GetSettings(r.Context(), t.AccountID())
	if err != nil {
		return catalog.ProviderPrefs{}, false
	}
	if len(s.Provider) == 0 && s.DataCollection == "" {
		return catalog.ProviderPrefs{}, false
	}
	prefs, err := catalog.ParseProviderPrefs(s.Provider)
	if err != nil {
		return catalog.ProviderPrefs{}, false
	}
	// The convenience data-policy default folds into the effective prefs when the saved provider
	// object did not already set data_collection.
	if prefs.DataCollection == "" && s.DataCollection != "" {
		prefs.DataCollection = s.DataCollection
	}
	return prefs, true
}
