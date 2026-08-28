package core

// byok.go serves freerouter's BYOK (bring-your-own-key) surface (OpenRouter-parity epic #9):
// two tenant-authenticated endpoints that let a tenant register its OWN provider secret so
// its egress uses that credential (is_byok=true) instead of the operator's. The metering
// library already RESOLVES a per-tenant BYO key by walking the tenant tree (metering/
// credential.go) and flows is_byok to usage; this exposes the WRITE + a names-only listing
// through the meter.Provisioner seam. Product code holds no credential store — the secret
// lives in the metering library and materializes only at egress.
//
//   - POST /api/v1/byok — register (or replace) the caller's BYO secret for a vendor. Body
//     {vendor, key}. Returns success WITHOUT echoing the secret.
//   - GET  /api/v1/byok — list which VENDORS the caller has a BYO key for (names only).
//
// PATH CHOICE: OpenRouter exposes BYOK management at GET/POST /api/v1/byok with a body
// carrying {provider, key} (docs: use-cases/byok). freerouter MIRRORS the path exactly and
// names the field `vendor` to stay consistent with the rest of the codebase (catalog
// Endpoint.Vendor, metering Credential.Vendor all say "vendor"). OpenRouter's per-key
// allow-lists (allowed_models/…) are epic #8/#10 scope and are NOT part of this lane.
//
// C-19 — NO SECRET READ-BACK: neither endpoint ever returns a stored BYO secret. The POST
// response echoes only the vendor + is_byok marker; the GET returns vendor names + a boolean
// "configured" flag. The metering library exposes no BYO-secret read path at all, so this is
// structural, not a convention.

import (
	"encoding/json"
	"net/http"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// BYOKRequest is the body for POST /api/v1/byok. Vendor is the credential vendor slug (the
// catalog Endpoint.Vendor a model routes to); Key is the tenant's own provider secret. The
// secret is write-only from here on — it is never returned on any read path (C-19).
type BYOKRequest struct {
	Vendor string `json:"vendor"`
	Key    string `json:"key"`
}

// BYOKResponse is the POST result inside a `data` envelope. It carries the vendor and the
// is_byok marker (always true for a registered BYO key) — and DELIBERATELY never the secret.
type BYOKResponse struct {
	Data BYOKVendorStatus `json:"data"`
}

// BYOKListResponse is the GET result: the vendors the tenant has a BYO key for, names only.
type BYOKListResponse struct {
	Data []BYOKVendorStatus `json:"data"`
}

// BYOKVendorStatus reports that a vendor is BYOK-configured for the tenant. It carries the
// vendor NAME and boolean markers ONLY — never the secret (C-19). Configured is always true
// for a returned row (a listed/registered vendor has a key); IsBYOK mirrors that this custody
// is bring-your-own (a settled request through this vendor records is_byok=true).
type BYOKVendorStatus struct {
	Vendor     string `json:"vendor"`
	Configured bool   `json:"configured"`
	IsBYOK     bool   `json:"is_byok"`
}

// handleRegisterBYOK registers the caller's BYO provider secret for a vendor through the
// linked provisioner (→ metering library credential resolver). The caller's tenant is the one
// requireTenant already resolved; the secret is scoped to that account. The response confirms
// the vendor WITHOUT echoing the secret (C-19). Product code stores no credential of its own.
func handleRegisterBYOK(p frmeter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		var req BYOKRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid byok body")
			return
		}
		if req.Vendor == "" {
			writeAPIError(w, http.StatusBadRequest, "vendor is required")
			return
		}
		if req.Key == "" {
			writeAPIError(w, http.StatusBadRequest, "key is required")
			return
		}
		if err := p.RegisterBYOKey(r.Context(), t.AccountID(), req.Vendor, req.Key); err != nil {
			writeMeterError(w, err)
			return
		}
		// Echo the vendor + markers ONLY — never the secret (C-19).
		writeJSON(w, http.StatusCreated, BYOKResponse{Data: BYOKVendorStatus{
			Vendor:     req.Vendor,
			Configured: true,
			IsBYOK:     true,
		}})
	}
}

// handleListBYOK lists the vendors the caller has a BYO key registered for, read through the
// linked provisioner (→ metering library). It returns vendor NAMES ONLY — never a secret
// (C-19). The listing is scoped to the caller's own resolved account.
func handleListBYOK(p frmeter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		vendors, err := p.ListBYOVendors(r.Context(), t.AccountID())
		if err != nil {
			writeMeterError(w, err)
			return
		}
		items := make([]BYOKVendorStatus, 0, len(vendors))
		for _, v := range vendors {
			items = append(items, BYOKVendorStatus{Vendor: v, Configured: true, IsBYOK: true})
		}
		writeJSON(w, http.StatusOK, BYOKListResponse{Data: items})
	}
}
