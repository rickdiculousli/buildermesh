package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// broadcaster wakes every stream when an event is appended. A stream reads
// what is new from the store itself, after its last seq, so a wake carries
// no data: one lost to a full channel is covered by the one already queued,
// and replay and live share one read path with no gap or repeat.
type broadcaster struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func (b *broadcaster) subscribe() (chan struct{}, func()) {
	c := make(chan struct{}, 1)
	b.mu.Lock()
	b.subs[c] = struct{}{}
	b.mu.Unlock()
	return c, func() { b.mu.Lock(); delete(b.subs, c); b.mu.Unlock() }
}

func (b *broadcaster) notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// event is an event from actor with payload, for a store write to append
// in its own transaction; the caller wakes the streams once it commits.
func event(from, kind, to string, payload map[string]any) store.Event {
	pj, _ := json.Marshal(payload) // maps of strings, numbers and slices always marshal
	return store.Event{From: from, To: to, Kind: kind, PayloadJSON: string(pj)}
}

// emit appends an event from actor and wakes the streams.
func (s *Server) emit(ctx context.Context, from, kind, to string, payload map[string]any) error {
	_, _, err := s.st.AppendEvent(ctx, event(from, kind, to, payload))
	s.bc.notify()
	return err
}

// streamBatch is how many events one read of the log takes.
const streamBatch = 500

// stream is GET /v1/stream?after_seq=N: every event after N in order, then
// each new one as it is appended, as SSE frames "id: <seq>", "event:
// <kind>", "data: <store.Event JSON>", with ": ping" comments between.
// A Last-Event-ID header later than after_seq wins. Each ping rechecks the
// caller, so a revoked box or an expired node token loses its stream.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	after, err := queryInt(r, "after_seq")
	if err != nil {
		return err
	}
	if id, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil && id > after {
		after = id
	}
	rc := http.NewResponseController(w)
	// Subscribe before the first read, so an event appended in between
	// still wakes this stream.
	wake, unsub := s.bc.subscribe()
	defer unsub()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return nil
	}
	ping := time.NewTicker(s.cfg.KeepAlive)
	defer ping.Stop()
	ctx := r.Context()
	for {
		evs, err := s.st.ListEvents(ctx, after, streamBatch, store.EventFilter{})
		if err != nil {
			if ctx.Err() == nil {
				s.cfg.Logf("hub: stream for %s: %v", p.Actor(), err)
			}
			return nil
		}
		for _, e := range evs {
			data, err := json.Marshal(e)
			if err != nil {
				return nil
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, sseField(e.Kind), data); err != nil {
				return nil
			}
			after = e.Seq
		}
		if len(evs) > 0 {
			if err := rc.Flush(); err != nil {
				return nil
			}
		}
		if len(evs) == streamBatch {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-ping.C:
			// The tick also rereads the log, catching rows another writer
			// appended without a wake.
			if err := s.stillValid(ctx, p); err != nil {
				if !errors.Is(err, auth.ErrUnauthenticated) && ctx.Err() == nil {
					s.cfg.Logf("hub: stream for %s: %v", p.Actor(), err)
				}
				return nil
			}
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return nil
			}
			if err := rc.Flush(); err != nil {
				return nil
			}
		}
	}
}

// sseField keeps a value on one SSE line.
func sseField(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' || s[i] == '\r' {
			return strconv.Quote(s)
		}
	}
	return s
}
