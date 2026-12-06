package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp"
	"github.com/rickdiculousli/buildermesh/internal/session"
)

const contextUsage = "usage: bmesh node context [--json] | context compact [--state-file P] [--keep T] [--pause]"

// contextConfig is [context] from the config the command loaded, else from
// the config file, else false: a config that won't load says nothing.
func (a *app) contextConfig() (config.ContextConfig, bool) {
	if a.cfg != nil {
		return a.cfg.Context, true
	}
	p := a.configPath
	if p == "" {
		p = config.Path()
	}
	cfg, err := config.Load(p)
	if err != nil {
		return config.ContextConfig{}, false
	}
	return cfg.Context, true
}

// childNode is the node this command acts as when it has a parent (an
// executor, a round's engineer, a routine instance), else "": those never
// hear a context, which is their lead's to act on.
func (a *app) childNode() string {
	if p := cmp.Or(a.self, a.givenNode()); strings.Contains(p, ".") {
		return p
	}
	return ""
}

// contextLine is the line run prints last when this session's context has
// crossed a nudge, or dropped, since it last heard (094), else "".
func (a *app) contextLine() string {
	if a.childNode() != "" {
		return ""
	}
	r, ok := session.Measure(os.Getenv)
	if !ok {
		return ""
	}
	c, ok := a.contextConfig()
	if !ok {
		return ""
	}
	line, _ := session.Heard(config.StateDir(), c, r, time.Now())
	return line
}

// cmdContext prints this session's context with the advice for it:
// `context 312k (claude session ec03a02c): <advice>`, or that no session
// it can measure runs it (exit 0). The session has then heard it, so the
// next command's line doesn't repeat it; a compaction's line, which the
// advice doesn't carry, goes to stderr. `context compact` queues the
// harness-specific compaction (and resume) into this T3 thread or prints it.
func (a *app) cmdContext(args []string) error {
	if len(args) > 0 && args[0] == "compact" {
		return a.cmdContextCompact(args[1:])
	}
	fs := a.flags("node context")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fail(exitUsage, contextUsage)
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	c := a.cfg.Context
	child := a.childNode()
	if child == "" {
		if ln, _, err := a.localNode(); err == nil && strings.Contains(ln.Path, ".") {
			child = ln.Path
		}
	}
	var r session.Reading
	ok := false
	if child == "" {
		r, ok = session.Measure(os.Getenv)
	}
	advice := ""
	if ok && r.Main {
		if line, compacted := session.Heard(config.StateDir(), c, r, time.Now()); compacted {
			fmt.Fprintln(a.stderr, line)
		}
		advice = contextAdvice(c, r.Tokens, r.Window, session.IsLead(config.StateDir(), r.ID))
	}
	if a.json {
		out := struct {
			Measured bool   `json:"measured"`
			Harness  string `json:"harness,omitempty"`
			Session  string `json:"session,omitempty"`
			Tokens   int    `json:"tokens,omitempty"`
			Window   int    `json:"window,omitempty"`
			Main     bool   `json:"main,omitempty"`
			Advice   string `json:"advice,omitempty"`
		}{ok, r.Harness, r.ID, r.Tokens, r.Window, r.Main, advice}
		return json.NewEncoder(a.stdout).Encode(out)
	}
	switch {
	case child != "":
		fmt.Fprintf(a.stdout, "context: none for %s, a node under another: its lead's session acts on the context\n", child)
	case !ok:
		fmt.Fprintln(a.stdout, "context: no session bmesh can measure (Claude Code names its session in CLAUDE_CODE_SESSION_ID, Codex in CODEX_THREAD_ID, Antigravity in ANTIGRAVITY_CONVERSATION_ID)")
	case !r.Main:
		fmt.Fprintf(a.stdout, "context %s (%s session %s, not on its own thread: its main thread acts on it)\n", session.FormatTokens(r.Tokens, r.Window), r.Harness, r.Short())
	case advice != "":
		fmt.Fprintf(a.stdout, "context %s (%s session %s): %s\n", session.FormatTokens(r.Tokens, r.Window), r.Harness, r.Short(), advice)
	default:
		fmt.Fprintf(a.stdout, "context %s (%s session %s)\n", session.FormatTokens(r.Tokens, r.Window), r.Harness, r.Short())
	}
	return nil
}

// cmdContextCompact queues the harness-appropriate compaction (and resume)
// messages into this session's T3 thread, or prints them for the operator
// outside T3.
func (a *app) cmdContextCompact(args []string) error {
	fs := a.flags("node context compact")
	stateFile := fs.String("state-file", "", "the state file to read on resume (outside git and temp)")
	keep := fs.String("keep", "", "what the compaction must keep beyond the state file")
	pause := fs.Bool("pause", false, "queue the compaction alone, without the resume message")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fail(exitUsage, contextUsage)
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ln, _, _ := a.localNode()
	nodePath := cmp.Or(a.self, a.givenNode(), ln.Path)
	if strings.Contains(nodePath, ".") {
		return fail(exitRefused, "refused: %s is a node under another: its lead's session acts on the context", nodePath)
	}
	harness := ""
	if r, ok := session.Measure(os.Getenv); ok {
		if !r.Main {
			return fail(exitRefused, "refused: not on the session's own thread: its main thread acts on the context")
		}
		harness = r.Harness
	} else if h, _, ok := session.DetectMainSession(os.Getenv); ok {
		harness = h
	} else if hasSessionEnv(os.Getenv) {
		return fail(exitRefused, "refused: not on the session's own thread: its main thread acts on the context")
	}
	if harness == "" && ln.Harness != "" {
		harness = ln.Harness
	}
	isNode := nodePath != ""
	thread := strings.TrimSpace(os.Getenv("T3CODE_THREAD_ID"))
	if thread == "" && ln.RunnerKind == "t3" && ln.RunnerThread != "" {
		thread = ln.RunnerThread
	}
	msgs := session.CompactMessages(harness, *stateFile, *keep, *pause, isNode)
	queued := false
	if thread != "" {
		ctx, cancel := context.WithTimeout(a.baseCtx(), 60*time.Second)
		defer cancel()
		ok, err := a.queueT3Messages(ctx, thread, msgs)
		if err != nil {
			return err
		}
		queued = ok
	}
	if a.json {
		return json.NewEncoder(a.stdout).Encode(struct {
			Harness  string   `json:"harness,omitempty"`
			Thread   string   `json:"thread,omitempty"`
			Queued   bool     `json:"queued"`
			Messages []string `json:"messages"`
		}{harness, thread, queued, msgs})
	}
	if queued {
		if *pause {
			fmt.Fprintf(a.stdout, "Queued the compaction into T3 thread %s; it runs after this turn.\n", thread)
		} else {
			fmt.Fprintf(a.stdout, "Queued the compaction and the resume message into T3 thread %s; they run after this turn.\n", thread)
		}
		return nil
	}
	fmt.Fprintln(a.stdout, "No thread to send into; ask the operator to send, in order:")
	for _, m := range msgs {
		fmt.Fprintf(a.stdout, "  %s\n", m)
	}
	return nil
}

func hasSessionEnv(getenv func(string) string) bool {
	return getenv("CLAUDE_CODE_SESSION_ID") != "" || getenv("ANTIGRAVITY_CONVERSATION_ID") != "" || getenv("CODEX_THREAD_ID") != ""
}

// compactRequestID is deterministic per (thread, index, message, UTC minute)
// so a session-expiry retry or immediate re-run doesn't queue `/compact` twice.
func compactRequestID(thread string, idx int, msg string, now time.Time) string {
	sum := sha256.Sum256([]byte(thread + "\x00" + strconv.Itoa(idx) + "\x00" + msg + "\x00" + now.UTC().Truncate(time.Minute).Format(time.RFC3339)))
	return "bmesh-compact-" + hex.EncodeToString(sum[:])
}

// queueT3Messages sends msgs in order into T3 thread with mode "queue",
// trying: the session's ACP MCP endpoint, bmesh's saved T3 sign-in token,
// then the t3 CLI on PATH. Returns (false, nil) when no channel is present.
func (a *app) queueT3Messages(ctx context.Context, thread string, msgs []string) (bool, error) {
	now := time.Now()
	if c := a.t3MCPClient(); c != nil {
		for i, m := range msgs {
			if err := c.Call(ctx, "t3_thread_send", map[string]any{
				"threadId":        thread,
				"message":         m,
				"mode":            "queue",
				"clientRequestId": compactRequestID(thread, i, m, now),
			}, nil); err != nil {
				if i > 0 {
					return false, fmt.Errorf("queue into T3 thread %s (note: /compact was already queued): %w", thread, err)
				}
				return false, fmt.Errorf("queue into T3 thread %s: %w", thread, err)
			}
		}
		return true, nil
	}
	cmd := t3CLICommand()
	if len(cmd) == 0 {
		return false, nil
	}
	for i, m := range msgs {
		argv := append(append([]string{}, cmd[1:]...), "thread", "send", thread, "-")
		c := exec.CommandContext(ctx, cmd[0], argv...)
		c.Stdin = strings.NewReader(m)
		var stderr bytes.Buffer
		c.Stderr = &stderr
		if err := c.Run(); err != nil {
			partial := ""
			if i > 0 {
				partial = " (note: /compact was already queued)"
			}
			if detail := strings.TrimSpace(stderr.String()); detail != "" {
				return false, fmt.Errorf("queue into T3 thread %s%s: %s (%w)", thread, partial, detail, err)
			}
			return false, fmt.Errorf("queue into T3 thread %s%s: %w", thread, partial, err)
		}
	}
	return true, nil
}

// t3MCPClient returns a t3mcp.Client from the session's ACP MCP env vars or
// bmesh's saved T3 token, or nil when neither is usable.
func (a *app) t3MCPClient() *t3mcp.Client {
	if ep := strings.TrimSpace(os.Getenv("T3_ACP_MCP_ENDPOINT")); ep != "" {
		auth := strings.TrimSpace(os.Getenv("T3_ACP_MCP_AUTHORIZATION"))
		if tok, ok := cutBearer(auth); ok && tok != "" {
			return &t3mcp.Client{URL: ep, Token: tok}
		}
	}
	if a.cfg != nil && a.cfg.Runner.T3Server != "" {
		tok, err := t3mcp.ReadToken(a.cfg.T3TokenPath())
		if err == nil && tok.Token != "" && tok.ExpiresAt.After(time.Now()) && t3mcp.SameServer(tok.Server, a.cfg.Runner.T3Server) {
			return &t3mcp.Client{URL: strings.TrimRight(a.cfg.Runner.T3Server, "/") + "/mcp", Token: tok.Token}
		}
	}
	return nil
}

func cutBearer(s string) (string, bool) {
	if len(s) >= 7 && strings.EqualFold(s[:7], "Bearer ") {
		return strings.TrimSpace(s[7:]), true
	}
	return "", false
}

func t3CLICommand() []string {
	if raw := strings.TrimSpace(os.Getenv("BMESH_T3_COMMAND")); raw != "" {
		return strings.Fields(raw)
	}
	if p, err := exec.LookPath("t3"); err == nil {
		return []string{p}
	}
	return nil
}

// contextAdvice is the advice at tokens, scaled to window when known, to a
// lead's session when lead, or below nudge_from when the first nudge is still
// ahead; "" with nudges off.
func contextAdvice(c config.ContextConfig, tokens, window int, lead bool) string {
	eff := session.Thresholds(c, window)
	if eff.NudgeFrom <= 0 {
		return ""
	}
	if level := session.Level(eff, tokens); level > 0 {
		return session.Advice(eff, level, lead)
	}
	return "Nothing to do before " + session.K(eff.NudgeFrom) + "."
}
