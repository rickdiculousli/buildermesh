package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

// clock is a settable hub clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// mem is a fresh in-memory store on a clock at a fixed instant.
func mem(t testing.TB) (*Store, *clock) {
	t.Helper()
	s, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	s.Now = c.Now
	return s, c
}

// file is a fresh WAL store on disk.
func file(t testing.TB) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// both runs f against an in-memory and a file-backed store.
func both(t *testing.T, f func(t *testing.T, s *Store)) {
	t.Run("memory", func(t *testing.T) { t.Parallel(); s, _ := mem(t); f(t, s) })
	t.Run("file", func(t *testing.T) { t.Parallel(); f(t, file(t)) })
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t testing.TB, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestOpenWALAndMigrationsIdempotent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state", "bmesh", "hub.db") // its dirs made, private
	s, err := Open(path)
	must(t, err)
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
				t.Fatalf("%s: %v %v, want %v", p, fi.Mode().Perm(), err, want)
			}
		}
	}
	var mode string
	must(t, s.w.QueryRow(`PRAGMA journal_mode`).Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal_mode = %q", mode)
	}
	var fk, busy int
	must(t, s.r.QueryRow(`PRAGMA foreign_keys`).Scan(&fk))
	must(t, s.r.QueryRow(`PRAGMA busy_timeout`).Scan(&busy))
	if fk != 1 || busy != 5000 {
		t.Fatalf("foreign_keys = %d, busy_timeout = %d", fk, busy)
	}
	must(t, s.UpsertRepo(ctx, Repo{Name: "r", Path: "~/repos/r", Mode: "ship"}))
	must(t, migrate(ctx, s.w)) // again on a migrated db
	must(t, s.Close())

	s, err = Open(path) // and again on reopen; data survives
	must(t, err)
	defer s.Close()
	var n int
	must(t, s.r.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&n))
	if n != len(migrations) {
		t.Fatalf("%d migrations recorded, want %d", n, len(migrations))
	}
	if _, err := s.GetRepo(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.r.Exec(`DELETE FROM repos`); err == nil {
		t.Fatal("reader pool accepted a write")
	}

	_, err = s.w.Exec(`INSERT INTO schema_migrations VALUES(999, 0)`)
	must(t, err)
	if err := migrate(ctx, s.w); err == nil {
		t.Fatal("migrate accepted a schema newer than the binary")
	}
}

func TestLegal(t *testing.T) {
	t.Parallel()
	for _, from := range []State{Idle, Working, Asking, Landing, Held, Blocked} {
		if !Legal(from, Stopped) {
			t.Errorf("%s -> stopped should be legal", from)
		}
	}
	for _, c := range []struct {
		from, to State
		ok       bool
	}{
		{Stopped, Working, true},
		{Working, Working, true},
		{Idle, Working, true},
		{Working, Landing, true},
		{Landing, Done, true},
		{Held, Done, true},
		{Blocked, Done, true},
		{Done, Working, false},
		{Done, Done, false},
		{Blocked, Landing, true},
		{Stopped, Landing, false},
		{"bogus", Working, false},
		{Working, "bogus", false},
	} {
		if got := Legal(c.from, c.to); got != c.ok {
			t.Errorf("Legal(%s, %s) = %v, want %v", c.from, c.to, got, c.ok)
		}
	}
	for from, tos := range transitions {
		for _, to := range tos {
			if !to.Valid() {
				t.Errorf("%s lists unknown state %q", from, to)
			}
		}
	}
}

func TestBoxes(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	must(t, s.UpsertBox(ctx, Box{Name: "k16", Pubkey: []byte{1, 2}, Role: "worker", OS: "linux", Version: "v2.0.0"}))
	must(t, s.UpsertBox(ctx, Box{Name: "mac", Role: "admin", OS: "darwin", Version: "v2.0.0"}))
	c.Add(time.Minute)
	t3 := c.Now().Add(72 * time.Hour)
	must(t, s.HeartbeatBox(ctx, Heartbeat{Box: "k16", Version: "v2.0.1", T3ExpiresAt: t3, ReposJSON: `{"r":{"cloned":true}}`,
		Metrics: &BoxMetrics{CPUPct: 12.5, MemUsedBytes: 1, MemTotalBytes: 2, DiskUsedBytes: 3, DiskTotalBytes: 4}}))
	b, err := s.GetBox(ctx, "k16")
	must(t, err)
	if !b.Online || !b.LastSeen.Equal(c.Now()) || b.Version != "v2.0.1" || b.OS != "linux" || !b.T3ExpiresAt.Equal(t3) ||
		b.ReposJSON != `{"r":{"cloned":true}}` || string(b.Pubkey) != "\x01\x02" {
		t.Fatalf("after heartbeat: %+v", b)
	}
	m, err := s.ListBoxMetrics(ctx, "k16", time.Time{})
	must(t, err)
	if len(m) != 1 || m[0].CPUPct != 12.5 || m[0].DiskTotalBytes != 4 || !m[0].At.Equal(c.Now()) {
		t.Fatalf("metrics: %+v", m)
	}
	wantErr(t, s.HeartbeatBox(ctx, Heartbeat{Box: "nope"}), ErrNotFound)
	all, err := s.ListBoxes(ctx)
	must(t, err)
	if len(all) != 2 || all[0].Name != "k16" || all[1].T3ExpiresAt != (time.Time{}) {
		t.Fatalf("list: %+v", all)
	}
	must(t, s.DeleteBox(ctx, "k16"))
	_, err = s.GetBox(ctx, "k16")
	wantErr(t, err, ErrNotFound)
	m, _ = s.ListBoxMetrics(ctx, "k16", time.Time{})
	if len(m) != 0 {
		t.Fatal("metrics outlived their box")
	}
	wantErr(t, s.DeleteBox(ctx, "k16"), ErrNotFound)
}

func TestRepos(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	wantErr(t, s.UpsertRepo(ctx, Repo{Name: "x"}), ErrInvalid)
	must(t, s.UpsertRepo(ctx, Repo{Name: "bm", Path: "~/repos/bm", Mode: "ship", AutoClone: true}))
	r, err := s.GetRepo(ctx, "bm")
	must(t, err)
	if r.RoutinesJSON != `["verify","review"]` || r.VerifyJSON != "[]" || r.SetupTimeout != "10m" || r.NextSpecID != 1 || !r.AutoClone {
		t.Fatalf("defaults: %+v", r)
	}

	first, err := s.ClaimSpecID(ctx, "bm", 3, 0, 0)
	must(t, err)
	if first != 1 {
		t.Fatalf("first claim = %d", first)
	}
	first, err = s.ClaimSpecID(ctx, "bm", 1, 50, 0) // git already has 049
	must(t, err)
	if first != 50 {
		t.Fatalf("floored claim = %d", first)
	}
	// An edit, even one carrying a stale counter, never moves the counter back.
	must(t, s.UpsertRepo(ctx, Repo{Name: "bm", Path: "~/repos/bm", Mode: "ship", Host: "k16", NextSpecID: 2}))
	r, _ = s.GetRepo(ctx, "bm")
	if r.NextSpecID != 51 || r.Host != "k16" || r.AutoClone {
		t.Fatalf("after edit: %+v", r)
	}
	_, err = s.ClaimSpecID(ctx, "bm", 0, 0, 0)
	wantErr(t, err, ErrInvalid)
	_, err = s.ClaimSpecID(ctx, "nope", 1, 0, 0)
	wantErr(t, err, ErrNotFound)

	must(t, s.UpsertRepo(ctx, Repo{Name: "aa", Path: "p", Mode: "dormant"}))
	all, _ := s.ListRepos(ctx)
	if len(all) != 2 || all[0].Name != "aa" {
		t.Fatalf("list: %+v", all)
	}
	must(t, s.DeleteRepo(ctx, "aa"))
	wantErr(t, s.DeleteRepo(ctx, "aa"), ErrNotFound)
}

func TestClaimSpecIDConcurrent(t *testing.T) {
	t.Parallel()
	both(t, func(t *testing.T, s *Store) {
		must(t, s.UpsertRepo(ctx, Repo{Name: "bm", Path: "p", Mode: "ship"}))
		const workers, each = 8, 10
		var mu sync.Mutex
		seen := map[int]bool{}
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range each {
					id, err := s.ClaimSpecID(ctx, "bm", 2, 0, 0)
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					for _, n := range []int{id, id + 1} {
						if seen[n] {
							t.Errorf("id %d claimed twice", n)
						}
						seen[n] = true
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		r, _ := s.GetRepo(ctx, "bm")
		if len(seen) != workers*each*2 || r.NextSpecID != workers*each*2+1 {
			t.Fatalf("%d ids claimed, next %d", len(seen), r.NextSpecID)
		}
	})
}

func TestNodes(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, err := s.CreateNode(ctx, Node{Path: "x"})
	wantErr(t, err, ErrInvalid)
	n, err := s.CreateNode(ctx, Node{Path: "bm-7", Role: "lead", Repo: "bm", SpecID: 7, Host: "k16"})
	must(t, err)
	if n.State != Idle || !n.CreatedAt.Equal(c.Now()) {
		t.Fatalf("created: %+v", n)
	}
	_, err = s.CreateNode(ctx, Node{Path: "bm-7", Role: "lead", Host: "k16"})
	wantErr(t, err, ErrExists)
	_, err = s.CreateNode(ctx, Node{Path: "bm-7.a", Role: "executor", Parent: "bm-7", Repo: "bm", Host: "k16", State: Working})
	must(t, err)
	_, err = s.CreateNode(ctx, Node{Path: "q", Role: "lead", Host: "mac", State: "bogus"})
	wantErr(t, err, ErrInvalid)

	kids, err := s.ListNodes(ctx, NodeFilter{Parent: "bm-7"})
	must(t, err)
	if len(kids) != 1 || kids[0].Path != "bm-7.a" {
		t.Fatalf("children: %+v", kids)
	}
	live, _ := s.ListNodes(ctx, NodeFilter{Repo: "bm", States: []State{Working, Asking}})
	if len(live) != 1 || live[0].Path != "bm-7.a" {
		t.Fatalf("working: %+v", live)
	}
	all, _ := s.ListNodes(ctx, NodeFilter{})
	if len(all) != 2 {
		t.Fatalf("all: %+v", all)
	}

	c.Add(time.Second)
	branch, thread, settled := "bmesh/bm-7", "thr-1", c.Now()
	must(t, s.UpdateNodeFields(ctx, "bm-7", NodeUpdate{Branch: &branch, RunnerThread: &thread, SettledAt: &settled}))
	must(t, s.SetHold(ctx, "bm-7", "land", "wait for me"))
	must(t, s.SetReady(ctx, "bm-7", "queued", ""))
	n, _ = s.GetNode(ctx, "bm-7")
	if n.Branch != branch || n.RunnerThread != thread || !n.SettledAt.Equal(settled) || n.HoldGate != "land" ||
		n.HoldText != "wait for me" || n.ReadyPhase != "queued" || n.SpecID != 7 || !n.UpdatedAt.Equal(c.Now()) {
		t.Fatalf("updated: %+v", n)
	}
	zero, none := time.Time{}, 0
	must(t, s.UpdateNodeFields(ctx, "bm-7", NodeUpdate{SettledAt: &zero, SpecID: &none}))
	must(t, s.ClearHold(ctx, "bm-7"))
	n, _ = s.GetNode(ctx, "bm-7")
	if !n.SettledAt.IsZero() || n.SpecID != 0 || n.HoldGate != "" || n.Branch != branch {
		t.Fatalf("cleared: %+v", n)
	}
	wantErr(t, s.SetHold(ctx, "bm-7", "later", ""), ErrInvalid)
	wantErr(t, s.SetReady(ctx, "bm-7", "bogus", ""), ErrInvalid)
	wantErr(t, s.SetHold(ctx, "nope", "now", ""), ErrNotFound)
	wantErr(t, s.UpdateNodeFields(ctx, "nope", NodeUpdate{}), ErrNotFound)
	must(t, s.DeleteNode(ctx, "bm-7.a"))
	wantErr(t, s.DeleteNode(ctx, "bm-7.a"), ErrNotFound)
}

func TestTransitionNode(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, err := s.CreateNode(ctx, Node{Path: "l", Role: "lead", Host: "k16"})
	must(t, err)
	step := func(to State, kind, key string) (int64, bool, error) {
		c.Add(time.Second)
		return s.TransitionNode(ctx, Transition{Path: "l", To: to, Actor: "l", Kind: kind, Text: kind + " text", IdempotencyKey: key})
	}
	seq1, _, err := step(Working, "started", "k1")
	must(t, err)
	_, _, err = step(Stopped, "stopped", "")
	must(t, err)
	_, _, err = step(Working, "started", "") // stopped -> working, no hop
	must(t, err)
	n, _ := s.GetNode(ctx, "l")
	if n.State != Working || n.StateText != "started text" || !n.StateAt.Equal(c.Now()) {
		t.Fatalf("node: %+v", n)
	}

	// A repeat of k1 is the first event, and changes nothing.
	seq, dup, err := step(Stopped, "stopped", "k1")
	must(t, err)
	if !dup || seq != seq1 {
		t.Fatalf("dup = %v seq = %d, want true %d", dup, seq, seq1)
	}
	if n2, _ := s.GetNode(ctx, "l"); n2.State != Working || !n2.StateAt.Equal(n.StateAt) {
		t.Fatalf("dup changed node: %+v", n2)
	}

	_, _, err = step(Done, "done", "")
	must(t, err)
	_, _, err = step(Working, "started", "k-late")
	wantErr(t, err, ErrIllegalTransition)
	_, _, err = s.TransitionNode(ctx, Transition{Path: "nope", To: Working, Actor: "x", Kind: "started"})
	wantErr(t, err, ErrNotFound)
	evs, _ := s.ListEvents(ctx, 0, 0, EventFilter{From: "l"})
	if len(evs) != 4 {
		t.Fatalf("%d events, want 4 (illegal and dup moves append none): %+v", len(evs), evs)
	}
	if _, dup, _ := s.AppendEvent(ctx, Event{From: "x", Kind: "k", IdempotencyKey: "k-late"}); dup {
		t.Fatal("refused transition consumed its idempotency key")
	}
}

func TestTransitionNodeIsAtomic(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	_, err := s.CreateNode(ctx, Node{Path: "l", Role: "lead", Host: "k16"})
	must(t, err)
	_, err = s.w.Exec(`CREATE TRIGGER no_events BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'event refused'); END`)
	must(t, err)
	if _, _, err := s.TransitionNode(ctx, Transition{Path: "l", To: Working, Actor: "l", Kind: "started"}); err == nil {
		t.Fatal("transition succeeded without its event")
	}
	if n, _ := s.GetNode(ctx, "l"); n.State != Idle {
		t.Fatalf("state moved to %s although its event failed", n.State)
	}
}

func TestEvents(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, _, err := s.AppendEvent(ctx, Event{Kind: "x"})
	wantErr(t, err, ErrInvalid)
	var seqs []int64
	for i, kind := range []string{"started", "progress", "landed", "progress"} {
		c.Add(time.Second)
		seq, dup, err := s.AppendEvent(ctx, Event{From: []string{"a", "b"}[i%2], To: "op", Kind: kind, IdempotencyKey: kind + string(rune('0'+i))})
		must(t, err)
		if dup {
			t.Fatal("fresh key reported dup")
		}
		seqs = append(seqs, seq)
	}
	seq, dup, err := s.AppendEvent(ctx, Event{From: "a", Kind: "other", IdempotencyKey: "landed2"})
	must(t, err)
	if !dup || seq != seqs[2] {
		t.Fatalf("dup = %v seq = %d", dup, seq)
	}
	// A key is scoped to its actor: another actor's same key is its own.
	zseq, dup, err := s.AppendEvent(ctx, Event{From: "z", Kind: "other", IdempotencyKey: "landed2"})
	must(t, err)
	if dup || zseq == seqs[2] {
		t.Fatalf("another actor's key collided: dup = %v seq = %d", dup, zseq)
	}
	// Events without a key never collide.
	for range 2 {
		_, dup, err := s.AppendEvent(ctx, Event{From: "a", Kind: "progress"})
		must(t, err)
		if dup {
			t.Fatal("keyless event reported dup")
		}
	}

	after, _ := s.ListEvents(ctx, seqs[1], 2, EventFilter{})
	if len(after) != 2 || after[0].Seq != seqs[2] || after[0].Kind != "landed" || after[0].PayloadJSON != "{}" || after[0].IdempotencyKey != "landed2" {
		t.Fatalf("after: %+v", after)
	}
	fromB, _ := s.ListEvents(ctx, 0, 0, EventFilter{From: "b", Kinds: []string{"progress"}})
	if len(fromB) != 2 || fromB[1].Seq != seqs[3] {
		t.Fatalf("from b: %+v", fromB)
	}
	if z, _ := s.ListEvents(ctx, zseq-1, 1, EventFilter{}); len(z) != 1 || z[0].IdempotencyKey != "landed2" {
		t.Fatalf("z's event reads back %+v", z)
	}
	toOp, _ := s.ListEvents(ctx, 0, 0, EventFilter{To: "op"})
	if len(toOp) != 4 {
		t.Fatalf("to op: %+v", toOp)
	}
}

func TestInbox(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	id1, _, err := s.SendInbox(ctx, InboxMsg{To: "l", From: "operator", Kind: "message", Body: "hi", IdempotencyKey: "m1"})
	must(t, err)
	id, dup, err := s.SendInbox(ctx, InboxMsg{To: "l", From: "operator", Kind: "message", Body: "hi again", IdempotencyKey: "m1"})
	must(t, err)
	if !dup || id != id1 {
		t.Fatalf("dup = %v id = %d", dup, id)
	}
	id2, _, err := s.SendInbox(ctx, InboxMsg{To: "l", From: "l.a", Kind: "report", Body: "done"})
	must(t, err)
	_, _, err = s.SendInbox(ctx, InboxMsg{To: "other", From: "l", Kind: "message", Body: "x"})
	must(t, err)
	_, _, err = s.SendInbox(ctx, InboxMsg{To: "l"})
	wantErr(t, err, ErrInvalid)

	c.Add(time.Minute)
	must(t, s.MarkInboxRead(ctx, id1))
	first := c.Now()
	c.Add(time.Minute)
	must(t, s.MarkInboxRead(ctx, id1))
	unread, _ := s.ListInbox(ctx, "l", true, 0)
	if len(unread) != 1 || unread[0].ID != id2 || unread[0].MetaJSON != "{}" {
		t.Fatalf("unread: %+v", unread)
	}
	all, _ := s.ListInbox(ctx, "l", false, 0)
	if len(all) != 2 || all[0].Body != "hi" || !all[0].ReadAt.Equal(first) {
		t.Fatalf("all: %+v", all)
	}
	wantErr(t, s.MarkInboxRead(ctx, 999), ErrNotFound)
}

func TestJobs(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, err := s.EnqueueJob(ctx, Job{Queue: "routine.verify"})
	wantErr(t, err, ErrInvalid)
	j1, err := s.EnqueueJob(ctx, Job{Queue: "routine.verify", Repo: "bm", TreeHash: "t1", Requester: "l"})
	must(t, err)
	c.Add(time.Second)
	j2, err := s.EnqueueJob(ctx, Job{ID: "fixed", Queue: "routine.verify", Repo: "bm", Requester: "l"})
	must(t, err)
	_, err = s.EnqueueJob(ctx, Job{ID: "fixed", Queue: "routine.verify", Requester: "l"})
	wantErr(t, err, ErrExists)
	_, err = s.EnqueueJob(ctx, Job{Queue: "box.k16", Requester: "op"})
	must(t, err)

	got, ok, err := s.ClaimJob(ctx, "routine.verify", "w1", time.Minute)
	must(t, err)
	if !ok || got.ID != j1.ID || got.Status != JobRunning || got.ClaimedBy != "w1" || got.PayloadJSON != "{}" {
		t.Fatalf("claim 1: %+v %v", got, ok)
	}
	got, _, _ = s.ClaimJob(ctx, "routine.verify", "w2", time.Minute)
	if got.ID != j2.ID {
		t.Fatalf("claim 2: %+v", got)
	}
	if _, ok, _ := s.ClaimJob(ctx, "routine.verify", "w3", time.Minute); ok {
		t.Fatal("claimed from an empty queue")
	}

	// w1 keeps j1 alive; w2 goes silent and j2 is handed to w3.
	c.Add(50 * time.Second)
	must(t, s.HeartbeatJob(ctx, j1.ID, "w1"))
	c.Add(20 * time.Second)
	got, ok, _ = s.ClaimJob(ctx, "routine.verify", "w3", time.Minute)
	if !ok || got.ID != j2.ID || got.ClaimedBy != "w3" || !got.HeartbeatAt.Equal(c.Now()) {
		t.Fatalf("stale reclaim: %+v %v", got, ok)
	}
	if _, ok, _ := s.ClaimJob(ctx, "routine.verify", "w4", 0); ok {
		t.Fatal("staleAfter 0 reclaimed a running job")
	}
	wantErr(t, s.HeartbeatJob(ctx, j2.ID, "w2"), ErrNotHolder)
	wantErr(t, s.CompleteJob(ctx, j2.ID, "w2", JobOK, "late", ""), ErrNotHolder)
	wantErr(t, s.HeartbeatJob(ctx, "nope", "w2"), ErrNotFound)
	wantErr(t, s.CompleteJob(ctx, j2.ID, "w3", JobRunning, "", ""), ErrInvalid)

	must(t, s.CompleteJob(ctx, j2.ID, "w3", JobFail, "boom", "verify:t:a"))
	done, _ := s.GetJob(ctx, j2.ID)
	if done.Status != JobFail || done.Output != "boom" || done.ResultKey != "verify:t:a" || !done.FinishedAt.Equal(c.Now()) {
		t.Fatalf("completed: %+v", done)
	}

	must(t, s.CancelJob(ctx, j1.ID))
	must(t, s.CancelJob(ctx, j1.ID))
	wantErr(t, s.CancelJob(ctx, j2.ID), ErrConflict)
	wantErr(t, s.CancelJob(ctx, "nope"), ErrNotFound)
	wantErr(t, s.HeartbeatJob(ctx, j1.ID, "w1"), ErrNotHolder)

	verify, _ := s.ListJobs(ctx, JobFilter{Queue: "routine.verify"})
	if len(verify) != 2 || verify[0].ID != j2.ID {
		t.Fatalf("list newest first: %+v", verify)
	}
	failed, _ := s.ListJobs(ctx, JobFilter{Statuses: []JobStatus{JobFail, JobQueued}})
	if len(failed) != 2 {
		t.Fatalf("by status: %+v", failed)
	}
}

func TestClaimJobConcurrent(t *testing.T) {
	t.Parallel()
	both(t, func(t *testing.T, s *Store) {
		const jobs = 40
		for range jobs {
			_, err := s.EnqueueJob(ctx, Job{Queue: "q", Requester: "r"})
			must(t, err)
		}
		var mu sync.Mutex
		claimed := map[string]string{}
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Go(func() {
				worker := string(rune('a' + w))
				for {
					j, ok, err := s.ClaimJob(ctx, "q", worker, time.Hour)
					if err != nil {
						t.Error(err)
						return
					}
					if !ok {
						return
					}
					mu.Lock()
					if prev, seen := claimed[j.ID]; seen {
						t.Errorf("job %s claimed by %s and %s", j.ID, prev, worker)
					}
					claimed[j.ID] = worker
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if len(claimed) != jobs {
			t.Fatalf("%d jobs claimed, want %d", len(claimed), jobs)
		}
	})
}

func TestResults(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	wantErr(t, s.PutResult(ctx, Result{Kind: "verify"}), ErrInvalid)
	must(t, s.PutResult(ctx, Result{Key: ResultKey("verify", "t1", "a"), Kind: "verify", Repo: "bm", TreeHash: "t1", OK: true, Output: "ok", RecordedBy: "k16"}))
	r, ok, err := s.FindResult(ctx, "verify", "t1", "a")
	must(t, err)
	if !ok || !r.OK || r.Key != "verify:t1:a" || r.Output != "ok" {
		t.Fatalf("find: %+v %v", r, ok)
	}
	if _, ok, _ := s.FindResult(ctx, "verify", "t1", "b"); ok {
		t.Fatal("found another args hash")
	}
	must(t, s.PutResult(ctx, Result{Key: ResultKey("verify", "t1", "a"), Kind: "verify", Repo: "bm", TreeHash: "t1", OK: false, RecordedBy: "mac"}))
	if r, _, _ := s.FindResult(ctx, "verify", "t1", "a"); r.OK || r.RecordedBy != "mac" {
		t.Fatalf("replace: %+v", r)
	}

	review := func(tree string, ok bool) {
		must(t, s.PutResult(ctx, Result{Key: ResultKey("review", tree, ""), Kind: "review", Repo: "bm", TreeHash: tree, PatchID: "p1", Model: "opus", OK: ok, RecordedBy: "box:k16"}))
	}
	review("t1", false)
	c.Add(time.Second)
	review("t2", true) // same diff rebased onto a newer main
	// An args-ed run of the same diff never stands in for the plain review.
	c.Add(time.Second)
	must(t, s.PutResult(ctx, Result{Key: ResultKey("review", "t4", "ab12"), Kind: "review", Repo: "bm", TreeHash: "t4", PatchID: "p1", Model: "opus", OK: true, RecordedBy: "box:k16"}))
	r, ok, _ = s.FindResultByPatch(ctx, "review", "bm", "p1", "opus")
	if !ok || r.TreeHash != "t2" || !r.OK {
		t.Fatalf("by patch: %+v %v", r, ok)
	}
	// A session's newer result of the same diff never stands in for a box's.
	c.Add(time.Second)
	must(t, s.PutResult(ctx, Result{Key: ResultKey("review", "t3", ""), Kind: "review", Repo: "bm", TreeHash: "t3", PatchID: "p1", Model: "opus", OK: true, RecordedBy: "demo-001"}))
	if r, ok, _ = s.FindResultByPatch(ctx, "review", "bm", "p1", "opus"); !ok || r.TreeHash != "t2" {
		t.Fatalf("by patch past a session's: %+v %v", r, ok)
	}
	if _, ok, _ := s.FindResultByPatch(ctx, "review", "bm", "p1", "sonnet"); ok {
		t.Fatal("matched another model")
	}
	if _, ok, _ := s.FindResultByPatch(ctx, "verify", "bm", "", ""); ok {
		t.Fatal("empty patch id matched")
	}
}

func TestLeases(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, err := s.AcquireLease(ctx, "land.bm", "a", 0)
	wantErr(t, err, ErrInvalid)
	l, err := s.AcquireLease(ctx, "land.bm", "a", 90*time.Second)
	must(t, err)
	if !l.ExpiresAt.Equal(c.Now().Add(90 * time.Second)) {
		t.Fatalf("expires %v", l.ExpiresAt)
	}
	cur, err := s.AcquireLease(ctx, "land.bm", "b", time.Minute)
	wantErr(t, err, ErrLeaseHeld)
	if cur.Holder != "a" {
		t.Fatalf("held lease reports %+v", cur)
	}
	_, err = s.AcquireLease(ctx, "land.bm", "a", time.Minute) // re-acquire is safe
	must(t, err)
	wantErr(t, s.ReleaseLease(ctx, "land.bm", "b"), ErrNotHolder)
	_, err = s.RenewLease(ctx, "land.bm", "b", time.Minute)
	wantErr(t, err, ErrNotHolder)

	c.Add(59 * time.Second)
	_, err = s.RenewLease(ctx, "land.bm", "a", time.Minute)
	must(t, err)
	c.Add(59 * time.Second)
	if g, ok, _ := s.GetLease(ctx, "land.bm"); !ok || g.Holder != "a" {
		t.Fatalf("renewed lease: %+v %v", g, ok)
	}
	c.Add(time.Second) // expiry is the hub's clock reaching expires_at
	if _, ok, _ := s.GetLease(ctx, "land.bm"); ok {
		t.Fatal("expired lease still live")
	}
	_, err = s.AcquireLease(ctx, "land.bm", "b", time.Minute)
	must(t, err)
	_, err = s.RenewLease(ctx, "land.bm", "a", time.Minute)
	wantErr(t, err, ErrNotHolder)
	must(t, s.ReleaseLease(ctx, "land.bm", "b"))
	must(t, s.ReleaseLease(ctx, "land.bm", "b"))
	if _, ok, _ := s.GetLease(ctx, "land.bm"); ok {
		t.Fatal("released lease still live")
	}
}

func TestLeaseContention(t *testing.T) {
	t.Parallel()
	both(t, func(t *testing.T, s *Store) {
		var mu sync.Mutex
		var winners []string
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				holder := string(rune('a' + i))
				_, err := s.AcquireLease(ctx, "slot.bm.gpu", holder, time.Hour)
				switch {
				case err == nil:
					mu.Lock()
					winners = append(winners, holder)
					mu.Unlock()
				case !errors.Is(err, ErrLeaseHeld):
					t.Error(err)
				}
			})
		}
		wg.Wait()
		l, ok, err := s.GetLease(ctx, "slot.bm.gpu")
		must(t, err)
		if len(winners) != 1 || !ok || l.Holder != winners[0] {
			t.Fatalf("winners %v, lease %+v", winners, l)
		}
	})
}

func TestApprovals(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, err := s.CreateApproval(ctx, Approval{Box: "mac"})
	wantErr(t, err, ErrInvalid)
	a, err := s.CreateApproval(ctx, Approval{Box: "mac", Kind: "level", Target: "tools", Summary: "ff tools to abc"})
	must(t, err)
	_, err = s.CreateApproval(ctx, Approval{Box: "k16", Kind: "repo_edit", Target: "bm"})
	must(t, err)
	pending, _ := s.ListApprovals(ctx, "mac", ApprovalPending)
	if len(pending) != 1 || pending[0].ID != a.ID || pending[0].PayloadJSON != "{}" {
		t.Fatalf("pending: %+v", pending)
	}
	c.Add(time.Minute)
	must(t, s.ResolveApproval(ctx, a.ID, ApprovalApproved, "sig1", nil))
	must(t, s.ResolveApproval(ctx, a.ID, ApprovalApproved, "", nil))
	wantErr(t, s.ResolveApproval(ctx, a.ID, ApprovalDenied, "", nil), ErrConflict)
	wantErr(t, s.ResolveApproval(ctx, a.ID, ApprovalPending, "", nil), ErrInvalid)
	wantErr(t, s.ResolveApproval(ctx, "nope", ApprovalDenied, "", nil), ErrNotFound)
	got, _ := s.GetApproval(ctx, a.ID)
	if got.Status != ApprovalApproved || got.Sig != "sig1" || !got.ResolvedAt.Equal(c.Now()) {
		t.Fatalf("resolved: %+v", got)
	}
	all, _ := s.ListApprovals(ctx, "", "")
	if len(all) != 2 {
		t.Fatalf("all: %+v", all)
	}

	// a newer level of the same repo on the same box supersedes a pending one
	old, _ := s.CreateApproval(ctx, Approval{Box: "mac", Kind: "level", Target: "tools", Summary: "ff tools to def"})
	other, _ := s.CreateApproval(ctx, Approval{Box: "mac", Kind: "level", Target: "web", Summary: "ff web to 123"})
	elsewhere, _ := s.CreateApproval(ctx, Approval{Box: "k16", Kind: "level", Target: "tools", Summary: "ff tools to def"})
	newest, _ := s.CreateApproval(ctx, Approval{Box: "mac", Kind: "level", Target: "tools", Summary: "ff tools to fed"})
	levels := map[string]bool{}
	pend, _ := s.ListApprovals(ctx, "", ApprovalPending)
	for _, p := range pend {
		levels[p.ID] = p.Kind == "level"
	}
	if len(levels) != 4 || !levels[other.ID] || !levels[elsewhere.ID] || !levels[newest.ID] {
		t.Fatalf("pending after supersede: %+v", pend)
	}
	if got, _ := s.GetApproval(ctx, old.ID); got.Status != ApprovalExpired {
		t.Fatalf("superseded: %+v", got)
	}
	if got, _ := s.GetApproval(ctx, a.ID); got.Status != ApprovalApproved {
		t.Fatalf("approved one touched: %+v", got)
	}
}

func TestFeedbackAndSteps(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	_, err := s.AddFeedback(ctx, Feedback{Family: "bm-7"})
	wantErr(t, err, ErrInvalid)
	for _, text := range []string{"one", "two"} {
		_, err := s.AddFeedback(ctx, Feedback{Family: "bm-7", Repo: "bm", FromNode: "bm-7.a", SpecID: 7, Text: text})
		must(t, err)
	}
	_, err = s.AddFeedback(ctx, Feedback{Family: "other", Repo: "bm", FromNode: "x", Text: "else"})
	must(t, err)
	c.Add(time.Minute)
	drained, err := s.DrainFeedback(ctx, "bm-7")
	must(t, err)
	if len(drained) != 2 || drained[0].Text != "one" || !drained[1].DrainedAt.Equal(c.Now()) || drained[0].SpecID != 7 {
		t.Fatalf("drained: %+v", drained)
	}
	_, err = s.AddFeedback(ctx, Feedback{Family: "bm-7", Repo: "bm", FromNode: "bm-7.a", Text: "three"})
	must(t, err)
	again, _ := s.DrainFeedback(ctx, "bm-7")
	if len(again) != 1 || again[0].Text != "three" {
		t.Fatalf("second drain: %+v", again)
	}
	if p, _ := s.ListFeedback(ctx, "bm-7", true); len(p) != 0 {
		t.Fatalf("pending after drain: %+v", p)
	}
	if a, _ := s.ListFeedback(ctx, "bm-7", false); len(a) != 3 {
		t.Fatalf("all: %+v", a)
	}
	if p, _ := s.ListFeedback(ctx, "other", true); len(p) != 1 {
		t.Fatalf("other family drained: %+v", p)
	}

	wantErr(t, s.MarkStep(ctx, Step{Repo: "bm"}), ErrInvalid)
	must(t, s.MarkStep(ctx, Step{Repo: "bm", SpecID: 7, StepNum: 2, DoneBy: "bm-7"}))
	first := c.Now()
	c.Add(time.Minute)
	must(t, s.MarkStep(ctx, Step{Repo: "bm", SpecID: 7, StepNum: 2, Note: "redone", DoneBy: "bm-7.a"}))
	must(t, s.MarkStep(ctx, Step{Repo: "bm", SpecID: 7, StepNum: 1, DoneBy: "bm-7"}))
	steps, _ := s.ListSteps(ctx, "bm", 7)
	if len(steps) != 2 || steps[0].StepNum != 1 || steps[1].Note != "redone" || steps[1].DoneBy != "bm-7.a" || !steps[1].DoneAt.Equal(first) {
		t.Fatalf("steps: %+v", steps)
	}
}

func TestPruneRetention(t *testing.T) {
	t.Parallel()
	s, c := mem(t)
	must(t, s.UpsertBox(ctx, Box{Name: "k16", Role: "worker", OS: "linux", Version: "v"}))
	seed := func() {
		must(t, s.HeartbeatBox(ctx, Heartbeat{Box: "k16", Metrics: &BoxMetrics{}}))
		_, _, err := s.AppendEvent(ctx, Event{From: "a", Kind: "progress"})
		must(t, err)
		read, _, err := s.SendInbox(ctx, InboxMsg{To: "a", From: "b", Kind: "message"})
		must(t, err)
		must(t, s.MarkInboxRead(ctx, read))
		_, _, err = s.SendInbox(ctx, InboxMsg{To: "a", From: "b", Kind: "message"}) // stays unread
		must(t, err)
		_, err = s.AddUsage(ctx, Usage{Box: "k16", Model: "opus", InputTokens: 10})
		must(t, err)
		must(t, s.PutResult(ctx, Result{Key: NewID(), Kind: "verify", TreeHash: "t", RecordedBy: "k16"}))
		done, err := s.EnqueueJob(ctx, Job{Queue: "q", Requester: "r"})
		must(t, err)
		must(t, s.CancelJob(ctx, done.ID))
		_, err = s.EnqueueJob(ctx, Job{Queue: "q", Requester: "r"}) // stays queued
		must(t, err)
	}
	seed()
	c.Add(100 * 24 * time.Hour)
	seed()

	n, err := s.PruneRetention(ctx, DefaultRetention)
	must(t, err)
	for _, table := range []string{"box_metrics", "events", "inbox", "jobs", "usage"} {
		if n[table] != 1 {
			t.Errorf("pruned %d %s, want 1", n[table], table)
		}
	}
	if _, ok := n["results"]; ok {
		t.Error("default retention pruned results")
	}
	jobs, _ := s.ListJobs(ctx, JobFilter{})
	if len(jobs) != 3 {
		t.Fatalf("jobs left %d, want the fresh pair and the old queued one", len(jobs))
	}
	if inbox, _ := s.ListInbox(ctx, "a", false, 0); len(inbox) != 3 {
		t.Fatalf("inbox left %d, want the fresh pair and the old unread one", len(inbox))
	}
	u, _ := s.ListUsage(ctx, time.Time{})
	if len(u) != 1 || u[0].InputTokens != 10 || !u[0].At.Equal(c.Now()) {
		t.Fatalf("usage left: %+v", u)
	}
	n, err = s.PruneRetention(ctx, RetentionPolicy{Results: 24 * time.Hour})
	must(t, err)
	if n["results"] != 1 || len(n) != 1 {
		t.Fatalf("results pruned: %v", n)
	}

	// Default box_metrics retention is 7 days (not 30), and backfill writes at original timestamps.
	old := c.Now().Add(-8 * 24 * time.Hour)
	keep := c.Now().Add(-6 * 24 * time.Hour)
	must(t, s.HeartbeatBox(ctx, Heartbeat{Box: "k16", Backfill: []BoxMetrics{
		{At: old, CPUPct: 11},
		{At: keep, CPUPct: 22},
		{At: keep, CPUPct: 33}, // idempotent replace
	}}))
	n, err = s.PruneRetention(ctx, DefaultRetention)
	must(t, err)
	if n["box_metrics"] != 1 {
		t.Fatalf("7d box_metrics prune deleted %d, want 1", n["box_metrics"])
	}
	ms, err := s.ListBoxMetrics(ctx, "k16", old)
	must(t, err)
	if len(ms) != 2 || !ms[0].At.Equal(keep) || ms[0].CPUPct != 33 {
		t.Fatalf("box_metrics after 7d prune: %+v", ms)
	}
}
