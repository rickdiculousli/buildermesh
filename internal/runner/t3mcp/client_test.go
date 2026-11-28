package t3mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mcpServer is a minimal MCP endpoint: initialize opens a session (slowly,
// to widen races), tools/call answers {"ok":true} under a known session,
// and an unknown session is refused the way refuse says.
type mcpServer struct {
	*httptest.Server
	inits  atomic.Int32
	calls  atomic.Int32
	mu     sync.Mutex
	open   map[string]bool
	n      int
	refuse func(w http.ResponseWriter, id json.RawMessage)
	hold   chan struct{} // when set, initialize waits on it
}

func newMCPServer(t *testing.T) *mcpServer {
	s := &mcpServer{open: map[string]bool{}}
	s.refuse = func(w http.ResponseWriter, _ json.RawMessage) { w.WriteHeader(http.StatusNotFound) }
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": v})
		}
		if m.Method == "initialize" {
			s.inits.Add(1)
			if s.hold != nil {
				<-s.hold
			}
			time.Sleep(20 * time.Millisecond)
			s.mu.Lock()
			s.n++
			sid := fmt.Sprintf("s%d", s.n)
			s.open[sid] = true
			s.mu.Unlock()
			w.Header().Set("Mcp-Session-Id", sid)
			reply(map[string]any{})
			return
		}
		s.mu.Lock()
		known := s.open[r.Header.Get("Mcp-Session-Id")]
		s.mu.Unlock()
		if !known {
			s.refuse(w, m.ID)
			return
		}
		if len(m.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.calls.Add(1)
		reply(map[string]any{"content": []any{}, "structuredContent": map[string]any{"ok": true}})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *mcpServer) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = map[string]bool{}
}

func callAll(t *testing.T, c *Client, n int) {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out struct{ OK bool }
			if err := c.Call(context.Background(), "t", nil, &out); err != nil || !out.OK {
				t.Errorf("call: %v %+v", err, out)
			}
		}()
	}
	wg.Wait()
}

// Concurrent first calls share one handshake.
func TestClientInitializesOnceUnderConcurrentCalls(t *testing.T) {
	t.Parallel()
	s := newMCPServer(t)
	c := &Client{URL: s.URL, Token: "tok"}
	callAll(t, c, 32)
	if n := s.inits.Load(); n != 1 {
		t.Fatalf("initialize ran %d times", n)
	}
	if n := s.calls.Load(); n != 32 {
		t.Fatalf("%d calls reached the tool", n)
	}
}

// Every way the server says a session is gone opens one new session, which
// every caller holding the old one then uses.
func TestClientReinitializesOnceAfterExpiry(t *testing.T) {
	t.Parallel()
	refusals := map[string]func(w http.ResponseWriter, id json.RawMessage){
		"404": func(w http.ResponseWriter, _ json.RawMessage) { w.WriteHeader(http.StatusNotFound) },
		"400": func(w http.ResponseWriter, _ json.RawMessage) {
			http.Error(w, `{"error":"Bad Request: Session not found"}`, http.StatusBadRequest)
		},
		"json-rpc": func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id,
				"error": map[string]any{"code": -32001, "message": "Session not found"}})
		},
	}
	for name, refuse := range refusals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newMCPServer(t)
			s.refuse = refuse
			c := &Client{URL: s.URL, Token: "tok"}
			callAll(t, c, 1)
			s.expire()
			callAll(t, c, 16)
			if n := s.inits.Load(); n != 2 {
				t.Fatalf("initialize ran %d times", n)
			}
		})
	}
}

// Only a message saying the session id is unknown reads as an expired
// session: a tool's own error that mentions a session never does, so the
// tool is never run twice.
func TestSessionRefusedIsNarrow(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]bool{
		`{"error":"Bad Request: Session not found"}`:  true,
		"Bad Request: No valid session ID provided":   true,
		"Invalid or missing session ID":               true,
		"unknown session":                             true,
		"Session expired":                             true,
		"t3_thread_launch: agent session failed":      false,
		"thread session busy; try again":              false,
		"could not start a session in the worktree":   false,
		"sessions limit reached for this environment": false,
	} {
		if got := sessionRefused(http.StatusOK, msg); got != want {
			t.Errorf("sessionRefused(%q) = %v, want %v", msg, got, want)
		}
	}
	if !sessionRefused(http.StatusNotFound, "") || sessionRefused(http.StatusInternalServerError, "Session not found") {
		t.Error("status handling")
	}
}

// A refusal that doesn't name the session is the call's error, not retried.
func TestClientDoesNotRetryOtherRefusals(t *testing.T) {
	t.Parallel()
	s := newMCPServer(t)
	s.refuse = func(w http.ResponseWriter, _ json.RawMessage) { http.Error(w, "bad arguments", http.StatusBadRequest) }
	c := &Client{URL: s.URL, Token: "tok"}
	callAll(t, c, 1)
	s.expire()
	if err := c.Call(context.Background(), "t", nil, nil); err == nil || errors.Is(err, errSessionGone) {
		t.Fatalf("err %v", err)
	}
	if n := s.inits.Load(); n != 1 {
		t.Fatalf("initialize ran %d times", n)
	}
}

// A caller waiting on another's handshake gives up when its context ends.
func TestClientInitializeWaiterHonoursContext(t *testing.T) {
	t.Parallel()
	s := newMCPServer(t)
	s.hold = make(chan struct{})
	c := &Client{URL: s.URL, Token: "tok"}
	first := make(chan error, 1)
	go func() { first <- c.Call(context.Background(), "t", nil, nil) }()
	for s.inits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, "t", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter: %v", err)
	}
	close(s.hold)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if n := s.inits.Load(); n != 1 {
		t.Fatalf("initialize ran %d times", n)
	}
}
