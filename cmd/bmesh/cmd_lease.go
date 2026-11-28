package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/mesh"
	"github.com/rickdiculousli/buildermesh/internal/shell"
)

const leaseUsage = "usage: bmesh lock-lease acquire <slot> [--ttl D] | lock-lease renew <key> [--ttl D] | " +
	"lock-lease release <key> | lock-lease run <slot> [--ttl D] -- <cmd...>"

const (
	defaultTTL = 10 * time.Minute
	minTTL     = 3 * time.Second // renewals run every ttl/3
)

// leaseSignals delivers the signals that interrupt a lease's wait and hold;
// tests replace it.
var leaseSignals = func() (<-chan os.Signal, func()) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	return c, func() { signal.Stop(c) }
}

func (a *app) cmdLease(args []string) error {
	if len(args) == 0 {
		return fail(exitUsage, leaseUsage)
	}
	sub := args[0]
	if sub != "acquire" && sub != "renew" && sub != "release" && sub != "run" {
		return fail(exitUsage, leaseUsage)
	}
	fs := a.flags("lease " + sub)
	var ttl *time.Duration
	if sub != "release" {
		ttl = fs.Duration("ttl", defaultTTL, "how long the lease lasts unrenewed")
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if ttl != nil && *ttl < minTTL {
		return fail(exitUsage, "lease %s: --ttl must be at least %s", sub, minTTL)
	}
	switch {
	case sub == "run" && len(pos) >= 2 && kind.NameRE.MatchString(pos[0]):
		return a.leaseRun(pos[0], pos[1:], *ttl)
	case sub == "run" || len(pos) != 1:
		return fail(exitUsage, leaseUsage)
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	switch sub {
	case "acquire":
		key, _, err := a.acquire(ctx, pos[0], *ttl)
		if err != nil {
			return err
		}
		fmt.Fprintln(a.stdout, key)
		return nil
	case "renew":
		holder, err := a.identityOrHost(ctx, "lock-lease")
		if err != nil {
			return err
		}
		return leaseErr(mesh.RenewLease(ctx, a.client, pos[0], holder, *ttl, time.Now()), pos[0])
	default:
		holder, err := a.identityOrHost(ctx, "lock-lease")
		if err != nil {
			return err
		}
		return leaseErr(mesh.ReleaseLease(ctx, a.client, pos[0], holder), pos[0])
	}
}

func leaseErr(err error, key string) error {
	if errors.Is(err, mesh.ErrNotHolder) {
		return fail(exitRefused, "lease %s is not held by you", key)
	}
	return err
}

// acquire takes a place in slot for this node (or host) and returns the key
// and the holder.
func (a *app) acquire(ctx context.Context, slot string, ttl time.Duration) (string, string, error) {
	if !kind.NameRE.MatchString(slot) {
		return "", "", fail(exitUsage, "invalid slot %q", slot)
	}
	capacity, err := slotCapacity(slot)
	if err != nil {
		return "", "", err
	}
	holder, err := a.identityOrHost(ctx, "lock-lease")
	if err != nil {
		return "", "", err
	}
	key, err := a.acquireAs(ctx, slot, holder, ttl, capacity)
	return key, holder, err
}

// acquireAs takes a place in slot for holder; a full slot is refused (exit 3).
func (a *app) acquireAs(ctx context.Context, slot, holder string, ttl time.Duration, capacity int) (string, error) {
	key, err := mesh.AcquireLease(ctx, a.client, slot, holder, ttl, capacity, time.Now())
	if errors.Is(err, mesh.ErrBusy) {
		return "", fail(exitRefused, "slot %s is busy", slot)
	}
	return key, err
}

// slotCapacity reads the slot's capacity from the cwd's repo config; 1 when
// the cwd is not in a repo or the repo does not list the slot.
func slotCapacity(slot string) (int, error) {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return 1, nil
	}
	rc, err := kind.LoadRepoConfig(strings.TrimSpace(string(top)))
	if err != nil {
		return 0, err
	}
	if n := rc.Slots[slot]; n > 0 {
		return n, nil
	}
	return 1, nil
}

// leaseRun holds a lease on slot while argv runs, waiting its turn for it
// as withLeases does. The command runs in its own process group so the
// whole group can be killed when the lease is lost or the run interrupted;
// otherwise the command's exit code is returned.
func (a *app) leaseRun(slot string, argv []string, ttl time.Duration) error {
	ctx, cancel := cmdCtx()
	holder, err := a.identityOrHost(ctx, "lock-lease")
	cancel()
	if err != nil {
		return err
	}
	return a.withLeases([]string{slot}, holder, ttl, slotCapacity, leaseWait{out: a.stderr}, func(ctx context.Context) error {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, a.stdout, a.stderr
		shell.Group(cmd)
		cmd.Cancel = func() error { return shell.KillGroup(cmd) }
		cmd.WaitDelay = time.Second // a killed command's children may hold its output open
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code := ee.ExitCode()
			if code < 0 {
				code = exitError
			}
			return &exitErr{code: code}
		}
		return err
	})
}

// leaseWait is how a run waits for its slots and where it says that it
// waits.
type leaseWait struct {
	out      io.Writer             // where each new waiting line goes
	say      func(text string)     // the run's status line, given each new waiting line and "" once it holds; nil: none
	check    func(by string) error // called with the holder before each pause; an error ends the wait
	deadline time.Time             // given up at (exit 5); zero: none
	said     bool                  // say was given a line since the run last held its slots
	held     []string              // the places a wait for a later slot already took: renewed each poll
	sigs     <-chan os.Signal      // ends the wait, "interrupted"; nil: none
	// at, when set, is told at each poll that waits the slot waited for
	// and who holds it.
	at func(slot, holder string)
	// track, when set, is told each command an inline run starts (its
	// setup, then the kind) and gets its output as it is printed.
	track func(kind, command string) io.Writer
}

// acquireWait takes a place in slot (capacity places) for holder, trying
// again every landPoll while every place is held. Each new line of the
// wait is printed and said; check runs before each pause, and past the
// deadline it gives up (exit 5). Each poll renews w.held, the places a
// wait for a later slot already took: a lost one exits 1 "lease lost". A
// signal on w.sigs ends it (exit 1).
func (a *app) acquireWait(slot, holder string, ttl time.Duration, capacity int, w *leaseWait) (string, error) {
	said := ""
	for {
		ctx, cancel := cmdCtx()
		if err := a.keepHeld(ctx, holder, ttl, w); err != nil {
			cancel()
			return "", err
		}
		key, err := mesh.AcquireLease(ctx, a.client, slot, holder, ttl, capacity, time.Now())
		if !errors.Is(err, mesh.ErrBusy) {
			cancel()
			return key, err
		}
		by, err := slotHolder(ctx, a.client, slot)
		cancel()
		if err != nil {
			return "", err
		}
		if w.at != nil {
			w.at(slot, by)
		}
		if text := "waiting for " + slot + " (held by " + by + ")"; text != said {
			w.tell(text)
			said = text
		}
		if w.check != nil {
			if err := w.check(by); err != nil {
				return "", err
			}
		}
		if !w.deadline.IsZero() && time.Now().After(w.deadline) {
			return "", fail(exitTimeout, "timed out waiting for %s, held by %s; nothing is pushed: run bmesh land again", slot, by)
		}
		select {
		case <-w.sigs:
			return "", fail(exitError, "interrupted")
		case <-time.After(landPoll):
		}
	}
}

// slotHolder is who holds slot's first unexpired place, "someone" when the
// read finds none (released since the acquire).
// shortcut: names the first place's holder only; name each when a slot of capacity > 1 needs it.
func slotHolder(ctx context.Context, c *mesh.Client, slot string) (string, error) {
	leases, err := mesh.ListLeases(ctx, c)
	if err != nil {
		return "", err
	}
	now := time.Now()
	for _, l := range leases {
		if l.Slot == slot && l.ExpiresAt.After(now) {
			return l.Holder, nil
		}
	}
	return "someone", nil
}

// keepHeld renews the places w.held while a wait for a later slot goes on.
func (a *app) keepHeld(ctx context.Context, holder string, ttl time.Duration, w *leaseWait) error {
	for _, key := range w.held {
		if err := mesh.RenewLease(ctx, a.client, key, holder, ttl, time.Now()); err != nil {
			if errors.Is(err, mesh.ErrNotHolder) {
				return fail(exitError, "lease lost")
			}
			return err
		}
	}
	return nil
}

// tell prints a line of the wait and says it.
func (w *leaseWait) tell(text string) {
	fmt.Fprintln(w.out, text)
	if w.say != nil {
		w.say(text)
		w.said = true
	}
}

// withLeases waits for a place in each slot for holder, in sorted order so
// two runs never each hold what the other waits for (capacity per slot
// from capacity; see acquireWait), then runs body, renewing every lease
// each ttl/3. A failed wait releases the places already taken. A failed
// renew cancels body's context and exits 1 "lease lost"; SIGINT or SIGTERM
// cancels it, releases the leases and exits 1 "interrupted"; otherwise the
// leases are released and body's error is returned.
func (a *app) withLeases(slots []string, holder string, ttl time.Duration, capacity func(slot string) (int, error),
	w leaseWait, body func(ctx context.Context) error) error {
	slots = slices.Sorted(slices.Values(slots))
	keys, err := a.waitAll(slots, holder, ttl, capacity, &w)
	if err != nil {
		return err
	}
	if w.said {
		w.say("")
		w.said = false
	}
	return a.holdLeases(keys, holder, ttl, body)
}

// waitAll waits for each of slots in turn, as withLeases does, SIGINT or
// SIGTERM ending the waits; a failed wait gives back the places taken.
func (a *app) waitAll(slots []string, holder string, ttl time.Duration, capacity func(slot string) (int, error), w *leaseWait) ([]string, error) {
	sigs, stopSigs := leaseSignals()
	defer stopSigs()
	w.sigs, w.held = sigs, nil
	defer func() { w.sigs, w.held = nil, nil }()
	for _, slot := range slots {
		n, err := capacity(slot)
		if err == nil {
			var key string
			if key, err = a.acquireWait(slot, holder, ttl, n, w); err == nil {
				w.held = append(w.held, key)
				continue
			}
		}
		a.releaseLeases(w.held, holder) // a lost one is someone else's now
		return nil, err
	}
	return w.held, nil
}

// releaseLeases gives back keys held by holder; the first failure is
// returned after every key was tried.
func (a *app) releaseLeases(keys []string, holder string) error {
	ctx, cancel := cmdCtx()
	defer cancel()
	var first error
	for _, key := range keys {
		if err := mesh.ReleaseLease(ctx, a.client, key, holder); err != nil && first == nil {
			first = leaseErr(err, key)
		}
	}
	return first
}

// holdLeases runs body while holder holds keys, as withLeases describes,
// and releases them after.
func (a *app) holdLeases(keys []string, holder string, ttl time.Duration, body func(ctx context.Context) error) error {
	release := func() error { return a.releaseLeases(keys, holder) }
	sigs, stopSigs := leaseSignals()
	defer stopSigs()
	runCtx, kill := context.WithCancel(context.Background())
	defer kill()
	var lost, interrupted atomic.Bool
	stop := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-sigs:
				interrupted.Store(true)
				kill()
				return
			case <-t.C:
				ctx, cancel := cmdCtx()
				for _, key := range keys {
					if err := mesh.RenewLease(ctx, a.client, key, holder, ttl, time.Now()); err != nil {
						lost.Store(true)
						break
					}
				}
				cancel()
				if lost.Load() {
					kill()
					return
				}
			}
		}
	}()
	runErr := body(runCtx)
	close(stop)
	<-watched
	if lost.Load() {
		release() // the places still held; the lost one is someone else's now
		return fail(exitError, "lease lost")
	}
	if err := release(); err != nil {
		return err
	}
	if interrupted.Load() {
		return fail(exitError, "interrupted")
	}
	return runErr
}

// stateSay puts a run's wait on its node's status line, as mesh-status
// shows it: while the node is working, its text is the wait's newest line,
// and goes back to what it was once the run holds its slots, unless
// someone wrote the state since. A path with no working state is left
// alone.
func (a *app) stateSay(path string) func(text string) {
	var orig *mesh.State
	var rev uint64
	return func(text string) {
		ctx, cancel := cmdCtx()
		defer cancel()
		st, now, err := mesh.ReadState(ctx, a.client, path)
		if err != nil || st.State != "working" || orig != nil && now != rev || orig == nil && text == "" {
			return
		}
		if orig == nil {
			orig = &st
		}
		to := mesh.State{State: st.State, Text: text, By: st.By}
		if text == "" {
			to = *orig
		}
		if rev, err = mesh.WriteStateAt(ctx, a.client, path, now, to); err != nil || text == "" {
			orig = nil
		}
	}
}
