package core

// Web-app foundation: STATELESS tenant auth for the gateway. A Bearer key is
// resolved to a metering-library tenant on EVERY request through the in-repo meter seam
// (meter.Meter.Resolve); the resolved tenant is carried in the request context for
// the duration of that request only. freerouter holds NO session store, NO key
// table, NO tenant table — the in-repo metering library is the sole resolver of
// key -> tenant -> sub-wallet (contract CONTRACT-AUTH-1..3, C-1/C-2).

import (
	"context"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/meter"
)

// ctxKey is an unexported context key type so no other package can collide with or
// forge the tenant value.
type ctxKey int

const tenantCtxKey ctxKey = iota

// TenantFromContext returns the tenant resolved by requireTenant for this request.
// ok is false on any unauthenticated code path (defense in depth — authenticated
// handlers are only ever reached through requireTenant, which guarantees presence).
func TenantFromContext(ctx context.Context) (meter.TenantRef, bool) {
	t, ok := ctx.Value(tenantCtxKey).(meter.TenantRef)
	return t, ok
}

// withTenant returns a child context carrying the resolved tenant. Exported-free:
// only requireTenant sets it, so a handler cannot fabricate a tenant.
func withTenant(ctx context.Context, t meter.TenantRef) context.Context {
	return context.WithValue(ctx, tenantCtxKey, t)
}

// bearerToken extracts the opaque Bearer credential (oracle §1.1, MIRROR). The
// token is treated as opaque: freerouter never parses, stores, or validates its
// shape — it hands it straight to the linked resolver.
func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		if tok := strings.TrimSpace(h[len(prefix):]); tok != "" {
			return tok, true
		}
	}
	return "", false
}

// requireTenant is the stateless auth middleware. It pulls the Bearer key, resolves
// it through the linked meter (a function call into the in-repo metering library, not a service hop), and
// on success injects the tenant into the request context before calling next. A
// missing/malformed header is a local 401 (no key to resolve); a resolver rejection
// is surfaced with the meter's own oracle-mirrored status (401 for unknown/revoked)
// — freerouter adjudicates nothing with a local table (C-2).
func requireTenant(m meter.Meter, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := bearerToken(r)
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "missing or malformed Authorization: Bearer <key>")
			return
		}
		tenant, err := m.Resolve(r.Context(), tok)
		if err != nil {
			status := meter.HTTPStatus(err)
			if status < 400 {
				status = http.StatusUnauthorized
			}
			writeAPIError(w, status, "invalid or revoked API key")
			return
		}
		next(w, r.WithContext(withTenant(r.Context(), tenant)))
	}
}

// RequireProvider gates a SUPPLY-SIDE, catalog-mutating endpoint (the provider-onboard
// surface) to provider-flagged tenants. It COMPOSES requireTenant — Bearer → tenant via
// the linked meter, a local 401 for a missing/malformed key and the meter's
// oracle-mirrored status (401) for an unknown/revoked one — with a provider-marker check
// read back through the Provisioner seam. A resolved tenant that is NOT a provider (or a
// nil provisioner) is a 403 and next NEVER runs, so a non-provider's request cannot reach
// the onboarding service and the shared catalog is never mutated (freerouter-b71). This
// stands up no provider table: provider-ness is the metering-library tenant's OWN marker, resolved via
// Provisioner.IsProvider on the TenantRef requireTenant already produced (C-1/C-2).
func RequireProvider(m meter.Meter, prov meter.Provisioner, next http.HandlerFunc) http.HandlerFunc {
	return requireTenant(m, func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			// Defense in depth: requireTenant guarantees a tenant before calling next.
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		if prov == nil || !resolveIsProvider(r.Context(), prov, t) {
			writeAPIError(w, http.StatusForbidden, "provider onboarding is restricted to provider accounts")
			return
		}
		next(w, r)
	})
}

// resolveIsProvider reads the provider marker off the resolved tenant through the seam.
// Any resolver error is treated as "not a provider" (FAIL CLOSED) — the gate never opens
// the catalog-mutating surface on an ambiguous answer.
func resolveIsProvider(ctx context.Context, prov meter.Provisioner, t meter.TenantRef) bool {
	ok, err := prov.IsProvider(ctx, t)
	return err == nil && ok
}

// handleSession is the authenticated identity route the SPA hits after sign-in to
// confirm its key resolves to a tenant. STATELESS: it echoes the freshly resolved
// tenant identity from the linked meter — it reads NO stored session and NO
// usage/balance (those seam reads are the Usage view, freerouter-1e4). It also reports
// whether the tenant is a supply-side PROVIDER (read back through the Provisioner seam,
// the SAME marker RequireProvider enforces), so the SPA can hide the catalog-mutating
// onboarding surface from a non-provider (freerouter-b71). prov may be nil (a read-only
// gateway with no provisioner); the tenant is then reported as a non-provider.
func handleSession(prov meter.Provisioner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := TenantFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		writeJSON(w, http.StatusOK, SessionIdentity{
			Authenticated:   true,
			AccountID:       t.AccountID(),
			ParentAccountID: t.ParentAccountID(),
			IsProvider:      prov != nil && resolveIsProvider(r.Context(), prov, t),
		})
	}
}

// SessionIdentity is the stateless identity envelope returned by GET
// /api/v1/session. It carries only the resolved tenant node's identity + the provider
// marker — never a balance, usage, or ledger figure (those belong to the linked meter's
// read surface consumed by the Usage view, not this foundation route).
type SessionIdentity struct {
	Authenticated   bool   `json:"authenticated"`
	AccountID       string `json:"account_id"`
	ParentAccountID string `json:"parent_account_id"`
	// IsProvider is the supply-side marker read off the metering-library tenant through the seam —
	// true when this account may onboard providers. The SPA uses it to hide the onboarding
	// surface; the server-side RequireProvider gate is the actual authority.
	IsProvider bool `json:"is_provider"`
}
