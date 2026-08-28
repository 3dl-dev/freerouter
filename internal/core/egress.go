package core

import (
	"context"
	"errors"

	"github.com/3dl-dev/freerouter/internal/adapter"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// errEmbeddingsUnsupported is returned when an egress is opened against a provider whose adapter
// does not implement the optional adapter.EmbeddingsProvider capability. The router filters
// candidates by capability BEFORE reserving, so this is a defensive net (a clean 400 is served
// pre-reservation); reached here it is treated as a terminal, non-fallbackable error.
var errEmbeddingsUnsupported = errors.New("core: provider does not support embeddings")

// meteredEgress is the SOLE path from the router to a provider, and it cannot be
// constructed without a live Reservation. Because frmeter.Reservation is an OPAQUE handle
// whose only producer is Meter.Reserve — its fields are unexported in the linked library,
// so no freerouter code can fabricate one — the type system forbids reaching prov.Chat /
// prov.ChatStream before a reservation has been taken against the nested sub-wallet.
//
// That is freerouter's structural un-bypassability guarantee (contract CONTRACT-SEAM-2 /
// C-6): metering is not a policy the router must remember to apply on every branch; egress
// is gated behind a reservation handle the router is forced to hold. routing.go calls the
// provider ONLY through a meteredEgress, and a meteredEgress ONLY exists downstream of a
// successful Reserve.
type meteredEgress struct {
	m    frmeter.Meter
	res  frmeter.Reservation
	prov adapter.Provider
	// ctx carries the seam-resolved provider credential for THIS egress only, so the secret
	// materializes at the provider call and nowhere else (CONTRACT-CRED-1).
	ctx context.Context
}

// openEgress is the only constructor. Requiring a Reservation proves Reserve ran; injecting
// the resolved credential into the egress context confines the secret to the egress path.
func openEgress(ctx context.Context, m frmeter.Meter, res frmeter.Reservation, cred frmeter.Credential, prov adapter.Provider) meteredEgress {
	return meteredEgress{
		m:    m,
		res:  res,
		prov: prov,
		ctx:  adapter.WithProviderCredential(ctx, cred.Secret),
	}
}

// chat performs one non-streaming provider round-trip through the credential-bearing ctx.
func (e meteredEgress) chat(req adapter.ChatRequest) (adapter.ChatResponse, error) {
	return e.prov.Chat(e.ctx, req)
}

// stream performs a streaming round-trip under the caller's deadline ctx (derived from the
// egress ctx so it keeps the credential), invoking sink per normalized chunk.
func (e meteredEgress) stream(ctx context.Context, req adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	return e.prov.ChatStream(ctx, req, sink)
}

// embeddings performs one non-streaming provider embeddings round-trip through the
// credential-bearing ctx. It is reservation-gated exactly like chat: a meteredEgress cannot be
// constructed without the opaque frmeter.Reservation, so no embeddings egress can bypass the
// meter (the same C-6 structural guarantee). A provider that does not implement the optional
// EmbeddingsProvider capability yields errEmbeddingsUnsupported (defensive; the router pre-filters).
func (e meteredEgress) embeddings(req adapter.EmbeddingsRequest) (adapter.EmbeddingsResponse, error) {
	ep, ok := e.prov.(adapter.EmbeddingsProvider)
	if !ok {
		return adapter.EmbeddingsResponse{}, errEmbeddingsUnsupported
	}
	return ep.Embeddings(e.ctx, req)
}

// settle finalizes the reservation with the provider-reported usage: debits the actual
// cost and records the usage event into the linked meter's store. Uses the egress base ctx
// (not a stream deadline) so a settle still lands after a stream cap or client abort.
func (e meteredEgress) settle(u frmeter.Usage) (frmeter.SettledUsage, error) {
	return e.m.Settle(e.ctx, e.res, u)
}

// release fully refunds the reservation (provider error, zero tokens delivered).
func (e meteredEgress) release() { _ = e.m.Release(e.ctx, e.res) }

// generationID is the id the seam minted for THIS completion at Reserve time. It is
// echoed as the completion's `id` on the metered path (oracle: the completion id is the
// key for GET /generation?id=), so the client can read the just-run request's metered
// cost back out of the linked ledger (freerouter-1e4). freerouter neither mints nor stores
// it — it is the reservation's, relayed verbatim.
func (e meteredEgress) generationID() string { return e.res.GenerationID() }
