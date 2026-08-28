package core_test

// GROUND SOURCE (real linked SQLite meter, nothing mocked at the meter boundary): the
// supply-side EARNING ACCRUAL (freerouter-656). A consumer chat routed through a
// PROVIDER-OWNED vendor settles the full cost against the consumer's nested sub-wallet AND
// credits the owning provider tenant its share (settled_cost − operator_spread), both read
// back from the in-repo metering ledger. A vendor with no provider owner, and the flag turned
// off, both accrue nothing. The credit is the metering library's own balance-add (metering.Runtime.Credit)
// through the seam — freerouter reimplements no metering and holds no earning ledger.

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/core"
	"github.com/3dl-dev/freerouter/internal/descstore"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/provision"
)

const testOperatorSpread = 0.20

// accrualSetup builds the REAL metered handler over the fixture's linked SQLite meter plus a
// real DevProvisioner (over the SAME runtime) and a real durable descriptor store used for the
// vendor→owner lookup. It provisions a provider tenant, records it as owner of the fixture's
// vendor when ownVendor is true, and returns the handler, the provider account id, and the
// price the meter settles on. Everything at the meter boundary is real.
func accrualSetup(t *testing.T, f *metertest.Fixture, accrual, ownVendor bool) (http.Handler, string, metering.Price) {
	t.Helper()
	ctx := context.Background()

	cat := f.Catalog(t)
	price, ok := cat.PriceSource().Price(f.Model)
	if !ok {
		t.Fatalf("catalog has no price for %q", f.Model)
	}
	f.Runtime.SetPrice(f.Model, price)

	// Real provisioner over the SAME linked runtime — its AccrueProviderEarning credits the
	// provider through the metering library's ledger (Runtime.Credit), the same store the meter debits.
	prov := provision.NewDev(f.Runtime, f.Meter)
	sr, err := prov.SignupProvider(ctx, "acme")
	if err != nil {
		t.Fatalf("signup provider: %v", err)
	}

	// Real durable descriptor store (freerouter's product catalog) for the owner lookup.
	store, err := descstore.Open(metering.BackendSQLite, filepath.Join(t.TempDir(), "descriptors.db"))
	if err != nil {
		t.Fatalf("open descstore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Put(ctx, ownerBundle(f.Vendor, f.Model)); err != nil {
		t.Fatalf("put descriptor: %v", err)
	}
	if ownVendor {
		if err := store.SetOwner(ctx, f.Vendor, sr.AccountID); err != nil {
			t.Fatalf("set owner: %v", err)
		}
	}

	h := core.NewHandler(core.Config{
		Meter:           f.Meter,
		Catalog:         cat,
		Provisioner:     prov,
		Owners:          store,
		ProviderAccrual: accrual,
		OperatorSpread:  testOperatorSpread,
		Now:             func() time.Time { return time.Unix(1700000000, 0) },
		NewID:           func() string { return "chatcmpl-test" },
	})
	return h, sr.AccountID, price
}

// providerBalanceMicro reads a provider account's balance straight from the in-repo metering ledger
// (a provider account is its own billing terminus, so its account id is the balance key).
func providerBalanceMicro(t *testing.T, f *metertest.Fixture, accountID string) int64 {
	t.Helper()
	rec, err := f.Runtime.Balances.GetBalance(context.Background(), accountID)
	if err != nil {
		t.Fatalf("read provider balance %q: %v", accountID, err)
	}
	return rec.BalanceMicro
}

func postChat(t *testing.T, url, model string, stream bool) *http.Response {
	t.Helper()
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hello provider earning"}]`
	if stream {
		body += `,"stream":true`
	}
	body += `}`
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+metertest.DevKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	return resp
}

// TestProviderAccrual_NonStreamSplitsSettledCost is the core money-split DoD: a buffered chat
// through a provider-owned vendor debits the consumer terminus the FULL settled cost and
// credits the provider EXACTLY (settled cost − operator spread), both verified against the
// linked ledger. The two legs sum to the settled cost with no micro lost.
func TestProviderAccrual_NonStreamSplitsSettledCost(t *testing.T) {
	f := metertest.New(t)
	h, providerID, price := accrualSetup(t, f, true /*accrual*/, true /*ownVendor*/)
	srv := httptest.NewServer(h)
	defer srv.Close()

	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	costMicro := int64(price.CostUSD(pt, ct, 0, 0) * 1_000_000)
	if costMicro <= 0 {
		t.Fatalf("test needs a positive settled cost, got %d", costMicro)
	}
	operatorCut := int64(math.Round(float64(costMicro) * testOperatorSpread))
	wantShare := costMicro - operatorCut

	startTerminus := f.TerminusBalanceMicro(t)
	if got := providerBalanceMicro(t, f, providerID); got != 0 {
		t.Fatalf("provider starts at %d, want 0", got)
	}

	resp := postChat(t, srv.URL, f.Model, false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Consumer debited the FULL settled cost (the operator's margin is not skimmed off the debit).
	if got := f.TerminusBalanceMicro(t); got != startTerminus-costMicro {
		t.Fatalf("consumer terminus = %d, want %d (full settled cost %d debited)", got, startTerminus-costMicro, costMicro)
	}
	// Provider credited EXACTLY the share; operator keeps the rest; the two sum to the cost.
	gotShare := providerBalanceMicro(t, f, providerID)
	if gotShare != wantShare {
		t.Fatalf("provider earned %d, want %d (cost %d − operator cut %d)", gotShare, wantShare, costMicro, operatorCut)
	}
	if gotShare+operatorCut != costMicro {
		t.Fatalf("split inconsistent: share %d + operator %d != cost %d", gotShare, operatorCut, costMicro)
	}
	// Accrual is a ledger CREDIT, not a usage event — still exactly one recorded event (the
	// consumer debit), proving freerouter stood up no second metering path.
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1 (accrual credits balance, records no usage)", f.RecordedEventCount())
	}
}

// TestProviderAccrual_StreamCreditsOwner proves the streaming settle path accrues too: a
// streamed chat through a provider-owned vendor credits the provider its share.
func TestProviderAccrual_StreamCreditsOwner(t *testing.T) {
	f := metertest.New(t)
	h, providerID, price := accrualSetup(t, f, true, true)
	srv := httptest.NewServer(h)
	defer srv.Close()

	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	costMicro := int64(price.CostUSD(pt, ct, 0, 0) * 1_000_000)
	wantShare := costMicro - int64(math.Round(float64(costMicro)*testOperatorSpread))

	resp := postChat(t, srv.URL, f.Model, true)
	defer resp.Body.Close()
	if ctHdr := resp.Header.Get("Content-Type"); ctHdr != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ctHdr)
	}
	// Drain the stream so settle (and thus accrual) has run before we read balances.
	readSSEChunks(t, resp.Body)

	if got := providerBalanceMicro(t, f, providerID); got != wantShare {
		t.Fatalf("provider earned %d after stream, want %d", got, wantShare)
	}
}

// TestProviderAccrual_OperatorOwnedVendorAccruesNothing: a vendor with a stored descriptor but
// NO provider owner (an operator-seeded vendor) credits no provider — the provider account that
// exists stays at zero, and the consumer is still debited normally.
func TestProviderAccrual_OperatorOwnedVendorAccruesNothing(t *testing.T) {
	f := metertest.New(t)
	h, providerID, _ := accrualSetup(t, f, true /*accrual*/, false /*ownVendor: no owner set*/)
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp := postChat(t, srv.URL, f.Model, false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := providerBalanceMicro(t, f, providerID); got != 0 {
		t.Fatalf("provider earned %d for an operator-owned vendor, want 0", got)
	}
	if f.RecordedEventCount() != 1 {
		t.Fatalf("recorded events = %d, want 1", f.RecordedEventCount())
	}
}

// TestProviderAccrual_FlagOffNoAccrual: with the flag OFF, even a provider-owned vendor credits
// nothing — the consumer still pays the full cost, the operator keeps everything.
func TestProviderAccrual_FlagOffNoAccrual(t *testing.T) {
	f := metertest.New(t)
	h, providerID, price := accrualSetup(t, f, false /*accrual OFF*/, true /*ownVendor*/)
	srv := httptest.NewServer(h)
	defer srv.Close()

	pt, ct := f.Upstream.PromptTokens, f.Upstream.CompletionTokens
	costMicro := int64(price.CostUSD(pt, ct, 0, 0) * 1_000_000)
	startTerminus := f.TerminusBalanceMicro(t)

	resp := postChat(t, srv.URL, f.Model, false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Consumer still debited the full cost; provider earns nothing with accrual off.
	if got := f.TerminusBalanceMicro(t); got != startTerminus-costMicro {
		t.Fatalf("consumer terminus = %d, want %d", got, startTerminus-costMicro)
	}
	if got := providerBalanceMicro(t, f, providerID); got != 0 {
		t.Fatalf("provider earned %d with the flag off, want 0", got)
	}
}

// ownerBundle is a minimal valid onboarding bundle for the descriptor store's owner lookup.
func ownerBundle(vendor, model string) adapter.Onboarding {
	return adapter.Onboarding{
		Provider: adapter.ProviderDescriptor{
			Slug:        vendor,
			DisplayName: "Vendor " + vendor,
			BaseURL:     "https://" + vendor + ".example.com/v1",
			Auth:        adapter.Auth{Scheme: "bearer", CredentialSource: "operator", KeyEnv: "X_" + vendor + "_KEY"},
			OpenAICompat: adapter.OpenAICompat{
				ChatCompletionsPath: "/chat/completions",
				Discovery:           "static",
				Streaming:           "sse",
			},
			DataPolicy: adapter.DataPolicy{Retention: "unknown"},
		},
		Models: []adapter.Model{{
			ID:            model,
			CanonicalSlug: model,
			Name:          "Model",
			ContextLength: 8192,
			Architecture:  adapter.Architecture{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
			Pricing:       adapter.Pricing{Prompt: "0.000001", Completion: "0.000002"},
		}},
	}
}

// compile-time: the descriptor store satisfies core's owner-lookup seam with no shim.
var _ core.OwnerLookup = (descstore.Store)(nil)
