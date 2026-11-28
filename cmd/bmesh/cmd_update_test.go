package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rickdiculousli/buildermesh/internal/plugin"
)

// asNewBinary makes the binary update builds run as this test binary does
// (testdata/fake-go.sh execs $FAKE_GO_BMESH for any command but version).
func asNewBinary(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GO_BMESH", self)
	t.Setenv("BMESH_TEST_AS_BMESH", "1")
	t.Setenv("BMESH_TEST_REJECT", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func binaryIs(t *testing.T, exe, want string) {
	t.Helper()
	if want == "old" {
		if b, _ := os.ReadFile(exe); string(b) != "old" {
			t.Fatalf("binary %q, want the old one kept", b)
		}
		return
	}
	got, err := exec.Command(exe).Output()
	if err != nil || strings.TrimSpace(string(got)) != "fake bmesh "+want {
		t.Fatalf("binary: %q %v, want %s", got, err, want)
	}
}

// A config the new binary rejects keeps the old binary.
func TestUpdateRefusesBeforeTheSwap(t *testing.T) {
	exe, shas := updateBox(t)
	asNewBinary(t)
	withRevision(t, shas[0])
	t.Setenv("BMESH_TEST_REJECT", "[runner] t3_server is empty")
	_, errOut, code := runCLI(t, nil, "update")
	if code != exitRefused || !strings.Contains(errOut, "config check failed: config ") || !strings.Contains(errOut, "[runner] t3_server is empty") ||
		!strings.Contains(errOut, "keeping this binary") {
		t.Fatalf("rejected config: code %d err %q", code, errOut)
	}
	binaryIs(t, exe, "old")
}

// After the swap the new binary writes the plugin it carries, once.
func TestUpdateWritesThePlugin(t *testing.T) {
	exe, shas := updateBox(t)
	asNewBinary(t)
	withRevision(t, shas[0])
	dir := plugin.Dir(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bmesh"))
	out, errOut, code := runCLI(t, nil, "update")
	if want := shas[0][:8] + " -> " + shas[1][:8] + "\nplugin: wrote " + dir + " (bmesh "; code != 0 || !strings.HasPrefix(out, want) {
		t.Fatalf("code %d out %q err %q, want %q...", code, out, errOut, want)
	}
	binaryIs(t, exe, shas[1])
	if _, err := os.Stat(filepath.Join(dir, "skills", "work", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	runCLI(t, nil, "update", "--write-plugin") // this test binary's own label
	if out, _, code := runCLI(t, nil, "update", "--write-plugin"); code != 0 || out != "" {
		t.Fatalf("second write: code %d out %q", code, out)
	}
}
