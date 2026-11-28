package store

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
)

func TestUpsertBoxKeepsWhatTheBoxReported(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	t3 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	must(t, s.UpsertBox(ctx, Box{Name: "k16", Pubkey: []byte{1}, ApprovalPubkey: []byte{9}, Role: "worker", OS: "linux", Version: "v2",
		T3ExpiresAt: t3, Notes: "gpu", ReposJSON: `{"r":"ok"}`}))
	// A re-join names only the key and role.
	must(t, s.UpsertBox(ctx, Box{Name: "k16", Pubkey: []byte{2}, Role: "secure", Online: true}))
	b, err := s.GetBox(ctx, "k16")
	must(t, err)
	if !bytes.Equal(b.Pubkey, []byte{2}) || b.Role != "secure" || !b.Online {
		t.Fatalf("re-join did not write key, role and presence: %+v", b)
	}
	if !bytes.Equal(b.ApprovalPubkey, []byte{9}) || b.OS != "linux" || b.Version != "v2" || !b.T3ExpiresAt.Equal(t3) || b.Notes != "gpu" || b.ReposJSON != `{"r":"ok"}` {
		t.Fatalf("re-join blanked what the box reported: %+v", b)
	}
	must(t, s.UpsertBox(ctx, Box{Name: "mac", Role: "admin"}))
	if m, _ := s.GetBox(ctx, "mac"); m.ApprovalPubkey != nil {
		t.Fatalf("box without an approval key reads %x", m.ApprovalPubkey)
	}
}

func TestPutResultKeepsTrustedRows(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	r := Result{Key: "verify:t:a", Kind: "verify", TreeHash: "t", RecordedBy: "box:k16"}
	must(t, s.PutResult(ctx, r))
	forged := r
	forged.OK, forged.RecordedBy = true, "k16-1"
	wantErr(t, s.PutResult(ctx, forged), auth.ErrForbidden)
	if got, _, _ := s.FindResult(ctx, "verify", "t", "a"); got.OK || got.RecordedBy != "box:k16" {
		t.Fatalf("box row replaced: %+v", got)
	}
	r.OK, r.RecordedBy = true, "operator"
	must(t, s.PutResult(ctx, r))
	// A session's row any recorder may replace.
	n := Result{Key: "review:t:a", Kind: "review", TreeHash: "t", RecordedBy: "k16-1"}
	must(t, s.PutResult(ctx, n))
	n.RecordedBy = "k16-2"
	must(t, s.PutResult(ctx, n))
	n.RecordedBy = "box:k16"
	must(t, s.PutResult(ctx, n))
}

func TestClaimSpecIDMaxJump(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	must(t, s.UpsertRepo(ctx, Repo{Name: "bm", Path: "~/bm", Mode: "ship"}))
	_, err := s.ClaimSpecID(ctx, "bm", 1, 1002, 1000)
	wantErr(t, err, ErrInvalid)
	first, err := s.ClaimSpecID(ctx, "bm", 1, 1001, 1000)
	must(t, err)
	if first != 1001 {
		t.Fatalf("first %d", first)
	}
	if first, err := s.ClaimSpecID(ctx, "bm", 1, 1<<20, 0); err != nil || first != 1<<20 {
		t.Fatalf("unbounded claim %d %v", first, err)
	}
}

func TestTransitionWithoutStateKeepsItInsideTheTransaction(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	_, err := s.CreateNode(ctx, Node{Path: "k16-1", Role: "lead", Host: "k16", State: Stopped})
	must(t, err)
	seq, _, err := s.TransitionNode(ctx, Transition{Path: "k16-1", Actor: "k16-1", Kind: "progress", PayloadJSON: `{"pct":5,"state":"working"}`})
	must(t, err)
	n, _ := s.GetNode(ctx, "k16-1")
	if n.State != Stopped {
		t.Fatalf("progress moved a stopped node to %s", n.State)
	}
	evs, _ := s.ListEvents(ctx, seq-1, 1, EventFilter{})
	var p map[string]any
	must(t, json.Unmarshal([]byte(evs[0].PayloadJSON), &p))
	if p["node"] != "k16-1" || p["state"] != "stopped" || p["pct"] != float64(5) {
		t.Fatalf("payload %v", p)
	}
	_, _, err = s.TransitionNode(ctx, Transition{Path: "k16-1", Actor: "a", Kind: "progress", PayloadJSON: `[1]`})
	wantErr(t, err, ErrInvalid)
	_, _, err = s.TransitionNode(ctx, Transition{Path: "k16-1", To: Done, Actor: "a", Kind: "done"})
	must(t, err)
	_, _, err = s.TransitionNode(ctx, Transition{Path: "k16-1", Actor: "a", Kind: "progress"})
	wantErr(t, err, ErrIllegalTransition)
}

func TestEventsCommitWithTheirWrite(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	count := func() int {
		evs, err := s.ListEvents(ctx, 0, 0, EventFilter{})
		must(t, err)
		return len(evs)
	}
	ev := Event{From: "op", Kind: "x.done"}
	bad := Event{From: "op"} // no kind: fails inside the transaction

	_, err := s.CreateNode(ctx, Node{Path: "a", Role: "lead", Host: "k16"}, ev)
	must(t, err)
	_, err = s.CreateNode(ctx, Node{Path: "a", Role: "lead", Host: "k16"}, ev)
	wantErr(t, err, ErrExists)
	_, err = s.CreateNode(ctx, Node{Path: "b", Role: "lead", Host: "k16"}, bad)
	wantErr(t, err, ErrInvalid)
	if _, err := s.GetNode(ctx, "b"); !isNotFound(err) {
		t.Fatalf("node b committed without its event: %v", err)
	}
	_, err = s.EnqueueJob(ctx, Job{Queue: "q", Requester: "r"}, ev)
	must(t, err)
	if _, err := s.EnqueueJob(ctx, Job{Queue: "q", Requester: "r"}, bad); err == nil {
		t.Fatal("job with a bad event enqueued")
	}
	must(t, s.UpsertRepo(ctx, Repo{Name: "r", Path: "~/r", Mode: "ship"}, ev))
	wantErr(t, s.DeleteRepo(ctx, "r", bad), ErrInvalid)
	if _, err := s.GetRepo(ctx, "r"); err != nil {
		t.Fatalf("repo deleted without its event: %v", err)
	}
	if n := count(); n != 3 {
		t.Fatalf("%d events, want 3", n)
	}

	// An approval applies its repo edit with its events, or none of it.
	a, err := s.CreateApproval(ctx, Approval{Box: "mac", Kind: "repo_edit", Target: "t"}, ev)
	must(t, err)
	wantErr(t, s.ResolveApproval(ctx, a.ID, ApprovalApproved, "", &RepoWrite{Put: &Repo{Name: "t"}}, ev), ErrInvalid)
	if got, _ := s.GetApproval(ctx, a.ID); got.Status != ApprovalPending || count() != 4 {
		t.Fatalf("failed apply settled the approval: %+v, %d events", got, count())
	}
	must(t, s.ResolveApproval(ctx, a.ID, ApprovalApproved, "", &RepoWrite{Put: &Repo{Name: "t", Path: "~/t", Mode: "ship"}}, ev, ev))
	must(t, s.ResolveApproval(ctx, a.ID, ApprovalApproved, "", &RepoWrite{Delete: "t"}, ev))
	if _, err := s.GetRepo(ctx, "t"); err != nil || count() != 6 {
		t.Fatalf("approved edit: %v, %d events (a repeat must apply and append nothing)", err, count())
	}
}

func TestStoreRefusesBadNames(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	for _, p := range []string{"a/b", "operator", "box:k16", "A", "a..b", ".a", `a\b`} {
		_, err := s.CreateNode(ctx, Node{Path: p, Role: "lead", Host: "k16"})
		wantErr(t, err, ErrInvalid)
	}
	_, err := s.CreateNode(ctx, Node{Path: "a", Role: "lead", Host: "k16", Parent: "x/y"})
	wantErr(t, err, ErrInvalid)
	_, err = s.CreateNode(ctx, Node{Path: "a", Role: "lead", Host: "k16", Repo: "../r"})
	wantErr(t, err, ErrInvalid)
	for _, name := range []string{"a/b", "..", "-x", "a:b"} {
		wantErr(t, s.UpsertRepo(ctx, Repo{Name: name, Path: "~/x", Mode: "ship"}), ErrInvalid)
	}
	must(t, s.UpsertRepo(ctx, Repo{Name: "openGym", Path: "~/x", Mode: "fork"}))
}

func TestForceReleaseLease(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	_, err := s.AcquireLease(ctx, "land.r", "box:k16", time.Minute)
	must(t, err)
	holder, err := s.ForceReleaseLease(ctx, "land.r")
	must(t, err)
	if holder != "box:k16" {
		t.Fatalf("freed %q", holder)
	}
	if holder, err := s.ForceReleaseLease(ctx, "land.r"); err != nil || holder != "" {
		t.Fatalf("freeing a free slot: %q %v", holder, err)
	}
	_, err = s.AcquireLease(ctx, "land.r", "box:mac", time.Minute)
	must(t, err)
}

func TestInboxKeysAreScopedToTheSender(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	a, _, err := s.SendInbox(ctx, InboxMsg{To: "x", From: "a", Kind: "message", IdempotencyKey: "k"})
	must(t, err)
	b, dup, err := s.SendInbox(ctx, InboxMsg{To: "x", From: "b", Kind: "message", IdempotencyKey: "k"})
	must(t, err)
	if dup || a == b {
		t.Fatalf("b's key collided with a's: %d %d %v", a, b, dup)
	}
	again, dup, err := s.SendInbox(ctx, InboxMsg{To: "x", From: "a", Kind: "message", IdempotencyKey: "k"})
	must(t, err)
	if !dup || again != a {
		t.Fatalf("a's repeat: %d %v", again, dup)
	}
	msgs, _ := s.ListInbox(ctx, "x", false, 0)
	if len(msgs) != 2 || msgs[0].IdempotencyKey != "k" {
		t.Fatalf("inbox %+v", msgs)
	}
}

func TestEventsKindIndex(t *testing.T) {
	t.Parallel()
	s, _ := mem(t)
	var detail string
	rows, err := s.r.Query(`EXPLAIN QUERY PLAN SELECT seq FROM events WHERE seq > 0 AND kind IN ('landed') ORDER BY seq LIMIT 10`)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		var id, parent, notused int
		var d string
		must(t, rows.Scan(&id, &parent, &notused, &d))
		detail += d + "\n"
	}
	if !bytes.Contains([]byte(detail), []byte("events_kind")) {
		t.Fatalf("landing count scans without the kind index:\n%s", detail)
	}
}
