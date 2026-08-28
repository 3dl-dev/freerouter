package onboardsvc_test

// GROUND SOURCE for the DESCRIPTOR-ACCEPT service path (freerouter-2d6): AcceptDescriptor takes a
// COMPLETE descriptor the caller submits (no server-side generation) and runs the SAME go-live
// machinery — ValidateRaw (incl. the raw metering-leak scan) + never-bill-0 pricing +
// onboarding.Gate (live probe + REAL seam-metering proof) + descstore.Put with owner attribution +
// hot-register. These unit tests drive the service directly over the REAL metertest fixture
// (real meter, real SQLite ledger, real upstream) so nothing at the meter boundary is mocked.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/3dl-dev/freerouter/metering"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/metertest"
	"github.com/3dl-dev/freerouter/internal/onboardsvc"
)

// realPricedBundle is candidateBundle with REAL (non-zero) declared pricing so it clears the
// descriptor-accept never-bill-0 rule; the meter price for the seam proof is set separately.
func realPricedBundle(f *metertest.Fixture) adapter.Onboarding {
	onb := candidateBundle(f)
	onb.Models[0].Pricing = adapter.Pricing{Prompt: "0.000003", Completion: "0.000015"}
	return onb
}

func rawDescriptor(t *testing.T, onb adapter.Onboarding) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(onb)
	if err != nil {
		t.Fatalf("marshal descriptor: %v", err)
	}
	return raw
}

// TestAcceptDescriptor_ValidatesGatesPersistsRoutesAndAttributesOwner is the always-green
// end-to-end proof for the direct-submit path: a real descriptor is accepted, gated (the seam
// proof debits the ledger), persisted with the submitter recorded as owner, and routable.
func TestAcceptDescriptor_ValidatesGatesPersistsRoutesAndAttributesOwner(t *testing.T) {
	f := metertest.New(t)
	store := openStore(t)
	bundle := realPricedBundle(f)
	modelID := bundle.Models[0].ID
	f.Runtime.SetPrice(modelID, metering.Price{InputPerMTok: 3.0, OutputPerMTok: 15.0})

	svc := &onboardsvc.Service{
		Meter:       f.Meter,
		Store:       store,
		ProbeBearer: f.Dev1.Bearer,
		// Generator + Stager nil: the descriptor is submitted directly and the fixture already
		// registered the operator credential for f.Vendor.
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const owner = "provider-acct-owner"
	before := f.TerminusBalanceMicro(t)
	res, err := svc.AcceptDescriptor(ctx, owner, onboardsvc.DescriptorSubmission{
		Descriptor: rawDescriptor(t, bundle),
		Secret:     metertest.OperatorSecret,
	})
	if err != nil {
		t.Fatalf("AcceptDescriptor rejected a good descriptor: %v", err)
	}
	if res.Stage != onboardsvc.StageLive {
		t.Fatalf("stage = %q, want live", res.Stage)
	}
	if !res.Probe.ChatOK || !res.Probe.StreamOK {
		t.Errorf("probe half incomplete: %+v", res.Probe)
	}
	// The seam-metering proof really debited the linked ledger — un-bypassable before go-live.
	if after := f.TerminusBalanceMicro(t); after >= before {
		t.Errorf("gate seam proof did not debit the ledger: before=%d after=%d", before, after)
	}
	// Persisted AND owner-attributed to the submitter.
	if got, ok, err := store.OwnerOf(ctx, f.Vendor); err != nil || !ok || got != owner {
		t.Fatalf("OwnerOf(%q) = %q ok=%v err=%v, want %q", f.Vendor, got, ok, err, owner)
	}
	reloaded := reloadOne(t, store, f.Vendor)
	if reloaded.Provider.Slug != f.Vendor {
		t.Fatalf("reloaded descriptor slug = %q, want %q", reloaded.Provider.Slug, f.Vendor)
	}
}

// TestAcceptDescriptor_RejectsRawMeteringLeak proves the raw-bytes scan catches an injected
// metering key that unmarshalling into the typed struct would silently DROP — nothing goes live.
func TestAcceptDescriptor_RejectsRawMeteringLeak(t *testing.T) {
	f := metertest.New(t)
	store := openStore(t)
	bundle := realPricedBundle(f)

	// Inject a forbidden metering key into the raw descriptor JSON, below the typed schema.
	raw := rawDescriptor(t, bundle)
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal to inject: %v", err)
	}
	obj["cost"] = json.RawMessage(`"0.01"`)
	leaked, _ := json.Marshal(obj)

	svc := &onboardsvc.Service{Meter: f.Meter, Store: store, ProbeBearer: f.Dev1.Bearer}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := svc.AcceptDescriptor(ctx, "provider-acct-owner", onboardsvc.DescriptorSubmission{
		Descriptor: leaked,
		Secret:     metertest.OperatorSecret,
	})
	if err == nil {
		t.Fatal("AcceptDescriptor accepted a descriptor carrying an injected metering key")
	}
	if res.Stage != onboardsvc.StageGate {
		t.Errorf("failure stage = %q, want gate", res.Stage)
	}
	if got, err := store.List(ctx); err != nil || len(got) != 0 {
		t.Fatalf("a leaky descriptor was persisted: %+v (err=%v)", got, err)
	}
}

// TestAcceptDescriptor_RejectsZeroPricing proves the never-bill-0 rule at the service seam.
func TestAcceptDescriptor_RejectsZeroPricing(t *testing.T) {
	f := metertest.New(t)
	store := openStore(t)
	bundle := candidateBundle(f) // candidateBundle prices 0/0

	svc := &onboardsvc.Service{Meter: f.Meter, Store: store, ProbeBearer: f.Dev1.Bearer}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := svc.AcceptDescriptor(ctx, "provider-acct-owner", onboardsvc.DescriptorSubmission{
		Descriptor: rawDescriptor(t, bundle),
		Secret:     metertest.OperatorSecret,
	})
	if err == nil {
		t.Fatal("AcceptDescriptor accepted a zero-priced descriptor (never-bill-0 breached)")
	}
	if res.Stage != onboardsvc.StageGate {
		t.Errorf("failure stage = %q, want gate", res.Stage)
	}
	if got, err := store.List(ctx); err != nil || len(got) != 0 {
		t.Fatalf("a zero-priced descriptor was persisted: %+v (err=%v)", got, err)
	}
}
