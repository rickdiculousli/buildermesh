package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// RPCRequest is a command for this box: a box.<name> job's payload, or a
// call the daemon makes itself (a fixer's start). Op is build, ideate,
// fix, stop or prune.
type RPCRequest struct {
	Op     string
	Repo   string          `json:",omitempty"`
	Node   string          `json:",omitempty"`
	Family string          `json:",omitempty"`
	Args   json.RawMessage `json:",omitempty"`
	// Job is the job it came in, zero for the daemon's own call.
	Job store.Job `json:"-"`
}

// RPCExecutor runs the box commands that start sessions (build, ideate,
// fix); the daemon runs stop and prune itself, from its local ground truth.
type RPCExecutor interface {
	Execute(ctx context.Context, req RPCRequest) (output string, err error)
}

// RPCFunc is an RPCExecutor from a function.
type RPCFunc func(ctx context.Context, req RPCRequest) (string, error)

func (f RPCFunc) Execute(ctx context.Context, req RPCRequest) (string, error) { return f(ctx, req) }

func (d *Daemon) rpcQueue() string { return "box." + d.cfg.BoxName }

// rpcPass works this box's command queue until it is empty, one command
// at a time, then drains ready queued build.<box> jobs; one queued
// meanwhile fires the next pass.
func (d *Daemon) rpcPass(ctx context.Context, _ bool, _ []string) {
	for !d.stopping(ctx) {
		j, ok, err := d.hub.Claim(ctx, d.rpcQueue(), 0)
		if err != nil || !ok {
			break
		}
		d.runJob(ctx, j, d.execRPC)
	}
	if d.stopping(ctx) {
		return
	}
	d.drainBuilds(ctx)
}

// runJob runs a claimed job with exec, heartbeating it meanwhile, and
// completes it as exec says; store.JobQueued hands it back to its queue
// for another box, with the output as the reason.
func (d *Daemon) runJob(ctx context.Context, j store.Job, exec func(ctx context.Context, j store.Job) (status store.JobStatus, output, resultKey string)) {
	hbCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(d.cfg.JobHeartbeat)
		defer t.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-t.C:
				if err := d.hub.HeartbeatJob(hbCtx, j.ID); err != nil && hbCtx.Err() == nil {
					d.log.Warn("jobs: heartbeat", "job", j.ID, "err", err)
				}
			}
		}
	}()
	status, out, key := exec(ctx, j)
	stop()
	<-done
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if status == store.JobQueued {
		if _, err := d.hub.UnclaimJob(cctx, j.ID, out); err != nil {
			d.log.Warn("jobs: unclaim", "job", j.ID, "err", err)
		} else {
			d.log.Info("jobs: handed back", "job", j.ID, "why", out)
		}
		return
	}
	if err := d.hub.Complete(cctx, j.ID, status, tail(out, 64<<10), key); err != nil {
		d.log.Warn("jobs: complete", "job", j.ID, "err", err)
	}
}

func (d *Daemon) execRPC(ctx context.Context, j store.Job) (store.JobStatus, string, string) {
	var req RPCRequest
	if err := json.Unmarshal([]byte(j.PayloadJSON), &req); err != nil {
		return store.JobFail, "bad command payload: " + err.Error(), ""
	}
	req.Job = j
	out, err := d.Execute(ctx, req)
	if err != nil {
		return store.JobFail, strings.TrimSpace(out + "\n" + err.Error()), ""
	}
	return store.JobOK, out, ""
}

// Execute runs one box command here.
func (d *Daemon) Execute(ctx context.Context, req RPCRequest) (string, error) {
	switch req.Op {
	case "stop":
		return d.stop(ctx, req)
	case "prune":
		lines, err := d.prune(ctx, true, req.Node)
		return strings.Join(lines, "\n"), err
	case "build", "ideate", "fix":
		if d.cfg.RPC == nil {
			return "", fmt.Errorf("box %s does not run %s", d.cfg.BoxName, req.Op)
		}
		return d.cfg.RPC.Execute(ctx, req)
	}
	return "", fmt.Errorf("unknown box command %q", req.Op)
}

// stop interrupts a session this box started, marks its node stopped and
// drops what the runner keeps about its thread.
func (d *Daemon) stop(ctx context.Context, req RPCRequest) (string, error) {
	ln, ok, err := d.local.Load(req.Node)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("node %s is not a session box %s started", req.Node, d.cfg.BoxName)
	}
	n, err := d.hub.GetNode(ctx, ln.Path)
	if err != nil {
		return "", err
	}
	if n.Host != d.cfg.BoxName {
		return "", fmt.Errorf("node %s is on %s, not %s", n.Path, n.Host, d.cfg.BoxName)
	}
	if d.cfg.Runner != nil && ln.RunnerThread != "" {
		if err := d.cfg.Runner.Interrupt(ctx, ln.RunnerThread); err != nil {
			return "", fmt.Errorf("interrupt %s: %w", ln.Path, err)
		}
	}
	d.forgetSession(ln)
	if n.State == store.Stopped || n.State == store.Done {
		return ln.Path + " already " + string(n.State), nil
	}
	by := req.Job.Requester
	if by == "" {
		by = d.actor()
	}
	if err := d.moveTo(ctx, n, store.Stopped, "stopped", "stopped by "+by); err != nil && !errors.Is(err, hubclient.ErrIllegalTransition) {
		return "", err
	}
	return "stopped " + ln.Path, nil
}
