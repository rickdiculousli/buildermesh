package spec

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

func TestParseFormatVerifiedRoundTrip(t *testing.T) {
	line := "verify ok t:3f2a9c1e; review ok t:3f2a9c1e m:claude-opus-5-5"
	got, err := ParseVerified(line)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Kind: "verify", OK: true, Tree8: "3f2a9c1e"},
		{Kind: "review", OK: true, Tree8: "3f2a9c1e", Model: "claude-opus-5-5"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parse: %+v", got)
	}
	if s := FormatVerified(got); s != line {
		t.Fatalf("format: %q", s)
	}
	if got, err := ParseVerified("  game fail t:00ff00ff  "); err != nil || len(got) != 1 || got[0].OK || got[0].Kind != "game" {
		t.Fatalf("fail entry: %+v %v", got, err)
	}
	carried := "review ok t:3f2a9c1e m:claude-opus-5-5 c:0011aabb; game ok t:3f2a9c1e c:0011aabb"
	if got, err := ParseVerified(carried); err != nil || len(got) != 2 ||
		got[0] != (Entry{Kind: "review", OK: true, Tree8: "3f2a9c1e", Model: "claude-opus-5-5", Carried: "0011aabb"}) ||
		got[1] != (Entry{Kind: "game", OK: true, Tree8: "3f2a9c1e", Carried: "0011aabb"}) {
		t.Fatalf("carried: %+v %v", got, err)
	} else if s := FormatVerified(got); s != carried {
		t.Fatalf("format carried: %q", s)
	}
	behind := "review fail t:0011aabb m:claude-opus-5-5 at:882e6c94; verify ok t:3f2a9c1e"
	if got, err := ParseVerified(behind); err != nil || len(got) != 2 ||
		got[0] != (Entry{Kind: "review", Tree8: "0011aabb", Model: "claude-opus-5-5", At: "882e6c94"}) || !got[0].Behind() || got[1].Behind() {
		t.Fatalf("behind: %+v %v", got, err)
	} else if s := FormatVerified(got); s != behind {
		t.Fatalf("format behind: %q", s)
	}
	if got, err := ParseVerified("review ok t:0011aabb at:882e6c94"); err != nil || got[0] != (Entry{Kind: "review", OK: true, Tree8: "0011aabb", At: "882e6c94"}) {
		t.Fatalf("behind, no model: %+v %v", got, err)
	}
	if got, err := ParseVerified("   "); got != nil || err != nil {
		t.Fatalf("empty: %+v %v", got, err)
	}
	for _, bad := range []string{
		"verify ok",
		"verify maybe t:3f2a9c1e",
		"verify ok t:3f2a9c1",
		"verify ok t:3F2A9C1E",
		"verify ok 3f2a9c1e",
		"Verify ok t:3f2a9c1e",
		"review ok t:3f2a9c1e m:",
		"review ok t:3f2a9c1e x:y",
		"review ok t:3f2a9c1e m:a b",
		"verify ok t:3f2a9c1e; ; review ok t:3f2a9c1e",
		"review ok t:3f2a9c1e c:0011aabb m:claude-opus-5-5",
		"review ok t:3f2a9c1e m:claude-opus-5-5 c:",
		"review ok t:3f2a9c1e m:claude-opus-5-5 c:0011AABB",
		"review ok t:3f2a9c1e m:claude-opus-5-5 c:0011aabb c:0011aabb",
		"review ok t:3f2a9c1e m:a m:b",
		"review ok t:3f2a9c1e at:882e6c94 m:claude-opus-5-5",
		"review ok t:3f2a9c1e m:claude-opus-5-5 at:",
		"review ok t:3f2a9c1e m:claude-opus-5-5 at:882E6C94",
		"review ok t:3f2a9c1e m:claude-opus-5-5 at:882e6c9",
		"review ok t:3f2a9c1e m:claude-opus-5-5 c:0011aabb at:882e6c94",
		"review ok t:3f2a9c1e m:claude-opus-5-5 at:882e6c94 c:0011aabb",
	} {
		if _, err := ParseVerified(bad); err == nil {
			t.Fatalf("%q: no error", bad)
		}
	}
	if _, err := ParseVerified("verify ok t:3f2a9c1e; review maybe t:3f2a9c1e"); err == nil || !strings.Contains(err.Error(), `"review maybe t:3f2a9c1e"`) {
		t.Fatalf("error names the entry: %v", err)
	}
}

func headTree(t *testing.T, repo string) string {
	t.Helper()
	tree, err := Tree(repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// fakeResults is a results table keyed as the hub keys it.
type fakeResults struct{ rs []store.Result }

func (f *fakeResults) put(r store.Result) { f.rs = append(f.rs, r) }

func (f *fakeResults) FindResult(_ context.Context, kind, tree, args string) (store.Result, bool, error) {
	for i := len(f.rs) - 1; i >= 0; i-- {
		if r := f.rs[i]; r.Kind == kind && r.TreeHash == tree && r.Key == store.ResultKey(kind, tree, args) {
			return r, true, nil
		}
	}
	return store.Result{}, false, nil
}

func (f *fakeResults) FindResultByPatch(_ context.Context, kind, repo, patch, model string) (store.Result, bool, error) {
	for i := len(f.rs) - 1; i >= 0; i-- {
		if r := f.rs[i]; r.Kind == kind && r.Repo == repo && r.PatchID == patch && r.Model == model {
			return r, true, nil
		}
	}
	return store.Result{}, false, nil
}

func result(kind, tree, model, patch string, ok bool) store.Result {
	return store.Result{Key: store.ResultKey(kind, tree, ""), Kind: kind, Repo: "r", TreeHash: tree, Model: model, PatchID: patch, OK: ok, RecordedBy: "box:k16"}
}

var wants = []Want{{Kind: "review", Model: "claude-opus-5-5"}, {Kind: "verify"}}

func TestComposeFromResultsAtHead(t *testing.T) {
	ctx := context.Background()
	rs := &fakeResults{}
	repo := filepath.Join(t.TempDir(), "r")
	testutil.Git(t, filepath.Dir(repo), "init", "-b", "main", repo)
	commitSpec(t, repo, "building", "")
	tree := headTree(t, repo)

	if got, err := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants); err != nil || len(got) != 0 {
		t.Fatalf("no results: %+v %v", got, err)
	}
	rs.put(result("verify", tree, "", "", true))
	rs.put(result("review", tree, "claude-opus-5-5", "", true))
	rs.put(result("verify", strings.Repeat("0", 40), "", "", false))
	got, err := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Kind: "review", OK: true, Tree8: tree[:8], Model: "claude-opus-5-5"},
		{Kind: "verify", OK: true, Tree8: tree[:8]},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	// A session's result, at the tree or by the diff, never counts.
	byNode := result("verify", tree, "", "", true)
	byNode.RecordedBy = "r-001"
	rs.put(byNode)
	carried := result("review", strings.Repeat("1", 40), "claude-opus-5-5", "", true)
	carried.RecordedBy = "r-001"
	rs.put(carried)
	if got, _ := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants); len(got) != 1 || got[0].Kind != "review" {
		t.Fatalf("a session's verify counted: %+v", got)
	}
	rs.put(result("verify", tree, "", "", true))
	// A newer failure for the same kind and model wins over the older pass.
	rs.put(result("review", tree, "claude-opus-5-5", "", false))
	if got, _ := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants); len(got) != 2 || got[0].OK {
		t.Fatalf("newest wins: %+v", got)
	}
}

// A model's result recorded with the patch-id of the diff it read carries
// to a tree a rebase made from the same diff, and to no other.
func TestComposeCarriesAReviewOfTheSameDiff(t *testing.T) {
	ctx := context.Background()
	rs := &fakeResults{}
	repo := filepath.Join(t.TempDir(), "r")
	testutil.Git(t, filepath.Dir(repo), "init", "-b", "main", repo)
	testutil.CommitFiles(t, repo, map[string]string{"a.txt": "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"})
	testutil.Git(t, repo, "checkout", "-q", "-b", "lead")
	reviewed := testutil.CommitFiles(t, repo, map[string]string{"a.txt": "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n"})
	reviewedTree := headTree(t, repo)
	patch, err := checkout.PatchID(ctx, repo, "main", reviewed)
	if err != nil || patch == "" {
		t.Fatalf("patch %q %v", patch, err)
	}
	rs.put(result("review", reviewedTree, "claude-opus-5-5", patch, true))
	// A command kind's result is about its tree: it never carries.
	rs.put(result("verify", reviewedTree, "", patch, true))

	// Main moves in another file; the lead rebases: a new tree, the same diff.
	testutil.Git(t, repo, "checkout", "-q", "main")
	testutil.CommitFiles(t, repo, map[string]string{"c.txt": "c\n"})
	testutil.Git(t, repo, "checkout", "-q", "lead")
	testutil.Git(t, repo, "rebase", "-q", "main")
	tree := headTree(t, repo)
	if tree == reviewedTree {
		t.Fatal("the rebase left the tree")
	}
	rs.put(result("verify", tree, "", "", true))
	got, err := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Kind: "review", OK: true, Tree8: tree[:8], Model: "claude-opus-5-5", Carried: reviewedTree[:8]},
		{Kind: "verify", OK: true, Tree8: tree[:8]},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("same diff: %+v", got)
	}

	// A result at HEAD's own tree wins over a carried one.
	rs.put(result("review", tree, "claude-opus-5-5", "", true))
	if got, _ := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants); len(got) != 2 || got[0].Carried != "" || got[0].Tree8 != tree[:8] {
		t.Fatalf("own tree wins: %+v", got)
	}

	// A changed hunk is another diff: nothing carries.
	testutil.CommitFiles(t, repo, map[string]string{"a.txt": "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n"})
	if got, _ := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants); len(got) != 0 {
		t.Fatalf("changed hunk: %+v", got)
	}
	// On main there is no diff to carry a review to.
	testutil.Git(t, repo, "checkout", "-q", "main")
	if got, _ := ComposeVerified(ctx, rs, repo, "r", "HEAD", wants); len(got) != 0 {
		t.Fatalf("on main: %+v", got)
	}
}

func TestVerifiedLine(t *testing.T) {
	entries := []Entry{{Kind: "verify", OK: true, Tree8: "3f2a9c1e"}, {Kind: "review", Tree8: "3f2a9c1e", Model: "m"}}
	if got, err := VerifiedLine(entries); err != nil || got != "verify ok t:3f2a9c1e; review fail t:3f2a9c1e m:m" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := VerifiedLine(nil); !errors.Is(err, ErrNoResults) {
		t.Fatalf("empty: %v", err)
	}
}

// An entry that would not read back as itself (a model with ";" or a
// space) is refused.
func TestVerifiedLineRefusesUnparsableLine(t *testing.T) {
	for _, model := range []string{"m; verify ok t:3f2a9c1e", "m x"} {
		if _, err := VerifiedLine([]Entry{{Kind: "review", OK: true, Tree8: "3f2a9c1e", Model: model}}); err == nil {
			t.Fatalf("%q: no error", model)
		}
	}
}
