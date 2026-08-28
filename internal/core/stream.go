package core

// Web-app foundation: browser token-streaming PLUMBING. An authenticated page opens
// this SSE stream and receives events that carry the request's metering-library tenant context
// end-to-end (Bearer -> linked-meter Resolve -> TenantRef -> stream). It reuses the
// core flush-per-event SSE writer (sse.go) so the streaming seam is exercised with a
// real tenant from day one.
//
// SCOPE: this is plumbing, NOT the product. It is NOT the chat playground and NOT a
// usage/ledger read (freerouter-1e4): it emits only tenant-context frames, no chat
// content, no balance, no cost. The routing lane (freerouter-ffa) reuses this same
// authenticated-stream seam for real, metered token egress.

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/3dl-dev/freerouter/internal/meter"
)

// sessionStreamEvent is one tenant-context frame. Its `object` names it a freerouter
// session frame so a client never confuses it with an OpenAI chat.completion.chunk.
type sessionStreamEvent struct {
	Object          string `json:"object"`
	AccountID       string `json:"account_id"`
	ParentAccountID string `json:"parent_account_id"`
	Seq             int    `json:"seq"`
}

// handleTenantStream streams a short, bounded sequence of tenant-context frames over
// SSE, proving that the resolved tenant propagates through the streaming path and
// that each frame is flushed to the client as it is written.
func handleTenantStream(w http.ResponseWriter, r *http.Request) {
	t, ok := TenantFromContext(r.Context())
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, "no tenant in context")
		return
	}

	// C-18 coupling: a streaming request may never outlive the linked library's
	// reservation TTL, or the in-process reconciler would refund an in-flight
	// stream. The foundation stream is brief, but it still runs under the shared
	// ceiling so the deadline wiring exists before real token egress lands.
	ctx, cancel := context.WithTimeout(r.Context(), meter.StreamMaxDuration)
	defer cancel()

	sse, err := newSSEWriter(w)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "streaming unsupported by this host")
		return
	}

	emit := func(seq int) bool {
		b, _ := json.Marshal(sessionStreamEvent{
			Object:          "freerouter.session",
			AccountID:       t.AccountID(),
			ParentAccountID: t.ParentAccountID(),
			Seq:             seq,
		})
		return sse.writeData(string(b)) == nil
	}

	// A tiny bounded sequence is enough to prove incremental, flush-per-event
	// delivery carrying the tenant context. Real token streaming replaces the body.
	for seq := 0; seq < 3; seq++ {
		select {
		case <-ctx.Done():
			_ = sse.writeDone()
			return
		default:
		}
		if !emit(seq) {
			return // client gone; stop writing
		}
	}
	_ = sse.writeDone()
}
