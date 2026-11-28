package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateBindAddr(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{
		"127.0.0.1:3774", "127.0.0.2:3774", "[::1]:3774", "localhost:3774", "LOCALHOST:0",
		"100.64.0.1:3774", "100.127.255.254:3774", "[fd7a:115c:a1e0::1]:3774", "[::ffff:127.0.0.1]:3774",
	} {
		if err := ValidateBindAddr(addr, false); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{
		"0.0.0.0:3774", "[::]:3774", ":3774", "192.168.1.10:3774", "10.0.0.5:3774", "8.8.8.8:3774",
		"100.128.0.1:3774", "[fd7a:115c:a1e1::1]:3774", "[fe80::1%en0]:3774", "k16.tailnet.ts.net:3774",
		"[::ffff:192.168.1.10]:3774",
	} {
		if err := ValidateBindAddr(addr, false); err == nil {
			t.Errorf("%s: plain HTTP allowed", addr)
		}
		if err := ValidateBindAddr(addr, true); err != nil {
			t.Errorf("%s with TLS: %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1", "127.0.0.1:99999", "127.0.0.1:http", ""} {
		if err := ValidateBindAddr(addr, true); err == nil {
			t.Errorf("%q: malformed address allowed", addr)
		}
	}
}

func TestHostAllowlistMiddleware(t *testing.T) {
	t.Parallel()
	h := HostAllowlistMiddleware([]string{"100.64.1.2:3774", "K16.tailnet.ts.net", "[fd7a:115c:a1e0::2]"},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	cases := map[string]int{
		"127.0.0.1:3774":                 http.StatusOK,
		"localhost":                      http.StatusOK,
		"LocalHost:3774":                 http.StatusOK,
		"localhost.:3774":                http.StatusOK,
		"[::1]:3774":                     http.StatusOK,
		"[0:0:0:0:0:0:0:1]:3774":         http.StatusOK,
		"100.64.1.2":                     http.StatusOK,
		"100.64.1.2:9":                   http.StatusOK,
		"k16.tailnet.ts.net:3774":        http.StatusOK,
		"[fd7a:115c:a1e0::2]:3774":       http.StatusOK,
		"evil.com:3774":                  http.StatusForbidden,
		"evil.com":                       http.StatusForbidden,
		"localhost.evil.com":             http.StatusForbidden,
		"127.0.0.1.evil.com:3774":        http.StatusForbidden,
		"100.64.1.3:3774":                http.StatusForbidden,
		"":                               http.StatusForbidden,
		"[evil.com]:3774":                http.StatusForbidden,
		"k16.tailnet.ts.net.evil.com:80": http.StatusForbidden,
	}
	for host, code := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Errorf("Host %q: got %d, want %d", host, w.Code, code)
		}
	}
}
