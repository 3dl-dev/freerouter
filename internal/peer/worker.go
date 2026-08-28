package peer

import (
	"context"
	"fmt"

	"github.com/3dl-dev/freerouter/internal/peer/contract"
	"github.com/3dl-dev/freerouter/internal/peer/netguard"
)

// Onboarder is the seam the discovery Worker drives — exactly onboardsvc.Service's
// AcceptDescriptor, narrowed to an interface so this package depends on the descriptor-accept
// GO-LIVE GATE's SIGNATURE, not a concrete Service, and can be driven against a fake in tests
// without importing "testing" here. Defined here (the consumer), not in onboardsvc (the
// implementer) — Go idiom — because onboardsvc needs to import internal/adapter/peer (to
// hot-register a discovered peer as a *internal/adapter/peer.Adapter, not a generic one), and
// internal/adapter/peer imports this package; internal/peer importing onboardsvc back would
// cycle. contract.DescriptorSubmission/contract.Result are the neutral, dependency-light types
// onboardsvc.DescriptorSubmission/onboardsvc.Result alias to (see
// internal/peer/contract/contract.go) — onboardsvc.Service.AcceptDescriptor satisfies this
// interface with NO conversion.
type Onboarder interface {
	AcceptDescriptor(ctx context.Context, ownerTenant string, sub contract.DescriptorSubmission) (contract.Result, error)
}

// probeSecretPrefix marks the placeholder credential the Worker stages for a peer vendor's
// seam-metering proof. A nostr peer ad's Auth.Scheme is always "none" (ad.go) — no per-request
// secret ever reaches the wire — but onboarding.Gate's SeamProof still resolves ONE credential per
// vendor through the seam (Meter.Credential) before it will drive the metered round-trip, so the
// Worker registers a harmless placeholder value under the peer's vendor slug via GateStager.
const probeSecretPrefix = "peer-ad:"

func probeSecret(pubkeyHex string) string { return probeSecretPrefix + pubkeyHex }

// Outcome is what happened to one processed peer-ad event — accepted (routable) or rejected, and
// at which stage. Sent to Worker.Outcomes when set, for observability and for tests to assert
// against without racing the subscription channel.
type Outcome struct {
	Event   Event
	Result  contract.Result
	Err     error
	Dropped string // non-empty when the ad never reached the descriptor-accept gate at all (bad signature, mode mismatch, malformed payload) — names why
}

// Worker is freerouter's nostr peer-discovery worker (docs/design/federation-settlement.md §1/§2):
// it subscribes to a Relay for signed peer-ad events, verifies each signature, enforces MODE
// ISOLATION (an ad's chain_id must match this instance's configured settlement chain — refuse
// cross-mode federation, design invariant (5) — BEFORE the ad ever reaches the descriptor
// pipeline), adapts a passing ad into the SAME onboardsvc.DescriptorSubmission the HTTP
// descriptor-accept endpoint takes, and runs it through the UNCHANGED go-live gate (ValidateRaw ->
// onboarding.Gate -> persist -> hot-register). Discovery-only: the Worker never routes inference
// traffic and never moves settlement value; it only decides whether a peer's ad is ADMITTED as a
// routable catalog entry.
type Worker struct {
	Relay     Relay
	Onboarder Onboarder
	// LocalChainID is this instance's configured settlement mode+chain, e.g.
	// "base-sepolia:84532". An ad whose ChainID does not match EXACTLY is dropped before it
	// reaches the descriptor pipeline (mode isolation).
	LocalChainID string
	// Outcomes, when non-nil, receives one Outcome per processed event (non-blocking best-effort
	// send — a full/absent reader never stalls the Worker).
	Outcomes chan<- Outcome
	// CheckBaseURL is the SSRF guard run against a peer ad's base_url BEFORE it ever reaches
	// onboarding.Gate's live probe (release-gate sweep finding: an ad's signature proves its
	// author holds SOME key, never that its base_url is safe to dial). Defaults to
	// netguard.CheckBaseURL when nil — every real deployment should leave this unset. The only
	// legitimate reason to set it is a test that needs to admit a peer ad pointed at a local
	// test double (an httptest.Server, necessarily loopback) without that admission-flow test
	// becoming a test of network-address classification, which is exhaustively covered directly
	// against the real function in internal/peer/netguard's own tests.
	CheckBaseURL func(baseURL string) error
}

// Run subscribes to the Relay and processes events until ctx is done or the relay's channel
// closes.
func (w *Worker) Run(ctx context.Context) error {
	events, err := w.Relay.Subscribe(ctx)
	if err != nil {
		return fmt.Errorf("peer: subscribe: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			w.process(ctx, ev)
		}
	}
}

func (w *Worker) process(ctx context.Context, ev Event) {
	res, err, dropped := w.Admit(ctx, ev)
	if w.Outcomes == nil {
		return
	}
	select {
	case w.Outcomes <- Outcome{Event: ev, Result: res, Err: err, Dropped: dropped}:
	default:
	}
}

// Admit runs ONE peer-ad event through discovery adaptation + the unchanged descriptor-accept
// gate. Exported so a caller (or a test) can drive a single ad synchronously without the
// subscription loop. Returns:
//   - (result, nil, "") on success — the peer's model is now a routable catalog entry;
//   - (zero, nil, reason) when the ad never reached the gate at all (bad signature, wrong kind,
//     malformed payload, a chain_id mode mismatch, or a base_url the SSRF guard refused);
//   - (result, err, "") when the ad DID reach the gate and the gate rejected it (bad/unreachable
//     endpoint, failed live probe, failed seam-metering proof) — result.Stage names where.
func (w *Worker) Admit(ctx context.Context, ev Event) (contract.Result, error, string) {
	if ev.Kind != KindPeerAd {
		return contract.Result{}, nil, fmt.Sprintf("event kind %d is not a peer-ad (want %d)", ev.Kind, KindPeerAd)
	}
	if err := ev.Verify(); err != nil {
		return contract.Result{}, nil, "signature verification failed: " + err.Error()
	}
	ad, err := ParseAd(ev.Content)
	if err != nil {
		return contract.Result{}, nil, "malformed ad payload: " + err.Error()
	}
	// MODE ISOLATION: a cross-mode ad is refused HERE, never handed to the descriptor pipeline —
	// the shipped pipeline has no concept of settlement mode/chain and stays that way.
	if ad.ChainID == "" || ad.ChainID != w.LocalChainID {
		return contract.Result{}, nil, fmt.Sprintf("ad chain_id %q does not match this instance's settlement mode %q — cross-mode federation refused", ad.ChainID, w.LocalChainID)
	}

	// SSRF GUARD (release-gate sweep finding): an ad's signature only proves its author holds
	// SOME ed25519 key — it is NOT authorization to steer this instance's live probe / egress at
	// internal infrastructure. Reject a base_url targeting loopback/link-local (including the
	// 169.254.169.254 cloud-metadata address)/private/unspecified space HERE, before the ad ever
	// reaches onboarding.Gate's live HTTP probe. Deliberately NOT applied to the operator/static-
	// config descriptor path (onboarding.validateBaseURL) — an operator may legitimately point a
	// local vendor at a private-network model server; only PEER-SOURCED, untrusted base_urls are
	// guarded here. See internal/peer/netguard for the check and its residual TOCTOU/DNS-rebind
	// caveat.
	guard := w.CheckBaseURL
	if guard == nil {
		guard = netguard.CheckBaseURL
	}
	if err := guard(ad.BaseURL); err != nil {
		return contract.Result{}, nil, "ssrf guard: " + err.Error()
	}

	sub, err := ad.ToDescriptorSubmission(ev.PubKey, probeSecret(ev.PubKey))
	if err != nil {
		return contract.Result{}, nil, "adapt ad to descriptor: " + err.Error()
	}

	// ownerTenant is left blank: a nostr peer is not a provisioned tenant of THIS instance, so
	// there is no local account to attribute supply-side accrual to. Owner attribution is a
	// two-sided-supply concern orthogonal to whether the peer's model routes.
	res, err := w.Onboarder.AcceptDescriptor(ctx, "", sub)
	return res, err, ""
}
