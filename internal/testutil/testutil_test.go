package testutil

import "testing"

func TestGitAndCommitFiles(t *testing.T) {
	dir := t.TempDir()
	Git(t, dir, "init", "-q", "-b", "main")
	sha := CommitFiles(t, dir, map[string]string{"a/b.txt": "x\n"})
	if got := Git(t, dir, "rev-parse", "HEAD"); got != sha || len(sha) != 40 {
		t.Fatalf("HEAD %q, commit %q", got, sha)
	}
	if got := Git(t, dir, "show", "HEAD:a/b.txt"); got != "x" {
		t.Fatalf("file %q", got)
	}
}
