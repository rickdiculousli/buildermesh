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
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func writeAgyTranscript(t *testing.T, appData, id string, lines ...string) {
	t.Helper()
	p := filepath.Join(appData, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func agyTurn(tokens int) string {
	in := min(tokens, 2000)
	cr := tokens - in
	return fmt.Sprintf(`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-29T05:30:00Z","model":"gemini-4-neon-high","input_tokens":%d,"cache_read_tokens":%d,"output_tokens":400,"tool_calls":[{"name":"run_command","args":{}}]}`, in, cr)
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

	// Regular command past compact_from prints one Antigravity compact line on stderr, never stdout.
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(304000))
	out, errs, code = runCLI(t, nil, "status", "--json")
	if code != 0 || !json.Valid([]byte(out)) {
		t.Fatalf("status --json: code=%d out=%q err=%q", code, out, errs)
	}
	if !strings.Contains(errs, "bmesh: this session's context is 304k.") || !strings.Contains(errs, "compacts and continues in one turn") {
		t.Fatalf("stderr at 304k = %q; want antigravity compact advice", errs)
	}

	// Same level is not repeated.
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(306000))
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || errs != "" {
		t.Fatalf("repeat at 306k: code=%d err=%q; want no stderr", code, errs)
	}

	// Drop below last heard level reports compaction once.
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(38000))
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || !strings.Contains(errs, "bmesh: this session compacted (306k -> 38k);") {
		t.Fatalf("compaction drop: code=%d err=%q", code, errs)
	}
	_, errs, code = runCLI(t, nil, "status")
	if code != 0 || errs != "" {
		t.Fatalf("after compaction drop: code=%d err=%q; want no repeat", code, errs)
	}

	// Invoked subagent stays silent on regular commands and reports off-main on `node context`.
	subID := "sub-595855f9"
	writeAgyTranscript(t, appData, subID, agySub, agyTurn(350000))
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
	writeAgyTranscript(t, appData, id, agyUser, agyTurn(350000))
	t.Setenv("BMESH_NODE", "demo-001.api")
	out, errs, code = runCLI(t, nil, "node", "context")
	if code != 0 || errs != "" || !strings.Contains(out, "context: none for demo-001.api, a node under another") {
		t.Fatalf("child node context: code=%d out=%q err=%q", code, out, errs)
	}
}

func TestStartedMarksLeadAndRecordsSessionForAntigravity(t *testing.T) {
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

	// Both top-level nodes recorded their Antigravity session id on LocalNode.
	for path, wantID := range map[string]string{"demo-001": leadID, "demo-fix-1": fixerID} {
		ln, ok, err := localNodes().Load(path)
		if err != nil || !ok || ln.Session != wantID {
			t.Fatalf("LocalNode(%s) = %+v, %v, %v; want session %s", path, ln, ok, err, wantID)
		}
	}

	// Past compact_from: lead hears hand-off advice, fixer hears Antigravity compact advice.
	writeAgyTranscript(t, appData, leadID, agyUser, agyTurn(304000))
	t.Setenv("BMESH_NODE", "demo-001")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", leadID)
	_, errs, code := runCLI(t, nil, "node", "inbox")
	if code != 0 || !strings.Contains(errs, "A lead never compacts: hand your next run of settled work to an executor, and retire at done.") {
		t.Fatalf("lead inbox at 304k: code=%d err=%q", code, errs)
	}

	writeAgyTranscript(t, appData, fixerID, agyUser, agyTurn(304000))
	t.Setenv("BMESH_NODE", "demo-fix-1")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", fixerID)
	_, errs, code = runCLI(t, nil, "node", "inbox")
	if code != 0 || !strings.Contains(errs, "Compact at your next milestone") || !strings.Contains(errs, "compacts and continues in one turn") {
		t.Fatalf("fixer inbox at 304k: code=%d err=%q", code, errs)
	}

	// Past compact_soon: `node context` gives lead advice to lead, safe-point compact advice to fixer.
	writeAgyTranscript(t, appData, leadID, agyUser, agyTurn(412000))
	t.Setenv("BMESH_NODE", "demo-001")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", leadID)
	out := e.ok("node", "context")
	if !strings.Contains(out, "A lead never compacts:") {
		t.Fatalf("lead context at 412k = %q", out)
	}

	writeAgyTranscript(t, appData, fixerID, agyUser, agyTurn(412000))
	t.Setenv("BMESH_NODE", "demo-fix-1")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", fixerID)
	out = e.ok("node", "context")
	if !strings.Contains(out, "Compact at the next safe point.") || !strings.Contains(out, "compacts and continues in one turn") {
		t.Fatalf("fixer context at 412k = %q", out)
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
	if err != nil || !ok || ln.Session != nestedID {
		t.Fatalf("nested LocalNode(demo-002) = %+v, %v, %v; want session %s", ln, ok, err, nestedID)
	}
	writeAgyTranscript(t, appData, nestedID, agyUser, agyTurn(310000))
	out = e.ok("node", "context")
	if !strings.Contains(out, "A lead never compacts:") {
		t.Fatalf("nested lead context at 310k = %q; want lead advice", out)
	}
}
