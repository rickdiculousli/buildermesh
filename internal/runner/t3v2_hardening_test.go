package runner

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp/t3fake"
)

// Statuses racing on the same and different threads each read their
// thread's newest reply.
func TestT3V2ConcurrentStatus(t *testing.T) {
	t.Parallel()
	r, fake, _ := v2Setup(t, "auto", "auto")
	ids := []string{"mcp:a", "mcp:b", "mcp:c"}
	for _, id := range ids {
		fake.AddThread(&t3fake.Thread{ID: id, Runs: []t3fake.Run{{ID: "r1", Status: "completed"}},
			Items: []t3fake.Item{{Type: "user_message", Status: "completed", Text: "go"},
				{Type: "assistant_message", Status: "completed", Text: "reply " + id}}})
	}
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := ids[i%len(ids)]
			st, err := r.Status(context.Background(), id)
			if err != nil || st.LastReply != "reply "+id {
				t.Errorf("%s: %+v %v", id, st, err)
			}
		}()
	}
	wg.Wait()
}

// A keyed send is delivered once however many times it is retried, across
// any minute boundary; another key, or another text under the same key, is
// another message; no key is the minute's id.
func TestT3V2SendWithKeyAcrossMinutes(t *testing.T) {
	t.Parallel()
	r, fake, _ := v2Setup(t, "auto", "auto")
	var mu sync.Mutex
	now := time.Date(2026, 10, 16, 3, 0, 59, 0, time.UTC)
	r.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	th := fake.AddThread(&t3fake.Thread{ID: "mcp:t", Runs: []t3fake.Run{{ID: "r1", Status: "completed"}}})
	idle := func() {
		fake.Do(func(*t3fake.Server) {
			th.ActiveRunID = ""
			for i := range th.Runs {
				th.Runs[i].Status = "completed"
			}
		})
	}
	sends := func() []t3fake.Send {
		var out []t3fake.Send
		fake.Do(func(s *t3fake.Server) { out = append(out, s.Sends...) })
		return out
	}
	if err := r.SendWithKey(context.Background(), "mcp:t", "hello", "inbox-1"); err != nil {
		t.Fatal(err)
	}
	idle()
	advance(2 * time.Second) // into the next minute
	if err := SendKeyed(context.Background(), r, "mcp:t", "hello", "inbox-1"); err != nil {
		t.Fatal(err)
	}
	if s := sends(); len(s) != 1 || s[0].ClientRequestID != keyedRequestID("mcp:t", "inbox-1", "hello") {
		t.Fatalf("sends %+v", s)
	}
	idle()
	// A recreated hub reuses inbox ids: the same key for another message is another send.
	if err := r.SendWithKey(context.Background(), "mcp:t", "goodbye", "inbox-1"); err != nil {
		t.Fatal(err)
	}
	idle()
	if err := r.SendWithKey(context.Background(), "mcp:t", "hello", "inbox-2"); err != nil {
		t.Fatal(err)
	}
	idle()
	if err := r.SendWithKey(context.Background(), "mcp:t", "hello", ""); err != nil {
		t.Fatal(err)
	}
	s := sends()
	if len(s) != 4 || s[1].ClientRequestID != keyedRequestID("mcp:t", "inbox-1", "goodbye") ||
		s[2].ClientRequestID != keyedRequestID("mcp:t", "inbox-2", "hello") || s[3].ClientRequestID != sendRequestID("mcp:t", "hello", r.now()) {
		t.Fatalf("sends %+v", s)
	}
}

// Forget drops a thread's cursor, and the cursors kept are bounded, the
// least recently read going first.
func TestT3V2CursorsAreBounded(t *testing.T) {
	t.Parallel()
	r, fake, _ := v2Setup(t, "auto", "auto")
	fake.AddThread(&t3fake.Thread{ID: "mcp:t", Items: []t3fake.Item{{Type: "assistant_message", Status: "completed", Text: "hi"}}})
	if _, err := r.Status(context.Background(), "mcp:t"); err != nil {
		t.Fatal(err)
	}
	has := func(id string) bool { r.mu.Lock(); defer r.mu.Unlock(); _, ok := r.replies[id]; return ok }
	if !has("mcp:t") {
		t.Fatal("no cursor kept")
	}
	r.Forget("mcp:t")
	r.Forget("mcp:never")
	if has("mcp:t") {
		t.Fatal("cursor not forgotten")
	}
	for i := 0; i <= maxCursors; i++ {
		r.keepCursor(fmt.Sprintf("mcp:%d", i), replyCursor{after: -1})
		if i == 1 {
			r.keepCursor("mcp:0", replyCursor{after: -1}) // read again: now newer than mcp:1
		}
	}
	if r.mu.Lock(); len(r.replies) != maxCursors {
		t.Fatalf("%d cursors kept", len(r.replies))
	}
	r.mu.Unlock()
	if !has("mcp:0") || has("mcp:1") || !has(fmt.Sprintf("mcp:%d", maxCursors)) {
		t.Fatal("evicted the wrong cursor")
	}
	// A cursor never moves back.
	r.keepCursor("mcp:0", replyCursor{after: 10, reply: "new"})
	r.keepCursor("mcp:0", replyCursor{after: 4, reply: "old"})
	if r.mu.Lock(); r.replies["mcp:0"].reply != "new" {
		t.Fatalf("cursor moved back: %+v", r.replies["mcp:0"])
	}
	r.mu.Unlock()
}
