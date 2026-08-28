// Package gateway — peer_serve.go mounts internal/peer/serve (freerouter-mount /
// federation-seller-serve §3, S5) into the gateway. This is the SELLER side of federated
// inference: this instance accepts an inbound completion request from a stranger peer
// buyer, authenticates it via serve's signed request envelope, structurally admits it
// (serve.Guard's guard-4 self-ownership + cross-stream exposure ceiling), and — ONLY on a
// passing admission — streams the completion through THIS instance's OWN catalog +
// metered egress, on the UNCHANGED Reserve/Settle seam (core/egress.go's structural
// un-bypassability pattern, replicated here against the seam's public Meter interface
// since core's meteredEgress is unexported product-internal wiring). The peer buyer pays
// per-chunk in incoming EIP-3009 vouchers (serve.Server's inverted withhold-gate); this
// instance pays its OWN upstream vendor normally, exactly like any other consumer request
// — routeMetered/requireTenant (Bearer→tenant) is never bent for a peer, which carries no
// tenant Bearer at all.
//
// Zero metering/ change: every money-moving call here is the SAME frmeter.Meter seam
// method (Reserve/Credential/Settle/Release) internal/core/routing.go already calls, and
// the peer credit leg is the existing peer.CreditSellerPeerEarning primitive.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
	frmeter "github.com/3dl-dev/freerouter/internal/meter"
	"github.com/3dl-dev/freerouter/internal/peer"
	"github.com/3dl-dev/freerouter/internal/peer/serve"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// PeerServeFundingMicro is the TEST-funds credit the dedicated peer-serve settlement tenant
// is seeded with, mirroring ProbeFundingMicro's rationale: it is what Reserve/Settle debits
// as THIS instance fronts its own upstream vendor cost serving federated peers, in-repo
// metering-ledger TEST credits (the dev provisioner touches no payment processor). A real
// deployment topping this sub-wallet up from cleared voucher redemptions (CreditSellerPeerEarning)
// is a follow-on concern — B2 only needs the tenant funded enough to prove the mount reachable.
const PeerServeFundingMicro = 1_000_000_000 // $1,000 of test funds

// PeerServeConfig configures the federated seller-serve mount. Enabled=false (the zero
// value) leaves POST /v1/peer/chat/completions mounted but degraded to a clean 503,
// exactly like the onboarding mounts when their prerequisites are absent.
type PeerServeConfig struct {
	// Enabled turns the mount on. False (default) → clean 503, no upstream reachable.
	Enabled bool
	// Payout is this seller instance's on-chain payout address (voucher `to`).
	Payout common.Address
	// Domain is this instance's EIP-3009 settlement mode (EIP-712 domain / chain).
	Domain peer.EIP3009Domain
	// PriceMicro is the agreed µUSD owed per completion token.
	PriceMicro int64
	// Window is K: require a covering voucher every K tokens. <=0 → serve.Server defaults to 1.
	Window int
	// Timeout bounds how long a window's voucher is awaited before halting upstream.
	// <=0 → serve.Server defaults to 5s.
	Timeout time.Duration
	// Testnet gates guard-4 (serve.Guard.Testnet): in testnet-settlement mode a
	// non-allowlisted peer is refused before any upstream call.
	Testnet bool
	// Allowlist is the operator's per-instance "who is me" set of peer pubkeys (federation
	// seller-serve §2a). Nil/empty in testnet mode means the seller serves NOBODY.
	Allowlist map[string]bool
	// MaxConcurrentPerPeer caps simultaneous streams from one peer. <=0 → Guard defaults to 1.
	MaxConcurrentPerPeer int
	// CeilingMicroPerPeer is the rolling at-risk vendor-spend ceiling per peer (µUSD).
	// <=0 disables the ceiling (concurrency cap still applies).
	CeilingMicroPerPeer int64
	// CleanHistory relaxes the ceiling for a peer with a clean on-chain redeem history.
	// Nil → never relaxed (the conservative default).
	CleanHistory func(pubkeyHex string) bool
	// Redeemer submits a verified voucher on-chain. Nil (default) exercises the gate/credit
	// logic without a chain — the always-green default this item keeps; the real chain is B3.
	Redeemer peer.Redeemer
	// WalletBook resolves a verified request pubkey to its bound settlement wallet. Nil →
	// buildPeerServeMount builds an empty serve.MemWalletBook and binds every ad in Ads.
	WalletBook serve.WalletBook
	// Ads are verified peer ads (nostr Events) to Bind into the built-in MemWalletBook at
	// boot when WalletBook is nil — operator-known peers (e.g. the operator's own other
	// instances) whose pubkey↔wallet binding this instance already trusts. A bind failure
	// is logged and skipped (non-fatal); the gateway boots unaffected.
	Ads []peer.Event
	// ReplaySkew is the envelope verifier's clock-skew tolerance. <=0 → serve.Verifier
	// defaults to 30s.
	ReplaySkew time.Duration
	// Replay is the envelope nonce-replay guard. Nil → an in-memory serve.MemReplayGuard
	// sized off ReplaySkew (or its default).
	Replay serve.ReplayGuard
	// Now overrides the wall clock (serve.Server.Now / serve.Verifier.Now) — test injection
	// for deterministic voucher/envelope freshness checks. Nil → time.Now.
	Now func() time.Time
}

// buildPeerServeMount constructs the peer-serve HTTP handler. When cfg.PeerServe.Enabled is
// false it returns a clean 503 handler and the rest of the gateway is unaffected — the
// federated-serve surface is optional, never a boot dependency. When enabled it mints and
// funds a dedicated settlement tenant (mirroring newProbeTenant's pattern) whose sub-wallet
// fronts THIS instance's own upstream vendor cost for every admitted peer stream.
func buildPeerServeMount(ctx context.Context, cfg Config, rt *metering.Runtime, prov *provision.DevProvisioner, cat *catalog.Catalog, operatorRoot string) (http.HandlerFunc, error) {
	psc := cfg.PeerServe
	if !psc.Enabled {
		return disabledPeerServeHandler("peer-serve unavailable: federated seller-serve is not configured on this instance"), nil
	}

	tenant, err := newPeerServeTenant(ctx, rt, prov)
	if err != nil {
		return nil, fmt.Errorf("gateway: provision peer-serve settlement tenant: %w", err)
	}

	guard := &serve.Guard{
		Testnet:              psc.Testnet,
		Allowlist:            psc.Allowlist,
		MaxConcurrentPerPeer: psc.MaxConcurrentPerPeer,
		CeilingMicroPerPeer:  psc.CeilingMicroPerPeer,
		CleanHistory:         psc.CleanHistory,
	}

	walletBook := psc.WalletBook
	if walletBook == nil {
		mwb := serve.NewMemWalletBook()
		for _, ev := range psc.Ads {
			if err := mwb.Bind(ev); err != nil {
				logPeerServe("bind operator ad pubkey %s: %v", ev.PubKey, err)
				continue
			}
		}
		walletBook = mwb
	}

	replaySkew := psc.ReplaySkew
	if replaySkew <= 0 {
		replaySkew = 30 * time.Second
	}
	replay := psc.Replay
	if replay == nil {
		replay = serve.NewMemReplayGuard(2 * replaySkew)
	}
	verifier := serve.Verifier{Skew: replaySkew, Replay: replay, Now: psc.Now}

	price := psc.PriceMicro
	if price < 0 {
		price = 0
	}
	srv := &serve.Server{
		Payout:   psc.Payout,
		Domain:   psc.Domain,
		Price:    big.NewInt(price),
		Window:   psc.Window,
		Timeout:  psc.Timeout,
		Redeemer: psc.Redeemer,
		Now:      psc.Now,
		Credit: func(cctx context.Context, buyerPubkeyHex string, amountMicro int64) error {
			return peer.CreditSellerPeerEarning(cctx, prov, operatorRoot, buyerPubkeyHex, amountMicro)
		},
	}

	ps := &peerServeMount{
		meter:      rt.Meter,
		cat:        cat,
		tenant:     tenant,
		guard:      guard,
		server:     srv,
		verifier:   verifier,
		walletBook: walletBook,
		window:     windowOf(psc.Window),
		priceMicro: price,
	}
	return ps.handle, nil
}

// windowOf mirrors serve.Server's unexported window() default (K defaults to 1) so the
// mount can size Guard.Admit's firstWindowMicro identically to what ServeStream will front.
func windowOf(k int) int {
	if k > 0 {
		return k
	}
	return 1
}

// newPeerServeTenant provisions and funds the dedicated settlement tenant that fronts this
// instance's own upstream vendor cost for admitted peer streams — the SAME
// signup→resolve→top-up sequence newProbeTenant already uses, through the linked metering
// library's stores only (freerouter mints no tenant of its own).
func newPeerServeTenant(ctx context.Context, rt *metering.Runtime, prov *provision.DevProvisioner) (frmeter.TenantRef, error) {
	sr, err := prov.Signup(ctx, "peer-serve")
	if err != nil {
		return frmeter.TenantRef{}, fmt.Errorf("signup peer-serve tenant: %w", err)
	}
	tref, err := rt.Meter.Resolve(ctx, sr.Bearer)
	if err != nil {
		return frmeter.TenantRef{}, fmt.Errorf("resolve peer-serve tenant: %w", err)
	}
	if _, err := prov.TopUp(ctx, tref, PeerServeFundingMicro); err != nil {
		return frmeter.TenantRef{}, fmt.Errorf("fund peer-serve tenant: %w", err)
	}
	return tref, nil
}

// disabledPeerServeHandler is the clean 503 the mount serves when peer-serve is not
// configured, mirroring disabledOnboardHandler's response shape.
func disabledPeerServeHandler(reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writePeerServeError(w, http.StatusServiceUnavailable, reason)
	}
}

// peerServeMount holds the live dependencies the mounted handler needs: the seam Meter +
// catalog for THIS instance's own egress, the dedicated settlement tenant, and serve's
// admission + streaming primitives.
type peerServeMount struct {
	meter      frmeter.Meter
	cat        *catalog.Catalog
	tenant     frmeter.TenantRef
	guard      *serve.Guard
	server     *serve.Server
	verifier   serve.Verifier
	walletBook serve.WalletBook
	window     int
	priceMicro int64
}

// peerChatRequest is the peer-serve wire request: an OpenAI-compatible chat completion
// request (freerouter routes it through this instance's OWN catalog, exactly like any
// other chat request) plus the incoming EIP-3009 vouchers the buyer is presenting to cover
// delivery so far. Declared locally (not in internal/peer/serve, which stays wire-shape
// agnostic) since the gateway owns HTTP wire shapes.
type peerChatRequest struct {
	Model    string            `json:"model"`
	Messages []adapter.Message `json:"messages"`
	Vouchers []peer.Voucher    `json:"vouchers,omitempty"`
}

// handle is the mounted POST /v1/peer/chat/completions entrypoint. Order is deliberate and
// structural: verify the signed request envelope (identity, BEFORE token 1 — federation
// seller-serve §1a) → resolve the bound settlement wallet → resolve the requested model
// against THIS instance's own catalog → Guard.Admit (guard-4 + ceiling) → ONLY THEN does an
// Admission exist for ServeStream to require, so the upstream call inside it is unreachable
// without every prior check passing (no upstream call on any rejection above).
// peerServeMaxBytes caps the inbound peer request body. This surface is
// unauthenticated until the envelope verify below, so an uncapped io.ReadAll
// is an anonymous memory-exhaustion vector — a chat request plus a bounded
// voucher set is small. Mirrors the money-in webhook cap (core/payment.go).
const peerServeMaxBytes = 1 << 20 // 1 MiB

// maxVouchersPerRequest bounds the voucher array before it is copied into a
// buffered channel, a second allocation the body cap already limits transitively.
const maxVouchersPerRequest = 4096

func (ps *peerServeMount) handle(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, peerServeMaxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writePeerServeError(w, http.StatusBadRequest, "read request body: "+err.Error())
		return
	}

	pubkey, err := ps.verifier.VerifyRequest(r, body)
	if err != nil {
		writePeerServeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var req peerChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writePeerServeError(w, http.StatusBadRequest, "malformed request body: "+err.Error())
		return
	}

	if len(req.Vouchers) > maxVouchersPerRequest {
		writePeerServeError(w, http.StatusBadRequest, "too many vouchers in request")
		return
	}

	buyerWallet, ok := ps.walletBook.WalletFor(pubkey)
	if !ok {
		writePeerServeError(w, http.StatusForbidden, "serve: no settlement wallet bound to this peer's pubkey")
		return
	}

	eps, ok := ps.cat.Endpoints(req.Model)
	if !ok || len(eps) == 0 {
		writePeerServeError(w, http.StatusNotFound, "no endpoints found for model "+req.Model)
		return
	}
	ep := eps[0]

	firstWindowMicro := ps.priceMicro * int64(ps.window)
	adm, err := ps.guard.Admit(pubkey, firstWindowMicro)
	if err != nil {
		writePeerServeError(w, peerServeGuardStatus(err), err.Error())
		return
	}
	defer adm.Close()

	vouchers := make(chan peer.Voucher, len(req.Vouchers)+1)
	for _, v := range req.Vouchers {
		vouchers <- v
	}

	sse, err := newPeerSSEWriter(w)
	if err != nil {
		writePeerServeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	upstream := func(ctx context.Context, sink func(adapter.ChatChunk) error) error {
		return ps.streamSellerEgress(ctx, ep, req, sink)
	}
	buyerSink := func(c adapter.ChatChunk) error {
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return sse.writeData(string(raw))
	}

	if err := ps.server.ServeStream(r.Context(), adm, buyerWallet, vouchers, upstream, buyerSink); err != nil {
		// Streaming already committed (headers + a 200 status flushed) — the SSE stream
		// itself is the only channel left. Surface the halt reason as a trailing error
		// event, mirroring core's structured-output "detect after flush" posture.
		_ = sse.writeData(`{"error":` + jsonString(err.Error()) + `}`)
	}
	_ = sse.writeDone()
}

// streamSellerEgress is the reservation-gated egress ServeStream drives via UpstreamFn — the
// seller's OWN metered round-trip to its upstream vendor, on the SAME Reserve/Settle seam
// core/egress.go uses (Reserve → provider stream → Settle | Release), against the dedicated
// peer-serve settlement tenant. It is the ONLY thing that invokes the vendor call; serve.Server
// requires a passing Admission before this closure is ever reachable.
func (ps *peerServeMount) streamSellerEgress(ctx context.Context, ep catalog.Endpoint, req peerChatRequest, sink func(adapter.ChatChunk) error) error {
	areq := adapter.ChatRequest{
		Model:    ep.EgressModelID,
		Messages: req.Messages,
		Stream:   true,
	}

	est, err := ps.meter.EstimateMicro(ctx, ps.tenant, ep.Model.ID, estimateInputTokens(req.Messages))
	if err != nil {
		return fmt.Errorf("serve: estimate peer-serve egress cost: %w", err)
	}
	res, err := ps.meter.Reserve(ctx, ps.tenant, est)
	if err != nil {
		return fmt.Errorf("serve: reserve peer-serve egress: %w", err)
	}
	cred, err := ps.meter.Credential(ctx, ps.tenant, ep.Vendor)
	if err != nil {
		_ = ps.meter.Release(ctx, res)
		return fmt.Errorf("serve: resolve peer-serve upstream credential: %w", err)
	}
	egressCtx := adapter.WithProviderCredential(ctx, cred.Secret)

	var promptTokens, completionTokens int
	streamErr := ep.Provider.ChatStream(egressCtx, areq, func(c adapter.ChatChunk) error {
		if c.Usage != nil {
			promptTokens = c.Usage.PromptTokens
			completionTokens = c.Usage.CompletionTokens
		} else {
			for _, ch := range c.Choices {
				if ch.Delta.Content != "" {
					completionTokens++
				}
			}
		}
		return sink(c)
	})
	if streamErr != nil {
		_ = ps.meter.Release(ctx, res)
		return fmt.Errorf("serve: peer-serve upstream egress: %w", streamErr)
	}
	if _, err := ps.meter.Settle(ctx, res, frmeter.Usage{
		InputTokens:  promptTokens,
		OutputTokens: completionTokens,
		ModelID:      ep.Model.ID,
		Vendor:       ep.Vendor,
	}); err != nil {
		return fmt.Errorf("serve: settle peer-serve egress: %w", err)
	}
	return nil
}

// estimateInputTokens is a coarse pre-call estimate (chars/4, floor 1) — the same rough
// heuristic sizing basis core/routing.go uses ahead of the meter's authoritative Settle;
// exactness is the meter's job, not this mount's.
func estimateInputTokens(msgs []adapter.Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	est := n / 4
	if est < 1 {
		est = 1
	}
	return est
}

// peerServeGuardStatus maps a Guard.Admit refusal to its HTTP status: self-ownership is a
// clean 403 (you are not on this operator's allowlist), the blast-radius caps are 429 (too
// much of this peer's traffic in flight / at risk right now — retry later).
func peerServeGuardStatus(err error) int {
	switch {
	case errors.Is(err, serve.ErrNotSelfOwned):
		return http.StatusForbidden
	default:
		return http.StatusTooManyRequests
	}
}

// peerServeError is the JSON envelope a pre-stream refusal serves (auth failure, unknown
// model, guard refusal, disabled mount) — mirrors onboardsvc.OnboardResponse's shape
// (ok/false + a human reason) so a client sees a consistent envelope across every
// freerouter degrade-clean surface.
type peerServeError struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
}

func writePeerServeError(w http.ResponseWriter, status int, reason string) {
	logPeerServe("refused: %d %s", status, reason)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(peerServeError{OK: false, Reason: reason})
}

// jsonString renders s as a JSON string literal for hand-assembled SSE payloads (the
// trailing error event, which is not itself a wire chunk).
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// peerSSEWriter is the peer-serve mount's flush-per-event SSE primitive — the same shape as
// core/sse.go's unexported sseWriter (which this package cannot import), kept local so this
// file has no core dependency for streaming mechanics.
type peerSSEWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

func newPeerSSEWriter(w http.ResponseWriter) (*peerSSEWriter, error) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("streaming unsupported: ResponseWriter is not an http.Flusher")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	return &peerSSEWriter{w: w, flusher: f}, nil
}

func (s *peerSSEWriter) writeData(payload string) error {
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", payload); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

func (s *peerSSEWriter) writeDone() error {
	if _, err := fmt.Fprint(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

// logPeerServe is the mount's minimal non-fatal logger (ad-bind failures, refusals),
// routed through one function so every peer-serve log site is easy to find — the same
// stdlib log.Printf convention the rest of this package's boot wiring uses.
func logPeerServe(format string, args ...any) {
	log.Printf("gateway: peer-serve: "+format, args...)
}
