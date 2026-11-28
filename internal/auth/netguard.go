package auth

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

// Tailscale's address ranges: IPv4 CGNAT and its IPv6 ULA.
var tailnet = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

// ValidateBindAddr checks a listen address "host:port". Without TLS the
// host must be loopback ("localhost", 127.0.0.0/8, ::1) or a Tailscale
// address; a wildcard, a LAN or public address, or a hostname other than
// localhost needs TLS.
func ValidateBindAddr(addr string, tlsEnabled bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bind %q: want host:port: %w", addr, err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("bind %q: bad port", addr)
	}
	if tlsEnabled {
		return nil
	}
	if host == "" {
		return fmt.Errorf("bind %q: listens on every interface; give a loopback or Tailscale address, or enable TLS", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("bind %q: plain HTTP needs a loopback or Tailscale IP, not a hostname; or enable TLS", addr)
	}
	ip = ip.Unmap()
	if ip.Zone() == "" && (ip.IsLoopback() || inTailnet(ip)) {
		return nil
	}
	return fmt.Errorf("bind %q: plain HTTP only on loopback or Tailscale addresses; enable TLS to listen here", addr)
}

func inTailnet(ip netip.Addr) bool {
	for _, p := range tailnet {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// canonHost is a Host header or configured host without its port or IPv6
// brackets, lower case, without a trailing dot, an IP in its canonical form.
func canonHost(h string) (string, error) {
	h = strings.TrimSpace(h)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if h == "" || strings.ContainsAny(h, "[]/ ") {
		return "", errors.New("bad host")
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().String(), nil
	}
	return h, nil
}

// HostAllowlistMiddleware refuses with 403 any request whose Host is not a
// loopback name (localhost, 127.0.0.1, ::1) or one of allowedHosts (ports
// ignored, case-insensitive), so a DNS-rebound page can't reach next.
func HostAllowlistMiddleware(allowedHosts []string, next http.Handler) http.Handler {
	allowed := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	for _, a := range allowedHosts {
		if h, err := canonHost(a); err == nil {
			allowed[h] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, err := canonHost(r.Host)
		if err != nil || !allowed[h] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
