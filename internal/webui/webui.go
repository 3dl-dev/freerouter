// Package webui serves the built SPA (vite build output) single-origin alongside the
// gateway API, so a browser (or the Playwright e2e harness) makes plain relative fetches
// with no CORS or dev-proxy in the loop. It is the shared handler behind both cmd/e2egateway
// (freerouter-830) and cmd/freerouter (freerouter-04a): real static assets are served from
// distDir, API paths are passed through to the wrapped handler, and everything else falls
// back to index.html so the client-side router serves on any non-asset path.
package webui

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Composite serves the built SPA single-origin in front of the gateway API. The split is by
// INTENT, not by an enumerated route list:
//
//  1. A real built asset at the request path serves itself (JS/CSS/images/…).
//  2. Otherwise, a browser NAVIGATION — a GET that accepts text/html and matched no asset —
//     gets the SPA entrypoint (index.html), so the client-side router renders any deep link.
//  3. EVERYTHING ELSE goes to the API: API clients (which send a non-HTML Accept such as
//     application/json or */*), every non-GET method, and SSE streams. This is what makes
//     the WHOLE OpenAI surface reachable — /v1/…, /api/v1/…, AND the bare /chat/completions,
//     /completions, /responses, /embeddings, /models, … — without listing each route here.
//
// The old split (only /health, /healthz, /api/* → API; all else → SPA) sent the OpenAI-standard
// /v1/* and bare routes to the SPA — an OpenAI client GETting /v1/models got index.html. Intent
// routing fixes that: a real client never sends Accept: text/html, so it always reaches the API,
// while a human's browser tab still deep-links into the SPA. Shared by cmd/e2egateway + cmd/freerouter.
func Composite(api http.Handler, distDir string) http.Handler {
	files := http.FileServer(http.Dir(distDir))
	index := filepath.Join(distDir, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if clean := filepath.Clean(r.URL.Path); clean != "/" && clean != "." {
			if fi, err := os.Stat(filepath.Join(distDir, clean)); err == nil && !fi.IsDir() {
				files.ServeHTTP(w, r)
				return
			}
		}
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.ServeFile(w, r, index)
			return
		}
		api.ServeHTTP(w, r)
	})
}

// HasDist reports whether distDir looks like a built SPA bundle — specifically, whether
// distDir/index.html exists. Callers use this to decide whether to mount Composite at all:
// an absent/empty dist dir means "API-only", not an error, so a prod binary built without
// the SPA staged still boots clean.
func HasDist(distDir string) bool {
	info, err := os.Stat(filepath.Join(distDir, "index.html"))
	return err == nil && !info.IsDir()
}
