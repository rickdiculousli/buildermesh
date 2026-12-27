package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func setupWaitLead(t *testing.T, path string) *env {
	t.Helper()
	e := setup(t)
	e.ok("repo", "add", "app", "--path", "~/repos/app", "--host", testHost)
	_, err := e.st.CreateNode(bg, store.Node{
		Path: path, Role: auth.RoleLead, Repo: "app", Host: testHost, State: store.Working,
	}, store.Event{From: "box:k16", Kind: "node.created"})
	must(t, err)
	must(t, localNodes().Save(boxd.LocalNode{
		Path: path, Role: auth.RoleLead, Repo: "app", RepoPath: e.root, Worktree: e.root, Branch: "bmesh/" + path,
	}))
	return e
}

type waitOutcome struct {
	out, err string
	code     int
}

func startNodeWait(t *testing.T, ctx context.Context, args ...string) <-chan waitOutcome {
	t.Helper()
	ch := make(chan waitOutcome, 1)
	go func() {
		var out, errBuf strings.Builder
		code := runCtx(ctx, args, strings.NewReader(""), &out, &errBuf)
		ch <- waitOutcome{out: out.String(), err: errBuf.String(), code: code}
	}()
	return ch
}

func waitForLock(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if boxd.WaiterActive(stateDir(), path) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("waiter lock for %s was never acquired", path)
}

func TestNodeWaitLandingBreaksOnLandedAndMarksRead(t *testing.T) {
	e := setupWaitLead(t, "app-001")
	must(t, e.st.SetReady(bg, "app-001", "queued", "spec 001"))

	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	done := startNodeWait(t, ctx, "--node", "app-001", "node", "wait", "--json", "--timeout", "10s")
	waitForLock(t, "app-001")

	// Simulate lander: inbox message arrives BEFORE SetReady("landed") commits;
	// node wait must still classify it as "landed" and mark it read.
	e.ok("node", "send", "app-001", "landed: spec 001")

	res := <-done
	if res.code != 0 {
		t.Fatalf("node wait exit %d: out=%q err=%q", res.code, res.out, res.err)
	}
	var wr waitResult
	must(t, json.Unmarshal([]byte(res.out), &wr))
	if wr.Reason != "landed" || len(wr.Messages) != 1 || wr.Messages[0].Body != "landed: spec 001" {
		t.Fatalf("waitResult = %+v", wr)
	}
	// Inbox message must be marked read before releasing the lock.
	unread, err := e.st.ListInbox(bg, "app-001", true, 0)
	must(t, err)
	if len(unread) != 0 {
		t.Fatalf("expected 0 unread messages after node wait, got %+v", unread)
	}
	if boxd.WaiterActive(stateDir(), "app-001") {
		t.Fatal("waiter lock still held after node wait exited")
	}
}

func TestNodeWaitLandingIgnoresHoldAndReleaseWhileQueued(t *testing.T) {
	e := setupWaitLead(t, "app-002")
	must(t, e.st.SetReady(bg, "app-002", "queued", "spec 002"))

	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	done := startNodeWait(t, ctx, "--node", "app-002", "node", "wait", "--timeout", "10s")
	waitForLock(t, "app-002")

	// Hold at gate=land and release must NOT wake a landing waiter.
	e.ok("hold", "app-002", "--gate", "land", "--text", "wait for deploy")
	e.ok("release", "app-002", "--text", "go ahead")
	select {
	case r := <-done:
		t.Fatalf("node wait exited early on hold/release: %+v", r)
	case <-time.After(200 * time.Millisecond):
	}

	// An operator message DOES wake the waiter and warns that landing is still queued.
	e.ok("node", "send", "app-002", "please change the flag name")
	res := <-done
	if res.code != 0 || !strings.Contains(res.out, "please change the flag name") || !strings.Contains(res.out, "landing is still queued") {
		t.Fatalf("unexpected wait exit: %+v", res)
	}
}

func TestNodeWaitLandingCancelWaitsUntilStateLeavesLanding(t *testing.T) {
	e := setupWaitLead(t, "app-003")
	must(t, e.st.SetReady(bg, "app-003", "queued", "spec 003"))
	_, _, err := e.st.TransitionNode(bg, store.Transition{Path: "app-003", To: store.Landing, Actor: "box:k16", Kind: "progress", Text: "landing"})
	must(t, err)

	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	done := startNodeWait(t, ctx, "--node", "app-003", "node", "wait", "--timeout", "10s")
	waitForLock(t, "app-003")

	// Marking cancelled while still in Landing must NOT wake until lander releases the worktree.
	must(t, e.st.SetReady(bg, "app-003", "cancelled", ""))
	select {
	case r := <-done:
		t.Fatalf("woke while state was still landing: %+v", r)
	case <-time.After(150 * time.Millisecond):
	}

	// Once lander moves state back to Working, waiter exits cleanly.
	_, _, err = e.st.TransitionNode(bg, store.Transition{Path: "app-003", To: store.Working, Actor: "box:k16", Kind: "progress", Text: "landing withdrawn"})
	must(t, err)
	// Emit through HTTP so SSE fires immediately.
	e.ok("node", "event", "progress", "--node", "app-003", "--text", "landing withdrawn")

	res := <-done
	if res.code != 0 || !strings.Contains(res.out, "landing cancelled") {
		t.Fatalf("unexpected wait result: %+v", res)
	}
}

func TestNodeWaitBreaksOnStoppedAndDeletedNode(t *testing.T) {
	// 1. Stopped node
	e := setupWaitLead(t, "app-004")
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	done := startNodeWait(t, ctx, "--node", "app-004", "node", "wait", "--for", "inbox", "--timeout", "10s")
	waitForLock(t, "app-004")

	e.ok("--node", "app-004", "node", "event", "stopped", "--text", "operator stopped")
	res := <-done
	if res.code != 0 || !strings.Contains(res.out, "stopped:") {
		t.Fatalf("stopped wait result: %+v", res)
	}

	// 2. Deleted node (hub returns 401 "no such node" for node tokens)
	e2 := setupWaitLead(t, "app-005")
	prevPoll := waitFallbackPoll
	waitFallbackPoll = 80 * time.Millisecond
	t.Cleanup(func() { waitFallbackPoll = prevPoll })

	ctx2, cancel2 := context.WithTimeout(bg, 10*time.Second)
	defer cancel2()
	done2 := startNodeWait(t, ctx2, "--node", "app-005", "node", "wait", "--for", "inbox", "--timeout", "10s")
	waitForLock(t, "app-005")

	must(t, e2.st.DeleteNode(bg, "app-005"))
	res2 := <-done2
	if res2.code != 0 || !strings.Contains(res2.out, "gone:") {
		t.Fatalf("deleted node wait result: %+v", res2)
	}
}

func TestNodeWaitTimeoutAndConcurrentRefusal(t *testing.T) {
	setupWaitLead(t, "app-006")
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	done := startNodeWait(t, ctx, "--node", "app-006", "node", "wait", "--for", "inbox", "--timeout", "350ms")
	waitForLock(t, "app-006")

	// Second concurrent waiter is refused with exit 3.
	_, errOut, code := runCLI(t, nil, "--node", "app-006", "node", "wait", "--for", "inbox", "--timeout", "1s")
	if code != exitRefused || !strings.Contains(errOut, "another waiter is already active") {
		t.Fatalf("second waiter: code=%d err=%q", code, errOut)
	}

	// First waiter times out with exit 5.
	res := <-done
	if res.code != exitTimeout || !strings.Contains(res.out, "timeout after 350ms") {
		t.Fatalf("timeout result: %+v", res)
	}
}

func TestNodeWaitNoLandingQueuedExitsImmediately(t *testing.T) {
	setupWaitLead(t, "app-007")
	out, errOut, code := runCLI(t, nil, "--node", "app-007", "node", "wait", "--for", "landing", "--timeout", "5s")
	if code != 0 || !strings.Contains(out, "no landing queued") {
		t.Fatalf("no landing queued: code=%d out=%q err=%q", code, out, errOut)
	}
}
