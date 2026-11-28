package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/config"
)

// Claude runs a lead as headless `claude -p` turns in a git worktree it makes
// under Worktrees/<repo>/<thread>, with no T3. The session id is
// the thread id, so each later turn resumes it. Claude is the claude command
// split on spaces ("" = claude; $BMESH_CLAUDE_COMMAND overrides it for
// tests). Dir holds one state dir per thread ("" = <user cache>/bmesh/claude):
// the worktree path, the running turn's number and its pid with the
// process's start time, each turn's turn-<n>.in, .json and .err, and
// queue/ for sends that arrived mid-turn.
type Claude struct {
	Claude, Worktrees, Dir string
}

// threadID is the shape a Claude thread id must have: it names a dir, a
// worktree and a branch, so it holds no separator and never starts with
// a dot or a dash.
var threadID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// dir is the thread's state dir; a thread id threadID refuses is
// ErrNoThread, so no id reaches outside Dir.
func (r Claude) dir(thread string) (string, error) {
	if !threadID.MatchString(thread) {
		return "", fmt.Errorf("claude runner: invalid thread id %q: %w", thread, ErrNoThread)
	}
	d := r.Dir
	if d == "" {
		c, err := config.CacheDir()
		if err != nil {
			return "", err
		}
		d = filepath.Join(c, "bmesh", "claude")
	}
	return filepath.Join(d, thread), nil
}

// known returns the thread's state dir, or ErrNoThread when it has none.
func (r Claude) known(thread string) (string, error) {
	d, err := r.dir(thread)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(d); err != nil {
		if os.IsNotExist(err) {
			return "", ErrNoThread
		}
		return "", err
	}
	return d, nil
}

// Start makes the worktree on a new branch named for the thread (from
// s.Branch, else main; or runs in s.Worktree when that is set), copies the
// brief in as the first turn and starts it without waiting for it. Every
// turn gets the caller's environment with s.Env over it, kept in the
// thread's env file (0600: it holds the node's token).
func (r Claude) Start(ctx context.Context, s StartSpec) (Started, error) {
	// The id first: it names the worktree and branch too.
	d, err := r.dir(s.ThreadID)
	if err != nil {
		return Started{}, err
	}
	for _, kv := range s.Env {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" || strings.ContainsAny(kv, "\n\r") {
			return Started{}, fmt.Errorf("claude runner: env %q is not one KEY=value line", kv)
		}
	}
	wt, branch, err := worktreeFor(ctx, r.Worktrees, s, "main")
	if err != nil {
		return Started{}, err
	}
	brief, err := os.ReadFile(s.BriefPath)
	if err != nil {
		return Started{}, err
	}
	if err := os.MkdirAll(filepath.Join(d, "queue"), 0o755); err != nil {
		return Started{}, err
	}
	if err := os.WriteFile(filepath.Join(d, "worktree"), []byte(wt), 0o644); err != nil {
		return Started{}, err
	}
	if err := os.WriteFile(filepath.Join(d, "model"), []byte(s.Model), 0o644); err != nil {
		return Started{}, err
	}
	if err := os.WriteFile(filepath.Join(d, "effort"), []byte(s.Effort), 0o644); err != nil {
		return Started{}, err
	}
	if err := os.WriteFile(filepath.Join(d, "env"), []byte(strings.Join(s.Env, "\n")), 0o600); err != nil {
		return Started{}, err
	}
	// Under the lock, like every other turn start: a Status or Send that
	// lands between the turn and pid writes must not read turn 1 as dead.
	if err := locked(d, func() error {
		return r.turn(d, wt, 1, string(brief), withModel([]string{"--session-id", s.ThreadID}, s.Model, s.Effort))
	}); err != nil {
		return Started{}, err
	}
	return Started{Thread: s.ThreadID, Branch: branch, Worktree: wt}, nil
}

// turn starts turn n in wt, detached, with text on stdin, and records its pid
// and number. args name the session (--session-id or --resume).
func (r Claude) turn(d, wt string, n int, text string, args []string) error {
	name := filepath.Join(d, "turn-"+strconv.Itoa(n))
	if err := os.WriteFile(name+".in", []byte(text), 0o644); err != nil {
		return err
	}
	in, err := os.Open(name + ".in")
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(name + ".json")
	if err != nil {
		return err
	}
	defer out.Close()
	errf, err := os.Create(name + ".err")
	if err != nil {
		return err
	}
	defer errf.Close()
	bin := r.Claude
	if bin == "" {
		bin = "claude"
	}
	c := command("BMESH_CLAUDE_COMMAND", strings.Fields(bin)...)
	argv := append(append(append([]string{}, c[1:]...), "-p", "--output-format", "json"), args...)
	argv = append(argv, "--dangerously-skip-permissions")
	env, err := threadEnv(d)
	if err != nil {
		return err
	}
	cmd := exec.Command(c[0], argv...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Env = wt, in, out, errf, env
	cmd.SysProcAttr = detached()
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap the child when it exits, so a long-lived caller (the daemon)
	// never keeps a zombie whose pid would read as alive.
	go cmd.Wait()
	// The turn number first: a running() check between the two writes
	// must not pair the new pid with the old turn's finished output. The
	// start time beside the pid tells a recycled pid from the turn's.
	if err := os.WriteFile(filepath.Join(d, "turn"), []byte(strconv.Itoa(n)), 0o644); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	start, _ := startTime(pid)
	return os.WriteFile(filepath.Join(d, "pid"), []byte(fmt.Sprintf("%d %d", pid, start)), 0o644)
}

// threadEnv is this process's environment with the thread's env file
// over it (a key it sets replaces the inherited one); a thread started
// before the file existed gets the environment as it is.
func threadEnv(d string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(d, "env"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var set []string
	for _, kv := range strings.Split(string(b), "\n") {
		if kv != "" {
			set = append(set, kv)
		}
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(set, func(s string) bool { return strings.HasPrefix(s, k+"=") })
	})
	return append(env, set...), nil
}

// locked runs f holding the thread's lock (an OS file lock on <d>/lock,
// never removed), so a Send and a Status (or two Sends) never both see
// "not running" and start turn n+1 twice, however long f takes.
func locked(d string, f func() error) error {
	unlock, err := lockFile(filepath.Join(d, "lock"))
	if err != nil {
		return fmt.Errorf("claude runner: lock %s: %w", d, err)
	}
	defer unlock()
	return f()
}

// queued is the queue's files, oldest first.
func queued(d string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(d, "queue"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// enqueue puts text at the back of the queue, held by the caller's lock:
// <unixnano>-<random>.txt, its time past the newest queued one's so a
// coarse clock keeps the order, and the random part so no two sends share
// a name.
func enqueue(d, text string) error {
	q := filepath.Join(d, "queue")
	if err := os.MkdirAll(q, 0o755); err != nil {
		return err
	}
	names, err := queued(d)
	if err != nil {
		return err
	}
	ts := time.Now().UnixNano()
	if len(names) > 0 {
		last := names[len(names)-1]
		if i := strings.IndexAny(last, "-."); i > 0 {
			if prev, err := strconv.ParseInt(last[:i], 10, 64); err == nil && prev >= ts {
				ts = prev + 1
			}
		}
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	name := strconv.FormatInt(ts, 10) + "-" + hex.EncodeToString(b[:]) + ".txt"
	f, err := os.OpenFile(filepath.Join(q, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// drain starts the oldest queued send as turn n+1, turn n having ended;
// it reports whether one was started.
func (r Claude) drain(d, thread string, n int) (bool, error) {
	names, err := queued(d)
	if err != nil || len(names) == 0 {
		return false, err
	}
	path := filepath.Join(d, "queue", names[0])
	text, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if err := r.resume(d, thread, n+1, string(text)); err != nil {
		return false, err
	}
	return true, os.Remove(path)
}

// readInt reads a file holding one integer, 0 when it is missing or garbled.
func readInt(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// turnPid is the running turn's pid, 0 when its process is gone or the pid
// now names another process (one started at another time).
func turnPid(d string) int {
	b, err := os.ReadFile(filepath.Join(d, "pid"))
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(f[0])
	if err != nil || pid <= 0 || !alive(pid) {
		return 0
	}
	if len(f) > 1 {
		if want, err := strconv.ParseInt(f[1], 10, 64); err == nil && want != 0 {
			if got, ok := startTime(pid); ok && got != want {
				return 0
			}
		}
	}
	return pid
}

// running reports whether turn n is mid-turn: its process is alive and its
// output is not yet a result. Both, so a reaped or recycled pid never reads
// as running forever.
func running(d string, n int) bool {
	if turnPid(d) == 0 {
		return false
	}
	_, ok := turnResult(d, n)
	return !ok
}

// turnResult is the result text of turn n, false until its output parses.
func turnResult(d string, n int) (string, bool) {
	b, err := os.ReadFile(filepath.Join(d, "turn-"+strconv.Itoa(n)+".json"))
	if err != nil {
		return "", false
	}
	return claudeResult(b)
}

// claudeResult finds the last result object in claude's JSON output: a
// single object, an array of messages, or a stream of either.
func claudeResult(b []byte) (string, bool) {
	var last string
	found := false
	take := func(raw json.RawMessage) {
		var r struct {
			Type    string `json:"type"`
			Result  string `json:"result"`
			IsError bool   `json:"is_error"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal(raw, &r) == nil && r.Type == "result" {
			last, found = r.Result, true
			if r.IsError {
				// claude's own failure (a gone session, max turns): the
				// turn is over, and the reply says what went wrong.
				last = strings.TrimSpace("[error " + r.Subtype + "] " + r.Result)
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if !errors.Is(err, io.EOF) {
				return "", false
			}
			return last, found
		}
		if raw = bytes.TrimSpace(raw); len(raw) > 0 && raw[0] == '[' {
			var arr []json.RawMessage
			if json.Unmarshal(raw, &arr) != nil {
				return "", false
			}
			for _, e := range arr {
				take(e)
			}
			continue
		}
		take(raw)
	}
}

// Status reads the thread's turn state and the newest reply. When no turn is
// running and sends are queued, it starts the oldest as the next turn: the
// daemon polls Status, so this is how queued sends drain.
func (r Claude) Status(ctx context.Context, thread string) (Status, error) {
	d, err := r.known(thread)
	if err != nil {
		return Status{}, err
	}
	st := Status{Known: true}
	// Under the lock, so a turn being started (turn written, pid not yet)
	// is never read as a dead one.
	err = locked(d, func() error {
		n := readInt(filepath.Join(d, "turn"))
		reply, done := turnResult(d, n)
		st.Running = !done && turnPid(d) != 0
		if done {
			st.LastReply = reply
		} else if !st.Running && n > 0 {
			// The turn ended without a result (a failed --resume, an auth
			// error): say so with its stderr rather than show an older reply.
			errb, _ := os.ReadFile(filepath.Join(d, "turn-"+strconv.Itoa(n)+".err"))
			st.LastReply = fmt.Sprintf("[turn %d failed] %s", n, strings.TrimSpace(string(errb)))
		}
		if st.Running {
			return nil
		}
		started, err := r.drain(d, thread, n)
		st.Running = started
		return err
	})
	return st, err
}

// resume starts turn n of the thread's session with text.
func (r Claude) resume(d, thread string, n int, text string) error {
	wt, err := os.ReadFile(filepath.Join(d, "worktree"))
	if err != nil {
		return err
	}
	// --resume does not restore the session's model or effort, so every
	// turn names them.
	model, _ := os.ReadFile(filepath.Join(d, "model"))
	effort, _ := os.ReadFile(filepath.Join(d, "effort"))
	return r.turn(d, strings.TrimSpace(string(wt)), n, text,
		withModel([]string{"--resume", thread}, strings.TrimSpace(string(model)), strings.TrimSpace(string(effort))))
}

// withModel appends --model and --effort when they are set.
func withModel(args []string, model, effort string) []string {
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	return args
}

// Send starts the next turn with text, or queues it under queue/ when a turn
// is running or sends are already queued (so sends keep their order); Status
// starts queued sends once the turn ends.
func (r Claude) Send(ctx context.Context, thread, text string) error {
	d, err := r.known(thread)
	if err != nil {
		return err
	}
	return locked(d, func() error {
		names, err := queued(d)
		if err != nil {
			return err
		}
		n := readInt(filepath.Join(d, "turn"))
		if running(d, n) || len(names) > 0 {
			return enqueue(d, text)
		}
		return r.resume(d, thread, n+1, text)
	})
}

// Interrupt drops the queued sends, so no later Status starts them, and
// kills the running turn; nothing running is not an error.
func (r Claude) Interrupt(ctx context.Context, thread string) error {
	d, err := r.known(thread)
	if err != nil {
		return err
	}
	return locked(d, func() error {
		names, err := queued(d)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := os.Remove(filepath.Join(d, "queue", name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		pid := turnPid(d)
		if _, done := turnResult(d, readInt(filepath.Join(d, "turn"))); pid == 0 || done {
			return nil
		}
		return kill(pid)
	})
}
