package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp/t3fake"
)

// urlWatcher is a stdout that hands the printed http://localhost:<port> start
// URL, once printed, to onURL.
type urlWatcher struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	fired bool
	wg    sync.WaitGroup
	onURL func(string)
}

func (w *urlWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if !w.fired {
		for _, line := range strings.Split(w.buf.String(), "\n") {
			if idx := strings.Index(line, "http://localhost:"); idx >= 0 {
				u := strings.Fields(line[idx:])[0]
				w.fired = true
				w.wg.Add(1)
				go func() {
					defer w.wg.Done()
					w.onURL(u)
				}()
				break
			}
		}
	}
	return len(p), nil
}

func (w *urlWatcher) Wait() { w.wg.Wait() }

func (w *urlWatcher) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// t3Setup is setup with [runner] t3_server on a fake T3 0.1.0 and login hooks
// isolated from the host's browser and t3 CLI.
func t3Setup(t *testing.T) (*env, *t3fake.Server) {
	t.Helper()
	c := setup(t)
	fake := t3fake.New()
	t.Cleanup(fake.Close)
	f, err := os.OpenFile(os.Getenv("BMESH_CONFIG"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("t3_server = \"" + fake.URL + "\"\n")
	f.Close()

	oldRemote, oldTTY, oldOpen, oldMint, oldRevoke := t3LoginRemote, t3IsTTY, t3OpenBrowser, t3MintPairing, t3RevokePair
	t3LoginRemote = func() bool { return false }
	t3IsTTY = func(io.Writer) bool { return false }
	t3OpenBrowser = func(string) error { return nil }
	t3MintPairing = func(context.Context, *url.URL, string, time.Duration) (string, string, string) {
		return "", "", ""
	}
	t3RevokePair = func(string, string) {}
	t.Cleanup(func() {
		t3LoginRemote, t3IsTTY, t3OpenBrowser, t3MintPairing, t3RevokePair = oldRemote, oldTTY, oldOpen, oldMint, oldRevoke
	})
	return c, fake
}

func tokenPath() string {
	return filepath.Join(filepath.Dir(os.Getenv("BMESH_CONFIG")), "t3-token.json")
}

// login runs `bmesh t3 login` and answers the printed start URL with answer.
func login(t *testing.T, answer func(startURL string, stdin io.Writer)) (string, string, int) {
	t.Helper()
	t.Setenv("BMESH_NODE", "")
	pr, pw := io.Pipe()
	defer pw.Close()
	out := &urlWatcher{onURL: func(u string) { answer(u, pw) }}
	var errb bytes.Buffer
	code := run([]string{"t3", "login", "--callback-port", "0", "--timeout", "20s"}, pr, out, &errb)
	out.Wait()
	return out.String(), errb.String(), code
}

func startLocation(startURL string) (string, error) {
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(startURL)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	return resp.Header.Get("Location"), nil
}

func TestT3LoginLocalDesktop(t *testing.T) {
	_, fake := t3Setup(t)
	fake.Do(func(s *t3fake.Server) { s.Access = "full-access" })

	var opened, revokedBin, revokedID string
	t3IsTTY = func(io.Writer) bool { return true }
	t3OpenBrowser = func(u string) error { opened = u; return nil }
	t3MintPairing = func(_ context.Context, _ *url.URL, _ string, _ time.Duration) (string, string, string) {
		return "/fake/t3", "pair-1", "CODE12345678"
	}
	t3RevokePair = func(bin, id string) { revokedBin, revokedID = bin, id }

	out, errs, code := login(t, func(startURL string, _ io.Writer) {
		resp, err := http.Get(startURL)
		if err != nil {
			t.Error(err)
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "signed in to T3") {
			t.Errorf("callback %d %q", resp.StatusCode, b)
		}
	})
	if code != 0 {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if !strings.HasPrefix(opened, "http://localhost:") {
		t.Errorf("opened %q, want http://localhost:<port>", opened)
	}
	for _, want := range []string{
		"Opened in browser: " + opened,
		"Sign-in code (if asked): CODE12345678",
		"Choose: Full access, then Approve.",
		"signed in: " + testHost + ": full-access, 30 days left",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"ssh -N", "t3 auth pairing create"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("local output must not contain %q:\n%s", unwanted, out)
		}
	}
	if revokedBin != "/fake/t3" || revokedID != "pair-1" {
		t.Errorf("revoked (%q, %q), want (/fake/t3, pair-1)", revokedBin, revokedID)
	}
	st, err := os.Stat(tokenPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file %v %v", st, err)
	}
	tok, err := t3mcp.ReadToken(tokenPath())
	if err != nil || tok.Server != fake.URL || tok.Access != "full-access" || tok.DaysLeft(time.Now()) != 30 ||
		strings.Join(tok.Scopes, " ") != "orchestration:read orchestration:operate settings:write source-control:write" {
		t.Fatalf("token %+v %v", tok, err)
	}
	out, errs, code = runCLI(t, nil, "t3", "login", "--status")
	if code != 0 || !strings.HasPrefix(out, testHost+": full-access, 30 days left\nserver "+fake.URL+", scopes orchestration:read orchestration:operate settings:write source-control:write, expires ") {
		t.Fatalf("status %d %q %q", code, out, errs)
	}
}

func TestT3LoginRemoteLoopbackProxy(t *testing.T) {
	_, fake := t3Setup(t)
	fake.Do(func(s *t3fake.Server) { s.Access = "full-access" })

	var revokedID string
	t3LoginRemote = func() bool { return true }
	t3OpenBrowser = func(u string) error {
		t.Errorf("remote session must not open browser (%q)", u)
		return nil
	}
	t3MintPairing = func(_ context.Context, _ *url.URL, _ string, _ time.Duration) (string, string, string) {
		return "/fake/t3", "pair-2", "REMOTECODE99"
	}
	t3RevokePair = func(_, id string) { revokedID = id }

	out, errs, code := login(t, func(startURL string, _ io.Writer) {
		// Reject DNS-rebound non-loopback Host headers before anything else.
		badReq, _ := http.NewRequest(http.MethodGet, startURL+"/.well-known/t3/environment", nil)
		badReq.Host = "evil.example"
		if resp, err := http.DefaultClient.Do(badReq); err != nil {
			t.Error(err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("non-loopback Host status %d, want 403", resp.StatusCode)
			}
		}
		// Non-authorize paths are proxied through to T3 when remote+loopback.
		if resp, err := http.Get(startURL + "/.well-known/t3/environment"); err != nil {
			t.Error(err)
		} else {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || !strings.Contains(string(b), `"env-fake"`) {
				t.Errorf("proxied env %d %q", resp.StatusCode, b)
			}
		}
		// Follows GET / -> 302 /oauth/mcp/authorize?... (proxied to fake) -> 302 /callback?...
		resp, err := http.Get(startURL)
		if err != nil {
			t.Error(err)
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "signed in to T3") {
			t.Errorf("callback %d %q", resp.StatusCode, b)
		}
	})
	if code != 0 {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if revokedID != "pair-2" {
		t.Errorf("revokedID %q, want pair-2", revokedID)
	}
	if strings.Contains(out, ":127.0.0.1:") {
		t.Errorf("remote tunnel should forward only the single callback/proxy port:\n%s", out)
	}
	for _, want := range []string{
		"ssh -N -L ", " " + testHost + "\n",
		"Open: http://localhost:",
		"Sign-in code (if asked): REMOTECODE99",
		"Choose: Full access, then Approve.",
		"signed in: " + testHost + ": full-access, 30 days left",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	tok, err := t3mcp.ReadToken(tokenPath())
	if err != nil || tok.Server != fake.URL || tok.Access != "full-access" {
		t.Fatalf("token %+v %v", tok, err)
	}
}

func TestT3LoginWithAPastedRedirect(t *testing.T) {
	_, fake := t3Setup(t)
	fake.Do(func(s *t3fake.Server) { s.Access = "full-access" })
	out, errs, code := login(t, func(startURL string, stdin io.Writer) {
		authURL, err := startLocation(startURL)
		if err != nil {
			t.Error(err)
			return
		}
		redirect, err := fake.AuthorizeRedirect(authURL)
		if err != nil {
			t.Error(err)
			return
		}
		io.WriteString(stdin, "not a redirect\n"+redirect+"\n")
	})
	if code != 0 {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	for _, want := range []string{
		"Open: http://localhost:",
		"Sign-in code (if asked): get one in T3 Code (Settings -> Sharing & access).",
		"Choose: Full access, then Approve.",
		"signed in: " + testHost + ": full-access, 30 days left",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// The browser reached T3 as localhost while bmesh asks 127.0.0.1: the code
// still exchanges, and the redirect lands on the listener.
func TestT3LoginOnTheListenerThroughAnotherOrigin(t *testing.T) {
	_, fake := t3Setup(t)
	fake.Do(func(s *t3fake.Server) { s.Access = "full-access" })
	out, errs, code := login(t, func(startURL string, _ io.Writer) {
		authURL, err := startLocation(startURL)
		if err != nil {
			t.Error(err)
			return
		}
		redirect, err := fake.AuthorizeRedirect(strings.Replace(authURL, "127.0.0.1", "localhost", 1))
		if err != nil {
			t.Error(err)
			return
		}
		resp, err := http.Get(redirect)
		if err != nil {
			t.Error(err)
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "signed in to T3") {
			t.Errorf("callback %d %q", resp.StatusCode, b)
		}
	})
	if code != 0 || !strings.Contains(out, "signed in: "+testHost+": full-access, 30 days left") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}

func TestT3ServerMatchesLocalAndFindCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("T3CODE_HOME", "")
	t.Setenv("PATH", "")

	rtDir := filepath.Join(home, ".t3", "userdata")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "server-runtime.json"), []byte(`{"port":3773}`), 0o600); err != nil {
		t.Fatal(err)
	}
	u3773, _ := url.Parse("http://127.0.0.1:3773")
	u3780, _ := url.Parse("http://127.0.0.1:3780")
	uRemote, _ := url.Parse("http://k16:3773")
	if !t3ServerMatchesLocal(u3773) {
		t.Error("expected 127.0.0.1:3773 to match server-runtime.json port 3773")
	}
	if t3ServerMatchesLocal(u3780) {
		t.Error("expected 127.0.0.1:3780 not to match server-runtime.json port 3773")
	}
	if t3ServerMatchesLocal(uRemote) {
		t.Error("expected remote server http://k16:3773 not to match local")
	}

	if got := findT3CLI(); got != "" {
		t.Errorf("findT3CLI with no binary = %q, want empty", got)
	}
	binDir := filepath.Join(home, ".t3", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "t3"
	if runtime.GOOS == "windows" {
		name = "t3.exe"
	}
	t3Path := filepath.Join(binDir, name)
	if err := os.WriteFile(t3Path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findT3CLI(); got != t3Path {
		t.Errorf("findT3CLI = %q, want %q", got, t3Path)
	}
}

func TestT3LoginBrowserOpenFallbackAndAutoMode(t *testing.T) {
	_, fake := t3Setup(t)
	fake.Do(func(s *t3fake.Server) { s.Access = "auto" })
	f, err := os.OpenFile(os.Getenv("BMESH_CONFIG"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("t3_runtime_mode = \"auto\"\n")
	f.Close()

	t3IsTTY = func(io.Writer) bool { return true }
	t3OpenBrowser = func(string) error { return errors.New("no browser") }

	out, errs, code := login(t, func(startURL string, _ io.Writer) {
		resp, err := http.Get(startURL)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	})
	if code != 0 {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	for _, want := range []string{"  Open: http://localhost:", "Choose: Auto, then Approve."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Opened in browser:") {
		t.Errorf("should fall back to Open: when browser launch fails:\n%s", out)
	}
}

func TestT3MintAndRevokePairingCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("T3CODE_HOME", filepath.Join(home, ".t3"))
	t.Setenv("PATH", "")

	logFile := filepath.Join(home, "t3.log")
	binDir := filepath.Join(home, ".t3", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"$@\" >> " + logFile + "\nif [ \"$3\" = \"create\" ]; then echo '{\"id\":\"pid-9\",\"credential\":\"PAIR99887766\"}'; fi\n"
	t3Path := filepath.Join(binDir, "t3")
	if err := os.WriteFile(t3Path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	su, _ := url.Parse("http://127.0.0.1:3773")
	bin, id, code := mintPairingCode(context.Background(), su, "bmesh (box)", 45*time.Second)
	if bin != t3Path || id != "pid-9" || code != "PAIR99887766" {
		t.Fatalf("mint = (%q, %q, %q)", bin, id, code)
	}
	revokePairingCode(bin, id)
	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"auth pairing create --ttl 45s --label bmesh (box) --json",
		"auth pairing revoke pid-9",
	} {
		if !strings.Contains(string(logged), want) {
			t.Errorf("t3 calls lack %q:\n%s", want, logged)
		}
	}
}

func TestT3LoginStatusWithoutASignIn(t *testing.T) {
	t3Setup(t)
	if _, errs, code := runCLI(t, nil, "t3", "login", "--status"); code != 3 || errs != "bmesh: no T3 sign-in on "+testHost+"; run bmesh t3 login\n" {
		t.Fatalf("code %d err %q", code, errs)
	}
}

// A config that still sets a v1 key runs, saying once to delete it.
func TestV1KeysAreIgnoredOnce(t *testing.T) {
	setup(t)
	cfg := os.Getenv("BMESH_CONFIG")
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("[hosts]\nenabled = true\n")
	f.Close()
	out, errs, code := runCLI(t, nil, "status")
	line := "bmesh: [hosts] enabled is ignored by this bmesh; delete it from " + cfg + "\n"
	if code != 0 || strings.Count(errs, line) != 1 {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}
