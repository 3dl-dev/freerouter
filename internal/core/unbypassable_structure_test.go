package core_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUnbypassable_ProviderEgressOnlyThroughGate is the STRUCTURAL half of the C-6
// un-bypassability proof (the behavioral half is TestUnbypassable_NoEgressWithoutReserve).
// It asserts that the only place the core package invokes a provider's egress methods
// (Provider.Chat / Provider.ChatStream) is egress.go — the file that gates every call
// behind meteredEgress, which cannot be constructed without a live reservation. If a future
// edit calls a provider from anywhere else (a path that could skip Reserve), this fails and
// names the file, catching the boundary crossing at review time.
func TestUnbypassable_ProviderEgressOnlyThroughGate(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read core dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "egress.go" {
			continue // the sole, reservation-gated egress site
		}
		b, err := os.ReadFile(filepath.Clean(name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		src := string(b)
		for _, call := range []string{".Chat(", ".ChatStream(", ".Embeddings("} {
			if strings.Contains(src, call) {
				t.Errorf("%s calls provider egress %q outside egress.go — every provider call must go through the reservation-gated meteredEgress (C-6)", name, call)
			}
		}
	}
}
