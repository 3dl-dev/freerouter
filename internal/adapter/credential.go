package adapter

import (
	"context"
	"net/http"
)

// Provider-credential injection at egress. The SECRET is never a field of any adapter
// type and never part of the request wire shape (boundary_test guards that). It is the
// in-repo meter's to resolve (contract.md §4, CONTRACT-CRED-1/3): the router calls
// Meter.Credential once, at egress, and hands the resolved secret to the adapter through
// the request context — so it materializes only for the duration of the outbound call and
// rides out per the vendor's declared Auth scheme. A keyless vendor (Scheme "none")
// ignores it. No adapter stores it; no read path returns it.

type credKey struct{}

// WithProviderCredential attaches the seam-resolved provider secret to ctx for one egress
// call. The router sets this immediately before invoking Chat/ChatStream; the adapter
// reads it via ProviderCredential and applies it with ApplyAuth. The secret is not the
// tenant's Bearer key — it is the upstream provider credential resolved by the meter.
func WithProviderCredential(ctx context.Context, secret string) context.Context {
	return context.WithValue(ctx, credKey{}, secret)
}

// ProviderCredential returns the provider secret injected for this egress call, if any.
// Adapters call it while building the outbound request. Absent (keyless / not routed
// through the seam) returns "", false.
func ProviderCredential(ctx context.Context) (string, bool) {
	s, ok := ctx.Value(credKey{}).(string)
	return s, ok && s != ""
}

// ApplyAuth applies a resolved provider secret to an outbound request per the vendor's
// declared Auth scheme (oracle §4). It is the single place a secret is written onto the
// wire, and it writes nothing when the secret is empty or the tier is keyless. Adapters
// call this at egress with the value from ProviderCredential.
func ApplyAuth(req *http.Request, a Auth, secret string) {
	if secret == "" {
		return
	}
	switch a.Scheme {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+secret)
	case "header":
		if a.HeaderName != "" {
			req.Header.Set(a.HeaderName, secret)
		}
	case "query":
		if a.QueryParam != "" {
			q := req.URL.Query()
			q.Set(a.QueryParam, secret)
			req.URL.RawQuery = q.Encode()
		}
	case "none":
		// Genuinely keyless tier — nothing is presented.
	}
}
