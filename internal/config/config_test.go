package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadMissingFileIsDefaults(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "absent.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Box.Role != "admin" || c.Hub.Listen != DefaultListen || c.Serve.ConsoleListen != DefaultListen || c.Runner.Kind != "t3" ||
		c.Runner.T3Runtime != "full-access" || c.Runner.Agy != "agy" || c.Models.Lead != "gemini-4-neon" || c.Models.Proposer != "gemini-4-neon" ||
		c.Liveness.Grace != 20*time.Minute || c.Prune.After != 7*24*time.Hour || c.Spec.Glob != "docs/proposals/{id}-*.md" ||
		c.Runner.T3Server != "http://127.0.0.1:3773" || c.Member() || !c.RoutinesOn() {
		t.Fatalf("defaults wrong: %+v", c)
	}
	if c.HubURL() != "http://127.0.0.1:3774" {
		t.Fatalf("hub url %s", c.HubURL())
	}
}

func TestLoadV2(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte(`[box]
name = "Mac"
role = "secure"
auto_clone = true
[hub]
url = "http://100.64.0.1:3774/"
[routines]
keep_results = "10d"
[prune]
after = "3d"
`), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.BoxName() != "mac" || c.Box.Role != "secure" || !c.Box.AutoClone || !c.Member() || c.HubURL() != "http://100.64.0.1:3774" ||
		c.RoutinesOn() || c.Routines.KeepResults != 10*24*time.Hour || c.Prune.After != 72*time.Hour || len(c.Ignored()) != 0 {
		t.Fatalf("%+v %v", c, c.Ignored())
	}
}

// A v1 config loads, its NATS keys named as ignored, so the importer
// and an old box both read it.
func TestLoadV1KeysAreIgnored(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[mesh]\nnats = \"nats://k16:4222\"\ntoken_file = \"~/.config/bmesh/nats.token\"\n[hub]\nrole = \"leaf\"\n[hosts]\nenabled = true\n"), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(c.Ignored(), "\n")
	for _, want := range []string{"[mesh] nats is ignored", "[hub] role is ignored", "[hosts] enabled is ignored"} {
		if !strings.Contains(got, want) {
			t.Errorf("ignored %q, want %q", got, want)
		}
	}
}

func TestLoadRefusals(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	for body, want := range map[string]string{
		"[box]\nrole = \"leaf\"\n":                          `[box] role "leaf": want admin, worker or secure`,
		"[box]\nkey_store = \"vault\"\n":                    `[box] key_store "vault": want keychain or file`,
		"[hub]\ntls_cert = \"c.pem\"\n":                     "[hub] tls_cert and tls_key go together",
		"[hub]\nurl = \"nats://k16:4222\"\n":                `[hub] url "nats://k16:4222": want http://<host>:<port> or https://...`,
		"[update]\ntrack = \"nightly\"\n":                   `[update] track "nightly": want release or latest`,
		"[runner]\nkind = \"tmux\"\n":                       `[runner] kind "tmux": want t3 or claude`,
		"[prune]\nafter = \"soon\"\n":                       "invalid duration",
		"[context]\nnudge_every = -1\n":                     "[context] nudge_every: want 0 or more tokens",
		"[models]\nlead_effort = \"huge\"\n":                `[models] lead_effort: effort "huge"`,
		"[runner]\nt3_runtime_mode = \"approval-required\"": `[runner] t3_runtime_mode "approval-required"`,
	} {
		os.WriteFile(p, []byte(body), 0o644)
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s", body, err, want)
		}
	}
}

func TestHubURL(t *testing.T) {
	for _, tc := range []struct{ listen, cert, want string }{
		{"127.0.0.1:3774", "", "http://127.0.0.1:3774"},
		{"0.0.0.0:5000", "", "http://127.0.0.1:5000"},
		{"[::]:5000", "", "http://127.0.0.1:5000"},
		{":5000", "", "http://127.0.0.1:5000"},
		{"100.64.0.1:3774", "c.pem", "https://100.64.0.1:3774"},
	} {
		c := &Config{Hub: HubConfig{Listen: tc.listen, TLSCert: tc.cert}}
		if got := c.HubURL(); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.listen, got, tc.want)
		}
	}
}

func TestStateDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	saved := goos
	t.Cleanup(func() { goos = saved })
	for _, tc := range []struct{ os, xdg, want string }{
		{"linux", "", filepath.Join(home, ".local", "state", "bmesh")},
		{"darwin", "", filepath.Join(home, "Library", "Application Support", "bmesh", "state")},
		{"linux", "/x/state", "/x/state/bmesh"},
	} {
		goos = tc.os
		t.Setenv("XDG_STATE_HOME", tc.xdg)
		if got := StateDir(); got != tc.want {
			t.Errorf("%s xdg %q: %q, want %q", tc.os, tc.xdg, got, tc.want)
		}
	}
}

func TestAddons(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	os.WriteFile(p, []byte("[addons]\nenable = [\"t3-done\"]\n[addons.t3-done]\nevery = \"2s\"\nmin_busy = \"0s\"\n"), 0o644)
	c, err := Load(p)
	if err != nil || fmt.Sprint(c.Addons.Enable) != "[t3-done]" || c.Addons.T3Done != (T3DoneConfig{Every: 2 * time.Second}) || len(c.Ignored()) != 0 {
		t.Fatalf("t3-done: %v %+v %v", err, c.Addons, c.Ignored())
	}
	// An older config's ntfy URL loads, its line named for deletion.
	os.WriteFile(p, []byte("[addons]\nenable = [\"t3-done\"]\n[addons.t3-done]\nntfy = \"http://n:2586/t3\"\n"), 0o644)
	c, err = Load(p)
	if want := "bmesh: [addons.t3-done] ntfy is ignored by this bmesh; delete it from " + p; err != nil ||
		c.Addons.T3Done != (T3DoneConfig{Every: 5 * time.Second, MinBusy: 5 * time.Minute}) || fmt.Sprint(c.Ignored()) != "["+want+"]" {
		t.Fatalf("old ntfy: %v %+v %q", err, c.Addons, c.Ignored())
	}
	for body, want := range map[string]string{
		"[addons]\nenable = [\"t3-dnoe\"]\n":                                   `[addons] enable: unknown add-on "t3-dnoe" (want one of t3-done)`,
		"[addons]\nenable = [\"t3-done\"]\n[addons.t3-done]\nevery = \"0s\"\n": "[addons.t3-done] every: want a positive duration",
	} {
		os.WriteFile(p, []byte(body), 0o644)
		if _, err := Load(p); err == nil || err.Error() != "config "+p+": "+want {
			t.Errorf("%q: %v, want %s", body, err, want)
		}
	}
}

func TestDurations(t *testing.T) {
	if d, err := ParseDuration("30d"); err != nil || d != 30*24*time.Hour {
		t.Fatal(d, err)
	}
	for d, want := range map[time.Duration]string{30 * 24 * time.Hour: "30d", 24 * time.Hour: "24h", 90 * time.Minute: "1h30m"} {
		if got := FormatDuration(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}
