package boxd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// LandRequest is one landing the daemon runs for a lead of this box.
type LandRequest struct {
	Node     LocalNode // as this box recorded it: the worktree and branch to land
	Repo     store.Repo
	RepoPath string // the repo's checkout here
	// BeforePush rereads the lead from the hub; a LandFunc calls it right
	// before its final push and returns its error (ErrHeld, ErrCancelled)
	// without pushing.
	BeforePush func(ctx context.Context) error
}

// LandResult is a landing that pushed: the commit main is at, the commit
// main was at before the push (what the landing rebased onto; "" unknown,
// which leaves a secure box asking the human before it levels to SHA), and
// the done line.
type LandResult struct {
	SHA, Base, Text string
}

// LandFunc lands a lead's branch on main (`bmesh land --sync`); an error is
// a refusal the lead is told.
type LandFunc func(ctx context.Context, req LandRequest) (LandResult, error)

var (
	// ErrHeld: the lead was held before its push.
	ErrHeld = errors.New("held")
	// ErrCancelled: the lead withdrew its landing request before its push.
	ErrCancelled = errors.New("landing request withdrawn")
)

// ReviewFailure wraps a landing refusal caused by a judged review failure so
// the daemon can count it toward the rework nudge without altering the message.
type ReviewFailure struct{ Err error }

func (e ReviewFailure) Error() string { return e.Err.Error() }
func (e ReviewFailure) Unwrap() error { return e.Err }

// reviewNudgeEvery is how many judged review refusals trigger the rework nudge.
const reviewNudgeEvery = 3

// landPass lands each local lead whose landing request is queued.
func (d *Daemon) landPass(ctx context.Context, all bool, names []string) {
	if d.cfg.Land == nil {
		return
	}
	locals, err := d.local.List()
	if err != nil {
		d.log.Warn("land: local nodes", "err", err)
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, ln := range locals {
		if d.stopping(ctx) {
			return
		}
		if ln.Role != auth.RoleLead || !all && !want[ln.Path] {
			continue
		}
		if n, ok := d.cache.Node(ln.Path); ok && n.ReadyPhase == "queued" {
			d.land(ctx, ln)
		}
	}
}

// land runs one lead's landing: under ready.<path>, a hold moves it to held
// (and a cleared one back to landing); under land.<repo>, the LandFunc,
// whose BeforePush rechecks the hold, cancelled if either lease is lost;
// then the request's phase, the node's state, repo.landed for the other
// boxes, and word to the lead. A landing that pushed is always recorded.
func (d *Daemon) land(ctx context.Context, ln LocalNode) {
	n, err := d.hub.GetNode(ctx, ln.Path)
	if err != nil || n.Host != d.cfg.BoxName || n.ReadyPhase != "queued" || n.State == store.Done || n.State == store.Stopped {
		return
	}
	ctx, release, err := d.holdLease(ctx, "ready."+n.Path)
	if err != nil {
		return // another pass or box has it
	}
	defer release()
	if n.HoldGate != "" {
		d.moveTo(ctx, n, store.Held, "held", "held: "+n.HoldText)
		return
	}
	r, ok := d.cache.Repo(ln.Repo)
	if !ok || ln.Repo != n.Repo {
		d.refuse(ctx, ln, n, fmt.Sprintf("repo %s is not this lead's registry repo", ln.Repo))
		return
	}
	if err := d.moveTo(ctx, n, store.Landing, "progress", "landing"); err != nil {
		return
	}
	n.State = store.Landing
	landCtx, releaseRepo, err := d.holdLease(ctx, "land."+r.Name)
	if err != nil {
		return // another landing of the repo: the next pass tries again
	}
	defer releaseRepo()
	runCtx, cancelRun := context.WithCancel(landCtx)
	d.mu.Lock()
	d.landCancel[n.Path] = cancelRun
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.landCancel, n.Path)
		d.mu.Unlock()
		cancelRun()
	}()
	// Recheck after registering landCancel in case `bmesh land --cancel`
	// arrived while we waited for land.<repo>.
	if m, gerr := d.hub.GetNode(runCtx, ln.Path); gerr == nil {
		switch {
		case m.HoldGate != "":
			d.moveTo(ctx, m, store.Held, "held", "held: "+m.HoldText)
			return
		case m.ReadyPhase == "cancelled":
			d.moveTo(ctx, m, store.Working, "progress", "landing withdrawn")
			return
		case m.ReadyPhase != "queued":
			return
		}
	}
	res, err := d.cfg.Land(runCtx, LandRequest{Node: ln, Repo: r, RepoPath: d.repoPath(r), BeforePush: func(ctx context.Context) error {
		m, err := d.hub.GetNode(ctx, ln.Path)
		switch {
		case err != nil:
			return err
		case m.HoldGate != "":
			return fmt.Errorf("%w: %s", ErrHeld, m.HoldText)
		case m.ReadyPhase != "queued":
			return ErrCancelled
		}
		return nil
	}})
	if err == nil {
		d.landed(ctx, ln, n, r, res) // pushed: recorded whatever the hub says now
		return
	}
	if m, gerr := d.hub.GetNode(ctx, ln.Path); gerr == nil {
		n = m
	} else {
		d.log.Warn("land: reread node", "node", ln.Path, "err", gerr)
	}
	switch {
	case errors.Is(err, ErrHeld):
		d.moveTo(ctx, n, store.Held, "held", err.Error())
	case errors.Is(err, ErrCancelled) || (runCtx.Err() != nil && landCtx.Err() == nil && n.ReadyPhase == "cancelled"):
		d.moveTo(ctx, n, store.Working, "progress", "landing withdrawn")
	default:
		why := err.Error()
		var rf ReviewFailure
		if errors.As(err, &rf) {
			if count := d.bumpReviewRefusals(ln.Path); count > 0 && count%reviewNudgeEvery == 0 {
				why += "\n\n" + reviewReworkNudge(count)
			}
		}
		d.refuse(ctx, ln, n, why)
	}
}

func (d *Daemon) bumpReviewRefusals(path string) int {
	cur, ok, err := d.local.Load(path)
	if err != nil || !ok {
		return 0
	}
	cur.ReviewRefusals++
	if err := d.local.Save(cur); err != nil {
		d.log.Warn("land: record review refusals", "node", path, "err", err)
		return 0
	}
	return cur.ReviewRefusals
}

func reviewReworkNudge(n int) string {
	return fmt.Sprintf("Note: this is review refusal #%d on this branch. If recent fixes are patching the same mechanism and surfacing new edge cases, step back and rethink or simplify that design instead of adding another guard. If the change is too large to converge in one landing, ask the operator whether to split the spec.", n)
}

func (d *Daemon) cancelLand(path string) {
	d.mu.Lock()
	cancel := d.landCancel[path]
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Daemon) refuse(ctx context.Context, ln LocalNode, n store.Node, why string) {
	text := "landing refused: " + why
	// Tell before SetReady so a `bmesh node wait` seeing ready_phase=refused
	// already finds the refusal in the inbox (and marks it read before exit).
	d.tell(ctx, ln, text, "")
	if err := d.hub.SetReady(ctx, n.Path, "refused", why); err != nil {
		d.log.Warn("land: set refused", "node", n.Path, "err", err)
	}
	d.moveTo(ctx, n, store.Working, "progress", text)
}

// landed records a landing that pushed, each hub write retried through a
// passing blip, since the push can't be taken back: the local push first,
// then word to the lead (before SetReady and done, so a waiter never exits
// before the inbox message exists and settle waits for its closing turn),
// the request landed, repo.landed, the node done, and word to the fixer on
// this box whose family it built under (an M fix).
func (d *Daemon) landed(ctx context.Context, ln LocalNode, n store.Node, r store.Repo, res LandResult) {
	ctx = context.WithoutCancel(ctx)
	d.recordLocalPush(r.Name, res.Base, res.SHA)
	d.tell(ctx, ln, "landed: "+res.Text, "landed:"+n.Path+":"+res.SHA)
	d.retry(ctx, "land: set landed "+n.Path, func(ctx context.Context) error { return d.hub.SetReady(ctx, n.Path, "landed", res.Text) })
	d.announceLanded(ctx, r.Name, res.SHA)
	d.retry(ctx, "land: mark done "+n.Path, func(ctx context.Context) error { return d.moveTo(ctx, n, store.Done, "landed", res.Text) })
	if fx, ok, err := d.local.Load(n.Family); n.Family != "" && err == nil && ok && fx.Role == auth.RoleFixer {
		d.tell(ctx, fx, n.Path+" landed: "+res.Text, "")
	}
	d.log.Info("land: landed", "node", n.Path, "repo", r.Name, "sha", res.SHA)
}

// moveTo moves n to state to with one event, through working when there is
// no direct move (idle -> landing); already there is no move.
func (d *Daemon) moveTo(ctx context.Context, n store.Node, to store.State, kind, text string) error {
	if n.State == to {
		return nil
	}
	if !store.Legal(n.State, to) {
		if !store.Legal(n.State, store.Working) || !store.Legal(store.Working, to) {
			return fmt.Errorf("node %s: no move from %s to %s", n.Path, n.State, to)
		}
		if _, err := d.hub.Emit(ctx, n.Path, hub.EventRequest{State: store.Working, Kind: "progress", Text: text}); err != nil {
			d.log.Warn("node: move", "node", n.Path, "to", store.Working, "err", err)
			return err
		}
	}
	_, err := d.hub.Emit(ctx, n.Path, hub.EventRequest{State: to, Kind: kind, Text: text})
	if err != nil {
		d.log.Warn("node: move", "node", n.Path, "to", to, "err", err)
	}
	return err
}

// tell puts text in the node's inbox and sends it to its session, so a
// lead mid-turn reads it after and an idle one wakes now. When a local
// `bmesh node wait` process holds the node's waiter lock, tell skips the
// runner send (the inbox event wakes the waiter directly, avoiding a double
// wake) and records the deferred message id so pollNode/settle can fall
// back if the waiter dies before reading it. When idempKey is non-empty
// (a landed closing tell), the inbox write is retried through transient hub
// errors with that key.
func (d *Daemon) tell(ctx context.Context, ln LocalNode, text, idempKey string) {
	d.sendMu.Lock()
	defer d.sendMu.Unlock()
	var rep hub.InboxReply
	var err error
	req := hub.InboxRequest{Kind: "message", Body: text, IdempotencyKey: idempKey}
	if idempKey != "" {
		err = d.retry(ctx, "node: tell "+ln.Path, func(ctx context.Context) error {
			var serr error
			rep, serr = d.hub.Send(ctx, ln.Path, req)
			return serr
		})
	} else {
		rep, err = d.hub.Send(ctx, ln.Path, req)
	}
	if err != nil {
		if idempKey == "" {
			d.log.Warn("node: tell", "node", ln.Path, "err", err)
		}
		return
	}
	if WaiterActive(d.cfg.StateDir, ln.Path) {
		d.deferWake(ln.Path, rep.ID, true, d.cfg.Now())
		return
	}
	if d.cfg.Runner == nil || ln.RunnerThread == "" {
		return
	}
	key := fmt.Sprintf("tell:%s:%d:%s", ln.Path, rep.ID, shortHash(text))
	if err := runner.SendKeyed(ctx, d.cfg.Runner, ln.RunnerThread, text, key); err == nil {
		d.mu.Lock()
		d.woken[ln.Path] = max(d.woken[ln.Path], rep.ID)
		delete(d.waiters, ln.Path)
		d.mu.Unlock()
	} else if errors.Is(err, runner.ErrRunning) {
		if idempKey != "" {
			d.deferWake(ln.Path, rep.ID, false, d.cfg.Now())
		}
	} else {
		d.log.Warn("node: tell session", "node", ln.Path, "err", err)
	}
}

// retryWaits are the pauses between retry's tries.
var retryWaits = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond}

// retry runs f until it succeeds, fails for good (the hub refused it), or
// has been tried once per retryWaits and once more, logging the last error.
func (d *Daemon) retry(ctx context.Context, what string, f func(ctx context.Context) error) error {
	var err error
	for i := 0; ; i++ {
		if err = f(ctx); err == nil || !transient(err) || i == len(retryWaits) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryWaits[i]):
		}
	}
	if err != nil {
		d.log.Warn(what, "err", err)
	}
	return err
}

// transient: err may pass on a retry (no answer, or the hub's own failure),
// unlike the hub's refusal.
func transient(err error) bool {
	var he *hubclient.Error
	return !errors.As(err, &he) || he.Status >= 500
}

// holdLease takes slot for LeaseTTL and renews it until released. The
// returned ctx ends with ctx, or when the lease is lost: the hub names
// another holder, or renewals failed so long it may lapse before the next.
func (d *Daemon) holdLease(ctx context.Context, slot string) (_ context.Context, release func(), err error) {
	ttl := d.cfg.LeaseTTL
	if _, err := d.hub.AcquireLease(ctx, slot, ttl); err != nil {
		return ctx, nil, err
	}
	held, lost := context.WithCancel(ctx)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		every := ttl / 3
		t := time.NewTicker(every)
		defer t.Stop()
		renewed := time.Now()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				_, err := d.hub.RenewLease(ctx, slot, ttl)
				if err == nil {
					renewed = time.Now()
					continue
				}
				d.log.Warn("lease: renew", "slot", slot, "err", err)
				if !transient(err) || time.Since(renewed)+every >= ttl {
					d.log.Warn("lease: lost; cancelling the work under it", "slot", slot)
					lost()
					return
				}
			}
		}
	}()
	return held, func() {
		close(stop)
		<-done
		lost()
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := d.hub.ReleaseLease(rctx, slot); err != nil {
			d.log.Warn("lease: release", "slot", slot, "err", err)
		}
	}, nil
}
