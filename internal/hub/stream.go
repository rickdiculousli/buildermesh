package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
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

// logKindRE is the shape of a kind a box or the operator appends: dotted,
// lowercase, like repo.landed.
var logKindRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z0-9_-]+)+$`)

// appendEvent is POST /v1/events: a box daemon or the operator records an
// event no node is behind, from its own actor; a repeated idempotency key
// appends nothing. A node emits only through its own node's route.
func (s *Server) appendEvent(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if p.Kind == auth.KindNode {
		return forbidden("node %s may not append mesh events; emit on its own node", p.NodePath)
	}
	var req AppendEventRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if !logKindRE.MatchString(req.Kind) || strings.HasPrefix(req.Kind, "stream.") {
		return badRequest("event kind %q, want a dotted kind like repo.landed", req.Kind)
	}
	if req.PayloadJSON != "" {
		var obj map[string]any
		if err := json.Unmarshal([]byte(req.PayloadJSON), &obj); err != nil {
			return badRequest("payload is not a JSON object: %v", err)
		}
	}
	seq, dup, err := s.st.AppendEvent(r.Context(), store.Event{From: p.Actor(), Kind: req.Kind, Text: req.Text,
		PayloadJSON: req.PayloadJSON, IdempotencyKey: req.IdempotencyKey})
	if err != nil {
		return err
	}
	if !dup {
		s.bc.notify()
	}
	return ok(w, EventReply{Seq: seq, Dup: dup})
}

// eventsMax is the most events GET /v1/events returns.
const eventsMax = 200

// recentEvents is GET /v1/events?node=&kind=&limit=: the newest events
// (limit 50 by default, at most eventsMax), oldest of them first, about a
// node and of a kind when given. A node reads only its own and its
// tree's (node defaults to its own path); a box or the operator any.
func (s *Server) recentEvents(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	q := r.URL.Query()
	node, kind := q.Get("node"), q.Get("kind")
	limit, err := queryInt(r, "limit")
	if err != nil {
		return err
	}
	if limit < 0 || limit > eventsMax {
		return badRequest("limit %d: want 0 to %d", limit, eventsMax)
	}
	if node != "" && !auth.ValidNodePath(node) {
		return badRequest("node %q is not a node path", node)
	}
	if p.Kind == auth.KindNode {
		if node == "" {
			node = p.NodePath
		}
		if node != p.NodePath && !strings.HasPrefix(node, p.NodePath+".") {
			return forbidden("node %s may read only its own tree's events, not %s's", p.NodePath, node)
		}
	}
	evs, err := s.st.RecentEvents(r.Context(), node, kind, int(limit))
	if err != nil {
		return err
	}
	return ok(w, evs)
}

// streamBatch is how many events one read of the log takes.
const streamBatch = 500

// stream is GET /v1/stream?after_seq=N (or ?tail=1): every event after N in
// order (or only events appended after subscribing when tail=1 and no
// after_seq/Last-Event-ID is given), then each new one as it is appended,
// as SSE frames "id: <seq>", "event: <kind>", "data: <store.Event JSON>",
// with ": ping" comments between. A Last-Event-ID header later than
// after_seq wins. A caller past the end of the log (the hub's database was
// recreated) gets a StreamReset frame first and the log from its start.
// Each ping rechecks the caller, so a revoked box or an expired node token
// loses its stream.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	after, err := queryInt(r, "after_seq")
	if err != nil {
		return err
	}
	if id, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil && id > after {
		after = id
	}
	tail := queryBool(r, "tail") && after == 0 && r.URL.Query().Get("after_seq") == "" && r.Header.Get("Last-Event-ID") == ""
	rc := http.NewResponseController(w)
	// Subscribe before reading LastEventSeq or the first batch, so an event
	// appended in between still wakes this stream.
	wake, unsub := s.bc.subscribe()
	defer unsub()
	last, err := s.st.LastEventSeq(r.Context())
	if err != nil {
		return err
	}
	if tail {
		after = last
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return nil
	}
	if after > last {
		data, _ := json.Marshal(store.Event{At: s.now(), From: "hub", Kind: StreamReset, PayloadJSON: fmt.Sprintf(`{"after_seq":%d,"last_seq":%d}`, after, last)})
		if _, err := fmt.Fprintf(w, "id: 0\nevent: %s\ndata: %s\n\n", StreamReset, data); err != nil {
			return nil
		}
		if err := rc.Flush(); err != nil {
			return nil
		}
		after = 0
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
			// t3-done's thread titles and reply excerpts are for boxes (Helm), not agent sessions.
			if p.Kind == auth.KindNode && e.Kind == "t3.thread" {
				after = e.Seq
				continue
			}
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
