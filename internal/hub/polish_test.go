package hub_test

import (
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// POST /v1/events: a box or the operator appends a dotted event under its
// own actor, once per idempotency key, and streams see it; a node may not.
func TestAppendEvent(t *testing.T) {
	m := newMesh(t)
	// The operator's loopback secret stops working once a second box joins.
	opRep, err := m.op.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", PayloadJSON: `{"repo":"app","sha":"a1"}`})
	must(t, err)
	k16, priv := m.join("k16", auth.BoxWorker)
	events := collect(t, k16, 0)
	ev := hub.AppendEventRequest{Kind: "repo.landed", Text: "app b2", PayloadJSON: `{"repo":"app","sha":"b2"}`, IdempotencyKey: "repo.landed:app:b2"}
	rep, err := k16.AppendEvent(ctx, ev)
	must(t, err)
	again, err := k16.AppendEvent(ctx, ev)
	must(t, err)
	if rep.Dup || !again.Dup || again.Seq != rep.Seq {
		t.Fatalf("idempotent append: %+v then %+v", rep, again)
	}
	for _, bad := range []hub.AppendEventRequest{{Kind: "progress"}, {Kind: "stream.reset"}, {Kind: "repo.landed\nx"}, {Kind: "repo.landed", PayloadJSON: `[1]`}} {
		_, err := k16.AppendEvent(ctx, bad)
		wantErr(t, err, hubclient.ErrInvalid, "append "+bad.Kind+" "+bad.PayloadJSON)
	}
	_, err = k16.CreateNode(ctx, store.Node{Path: "k16-1", Role: auth.RoleLead})
	must(t, err)
	lead := m.node("k16", priv, "k16-1", auth.RoleLead, time.Hour)
	_, err = lead.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed"})
	wantErr(t, err, hubclient.ErrForbidden, "a node appending a mesh event")

	// t3-done's event: a retry under its key is a duplicate, and only boxes see it on the stream.
	leadEvents := collect(t, lead, 0)
	thread := hub.AppendEventRequest{Kind: "t3.thread", Text: "✅ Done • x", PayloadJSON: `{"state":"done","title":"✅ Done • x"}`,
		IdempotencyKey: "t3-done/k16/th-1/done/1796800000000000000"}
	first, err := k16.AppendEvent(ctx, thread)
	must(t, err)
	retry, err := k16.AppendEvent(ctx, thread)
	must(t, err)
	if first.Dup || !retry.Dup || retry.Seq != first.Seq {
		t.Fatalf("t3.thread append: %+v then %+v", first, retry)
	}
	after, err := k16.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", Text: "app c3", IdempotencyKey: "repo.landed:app:c3"})
	must(t, err)
	eventually(t, "the lead streamed past the thread event", func() bool {
		evs := leadEvents()
		return len(evs) > 0 && evs[len(evs)-1].Seq == after.Seq
	})
	for _, e := range leadEvents() {
		if e.Kind == "t3.thread" {
			t.Fatalf("a node's stream carried %+v", e)
		}
	}
	eventually(t, "the box streamed the thread event", func() bool {
		for _, e := range events() {
			if e.Seq == first.Seq && e.Kind == "t3.thread" {
				return true
			}
		}
		return false
	})

	eventually(t, "all three landings streamed", func() bool {
		n := 0
		for _, e := range events() {
			if e.Kind == "repo.landed" {
				n++
			}
		}
		return n == 3
	})
	byFrom := map[int64]string{}
	for _, e := range events() {
		byFrom[e.Seq] = e.From
	}
	if byFrom[opRep.Seq] != "operator" || byFrom[rep.Seq] != "box:k16" {
		t.Fatalf("actors %v (operator at %d, box at %d)", byFrom, opRep.Seq, rep.Seq)
	}
	nodes, err := k16.ListNodes(ctx, store.NodeFilter{})
	must(t, err)
	if len(nodes) != 1 || nodes[0].Path != "k16-1" {
		t.Fatalf("nodes %+v", nodes)
	}
}

// A box that claims a job it can't run hands it back: the queue never
// offers it that box again, says it is queued, and another box runs it.
func TestUnclaimHandsJobOn(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	mac, _ := m.join("mac", auth.BoxAdmin)
	j, err := mac.Enqueue(ctx, store.Job{Queue: "routine.xcode", Repo: "app", CommitSHA: "abc"})
	must(t, err)
	got, claimed, err := k16.Claim(ctx, "routine.xcode", 0)
	must(t, err)
	if !claimed || got.ID != j.ID {
		t.Fatalf("k16 claim %+v %v", got, claimed)
	}
	_, err = mac.UnclaimJob(ctx, j.ID, "not mine")
	wantErr(t, err, hubclient.ErrNotHolder, "unclaiming another's job")
	back, err := k16.UnclaimJob(ctx, j.ID, "kind xcode runs on darwin, not linux")
	must(t, err)
	if back.Status != store.JobQueued || back.ClaimedBy != "" || back.DeclinedJSON != `["box:k16"]` {
		t.Fatalf("handed back %+v", back)
	}
	if _, claimed, err := k16.Claim(ctx, "routine.xcode", 0); err != nil || claimed {
		t.Fatalf("k16 reclaimed the job it handed back: %v %v", claimed, err)
	}
	evs, err := m.st.ListEvents(ctx, 0, 100, store.EventFilter{Kinds: []string{"job.queued"}})
	must(t, err)
	if len(evs) != 2 || evs[1].From != "box:k16" || !strings.Contains(evs[1].PayloadJSON, `"declined_by":"box:k16"`) {
		t.Fatalf("job.queued events %+v", evs)
	}
	got, claimed, err = mac.Claim(ctx, "routine.xcode", 0)
	must(t, err)
	if !claimed || got.ID != j.ID || got.ClaimedBy != "box:mac" {
		t.Fatalf("mac claim %+v %v", got, claimed)
	}
	must(t, mac.Complete(ctx, j.ID, store.JobOK, "built", ""))
	if done, err := mac.GetJob(ctx, j.ID); err != nil || done.Status != store.JobOK || done.Output != "built" {
		t.Fatalf("finished %+v %v", done, err)
	}
}

// A client past the end of the log (the hub's database recreated) is told
// the log restarted, then follows it from its start: what is there and
// what is appended after.
func TestStreamResetsPastTheLog(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	before, err := m.st.LastEventSeq(ctx)
	must(t, err)
	if before == 0 {
		t.Fatal("joining appended no event")
	}
	events := collect(t, k16, 9999)
	_, err = k16.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", PayloadJSON: `{"repo":"app"}`})
	must(t, err)
	eventually(t, "the new event after the reset", func() bool {
		evs := events()
		return len(evs) > 0 && evs[len(evs)-1].Kind == "repo.landed"
	})
	evs := events()
	if evs[0].Seq != 0 || evs[0].Kind != hub.StreamReset || !strings.Contains(evs[0].PayloadJSON, `"after_seq":9999`) {
		t.Fatalf("first event %+v, want the reset", evs[0])
	}
	for i, e := range evs[1:] {
		if e.Seq != int64(i+1) {
			t.Fatalf("after the reset, event %d has seq %d", i, e.Seq)
		}
	}
	if last := evs[len(evs)-1].Seq; last != before+1 {
		t.Fatalf("last seq %d, want %d", last, before+1)
	}
	// A client inside the log gets no reset.
	tail := collect(t, k16, before)
	eventually(t, "the tail", func() bool { return len(tail()) == 1 })
	if tail()[0].Kind != "repo.landed" {
		t.Fatalf("tail %+v", tail())
	}
}

func TestStreamTailSkipsHistory(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	_, err := k16.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", PayloadJSON: `{"repo":"old"}`})
	must(t, err)
	// Subscribe with afterSeq < 0 (tail=1): historical events are skipped,
	// and only events appended after subscribing arrive.
	live := collect(t, k16, -1)
	time.Sleep(80 * time.Millisecond)
	if got := live(); len(got) != 0 {
		t.Fatalf("tail replayed historical events: %+v", got)
	}
	_, err = k16.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", PayloadJSON: `{"repo":"new"}`})
	must(t, err)
	eventually(t, "tail receives new event", func() bool {
		return len(live()) == 1
	})
	if ev := live()[0]; !strings.Contains(ev.PayloadJSON, `"new"`) {
		t.Fatalf("tail got %+v, want repo=new", ev)
	}
}
