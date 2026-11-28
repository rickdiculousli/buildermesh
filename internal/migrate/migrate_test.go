package migrate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

type v1box struct {
	dir, cfg, state, cache, home string
	st                           *store.Store
}

func newV1(t *testing.T, configText string) v1box {
	t.Helper()
	root := t.TempDir()
	b := v1box{dir: filepath.Join(root, "config"), state: filepath.Join(root, "state"), cache: filepath.Join(root, "cache"), home: filepath.Join(root, "home")}
	for _, d := range []string{b.dir, b.state, b.cache, b.home} {
		os.MkdirAll(d, 0o700)
	}
	b.cfg = filepath.Join(b.dir, "config.toml")
	if configText != "" {
		os.WriteFile(b.cfg, []byte(configText), 0o600)
	}
	st, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b.st = st
	return b
}

func (b v1box) opts() Options {
	return Options{ConfigPath: b.cfg, StateDir: b.state, CacheDir: b.cache, Home: b.home, Store: b.st, Logf: func(string, ...any) {}}
}

func key(t *testing.T) string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(pub)
}

// A single v1 box (Windows, or any box with no [mesh] nats): its registry
// lands in the hub, its config gets [box], its JetStream store goes, and a
// second start does nothing.
func TestSingleBoxImport(t *testing.T) {
	ctx := context.Background()
	b := newV1(t, "[mesh]\nlisten = \"127.0.0.1:4222\"\n[serve]\nlisten = \"127.0.0.1:3774\"\n[runner]\nkind = \"claude\"\n[models]\nlead = \"m\"\n")
	os.WriteFile(filepath.Join(b.dir, "repos.toml"), []byte("[repos.app]\npath = \"~/repos/app\"\nremote = \"me/app\"\nverify = [\"go test ./...\"]\n"), 0o600)
	os.WriteFile(filepath.Join(b.dir, "t3-token.json"), []byte("{}"), 0o600)
	js := filepath.Join(b.cache, "bmesh", "jetstream")
	os.MkdirAll(filepath.Join(js, "jetstream", "$G"), 0o700)

	res, err := AutoImport(ctx, b.opts())
	if err != nil {
		t.Fatal(err)
	}
	if !res.V1 || res.Repos != 1 || !res.ConfigRewritten || len(res.Removed) != 1 || res.Removed[0] != js {
		t.Fatalf("%+v", res)
	}
	r, err := b.st.GetRepo(ctx, "app")
	if err != nil || r.Path != "~/repos/app" || r.VerifyJSON != `["go test ./..."]` || r.RoutinesJSON != `["verify","review"]` {
		t.Fatalf("repo %+v %v", r, err)
	}
	c, err := config.Load(b.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Box.Role != "admin" || c.Member() || c.Runner.Kind != "claude" || c.Models.Lead != "m" || len(c.Ignored()) != 0 {
		t.Fatalf("config %+v %v", c, c.Ignored())
	}
	if _, err := os.Stat(b.cfg + ".v1.bak"); err != nil {
		t.Fatal("no v1 backup")
	}
	if _, err := os.Stat(js); !os.IsNotExist(err) {
		t.Fatal("the JetStream store is still there")
	}
	if tok, _ := os.ReadFile(filepath.Join(b.dir, "t3-token.json")); string(tok) != "{}" {
		t.Fatal("t3-token.json was touched")
	}
	// The marker makes the next start a no-op, even with a repos.toml edit.
	os.WriteFile(filepath.Join(b.dir, "repos.toml"), []byte("[repos.other]\npath = \"x\"\n"), 0o600)
	if res, err := AutoImport(ctx, b.opts()); err != nil || res.V1 || res.Repos != 0 {
		t.Fatalf("second start: %+v %v", res, err)
	}
	if _, err := b.st.GetRepo(ctx, "other"); err == nil {
		t.Fatal("a second start imported again")
	}
}

// The v1 hub box brings every roster box's keys, so a member signs in
// with the host.key it already has; its config becomes the v2 hub.
func TestHubImportsTheRoster(t *testing.T) {
	ctx := context.Background()
	b := newV1(t, "[host]\nname = \"k16\"\n[mesh]\nnats = \"nats://127.0.0.1:4222\"\ntoken_file = \"~/.config/bmesh/nats.token\"\n[hub]\nrole = \"hub\"\nlisten = \"100.64.0.5:4222\"\nleaf_listen = \"100.64.0.5:7422\"\n[hosts]\nenabled = true\n")
	admin, mac, k16 := key(t), key(t), key(t)
	roster := `{"pinned":"x","roster":{"admin_key":"` + admin + `","hosts":[` +
		`{"name":"ricks-macbook","key":"` + mac + `","secure":true,"approve_key":"` + admin + `"},` +
		`{"name":"k16","key":"` + k16 + `","approve_key":""}]}}`
	os.WriteFile(filepath.Join(b.state, "roster.json"), []byte(roster), 0o600)
	res, err := AutoImport(ctx, b.opts())
	if err != nil || res.Boxes != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	m, err := b.st.GetBox(ctx, "ricks-macbook")
	if err != nil || m.Role != "admin" || hex.EncodeToString(m.Pubkey) != mac || hex.EncodeToString(m.ApprovalPubkey) != admin || m.Online {
		t.Fatalf("mac %+v %v", m, err)
	}
	if k, _ := b.st.GetBox(ctx, "k16"); k.Role != "worker" || k.ApprovalPubkey != nil {
		t.Fatalf("k16 %+v", k)
	}
	c, err := config.Load(b.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.BoxName() != "k16" || c.Box.Role != "worker" || c.Hub.Listen != "100.64.0.5:3774" || c.Member() || len(c.Ignored()) != 0 {
		t.Fatalf("config %+v %v", c, c.Ignored())
	}
}

// A v1 member (a leaf, or a client of [mesh] nats) imports nothing into a
// store of its own; its config dials the hub's v2 port, and its approval
// key's public half is kept for serve to pin.
func TestMemberRewritesItsHub(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ cfg, url string }{
		{"[mesh]\nnats = \"nats://k16:4222\"\n[hosts]\nenabled = true\nsecure = true\n", "http://k16:3774"},
		{"[mesh]\nnats = \"nats://127.0.0.1:4222\"\n[hub]\nrole = \"leaf\"\nremote = \"nats-leaf://100.64.0.5:7422\"\n", "http://100.64.0.5:3774"},
	} {
		b := newV1(t, "[host]\nname = \"ricks-macbook\"\n"+tc.cfg)
		ak := key(t)
		os.WriteFile(filepath.Join(b.state, "roster.json"), []byte(`{"roster":{"hosts":[{"name":"ricks-macbook","key":"`+key(t)+`","secure":true,"approve_key":"`+ak+`"}]}}`), 0o600)
		o := b.opts()
		o.Store = nil
		if _, err := AutoImport(ctx, o); err != nil {
			t.Fatal(err)
		}
		c, err := config.Load(b.cfg)
		if err != nil || c.HubURL() != tc.url || c.Box.Role != "secure" {
			t.Fatalf("%q: %+v %v", tc.cfg, c, err)
		}
		if pub, _ := os.ReadFile(filepath.Join(b.dir, "approval.pub")); strings.TrimSpace(string(pub)) != ak {
			t.Fatalf("approval.pub %q", pub)
		}
	}
}

// A box that never ran v1 is marked and left alone.
func TestFreshBoxIsOnlyMarked(t *testing.T) {
	b := newV1(t, "[box]\nrole = \"admin\"\n")
	res, err := AutoImport(context.Background(), b.opts())
	if err != nil || res.V1 || res.ConfigRewritten {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := os.Stat(Marker(b.state)); err != nil {
		t.Fatal("no marker")
	}
	if _, err := os.Stat(b.cfg + ".v1.bak"); !os.IsNotExist(err) {
		t.Fatal("a v2 config was backed up")
	}
}

func TestMember(t *testing.T) {
	for body, want := range map[string]bool{
		"[hub]\nurl = \"http://k16:3774\"\n":                                true,
		"[mesh]\nnats = \"nats://k16:4222\"\n":                              true,
		"[mesh]\nnats = \"nats://127.0.0.1:4222\"\n":                        false,
		"[mesh]\nnats = \"nats://127.0.0.1:4222\"\n[hub]\nrole = \"hub\"\n": false,
		"[hub]\nrole = \"leaf\"\n":                                          true,
		"[box]\nrole = \"admin\"\n":                                         false,
	} {
		p := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(p, []byte(body), 0o600)
		if got, err := Member(p); got != want || err != nil {
			t.Errorf("%q: %v %v, want %v", body, got, err, want)
		}
	}
	// A broken config is an error, never a hub of its own.
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[hub\nurl = \"http://k16:3774\"\n"), 0o600)
	if got, err := Member(p); got || err == nil {
		t.Errorf("a broken config: %v %v, want an error", got, err)
	}
}

// A roster.json that doesn't parse stops the import, unmarked, so the
// next start tries again once it is fixed.
func TestCorruptRosterStopsTheImport(t *testing.T) {
	b := newV1(t, "[mesh]\nlisten = \"127.0.0.1:4222\"\n[host]\nname = \"k16\"\n")
	os.WriteFile(filepath.Join(b.state, "roster.json"), []byte("{not json"), 0o600)
	if _, err := AutoImport(context.Background(), b.opts()); err == nil || !strings.Contains(err.Error(), "roster.json") {
		t.Fatalf("import: %v", err)
	}
	if exists(Marker(b.state)) {
		t.Fatal("marked done past a broken roster")
	}
}

// A v1 hub on a wildcard listen is imported on loopback, loudly: the other
// boxes reach it only once the operator sets its tailnet address; the
// retired JetStream store says what it held.
func TestWildcardHubListenWarns(t *testing.T) {
	b := newV1(t, "[hub]\nrole = \"hub\"\nlisten = \"0.0.0.0:4222\"\n[host]\nname = \"k16\"\n")
	os.MkdirAll(filepath.Join(b.cache, "bmesh", "jetstream", "jetstream"), 0o700)
	var log []string
	o := b.opts()
	o.Logf = func(f string, v ...any) { log = append(log, fmt.Sprintf(f, v...)) }
	if _, err := AutoImport(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(log, "\n")
	if !strings.Contains(all, "WARNING: [hub] listen is now 127.0.0.1:3774") || !strings.Contains(all, "<this box's tailnet IP>:3774") {
		t.Fatalf("no listen warning:\n%s", all)
	}
	if !strings.Contains(all, "usage history and in-flight jobs are not imported") {
		t.Fatalf("the JetStream store's loss unsaid:\n%s", all)
	}
}
