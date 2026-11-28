package store

import (
	"path/filepath"
	"testing"
	"time"
)

// A worker that can't run a job hands it back: queued again, never offered
// to that worker (even once stale), taken and finished by another.
func TestUnclaimJob(t *testing.T) {
	both(t, func(t *testing.T, s *Store) {
		j, err := s.EnqueueJob(ctx, Job{Queue: "routine.xcode", Repo: "app", Requester: "l"})
		must(t, err)
		if _, ok, err := s.ClaimJob(ctx, "routine.xcode", "box:k16", time.Minute); err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		_, err = s.UnclaimJob(ctx, j.ID, "box:mac", "not mine")
		wantErr(t, err, ErrNotHolder)
		_, err = s.UnclaimJob(ctx, "nope", "box:k16", "")
		wantErr(t, err, ErrNotFound)
		back, err := s.UnclaimJob(ctx, j.ID, "box:k16", "kind xcode runs on darwin, not linux")
		must(t, err)
		if back.Status != JobQueued || back.ClaimedBy != "" || !back.HeartbeatAt.IsZero() || back.DeclinedJSON != `["box:k16"]` ||
			back.Output != "kind xcode runs on darwin, not linux" {
			t.Fatalf("handed back: %+v", back)
		}
		if _, ok, err := s.ClaimJob(ctx, "routine.xcode", "box:k16", time.Nanosecond); err != nil || ok {
			t.Fatalf("the declining worker reclaimed it: %v %v", ok, err)
		}
		got, ok, err := s.ClaimJob(ctx, "routine.xcode", "box:mac", time.Minute)
		must(t, err)
		if !ok || got.ID != j.ID || got.ClaimedBy != "box:mac" {
			t.Fatalf("other worker's claim: %+v %v", got, ok)
		}
		_, err = s.UnclaimJob(ctx, j.ID, "box:k16", "")
		wantErr(t, err, ErrNotHolder)
		must(t, s.CompleteJob(ctx, j.ID, "box:mac", JobOK, "built", ""))
		if done, _ := s.GetJob(ctx, j.ID); done.Status != JobOK || done.Output != "built" {
			t.Fatalf("finished: %+v", done)
		}
	})
}

// LastEventSeq is the log's high-water mark, kept when retention prunes it.
func TestLastEventSeq(t *testing.T) {
	both(t, func(t *testing.T, s *Store) {
		if n, err := s.LastEventSeq(ctx); err != nil || n != 0 {
			t.Fatalf("new log: %d %v", n, err)
		}
		for range 3 {
			_, _, err := s.AppendEvent(ctx, Event{From: "hub", Kind: "box.online"})
			must(t, err)
		}
		_, err := s.w.ExecContext(ctx, `DELETE FROM events`)
		must(t, err)
		if n, err := s.LastEventSeq(ctx); err != nil || n != 3 {
			t.Fatalf("after pruning: %d %v", n, err)
		}
	})
}

// Dir resolves a row's path on a box the one way every reader of it does:
// ~, ~/ and ~\ and a relative path under home, an absolute one as is.
func TestRepoDir(t *testing.T) {
	t.Parallel()
	home := filepath.Join(string(filepath.Separator)+"home", "rick")
	for path, want := range map[string]string{
		"":              "",
		"~":             home,
		"~/repos/app":   filepath.Join(home, "repos", "app"),
		`~\repos\app`:   filepath.Join(home, `repos\app`),
		"repos/app":     filepath.Join(home, "repos", "app"),
		"repos/../app/": filepath.Join(home, "app"),
	} {
		if got := (Repo{Path: path}).Dir(home); got != want {
			t.Errorf("Dir(%q) = %q, want %q", path, got, want)
		}
	}
	if abs, _ := filepath.Abs(filepath.Join("srv", "app")); (Repo{Path: abs}).Dir(home) != abs {
		t.Errorf("an absolute path moved")
	}
}
