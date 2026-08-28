package peer

import (
	"context"
	"sync"
)

// Relay is the minimal nostr relay client seam the discovery Worker subscribes through. A real
// backing implementation is a NIP-01 websocket relay (REQ/EVENT/EOSE framing over wss://); the
// Worker is agnostic to transport — it only needs a channel of events. StubRelay below is an
// in-process implementation satisfying the same interface, standing in for a real relay in tests
// ("an in-process relay stub is fine for tests" — freerouter-dd9).
type Relay interface {
	// Subscribe returns a channel of events observed on the relay. The channel closes when ctx
	// is done or the relay itself shuts down.
	Subscribe(ctx context.Context) (<-chan Event, error)
}

// StubRelay is an in-process Relay: Publish fans an event out to every currently-active
// subscriber. It has no network component — it exists so tests (and, if wired that way in a
// single process, a self-federating instance) can drive real Subscribe/Publish semantics without
// a live relay server.
type StubRelay struct {
	mu   sync.Mutex
	subs []chan Event
}

// NewStubRelay constructs an empty in-process relay.
func NewStubRelay() *StubRelay {
	return &StubRelay{}
}

// Subscribe registers a new subscriber channel. It is removed automatically when ctx is done.
func (r *StubRelay) Subscribe(ctx context.Context) (<-chan Event, error) {
	ch := make(chan Event, 16)
	r.mu.Lock()
	r.subs = append(r.subs, ch)
	r.mu.Unlock()
	go func() {
		<-ctx.Done()
		r.remove(ch)
	}()
	return ch, nil
}

// Publish delivers an event to every active subscriber. Non-blocking: a subscriber whose buffer
// is full drops the event rather than stalling the publisher (best-effort fan-out, matching a
// real relay's behavior under a slow reader).
func (r *StubRelay) Publish(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (r *StubRelay) remove(target chan Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.subs[:0]
	for _, ch := range r.subs {
		if ch != target {
			out = append(out, ch)
		}
	}
	r.subs = out
	close(target)
}
