package metertest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/3dl-dev/freerouter/internal/adapter"
	"github.com/3dl-dev/freerouter/internal/catalog"
)

// upstreamProvider is a minimal OpenAI-compatible adapter.Provider that egresses to the
// fixture's mock Upstream. It exists so the routing/e2e lanes can drive the REAL router
// end-to-end (POST → seam lifecycle → provider → SSE relay → Settle) with nothing mocked at
// the meter or provider boundary — only the vendor is the in-process mock server.
//
// Unlike the keyless Pollinations reference adapter, this one declares BEARER auth and
// applies the seam-resolved credential at egress (adapter.ApplyAuth over the context
// credential), so a test can prove the operator secret materializes ONLY at the provider
// call and rides out on the wire (Upstream.LastAuthorization). It stamps the operator's
// declared LIST PRICE so catalog.PriceSource can wire real pricing into the meter. It meters
// nothing — a pure translator, exactly like a production vendor adapter.
type upstreamProvider struct {
	baseURL string
	vendor  string // == descriptor slug == credential vendor
	model   string
	pricing adapter.Pricing
}

// Provider returns an adapter.Provider that routes to the fixture's mock upstream, tagged
// with the fixture's vendor/model and the fixture's price expressed as an oracle LIST PRICE.
func (f *Fixture) Provider() adapter.Provider {
	perToken := func(perMTok float64) string {
		return strconv.FormatFloat(perMTok/1_000_000.0, 'g', -1, 64)
	}
	return upstreamProvider{
		baseURL: f.Upstream.URL(),
		vendor:  f.Vendor,
		model:   f.Model,
		pricing: adapter.Pricing{
			Prompt:     perToken(f.price.InputPerMTok),
			Completion: perToken(f.price.OutputPerMTok),
		},
	}
}

// Catalog builds a routing/pricing catalog with the fixture's mock-upstream provider
// registered — the read-only routing config the real core handler consumes.
func (f *Fixture) Catalog(t testing.TB) *catalog.Catalog {
	t.Helper()
	c := catalog.New()
	if err := c.Register(context.Background(), f.Provider()); err != nil {
		t.Fatalf("metertest: register provider in catalog: %v", err)
	}
	return c
}

func (p upstreamProvider) Descriptor() adapter.ProviderDescriptor {
	return adapter.ProviderDescriptor{
		Slug:        p.vendor,
		DisplayName: "Mock Upstream",
		BaseURL:     p.baseURL,
		Auth:        adapter.Auth{Scheme: "bearer"},
		OpenAICompat: adapter.OpenAICompat{
			ChatCompletionsPath: "/v1/chat/completions",
			Streaming:           "sse",
		},
	}
}

func (p upstreamProvider) Models(_ context.Context) ([]adapter.Model, error) {
	return []adapter.Model{{
		ID:            p.model,
		CanonicalSlug: p.model,
		Name:          p.model,
		ContextLength: 8192,
		Architecture: adapter.Architecture{
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
		},
		Pricing:     p.pricing,
		TopProvider: adapter.TopProvider{ContextLength: 8192},
	}}, nil
}

func (p upstreamProvider) Chat(ctx context.Context, in adapter.ChatRequest) (adapter.ChatResponse, error) {
	in.Stream = false
	resp, err := p.post(ctx, in)
	if err != nil {
		return adapter.ChatResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return adapter.ChatResponse{}, fmt.Errorf("metertest upstream: chat -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("metertest upstream: decode chat: %w", err)
	}
	return out, nil
}

func (p upstreamProvider) ChatStream(ctx context.Context, in adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	in.Stream = true
	resp, err := p.post(ctx, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("metertest upstream: stream -> %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk adapter.ChatChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if err := sink(chunk); err != nil {
			return err
		}
	}
	return sc.Err()
}

// post builds and sends the outbound request, applying the seam-resolved credential from
// the egress context per the descriptor's Auth scheme (custody materializes only here).
func (p upstreamProvider) post(ctx context.Context, in adapter.ChatRequest) (*http.Response, error) {
	desc := p.Descriptor()
	// Marshal via ToMap+MapRequest (not adapter.ChatRequest directly) so the fixture
	// faithfully carries the FULL request the way a production adapter does — the long-tail
	// Extra (top-level and per-message) and the descriptor's field-map both apply, instead of
	// silently dropping json:"-" Extra (freerouter-be7).
	m, err := in.ToMap()
	if err != nil {
		return nil, err
	}
	m = adapter.MapRequest(m, desc.OpenAICompat.FieldMap, desc.OpenAICompat.UnsupportedParams)
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+desc.OpenAICompat.ChatCompletionsPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, desc.Auth, secret)
	}
	return http.DefaultClient.Do(req)
}

var _ adapter.Provider = upstreamProvider{}
