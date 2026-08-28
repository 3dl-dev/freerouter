package core_test

// SUBSTITUTABILITY PROOF (the neutral-seam gate): the core payment handlers hold ONLY the
// processor-neutral pay.WebhookVerifier / pay.Checkout / pay.Payout interfaces, so a self-hoster
// can substitute their OWN processor (or none) without touching core. This file proves it two ways:
//
//  1. BEHAVIORAL — a trivial FAKE processor (defined right here, NOT the shipped polar package) is
//     driven through the real core webhook, checkout, and payout handlers end-to-end. If the
//     handlers had a concrete Polar dependency, a non-Polar impl could not stand in.
//  2. STRUCTURAL — the core package's own (non-test) source is parsed and asserted to import NO
//     concrete processor package (internal/pay/polar). The seam is the interface package
//     (internal/pay) only; the concrete processor is wired in the gateway factory, never in core.
//
// This is the direct evidence that the Polar substitution blocker (a concrete *polar.Verifier in
// core.Config) is gone: core now depends on pay.* interfaces alone.

import (
	"context"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/pay"
	"github.com/3dl-dev/freerouter/internal/provision"
)

// ─── a trivial, NON-SHIPPED fake processor implementing the neutral seams ─────

// substVerifier is a fake pay.WebhookVerifier: it ignores signatures entirely and returns a
// pre-set CreditIntent. It proves the webhook handler needs only the neutral interface — no HMAC,
// no Polar, no cents.
type substVerifier struct {
	intent pay.CreditIntent
	ok     bool
	err    error
}

func (v substVerifier) Verify(_ []byte, _ http.Header) (pay.CreditIntent, bool, error) {
	return v.intent, v.ok, v.err
}

// substCheckout is a fake pay.Checkout recording the params it was handed.
type substCheckout struct {
	url string
	got pay.CheckoutParams
}

func (c *substCheckout) CreateCheckout(_ context.Context, p pay.CheckoutParams) (string, error) {
	c.got = p
	return c.url, nil
}

// substPayout is a fake pay.Payout recording transfers by idempotency key (no double-send).
type substPayout struct {
	mu        sync.Mutex
	transfers map[string]string
}

func newSubstPayout() *substPayout { return &substPayout{transfers: map[string]string{}} }

func (p *substPayout) Transfer(_ context.Context, _ string, _ int64, idempotencyKey string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id, ok := p.transfers[idempotencyKey]; ok {
		return id, nil
	}
	id := "subst-tr-" + idempotencyKey
	p.transfers[idempotencyKey] = id
	return id, nil
}

func (p *substPayout) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.transfers)
}

// Compile-time proofs the fakes satisfy the neutral seams (no polar involved).
var (
	_ pay.WebhookVerifier = substVerifier{}
	_ pay.Checkout        = (*substCheckout)(nil)
	_ pay.Payout          = (*substPayout)(nil)
)

// ─── behavioral proof: core handlers run on the non-Polar fake ────────────────

// TestSubstitute_WebhookThroughNeutralVerifier drives the webhook receiver with a NON-Polar
// verifier AND a custom processor route segment, proving both the neutral verifier seam and the
// config-driven (never hardcoded "polar") webhook path.
func TestSubstitute_WebhookThroughNeutralVerifier(t *testing.T) {
	prov := newFakeProvisioner()
	d := bootMeter(t)
	v := substVerifier{intent: pay.CreditIntent{AccountID: "acct-sub", AmountMicro: 7_000_000, Reference: "subst:ref:1"}, ok: true}
	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:         d.Meter,
		Provisioner:   prov,
		Verifier:      v,
		ProcessorName: "acme", // NOT polar — the route segment is configured, never hardcoded
	}))
	t.Cleanup(srv.Close)

	// The neutral processor's webhook mounts at /credits/webhook/acme, not /polar.
	resp := postJSON(t, srv, "/api/v1/credits/webhook/acme", "", map[string]any{"anything": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("neutral webhook status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if got := prov.balance("acct-sub"); got != 7_000_000 {
		t.Fatalf("credited balance = %d, want 7_000_000 (via the neutral CreditIntent)", got)
	}

	// The Polar-named path is absent for a non-polar processor — the segment really is neutral.
	absent := postJSON(t, srv, "/api/v1/credits/webhook/polar", "", map[string]any{})
	if absent.StatusCode != http.StatusNotFound {
		t.Fatalf("polar-named path status = %d, want 404 (processor is 'acme', not 'polar')", absent.StatusCode)
	}
	absent.Body.Close()

	// A non-crediting event (ok=false) is a 200 no-op — still no Polar in sight.
	prov2 := newFakeProvisioner()
	srv2 := httptest.NewServer(core.NewHandler(core.Config{
		Meter: d.Meter, Provisioner: prov2, ProcessorName: "acme",
		Verifier: substVerifier{ok: false},
	}))
	t.Cleanup(srv2.Close)
	ignored := postJSON(t, srv2, "/api/v1/credits/webhook/acme", "", map[string]any{})
	if ignored.StatusCode != http.StatusOK {
		t.Fatalf("ignored-event status = %d, want 200", ignored.StatusCode)
	}
	ignored.Body.Close()
	if prov2.creditCount() != 0 {
		t.Fatalf("a non-crediting event credited %d times, want 0", prov2.creditCount())
	}
}

// TestSubstitute_CheckoutThroughNeutralClient drives the checkout endpoint with a NON-Polar
// pay.Checkout, proving the handler stamps the billing terminus onto the neutral CheckoutParams.
func TestSubstitute_CheckoutThroughNeutralClient(t *testing.T) {
	sc := &substCheckout{url: "https://pay.example/session-sub"}
	d := bootMeter(t)
	p := devProvisioner(t, d)
	srv := httptest.NewServer(core.NewHandler(core.Config{
		Meter:              d.Meter,
		Provisioner:        p,
		Checkout:           sc,
		CheckoutSuccessURL: "https://app/done",
	}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/credits/checkout", validKey, core.CheckoutRequest{PriceRef: "pack-sub"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("checkout status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if sc.got.PriceRef != "pack-sub" {
		t.Fatalf("neutral PriceRef = %q, want pack-sub", sc.got.PriceRef)
	}
	if sc.got.Metadata["account_id"] != "op-root" {
		t.Fatalf("stamped account_id = %q, want op-root (caller's billing terminus)", sc.got.Metadata["account_id"])
	}
	if sc.got.SuccessURL != "https://app/done" {
		t.Fatalf("success_url = %q, want the configured URL", sc.got.SuccessURL)
	}
}

// TestSubstitute_PayoutThroughNeutralClient drives the payout endpoint with the REAL orchestrator
// over a NON-Polar pay.Payout, proving money-OUT rides the neutral seam. The orchestrator's ledger
// legs are the real linked provisioner; only the external transfer is the non-Polar fake.
func TestSubstitute_PayoutThroughNeutralClient(t *testing.T) {
	ctx := context.Background()
	d := bootMeter(t)
	prov := provision.NewDev(d, d.Meter, provision.WithParentAccountID("op-root"))

	provSR, err := prov.SignupProvider(ctx, "acme-sub")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}
	if err := prov.AccrueProviderEarning(ctx, provSR.AccountID, 5_000_000); err != nil {
		t.Fatalf("accrue earning: %v", err)
	}
	dests := pay.NewMemoryDestinationStore()
	if err := dests.SetDestination(ctx, provSR.AccountID, "ext-dest-sub"); err != nil {
		t.Fatalf("set destination: %v", err)
	}
	fake := newSubstPayout()
	orch := pay.NewOrchestrator(prov, d.Meter, fake, dests)

	srv := httptest.NewServer(core.NewHandler(core.Config{Meter: d.Meter, Provisioner: prov, Payouts: orch}))
	t.Cleanup(srv.Close)

	resp := postJSON(t, srv, "/api/v1/payouts", provSR.Bearer, core.PayoutRequest{AmountUSD: 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("payout status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if fake.count() != 1 {
		t.Fatalf("neutral payout transfers = %d, want 1", fake.count())
	}
	rec, err := d.Balances.GetBalance(ctx, provSR.AccountID)
	if err != nil {
		t.Fatalf("read provider balance: %v", err)
	}
	if rec.BalanceMicro != 3_000_000 {
		t.Fatalf("provider balance after $2 payout = %d, want 3_000_000", rec.BalanceMicro)
	}
}

// ─── structural proof: core imports no concrete processor package ─────────────

// TestSubstitute_CoreHasNoConcreteProcessorImport parses the core package's own NON-test source
// and asserts none of it imports internal/pay/polar (the concrete processor). The seam core holds
// is the interface package internal/pay ONLY; a concrete processor is wired in the gateway factory,
// never compiled into core. This is the structural guarantee behind the behavioral proofs above.
func TestSubstitute_CoreHasNoConcreteProcessorImport(t *testing.T) {
	const forbidden = "github.com/3dl-dev/freerouter/internal/pay/polar"

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read core package dir: %v", err)
	}
	fset := token.NewFileSet()
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		scanned++
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if path == forbidden {
				t.Errorf("%s imports the concrete processor %q — core must depend only on the neutral pay.* seam, not a shipped processor", name, forbidden)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("scanned 0 core source files — the structural guard is vacuous")
	}
}
