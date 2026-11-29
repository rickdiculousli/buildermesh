package boxd

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// A routine job for a repo this box hasn't cloned goes back to its queue,
// unfailed: this box doesn't take it again, and a box that can runs it.
func TestRoutineHandedToABoxThatCan(t *testing.T) {
	e := newEnv(t, "worker")
	bare, dev := e.origin("app") // never cloned on k16
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Host: "mac", Remote: bare, RoutinesJSON: `["check"]`})
	id := e.enqueue(store.Job{Queue: "routine.check", Repo: "app", CommitSHA: head(t, dev)})
	e.join(false)
	// The operator's loopback secret stops working once mac joins too.
	inv, err := e.op.Invite(bg, "mac", "admin", 0)
	must(t, err)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	macApproval, _, _ := ed25519.GenerateKey(rand.Reader)
	_, err = e.client(nil).JoinWithApprovalKey(bg, inv.Code, "mac", pub, macApproval)
	must(t, err)
	mac := e.client(hubclient.BoxAuth("mac", priv))
	cfg := e.config()
	cfg.RoutinesEnabled = true
	e.start(cfg)

	job := func() store.Job { j, err := e.st.GetJob(bg, id); must(t, err); return j }
	eventually(t, "k16 to hand the job back", func() bool { return job().DeclinedJSON == `["box:k16"]` })
	// The hand-back's job.queued wakes k16's own worker too.
	time.Sleep(200 * time.Millisecond)
	if j := job(); j.Status != store.JobQueued || j.ClaimedBy != "" || !strings.Contains(j.Output, "not cloned on k16") {
		t.Fatalf("handed back as %+v", j)
	}
	got, ok, err := mac.Claim(bg, "routine.check", 0)
	must(t, err)
	if !ok || got.ID != id {
		t.Fatalf("mac's claim %+v %v", got, ok)
	}
	must(t, mac.Complete(bg, id, store.JobOK, "checked", ""))
	if j := job(); j.Status != store.JobOK || j.ClaimedBy != "box:mac" {
		t.Fatalf("finished as %+v", j)
	}
}

// A saved stream seq past the hub's log (its database recreated) is reset:
// the daemon follows the new log, saves its seq, and wakes a session for
// new mail with a send keyed by that message.
func TestStreamSeqResetsWithTheHub(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	fr := &fakeRunner{}
	cfg := e.config()
	cfg.Runner = fr
	must(t, os.MkdirAll(cfg.StateDir, 0o700))
	must(t, os.WriteFile(filepath.Join(cfg.StateDir, seqFile), []byte(`{"Seq":9999}`), 0o600))
	_, err := e.box.CreateNode(bg, store.Node{Path: "lead3", Role: "lead", RunnerKind: "t3", RunnerThread: "t3", State: store.Working})
	must(t, err)
	must(t, LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Save(LocalNode{Path: "lead3", Role: "lead", RunnerKind: "t3", RunnerThread: "t3"}))
	d, _ := e.start(cfg)

	saved := func() int64 {
		var v struct{ Seq int64 }
		d.fileMu.Lock()
		defer d.fileMu.Unlock()
		must(t, d.readJSON(seqFile, &v))
		return v.Seq
	}
	last := func() int64 { n, err := e.st.LastEventSeq(bg); must(t, err); return n }
	eventually(t, "the saved seq to follow the new log", func() bool { return saved() == last() })

	_, err = e.op.Send(bg, "lead3", hub.InboxRequest{Body: "hello"})
	must(t, err)
	eventually(t, "the session woken", func() bool { return fr.has("send t3 ") })
	msgs, err := e.st.ListInbox(bg, "lead3", false, 0)
	must(t, err)
	want := "t3 " + wakeKey("lead3", msgs[len(msgs)-1])
	d.sessionT.fire("lead3")
	eventually(t, "the saved seq past the message", func() bool { return saved() == last() })
	time.Sleep(100 * time.Millisecond)
	if keys := fr.Keys(); len(keys) != 1 || keys[0] != want {
		t.Fatalf("wake keys %v, want [%s]", keys, want)
	}
}

// Samples taken while the hub is unreachable are buffered in metrics-spool.jsonl,
// survive a daemon restart, and backfill into box_metrics once the hub returns.
func TestPresenceMetricsSpoolAndBackfill(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	now := time.Now().UTC().Truncate(time.Second)
	t1, t2 := now.Add(-2*time.Minute), now.Add(-time.Minute)
	cur := t1

	// Hub answers 503 while disconnected so presencePass buffers two samples to disk.
	e.flake(func(*http.Request) bool { return true })
	cfg := e.config()
	cfg.Now = func() time.Time { return cur }
	d1, err := New(cfg)
	must(t, err)
	d1.presencePass(bg, true, nil)
	cur = t2
	d1.presencePass(bg, true, nil)

	spoolPath := filepath.Join(cfg.StateDir, "metrics-spool.jsonl")
	raw, err := os.ReadFile(spoolPath)
	must(t, err)
	if lines := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); lines != 2 {
		t.Fatalf("spool has %d lines, want 2:\n%s", lines, raw)
	}

	// Hub recovers; a new daemon on the same StateDir (simulating restart) drains both buffered samples.
	e.flake(nil)
	cur = now
	d2, err := New(cfg)
	must(t, err)
	d2.presencePass(bg, true, nil)

	if _, err := os.Stat(spoolPath); !os.IsNotExist(err) {
		t.Fatalf("spool file still present after drain: err=%v", err)
	}
	ms, err := e.st.ListBoxMetrics(bg, "k16", t1.Add(-time.Minute))
	must(t, err)
	if len(ms) != 3 || !ms[0].At.Equal(t1) || !ms[1].At.Equal(t2) || ms[2].At.Before(t2) {
		t.Fatalf("repaired metrics = %+v, want [%v, %v, ~now]", ms, t1, t2)
	}
}
