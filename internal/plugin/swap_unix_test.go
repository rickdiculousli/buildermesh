//go:build !windows

package plugin

import (
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

// On Unix the plugin dir is a symlink swapped in one rename: each write
// points it at a new tree and removes only the tree it pointed at before;
// a real dir an older bmesh wrote is replaced by the link once.
func TestSwapIsASymlink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugin")
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil { // an older bmesh's real dir
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "old"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v1 := fstest.MapFS{"skills/a/SKILL.md": {Data: []byte("a1")}}
	if wrote, err := Write(dir, v1, "r1"); err != nil || !wrote {
		t.Fatalf("over a real dir: %v %v", wrote, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("not a symlink: %v %v", fi, err)
	}
	first := live(t, dir)
	if got := trees(t, dir); len(got) != 1 || got[0] != first {
		t.Fatalf("beside it %v", got)
	}
	v2 := fstest.MapFS{"skills/a/SKILL.md": {Data: []byte("a2")}}
	if wrote, err := Write(dir, v2, "r1"); err != nil || !wrote {
		t.Fatalf("second: %v %v", wrote, err)
	}
	second := live(t, dir)
	if second == first {
		t.Fatal("the link still names the first tree")
	}
	if got := trees(t, dir); len(got) != 1 || got[0] != second {
		t.Fatalf("beside it %v", got)
	}
	if got := tree(t, dir); len(got) != 1 || got["skills/a/SKILL.md"] != "a2" {
		t.Fatalf("dir %v", got)
	}
	if target, _ := os.Readlink(dir); filepath.IsAbs(target) {
		t.Fatalf("link %q is absolute: a moved state dir would break it", target)
	}
}
