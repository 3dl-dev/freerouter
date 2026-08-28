package peer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// Transport is peer egress's ONLY HTTP/SSE mechanics — the single place a peer's
// OpenAI-compatible wire is spoken. It is deliberately the whole of "transport/connection/
// stream state" for a federated peer (freerouter-74a outcome): internal/adapter/peer's
// Adapter is a THIN shim that holds a descriptor + model list and delegates every Chat/
// ChatStream call here, exactly as the reviewed federation design requires (R2,
// docs/design/federation-settlement.md): "Peer settlement lives in internal/peer/, NOT in
// the adapter — adapters stay stateless; the peer adapter's ChatStream is a thin wrapper
// into internal/peer/."
//
// This item (74a) carries NO settlement — Transport streams chunks with zero per-chunk
// gating. freerouter-971 (per-chunk EIP-3009 voucher settlement) hooks its withhold-until-
// paid logic by wrapping the sink passed to ChatStream, entirely inside this package; it
// will not touch internal/adapter/peer or the adapter.Provider contract.
//
// A peer's descriptor is exactly what internal/peer/ad.go's Ad.ToDescriptorSubmission
// already produces for the shipped descriptor-accept gate (Auth.Scheme "none", BaseURL +
// ChatCompletionsPath from the ad) — Transport takes that SAME adapter.ProviderDescriptor,
// so a peer catalog entry (vendor=peer:<pubkey>) resolves to its endpoint through the one
// descriptor shape the whole adapter package already understands. No new resolution
// machinery is introduced.
type Transport struct {
	HTTP *http.Client
}

// NewTransport builds a Transport. A nil httpClient defaults to http.DefaultClient,
// mirroring internal/adapter/generic's Adapter.
func NewTransport(httpClient *http.Client) *Transport {
	return &Transport{HTTP: httpClient}
}

func (t *Transport) httpClient() *http.Client {
	if t.HTTP != nil {
		return t.HTTP
	}
	return http.DefaultClient
}

// Chat performs one non-streaming OpenAI-compatible round trip against the peer described
// by desc. It computes no cost and stores nothing — a pure translation, identical in shape
// to internal/adapter/generic.Adapter.Chat but housed here per the R2 boundary.
func (t *Transport) Chat(ctx context.Context, desc adapter.ProviderDescriptor, in adapter.ChatRequest) (adapter.ChatResponse, error) {
	in.Stream = false
	body, err := buildBody(desc, in)
	if err != nil {
		return adapter.ChatResponse{}, err
	}
	resp, err := t.post(ctx, desc, body)
	if err != nil {
		return adapter.ChatResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return adapter.ChatResponse{}, adapter.NewProviderError(desc.Slug, resp.StatusCode,
			fmt.Errorf("peer: %q chat -> %d: %s", desc.Slug, resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	var out adapter.ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return adapter.ChatResponse{}, fmt.Errorf("peer: %q decode chat: %w", desc.Slug, err)
	}
	frm := desc.OpenAICompat.FinishReasonMap
	for i := range out.Choices {
		out.Choices[i].FinishReason = adapter.ApplyFinishReason(out.Choices[i].FinishReason, frm)
	}
	return out, nil
}

// ChatStream performs a streaming round trip against the peer described by desc, invoking
// sink for each normalized SSE chunk as it arrives (flush-per-event; no accumulation — a
// peer's stream is relayed live, never buffered whole). It stops at the peer's stream end
// or a "[DONE]" sentinel, and stops early if sink returns an error.
//
// sink is the ONE seam freerouter-971's per-chunk settlement gating will wrap (withhold
// chunk N+1 until micropayment N lands) — Transport itself knows nothing about settlement;
// it just relays.
func (t *Transport) ChatStream(ctx context.Context, desc adapter.ProviderDescriptor, in adapter.ChatRequest, sink func(adapter.ChatChunk) error) error {
	in.Stream = true
	body, err := buildBody(desc, in)
	if err != nil {
		return err
	}
	resp, err := t.post(ctx, desc, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return adapter.NewProviderError(desc.Slug, resp.StatusCode,
			fmt.Errorf("peer: %q stream -> %d: %s", desc.Slug, resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	frm := desc.OpenAICompat.FinishReasonMap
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
			continue // tolerate keep-alives / non-JSON comments, exactly as generic.Adapter does
		}
		for i := range chunk.Choices {
			if chunk.Choices[i].FinishReason != nil {
				fr := adapter.ApplyFinishReason(*chunk.Choices[i].FinishReason, frm)
				chunk.Choices[i].FinishReason = &fr
			}
		}
		if err := sink(chunk); err != nil {
			return err
		}
	}
	return sc.Err()
}

// buildBody renders the request to its wire JSON, applying the peer descriptor's field-map
// (the same data-driven translator every adapter uses — a peer descriptor is a descriptor).
func buildBody(desc adapter.ProviderDescriptor, in adapter.ChatRequest) ([]byte, error) {
	m, err := in.ToMap()
	if err != nil {
		return nil, err
	}
	oc := desc.OpenAICompat
	m = adapter.MapRequest(m, oc.FieldMap, oc.UnsupportedParams)
	return json.Marshal(m)
}

// post builds and sends the outbound request, injecting the seam-resolved credential (if
// any) per the descriptor's Auth scheme. A nostr peer ad's Auth.Scheme is always "none"
// (ad.go) — no secret rides the wire for a discovered peer — but Transport itself is
// scheme-agnostic (it applies whatever adapter.Auth the descriptor declares), which is what
// lets the same code path be proven against a bearer-keyed stand-in in tests.
func (t *Transport) post(ctx context.Context, desc adapter.ProviderDescriptor, body []byte) (*http.Response, error) {
	oc := desc.OpenAICompat
	u := desc.BaseURL + oc.ChatCompletionsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, desc.Auth, secret)
	}
	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("peer: %q post chat: %w", desc.Slug, err)
	}
	return resp, nil
}
