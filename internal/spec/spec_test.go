package spec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rickdiculousli/buildermesh/internal/meshtest"
)

func specText(status, merged string) string {
	return "---\nid: 12\nstatus: " + status + "\nmerged: " + merged + "\n---\nbody\n"
}

func commitSpec(t *testing.T, repo, status, merged string) {
	t.Helper()
	p := filepath.Join(repo, "docs", "proposals")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "012-thing.md"), []byte(specText(status, merged)), 0o644); err != nil {
		t.Fatal(err)
	}
	meshtest.Git(t, repo, "add", "-A")
	meshtest.Git(t, repo, "commit", "-m", "spec "+status)
}

func revParse(t *testing.T, repo, rev string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", rev).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func newRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	repo := filepath.Join(root, "repo")
	meshtest.Git(t, root, "init", "--bare", origin)
	meshtest.Git(t, root, "init", "-b", "main", repo)
	meshtest.Git(t, repo, "remote", "add", "origin", origin)
	return repo
}

const glob = "docs/proposals/{id}-*.md"

func TestFrontmatterParsesLikeProposalsPy(t *testing.T) {
	m, err := Frontmatter("---\n# comment\n\nid: 12\ntitle: a: b\nmerged:\n---\nbody")
	if err != nil {
		t.Fatal(err)
	}
	if m["id"] != "12" || m["title"] != "a: b" || m["merged"] != "" {
		t.Fatalf("got %v", m)
	}
	if _, ok := m["merged"]; !ok {
		t.Fatal("merged key missing")
	}
	for _, bad := range []string{"---\nid: 1\nbare\n---\n", "---\nid: 1\n", "no fence\n"} {
		if _, err := Frontmatter(bad); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("%q: err %v", bad, err)
		}
	}
	if _, err := Frontmatter("---\nid: 1\nbare\n---\n"); err == nil || !strings.Contains(err.Error(), "line 3: bare") {
		t.Fatalf("err %v", err)
	}
}

func TestFindOnMainWithoutRemote(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "r")
	meshtest.Git(t, filepath.Dir(repo), "init", "-b", "main", repo)
	commitSpec(t, repo, "done", "abc")
	p, text, err := FindOnMain(repo, glob, "012")
	if err != nil || p != "docs/proposals/012-thing.md" || !strings.Contains(text, "done") {
		t.Fatalf("%q %v", p, err)
	}
	if _, _, err := FindOnMain(repo, glob, "077"); !IsNotFound(err) {
		t.Fatalf("missing spec: %v", err)
	}
}

func TestFindOnMainLocalDoesNotFetch(t *testing.T) {
	repo := newRepo(t)
	commitSpec(t, repo, "building", "")
	meshtest.Git(t, repo, "push", "-q", "origin", "main")
	// Another clone moves origin's main on; repo's origin/main stays behind.
	other := filepath.Join(filepath.Dir(repo), "other")
	meshtest.Git(t, filepath.Dir(repo), "clone", "-q", "-b", "main", filepath.Join(filepath.Dir(repo), "origin.git"), other)
	commitSpec(t, other, "done", "abc")
	meshtest.Git(t, other, "push", "-q", "origin", "main")
	ctx := context.Background()
	if _, text, err := FindOnMainLocal(ctx, repo, glob, "012"); err != nil || !strings.Contains(text, "status: building") {
		t.Fatalf("before a fetch: %q %v", text, err)
	}
	if _, _, err := FindOnMainLocal(ctx, repo, glob, "099"); !IsNotFound(err) {
		t.Fatalf("missing spec: %v", err)
	}
	if err := FetchMain(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if _, text, err := FindOnMainLocal(ctx, repo, glob, "012"); err != nil || !strings.Contains(text, "status: done") {
		t.Fatalf("after a fetch: %q %v", text, err)
	}
	// Without an origin it reads main, and there is nothing to fetch.
	if _, text, err := FindOnMainLocal(ctx, other+"-none", glob, "012"); err == nil || IsNotFound(err) {
		t.Fatalf("no repo: %q %v", text, err)
	}
	solo := filepath.Join(t.TempDir(), "solo")
	meshtest.Git(t, filepath.Dir(solo), "init", "-q", "-b", "main", solo)
	commitSpec(t, solo, "done", "abc")
	if err := FetchMain(ctx, solo); err != nil {
		t.Fatalf("fetch without origin: %v", err)
	}
	if _, text, err := FindOnMainLocal(ctx, solo, glob, "012"); err != nil || !strings.Contains(text, "status: done") {
		t.Fatalf("no origin: %q %v", text, err)
	}
}
