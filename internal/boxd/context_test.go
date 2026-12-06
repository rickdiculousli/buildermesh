package boxd

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/session"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

type failSendRunner struct {
	*fakeRunner
	sendErr error
}

func (f *failSendRunner) SendWithKey(ctx context.Context, thread, text, key string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	return f.fakeRunner.SendWithKey(ctx, thread, text, key)
}

func TestDaemonContextNudgeBetweenTurns(t *testing.T) {
	e := newEnv(t, auth.BoxWorker)
	e.join(false)
	now := time.Now().UTC()
	_, err := e.st.CreateNode(bg, store.Node{
		Path: "demo-001", Role: auth.RoleLead, Repo: "demo", Host: "k16",
		State: store.Working, StateAt: now, CreatedAt: now, UpdatedAt: now,
	})
	must(t, err)
	_, err = e.st.CreateNode(bg, store.Node{
		Path: "demo-002", Role: auth.RoleLead, Repo: "demo", Host: "k16",
		State: store.Working, HoldGate: "land", StateAt: now, CreatedAt: now, UpdatedAt: now,
	})
	must(t, err)

	cfg := e.config()
	fr := &failSendRunner{fakeRunner: &fakeRunner{}}
	cfg.Runner = fr
	cfg.Context = config.ContextConfig{NudgeFrom: 250000, CompactFrom: 350000, CompactSoon: 450000}
	cfg.ContextEvery = 15 * time.Minute

	var mu sync.Mutex
	curTime := now
	cfg.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}
	tokens := map[string]int{"s1": 360000, "s2": 360000}
	sigSize := map[string]int64{"s1": 100, "s2": 100}
	cfg.MeasureSession = func(harness, id string, prev session.FileSig) (session.Reading, session.FileSig, bool) {
		mu.Lock()
		defer mu.Unlock()
		tok := tokens[id]
		if tok == 0 {
			return session.Reading{}, session.FileSig{}, false
		}
		sig := session.FileSig{Size: sigSize[id], ModTime: curTime}
		if prev != (session.FileSig{}) && sig == prev {
			return session.Reading{}, sig, false
		}
		return session.Reading{Harness: harness, ID: id, Tokens: tok, Main: true}, sig, true
	}

	must(t, session.MarkLead(cfg.StateDir, "s1"))
	ln := LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}
	must(t, ln.Save(LocalNode{
		Path: "demo-001", Role: auth.RoleLead, Repo: "demo", RunnerKind: "t3", RunnerThread: "th-1",
		Session: "s1", Harness: "antigravity", CreatedAt: now,
	}))
	must(t, ln.Save(LocalNode{
		Path: "demo-002", Role: auth.RoleLead, Repo: "demo", RunnerKind: "t3", RunnerThread: "th-2",
		Session: "s2", Harness: "codex", CreatedAt: now,
	}))

	d, err := New(cfg)
	must(t, err)
	must(t, d.cache.hydrate(bg, e.box, "k16"))

	// Running turn: never nudged.
	fr.setRunning("th-1", true)
	d.sessionPass(bg, true, nil)
	if len(fr.Keys()) != 0 {
		t.Fatalf("nudged running turn: %v", fr.Keys())
	}

	// Idle working turn, send fails with ErrRunning or transient error: state is NOT committed.
	fr.setRunning("th-1", false)
	fr.sendErr = runner.ErrRunning
	d.sessionPass(bg, true, nil)
	if len(fr.Keys()) != 0 {
		t.Fatalf("unexpected keys on ErrRunning: %v", fr.Keys())
	}
	mu.Lock()
	curTime = curTime.Add(16 * time.Minute)
	fr.sendErr = errors.New("t3 unreachable")
	mu.Unlock()
	d.sessionPass(bg, true, nil)
	if len(fr.Keys()) != 0 {
		t.Fatalf("unexpected keys on failed send: %v", fr.Keys())
	}

	// Advance past ContextEvery and allow send: demo-001 gets nudged; held demo-002 stays quiet.
	mu.Lock()
	curTime = curTime.Add(16 * time.Minute)
	fr.sendErr = nil
	mu.Unlock()
	d.sessionPass(bg, true, nil)

	keys := fr.Keys()
	if len(keys) != 1 || keys[0] != "th-1 ctx:s1:350000:100" {
		t.Fatalf("keys = %v; want [th-1 ctx:s1:350000:100]", keys)
	}
	if !fr.has("send th-1 bmesh: this session's context is 360k. Best to compact at next milestone") {
		t.Fatalf("calls = %v; want 360k lead nudge", fr.Calls())
	}

	// CLI calling Heard at 370k does NOT repeat the 350k nudge the daemon already sent.
	if line, _ := session.Heard(cfg.StateDir, cfg.Context, session.Reading{Harness: "antigravity", ID: "s1", Tokens: 370000, Main: true}, curTime); line != "" {
		t.Fatalf("CLI repeated daemon nudge: %q", line)
	}

	// Compaction drop resets silently without sending a compaction turn.
	mu.Lock()
	curTime = curTime.Add(16 * time.Minute)
	tokens["s1"] = 40000
	sigSize["s1"] = 200
	mu.Unlock()
	d.sessionPass(bg, true, nil)
	if len(fr.Keys()) != 1 {
		t.Fatalf("compaction drop sent a turn: %v", fr.Keys())
	}

	// Growing back past 250k triggers a fresh daemon nudge with a distinct size key.
	mu.Lock()
	curTime = curTime.Add(16 * time.Minute)
	tokens["s1"] = 260000
	sigSize["s1"] = 300
	mu.Unlock()
	d.sessionPass(bg, true, nil)
	keys = fr.Keys()
	if len(keys) != 2 || keys[1] != "th-1 ctx:s1:250000:300" {
		t.Fatalf("after compaction drop keys = %v; want second nudge at 250000:300", keys)
	}
}
