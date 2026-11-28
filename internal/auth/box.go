// Package auth is v2's security boundary, free of any transport: per-box
// Ed25519 request signing, scoped node capability tokens, the policy the
// hub applies to every write, the one-time invite handshake, and the bind
// and Host-header guards for the HTTP listener.
package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// The headers a signed box request carries.
const (
	HeaderBox        = "X-Bmesh-Box"
	HeaderTimestamp  = "X-Bmesh-Timestamp"
	HeaderNonce      = "X-Bmesh-Nonce"
	HeaderSignature  = "X-Bmesh-Signature"
	HeaderLocalToken = "X-Bmesh-Local-Token"
)

// TagBoxRequest is the first field of a signed box request's bytes.
const TagBoxRequest = "bmesh/http-box/v2"

// DefaultSkew is how far a request's timestamp may sit from the hub's clock.
const DefaultSkew = 2 * time.Minute

// DefaultMaxNonces caps the replay cache; once full of live nonces, new
// requests are refused rather than letting an old nonce fall out.
const DefaultMaxNonces = 1 << 17

// ErrUnauthenticated is what every failed proof of identity wraps.
var ErrUnauthenticated = errors.New("unauthenticated")

func unauth(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnauthenticated, fmt.Sprintf(format, a...))
}

// enc builds the bytes that are signed or MACed: each field is a 4-byte
// big-endian length then its bytes, so no two field lists encode alike.
type enc struct{ b []byte }

func (e *enc) str(s string) {
	e.b = binary.BigEndian.AppendUint32(e.b, uint32(len(s)))
	e.b = append(e.b, s...)
}

func (e *enc) int(n int64) { e.str(strconv.FormatInt(n, 10)) }

func requestBytes(method, pathWithQuery, bodySHA256Hex string, ts int64, nonceHex string) []byte {
	var e enc
	e.str(TagBoxRequest)
	e.str(method)
	e.str(pathWithQuery)
	e.str(bodySHA256Hex)
	e.int(ts)
	e.str(nonceHex)
	return e.b
}

func bodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// SignRequest sets the box headers on req, signing its method, its path
// with query (req.URL.RequestURI()), the SHA-256 of body, now and a fresh
// nonce. body must be the bytes req sends; SignRequest doesn't touch
// req.Body.
func SignRequest(req *http.Request, box string, priv ed25519.PrivateKey, body []byte, now time.Time) error {
	if box == "" {
		return errors.New("sign request: empty box name")
	}
	if len(priv) != ed25519.PrivateKeySize {
		return errors.New("sign request: bad private key")
	}
	n := make([]byte, 16)
	if _, err := rand.Read(n); err != nil {
		return err
	}
	nonce := hex.EncodeToString(n)
	ts := now.Unix()
	sig := ed25519.Sign(priv, requestBytes(req.Method, req.URL.RequestURI(), bodyHash(body), ts, nonce))
	req.Header.Set(HeaderBox, box)
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	return nil
}

// BoxKeys finds a box's public key and role ("admin", "worker", "secure");
// ok is false for a box that isn't on the mesh.
type BoxKeys interface {
	LookupPubKey(box string) (pub ed25519.PublicKey, role string, ok bool)
}

// BoxKeysFunc adapts a function to BoxKeys.
type BoxKeysFunc func(box string) (ed25519.PublicKey, string, bool)

// LookupPubKey calls f.
func (f BoxKeysFunc) LookupPubKey(box string) (ed25519.PublicKey, string, bool) { return f(box) }

// Verifier checks signed box requests. Its zero value isn't usable; make
// one with NewVerifier. It is safe for concurrent use.
type Verifier struct {
	Keys BoxKeys
	// ApprovalKey, when set, is a box's approval key (the human's, kept
	// apart from the daemon's): a request it signs verifies as Approved.
	ApprovalKey func(box string) (ed25519.PublicKey, bool)
	Skew        time.Duration    // default DefaultSkew
	MaxNonces   int              // default DefaultMaxNonces
	Now         func() time.Time // default time.Now

	mu        sync.Mutex
	seen      map[string]int64 // box + "/" + nonce -> unix second it may be forgotten after
	lastPrune int64
}

// NewVerifier is a Verifier over keys with the defaults.
func NewVerifier(keys BoxKeys) *Verifier {
	return &Verifier{Keys: keys}
}

func (v *Verifier) skew() time.Duration {
	if v.Skew > 0 {
		return v.Skew
	}
	return DefaultSkew
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Verify checks r's box headers against body (the bytes read from r.Body)
// and returns the box as a Principal, Approved when the box's approval key
// signed it rather than its daemon key. It refuses an unknown box, a
// timestamp more than Skew from now, a bad signature and a nonce already
// seen from that box. A nonce is remembered only once its signature
// verifies, so forged requests can't fill the cache.
func (v *Verifier) Verify(r *http.Request, body []byte) (Principal, error) {
	box := r.Header.Get(HeaderBox)
	tsStr := r.Header.Get(HeaderTimestamp)
	nonce := r.Header.Get(HeaderNonce)
	sigHex := r.Header.Get(HeaderSignature)
	if box == "" || tsStr == "" || nonce == "" || sigHex == "" {
		return Principal{}, unauth("missing box signature headers")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return Principal{}, unauth("bad timestamp %q", tsStr)
	}
	if nb, err := hex.DecodeString(nonce); err != nil || len(nb) != 16 || hex.EncodeToString(nb) != nonce {
		return Principal{}, unauth("bad nonce")
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Principal{}, unauth("bad signature encoding")
	}
	if v.Keys == nil {
		return Principal{}, unauth("no box keys")
	}
	pub, role, ok := v.Keys.LookupPubKey(box)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return Principal{}, unauth("unknown box %q", box)
	}
	if !validBoxRole(role) {
		return Principal{}, unauth("box %q has role %q", box, role)
	}
	now := v.now().Unix()
	skew := int64(v.skew() / time.Second)
	if ts < now-skew || ts > now+skew {
		return Principal{}, unauth("timestamp %d outside ±%ds of %d", ts, skew, now)
	}
	msg := requestBytes(r.Method, r.URL.RequestURI(), bodyHash(body), ts, nonce)
	approved := false
	if !ed25519.Verify(pub, msg, sig) {
		if v.ApprovalKey != nil {
			ak, ok := v.ApprovalKey(box)
			approved = ok && len(ak) == ed25519.PublicKeySize && ed25519.Verify(ak, msg, sig)
		}
		if !approved {
			return Principal{}, unauth("bad signature from box %q", box)
		}
	}
	if err := v.remember(box+"/"+nonce, ts+skew, now); err != nil {
		return Principal{}, err
	}
	return Principal{Kind: KindBox, Box: box, BoxRole: role, Approved: approved}, nil
}

// remember records key until forget, refusing a key already held.
func (v *Verifier) remember(key string, forget, now int64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = map[string]int64{}
	}
	limit := v.MaxNonces
	if limit <= 0 {
		limit = DefaultMaxNonces
	}
	// Prune about once a second, and whenever the cache is full.
	if now != v.lastPrune || len(v.seen) >= limit {
		for k, f := range v.seen {
			if f < now {
				delete(v.seen, k)
			}
		}
		v.lastPrune = now
	}
	if _, dup := v.seen[key]; dup {
		return unauth("replayed nonce")
	}
	if len(v.seen) >= limit {
		return unauth("replay cache full")
	}
	v.seen[key] = forget
	return nil
}

// NewLocalToken is a fresh daemon secret for single-box mode: 32 random
// bytes in hex, which the daemon writes 0600.
func NewLocalToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// VerifyLocalToken accepts r as box (of role boxRole) when it comes from a
// loopback address and its X-Bmesh-Local-Token equals secret.
func VerifyLocalToken(r *http.Request, secret, box, boxRole string) (Principal, error) {
	if secret == "" || box == "" || !validBoxRole(boxRole) {
		return Principal{}, unauth("local token not configured")
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return Principal{}, unauth("local token from non-loopback address %q", r.RemoteAddr)
	}
	got := sha256.Sum256([]byte(r.Header.Get(HeaderLocalToken)))
	want := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		return Principal{}, unauth("bad local token")
	}
	return Principal{Kind: KindBox, Box: box, BoxRole: boxRole}, nil
}
