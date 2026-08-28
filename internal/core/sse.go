package core

import (
	"fmt"
	"net/http"
)

// sseWriter is freerouter's flush-after-every-event SSE primitive. Its shape is
// INHERITED VERBATIM from forge's proven streaming path
// (forge/internal/handler/sse.go) per docs/design/serverless-hosting.md §2 — the
// load-bearing rules are:
//
//   - the ResponseWriter MUST implement http.Flusher, else streaming is impossible;
//   - set X-Accel-Buffering: no to defeat nginx/Azure proxy buffering;
//   - commit 200 and flush the headers BEFORE any body byte, so the client sees the
//     status line immediately;
//   - write each `data:` event and then Flush(), so bytes reach the client per event
//     instead of being buffered until the handler returns.
//
// This primitive is HOST-AGNOSTIC: it only needs an http.Flusher. On Azure FC1 the
// custom-handler proxy (host.json enableProxyingHttpRequest:true) hands the Go
// handler the real ResponseWriter, so these flushes stream end-to-end; on a plain
// local/container server they stream natively. No host coupling leaks into core.
type sseWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

// newSSEWriter prepares w for Server-Sent Events. It errors if the writer cannot
// stream (no http.Flusher), commits the SSE headers, and flushes them immediately.
func newSSEWriter(w http.ResponseWriter) (*sseWriter, error) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("streaming unsupported: ResponseWriter is not an http.Flusher")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Defeat proxy buffering (nginx / Azure front ends). Without this the stream
	// can be buffered whole and defeat the point of streaming.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	return &sseWriter{w: w, flusher: f}, nil
}

// writeData writes one `data: <payload>` event and flushes it to the client.
func (s *sseWriter) writeData(payload string) error {
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", payload); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

// writeDone writes the terminal `data: [DONE]` sentinel (oracle.md §1.2) and flushes.
func (s *sseWriter) writeDone() error {
	if _, err := fmt.Fprint(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}
