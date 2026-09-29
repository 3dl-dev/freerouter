package deepinfra

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// audio.go adds DeepInfra's OPTIONAL adapter.AudioProvider capability: its OpenAI-compatible
// /v1/openai/audio/speech and /v1/openai/audio/transcriptions. Pure translation + bearer
// injection; it NEVER meters (characters/seconds are counted and priced by the router + meter).

const (
	SpeechPath        = "/audio/speech"
	TranscriptionPath = "/audio/transcriptions"
)

// Speech POSTs the JSON body and hands back the response with its body unread (streamed).
func (a *Adapter) Speech(ctx context.Context, in adapter.SpeechRequest) (*adapter.AudioResponse, error) {
	body, err := json.Marshal(in.Fields)
	if err != nil {
		return nil, err
	}
	return a.audioPost(ctx, SpeechPath, "application/json", "audio/*, application/json", body)
}

// Transcribe POSTs the prepared multipart body.
func (a *Adapter) Transcribe(ctx context.Context, in adapter.TranscribeRequest) (*adapter.AudioResponse, error) {
	return a.audioPost(ctx, TranscriptionPath, in.ContentType, "application/json, text/plain", in.Body)
}

func (a *Adapter) audioPost(ctx context.Context, path, contentType, accept string, body []byte) (*adapter.AudioResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", accept)
	if secret, ok := adapter.ProviderCredential(ctx); ok {
		adapter.ApplyAuth(req, a.Descriptor().Auth, secret)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("deepinfra: post %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, adapter.NewProviderError(Slug, resp.StatusCode, fmt.Errorf("deepinfra: %s -> %d: %s", path, resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	return &adapter.AudioResponse{ContentType: resp.Header.Get("Content-Type"), Body: resp.Body}, nil
}

var _ adapter.AudioProvider = (*Adapter)(nil)
