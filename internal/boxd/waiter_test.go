package boxd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/store"
)

// A lead running `bmesh node wait` holds its local waiter lock: boxd
// writes "landed: ..." to the inbox before SetReady/Done, skips calling
// runner.Send (no double wake), holds settle across WaiterExitGrace after
// the waiter exits, and settles cleanly once the closing turn finishes.
func TestWaiterSuppressesDoubleWakeAndDelaysSettleUntilClosingTurn(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	sr := &settlingRunner{fakeRunner: &fakeRunner{}}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery, cfg.WaiterExitGrace = sr, 20*time.Millisecond, 120*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		return LandResult{SHA: "abc1234def", Base: "0123abcd", Text: "landed spec 9"}, nil
	}
	e.leadOn(cfg, "lead1")
	unlock, ok, err := AcquireWaiterLock(cfg.StateDir, "lead1")
	must(t, err)
	if !ok {
		t.Fatal("failed to acquire waiter lock")
	}
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))

	eventually(t, "lead landed and marked done", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.State == store.Done && n.ReadyPhase == "landed"
	})
	// Inbox carries the landed message, runner received zero sends, and
	// thread is not settled while the waiter holds the lock.
	msgs, err := e.op.Inbox(bg, "lead1", true, 0)
	must(t, err)
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0].Body, "landed: landed spec 9") {
		t.Fatalf("inbox %+v, want landed message", msgs)
	}
	time.Sleep(80 * time.Millisecond)
	for _, c := range sr.Calls() {
		if strings.HasPrefix(c, "send ") {
			t.Fatalf("unexpected runner send while waiter active: %v", sr.Calls())
		}
	}
	if sr.isSettled("lead1-thread") {
		t.Fatal("settled while waiter lock was still held")
	}

	// Simulate `bmesh node wait` marking the message read and releasing lock.
	must(t, e.op.MarkRead(bg, "lead1", msgs[0].ID))
	unlock()
	// During WaiterExitGrace, settle must still hold off so the harness can
	// start the closing turn.
	time.Sleep(50 * time.Millisecond)
	if sr.isSettled("lead1-thread") {
		t.Fatal("settled before WaiterExitGrace elapsed")
	}
	// Harness starts the closing turn, then finishes it.
	sr.setRunning("lead1-thread", true)
	time.Sleep(150 * time.Millisecond)
	if sr.isSettled("lead1-thread") {
		t.Fatal("settled while closing turn was running")
	}
	sr.setRunning("lead1-thread", false)
	eventually(t, "settled after closing turn finished", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && !n.SettledAt.IsZero() && sr.isSettled("lead1-thread")
	})
	for _, c := range sr.Calls() {
		if strings.HasPrefix(c, "send ") {
			t.Fatalf("unexpected runner send (double wake): %v", sr.Calls())
		}
	}
}

// If `bmesh node wait` crashes after d.landed() deferred the runner send
// and BEFORE marking the landed message read, boxd falls back to waking
// the thread once WaiterExitGrace elapses (even though state is Done), and
// settles only after that closing turn finishes.
func TestCrashedWaiterFallsBackToWakeOnDone(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	sr := &settlingRunner{fakeRunner: &fakeRunner{}}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery, cfg.WaiterExitGrace = sr, 20*time.Millisecond, 80*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		return LandResult{SHA: "def5678abc", Base: "0123abcd", Text: "landed spec 10"}, nil
	}
	e.leadOn(cfg, "lead1")
	unlock, ok, err := AcquireWaiterLock(cfg.StateDir, "lead1")
	must(t, err)
	if !ok {
		t.Fatal("failed to acquire waiter lock")
	}
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))

	eventually(t, "lead landed and done", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.State == store.Done
	})
	// Simulate crash: lock released without marking the inbox message read.
	unlock()

	eventually(t, "fallback wake sent on Done", func() bool {
		return sr.has("send lead1-thread You have 1 unread message(s)")
	})
	// settlingRunner sets running=true on SendWithKey; must not settle yet.
	time.Sleep(60 * time.Millisecond)
	if sr.isSettled("lead1-thread") {
		t.Fatal("settled while fallback closing turn was still running")
	}
	sr.setRunning("lead1-thread", false)
	eventually(t, "settled after fallback closing turn finished", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && !n.SettledAt.IsZero() && sr.isSettled("lead1-thread")
	})
}

// Same fallback on a non-Settler runner (such as headless claude -p):
// a crashed waiter after d.landed() still gets its closing wake on Done.
func TestCrashedWaiterFallsBackToWakeOnDoneNonSettler(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery, cfg.WaiterExitGrace = fr, 20*time.Millisecond, 60*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		return LandResult{SHA: "111222333a", Base: "0123abcd", Text: "landed spec 11"}, nil
	}
	e.leadOn(cfg, "lead1")
	unlock, ok, err := AcquireWaiterLock(cfg.StateDir, "lead1")
	must(t, err)
	if !ok {
		t.Fatal("failed to acquire waiter lock")
	}
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))

	eventually(t, "lead landed and done", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.State == store.Done
	})
	unlock()

	eventually(t, "fallback wake sent on Done for non-Settler runner", func() bool {
		return fr.has("send lead1-thread You have 1 unread message(s)")
	})
}

// While a waiter lock is held on a working lead, boxd neither marks it
// silent past Grace nor sends duplicate runner wakes on a refused landing.
func TestWaiterPreventsSilentAndDoubleWakeOnRefusal(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery, cfg.Grace, cfg.WaiterExitGrace = fr, 20*time.Millisecond, 40*time.Millisecond, 60*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		return LandResult{}, errors.New("verify failed")
	}
	e.leadOn(cfg, "lead1")
	unlock, ok, err := AcquireWaiterLock(cfg.StateDir, "lead1")
	must(t, err)
	if !ok {
		t.Fatal("failed to acquire waiter lock")
	}
	e.start(cfg)

	// Past Grace, working node with active waiter must NOT be marked silent.
	time.Sleep(100 * time.Millisecond)
	n, err := e.op.GetNode(bg, "lead1")
	must(t, err)
	if n.State != store.Working {
		t.Fatalf("state %s while waiter active, want working", n.State)
	}

	// Refused landing writes inbox without runner send while waiter holds lock.
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	eventually(t, "landing refused", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.ReadyPhase == "refused"
	})
	msgs, err := e.op.Inbox(bg, "lead1", true, 0)
	must(t, err)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "landing refused: verify failed") {
		t.Fatalf("inbox %+v, want refusal", msgs)
	}
	must(t, e.op.MarkRead(bg, "lead1", msgs[0].ID))
	unlock()

	// After WaiterExitGrace, zero runner sends should have occurred.
	time.Sleep(120 * time.Millisecond)
	for _, c := range fr.Calls() {
		if strings.HasPrefix(c, "send ") {
			t.Fatalf("unexpected runner send after waiter handled refusal: %v", fr.Calls())
		}
	}
}

// `bmesh land --cancel` (`node.ready` phase=cancelled) cancels an in-flight
// landing's context immediately and moves the node back to working
// ("landing withdrawn") instead of refusing it.
func TestLandCancelCancelsInFlightLanding(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = fr, 20*time.Millisecond
	started := make(chan struct{})
	cancelled := make(chan struct{})
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		// Mirror exec.CommandContext killing a child subprocess: returns an
		// error that does NOT wrap context.Canceled.
		return LandResult{}, errors.New("signal: killed")
	}
	e.leadOn(cfg, "lead1")
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("landing did not start")
	}
	must(t, e.box.SetReady(bg, "lead1", "cancelled", ""))
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight landing was not cancelled on ready_phase=cancelled")
	}
	eventually(t, "node returned to working with landing withdrawn", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.State == store.Working && n.StateText == "landing withdrawn" && n.ReadyPhase == "cancelled"
	})
}

func TestWaiterActiveDoesNotCreateLockFiles(t *testing.T) {
	dir := t.TempDir()
	if WaiterActive(dir, "unused-lead") {
		t.Fatal("WaiterActive true for unused node")
	}
	if _, err := os.Stat(filepath.Join(dir, "waiters", "unused-lead.lock")); !os.IsNotExist(err) {
		t.Fatalf("WaiterActive created lock file: err=%v", err)
	}
}
