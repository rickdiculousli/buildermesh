package boxd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/session"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// sessionPass polls the sessions this box started (and only those): it
// wakes one with unread mail and no turn running, marks a working one with
// no turn for Grace silent, settles a done T3 thread, and starts a fixer
// for a family whose leads have all finished with feedback pending.
func (d *Daemon) sessionPass(ctx context.Context, all bool, names []string) {
	locals, err := d.local.List()
	if err != nil {
		d.log.Warn("sessions: local nodes", "err", err)
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, ln := range locals {
		if d.stopping(ctx) {
			return
		}
		if all || want[ln.Path] {
			d.pollNode(ctx, ln)
		}
	}
	if d.stopping(ctx) {
		return
	}
	d.startFixers(ctx)
}

func (d *Daemon) pollNode(ctx context.Context, ln LocalNode) {
	n, ok := d.cache.Node(ln.Path)
	if !ok || n.Host != d.cfg.BoxName || d.cfg.Runner == nil || ln.RunnerThread == "" {
		return // gone from the hub, or never this box's to run
	}
	active := WaiterActive(d.cfg.StateDir, ln.Path)
	wt := d.observeWaiter(ln.Path, active, d.cfg.Now())
	switch n.State {
	case store.Done:
		d.handleDone(ctx, ln, n, active, wt)
		return
	case store.Stopped, store.Landing:
		return
	}
	d.sendMu.Lock()
	defer d.sendMu.Unlock()
	st, err := d.cfg.Runner.Status(ctx, ln.RunnerThread)
	if err != nil {
		d.log.Debug("sessions: status", "node", ln.Path, "err", err)
		return
	}
	if !st.Known {
		return
	}
	if st.Running {
		d.clearWaiter(ln.Path)
		return
	}
	if active {
		return // a live `bmesh node wait` handles inbox and keeps the session active
	}
	if wt.phase == waiterExited {
		if d.cfg.Now().Sub(wt.exitedAt) < d.cfg.WaiterExitGrace {
			return // give the harness time to start its turn after the waiter exited
		}
		d.clearWaiter(ln.Path)
	}
	if d.wake(ctx, ln) {
		return
	}
	if d.nudgeContext(ctx, ln, n) {
		return
	}
	if n.State == store.Working && d.cfg.Now().Sub(n.StateAt) > d.cfg.Grace {
		text := fmt.Sprintf("no turn running for %s", d.cfg.Grace)
		if _, err := d.hub.Emit(ctx, n.Path, hub.EventRequest{State: store.Silent, Kind: "silent", Text: text}); err != nil {
			d.log.Warn("sessions: mark silent", "node", n.Path, "err", err)
		}
	}
}

// wake sends an idle session word of its unread mail, once per message:
// the send is keyed by the newest message, so a retry delivers it once.
func (d *Daemon) wake(ctx context.Context, ln LocalNode) bool {
	msgs, err := d.hub.Inbox(ctx, ln.Path, true, 0)
	if err != nil || len(msgs) == 0 {
		return false
	}
	newest := msgs[len(msgs)-1].ID
	d.mu.Lock()
	seen := d.woken[ln.Path]
	d.mu.Unlock()
	if newest <= seen {
		return false
	}
	text := fmt.Sprintf("You have %d unread message(s) in your bmesh inbox; read them with `bmesh node inbox` and act on them.", len(msgs))
	if err := runner.SendKeyed(ctx, d.cfg.Runner, ln.RunnerThread, text, wakeKey(ln.Path, msgs[len(msgs)-1])); err != nil {
		if !errors.Is(err, runner.ErrRunning) {
			d.log.Warn("sessions: wake", "node", ln.Path, "err", err)
		}
		return false
	}
	d.mu.Lock()
	d.woken[ln.Path] = newest
	d.mu.Unlock()
	d.log.Info("sessions: woke", "node", ln.Path, "unread", len(msgs))
	return true
}

// wakeKey is the send key of a wake for path's newest unread message m. Its
// time keeps a recreated hub's reused ids apart from the old ones.
func wakeKey(path string, m store.InboxMsg) string {
	return fmt.Sprintf("wake:%s:%d:%d", path, m.ID, m.CreatedAt.Unix())
}

// nudgeContext checks a top-level idle working session's transcript at most
// once per ContextEvery and sends any newly crossed context threshold into
// its thread, sharing the CLI's <state dir>/context/<session> record so
// neither repeats what the other delivered. A failed send is not recorded
// and retries on the next interval.
func (d *Daemon) nudgeContext(ctx context.Context, ln LocalNode, n store.Node) bool {
	if d.cfg.Context.NudgeFrom <= 0 || ln.Session == "" || strings.Contains(ln.Path, ".") {
		return false
	}
	if n.State != store.Working || n.HoldGate != "" || n.ReadyPhase == "queued" {
		return false
	}
	now := d.cfg.Now()
	d.mu.Lock()
	lastAt := d.ctxAt[ln.Path]
	prevSig := d.ctxSig[ln.Path]
	if !lastAt.IsZero() && now.Sub(lastAt) < d.cfg.ContextEvery {
		d.mu.Unlock()
		return false
	}
	d.ctxAt[ln.Path] = now
	d.mu.Unlock()

	r, sig, ok := d.cfg.MeasureSession(ln.Harness, ln.Session, prevSig)
	if !ok {
		return false
	}
	p := session.Check(d.cfg.StateDir, d.cfg.Context, r, false)
	if !p.Changed() {
		d.setCtxSig(ln.Path, sig)
		return false
	}
	if p.Line == "" {
		// Silent compaction drop or token update within the same level.
		if err := p.Commit(d.cfg.StateDir, now); err == nil {
			d.setCtxSig(ln.Path, sig)
		}
		return false
	}
	key := fmt.Sprintf("ctx:%s:%d:%d", ln.Session, p.Level, sig.Size)
	if err := runner.SendKeyed(ctx, d.cfg.Runner, ln.RunnerThread, p.Line, key); err != nil {
		if !errors.Is(err, runner.ErrRunning) {
			d.log.Warn("sessions: context nudge", "node", ln.Path, "err", err)
		}
		return false
	}
	if err := p.Commit(d.cfg.StateDir, now); err != nil {
		d.log.Warn("sessions: commit context", "node", ln.Path, "err", err)
	}
	d.setCtxSig(ln.Path, sig)
	d.log.Info("sessions: context nudge", "node", ln.Path, "tokens", r.Tokens, "level", p.Level)
	return true
}

func (d *Daemon) setCtxSig(path string, sig session.FileSig) {
	if sig == (session.FileSig{}) {
		return
	}
	d.mu.Lock()
	d.ctxSig[path] = sig
	d.mu.Unlock()
}

// handleDone handles a done node: while a local `bmesh node wait` holds
// its lock or during WaiterExitGrace after it exits, it holds off settling
// so the closing turn can start; if the waiter died before reading the
// deferred closing message, it falls back to waking the thread once grace
// elapses (for any runner, Settler or not). Once the final turn ends, a
// Settler runner drops the thread from T3's active list.
func (d *Daemon) handleDone(ctx context.Context, ln LocalNode, n store.Node, active bool, wt waiterTrack) {
	s, canSettle := d.cfg.Runner.(runner.Settler)
	needSettle := canSettle && n.SettledAt.IsZero()
	needFallback := wt.phase != waiterNone
	if !needSettle && !needFallback {
		return
	}
	if active {
		return
	}
	d.sendMu.Lock()
	defer d.sendMu.Unlock()
	st, err := d.cfg.Runner.Status(ctx, ln.RunnerThread)
	if err != nil {
		d.log.Debug("sessions: settle status", "node", n.Path, "err", err)
		return
	}
	if !st.Known {
		return
	}
	if st.Running {
		d.clearWaiter(n.Path)
		return
	}
	if wt.phase == waiterExited {
		if d.cfg.Now().Sub(wt.exitedAt) < d.cfg.WaiterExitGrace {
			return
		}
		if wt.deferredMsgID > 0 {
			msgs, err := d.hub.Inbox(ctx, ln.Path, true, 0)
			if err != nil {
				return
			}
			for _, m := range msgs {
				if m.ID >= wt.deferredMsgID {
					if d.wake(ctx, ln) {
						d.clearWaiter(n.Path)
					}
					return
				}
			}
		}
		d.clearWaiter(n.Path)
	}
	if !needSettle {
		return
	}
	if err := s.Settle(ctx, ln.RunnerThread); err != nil {
		d.log.Warn("sessions: settle", "node", n.Path, "err", err)
		return
	}
	now := d.cfg.Now()
	if _, err := d.hub.UpdateNode(ctx, n.Path, store.NodeUpdate{SettledAt: &now}); err != nil {
		d.log.Warn("sessions: mark settled", "node", n.Path, "err", err)
	}
}

// noteFamily queues a build family to check for a fixer; new feedback
// lets a family that had one get another.
func (d *Daemon) noteFamily(family string) {
	if family == "" {
		return
	}
	d.mu.Lock()
	d.families[family] = true
	delete(d.fixing, family)
	d.mu.Unlock()
}

// noteFamiliesFromCache queues the family of every lead in the cache, so
// feedback pending from before a restart still gets its fixer.
func (d *Daemon) noteFamiliesFromCache() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.cache.Nodes() {
		if n.Role == auth.RoleLead && n.Family != "" {
			d.families[n.Family] = true
		}
	}
}

func terminal(s store.State) bool { return s == store.Done || s == store.Blocked || s == store.Stopped }

// startFixers starts a fixer (the RPC executor's fix) for each queued
// family once all its leads are terminal, it has pending feedback, its
// repo names this box as host, no fixer of it is live, and this box isn't
// secure (an admin box on a multi-box mesh is secure too; a single-box
// admin still runs fixers).
func (d *Daemon) startFixers(ctx context.Context) {
	if d.cfg.BoxRole == auth.BoxSecure || (d.cfg.BoxRole == auth.BoxAdmin && len(d.cache.Boxes()) > 1) || d.cfg.RPC == nil {
		return
	}
	d.mu.Lock()
	var fams []string
	for f := range d.families {
		if !d.fixing[f] {
			fams = append(fams, f)
		}
	}
	d.mu.Unlock()
	if len(fams) == 0 {
		return
	}
	queuedFams, ok := d.queuedBuildFamilies(ctx)
	if !ok {
		return // transient hub error: don't start a fixer ahead of queued builds
	}
	nodes := d.cache.Nodes()
	for _, fam := range fams {
		if queuedFams[fam] {
			continue // queued builds in this family have not finished yet
		}
		repo, leads, waiting, fixer := "", 0, false, false
		for _, n := range nodes {
			if n.Family != fam && n.Path != fam {
				continue
			}
			switch n.Role {
			case auth.RoleLead:
				leads++
				repo = n.Repo
				waiting = waiting || !terminal(n.State)
			case auth.RoleFixer:
				fixer = fixer || !terminal(n.State)
			}
		}
		if waiting || fixer {
			continue // check again once the family settles
		}
		r, ok := d.cache.Repo(repo)
		if leads == 0 || !ok || r.Host != d.cfg.BoxName {
			d.dropFamily(fam)
			continue
		}
		fb, err := d.hub.ListFeedback(ctx, fam, true)
		if err != nil {
			continue
		}
		if len(fb) == 0 {
			d.dropFamily(fam)
			continue
		}
		d.mu.Lock()
		d.fixing[fam] = true
		d.mu.Unlock()
		out, err := d.cfg.RPC.Execute(ctx, RPCRequest{Op: "fix", Repo: repo, Family: fam})
		if err != nil {
			d.log.Warn("sessions: start fixer", "family", fam, "err", err)
			d.mu.Lock()
			delete(d.fixing, fam) // the next pass tries again
			d.mu.Unlock()
			continue
		}
		d.log.Info("sessions: started fixer", "family", fam, "repo", repo, "out", cut(out, 200))
	}
}

func (d *Daemon) dropFamily(fam string) {
	d.mu.Lock()
	delete(d.families, fam)
	d.mu.Unlock()
}
