package parity_test

import (
	"encoding/json"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/parity"
)

// TestFixturesPresentAndVerified proves the capture landed real oracle data: the manifest
// lists verified fixtures with sha256s, and the live catalog holds a substantial model
// corpus (hundreds of models) — the "prove it on the first capturable surface" mandate.
func TestFixturesPresentAndVerified(t *testing.T) {
	m, err := parity.LoadManifest()
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	verified := 0
	for _, fx := range m.Fixtures {
		if fx.Status == "verified" {
			if fx.SHA256 == "" || fx.Bytes == 0 {
				t.Errorf("verified fixture %q missing sha256/bytes", fx.File)
			}
			verified++
		}
	}
	if verified < 2 {
		t.Errorf("manifest has %d verified fixtures, want >= 2 (models.json + openapi.json)", verified)
	}

	live, err := parity.LoadModels()
	if err != nil {
		t.Fatalf("load models: %v", err)
	}
	if len(live.Data) < 100 {
		t.Errorf("live oracle catalog has %d models, want a substantial corpus (>=100)", len(live.Data))
	}
	t.Logf("oracle corpus: %d captured models; manifest captured_at=%s", len(live.Data), m.CapturedAt)
}

// TestFreerouterParsesEveryOracleModel proves the DROP-IN CONSUME direction: freerouter's
// own model type (internal/adapter.Model) can parse EVERY real model object OpenRouter
// serves, so freerouter can ingest an OpenRouter-shaped catalog without a decode error.
// This is oracle-derived (the corpus is the captured fixture) and covers the whole catalog.
func TestFreerouterParsesEveryOracleModel(t *testing.T) {
	live, err := parity.LoadModels()
	if err != nil {
		t.Fatalf("load models: %v", err)
	}
	parsed := 0
	for i, raw := range live.Data {
		b, err := json.Marshal(raw)
		if err != nil {
			t.Fatalf("re-marshal oracle model %d: %v", i, err)
		}
		// Lenient parse (unknown oracle fields like benchmarks/reasoning are expected and
		// tolerated) — the assertion is only that freerouter's typed fields decode cleanly.
		var m adapter.Model
		if err := json.Unmarshal(b, &m); err != nil {
			t.Errorf("freerouter adapter.Model failed to parse oracle model %q: %v", raw["id"], err)
			continue
		}
		if m.ID == "" {
			t.Errorf("oracle model %q parsed with empty ID", raw["id"])
		}
		parsed++
	}
	if parsed != len(live.Data) {
		t.Errorf("freerouter parsed %d/%d oracle models", parsed, len(live.Data))
	}
	t.Logf("freerouter adapter.Model parsed %d/%d captured oracle models", parsed, len(live.Data))
}
