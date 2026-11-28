package boxd

import (
	"crypto/ed25519"
	"crypto/rand"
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
