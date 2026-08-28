package pay_test

// Test bar #3: the provider payout-destination store set/get round-trips.

import (
	"context"
	"testing"

	"github.com/3dl-dev/freerouter/internal/pay"
)

func TestMemoryDestinationStore_RoundTrip(t *testing.T) {
	ctx := context.Background()
	s := pay.NewMemoryDestinationStore()

	// Absent provider → not set.
	if _, ok, err := s.GetDestination(ctx, "provider-acme-1"); err != nil || ok {
		t.Fatalf("unset destination: ok=%v err=%v, want ok=false", ok, err)
	}

	if err := s.SetDestination(ctx, "provider-acme-1", "polar_conn_abc"); err != nil {
		t.Fatalf("set destination: %v", err)
	}
	got, ok, err := s.GetDestination(ctx, "provider-acme-1")
	if err != nil || !ok || got != "polar_conn_abc" {
		t.Fatalf("get destination = %q ok=%v err=%v, want polar_conn_abc/true", got, ok, err)
	}

	// Overwrite.
	if err := s.SetDestination(ctx, "provider-acme-1", "polar_conn_xyz"); err != nil {
		t.Fatalf("overwrite destination: %v", err)
	}
	if got, _, _ := s.GetDestination(ctx, "provider-acme-1"); got != "polar_conn_xyz" {
		t.Fatalf("after overwrite = %q, want polar_conn_xyz", got)
	}

	// Isolation between providers.
	if _, ok, _ := s.GetDestination(ctx, "provider-other-2"); ok {
		t.Fatal("a different provider unexpectedly has a destination")
	}
}
