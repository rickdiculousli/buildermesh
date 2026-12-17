package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp"
)

const t3Usage = "usage: bmesh t3 login [--server URL] [--callback-port 52299] [--timeout D] | bmesh t3 login --status"

// Hooks for tests so they never pop a browser or touch a live T3 CLI.
var (
	t3LoginRemote = isRemoteSession
	t3IsTTY       = isTTY
	t3OpenBrowser = openBrowser
	t3MintPairing = mintPairingCode
	t3RevokePair  = revokePairingCode
)

func (a *app) cmdT3(args []string) error {
	if len(args) == 0 || args[0] != "login" {
		return fail(exitUsage, t3Usage)
	}
	return a.cmdT3Login(args[1:])
}

// cmdT3Login signs bmesh in to the box's T3: it registers a public client,
// serves a short http://localhost:<port> entry point (opening it in the
// browser on a local desktop, or proxying a loopback T3 over a single SSH
// tunnel port on a remote/headless box), mints and revokes a one-time
// sign-in code when the local t3 CLI is available, exchanges the callback
// code with PKCE and writes the token beside the config.
func (a *app) cmdT3Login(args []string) error {
	fs := a.flags("t3 login")
	server := fs.String("server", "", "the T3 server (default [runner] t3_server)")
	port := fs.Int("callback-port", 52299, "the local port the browser is sent back to")
	timeout := fs.Duration("timeout", time.Hour, "how long to wait for the approval")
	status := fs.Bool("status", false, "print the sign-in: box, access, days left, server and scopes")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fail(exitUsage, t3Usage)
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	host, path := a.cfg.BoxName(), a.cfg.T3TokenPath()
	if *status {
		tok, err := t3mcp.ReadToken(path)
		if errors.Is(err, t3mcp.ErrNoToken) {
			return fail(exitRefused, "no T3 sign-in on %s; run bmesh t3 login", host)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s: %s, %s\n", host, tok.Access, daysLeft(tok, time.Now()))
		fmt.Fprintf(a.stdout, "server %s, scopes %s, expires %s\n", tok.Server, strings.Join(tok.Scopes, " "), tok.ExpiresAt.UTC().Format(time.RFC3339))
		if tok.DaysLeft(time.Now()) == 0 {
			return fail(exitRefused, "T3 sign-in missing or expired; run bmesh t3 login")
		}
		return nil
	}
	if *server == "" {
		*server = a.cfg.Runner.T3Server
	}
	*server = strings.TrimRight(*server, "/")
	su, err := url.Parse(*server)
	if err != nil || (su.Scheme != "http" && su.Scheme != "https") || su.Host == "" {
		return fail(exitUsage, "--server %q: want a URL like http://127.0.0.1:3773", *server)
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(sigCtx, *timeout)
	defer cancel()
	md, err := t3mcp.Discover(ctx, nil, *server)
	if err != nil {
		return err
	}
	// Listen first, so the redirect URI names the port really held.
	lns, err := listenCallback(*port)
	if err != nil {
		return err
	}
	defer func() {
		for _, l := range lns {
			l.Close()
		}
	}()
	*port = lns[0].Addr().(*net.TCPAddr).Port
	startURL := fmt.Sprintf("http://localhost:%d", *port)
	redirect := startURL + "/callback"
	clientID, err := t3mcp.Register(ctx, nil, md, "bmesh ("+host+")", redirect)
	if err != nil {
		return err
	}
	pkce, err := t3mcp.NewPKCE()
	if err != nil {
		return err
	}
	state, err := t3mcp.NewState()
	if err != nil {
		return err
	}
	authorizeURL := t3mcp.AuthorizeURL(md, clientID, redirect, state, pkce)
	loopback := isLoopbackURL(su)
	remote := t3LoginRemote()
	useProxy := remote && loopback

	var proxy *httputil.ReverseProxy
	proxyAuthorizePath := ""
	if useProxy {
		proxy = httputil.NewSingleHostReverseProxy(&url.URL{Scheme: su.Scheme, Host: su.Host})
		proxy.ErrorLog = log.New(io.Discard, "", 0)
		if au, err := url.Parse(authorizeURL); err == nil && au.Scheme == su.Scheme && au.Host == su.Host {
			proxyAuthorizePath = au.RequestURI()
		}
	}

	type redirectMsg struct {
		raw   string
		reply chan error
	}
	got := make(chan redirectMsg)
	done := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.RawQuery == "":
			w.Header().Set("Cache-Control", "no-store")
			target := authorizeURL
			if useProxy && proxyAuthorizePath != "" {
				target = proxyAuthorizePath
			}
			http.Redirect(w, r, target, http.StatusFound)
		case r.URL.Path == "/callback":
			m := redirectMsg{raw: redirect + "?" + r.URL.RawQuery, reply: make(chan error, 1)}
			select {
			case got <- m:
			case <-done:
				http.Error(w, "bmesh: sign-in ended", http.StatusServiceUnavailable)
				return
			case <-r.Context().Done():
				return
			}
			if err := <-m.reply; err != nil {
				http.Error(w, "bmesh: "+err.Error(), http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, "bmesh on %s is signed in to T3. You can close this page.\n", host)
		default:
			if proxy != nil {
				proxy.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		}
	})
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: auth.HostAllowlistMiddleware(nil, handler)}
	for _, l := range lns {
		go srv.Serve(l)
	}
	defer func() {
		// Let the callback page say how it went before the listener goes.
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	// Runs before srv.Shutdown (LIFO), unblocking any in-flight /callback.
	defer close(done)

	t3Bin, pairID, pairCode := t3MintPairing(ctx, su, "bmesh ("+host+")", *timeout)
	if pairID != "" {
		defer t3RevokePair(t3Bin, pairID)
	}
	if ctx.Err() != nil {
		stop()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(exitTimeout, "no sign-in within %s", *timeout)
		}
		return fail(exitError, "sign-in cancelled")
	}

	mode := a.cfg.Runner.T3Runtime
	level := "Auto"
	if mode == "full-access" {
		level = "Full access"
	}
	codeLine := "get one in T3 Code (Settings -> Sharing & access)."
	if pairCode != "" {
		codeLine = pairCode
	}
	switch {
	case !remote:
		openLine := "Open: " + startURL
		if t3IsTTY(a.stdout) && t3OpenBrowser(startURL) == nil {
			openLine = "Opened in browser: " + startURL
		}
		fmt.Fprintf(a.stdout, `Sign bmesh on %s in to T3 (%s).

  %s
  Sign-in code (if asked): %s
  Choose: %s, then Approve.

Waiting for approval (or paste the callback URL here)...
`, host, *server, openLine, codeLine, level)
	case loopback:
		fmt.Fprintf(a.stdout, `Sign bmesh on %s in to T3 (%s).

  1. From a machine with a browser, open a tunnel:
       ssh -N -L %d:localhost:%d %s
  2. Open: %s
  3. Sign-in code (if asked): %s
  4. Choose: %s, then Approve.

Waiting for approval on localhost:%d (or paste the callback URL here)...
`, host, *server, *port, *port, host, startURL, codeLine, level, *port)
	default:
		fmt.Fprintf(a.stdout, `Sign bmesh on %s in to T3 (%s).

  1. Open in a browser:
       %s
  2. Sign-in code (if asked): %s
  3. Choose: %s, then Approve.
  4. Paste the callback URL it ends on here (or tunnel first: ssh -N -L %d:localhost:%d %s).

Waiting for approval (or paste the callback URL here)...
`, host, *server, authorizeURL, codeLine, level, *port, *port, host)
	}

	go func() {
		sc := bufio.NewScanner(a.stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			m := redirectMsg{raw: line, reply: make(chan error, 1)}
			select {
			case got <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		var m redirectMsg
		select {
		case m = <-got:
		case <-ctx.Done():
			stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fail(exitTimeout, "no sign-in within %s", *timeout)
			}
			return fail(exitError, "sign-in cancelled")
		}
		code, iss, err := t3mcp.ParseRedirect(m.raw, state)
		if err != nil {
			m.reply <- err
			if errors.Is(err, t3mcp.ErrRefused) {
				stop()
				return err
			}
			fmt.Fprintf(a.stderr, "bmesh: %s; still waiting\n", err)
			continue
		}
		tok, err := t3mcp.Exchange(ctx, nil, md, *server, clientID, redirect, code, pkce.Verifier, iss, time.Now())
		if err == nil {
			err = t3mcp.WriteToken(path, tok)
		}
		m.reply <- err
		stop()
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "signed in: %s: %s, %s (token in %s)\n", host, tok.Access, daysLeft(tok, time.Now()), path)
		if t3mcp.RuntimeRank(tok.Access) < t3mcp.RuntimeRank(mode) {
			return fail(exitRefused, "this sign-in allows %s, below [runner] t3_runtime_mode %s: leads won't start; run bmesh t3 login and approve %s",
				tok.Access, mode, mode)
		}
		return nil
	}
}

func isLoopbackURL(u *url.URL) bool {
	h := strings.TrimSuffix(u.Hostname(), ".")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func serverPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func isRemoteSession() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		return true
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
	}
	return false
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func openBrowser(u string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name, args = "open", []string{u}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", u}
	default:
		name, args = "xdg-open", []string{u}
	}
	bin, err := exec.LookPath(name)
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// findT3CLI locates the t3 CLI: PATH first, then $T3CODE_HOME/bin (or
// ~/.t3/bin, where macOS Desktop writes it without adding to PATH) and
// ~/.local/bin.
func findT3CLI() string {
	if p, err := exec.LookPath("t3"); err == nil {
		return p
	}
	names := []string{"t3"}
	if runtime.GOOS == "windows" {
		names = []string{"t3.exe", "t3.cmd"}
	}
	var dirs []string
	if t3Home := os.Getenv("T3CODE_HOME"); t3Home != "" {
		dirs = append(dirs, filepath.Join(t3Home, "bin"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".t3", "bin"), filepath.Join(home, ".local", "bin"))
	}
	for _, dir := range dirs {
		for _, name := range names {
			p := filepath.Join(dir, name)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				if runtime.GOOS == "windows" || fi.Mode()&0o111 != 0 {
					return p
				}
			}
		}
	}
	return ""
}

// t3ServerMatchesLocal reports whether su is the T3 instance the local t3 CLI
// targets, avoiding minting a code against the wrong port (e.g. a scratch T3).
func t3ServerMatchesLocal(su *url.URL) bool {
	if !isLoopbackURL(su) {
		return false
	}
	t3Home := os.Getenv("T3CODE_HOME")
	if t3Home == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return true
		}
		t3Home = filepath.Join(home, ".t3")
	}
	b, err := os.ReadFile(filepath.Join(t3Home, "userdata", "server-runtime.json"))
	if err != nil {
		return true
	}
	var rt struct {
		Port int `json:"port"`
	}
	if json.Unmarshal(b, &rt) != nil || rt.Port <= 0 {
		return true
	}
	return strconv.Itoa(rt.Port) == serverPort(su)
}

func mintPairingCode(ctx context.Context, su *url.URL, label string, ttl time.Duration) (bin, id, code string) {
	if !t3ServerMatchesLocal(su) {
		return "", "", ""
	}
	bin = findT3CLI()
	if bin == "" {
		return "", "", ""
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ttlStr := "10m"
	if ttl > 0 && ttl < 10*time.Minute {
		secs := int(ttl.Seconds())
		if secs < 1 {
			secs = 1
		}
		ttlStr = fmt.Sprintf("%ds", secs)
	}
	out, err := exec.CommandContext(cctx, bin, "auth", "pairing", "create", "--ttl", ttlStr, "--label", label, "--json").Output()
	if err != nil {
		return "", "", ""
	}
	var res struct {
		ID         string `json:"id"`
		Credential string `json:"credential"`
	}
	if json.Unmarshal(out, &res) != nil || res.Credential == "" {
		return "", "", ""
	}
	return bin, res.ID, res.Credential
}

func revokePairingCode(bin, id string) {
	if bin == "" || id == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = exec.CommandContext(rctx, bin, "auth", "pairing", "revoke", id).Run()
}

// listenCallback listens on port on 127.0.0.1 and, when it can, [::1]:
// localhost may resolve to either at the end of a tunnel.
func listenCallback(port int) ([]net.Listener, error) {
	l4, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("callback listener: %w (another login running? pick --callback-port)", err)
	}
	lns := []net.Listener{l4}
	p := l4.Addr().(*net.TCPAddr).Port
	if l6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(p))); err == nil {
		lns = append(lns, l6)
	}
	return lns, nil
}

// daysLeft is "N days left", "1 day left" or "expired".
func daysLeft(t t3mcp.Token, now time.Time) string {
	switch n := t.DaysLeft(now); n {
	case 0:
		return "expired"
	case 1:
		return "1 day left"
	default:
		return fmt.Sprintf("%d days left", n)
	}
}
