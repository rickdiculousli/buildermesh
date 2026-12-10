// Package migrate is the one-shot v1 -> v2 import serve runs on its first
// start: a v1 box's repos.toml and roster.json go into the hub's SQLite
// store, its config.toml is rewritten in v2's layout (the old one kept as
// config.toml.v1.bak), and the NATS JetStream store is removed once the
// store holds the import. <state dir>/v2-migrated marks it done, so a
// restart runs nothing. host.key, t3-token.json and the Keychain's keys
// are left as they are: v2 reads them where v1 wrote them.
package migrate

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// Options is what an import reads and writes. Store is nil on a box that
// runs no hub (a member): its repos and boxes are the hub's to import.
type Options struct {
	ConfigPath string
	StateDir   string
	CacheDir   string // the user cache dir, where v1 kept its embedded JetStream store
	Home       string // where ~ expands; default the user's home
	Store      *store.Store
	Logf       func(format string, a ...any)
}

// Result is what one import did.
type Result struct {
	V1              bool     // the box was a v1 box
	Repos, Boxes    int      // rows imported into the store
	ConfigRewritten bool     // config.toml rewritten (config.toml.v1.bak kept)
	Removed         []string // JetStream stores removed
}

// MarkerName is the file that says a box was imported.
const MarkerName = "v2-migrated"

// Marker is <state dir>/v2-migrated.
func Marker(stateDir string) string { return filepath.Join(stateDir, MarkerName) }

// v1Sections are config.toml's v1-only tables; [hub] is v1 when it has
// one of v1HubKeys.
var (
	v1Sections = []string{"mesh", "host", "hosts", "status", "quota"}
	v1HubKeys  = []string{"role", "leaf_listen", "remote", "store", "max_file_store", "max_memory_store"}
	// dropped are the v1 keys v2 doesn't read, by table.
	dropped = map[string][]string{
		"serve":    {"listen", "stale_after"},
		"notify":   {"digest_every", "push", "map_url", "catch_up", "ntfy", "command"},
		"liveness": {"wake_every"},
	}
)

// hubPort is v2's hub port, which an imported hub address gets.
const hubPort = "3774"

// AutoImport imports a v1 box once. A box with nothing of v1 is only
// marked. Every step is safe to run again: an import that stopped
// part-way runs again whole on the next start.
func AutoImport(ctx context.Context, o Options) (Result, error) {
	var res Result
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.Home == "" {
		o.Home, _ = os.UserHomeDir()
	}
	if _, err := os.Stat(Marker(o.StateDir)); err == nil {
		return res, nil
	}
	raw, err := readTOML(o.ConfigPath)
	if err != nil {
		return res, err
	}
	reposPath := config.ReposPath(o.ConfigPath)
	rosterPath := filepath.Join(o.StateDir, "roster.json")
	res.V1 = isV1(raw) || exists(reposPath) || exists(rosterPath)
	if !res.V1 {
		return res, mark(o.StateDir)
	}
	o.Logf("migrate: importing this v1 box into v2")
	roster, err := readRoster(rosterPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Its boxes and approval keys are the mesh: never import past them.
		return res, fmt.Errorf("migrate: %s: %w; fix or move it, then start bmesh serve again", rosterPath, err)
	}
	if o.Store != nil {
		if res.Repos, err = importRepos(ctx, o.Store, reposPath); err != nil {
			return res, err
		}
		if res.Boxes, err = importBoxes(ctx, o.Store, roster); err != nil {
			return res, err
		}
		o.Logf("migrate: %d repos and %d boxes imported", res.Repos, res.Boxes)
	}
	self := boxName(raw)
	if pub := roster.approveKey(self); pub != "" {
		if err := writeIfAbsent(filepath.Join(filepath.Dir(o.ConfigPath), "approval.pub"), pub+"\n"); err != nil {
			return res, err
		}
	}
	if isV1(raw) {
		if err := rewriteConfig(o.ConfigPath, raw, roster.roleOf(self), o.Logf); err != nil {
			return res, err
		}
		res.ConfigRewritten = true
		o.Logf("migrate: rewrote %s (the v1 file is %s.v1.bak)", o.ConfigPath, o.ConfigPath)
	}
	for _, dir := range jetStreams(raw, o) {
		if err := os.RemoveAll(dir); err != nil {
			o.Logf("migrate: remove %s: %v", dir, err)
			continue
		}
		res.Removed = append(res.Removed, dir)
		o.Logf("migrate: removed the v1 JetStream store %s: its routine results, usage history and in-flight jobs are not imported; "+
			"a lead in flight runs verify and review again under v2", dir)
	}
	return res, mark(o.StateDir)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func mark(stateDir string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(Marker(stateDir), []byte("v2\n"), 0o600)
}

func readTOML(path string) (map[string]any, error) {
	raw := map[string]any{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return raw, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := toml.Decode(string(b), &raw); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return raw, nil
}

func table(raw map[string]any, name string) map[string]any {
	t, _ := raw[name].(map[string]any)
	return t
}

func str(t map[string]any, key string) string {
	s, _ := t[key].(string)
	return s
}

// Member is whether the config at path, v1 or v2, dials another box's
// hub: v2's [hub] url, or a v1 leaf or [mesh] nats off loopback. A config
// that doesn't parse is an error, never a hub of its own.
func Member(path string) (bool, error) {
	raw, err := readTOML(path)
	if err != nil {
		return false, err
	}
	hub := table(raw, "hub")
	nats := hostOf(str(table(raw, "mesh"), "nats"))
	return str(hub, "url") != "" || str(hub, "role") == "leaf" || nats != "" && !loopback(nats) && str(hub, "role") != "hub", nil
}

// MultiBox is whether configPath and stateDir belong to a multi-box mesh
// (a v1 hub, a leaf/member, or a roster with more than one box). A
// single-box v1 install returns false so v1's pre-swap update gates can
// cross into v2 automatically; a multi-box install returns true so v1
// refuses and waits for a coordinated cutover.
func MultiBox(configPath, stateDir string) (bool, error) {
	raw, err := readTOML(configPath)
	if err != nil {
		return false, err
	}
	if str(table(raw, "hub"), "role") == "hub" {
		return true, nil
	}
	if m, err := Member(configPath); err != nil || m {
		return m, err
	}
	if stateDir != "" {
		r, err := readRoster(filepath.Join(stateDir, "roster.json"))
		if err == nil && len(r.Roster.Hosts) > 1 {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// isV1 is whether raw has a v1-only table or key.
func isV1(raw map[string]any) bool {
	for _, s := range v1Sections {
		if _, ok := raw[s]; ok {
			return true
		}
	}
	for _, k := range v1HubKeys {
		if _, ok := table(raw, "hub")[k]; ok {
			return true
		}
	}
	return false
}

// boxName is [host] name (v1) or [box] name, else the host name.
func boxName(raw map[string]any) string {
	n := str(table(raw, "host"), "name")
	if n == "" {
		n = str(table(raw, "box"), "name")
	}
	if n == "" {
		n, _ = os.Hostname()
		n, _, _ = strings.Cut(n, ".")
	}
	return strings.ToLower(n)
}

func importRepos(ctx context.Context, st *store.Store, path string) (int, error) {
	rows, err := config.LoadRepos(path)
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(rows))
	for n := range rows {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := rows[n]
		r := store.Repo{Name: c.Name, Path: c.Path, Mode: c.Mode, Remote: c.Remote, Host: c.Host, UXHost: c.UXHost, Pin: c.Pin,
			VerifyJSON: list(c.Verify), SurfacesJSON: list(c.Surfaces), RoutinesJSON: list(c.Routines), CodeJSON: list(c.Code),
			SetupCmd: c.Setup, SetupInputsJSON: list(c.SetupInputs), SetupTimeout: c.SetupTimeout}
		if old, err := st.GetRepo(ctx, n); err == nil {
			r.NextSpecID, r.AutoClone, r.PluginsJSON = old.NextSpecID, old.AutoClone, old.PluginsJSON
		}
		if err := st.UpsertRepo(ctx, r.Defaults()); err != nil {
			return 0, fmt.Errorf("import repo %s: %w", n, err)
		}
	}
	return len(names), nil
}

func list(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

// roster is the part of a v1 roster.json the import reads.
type roster struct {
	Roster struct {
		AdminKey string `json:"admin_key"`
		Hosts    []struct {
			Name       string `json:"name"`
			Key        string `json:"key"`
			Secure     bool   `json:"secure"`
			ApproveKey string `json:"approve_key"`
		} `json:"hosts"`
	} `json:"roster"`
}

func readRoster(path string) (roster, error) {
	var r roster
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// roleOf is a roster box's v2 role: admin for the admin's own row,
// secure for a secure one, else worker; "" for a box not on it.
func (r roster) roleOf(name string) string {
	for _, h := range r.Roster.Hosts {
		switch {
		case h.Name != name:
		case h.ApproveKey != "" && h.ApproveKey == r.Roster.AdminKey:
			return auth.BoxAdmin
		case h.Secure:
			return auth.BoxSecure
		default:
			return auth.BoxWorker
		}
	}
	return ""
}

func (r roster) approveKey(name string) string {
	for _, h := range r.Roster.Hosts {
		if h.Name == name {
			return h.ApproveKey
		}
	}
	return ""
}

// importBoxes puts each roster box, with the key it signs with and its
// approval key, on the hub, offline until its first heartbeat.
func importBoxes(ctx context.Context, st *store.Store, r roster) (int, error) {
	n := 0
	for _, h := range r.Roster.Hosts {
		pub, err := hex.DecodeString(h.Key)
		if err != nil || len(pub) != 32 || !auth.ValidBoxName(h.Name) {
			continue
		}
		b := store.Box{Name: h.Name, Pubkey: pub, Role: r.roleOf(h.Name), ReposJSON: "{}"}
		if ak, err := hex.DecodeString(h.ApproveKey); err == nil && len(ak) == 32 {
			b.ApprovalPubkey = ak
		}
		if old, err := st.GetBox(ctx, h.Name); err == nil {
			b.OS, b.Version, b.Notes, b.ReposJSON = old.OS, old.Version, old.Notes, old.ReposJSON
		}
		if err := st.UpsertBox(ctx, b); err != nil {
			return n, fmt.Errorf("import box %s: %w", h.Name, err)
		}
		n++
	}
	return n, nil
}

// rewriteConfig writes path in v2's layout: [box] from [host] and [hosts]
// (role, else the roster's), [hub] from [mesh] nats (a member's url) or
// [hub] role hub (the hub's listen), the v1 tables and keys dropped, and
// the rest kept; the v1 file is kept as <path>.v1.bak.
func rewriteConfig(path string, raw map[string]any, rosterRole string, logf func(string, ...any)) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	bak := path + ".v1.bak"
	if !exists(bak) {
		if err := os.WriteFile(bak, old, 0o600); err != nil {
			return err
		}
	}
	out := map[string]any{}
	for k, v := range raw {
		out[k] = v
	}
	for _, s := range v1Sections {
		delete(out, s)
	}
	for t, keys := range dropped {
		if m := table(out, t); m != nil {
			for _, k := range keys {
				delete(m, k)
			}
			if len(m) == 0 {
				delete(out, t)
			}
		}
	}
	if m := table(out, "routines"); m != nil {
		for k := range m {
			if k != "keep_results" && k != "enabled" {
				delete(m, k)
			}
		}
	}
	box := map[string]any{}
	if n := str(table(raw, "host"), "name"); n != "" {
		box["name"] = n
	}
	hosts := table(raw, "hosts")
	role := rosterRole
	switch {
	case hosts["admin"] == true:
		role = auth.BoxAdmin
	case hosts["secure"] == true:
		role = auth.BoxSecure
	}
	if role == "" {
		role = auth.BoxAdmin // a single v1 box is its own admin
		if str(table(raw, "mesh"), "nats") != "" {
			role = auth.BoxWorker
		}
	}
	box["role"] = role
	if k := str(hosts, "key_store"); k != "" {
		box["key_store"] = k
	}
	out["box"] = box
	hub := map[string]any{}
	v1hub := table(raw, "hub")
	switch nats := hostOf(str(table(raw, "mesh"), "nats")); {
	case str(v1hub, "role") == "hub":
		hub["listen"] = withPort(str(v1hub, "listen"))
		if h, _, _ := net.SplitHostPort(hub["listen"].(string)); h == "127.0.0.1" {
			logf("migrate: WARNING: [hub] listen is now %s, loopback only, so no other box reaches this hub: "+
				"for a mesh of several boxes set [hub] listen = \"<this box's tailnet IP>:%s\" in %s and restart bmesh serve", hub["listen"], hubPort, path)
		}
	case str(v1hub, "role") == "leaf" && hostOf(str(v1hub, "remote")) != "":
		hub["url"] = "http://" + withPort(hostOf(str(v1hub, "remote")))
	case nats != "" && !loopback(nats):
		hub["url"] = "http://" + withPort(nats)
	}
	if len(hub) > 0 {
		out["hub"] = hub
	} else {
		delete(out, "hub")
	}
	var b bytes.Buffer
	b.WriteString("# bmesh v2 config, imported from v1 (the v1 file is config.toml.v1.bak)\n")
	if err := toml.NewEncoder(&b).Encode(out); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// withPort is a v1 address's host with v2's hub port; "" listens on
// loopback.
func withPort(addr string) string {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, hubPort)
}

// hostOf is a v1 URL's (nats://h:4222, nats-leaf://h:7422) host:port.
func hostOf(u string) string {
	if _, rest, ok := strings.Cut(u, "://"); ok {
		u = rest
	}
	u, _, _ = strings.Cut(u, "/")
	if _, rest, ok := strings.Cut(u, "@"); ok {
		u = rest
	}
	return u
}

func loopback(addr string) bool {
	h := addr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		h = host
	}
	ip := net.ParseIP(h)
	return h == "localhost" || ip != nil && ip.IsLoopback()
}

func writeIfAbsent(path, text string) error {
	if exists(path) {
		return nil
	}
	return os.WriteFile(path, []byte(text), 0o600)
}

// jetStreams are the v1 JetStream stores on this box: [mesh] store, [hub]
// store, and the defaults v1 used for each. Only a directory named
// jetstream, or one holding a jetstream directory (nats-server's layout),
// is named.
func jetStreams(raw map[string]any, o Options) []string {
	cands := []string{
		expand(str(table(raw, "mesh"), "store"), o.Home),
		expand(str(table(raw, "hub"), "store"), o.Home),
		filepath.Join(o.StateDir, "hub", "jetstream"),
		filepath.Join(o.Home, ".local", "state", "bmesh", "jetstream"),
	}
	if o.CacheDir != "" {
		cands = append(cands, filepath.Join(o.CacheDir, "bmesh", "jetstream"))
	}
	var out []string
	seen := map[string]bool{}
	for _, c := range cands {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		st, err := os.Stat(c)
		if err != nil || !st.IsDir() {
			continue
		}
		if filepath.Base(c) == "jetstream" || exists(filepath.Join(c, "jetstream")) {
			out = append(out, c)
		}
	}
	return out
}

func expand(p, home string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || runtime.GOOS == "windows" && strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[1:])
	}
	return p
}
