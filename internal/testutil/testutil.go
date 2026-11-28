// Package testutil is the git and waiting helpers tests share.
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// Git runs git in dir with a fixed identity, no signing, no hooks and neither
// global nor system config; it fails t on error and returns the combined
// output trimmed of surrounding whitespace.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "-c", "init.defaultBranch=main"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// CommitFiles writes files (slash-separated path relative to repo -> content),
// commits them and returns the new commit's full sha.
func CommitFiles(t testing.TB, repo string, files map[string]string) string {
	t.Helper()
	names := make([]string, 0, len(files))
	for name, content := range files {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	Git(t, repo, append([]string{"add", "--"}, names...)...)
	Git(t, repo, "commit", "-q", "--allow-empty", "-m", "commit")
	return Git(t, repo, "rev-parse", "HEAD")
}

// Until polls cond every 20ms until it holds, failing t after a minute.
func Until(t testing.TB, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
