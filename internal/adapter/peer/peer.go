// Package peer is the STATELESS adapter.Provider shim for a federated peer catalog entry
// (vendor=peer:<pubkey>, internal/peer.VendorSlug — freerouter-74a). It is a thin wrapper:
// it holds the peer's descriptor + normalized model list (exactly what
// internal/peer/ad.go's Ad.ToDescriptorSubmission adapts a signed nostr peer-ad into) and
// delegates ALL transport/connection/stream mechanics to internal/peer.Transport.
//
// BOUNDARY (identical to every adapter, internal/adapter/adapter.go): this package stands
// up NO storage and computes no cost. It carries no settlement/tenant/ledger field. Per the
// reviewed federation design (docs/design/federation-settlement.md R2): "Peer settlement
// lives in internal/peer/, NOT in the adapter — adapters stay stateless
// (internal/adapter/adapter.go:26-27); the peer adapter's ChatStream is a thin wrapper into
// internal/peer/." freerouter-971 (per-chunk EIP-3009 voucher settlement) will extend
// internal/peer.Transport's sink, never this package.
package peer

import (
	"context"
	"net/http"

	"github.com/3dl-dev/freerouter/internal/adapter"
	ipeer "github.com/3dl-dev/freerouter/internal/peer"
)

// Adapter is the descriptor-driven, stateless peer adapter.Provider. Desc is the peer's
// ProviderDescriptor (BaseURL, ChatCompletionsPath, Auth — the SAME shape ad.go already
// produces); ModelList is the peer's inline model catalog (a nostr peer ad is always
// static/single-model discovery, ad.go DiscoveryStatic); Transport does the actual wire
// work. It holds no vendor-specific code and no metering/tenant/balance state.
type Adapter struct {
	Desc      adapter.ProviderDescriptor
	ModelList []adapter.Model
	Transport *ipeer.Transport
}

// New builds a peer adapter from a descriptor and its inline model list. httpClient is
// optional (nil defaults to http.DefaultClient, applied inside internal/peer.Transport).
func New(desc adapter.ProviderDescriptor, models []adapter.Model, httpClient *http.Client) *Adapter {
	return &Adapter{
		Desc:      desc,
		ModelList: models,
		Transport: ipeer.NewTransport(httpClient),
	}
}

// Descriptor returns the peer's descriptor verbatim. No secret — a nostr peer ad's
// Auth.Scheme is always "none" (internal/peer/ad.go).
func (a *Adapter) Descriptor() adapter.ProviderDescriptor { return a.Desc }

// Models returns the peer's inline model list, oracle-shaped already (ad.go builds it that
// way). A federated peer never needs live discovery: the nostr ad IS the model list.
func (a *Adapter) Models(_ context.Context) ([]adapter.Model, error) {
	return append([]adapter.Model(nil), a.ModelList...), nil
}

// Chat delegates the non-streaming round trip to internal/peer.Transport. It computes no
// cost — the returned usage holds relayed token counts only.
func (a *Adapter) Chat(ctx context.Context, req adapter.ChatRequest) (adapter.ChatResponse, error) {
	return a.Transport.Chat(ctx, a.Desc, req)
}

// ChatStream delegates the streaming round trip to internal/peer.Transport, which invokes
// sink per normalized chunk as it arrives. This adapter adds nothing of its own to the
// stream — no buffering, no settlement gating (that is freerouter-971, entirely inside
// internal/peer.Transport's sink wrapping).
func (a *Adapter) ChatStream(ctx context.Context, req adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	return a.Transport.ChatStream(ctx, a.Desc, req, sink)
}

// Compile-time proof the peer adapter satisfies the contract — the same assertion every
// adapter carries.
var _ adapter.Provider = (*Adapter)(nil)
