package auth

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type testBox struct {
	name string
	role string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newBox(t *testing.T, name, role string) testBox {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return testBox{name, role, pub, priv}
}

func keysOf(boxes ...testBox) BoxKeys {
	return BoxKeysFunc(func(name string) (ed25519.PublicKey, string, bool) {
		for _, b := range boxes {
			if b.name == name {
				return b.pub, b.role, true
			}
		}
		return nil, "", false
	})
}

var t0 = time.Unix(1_800_000_000, 0)

func signed(t *testing.T, b testBox, method, target string, body []byte, at time.Time) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	if err := SignRequest(r, b.name, b.priv, body, at); err != nil {
		t.Fatal(err)
	}
	return r
}

func verifierAt(keys BoxKeys, now time.Time) *Verifier {
	v := NewVerifier(keys)
	v.Now = func() time.Time { return now }
	return v
}

func TestVerifyAcceptsSignedRequest(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	v := verifierAt(keysOf(k16), t0)
	body := []byte(`{"state":"working"}`)
	p, err := v.Verify(signed(t, k16, "POST", "/v1/nodes/a?x=1", body, t0.Add(-90*time.Second)), body)
	if err != nil {
		t.Fatal(err)
	}
	if p != (Principal{Kind: KindBox, Box: "k16", BoxRole: BoxWorker}) {
		t.Fatalf("principal %+v", p)
	}
}

func TestVerifyRefusesTampering(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	mac := newBox(t, "mac", BoxAdmin)
	body := []byte(`{"state":"working"}`)
	cases := map[string]func(r *http.Request) (*http.Request, []byte){
		"body": func(r *http.Request) (*http.Request, []byte) { return r, []byte(`{"state":"done"}`) },
		"path": func(r *http.Request) (*http.Request, []byte) {
			r.URL.Path = "/v1/nodes/b"
			return r, body
		},
		"query": func(r *http.Request) (*http.Request, []byte) {
			r.URL.RawQuery = "x=2"
			return r, body
		},
		"method": func(r *http.Request) (*http.Request, []byte) {
			r.Method = "DELETE"
			return r, body
		},
		"box claims another box's name": func(r *http.Request) (*http.Request, []byte) {
			r.Header.Set(HeaderBox, "mac")
			return r, body
		},
		"unknown box": func(r *http.Request) (*http.Request, []byte) {
			r.Header.Set(HeaderBox, "evil")
			return r, body
		},
		"nonce": func(r *http.Request) (*http.Request, []byte) {
			r.Header.Set(HeaderNonce, "00000000000000000000000000000000")
			return r, body
		},
		"timestamp within skew": func(r *http.Request) (*http.Request, []byte) {
			r.Header.Set(HeaderTimestamp, "1800000001")
			return r, body
		},
		"no signature": func(r *http.Request) (*http.Request, []byte) {
			r.Header.Del(HeaderSignature)
			return r, body
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := verifierAt(keysOf(k16, mac), t0)
			r, b := tamper(signed(t, k16, "POST", "/v1/nodes/a?x=1", body, t0))
			if _, err := v.Verify(r, b); !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("got %v, want unauthenticated", err)
			}
		})
	}
}

func TestVerifyRefusesStaleAndFutureTimestamps(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	for _, d := range []time.Duration{-121 * time.Second, 121 * time.Second, -time.Hour} {
		v := verifierAt(keysOf(k16), t0)
		if _, err := v.Verify(signed(t, k16, "GET", "/v1/boxes", nil, t0.Add(d)), nil); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("offset %s: got %v, want unauthenticated", d, err)
		}
	}
}

func TestVerifyRefusesReplay(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	v := verifierAt(keysOf(k16), t0)
	r := signed(t, k16, "POST", "/v1/events", []byte("x"), t0)
	if _, err := v.Verify(r, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(r, []byte("x")); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("replay: got %v", err)
	}
}

func TestReplayCacheForgetsPastSkewAndRefusesWhenFull(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	now := t0
	v := NewVerifier(keysOf(k16))
	v.Now = func() time.Time { return now }
	v.MaxNonces = 2
	for range 2 {
		if _, err := v.Verify(signed(t, k16, "GET", "/v1/boxes", nil, now), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := v.Verify(signed(t, k16, "GET", "/v1/boxes", nil, now), nil); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("full cache: got %v", err)
	}
	now = now.Add(DefaultSkew + 2*time.Second)
	if _, err := v.Verify(signed(t, k16, "GET", "/v1/boxes", nil, now), nil); err != nil {
		t.Fatalf("after the window: %v", err)
	}
	v.mu.Lock()
	n := len(v.seen)
	v.mu.Unlock()
	if n != 1 {
		t.Fatalf("cache holds %d nonces, want 1", n)
	}
}

func TestVerifyConcurrentReplayAcceptsOnce(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	v := verifierAt(keysOf(k16), t0)
	r := signed(t, k16, "GET", "/v1/boxes", nil, t0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 32 {
		wg.Go(func() {
			rr := r.Clone(r.Context())
			if _, err := v.Verify(rr, nil); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d of 32 copies accepted, want 1", ok)
	}
}

func TestLocalToken(t *testing.T) {
	t.Parallel()
	secret, err := NewLocalToken()
	if err != nil {
		t.Fatal(err)
	}
	req := func(remote, tok string) *http.Request {
		r := httptest.NewRequest("GET", "/v1/status", nil)
		r.RemoteAddr = remote
		if tok != "" {
			r.Header.Set(HeaderLocalToken, tok)
		}
		return r
	}
	p, err := VerifyLocalToken(req("127.0.0.1:5000", secret), secret, "mac", BoxAdmin)
	if err != nil || p != (Principal{Kind: KindBox, Box: "mac", BoxRole: BoxAdmin}) {
		t.Fatalf("loopback: %+v %v", p, err)
	}
	if _, err := VerifyLocalToken(req("[::1]:5000", secret), secret, "mac", BoxAdmin); err != nil {
		t.Fatalf("::1: %v", err)
	}
	for name, r := range map[string]*http.Request{
		"wrong token":  req("127.0.0.1:5000", secret+"0"),
		"no token":     req("127.0.0.1:5000", ""),
		"remote addr":  req("100.64.1.2:5000", secret),
		"lan addr":     req("192.168.1.5:5000", secret),
		"mapped lan":   req("[::ffff:192.168.1.5]:5000", secret),
		"garbage addr": req("nope", secret),
	} {
		if _, err := VerifyLocalToken(r, secret, "mac", BoxAdmin); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if _, err := VerifyLocalToken(req("127.0.0.1:5000", ""), "", "mac", BoxAdmin); err == nil {
		t.Error("an empty configured secret accepted an empty token")
	}
}
