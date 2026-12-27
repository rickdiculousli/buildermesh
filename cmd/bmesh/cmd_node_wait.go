package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const nodeWaitUsage = "usage: bmesh node wait [--for landing|inbox] [--timeout D]"

// waitFallbackPoll bounds how long `node wait` goes between snapshot checks
// when no SSE event arrives; tests override it for speed.
var waitFallbackPoll = 30 * time.Second

// waitRPCTimeout bounds each non-SSE hub call inside `node wait`.
const waitRPCTimeout = 15 * time.Second

type waitResult struct {
	Reason     string           `json:"reason"`
	State      store.State      `json:"state,omitempty"`
	ReadyPhase string           `json:"ready_phase,omitempty"`
	Text       string           `json:"text,omitempty"`
	Messages   []store.InboxMsg `json:"messages,omitempty"`
}

// nodeWaitHub resolves this session's node and returns a hub client whose
// auth refreshes the node token on every request/reconnect so long waits
// never fail on token expiry.
func (a *app) nodeWaitHub() (*hubclient.Client, boxd.LocalNode, error) {
	if err := a.loadConfig(); err != nil {
		return nil, boxd.LocalNode{}, err
	}
	ln, ok, err := a.localNode()
	if err != nil {
		return nil, ln, err
	}
	if ln.Path == "" {
		return nil, ln, errNoNode
	}
	a.self = ln.Path
	envTok := os.Getenv("BMESH_TOKEN")
	if !ok {
		if p, _, _, _ := tokenClaims(envTok); p != ln.Path {
			return nil, ln, fail(exitRefused, "node %s is no session this box started; run it on its own box", ln.Path)
		}
		return a.client(hubclient.NodeTokenAuth(envTok)), ln, nil
	}
	// Verify we can obtain a token up front before locking and streaming.
	if _, err := a.freshNodeToken(ln, envTok); err != nil {
		return nil, ln, err
	}
	var tokMu sync.Mutex
	authFn := func(req *http.Request, _ []byte, _ time.Time) error {
		tokMu.Lock()
		tok, err := a.freshNodeToken(ln, envTok)
		tokMu.Unlock()
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		return nil
	}
	return a.client(authFn), ln, nil
}

func (a *app) freshNodeToken(ln boxd.LocalNode, envTok string) (string, error) {
	if envTok != "" {
		if p, _, exp, _ := tokenClaims(envTok); p == ln.Path && time.Until(exp) > time.Hour {
			return envTok, nil
		}
	}
	return a.nodeToken(ln)
}

// nodeWait blocks until a hub breaker trips for this node (landing finished,
// refused, or cancelled; an actionable inbox message; stop/delete; or
// timeout), holding a local advisory lock so boxd knows not to double-wake.
func (a *app) nodeWait(args []string) error {
	fs := a.flags("node wait")
	forMode := fs.String("for", "", "what to wait for: landing or inbox (default: landing when queued/landing, else inbox)")
	timeout := fs.Duration("timeout", 25*time.Minute, "safety auto-release timeout")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fail(exitUsage, nodeWaitUsage)
	}
	if *forMode != "" && *forMode != "landing" && *forMode != "inbox" {
		return fail(exitUsage, "--for %q: want landing or inbox", *forMode)
	}
	if *timeout <= 0 {
		return fail(exitUsage, "--timeout must be positive")
	}
	c, ln, err := a.nodeWaitHub()
	if err != nil {
		return err
	}
	unlock, ok, err := boxd.AcquireWaiterLock(stateDir(), ln.Path)
	if err != nil {
		p, _ := boxd.WaiterLockPath(stateDir(), ln.Path)
		return fail(exitRefused, "refused: cannot lock %s.lock: %v", p, err)
	}
	if !ok {
		return fail(exitRefused, "refused: another waiter is already active for %s", ln.Path)
	}
	defer unlock()

	sigCtx, stopSig := signal.NotifyContext(a.baseCtx(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	waitCtx, cancelWait := context.WithTimeout(sigCtx, *timeout)
	defer cancelWait()

	checkC := make(chan struct{}, 1)
	trigger := func() {
		select {
		case checkC <- struct{}{}:
		default:
		}
	}

	// Subscribe at tail=1 BEFORE reading the initial snapshot; the connect
	// hook fires checkC as soon as the hub has subscribed and flushed 200.
	streamCtx, cancelStream := context.WithCancel(waitCtx)
	defer cancelStream()
	sub := *c
	baseTransport := http.DefaultTransport
	if c.HTTP != nil && c.HTTP.Transport != nil {
		baseTransport = c.HTTP.Transport
	}
	sub.HTTP = &http.Client{Transport: waitConnectHook{base: baseTransport, on: trigger}}

	streamErrC := make(chan error, 1)
	go func() {
		err := sub.Subscribe(streamCtx, -1, func(e store.Event) error {
			if e.Kind == hub.StreamReset || e.To == ln.Path || waitEventTouches(e, ln.Path) {
				trigger()
			}
			return nil
		})
		if err != nil && streamCtx.Err() == nil {
			select {
			case streamErrC <- err:
			default:
			}
		}
	}()

	// If the hub is temporarily unreachable on initial connect, still run an
	// initial check shortly instead of waiting a full fallback interval.
	initT := time.NewTimer(2 * time.Second)
	defer initT.Stop()
	poll := time.NewTicker(waitFallbackPoll)
	defer poll.Stop()

	mode := *forMode
	for {
		select {
		case <-waitCtx.Done():
			if sigCtx.Err() != nil {
				return sigCtx.Err()
			}
			res := waitResult{Reason: "timeout"}
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if n, err := c.GetNode(rctx, ln.Path); err == nil {
				res.State, res.ReadyPhase = n.State, n.ReadyPhase
			}
			cancel()
			res.Text = fmt.Sprintf("timeout after %s (state: %s, ready: %s)", *timeout, cmpOr(string(res.State), "unknown"), cmpOr(res.ReadyPhase, "none"))
			if a.json {
				_ = a.printJSON(res)
			} else {
				fmt.Fprintln(a.stdout, res.Text)
			}
			return fail(exitTimeout, "")

		case serr := <-streamErrC:
			if isNodeGoneErr(serr) {
				a.measure = false
				return a.printWaitResult(waitResult{Reason: "gone", Text: fmt.Sprintf("gone: %s deleted; do nothing and end your turn immediately", ln.Path)}, store.Node{})
			}
			// Other fatal 4xx on the stream: verify once via GetNode.
			trigger()

		case <-initT.C:
			trigger()

		case <-poll.C:
			trigger()

		case <-checkC:
			initT.Stop()
			res, n, done, err := a.evalWaitOnce(waitCtx, c, ln.Path, &mode)
			if err != nil {
				// Transient RPC failure; keep waiting until next event/poll.
				continue
			}
			if !done {
				continue
			}
			if res.Reason == "landed" || res.Reason == "stopped" || res.Reason == "gone" {
				a.measure = false
			}
			return a.printWaitResult(res, n)
		}
	}
}

func (a *app) evalWaitOnce(ctx context.Context, c *hubclient.Client, path string, mode *string) (waitResult, store.Node, bool, error) {
	rctx, cancel := context.WithTimeout(ctx, waitRPCTimeout)
	n, err := c.GetNode(rctx, path)
	cancel()
	if err != nil {
		if isNodeGoneErr(err) {
			return waitResult{Reason: "gone", Text: fmt.Sprintf("gone: %s deleted; do nothing and end your turn immediately", path)}, store.Node{}, true, nil
		}
		return waitResult{}, store.Node{}, false, err
	}
	if *mode == "" {
		if n.ReadyPhase == "queued" || n.State == store.Landing {
			*mode = "landing"
		} else {
			*mode = "inbox"
		}
	}

	ictx, icancel := context.WithTimeout(ctx, waitRPCTimeout)
	unread, err := c.Inbox(ictx, path, true, 0)
	icancel()
	if err != nil {
		if isNodeGoneErr(err) {
			return waitResult{Reason: "gone", Text: fmt.Sprintf("gone: %s deleted; do nothing and end your turn immediately", path)}, n, true, nil
		}
		return waitResult{}, n, false, err
	}

	res, tripped := checkWaitBreakers(*mode, n, unread)
	if !tripped {
		return waitResult{}, n, false, nil
	}
	// Mark delivered messages read BEFORE returning and releasing the waiter lock
	// so boxd's fallback wake sees zero unread messages (no double wake).
	for _, m := range res.Messages {
		mctx, mcancel := context.WithTimeout(ctx, waitRPCTimeout)
		if merr := c.MarkRead(mctx, path, m.ID); merr != nil {
			fmt.Fprintf(a.stderr, "bmesh: mark read #%d: %v\n", m.ID, merr)
		}
		mcancel()
	}
	return res, n, true, nil
}

// checkWaitBreakers is the pure breaker predicate over (mode, node, unread).
func checkWaitBreakers(mode string, n store.Node, unread []store.InboxMsg) (waitResult, bool) {
	if n.State == store.Stopped {
		return waitResult{
			Reason:     "stopped",
			State:      n.State,
			ReadyPhase: n.ReadyPhase,
			Text:       "stopped: do nothing and end your turn immediately",
		}, true
	}

	// Filter out hold/release coordination messages while a landing is still
	// queued (except a `now` hold, which asks the lead to stop immediately):
	// `bmesh hold --gate land` pauses the daemon's lander and `bmesh release`
	// resumes it; waking the lead on those would race d.land() in the worktree.
	var actionable []store.InboxMsg
	for _, m := range unread {
		if mode == "landing" && n.ReadyPhase == "queued" {
			if m.Kind == "release" {
				continue
			}
			if m.Kind == "hold" && n.HoldGate != "now" {
				continue
			}
		}
		actionable = append(actionable, m)
	}

	if len(actionable) > 0 {
		reason := "inbox"
		if mode == "landing" {
			switch {
			case n.ReadyPhase == "landed" || n.State == store.Done:
				reason = "landed"
			case n.ReadyPhase == "refused":
				reason = "refused"
			case n.ReadyPhase == "cancelled" && n.State != store.Landing:
				reason = "cancelled"
			default:
				// d.landed() and d.refuse() send the inbox message before
				// SetReady commits, so inbox.sent can arrive while ReadyPhase
				// still reads "queued"; classify trusted outcome messages
				// directly so Reason and stdout notes stay accurate.
				for _, m := range actionable {
					if !strings.HasPrefix(m.From, "box:") && m.From != "operator" {
						continue
					}
					switch {
					case strings.HasPrefix(m.Body, "landed: "):
						reason = "landed"
					case strings.HasPrefix(m.Body, "landing refused: "):
						reason = "refused"
					}
				}
			}
		}
		return waitResult{
			Reason:     reason,
			State:      n.State,
			ReadyPhase: n.ReadyPhase,
			Messages:   actionable,
		}, true
	}

	if mode == "landing" {
		switch {
		case n.ReadyPhase == "landed" || n.State == store.Done:
			return waitResult{
				Reason:     "landed",
				State:      n.State,
				ReadyPhase: n.ReadyPhase,
				Text:       "landed: " + cmpOr(n.ReadyText, n.StateText),
			}, true
		case n.ReadyPhase == "refused":
			return waitResult{
				Reason:     "refused",
				State:      n.State,
				ReadyPhase: n.ReadyPhase,
				Text:       "landing refused: " + cmpOr(n.ReadyText, n.StateText),
			}, true
		case n.ReadyPhase == "cancelled" && n.State != store.Landing:
			return waitResult{
				Reason:     "cancelled",
				State:      n.State,
				ReadyPhase: n.ReadyPhase,
				Text:       "landing cancelled",
			}, true
		case n.ReadyPhase == "" && n.State != store.Landing:
			return waitResult{
				Reason:     "no_landing",
				State:      n.State,
				ReadyPhase: n.ReadyPhase,
				Text:       fmt.Sprintf("no landing queued (state: %s)", n.State),
			}, true
		}
	}

	return waitResult{}, false
}

func (a *app) printWaitResult(res waitResult, n store.Node) error {
	if a.json {
		return a.printJSON(res)
	}
	if len(res.Messages) > 0 {
		for _, m := range res.Messages {
			fmt.Fprintf(a.stdout, "#%d %s from %s at %s:\n%s\n", m.ID, m.Kind, m.From, m.CreatedAt.UTC().Format(time.RFC3339), strings.TrimRight(m.Body, "\n"))
		}
		if n.HoldGate == "now" {
			fmt.Fprintf(a.stdout, "held now: %s; end your turn: bmesh release wakes you\n", n.HoldText)
		}
		if n.ReadyPhase == "queued" && res.Reason == "inbox" {
			fmt.Fprintf(a.stdout, "note: landing is still queued (state: %s); run bmesh land --cancel if this changes the landing\n", n.State)
		}
		return nil
	}
	fmt.Fprintln(a.stdout, res.Text)
	return nil
}

func isNodeGoneErr(err error) bool {
	if errors.Is(err, hubclient.ErrNotFound) {
		return true
	}
	var he *hubclient.Error
	return errors.As(err, &he) && errors.Is(err, hubclient.ErrUnauthenticated) && strings.Contains(he.Message, "no such node")
}

func waitEventTouches(e store.Event, nodePath string) bool {
	if e.PayloadJSON == "" {
		return false
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(e.PayloadJSON), &raw); err != nil {
		return false
	}
	if s, _ := raw["node"].(string); s == nodePath {
		return true
	}
	if s, _ := raw["to"].(string); s == nodePath {
		return true
	}
	return false
}

type waitConnectHook struct {
	base http.RoundTripper
	on   func()
}

func (h waitConnectHook) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := h.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK && strings.HasSuffix(req.URL.Path, "/v1/stream") {
		h.on()
	}
	return resp, err
}
