package host

import (
	"context"
	"net/http"
)

// LocalAdapter serves the core handler as an ordinary net/http server on a fixed
// address. This is the TRIVIAL DEFAULT host — it covers local dev, containers, k8s,
// and VMs unchanged, because the gateway is just a self-contained binary listening
// on a TCP port (serverless-hosting.md §4). No host SDK, no special runtime.
type LocalAdapter struct {
	// Addr is the TCP listen address, e.g. ":8080".
	Addr string
}

// Name identifies this adapter.
func (a LocalAdapter) Name() string { return "local" }

// Serve runs the handler on a.Addr until ctx is cancelled.
func (a LocalAdapter) Serve(ctx context.Context, h http.Handler) error {
	addr := a.Addr
	if addr == "" {
		addr = ":8080"
	}
	return serveHTTP(ctx, addr, h, a.Name())
}
