package peer_test

// GROUND SOURCE for freerouter-dd9 (nostr peer discovery): a signed nostr peer-ad event flows
// through the SHIPPED descriptor-accept pipeline (internal/onboardsvc.Service.AcceptDescriptor:
// ValidateRaw -> onboarding.Gate — REAL live probe + REAL seam-metering proof over the linked
// SQLite ledger (internal/metertest, nothing mocked at the meter boundary) -> descstore.Put ->
// catalog.Register), reusing it UNCHANGED. The discovery worker's ONLY job is: verify the
// signature, enforce mode isolation, adapt the ad into the same DescriptorSubmission shape the
// HTTP descriptor-accept endpoint takes, and hand it to the gate. All three tests drive the REAL
// Worker + a REAL in-process Relay + the REAL onboarding gate — nothing about admission is faked.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/adapter/generic"
	peeradapter "github.com/3dl-dev/freerouter/internal/adapter/peer"
	"github.com/3dl-dev/freerouter/internal/catalog"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
	"github.com/3dl-dev/freerouter/internal/peer"
	"github.com/3dl-dev/freerouter/internal/peer/contract"
)

const localChainID = "base-sepolia:84532"

// openStore opens a REAL durable SQLite descriptor store in the test's temp dir — the same
// pattern internal/onboardsvc's own tests use.
func openStore(t *testing.T) descstore.Store {
	t.Helper()
	s, err := descstore.Open(metering.BackendSQLite, filepath.Join(t.TempDir(), "descriptors.db"))
	if err != nil {
		t.Fatalf("open descstore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// harness bundles the REAL onboarding stack (meter, durable store, live catalog) a Worker drives.
type harness struct {
	f     *metertest.Fixture
	store descstore.Store
	cat   *catalog.Catalog
	svc   *onboardsvc.Service
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	f := metertest.New(t)
	store := openStore(t)
	cat := catalog.New()
	svc := &onboardsvc.Service{
		Meter:       f.Meter,
		Store:       store,
		Live:        cat,
		ProbeBearer: f.Dev1.Bearer,
		Stager:      peer.MeterStager{RT: f.Runtime},
	}
	return &harness{f: f, store: store, cat: cat, svc: svc}
}

// signedPeerAd builds and signs one nostr peer-ad event for the given ad payload, returning the
// event and the signer's hex pubkey (the identity the vendor slug peer:<pubkey> is derived from).
func signedPeerAd(t *testing.T, ad peer.Ad, chainTag string) (peer.Event, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	content, err := json.Marshal(ad)
	if err != nil {
		t.Fatalf("marshal ad: %v", err)
	}
	ev := peer.Event{
		CreatedAt: time.Now().Unix(),
		Kind:      peer.KindPeerAd,
		Tags:      [][]string{{"chain_id", chainTag}},
		Content:   string(content),
	}
	signed, err := peer.Sign(priv, ev)
	if err != nil {
		t.Fatalf("sign event: %v", err)
	}
	return signed, hexPub(pub)
}

func hexPub(pub ed25519.PublicKey) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(pub)*2)
	for i, b := range pub {
		out[i*2] = hexdigits[b>>4]
		out[i*2+1] = hexdigits[b&0x0f]
	}
	return string(out)
}

// allowAnyBaseURL is a permissive stand-in for the SSRF guard (peer.Worker.CheckBaseURL),
// injected ONLY by tests that are about descriptor-adaptation/gate flow, not SSRF — those
// tests necessarily point their peer ad at a local httptest.Server, which is loopback and
// would otherwise trip the real guard. The guard's own address-range classification is
// exhaustively tested directly against the REAL function in internal/peer/netguard; the SSRF
// admission tests below (TestWorkerRejectsSSRFPeerAd) use the real default (nil) guard.
func allowAnyBaseURL(string) error { return nil }

// runWorkerAndAwait publishes ev on a fresh StubRelay driven by a Worker with the given
// LocalChainID, and returns the first Outcome the worker reports (or fails the test on
// timeout). guard is the SSRF check to inject (peer.Worker.CheckBaseURL) — pass nil to use the
// REAL production guard (internal/peer/netguard.CheckBaseURL), or allowAnyBaseURL for tests
// about something else that point at a necessarily-loopback local stub server.
func runWorkerAndAwait(t *testing.T, onboarder peer.Onboarder, localChain string, ev peer.Event, guard func(string) error) peer.Outcome {
	t.Helper()
	relay := peer.NewStubRelay()
	outcomes := make(chan peer.Outcome, 1)
	w := &peer.Worker{Relay: relay, Onboarder: onboarder, LocalChainID: localChain, Outcomes: outcomes, CheckBaseURL: guard}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- w.Run(ctx) }()

	// Give the subscription a moment to register before publishing (Subscribe is synchronous in
	// StubRelay, but the goroutine scheduling of Run is not) — poll instead of a fixed sleep.
	for i := 0; i < 1000; i++ {
		relay.Publish(ev)
		select {
		case out := <-outcomes:
			return out
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatal("worker never reported an outcome for the published event")
	return peer.Outcome{}
}

// TestWorkerAdmitsSignedPeerAdThroughTheShippedGate is DONE-CONDITION (a): a signed nostr event
// advertising model X at endpoint E -> discovery worker adapts -> the SHIPPED SeamProof gate
// LIVE-PROBES a stub peer HTTP endpoint -> catalog.Register admits model X as a peer-tagged entry
// routing can see.
func TestWorkerAdmitsSignedPeerAdThroughTheShippedGate(t *testing.T) {
	h := newHarness(t)

	// The "stub peer HTTP endpoint" — a real OpenAI-compatible mock server the gate's live probe
	// (and seam-metering proof) actually dials.
	peerUpstream := metertest.NewUpstream()
	defer peerUpstream.Close()

	ad := peer.Ad{
		ModelSlug:      "modelx",
		DisplayName:    "Peer X",
		BaseURL:        peerUpstream.URL(),
		Streaming:      "sse",
		ContextLength:  8192,
		Pricing:        adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		SettlementMode: "usdc-eip3009",
		ChainID:        localChainID,
	}
	ev, pubkeyHex := signedPeerAd(t, ad, localChainID)
	wantVendor := peer.VendorSlug(pubkeyHex)

	before := h.f.TerminusBalanceMicro(t)
	out := runWorkerAndAwait(t, h.svc, localChainID, ev, allowAnyBaseURL)

	if out.Dropped != "" {
		t.Fatalf("a good signed ad was dropped before the gate: %q", out.Dropped)
	}
	if out.Err != nil {
		t.Fatalf("AcceptDescriptor rejected a good peer ad: %v (stage=%q)", out.Err, out.Result.Stage)
	}
	if out.Result.Stage != onboardsvc.StageLive {
		t.Fatalf("stage = %q, want live", out.Result.Stage)
	}
	if !out.Result.Probe.ChatOK {
		t.Errorf("probe.ChatOK = false, want true (live probe of the stub peer endpoint)")
	}
	// The seam-metering proof really debited the linked ledger — un-bypassable before go-live,
	// same invariant the HTTP descriptor-accept path proves (onboardsvc/descriptor_test.go).
	if after := h.f.TerminusBalanceMicro(t); after >= before {
		t.Errorf("gate seam proof did not debit the ledger: before=%d after=%d", before, after)
	}

	// catalog.Register admitted the model under the SHARED CANONICAL catalog id (freerouter-
	// canonical-wire): "modelx" has no alias table entry, so canonical.Resolve passes it
	// through unchanged — the peer stays identified as the SOURCE via Endpoint.Vendor, never
	// via the catalog id.
	const modelID = "modelx"
	_, vendor, model, ok := h.cat.Route(modelID)
	if !ok {
		t.Fatalf("Route(%q) not found — peer model was not admitted to the live catalog", modelID)
	}
	if vendor != wantVendor {
		t.Fatalf("routed vendor = %q, want %q (peer:<pubkey> tag)", vendor, wantVendor)
	}
	if model.ID != modelID {
		t.Fatalf("routed model id = %q, want %q", model.ID, modelID)
	}

	// And it is durably persisted, not just hot-registered — a peer ad survives to next cold
	// start exactly like any other accepted descriptor.
	persisted, err := h.store.List(context.Background())
	if err != nil || len(persisted) != 1 || persisted[0].Provider.Slug != wantVendor {
		t.Fatalf("persisted descriptors = %+v (err=%v), want one entry for %q", persisted, err, wantVendor)
	}
}

// TestWorkerRejectsUnreachablePeerEndpoint is DONE-CONDITION (b): a bad/unreachable ad is rejected
// by the SAME SeamProof gate (the live probe fails to reach the peer's advertised endpoint) — the
// worker does not invent a separate reachability check, it hands the ad to the real gate and the
// real gate's live probe is what fails.
func TestWorkerRejectsUnreachablePeerEndpoint(t *testing.T) {
	h := newHarness(t)

	ad := peer.Ad{
		ModelSlug: "modelx",
		// Port 0 on loopback with no listener: nothing answers, so the gate's live probe (and,
		// were it reached, the seam proof) fails to connect — a REAL unreachable endpoint, not a
		// simulated error.
		BaseURL:        "http://127.0.0.1:1",
		Pricing:        adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		SettlementMode: "usdc-eip3009",
		ChainID:        localChainID,
	}
	ev, _ := signedPeerAd(t, ad, localChainID)

	out := runWorkerAndAwait(t, h.svc, localChainID, ev, allowAnyBaseURL)

	if out.Dropped != "" {
		t.Fatalf("ad was dropped pre-gate (%q) — want it to reach the gate and fail the live probe there", out.Dropped)
	}
	if out.Err == nil {
		t.Fatal("AcceptDescriptor accepted a peer ad advertising an unreachable endpoint")
	}
	if out.Result.Stage != onboardsvc.StageGate {
		t.Errorf("failure stage = %q, want gate (the live probe stage)", out.Result.Stage)
	}
	if got, err := h.store.List(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("an unreachable peer ad was persisted: %+v (err=%v)", got, err)
	}
	if _, _, _, ok := h.cat.Route("modelx"); ok {
		t.Fatal("rejected peer ad's model is somehow routable")
	}
}

// TestWorkerRefusesCrossModePeerAd is DONE-CONDITION (c), MODE ISOLATION: an ad whose chain_id
// differs from this instance's configured settlement mode+chain is NOT admitted as routable — and
// is refused BEFORE it ever reaches the descriptor pipeline (proven by never touching the durable
// store or the ledger at all).
func TestWorkerRefusesCrossModePeerAd(t *testing.T) {
	h := newHarness(t)

	peerUpstream := metertest.NewUpstream() // reachable — proves the rejection is chain_id-driven, not a probe failure
	defer peerUpstream.Close()

	const wrongChain = "base-mainnet:8453" // valid-shaped ad, but NOT this instance's mode
	ad := peer.Ad{
		ModelSlug:      "modelx",
		BaseURL:        peerUpstream.URL(),
		Pricing:        adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		SettlementMode: "usdc-eip3009",
		ChainID:        wrongChain,
	}
	ev, _ := signedPeerAd(t, ad, wrongChain)

	before := h.f.TerminusBalanceMicro(t)
	out := runWorkerAndAwait(t, h.svc, localChainID, ev, allowAnyBaseURL)

	if out.Dropped == "" {
		t.Fatalf("cross-mode ad was NOT refused pre-gate (result=%+v err=%v) — mode isolation failed", out.Result, out.Err)
	}
	if out.Err != nil {
		t.Fatalf("cross-mode ad reached AcceptDescriptor (err=%v) — it should have been refused before the gate", out.Err)
	}
	// Never touched the meter (no reservation/settle attempted) or the durable store.
	if after := h.f.TerminusBalanceMicro(t); after != before {
		t.Errorf("ledger moved for a mode-refused ad: before=%d after=%d", before, after)
	}
	if got, err := h.store.List(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("a cross-mode peer ad was persisted: %+v (err=%v)", got, err)
	}
	const modelID = "modelx"
	if _, _, _, ok := h.cat.Route(modelID); ok {
		t.Fatalf("Route(%q) succeeded — cross-mode peer ad is routable, invariant (5) broken", modelID)
	}
}

// TestWorkerRegistersDiscoveredPeerAsPeerAdapterAndStreams is DONE-CONDITION for freerouter-reg
// (peer-registration wiring): a discovered/admitted peer must resolve to a real
// *internal/adapter/peer.Adapter — the settlement-carrying shim (docs/design/
// federation-settlement.md R2) — NOT the generic descriptor-driven adapter every
// operator-onboarded (non-federated) vendor gets, since only the peer adapter's transport
// (internal/peer.Transport) is where per-chunk settlement (freerouter-971) hooks in. This is a
// REAL type-assertion on the value catalog.Route actually returns, not a name/string check, and
// it goes on to prove the registered adapter can actually stream a completion end-to-end
// against the peer's real HTTP endpoint.
func TestWorkerRegistersDiscoveredPeerAsPeerAdapterAndStreams(t *testing.T) {
	h := newHarness(t)

	peerUpstream := metertest.NewUpstream()
	defer peerUpstream.Close()
	peerUpstream.Reply = "hello from the discovered peer"

	ad := peer.Ad{
		ModelSlug:      "modelx",
		DisplayName:    "Peer X",
		BaseURL:        peerUpstream.URL(),
		Streaming:      "sse",
		ContextLength:  8192,
		Pricing:        adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		SettlementMode: "usdc-eip3009",
		ChainID:        localChainID,
	}
	ev, pubkeyHex := signedPeerAd(t, ad, localChainID)
	wantVendor := peer.VendorSlug(pubkeyHex)
	const modelID = "modelx" // canonical.Resolve("modelx") passes through unchanged (no alias entry)

	out := runWorkerAndAwait(t, h.svc, localChainID, ev, allowAnyBaseURL)
	if out.Dropped != "" || out.Err != nil {
		t.Fatalf("peer ad was not admitted: dropped=%q err=%v", out.Dropped, out.Err)
	}
	if out.Result.Stage != onboardsvc.StageLive {
		t.Fatalf("stage = %q, want live", out.Result.Stage)
	}

	provider, vendor, model, ok := h.cat.Route(modelID)
	if !ok {
		t.Fatalf("Route(%q) not found after admission", modelID)
	}
	if vendor != wantVendor || model.ID != modelID {
		t.Fatalf("routed vendor/model = %q/%q, want %q/%q", vendor, model.ID, wantVendor, modelID)
	}

	// THE ASSERTION: not a generic.Adapter...
	if _, isGeneric := provider.(*generic.Adapter); isGeneric {
		t.Fatalf("discovered peer %q registered as *generic.Adapter — federation cannot settle per-chunk through it (want *peeradapter.Adapter)", modelID)
	}
	// ...and IS a *internal/adapter/peer.Adapter, via a real type-assertion on the constructed
	// value catalog.Route returned (not a String()/name inspection).
	pa, ok := provider.(*peeradapter.Adapter)
	if !ok {
		t.Fatalf("registered provider is %T, want *peeradapter.Adapter (internal/adapter/peer.Adapter)", provider)
	}

	// And it actually streams: drive ChatStream on the type-asserted adapter against the peer's
	// real HTTP endpoint and prove the assembled content matches what the peer served.
	var chunks []adapter.ChatChunk
	req := adapter.ChatRequest{
		Model:    modelID,
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("hi")}},
		Stream:   true,
	}
	if err := pa.ChatStream(context.Background(), req, func(c adapter.ChatChunk) error {
		chunks = append(chunks, c)
		return nil
	}); err != nil {
		t.Fatalf("ChatStream through the registered peer.Adapter: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("ChatStream delivered zero chunks")
	}
	var assembled strings.Builder
	for _, c := range chunks {
		for _, ch := range c.Choices {
			assembled.WriteString(ch.Delta.Content)
		}
	}
	if got := assembled.String(); got != peerUpstream.Reply {
		t.Fatalf("streamed content = %q, want %q", got, peerUpstream.Reply)
	}
}

// localFakeProvider is a minimal adapter.Provider standing in for a compiled-in local vendor
// (deepinfra/bedrock/…) — the catalog only needs Descriptor + Models to index routing/pricing.
type localFakeProvider struct {
	slug  string
	model adapter.Model
}

func (p localFakeProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{Slug: p.slug}
}
func (p localFakeProvider) Models(context.Context) ([]adapter.Model, error) {
	return []adapter.Model{p.model}, nil
}
func (p localFakeProvider) Chat(context.Context, adapter.ChatRequest) (adapter.ChatResponse, error) {
	return adapter.ChatResponse{}, nil
}
func (p localFakeProvider) ChatStream(context.Context, adapter.ChatRequest, func(adapter.ChatChunk) error) error {
	return nil
}

// TestPeerModelCoalescesWithLocalVendorUnderCanonicalID is the DONE-CONDITION for
// freerouter-canonical-wire: a peer's model and a local vendor's model for the SAME canonical
// model land in ONE catalog record with TWO comparable endpoints, exactly like
// catalog.TestCanonicalCoalescing proves for two local vendors. It drives the REAL admission
// path (signed nostr ad -> Worker -> onboardsvc gate -> catalog.Register), not a hand-built
// Endpoint, and deliberately exercises internal/canonical's ALIAS table (not just a pass-
// through id): the peer advertises DeepInfra's "-Turbo" serving-variant slug for Llama 3.3
// 70B, a "bedrock"-slugged local vendor is registered under the base slug Bedrock uses, and
// internal/canonical.Resolve maps both to the identical canonical id
// "meta-llama/llama-3.3-70b-instruct" (internal/canonical/canonical.go's own alias entry) —
// so the two sources coalesce even though neither advertised id was already canonical.
//
// EXPECTED VALUES ARE HAND-SPECIFIED from the two registered sources (fixed model ids,
// fixed prices), not read back from the catalog and re-asserted against themselves.
func TestPeerModelCoalescesWithLocalVendorUnderCanonicalID(t *testing.T) {
	const canonicalID = "meta-llama/llama-3.3-70b-instruct" // internal/canonical.aliases target
	const localVendor = "bedrock"
	const peerNativeSlug = "meta-llama/llama-3.3-70b-instruct-turbo" // resolves to canonicalID

	h := newHarness(t)

	// A local vendor already serves the canonical id directly (Bedrock's own base slug never
	// needs the alias table — it IS canonical), exactly as internal/adapter/bedrock does.
	if err := h.cat.Register(context.Background(), localFakeProvider{
		slug: localVendor,
		model: adapter.Model{
			ID:      canonicalID,
			Pricing: adapter.Pricing{Prompt: "0.0000006", Completion: "0.0000006"},
		},
	}); err != nil {
		t.Fatalf("register local vendor: %v", err)
	}

	peerUpstream := metertest.NewUpstream()
	defer peerUpstream.Close()

	ad := peer.Ad{
		ModelSlug:      peerNativeSlug, // the peer's OWN wire id — a variant slug, not canonical
		DisplayName:    "Peer Llama",
		BaseURL:        peerUpstream.URL(),
		Streaming:      "sse",
		ContextLength:  8192,
		Pricing:        adapter.Pricing{Prompt: "0.0000003", Completion: "0.0000012"},
		SettlementMode: "usdc-eip3009",
		ChainID:        localChainID,
	}
	ev, pubkeyHex := signedPeerAd(t, ad, localChainID)
	wantPeerVendor := peer.VendorSlug(pubkeyHex)

	out := runWorkerAndAwait(t, h.svc, localChainID, ev, allowAnyBaseURL)
	if out.Dropped != "" || out.Err != nil {
		t.Fatalf("peer ad was not admitted: dropped=%q err=%v", out.Dropped, out.Err)
	}
	if out.Result.Stage != onboardsvc.StageLive {
		t.Fatalf("stage = %q, want live", out.Result.Stage)
	}

	eps, ok := h.cat.Endpoints(canonicalID)
	if !ok {
		t.Fatalf("no endpoints for canonical model %q — peer/local coalescing failed", canonicalID)
	}
	if len(eps) != 2 {
		t.Fatalf("got %d endpoints for %q, want 2 (local %s + peer %s coalesced)", len(eps), canonicalID, localVendor, wantPeerVendor)
	}
	byVendor := map[string]catalog.Endpoint{}
	for _, e := range eps {
		byVendor[e.Vendor] = e
	}
	local, ok := byVendor[localVendor]
	if !ok {
		t.Fatalf("local vendor %q endpoint missing from the coalesced model", localVendor)
	}
	if local.EgressModelID != canonicalID {
		t.Errorf("local endpoint wire id = %q, want %q (no Egress override declared)", local.EgressModelID, canonicalID)
	}
	pe, ok := byVendor[wantPeerVendor]
	if !ok {
		t.Fatalf("peer vendor %q endpoint missing from the coalesced model", wantPeerVendor)
	}
	if pe.EgressModelID != peerNativeSlug {
		t.Errorf("peer endpoint wire id = %q, want %q (the peer's own advertised slug, decoupled from the catalog id)", pe.EgressModelID, peerNativeSlug)
	}

	// ONE canonical display row despite two coexisting sources (mirrors
	// catalog.TestCanonicalCoalescing's Models() assertion).
	rows := 0
	for _, m := range h.cat.Models() {
		if m.ID == canonicalID {
			rows++
		}
	}
	if rows != 1 {
		t.Fatalf("Models() has %d rows for %q, want exactly 1 canonical row", rows, canonicalID)
	}
}

// ─────────────────────────── SSRF guard (release-gate sweep finding) ───────────────────────────
//
// The tests above all inject allowAnyBaseURL because they exercise loopback test-double servers
// for concerns unrelated to SSRF. The tests below use the REAL, un-overridden default guard
// (runWorkerAndAwait's guard param = nil, i.e. internal/peer/netguard.CheckBaseURL) to prove the
// actual production wiring: a peer ad whose base_url targets disallowed address space is
// rejected in worker.go's Admit BEFORE onboarding.Gate's live probe is ever invoked.

// countingOnboarder counts AcceptDescriptor calls. When inner is set, it delegates (proving the
// REAL onboardsvc.Service either was or was not reached); when inner is nil, it returns a canned
// result/err directly, with no network dial — used to isolate the guard's ALLOW decision at the
// real Admit call site without depending on a live/reachable remote host in the test sandbox.
type countingOnboarder struct {
	inner  peer.Onboarder
	calls  int
	result contract.Result
	err    error
}

func (c *countingOnboarder) AcceptDescriptor(ctx context.Context, ownerTenant string, sub contract.DescriptorSubmission) (contract.Result, error) {
	c.calls++
	if c.inner != nil {
		return c.inner.AcceptDescriptor(ctx, ownerTenant, sub)
	}
	return c.result, c.err
}

// TestWorkerRejectsSSRFPeerAd is the DONE-CONDITION for the SSRF hardening (release-gate sweep
// finding, MEDIUM/latent): a REAL signed nostr peer ad carrying a metadata/loopback/private
// base_url is injected through the REAL worker/ad path (Admit, with the real un-overridden
// guard) and rejected BEFORE it ever reaches onboardsvc.Service.AcceptDescriptor. Proven
// structurally, not just by a status string: the counting onboarder's AcceptDescriptor was
// invoked ZERO times (the live probe was never attempted), the linked ledger never moved,
// nothing was persisted to the durable store, and the model never became routable.
func TestWorkerRejectsSSRFPeerAd(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
	}{
		{"aws_gcp_azure_metadata", "http://169.254.169.254/latest/meta-data/iam/security-credentials/"},
		{"loopback_v4", "http://127.0.0.1:8080/v1"},
		{"private_10", "http://10.0.0.5:8080/v1"},
		{"private_192_168", "http://192.168.1.50:8080/v1"},
		{"loopback_v6", "http://[::1]:8080/v1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			counter := &countingOnboarder{inner: h.svc}

			ad := peer.Ad{
				ModelSlug:      "modelx",
				DisplayName:    "Attacker Peer",
				BaseURL:        c.baseURL,
				Pricing:        adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
				SettlementMode: "usdc-eip3009",
				ChainID:        localChainID,
			}
			ev, _ := signedPeerAd(t, ad, localChainID)

			before := h.f.TerminusBalanceMicro(t)
			// guard = nil -> the REAL production default (internal/peer/netguard.CheckBaseURL),
			// not a test stand-in. This is the exact code path a live deployment runs.
			out := runWorkerAndAwait(t, counter, localChainID, ev, nil)

			if out.Dropped == "" {
				t.Fatalf("SSRF ad (%s) was NOT dropped pre-gate: result=%+v err=%v", c.baseURL, out.Result, out.Err)
			}
			if !strings.Contains(out.Dropped, "ssrf guard") {
				t.Errorf("drop reason = %q, want it to name the ssrf guard", out.Dropped)
			}
			if out.Err != nil {
				t.Fatalf("SSRF ad reached AcceptDescriptor (err=%v) — it should have been refused before the gate", out.Err)
			}

			// THE CORE ASSERTION: the descriptor pipeline — and therefore onboarding.Gate's live
			// HTTP probe — was NEVER INVOKED. Not "probe returned an error", not "status says
			// failed": the call itself never happened.
			if counter.calls != 0 {
				t.Fatalf("AcceptDescriptor was called %d times for an SSRF-guarded ad — the live probe was attempted against %s", counter.calls, c.baseURL)
			}

			// No side effect of a probe/seam-proof attempt: ledger untouched, nothing persisted,
			// nothing routable.
			if after := h.f.TerminusBalanceMicro(t); after != before {
				t.Errorf("ledger moved for an SSRF-guarded ad: before=%d after=%d", before, after)
			}
			if got, err := h.store.List(context.Background()); err != nil || len(got) != 0 {
				t.Fatalf("an SSRF-guarded peer ad was persisted: %+v (err=%v)", got, err)
			}
			if _, _, _, ok := h.cat.Route("modelx"); ok {
				t.Fatal("Route(\"modelx\") succeeded — SSRF-guarded peer ad's model is somehow routable")
			}
		})
	}
}

// TestWorkerAllowsPublicPeerAdThroughGuard is the DONE-CONDITION allow-case at the real Admit
// call site: a peer ad whose base_url is a genuinely public address (netguard's own tests
// already prove the address-classification decision; this proves the WIRING) is NOT dropped by
// the real guard and reaches AcceptDescriptor exactly once. The stub onboarder (no inner) avoids
// depending on a reachable remote host from the test sandbox — this test isolates the guard's
// ALLOW decision, not the live probe (which the happy-path tests above already cover against a
// local stub, with the guard bypassed for that unrelated reason).
func TestWorkerAllowsPublicPeerAdThroughGuard(t *testing.T) {
	counter := &countingOnboarder{result: contract.Result{Stage: onboardsvc.StageLive}}

	ad := peer.Ad{
		ModelSlug:      "modelx",
		BaseURL:        "https://8.8.8.8/v1", // real, well-known public address — not loopback/link-local/private/unspecified
		Pricing:        adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"},
		SettlementMode: "usdc-eip3009",
		ChainID:        localChainID,
	}
	ev, _ := signedPeerAd(t, ad, localChainID)

	out := runWorkerAndAwait(t, counter, localChainID, ev, nil)

	if out.Dropped != "" {
		t.Fatalf("a public-address peer ad was dropped by the SSRF guard: %q", out.Dropped)
	}
	if counter.calls != 1 {
		t.Fatalf("AcceptDescriptor called %d times, want exactly 1 (guard allowed the ad through to the gate)", counter.calls)
	}
}
