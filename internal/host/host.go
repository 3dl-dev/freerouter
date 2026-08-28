// Package host is the SEAM between freerouter's portable core handler (package
// core) and the concrete runtime it runs on. This is the whole point of the
// foundation: the gateway core is one host-agnostic http.Handler, and every host
// attaches through the thin Adapter interface below without the core knowing which
// host it is.
//
// Design contract (docs/dev/layout.md, docs/design/serverless-hosting.md §4):
//
//   - The core NEVER imports this package or any host SDK. Dependencies point one
//     way: host -> core.
//   - An Adapter owns ONLY host-edge concerns: how the http.Handler is bound to a
//     runtime (a TCP listen address, the Azure custom-handler port env var, a
//     future Lambda runtime loop). Request/response semantics, routing, and
//     streaming live in core and are identical on every host.
//   - Adding a host (e.g. AWS Lambda RESPONSE_STREAM, freerouter-2cb) means adding
//     ONE file implementing Adapter. It MUST NOT require touching core.
//   - No adapter may introduce in-process/session state — statelessness and
//     scale-to-zero are invariants (serverless-hosting.md §3).
package host

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"
)

// Adapter binds the portable core handler to a specific host runtime.
type Adapter interface {
	// Name is a stable host identifier for logs/diagnostics.
	Name() string
	// Serve runs h under this host's runtime, blocking until ctx is cancelled or
	// a fatal error occurs. The adapter owns the binding; h stays host-agnostic.
	Serve(ctx context.Context, h http.Handler) error
}

// serveHTTP is the shared net/http serving core used by every plain-server-style
// adapter (local/container/VM/k8s AND the Azure FC1 custom handler, which is itself
// just a net/http server on an injected port). It encodes the serverless streaming
// invariants inherited verbatim from forge (serverless-hosting.md §2):
//
//   - WriteTimeout is DISABLED (0): a server-level write timeout aborts long-lived
//     SSE streams mid-response. Per-request deadlines belong in the handler layer,
//     not here (forge/cmd/forge/main.go WriteTimeout=0 rationale).
//   - Graceful shutdown drains in-flight requests on ctx cancellation.
//
// These are HOST/server concerns and correctly live in the adapter layer, not in
// the portable core.
func serveHTTP(ctx context.Context, addr string, h http.Handler, name string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Disabled on purpose — see doc comment. SSE streams must not be capped
		// by a server write deadline.
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("%s: freerouter listening on %s", name, addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	}
}
