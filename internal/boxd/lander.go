package boxd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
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

// LandResult is a landing that pushed: the commit main is at, and the
// done line.
type LandResult struct {
	SHA, Text string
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
		if ctx.Err() != nil {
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
// whose BeforePush rechecks the hold; then the request's phase, the
// node's state, repo.landed for the other boxes, and word to the lead.
func (d *Daemon) land(ctx context.Context, ln LocalNode) {
	n, err := d.hub.GetNode(ctx, ln.Path)
	if err != nil || n.Host != d.cfg.BoxName || n.ReadyPhase != "queued" || n.State == store.Done || n.State == store.Stopped {
		return
	}
	release, err := d.holdLease(ctx, "ready."+n.Path)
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
	releaseRepo, err := d.holdLease(ctx, "land."+r.Name)
	if err != nil {
		return // another landing of the repo: the next pass tries again
	}
	defer releaseRepo()
	res, err := d.cfg.Land(ctx, LandRequest{Node: ln, Repo: r, RepoPath: d.repoPath(r), BeforePush: func(ctx context.Context) error {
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
	n, gerr := d.hub.GetNode(ctx, ln.Path)
	if gerr != nil {
		d.log.Warn("land: reread node", "node", ln.Path, "err", gerr)
		return
	}
	switch {
	case errors.Is(err, ErrHeld):
		d.moveTo(ctx, n, store.Held, "held", err.Error())
	case errors.Is(err, ErrCancelled):
		d.moveTo(ctx, n, store.Working, "progress", "landing withdrawn")
	case err != nil:
		d.refuse(ctx, ln, n, err.Error())
	default:
		d.landed(ctx, ln, n, r, res)
	}
}

func (d *Daemon) refuse(ctx context.Context, ln LocalNode, n store.Node, why string) {
	text := "landing refused: " + why
	if err := d.hub.SetReady(ctx, n.Path, "refused", why); err != nil {
		d.log.Warn("land: set refused", "node", n.Path, "err", err)
	}
	d.moveTo(ctx, n, store.Working, "progress", text)
	d.tell(ctx, ln, text)
}

func (d *Daemon) landed(ctx context.Context, ln LocalNode, n store.Node, r store.Repo, res LandResult) {
	if err := d.hub.SetReady(ctx, n.Path, "landed", res.Text); err != nil {
		d.log.Warn("land: set landed", "node", n.Path, "err", err)
	}
	d.recordLocalCommit(r.Name, res.SHA)
	ev := hub.EventRequest{Kind: "repo.landed", Text: r.Name + " " + res.SHA, PayloadJSON: mustJSON(map[string]string{"repo": r.Name, "sha": res.SHA})}
	if _, err := d.hub.Emit(ctx, n.Path, ev); err != nil {
		d.log.Warn("land: announce", "node", n.Path, "err", err)
	}
	d.moveTo(ctx, n, store.Done, "landed", res.Text)
	d.tell(ctx, ln, "landed: "+res.Text)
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

// tell puts text in the lead's inbox and sends it to its session, so a
// lead mid-turn reads it after and an idle one wakes now.
func (d *Daemon) tell(ctx context.Context, ln LocalNode, text string) {
	rep, err := d.hub.Send(ctx, ln.Path, hub.InboxRequest{Kind: "message", Body: text})
	if err != nil {
		d.log.Warn("node: tell", "node", ln.Path, "err", err)
		return
	}
	if d.cfg.Runner == nil || ln.RunnerThread == "" {
		return
	}
	if err := d.cfg.Runner.Send(ctx, ln.RunnerThread, text); err == nil || errors.Is(err, runner.ErrRunning) {
		if err == nil {
			d.mu.Lock()
			d.woken[ln.Path] = max(d.woken[ln.Path], rep.ID)
			d.mu.Unlock()
		}
	} else {
		d.log.Warn("node: tell session", "node", ln.Path, "err", err)
	}
}

// holdLease takes slot for LeaseTTL and renews it until released.
func (d *Daemon) holdLease(ctx context.Context, slot string) (release func(), err error) {
	ttl := d.cfg.LeaseTTL
	if _, err := d.hub.AcquireLease(ctx, slot, ttl); err != nil {
		return nil, err
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := d.hub.RenewLease(ctx, slot, ttl); err != nil {
					d.log.Warn("lease: renew", "slot", slot, "err", err)
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := d.hub.ReleaseLease(rctx, slot); err != nil {
			d.log.Warn("lease: release", "slot", slot, "err", err)
		}
	}, nil
}
