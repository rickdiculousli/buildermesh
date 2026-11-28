package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

// A thread id that would name a dir outside Dir is no such thread, even
// when that dir exists.
func TestClaudeRefusesUnsafeThreadIDs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	for _, d := range []string{filepath.Join(root, "etc"), filepath.Join(state, "a", "b")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := Claude{Dir: state, Worktrees: filepath.Join(root, "wt")}
	ctx := context.Background()
	for _, id := range []string{"../etc", "a/b", "..", ".", `foo\bar`, "", "-x", "/etc", ".hidden", "a b"} {
		if _, err := r.Status(ctx, id); !errors.Is(err, ErrNoThread) {
			t.Errorf("Status(%q): %v", id, err)
		}
		if err := r.Send(ctx, id, "hi"); !errors.Is(err, ErrNoThread) {
			t.Errorf("Send(%q): %v", id, err)
		}
		if err := r.Interrupt(ctx, id); !errors.Is(err, ErrNoThread) {
			t.Errorf("Interrupt(%q): %v", id, err)
		}
		if _, err := r.Start(ctx, StartSpec{RepoPath: filepath.Join(root, "repo"), ThreadID: id}); !errors.Is(err, ErrNoThread) {
			t.Errorf("Start(%q): %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "wt")); !os.IsNotExist(err) {
		t.Fatalf("a refused start made worktrees: %v", err)
	}
	for _, id := range []string{"th-1", "mcp.x_y", "0b6f7c1e-4d2a-4f00-8000-000000000001"} {
		if d, err := r.dir(id); err != nil || d != filepath.Join(state, id) {
			t.Errorf("dir(%q) = %q, %v", id, d, err)
		}
	}
}

// The lock holds however long its holder takes and however old the lock
// file looks: no waiter takes it over.
func TestClaudeLockIsNeverTakenOver(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	var inside atomic.Int32
	held := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- locked(d, func() error {
			inside.Store(1)
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(d, "lock"), old, old); err != nil {
				return err
			}
			close(held)
			time.Sleep(300 * time.Millisecond)
			inside.Store(0)
			return nil
		})
	}()
	<-held
	if err := locked(d, func() error {
		if inside.Load() != 0 {
			return errors.New("entered while the holder was inside")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Many lockers, one inside at a time.
	var in, max atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := locked(d, func() error {
				n := in.Add(1)
				for m := max.Load(); n > m && !max.CompareAndSwap(m, n); m = max.Load() {
				}
				time.Sleep(5 * time.Millisecond)
				in.Add(-1)
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if max.Load() != 1 {
		t.Fatalf("%d lockers inside at once", max.Load())
	}
}

// Queued sends never share a name and keep their order, even when the
// clock reads behind the newest queued send.
func TestClaudeEnqueueKeepsOrder(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	q := filepath.Join(d, "queue")
	if err := os.MkdirAll(q, 0o755); err != nil {
		t.Fatal(err)
	}
	ahead := strconv.FormatInt(time.Now().Add(time.Hour).UnixNano(), 10) + ".txt"
	if err := os.WriteFile(filepath.Join(q, ahead), []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := []string{"first"}
	for i := 0; i < 50; i++ {
		text := fmt.Sprintf("m%02d", i)
		if err := enqueue(d, text); err != nil {
			t.Fatal(err)
		}
		want = append(want, text)
	}
	names, err := queued(d)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(q, n))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(b))
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("queue order %v", got)
	}
}

// A pid that now names a process started at another time is not the turn.
func TestClaudeRecycledPidIsNotRunning(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	start, ok := startTime(pid)
	if !ok {
		t.Skip("no process start time on this platform")
	}
	d := t.TempDir()
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(d, "pid"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(fmt.Sprintf("%d %d", pid, start))
	if !running(d, 1) {
		t.Fatal("the turn's own process reads as not running")
	}
	write(fmt.Sprintf("%d %d", pid, start+1))
	if running(d, 1) || turnPid(d) != 0 {
		t.Fatal("a recycled pid reads as the turn")
	}
	write(strconv.Itoa(pid)) // no start time recorded: the live pid is trusted
	if !running(d, 1) {
		t.Fatal("a bare pid reads as not running")
	}
	if err := os.WriteFile(filepath.Join(d, "turn-1.json"), []byte(`{"type":"result","result":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if running(d, 1) {
		t.Fatal("a turn with a result reads as running")
	}
}

// Sends and Statuses racing on one thread start one turn at a time, lose
// no send, and run each once.
func TestClaudeConcurrentSendsAndStatuses(t *testing.T) {
	log := useFake(t, "BMESH_CLAUDE_COMMAND", "fake-claude.sh", "FAKE_LOG")
	t.Setenv("FAKE_SLEEP", "1")
	r, repo, brief := claudeRepo(t)
	if _, err := r.Start(context.Background(), StartSpec{RepoPath: repo, BriefPath: brief, ThreadID: "th-1"}); err != nil {
		t.Fatal(err)
	}
	testutil.Until(t, "the fake to start", func() bool { return readLog(t, log) != "" })
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := r.Send(context.Background(), "th-1", fmt.Sprintf("<m%d>", i)); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := r.Status(context.Background(), "th-1"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if q, _ := os.ReadDir(filepath.Join(r.Dir, "th-1", "queue")); len(q) != n {
		t.Fatalf("queued %d of %d sends", len(q), n)
	}
	t.Setenv("FAKE_SLEEP", "")
	testutil.Until(t, "every queued send to run", func() bool {
		if _, err := r.Status(context.Background(), "th-1"); err != nil {
			t.Fatal(err)
		}
		return len(lines(t, log)) == n+1
	})
	testutil.Until(t, "the last turn to end", idle(t, r, "th-1"))
	in := readLog(t, log+".stdin")
	for i := 0; i < n; i++ {
		if c := strings.Count(in, fmt.Sprintf("<m%d>", i)); c != 1 {
			t.Fatalf("send %d ran %d times: %q", i, c, in)
		}
	}
}
