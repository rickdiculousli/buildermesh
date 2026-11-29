// Package webv2 is the Live Ops Console: one read-only page and the JSON it
// reads straight from the hub's store (needs you, live leads and their
// trees, routines, specs), refreshed over a small SSE stream of event
// notifications. Every request passes the Host allowlist first.
package webv2

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

//go:embed index.html
var indexHTML []byte

//go:embed app.css
var appCSS []byte

//go:embed app.js
var appJS []byte

// Options is what the console needs beyond the store. Every field is optional.
type Options struct {
	// AllowedHosts are Host headers accepted besides loopback names.
	AllowedHosts []string
	// Stream, when set, serves GET /api/stream instead of the built-in one,
	// which polls the event log every PollEvery.
	Stream    http.Handler
	PollEvery time.Duration // default 2s
	KeepAlive time.Duration // SSE ping interval; default 15s
	// RepoDir is a repo's local checkout, where its docs/proposals are read;
	// "" reads none. Nil uses the registry row's path, "~/" expanded.
	RepoDir func(store.Repo) string
	// ThreadURL is a node's T3 console link, or "". Nil links none.
	ThreadURL func(store.Node) string
	// Now is the clock; nil is the store's (time.Now).
	Now func() time.Time
}

type console struct {
	st   *store.Store
	opts Options
}

// Handler is the console: the page, /api/overview, /api/history, /api/lead/{path}
// and /api/stream, all GET, behind auth.HostAllowlistMiddleware.
func Handler(st *store.Store, opts Options) http.Handler {
	if opts.PollEvery <= 0 {
		opts.PollEvery = 2 * time.Second
	}
	if opts.KeepAlive <= 0 {
		opts.KeepAlive = 15 * time.Second
	}
	if opts.RepoDir == nil {
		opts.RepoDir = defaultRepoDir
	}
	c := &console{st: st, opts: opts}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", static(indexHTML, "text/html; charset=utf-8"))
	mux.HandleFunc("GET /app.css", static(appCSS, "text/css; charset=utf-8"))
	mux.HandleFunc("GET /app.js", static(appJS, "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /api/overview", c.jsonRoute(c.overview))
	mux.HandleFunc("GET /api/history", c.jsonRoute(c.history))
	mux.HandleFunc("GET /api/lead/{path}", c.jsonRoute(c.lead))
	if opts.Stream != nil {
		mux.Handle("GET /api/stream", opts.Stream)
	} else {
		mux.HandleFunc("GET /api/stream", c.stream)
	}
	return auth.HostAllowlistMiddleware(opts.AllowedHosts, secure(mux))
}

// secure sets the headers that keep the page from running or framing
// anything but its own files.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func static(body []byte, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(body)
	}
}

// httpError is an error with the status it answers.
type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

func (c *console) jsonRoute(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err != nil {
			code := http.StatusInternalServerError
			if he, ok := err.(httpError); ok {
				code = he.code
			}
			http.Error(w, err.Error(), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (c *console) now() time.Time {
	if c.opts.Now != nil {
		return c.opts.Now().UTC()
	}
	if c.st.Now != nil {
		return c.st.Now().UTC()
	}
	return time.Now().UTC()
}

// tailSeq is the latest event's seq (0 for none), found by doubling then
// bisecting "is there an event after x", each one primary-key lookup, so it
// never reads the log itself.
func tailSeq(ctx context.Context, st *store.Store) (int64, error) {
	after := func(x int64) (bool, error) {
		evs, err := st.ListEvents(ctx, x, 1, store.EventFilter{})
		return len(evs) > 0, err
	}
	lo, hi := int64(0), int64(1) // an event after lo; none after hi is what's sought
	for {
		ok, err := after(hi)
		if err != nil {
			return 0, err
		}
		if !ok {
			break
		}
		lo, hi = hi, hi*2
	}
	if ok, err := after(0); err != nil || !ok {
		return 0, err
	}
	for hi-lo > 1 { // invariant: an event after lo, none after hi
		mid := lo + (hi-lo)/2
		ok, err := after(mid)
		if err != nil {
			return 0, err
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi, nil
}

// stream is the built-in GET /api/stream: a "hello" frame, then from the
// log's tail one "change" frame per new event carrying its seq, kind and
// node, with ": ping" comments between. It carries no event text and no
// replay: the page refetches what it shows on hello (each reconnect) and
// on change.
func (c *console) stream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	after, err := tailSeq(ctx, c.st)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "retry: 3000\nid: %d\nevent: hello\ndata: {\"seq\":%d}\n\n", after, after)
	if rc.Flush() != nil {
		return
	}
	poll, ping := time.NewTicker(c.opts.PollEvery), time.NewTicker(c.opts.KeepAlive)
	defer poll.Stop()
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case <-poll.C:
			evs, err := c.st.ListEvents(ctx, after, 200, store.EventFilter{})
			if err != nil {
				return
			}
			for _, e := range evs {
				data, _ := json.Marshal(map[string]any{"seq": e.Seq, "kind": e.Kind, "node": eventNode(e)})
				if _, err := fmt.Fprintf(w, "id: %d\nevent: change\ndata: %s\n\n", e.Seq, data); err != nil {
					return
				}
				after = e.Seq
			}
			if len(evs) > 0 && rc.Flush() != nil {
				return
			}
		}
	}
}

// eventNode is the node an event is about: its payload's "node", else a
// node-path actor that sent it.
func eventNode(e store.Event) string {
	var p struct {
		Node string `json:"node"`
	}
	if json.Unmarshal([]byte(e.PayloadJSON), &p) == nil && p.Node != "" {
		return p.Node
	}
	if auth.ValidNodePath(e.From) {
		return e.From
	}
	return ""
}
