package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/kind"
)

// baseTools are always allowed to a model instance.
var baseTools = []string{"Read", "Grep", "Glob"}

// SessionFlags are the claude flags that give a model instance only what its
// kind's allow names: --tools lists the built-in tools of baseTools and allow
// (each entry cut at "(", MCP tools left out), --strict-mcp-config loads no
// MCP servers unless allow names an mcp__ tool, and --disable-slash-commands
// loads no skills unless allow names Skill. --allowedTools grants permission
// to the same entries.
func SessionFlags(allow []string) []string {
	var builtin []string
	seen := map[string]bool{}
	mcp, skill := false, false
	for _, e := range append(append([]string{}, baseTools...), allow...) {
		name, _, _ := strings.Cut(e, "(")
		name = strings.TrimSpace(name)
		switch {
		case strings.HasPrefix(name, "mcp__"):
			mcp = true
			continue
		case name == "Skill":
			skill = true
		}
		if name != "" && !seen[name] {
			seen[name] = true
			builtin = append(builtin, name)
		}
	}
	flags := []string{"--tools", strings.Join(builtin, ",")}
	if !mcp {
		flags = append(flags, "--strict-mcp-config")
	}
	if !skill {
		flags = append(flags, "--disable-slash-commands")
	}
	return append(flags, "--allowedTools", strings.Join(append(append([]string{}, baseTools...), allow...), ","))
}

// IsGemini reports whether model runs through Antigravity rather than Claude.
func IsGemini(model string) bool { return strings.HasPrefix(model, "gemini-") }

// agySearchCommands give headless agy read-only search parity with Claude's
// built-in Grep/Glob tools when a host lacks the terminal sandbox and agy
// falls back from proceed-in-sandbox to request-review.
var agySearchCommands = []string{
	"command(git grep)",
	"command(rg)",
	"command(grep)",
	"command(ls)",
	"command(echo)",
}

// AgySessionFlags are the agy flags that confine a model instance to what its
// kind's allow names: --disable-slash-commands unless allow names Skill, and
// --settings with agentMode "" (disabling Auto) and explicit allow/deny arrays
// (never omitted, so saved settings.json rules cannot leak in). When allow
// permits commands, the terminal sandbox is enabled with proceed-in-sandbox
// plus read-only search fallbacks for hosts without a sandbox; otherwise
// command(*) is denied under request-review.
func AgySessionFlags(allow []string) []string {
	return agySessionFlags(allow, "")
}

func agySessionFlags(allow []string, workDir string) []string {
	permAllow := []string{}
	seen := map[string]bool{}
	addAllow := func(rule string) {
		if rule != "" && !seen[rule] {
			seen[rule] = true
			permAllow = append(permAllow, rule)
		}
	}
	allowCmd, allowWrite, allowMCP, allowReadURL, allowExecURL, allowSkill := false, false, false, false, false, false
	for _, raw := range allow {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		name, rest, hasParen := strings.Cut(e, "(")
		name = strings.TrimSpace(name)
		arg := ""
		if hasParen {
			arg = strings.TrimSpace(strings.TrimSuffix(rest, ")"))
		}
		switch {
		case name == "Bash":
			allowCmd = true
			cmd := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(arg, ":*"), "*"))
			if !hasParen || cmd == "" {
				addAllow("command(*)")
			} else {
				addAllow("command(" + cmd + ")")
			}
		case name == "command" && hasParen:
			allowCmd = true
			addAllow(e)
		case strings.HasPrefix(name, "mcp__"):
			srv, tool, _ := strings.Cut(strings.TrimPrefix(name, "mcp__"), "__")
			if srv == "" {
				continue
			}
			allowMCP = true
			if tool != "" {
				addAllow("mcp(" + srv + "/" + tool + ")")
			} else {
				addAllow("mcp(" + srv + "/*)")
			}
		case name == "mcp" && hasParen:
			allowMCP = true
			addAllow(e)
		case name == "Write" || name == "Edit" || name == "write_file":
			allowWrite = true
			if name == "write_file" && hasParen {
				addAllow(e)
			} else {
				addAllow("write_file(*)")
			}
		case name == "WebFetch" || name == "WebSearch" || name == "read_url":
			allowReadURL = true
			if name == "read_url" && hasParen {
				addAllow(e)
			} else {
				addAllow("read_url(*)")
			}
		case name == "execute_url":
			allowExecURL = true
			if hasParen {
				addAllow(e)
			} else {
				addAllow("execute_url(*)")
			}
		case name == "read_file" && hasParen:
			addAllow(e)
		case name == "Skill":
			allowSkill = true
		}
	}
	if allowCmd {
		if !seen["command(*)"] {
			for _, cmd := range agySearchCommands {
				addAllow(cmd)
			}
		}
		// Linked worktrees (routine checkouts) point .git at the repo's
		// common dir outside the workspace; mount it read-only in the sandbox.
		if common := worktreeCommonDir(workDir); common != "" {
			addAllow("read_file(" + common + ")")
		}
	}
	permDeny := []string{}
	if !allowCmd {
		permDeny = append(permDeny, "command(*)")
	}
	if !allowWrite {
		permDeny = append(permDeny, "write_file(*)")
	}
	if !allowMCP {
		permDeny = append(permDeny, "mcp(*)")
	}
	if !allowReadURL {
		permDeny = append(permDeny, "read_url(*)")
	}
	if !allowExecURL {
		permDeny = append(permDeny, "execute_url(*)")
	}
	toolPerm := "request-review"
	if allowCmd {
		toolPerm = "proceed-in-sandbox"
	}
	cfg := struct {
		AgentMode             string `json:"agentMode"`
		ToolPermission        string `json:"toolPermission"`
		EnableTerminalSandbox bool   `json:"enableTerminalSandbox"`
		Permissions           struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}{AgentMode: "", ToolPermission: toolPerm, EnableTerminalSandbox: allowCmd}
	cfg.Permissions.Allow = permAllow
	cfg.Permissions.Deny = permDeny
	b, _ := json.Marshal(cfg)
	var flags []string
	if !allowSkill {
		flags = append(flags, "--disable-slash-commands")
	}
	return append(flags, "--settings", string(b))
}

// worktreeCommonDir returns the git common dir of dir when dir is a linked
// worktree whose common dir sits outside dir itself.
func worktreeCommonDir(dir string) string {
	if dir == "" {
		return ""
	}
	common, ok := checkout.CommonDir(dir)
	if !ok || strings.Contains(common, ")") {
		return ""
	}
	evalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		evalDir = dir
	}
	if rel, err := filepath.Rel(evalDir, common); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(common)
}

// Model runs jobs through `agy` (for Gemini models) or `claude -p` (for
// Claude and other models), one session across jobs: the first job sends the
// kind's prompt, later jobs resume the session with only the job text.
type Model struct {
	k     kind.Kind
	model string
	bin   []string

	mu          sync.Mutex
	session     string
	uses        int
	lastContext int
}

// NewModel returns a model instance for k running model; bin is the agy or
// claude command, split on spaces.
func NewModel(k kind.Kind, model, bin string) *Model {
	session := uuid4()
	if IsGemini(model) {
		session = ""
	}
	return &Model{k: k, model: model, bin: strings.Fields(bin), session: session}
}

// Uses is the number of jobs run on the current session.
func (m *Model) Uses() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uses
}

// SessionID is the current session's id.
func (m *Model) SessionID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session
}

// LastContext is the context tokens of the last parsed reply.
func (m *Model) LastContext() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastContext
}

// Run sends j to the session. Runs on one Model must not overlap.
func (m *Model) Run(ctx context.Context, j Job) Reply {
	if IsGemini(m.model) {
		return m.runAgy(ctx, j)
	}
	return m.runClaude(ctx, j)
}

func (m *Model) runClaude(ctx context.Context, j Job) Reply {
	m.mu.Lock()
	session, first := m.session, m.uses == 0
	m.mu.Unlock()

	argv := append(append([]string{}, m.bin...), "-p", "--model", m.model, "--output-format", "json")
	text := JobText(j)
	if first {
		argv = append(argv, "--session-id", session)
		text = m.k.Prompt + "\n\n" + text
	} else {
		argv = append(argv, "--resume", session)
	}
	if j.Effort != "" {
		argv = append(argv, "--effort", j.Effort)
	}
	// No --max-turns: the kind's timeout bounds a run, and a review that
	// reads past a large diff needs more turns than any fixed cap allows.
	argv = append(argv, SessionFlags(m.k.Allow)...)

	var stdout, stderr bytes.Buffer
	note, err := run(ctx, m.k.Timeout, j, func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, argv[0], argv[1:]...) },
		strings.NewReader(text), &stdout, &stderr)
	raw := stdout.String() + stderr.String()
	res, parsed := parseResult(stdout.Bytes())

	m.mu.Lock()
	if parsed {
		m.uses++
		m.lastContext = res.Usage.InputTokens + res.Usage.CacheReadInputTokens
	} else {
		// The session may not exist, only half, or be broken: the next job
		// starts a new one and sends the prompt again, whatever the kind's
		// recycle settings.
		m.session, m.uses, m.lastContext = uuid4(), 0, 0
	}
	m.mu.Unlock()

	// Every reply but the last has no verdict: claude never answered. Its
	// first line is why (Reply.Unjudged).
	switch {
	case note != "":
		return Reply{Output: note + raw}
	case err != nil:
		if ee := (*exec.ExitError)(nil); !errors.As(err, &ee) || raw == "" {
			return Reply{Output: "[" + err.Error() + "]\n" + raw} // claude did not start, or said nothing
		}
		if parsed && res.Result != "" {
			return Reply{Output: res.Result} // its error, say a failed sign-in
		}
		return Reply{Output: raw}
	case !parsed:
		return Reply{Output: "[bad claude output]\n" + raw}
	case res.IsError && res.Result == "":
		return Reply{Output: raw}
	case res.IsError:
		return Reply{Output: res.Result}
	}
	return m.judgeReply(res.Result, res.Usage.InputTokens+res.Usage.CacheReadInputTokens)
}

func (m *Model) runAgy(ctx context.Context, j Job) Reply {
	m.mu.Lock()
	session, first := m.session, m.uses == 0
	m.mu.Unlock()

	text := JobText(j)
	if first {
		text = m.k.Prompt + "\n\n" + text
	}
	argv := append(append([]string{}, m.bin...),
		"--model", m.model,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
	)
	if !first && session != "" {
		argv = append(argv, "--conversation", session)
	}
	if j.Effort != "" {
		eff := j.Effort
		if eff == "max" {
			eff = "xhigh"
		}
		if m.model == "gemini-4-carbon" && eff == "xhigh" {
			eff = "high"
		}
		argv = append(argv, "--effort", eff)
	}
	argv = append(argv, agySessionFlags(m.k.Allow, j.Dir)...)

	inLine, _ := json.Marshal(struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}{Event: "user", Message: struct {
		Content string `json:"content"`
	}{Content: text}})
	inLine = append(inLine, '\n')

	var stdout, stderr bytes.Buffer
	note, err := run(ctx, m.k.Timeout, j, func(ctx context.Context) *exec.Cmd { return exec.CommandContext(ctx, argv[0], argv[1:]...) },
		bytes.NewReader(inLine), &stdout, &stderr)
	raw := stdout.String() + stderr.String()
	res, parsed := parseAgyResult(stdout.Bytes())
	ctxTokens := res.Usage.InputTokens + res.Usage.CacheReadTokens

	m.mu.Lock()
	if parsed && note == "" && err == nil && res.Status == "SUCCESS" && res.Error == "" && res.ConversationID != "" {
		m.uses++
		m.session = res.ConversationID
		m.lastContext = ctxTokens
	} else {
		m.session, m.uses, m.lastContext = "", 0, 0
	}
	m.mu.Unlock()

	switch {
	case note != "":
		return Reply{Output: note + raw}
	case err != nil:
		if ee := (*exec.ExitError)(nil); !errors.As(err, &ee) || raw == "" {
			return Reply{Output: "[" + err.Error() + "]\n" + raw}
		}
		if parsed && res.Error != "" {
			return Reply{Output: res.Error}
		}
		if parsed && res.Response != "" {
			return Reply{Output: res.Response}
		}
		return Reply{Output: raw}
	case !parsed:
		return Reply{Output: "[bad agy output]\n" + raw}
	case res.Status != "SUCCESS" || res.Error != "":
		if res.Error != "" {
			return Reply{Output: res.Error}
		}
		if res.Response != "" {
			return Reply{Output: res.Response}
		}
		return Reply{Output: raw}
	case strings.TrimSpace(res.Response) == "" && len(res.DeniedActions) > 0:
		var actions []string
		for _, a := range res.DeniedActions {
			if a.DisplayName != "" {
				actions = append(actions, a.Action+" ("+a.DisplayName+")")
			} else if a.Action != "" {
				actions = append(actions, a.Action)
			}
		}
		return Reply{Output: "[agy denied tool: " + strings.Join(actions, ", ") + "]\n" + raw}
	}
	return m.judgeReply(res.Response, ctxTokens)
}

func (m *Model) judgeReply(text string, ctxTokens int) Reply {
	// A reply without a verdict passes by its exit code, unless the prompt
	// asked for one (R18).
	ok := !strings.Contains(m.k.Prompt, "VERDICT:")
	if v, found := Verdict(text); found {
		ok = strings.EqualFold(v, "ok")
	}
	return Reply{OK: ok, Judged: true, Output: text, Context: ctxTokens}
}

// JobText is what a model sees of a job: a header line, the text and the args.
func JobText(j Job) string {
	s := "job: " + j.ID + " commit: " + j.Commit + " tree: " + j.Tree + "\n"
	if j.Text != "" {
		s += j.Text + "\n"
	}
	if len(j.Args) > 0 {
		s += "args: " + strings.Join(j.Args, " ") + "\n"
	}
	return s
}

type result struct {
	Type    string `json:"type"`
	IsError bool   `json:"is_error"`
	Result  string `json:"result"`
	Usage   struct {
		InputTokens          int `json:"input_tokens"`
		CacheReadInputTokens int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// parseResult finds the last result object in claude's JSON output: a single
// object, an array of messages, or a stream of either.
func parseResult(b []byte) (result, bool) {
	var last result
	found := false
	take := func(raw json.RawMessage) {
		var r result
		if json.Unmarshal(raw, &r) == nil && r.Type == "result" {
			last, found = r, true
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if !errors.Is(err, io.EOF) {
				return result{}, false
			}
			return last, found
		}
		if raw = bytes.TrimSpace(raw); len(raw) > 0 && raw[0] == '[' {
			var arr []json.RawMessage
			if json.Unmarshal(raw, &arr) != nil {
				return result{}, false
			}
			for _, e := range arr {
				take(e)
			}
			continue
		}
		take(raw)
	}
}

type agyResult struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
	Usage          struct {
		InputTokens     int `json:"input_tokens"`
		CacheReadTokens int `json:"cache_read_tokens"`
	} `json:"usage"`
	DeniedActions []struct {
		Action      string `json:"action"`
		DisplayName string `json:"display_name"`
	} `json:"denied_actions"`
}

// parseAgyResult reads agy --output-format stream-json (or json) output:
// either a stream of events ending in {"event":"result","result":{...}} or a
// single JSON envelope carrying a status field (with no trailing junk).
func parseAgyResult(b []byte) (agyResult, bool) {
	var last agyResult
	found := false
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if !errors.Is(err, io.EOF) {
				return agyResult{}, false
			}
			return last, found
		}
		var ev struct {
			Event  string     `json:"event"`
			Result *agyResult `json:"result"`
		}
		if json.Unmarshal(raw, &ev) == nil && ev.Event == "result" && ev.Result != nil && ev.Result.Status != "" {
			last, found = *ev.Result, true
			continue
		}
		var r agyResult
		if json.Unmarshal(raw, &r) == nil && r.Status != "" {
			last, found = r, true
		}
	}
}

// decoration is markdown a model may wrap a verdict line in.
const decoration = "*_#`> \t"

// Verdict returns the value of the last line starting with "VERDICT:",
// markdown decoration around the key and the value ignored:
// **VERDICT: fail**, **VERDICT:** fail and VERDICT: **ok** all read.
func Verdict(text string) (string, bool) {
	v, found := "", false
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimLeft(strings.TrimSpace(line), decoration), "VERDICT:"); ok {
			v, found = strings.Trim(rest, decoration), true
		}
	}
	return v, found
}
