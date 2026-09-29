package adapter

import (
	"context"
	"io"
)

// audio.go adds an OPTIONAL adapter capability: OpenAI-compatible audio round-trips —
// POST /audio/speech (text-to-speech, streamed audio bytes back) and POST /audio/transcriptions
// (speech-to-text, multipart in). Like embeddings it is NOT part of the core Provider interface;
// a vendor adapter MAY additionally implement AudioProvider and the router type-asserts for it.
//
// BOUNDARY (identical to the rest of this package): an AudioProvider TALKS to a vendor; it NEVER
// meters. Bodies are relayed as opaque bytes — the router (not the adapter) counts characters /
// seconds and the in-repo meter prices them. No type here carries cost, wallet or tenant fields.

// AudioProvider is the OPTIONAL audio capability.
type AudioProvider interface {
	// Speech performs one /audio/speech round-trip and returns the vendor's response with the
	// body UNREAD, so the caller can stream audio bytes to the client as they arrive. A non-2xx
	// vendor reply is returned as a *ProviderError (body closed).
	Speech(ctx context.Context, req SpeechRequest) (*AudioResponse, error)
	// Transcribe performs one /audio/transcriptions round-trip with an already-built multipart
	// body (ContentType carries the boundary) and returns the vendor's response body verbatim.
	Transcribe(ctx context.Context, req TranscribeRequest) (*AudioResponse, error)
}

// SpeechRequest is the OpenAI /audio/speech request as a generic JSON object (model, input,
// voice, response_format, speed, plus any vendor-specific field) so nothing a drop-in client
// sends is dropped. Model has already been rewritten to the vendor's wire id.
type SpeechRequest struct {
	Fields map[string]any
}

// TranscribeRequest is a ready-to-send multipart/form-data body whose "model" part already
// carries the vendor's wire id.
type TranscribeRequest struct {
	ContentType string // multipart/form-data; boundary=...
	Body        []byte
}

// AudioResponse is a vendor audio reply: status is always 2xx here (errors are *ProviderError).
// Body is the caller's to close.
type AudioResponse struct {
	ContentType string
	Body        io.ReadCloser
}
