package metering

import "sync"

// Price holds per-million-token USD rates for one catalog model. The host's catalog
// supplies these; the meter uses them to compute the authoritative billed cost.
type Price struct {
	InputPerMTok      float64
	OutputPerMTok     float64
	CacheReadPerMTok  float64
	CacheWritePerMTok float64
}

// CostUSD computes the USD cost for the given token counts: Σ tokens × perMTok / 1e6.
func (p Price) CostUSD(inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int) float64 {
	return float64(inputTokens)*p.InputPerMTok/1_000_000.0 +
		float64(outputTokens)*p.OutputPerMTok/1_000_000.0 +
		float64(cacheReadTokens)*p.CacheReadPerMTok/1_000_000.0 +
		float64(cacheWriteTokens)*p.CacheWritePerMTok/1_000_000.0
}

// PriceSource resolves an OPAQUE pricing key to its Price. Implemented by the host
// (or the StaticPrices helper for dev/tests).
//
// The key is a host-supplied ENDPOINT identity, treated here as an opaque string —
// the library attaches no meaning to its structure and no host concept (vendor,
// endpoint, catalog) enters the library as a type. The meter composes the lookup key
// from a settle's served endpoint (its Usage.Vendor + a separator + Usage.ModelID);
// so the SAME model id served by two different endpoints prices at each endpoint's
// own rate. When a composite key is not registered, the meter retries with the bare
// model id (see Meter.Settle / lookupPrice), so a source keyed on bare model ids
// still prices — a single-endpoint deployment needs no composite keys at all.
type PriceSource interface {
	Price(key string) (Price, bool)
}

// StaticPrices is an in-memory PriceSource for dev and tests.
type StaticPrices struct {
	mu sync.RWMutex
	m  map[string]Price
}

// NewStaticPrices returns an empty StaticPrices.
func NewStaticPrices() *StaticPrices { return &StaticPrices{m: make(map[string]Price)} }

// Set registers the price for a key (a bare model id, or a composite endpoint key).
func (s *StaticPrices) Set(key string, p Price) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = p
}

// Price implements PriceSource.
func (s *StaticPrices) Price(key string) (Price, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.m[key]
	return p, ok
}
