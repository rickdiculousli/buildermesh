package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp/t3fake"
	"github.com/rickdiculousli/buildermesh/internal/session"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func writeAgyTranscript(t *testing.T, appData, id string, lines ...string) {
	t.Helper()
	p := filepath.Join(appData, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func writeCodexTranscript(t *testing.T, codexHome, id string, lines ...string) {
	t.Helper()
	p := filepath.Join(codexHome, "sessions", "2026", "12", "06", "rollout-2026-12-06T01-00-00-"+id+".jsonl")
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func agyTurn(tokens int) string {
	in := min(tokens, 2000)
	cr := tokens - in
	return fmt.Sprintf(`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-29T05:30:00Z","model":"gemini-4-neon-high","input_tokens":%d,"cache_read_tokens":%d,"output_tokens":400,"tool_calls":[{"name":"run_command","args":{}}]}`, in, cr)
}

func codexTurn(tokens, window int) string {
	return fmt.Sprintf(`{"timestamp":"2026-12-06T01:01:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":200},"model_context_window":%d}}}`,
		tokens, tokens/2, window)
}

const (
	agyUser = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"hi"}`
	agySub  = `{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] timestamp=2026-11-29T05:32:39Z sender=parent-1 priority=MESSAGE_PRIORITY_HIGH content=task"}`
)

func TestContextAntigravityNudgeAndCompaction(t *testing.T) {
	setup(t)
	appData := t.TempDir()
	id := "c1b8ea49-26d5-46d1"
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appData)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", id)

	writeAgyTranscript(t, appData, id, agyUser, agyTurn(200000))
	out, errs, code := runCLI(t, nil, "node", "context")
	if code != 0 || errs != "" || !strings.Contains(out, "context 200k (antigravity session c1b8ea49): Nothing to do before 250k.") {
		t.Fatalf("below nudge_from: code=%d out=%q err=%q", code, out, errs)
	}

	out, errs, code = runCLI(t, nil, "node", "context", "--json")
	if code != 0 || errs != "" {
		t.Fatalf("context --json: code=%d out=%q err=%q", code, out, errs)
	}
	var got struct {
		Measured bool   `json:"measured"`
		Harness  string `json:"harness"`
		Session  string `json:"session"`
		Tokens   int    `json:"tokens"`
		Main     bool   `json:"main"`
		Advice   string `json:"advice"`
	}
	must(t, json.Unmarshal([]byte(out), &got))
	if !got.Measured || got.Harness != "antigravity" || got.Session != id || got.Tokens != 200000 || !got.Main {
		t.Fatalf("context --json = %+v", got)
	}

	// Regular command past compact_from (350k) prints one compact line on stderr, never stdout.
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(354000))
	out, errs, code = runCLI(t, nil, "status", "--json")
	if code != 0 || !json.Valid([]byte(out)) {
		t.Fatalf("status --json: code=%d out=%q err=%q", code, out, errs)
	}
	if !strings.Contains(errs, "bmesh: this session's context is 354k.") || !strings.Contains(errs, "bmesh node context compact --state-file") {
		t.Fatalf("stderr at 354k = %q; want compact advice", errs)
	}

	// Same level (and below 450k with default nudge_every=0) is not repeated.
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(406000))
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || errs != "" {
		t.Fatalf("repeat at 406k: code=%d err=%q; want no stderr", code, errs)
	}

	// Drop below last heard level reports compaction once.
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(38000))
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || !strings.Contains(errs, "bmesh: this session compacted (406k -> 38k);") {
		t.Fatalf("compaction drop: code=%d err=%q", code, errs)
	}
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || errs != "" {
		t.Fatalf("after compaction drop: code=%d err=%q; want no repeat", code, errs)
	}

	// Invoked subagent stays silent on regular commands and reports off-main on `node context`.
	subID := "sub-595855f9"
	writeAgyTranscript(t, appData, subID, agySub, agyTurn(360000))
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", subID)
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || errs != "" {
		t.Fatalf("subagent status: code=%d err=%q; want silent", code, errs)
	}
	out, errs, code = runCLI(t, nil, "node", "context")
	if code != 0 || errs != "" || !strings.Contains(out, "not on its own thread") {
		t.Fatalf("subagent context: code=%d out=%q err=%q", code, out, errs)
	}

	// Child node under a parent says its lead acts on the context.
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", id)
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(360000))
	t.Setenv("BMESH_NODE", "demo-001.api")
	out, errs, code = runCLI(t, nil, "node", "context")
	if code != 0 || errs != "" || !strings.Contains(out, "context: none for demo-001.api, a node under another") {
		t.Fatalf("child node context: code=%d out=%q err=%q", code, out, errs)
	}
}

func TestContextCodexWindowScaling(t *testing.T) {
	setup(t)
	codexHome := t.TempDir()
	id := "01a12e2e-4fbc-7691"
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_THREAD_ID", id)

	meta := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"session_id":%q,"source":"vscode"}}`, id, id)
	writeCodexTranscript(t, codexHome, id, meta, codexTurn(90000, 475000))
	out, errs, code := runCLI(t, nil, "node", "context")
	if code != 0 || errs != "" || !strings.Contains(out, "context 90k/475k (codex session 01a12e2e): Nothing to do before 118k.") {
		t.Fatalf("below scaled nudge_from: code=%d out=%q err=%q", code, out, errs)
	}

	writeCodexTranscript(t, codexHome, id, meta, codexTurn(170000, 475000))
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || !strings.Contains(errs, "bmesh: this session's context is 170k/475k.") || !strings.Contains(errs, "Best to compact at next milestone") {
		t.Fatalf("scaled compact_from: code=%d err=%q", code, errs)
	}
}

func TestStartedMarksLeadAndRecordsSessionAndHarness(t *testing.T) {
	e := setup(t)
	appData := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appData)

	put := func(path, role string) {
		now := time.Now().UTC()
		_, err := e.st.CreateNode(context.Background(), store.Node{
			Path: path, Role: role, Repo: "demo", Host: testHost,
			CreatedAt: now, UpdatedAt: now,
		})
		must(t, err)
		must(t, localNodes().Save(boxd.LocalNode{
			Path: path, Role: role, Repo: "demo", RunnerKind: "t3", RunnerThread: path + "-t3", CreatedAt: now,
		}))
	}
	put("demo-001", auth.RoleLead)
	put("demo-fix-1", auth.RoleFixer)

	leadID, fixerID := "lead-agy-1", "fixer-agy-1"
	writeAgyTranscript(t, appData, leadID, agyUser, agyTurn(200000))
	writeAgyTranscript(t, appData, fixerID, agyUser, agyTurn(200000))

	t.Setenv("BMESH_NODE", "demo-001")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", leadID)
	e.ok("node", "event", "started", "--text", "building")

	t.Setenv("BMESH_NODE", "demo-fix-1")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", fixerID)
	e.ok("node", "event", "started", "--text", "fixing")

	// Both top-level nodes recorded their session id and harness on LocalNode.
	for path, wantID := range map[string]string{"demo-001": leadID, "demo-fix-1": fixerID} {
		ln, ok, err := localNodes().Load(path)
		if err != nil || !ok || ln.Session != wantID || ln.Harness != "antigravity" {
			t.Fatalf("LocalNode(%s) = %+v, %v, %v; want session %s harness antigravity", path, ln, ok, err, wantID)
		}
	}

	// Past compact_from (350k): lead hears compact-or-hand-off advice, fixer hears general compact advice.
	writeAgyTranscript(t, appData, leadID, agyUser, agyTurn(354000))
	t.Setenv("BMESH_NODE", "demo-001")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", leadID)
	_, errs, code := runCLI(t, nil, "node", "inbox")
	if code != 0 || !strings.Contains(errs, "Best to compact at next milestone") || !strings.Contains(errs, "hand the next run of settled work to an executor") {
		t.Fatalf("lead inbox at 354k: code=%d err=%q", code, errs)
	}

	writeAgyTranscript(t, appData, fixerID, agyUser, agyTurn(354000))
	t.Setenv("BMESH_NODE", "demo-fix-1")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", fixerID)
	_, errs, code = runCLI(t, nil, "node", "inbox")
	if code != 0 || !strings.Contains(errs, "Best to compact at next milestone") || strings.Contains(errs, "executor") {
		t.Fatalf("fixer inbox at 354k: code=%d err=%q", code, errs)
	}

	// Past compact_soon (450k): both lead and fixer get safe-point compact advice.
	writeAgyTranscript(t, appData, leadID, agyUser, agyTurn(462000))
	t.Setenv("BMESH_NODE", "demo-001")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", leadID)
	out := e.ok("node", "context")
	if !strings.Contains(out, "Best to compact at next safe point.") {
		t.Fatalf("lead context at 462k = %q", out)
	}

	// Both harnesses set with Antigravity newer: started marks and records the Antigravity session.
	put("demo-002", auth.RoleLead)
	claudeDir := t.TempDir()
	claudePath := filepath.Join(claudeDir, "projects", "-repo", "old-claude.jsonl")
	must(t, os.MkdirAll(filepath.Dir(claudePath), 0o755))
	must(t, os.WriteFile(claudePath, []byte(`{"type":"assistant","isSidechain":false,"message":{"id":"m1","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}],"usage":{"input_tokens":200000}}}`+"\n"), 0o600))
	old := time.Now().Add(-time.Minute)
	must(t, os.Chtimes(claudePath, old, old))

	nestedID := "nested-agy-2"
	writeAgyTranscript(t, appData, nestedID, agyUser, agyTurn(200000))
	t.Setenv("BMESH_NODE", "demo-002")
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "old-claude")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", nestedID)
	e.ok("node", "event", "started", "--text", "building nested")

	ln, ok, err := localNodes().Load("demo-002")
	if err != nil || !ok || ln.Session != nestedID || ln.Harness != "antigravity" {
		t.Fatalf("nested LocalNode(demo-002) = %+v, %v, %v; want session %s", ln, ok, err, nestedID)
	}

	// Codex lead running `started` before its first token_count still marks lead and records Session+Harness.
	put("demo-003", auth.RoleLead)
	codexHome := t.TempDir()
	codexID := "codex-first-turn"
	codexMeta := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"session_id":%q,"source":"vscode"}}`, codexID, codexID)
	writeCodexTranscript(t, codexHome, codexID, codexMeta)
	t.Setenv("BMESH_NODE", "demo-003")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_THREAD_ID", codexID)
	e.ok("node", "event", "started", "--text", "building on codex")

	ln, ok, err = localNodes().Load("demo-003")
	if err != nil || !ok || ln.Session != codexID || ln.Harness != "codex" {
		t.Fatalf("codex LocalNode(demo-003) = %+v, %v, %v; want session %s harness codex", ln, ok, err, codexID)
	}
	if !session.IsLead(config.StateDir(), codexID) {
		t.Fatal("codex lead was not marked as lead before first token_count")
	}
}

func TestContextCompactQueuesIntoT3AndPrintsOutsideT3(t *testing.T) {
	setup(t)
	srv := t3fake.New()
	defer srv.Close()
	srv.Tokens["fake-tok"] = "full-access"
	srv.Threads["th-agy"] = &t3fake.Thread{ID: "th-agy", Model: "gemini-4-neon"}
	srv.Threads["th-claude"] = &t3fake.Thread{ID: "th-claude", Model: "claude-opus-5-5"}
	srv.Threads["th-codex"] = &t3fake.Thread{ID: "th-codex", Model: "gpt-6"}

	t.Setenv("T3_ACP_MCP_ENDPOINT", srv.URL+"/mcp")
	t.Setenv("T3_ACP_MCP_AUTHORIZATION", "Bearer fake-tok")

	// Antigravity lead: queues 1 combined message into T3 thread, no trailing stderr nudge.
	appData := t.TempDir()
	writeAgyTranscript(t, appData, "agy-c1", agyUser, agyTurn(460000))
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appData)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "agy-c1")
	t.Setenv("T3CODE_THREAD_ID", "th-agy")
	t.Setenv("BMESH_NODE", "demo-001")
	out, errs, code := runCLI(t, nil, "node", "context", "compact", "--state-file", "cache/lead.md", "--keep", "avoid approach X")
	if code != 0 || errs != "" || !strings.Contains(out, "Queued the compaction and the resume message into T3 thread th-agy") {
		t.Fatalf("agy compact: code=%d out=%q err=%q", code, out, errs)
	}
	if len(srv.Sends) != 1 || srv.Sends[0].Thread != "th-agy" || srv.Sends[0].Mode != "queue" ||
		!strings.HasPrefix(srv.Sends[0].ClientRequestID, "bmesh-compact-") ||
		srv.Sends[0].Message != "/compact avoid approach X Then: Read cache/lead.md, run bmesh node inbox, and continue from its Next." {
		t.Fatalf("agy queued = %+v", srv.Sends)
	}

	// Antigravity --pause queues bare /compact alone.
	srv.Sends = nil
	out, errs, code = runCLI(t, nil, "node", "context", "compact", "--state-file", "cache/lead.md", "--pause")
	if code != 0 || errs != "" || !strings.Contains(out, "Queued the compaction into T3 thread th-agy") {
		t.Fatalf("agy pause: code=%d out=%q err=%q", code, out, errs)
	}
	if len(srv.Sends) != 1 || srv.Sends[0].Message != "/compact" || srv.Sends[0].Mode != "queue" {
		t.Fatalf("agy pause queued = %+v", srv.Sends)
	}

	// Codex lead: queues 2 messages (/compact + resume).
	srv.Sends = nil
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "codex-c1")
	t.Setenv("T3CODE_THREAD_ID", "th-codex")
	out, errs, code = runCLI(t, nil, "node", "context", "compact", "--state-file", "cache/lead.md")
	if code != 0 || errs != "" {
		t.Fatalf("codex compact: code=%d out=%q err=%q", code, out, errs)
	}
	if len(srv.Sends) != 2 || srv.Sends[0].Message != "/compact" || srv.Sends[0].Mode != "queue" ||
		srv.Sends[1].Message != "Read cache/lead.md, run bmesh node inbox, and continue from its Next." || srv.Sends[1].Mode != "queue" {
		t.Fatalf("codex queued = %+v", srv.Sends)
	}

	// Claude coordinator (no BMESH_NODE) outside T3 prints two messages using `bmesh status`.
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-c1")
	t.Setenv("T3CODE_THREAD_ID", "")
	t.Setenv("BMESH_NODE", "")
	out, errs, code = runCLI(t, nil, "node", "context", "compact", "--state-file", "cache/coord.md", "--keep", "note")
	if code != 0 || errs != "" || !strings.Contains(out, "No thread to send into") || !strings.Contains(out, "  /compact note\n") || !strings.Contains(out, "  Read cache/coord.md, run bmesh status, and continue from its Next.\n") {
		t.Fatalf("claude outside T3: code=%d out=%q err=%q", code, out, errs)
	}

	// Child node via BMESH_NODE is refused.
	t.Setenv("BMESH_NODE", "demo-001.api")
	_, errs, code = runCLI(t, nil, "node", "context", "compact")
	if code != exitRefused || !strings.Contains(errs, "a node under another") {
		t.Fatalf("child node compact: code=%d err=%q", code, errs)
	}

	// Worktree-resolved child node (BMESH_NODE unset) is also refused.
	execWT := t.TempDir()
	_, err := gitOut(context.Background(), execWT, "init")
	must(t, err)
	must(t, localNodes().Save(boxd.LocalNode{
		Path: "demo-001.exec", Role: auth.RoleExecutor, Parent: "demo-001", Repo: "demo",
		Worktree: execWT, RunnerKind: "t3", RunnerThread: "th-agy", CreatedAt: time.Now().UTC(),
	}))
	t.Setenv("BMESH_NODE", "")
	t.Setenv("T3CODE_THREAD_ID", "th-agy")
	t.Chdir(execWT)
	srv.Sends = nil
	_, errs, code = runCLI(t, nil, "node", "context", "compact")
	if code != exitRefused || !strings.Contains(errs, "a node under another") || len(srv.Sends) != 0 {
		t.Fatalf("worktree child node compact: code=%d err=%q sends=%+v", code, errs, srv.Sends)
	}

	// Invoked subagent is refused and never queues into its parent's T3 thread.
	t.Chdir(t.TempDir())
	subID := "sub-compact-1"
	writeAgyTranscript(t, appData, subID, agySub, agyTurn(360000))
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", subID)
	t.Setenv("T3CODE_THREAD_ID", "th-agy")
	srv.Sends = nil
	_, errs, code = runCLI(t, nil, "node", "context", "compact")
	if code != exitRefused || !strings.Contains(errs, "not on the session's own thread") || len(srv.Sends) != 0 {
		t.Fatalf("subagent compact: code=%d err=%q sends=%+v", code, errs, srv.Sends)
	}

	// Saved t3-token.json MCP fallback (when ACP env vars are absent).
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "agy-c1")
	t.Setenv("T3_ACP_MCP_ENDPOINT", "")
	t.Setenv("T3_ACP_MCP_AUTHORIZATION", "")
	cfgPath := os.Getenv("BMESH_CONFIG")
	cfgBytes, err := os.ReadFile(cfgPath)
	must(t, err)
	updatedCfg := strings.Replace(string(cfgBytes), "[runner]\n", fmt.Sprintf("[runner]\n  t3_server = %q\n", srv.URL), 1)
	if updatedCfg == string(cfgBytes) {
		updatedCfg += fmt.Sprintf("\n[runner]\n  t3_server = %q\n", srv.URL)
	}
	must(t, os.WriteFile(cfgPath, []byte(updatedCfg), 0o600))
	must(t, t3mcp.WriteToken(filepath.Join(filepath.Dir(cfgPath), "t3-token.json"), t3mcp.Token{
		Server: srv.URL, Token: "fake-tok", Access: "full-access", ExpiresAt: time.Now().Add(time.Hour),
	}))
	srv.Sends = nil
	out, errs, code = runCLI(t, nil, "node", "context", "compact", "--state-file", "cache/tok.md")
	if code != 0 || errs != "" || !strings.Contains(out, "Queued the compaction and the resume message into T3 thread th-agy") || len(srv.Sends) != 1 {
		t.Fatalf("t3-token compact: code=%d out=%q err=%q sends=%+v", code, out, errs, srv.Sends)
	}

	// BMESH_T3_COMMAND CLI fallback (when neither ACP env nor t3-token.json is usable).
	must(t, os.Remove(filepath.Join(filepath.Dir(cfgPath), "t3-token.json")))
	cliLog := filepath.Join(t.TempDir(), "t3.log")
	fakeT3 := filepath.Join(t.TempDir(), "fake-t3.sh")
	must(t, os.WriteFile(fakeT3, []byte(fmt.Sprintf("#!/bin/sh\necho \"ARGS:$*\" >> %q\ncat >> %q\necho \"---\" >> %q\n", cliLog, cliLog, cliLog)), 0o755))
	t.Setenv("BMESH_T3_COMMAND", "sh "+fakeT3)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "codex-cli")
	t.Setenv("T3CODE_THREAD_ID", "th-codex")
	out, errs, code = runCLI(t, nil, "node", "context", "compact", "--state-file", "cache/cli.md")
	if code != 0 || errs != "" || !strings.Contains(out, "Queued the compaction and the resume message into T3 thread th-codex") {
		t.Fatalf("t3 cli compact: code=%d out=%q err=%q", code, out, errs)
	}
	logged, err := os.ReadFile(cliLog)
	must(t, err)
	if !strings.Contains(string(logged), "ARGS:thread send th-codex -") || !strings.Contains(string(logged), "/compact") || !strings.Contains(string(logged), "Read cache/cli.md") {
		t.Fatalf("t3 cli log = %q", string(logged))
	}
}
