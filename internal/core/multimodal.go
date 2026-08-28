package core

// multimodal.go implements freerouter's first-class handling of OpenAI/OpenRouter MULTIMODAL
// message content (parity epic #4). A message's `content` is EITHER a plain string OR an array
// of content PARTS (text / image_url / file / audio / video); freerouter carries it as raw JSON
// (openai.go ChatMessage.Content) so an image or file part reaches the upstream unchanged —
// nothing is reshaped or dropped. This file adds the one piece that makes multimodal MORE than
// blind passthrough:
//
//   - INGRESS request-shape validation — a structurally-malformed image part (an `image_url`
//     part missing the oracle-REQUIRED `image_url.url`) is a client 400, caught before any
//     reservation is taken (validateMultimodal). A well-formed part array — with any modality
//     the oracle allows — is forwarded verbatim; unknown/forward-compat part types are NOT
//     rejected (the upstream provider or its adapter decides what it supports).
//
// The wire shape mirrors the oracle ChatContentItems discriminated union (docs/design/
// openrouter-parity.md epic #4; test/oracle/openrouter/openapi.json): ChatContentText {type,
// text}, ChatContentImage {type:"image_url", image_url:{url, detail?}}, ChatContentFile
// {type:"file", file:{file_data|file_id, filename?}}, ….
//
// DEFERRED (noted for follow-up): the `file-parser` plugin (server-side PDF/document text
// extraction) is a heavier, backend-bearing feature. Its REQUEST shape (a `file` content part +
// a `plugins:[{id:"file-parser"}]` entry) rides through verbatim (content raw JSON, plugins in
// Extra) and its plugin config is oracle-shape-checked in the parity harness, but freerouter
// performs NO extraction here — a provider with native document support handles the file part,
// others receive it and may reject it. Server-side parsing is a later/reserved integration.

import (
	"encoding/json"
	"fmt"
)

// contentPart is the subset of an OpenAI/OpenRouter content-part object freerouter INSPECTS for
// ingress validation. It intentionally decodes only `type` and the `image_url` object; every
// other part (text/file/audio/video and any forward-compat type) and every other field is
// tolerated and left untouched — freerouter reshapes no multimodal content, it only rejects a
// structurally-malformed image part before metering.
type contentPart struct {
	Type     string `json:"type"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail,omitempty"`
	} `json:"image_url,omitempty"`
}

// decodeContentParts decodes a message content value as a PART ARRAY, returning (parts, true)
// only when content is a JSON array. A plain-string content (the scalar form) or absent content
// returns (nil, false) — the caller treats those as non-multimodal and leaves them alone.
func decodeContentParts(raw json.RawMessage) ([]contentPart, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	// A scalar string body is the non-multipart form; only an array is a content-part list.
	if raw[0] != '[' {
		return nil, false
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, false
	}
	return parts, true
}

// validateMultimodal checks every message's multipart content for the one structural invariant
// the oracle declares REQUIRED on an image part: an `image_url` part MUST carry a non-empty
// `image_url.url` (ChatContentImage.image_url.required = [url]). A violation is a client 400
// (returned as an error the caller surfaces pre-reservation, exactly like a malformed
// response_format). It validates ONLY that invariant: it never rejects a non-image part, an
// unknown/forward-compat part type, or a well-formed image part with a data: or https URL — so a
// legitimate multimodal request is never blocked, and image parts are guaranteed to reach egress
// intact. It NEVER mutates the request.
func validateMultimodal(messages []ChatMessage) error {
	for i, m := range messages {
		parts, ok := decodeContentParts(m.Content)
		if !ok {
			continue
		}
		for j, p := range parts {
			if p.Type == "image_url" {
				if p.ImageURL == nil || p.ImageURL.URL == "" {
					return fmt.Errorf("messages[%d].content[%d]: image_url part requires a non-empty url", i, j)
				}
			}
		}
	}
	return nil
}

// hasImageContent reports whether any message carries an image_url content part — used by tests
// (and available to future capability routing) to detect a vision request. It never mutates.
func hasImageContent(messages []ChatMessage) bool {
	for _, m := range messages {
		parts, ok := decodeContentParts(m.Content)
		if !ok {
			continue
		}
		for _, p := range parts {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}
