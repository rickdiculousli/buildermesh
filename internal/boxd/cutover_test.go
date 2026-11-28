package boxd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// A prune named for one node (bmesh node forget) removes a stopped one's
// worktree and forgets it, forgets a node of this box's it never started,
// and leaves a live one alone.
func TestPruneNamedForANode(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	dir := e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	cfg := e.config()
	cfg.Runner = &fakeRunner{}
	local := LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}
	for path, state := range map[string]store.State{"old": store.Stopped, "busy": store.Working, "ghost": store.Stopped} {
		_, err := e.box.CreateNode(bg, store.Node{Path: path, Role: "lead", Repo: "app", Branch: "lead/" + path, State: store.Working})
		must(t, err)
		if state != store.Working {
			_, err = e.box.Emit(bg, path, hub.EventRequest{State: state, Kind: "stopped"})
			must(t, err)
		}
		if path == "ghost" {
			continue // no session here
		}
		wt := filepath.Join(e.root, "wt", "app", path)
		run(t, dir, "worktree", "add", "--quiet", "-b", "lead/"+path, wt, "main")
		must(t, local.Save(LocalNode{Path: path, Role: "lead", Repo: "app", RepoPath: dir, Worktree: wt, Branch: "lead/" + path}))
	}
	d, _ := e.start(cfg)
	eventually(t, "the registry cached", func() bool { return len(d.repoPaths()) > 0 })
	for _, path := range []string{"old", "busy", "ghost"} {
		if _, err := d.Execute(bg, RPCRequest{Op: "prune", Node: path}); err != nil {
			t.Fatalf("prune %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.root, "wt", "app", "old")); !os.IsNotExist(err) {
		t.Fatalf("the stopped node's worktree is left: %v", err)
	}
	for path, gone := range map[string]bool{"old": true, "ghost": true, "busy": false} {
		if _, err := e.op.GetNode(bg, path); (err != nil) != gone {
			t.Errorf("%s on the hub: %v, want gone %v", path, err, gone)
		}
	}
	if _, ok, _ := local.Load("busy"); !ok {
		t.Fatal("forgot the live node")
	}
}

// The daemon and a land --sync record their pushes in one file, one
// writer at a time.
func TestRecordLocalPushIsOneWriterAtATime(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			must(t, RecordLocalPush(dir, "app", fmt.Sprintf("%040d", i), fmt.Sprintf("%040d", i+1)))
		}()
	}
	wg.Wait()
	var m map[string][]localPush
	b, _ := os.ReadFile(filepath.Join(dir, localPushesFile))
	if err := json.Unmarshal(b, &m); err != nil || len(m["app"]) != 20 {
		t.Fatalf("recorded %d of 20 (%v)", len(m["app"]), err)
	}
}

// The heartbeat carries the box's notes.md, so every box reads them.
func TestHeartbeatCarriesNotes(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	cfg := e.config()
	cfg.ConfigDir, cfg.HeartbeatEvery = t.TempDir(), 20*time.Millisecond
	must(t, os.WriteFile(filepath.Join(cfg.ConfigDir, "notes.md"), []byte("k16 runs the GPU jobs\n"), 0o644))
	e.start(cfg)
	eventually(t, "the notes on the hub", func() bool {
		boxes, err := e.op.ListBoxes(bg)
		return err == nil && len(boxes) == 1 && boxes[0].Notes == "k16 runs the GPU jobs"
	})
}
