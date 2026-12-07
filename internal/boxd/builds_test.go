package boxd

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func specDoc(id, status, body string) string {
	return "---\nid: " + id + "\ntitle: Spec " + id + "\nkind: feature\nsize: M\njudge: neon\nstatus: " + status + "\nlens: eng\n---\n\n## Proposal\n" + body + "\n"
}

// A queued build.<box> job stays queued while 3 leads occupy the repo's
// slots and starts automatically as soon as one lead finishes, in FIFO order.
func TestDrainBuildsOnSlotFree(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	box := e.config().BoxName
	bare, dev := e.origin("tool")
	commit(t, dev, "docs/proposals/004-four.md", specDoc("004", "accepted", "Fourth"), "004")
	commit(t, dev, "docs/proposals/005-five.md", specDoc("005", "accepted", "Fifth"), "005")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	e.clone(bare, "tool")
	e.putRepo(store.Repo{Name: "tool", Path: "~/repos/tool", Mode: "ship", Remote: bare, Host: box})

	for _, p := range []struct {
		path string
		spec int
	}{{"tool-001", 1}, {"tool-002", 2}, {"tool-003", 3}} {
		_, err := e.op.CreateNode(bg, store.Node{Path: p.path, Role: auth.RoleLead, Family: "tool-build-1", Repo: "tool", SpecID: p.spec, Host: box, State: store.Working})
		must(t, err)
	}

	var mu sync.Mutex
	var started []int
	cfg := e.config()
	cfg.PollEvery = 20 * time.Millisecond
	cfg.RPC = RPCFunc(func(ctx context.Context, req RPCRequest) (string, error) {
		var args struct{ IDs []int }
		_ = json.Unmarshal(req.Args, &args)
		for _, id := range args.IDs {
			_, _ = e.op.CreateNode(bg, store.Node{
				Path: "tool-00" + string(rune('0'+id)), Role: auth.RoleLead,
				Family: "tool-build-1", Repo: "tool", SpecID: id, Host: box, State: store.Working,
			})
		}
		mu.Lock()
		started = append(started, args.IDs...)
		mu.Unlock()
		return "started", nil
	})
	e.start(cfg)
	dir := filepath.Join(e.home(), "repos", "tool")
	eventually(t, "tool cloned", func() bool { return isCheckout(dir) })

	j4 := e.enqueue(store.Job{
		Queue: BuildQueue(box), Repo: "tool",
		PayloadJSON: mustJSON(QueuedBuild{SpecID: 4, Title: "Spec 004", Family: "tool-build-1", Reason: "waits on 3 leads working on tool"}),
	})
	j5 := e.enqueue(store.Job{
		Queue: BuildQueue(box), Repo: "tool",
		PayloadJSON: mustJSON(QueuedBuild{SpecID: 5, Title: "Spec 005", Family: "tool-build-1", Reason: "waits on 3 leads working on tool"}),
	})

	// While 3 leads are live, neither queued build may start.
	time.Sleep(100 * time.Millisecond)
	if st := e.job(j4).Status; st != store.JobQueued {
		t.Fatalf("j4 started while 3 leads active: %s", st)
	}

	// Free one slot: j4 starts (FIFO), j5 stays queued because j4 took the 3rd slot.
	_, err := e.op.Emit(bg, "tool-001", hub.EventRequest{State: store.Done, Kind: "done", Text: "landed"})
	must(t, err)
	if j := e.finished(j4); j.Status != store.JobOK {
		t.Fatalf("j4 status = %s (%s)", j.Status, j.Output)
	}
	time.Sleep(80 * time.Millisecond)
	if st := e.job(j5).Status; st != store.JobQueued {
		t.Fatalf("j5 started while 3 leads active again: %s", st)
	}

	// Free a second slot: j5 starts too.
	_, err = e.op.Emit(bg, "tool-002", hub.EventRequest{State: store.Done, Kind: "done", Text: "landed"})
	must(t, err)
	if j := e.finished(j5); j.Status != store.JobOK {
		t.Fatalf("j5 status = %s (%s)", j.Status, j.Output)
	}
	mu.Lock()
	got := append([]int(nil), started...)
	mu.Unlock()
	if len(got) != 2 || got[0] != 4 || got[1] != 5 {
		t.Fatalf("started order = %v, want [4 5]", got)
	}
}

// A queued build waiting on a lower spec stays queued until that spec lands
// done on main, and startFixers holds off while a family still has queued builds.
func TestDrainBuildsOnLowerSpecLandAndFixerGate(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	box := e.config().BoxName
	bare, dev := e.origin("tool")
	commit(t, dev, "docs/proposals/001-one.md", specDoc("001", "accepted", "First"), "001")
	commit(t, dev, "docs/proposals/002-two.md", specDoc("002", "accepted", "Builds on 001"), "002")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	e.clone(bare, "tool")
	e.putRepo(store.Repo{Name: "tool", Path: "~/repos/tool", Mode: "ship", Remote: bare, Host: box})

	// Lead 001 is already done with pending feedback in tool-build-1, while 002 is queued in tool-build-1.
	_, err := e.op.CreateNode(bg, store.Node{Path: "tool-001", Role: auth.RoleLead, Family: "tool-build-1", Repo: "tool", SpecID: 1, Host: box, State: store.Done})
	must(t, err)
	_, err = e.st.AddFeedback(bg, store.Feedback{Family: "tool-build-1", Repo: "tool", FromNode: "tool-001", Text: "fix me later"})
	must(t, err)

	// Queue 002 in tool-build-1 BEFORE starting the daemon (as bmesh build does).
	j2 := e.enqueue(store.Job{
		Queue: BuildQueue(box), Repo: "tool",
		PayloadJSON: mustJSON(QueuedBuild{SpecID: 2, Title: "Spec 002", Family: "tool-build-1", Reason: "waits on 001 (accepted)"}),
	})

	var mu sync.Mutex
	var ops []string
	cfg := e.config()
	cfg.PollEvery = 20 * time.Millisecond
	cfg.JobEvery = 20 * time.Millisecond
	cfg.RPC = RPCFunc(func(ctx context.Context, req RPCRequest) (string, error) {
		if req.Op == "build" {
			_, _ = e.op.CreateNode(bg, store.Node{
				Path: "tool-002", Role: auth.RoleLead,
				Family: "tool-build-1", Repo: "tool", SpecID: 2, Host: box, State: store.Working,
			})
		}
		mu.Lock()
		ops = append(ops, req.Op)
		mu.Unlock()
		return req.Op + " ok", nil
	})
	d, _ := e.start(cfg)
	dir := filepath.Join(e.home(), "repos", "tool")
	eventually(t, "tool cloned", func() bool { return isCheckout(dir) })
	eventually(t, "tool scaffolded", func() bool { return d.ScaffoldRecords()["tool"].Commit != "" })

	// Neither 002 nor the fixer may start while 001 is still accepted on main and 002 is queued.
	time.Sleep(120 * time.Millisecond)
	if st := e.job(j2).Status; st != store.JobQueued {
		t.Fatalf("j2 started before 001 landed done: %s", st)
	}
	mu.Lock()
	if len(ops) != 0 {
		mu.Unlock()
		t.Fatalf("unexpected RPC ops while 002 queued: %v", ops)
	}
	mu.Unlock()

	// Land 001 as done on origin/main and announce repo.landed.
	run(t, dev, "pull", "--ff-only", "--quiet", "origin", "main")
	commit(t, dev, "docs/proposals/001-one.md", specDoc("001", "done", "First"), "001 done")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	e.announce("tool")

	if j := e.finished(j2); j.Status != store.JobOK {
		t.Fatalf("j2 status after 001 landed = %s (%s)", j.Status, j.Output)
	}
	// tool-002 is now Working: the fixer MUST stay held (no race after j2 completes).
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if strings.Join(ops, ",") != "build" {
		mu.Unlock()
		t.Fatalf("fixer started while tool-002 still working: %v", ops)
	}
	mu.Unlock()

	// Once tool-002 finishes Done, the fixer starts.
	_, err = e.op.Emit(bg, "tool-002", hub.EventRequest{State: store.Done, Kind: "done", Text: "landed"})
	must(t, err)
	eventually(t, "fixer starts after tool-002 finishes", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(ops, ",") == "build,fix"
	})
}

// Queued builds drain on a multi-box admin box, on repos with empty Host,
// and honor box-wide MaxLeads across repos.
func TestDrainBuildsMaxLeadsMultiBoxAdminAndEmptyHost(t *testing.T) {
	e := newEnv(t, "admin")
	e.join(true)
	box := e.config().BoxName

	bareA, devA := e.origin("alpha")
	commit(t, devA, "docs/proposals/001-one.md", specDoc("001", "accepted", "Alpha 1"), "a1")
	commit(t, devA, "docs/proposals/002-two.md", specDoc("002", "accepted", "Alpha 2"), "a2")
	run(t, devA, "push", "--quiet", "origin", "HEAD:main")
	// Empty Host (""): must still drain on the box whose build.<box> queue holds it.
	e.putRepo(store.Repo{Name: "alpha", Path: "~/repos/alpha", Mode: "ship", Remote: bareA, Host: "", AutoClone: true})

	bareB, devB := e.origin("beta")
	commit(t, devB, "docs/proposals/001-one.md", specDoc("001", "accepted", "Beta 1"), "b1")
	run(t, devB, "push", "--quiet", "origin", "HEAD:main")
	e.putRepo(store.Repo{Name: "beta", Path: "~/repos/beta", Mode: "ship", Remote: bareB, Host: box, AutoClone: true})

	// Add a second box so this is a multi-box admin mesh; subsequent calls use the signed admin client e.box.
	must(t, e.st.UpsertBox(bg, store.Box{Name: "other", Pubkey: []byte{1, 2, 3}, Role: auth.BoxWorker, Online: true}))

	// One live lead on alpha already fills MaxLeads=1 on this box.
	_, err := e.box.CreateNode(bg, store.Node{Path: "alpha-001", Role: auth.RoleLead, Family: "alpha-build-1", Repo: "alpha", SpecID: 1, Host: box, State: store.Working})
	must(t, err)

	var mu sync.Mutex
	var started []string
	cfg := e.config()
	cfg.MaxLeads = 1
	cfg.PollEvery = 20 * time.Millisecond
	cfg.JobEvery = 20 * time.Millisecond
	cfg.RPC = RPCFunc(func(ctx context.Context, req RPCRequest) (string, error) {
		mu.Lock()
		started = append(started, req.Repo)
		mu.Unlock()
		return "started", nil
	})
	e.start(cfg)
	eventually(t, "both repos cloned", func() bool {
		return isCheckout(filepath.Join(e.home(), "repos", "alpha")) && isCheckout(filepath.Join(e.home(), "repos", "beta"))
	})

	jb, err := e.box.Enqueue(bg, store.Job{
		Queue: BuildQueue(box), Repo: "beta",
		PayloadJSON: mustJSON(QueuedBuild{SpecID: 1, Title: "Beta 1", Family: "beta-build-1", Reason: "waits on 1 leads working on " + box}),
	})
	must(t, err)
	jBeta := jb.ID

	// While alpha-001 occupies MaxLeads=1, beta's queued build must stay queued.
	time.Sleep(100 * time.Millisecond)
	if j, err := e.box.GetJob(bg, jBeta); err != nil || j.Status != store.JobQueued {
		t.Fatalf("jBeta started while MaxLeads=1 full: %+v %v", j, err)
	}

	// Finish alpha-001 -> jBeta drains on the multi-box admin box.
	_, err = e.box.Emit(bg, "alpha-001", hub.EventRequest{State: store.Done, Kind: "done", Text: "landed"})
	must(t, err)
	eventually(t, "jBeta ok", func() bool {
		j, err := e.box.GetJob(bg, jBeta)
		return err == nil && j.Status == store.JobOK
	})
	// Also verify an empty-Host repo (alpha spec 2) drains cleanly.
	ja, err := e.box.Enqueue(bg, store.Job{
		Queue: BuildQueue(box), Repo: "alpha",
		PayloadJSON: mustJSON(QueuedBuild{SpecID: 2, Title: "Alpha 2", Family: "alpha-build-2"}),
	})
	must(t, err)
	eventually(t, "jAlpha2 ok", func() bool {
		j, err := e.box.GetJob(bg, ja.ID)
		return err == nil && j.Status == store.JobOK
	})
	mu.Lock()
	got := strings.Join(started, ",")
	mu.Unlock()
	if got != "beta,alpha" {
		t.Fatalf("started repos = %q, want beta,alpha", got)
	}
}
