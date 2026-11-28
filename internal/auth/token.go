package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// TagNodeToken is the first field of a node token's signed bytes.
const TagNodeToken = "bmesh/node-token/v2"

// tokenPrefix starts every node token, so one is recognisable in a log.
const tokenPrefix = "bmt2."

// MaxTokenTTL is the longest a node token may live; the daemon mints a new
// one for a session that outlives it.
const MaxTokenTTL = 24 * time.Hour

// tokenSkew is how far IssuedAt may sit ahead of the verifier's clock.
const tokenSkew = DefaultSkew

// Claims is what a node token grants: a session on Box running as node
// NodePath with role Role, from IssuedAt until ExpiresAt.
type Claims struct {
	Box       string
	NodePath  string
	Role      string
	IssuedAt  time.Time
	ExpiresAt time.Time
	TokenID   string // filled by MintNodeToken when empty
}

// wireClaims is Claims as the token carries it: times in unix seconds.
type wireClaims struct {
	Box      string `json:"box"`
	NodePath string `json:"node"`
	Role     string `json:"role"`
	Iat      int64  `json:"iat"`
	Exp      int64  `json:"exp"`
	TokenID  string `json:"jti"`
}

var b64 = base64.RawURLEncoding

func tokenBytes(payload []byte) []byte {
	var e enc
	e.str(TagNodeToken)
	e.str(string(payload))
	return e.b
}

// MintNodeToken signs c with Box's own key (priv), filling TokenID when it
// is empty. The token is "bmt2.<payload>.<signature>", both base64url.
// Signing with the box key means a box can only mint tokens for itself:
// the verifier checks the signature against the key of c.Box.
func MintNodeToken(priv ed25519.PrivateKey, c Claims) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("mint node token: bad private key")
	}
	if c.TokenID == "" {
		id := make([]byte, 16)
		if _, err := rand.Read(id); err != nil {
			return "", err
		}
		c.TokenID = hex.EncodeToString(id)
	}
	if err := c.check(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(wireClaims{c.Box, c.NodePath, c.Role, c.IssuedAt.Unix(), c.ExpiresAt.Unix(), c.TokenID})
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(priv, tokenBytes(payload))
	return tokenPrefix + b64.EncodeToString(payload) + "." + b64.EncodeToString(sig), nil
}

func (c Claims) check() error {
	switch {
	case c.Box == "" || c.NodePath == "" || c.TokenID == "":
		return unauth("node token: empty claim")
	case !ValidNodePath(c.NodePath):
		return unauth("node token: node path %q", c.NodePath)
	case !validNodeRole(c.Role):
		return unauth("node token: role %q", c.Role)
	case !c.ExpiresAt.After(c.IssuedAt):
		return unauth("node token: expires before it is issued")
	case c.ExpiresAt.Sub(c.IssuedAt) > MaxTokenTTL:
		return unauth("node token: lives longer than %s", MaxTokenTTL)
	}
	return nil
}

// VerifyNodeToken checks token's signature against its box's key in keys,
// its claims and that now lies in [IssuedAt-skew, ExpiresAt), and returns
// the node it speaks for.
func VerifyNodeToken(token string, keys BoxKeys, now time.Time) (Principal, error) {
	rest, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok {
		return Principal{}, unauth("not a node token")
	}
	p64, s64, ok := strings.Cut(rest, ".")
	if !ok {
		return Principal{}, unauth("malformed node token")
	}
	payload, err := b64.DecodeString(p64)
	if err != nil {
		return Principal{}, unauth("malformed node token payload")
	}
	sig, err := b64.DecodeString(s64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Principal{}, unauth("malformed node token signature")
	}
	var w wireClaims
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil || dec.More() {
		return Principal{}, unauth("malformed node token claims")
	}
	if keys == nil {
		return Principal{}, unauth("no box keys")
	}
	pub, boxRole, ok := keys.LookupPubKey(w.Box)
	if !ok || len(pub) != ed25519.PublicKeySize || !validBoxRole(boxRole) {
		return Principal{}, unauth("node token for unknown box %q", w.Box)
	}
	if !ed25519.Verify(pub, tokenBytes(payload), sig) {
		return Principal{}, unauth("bad node token signature")
	}
	c := Claims{w.Box, w.NodePath, w.Role, time.Unix(w.Iat, 0), time.Unix(w.Exp, 0), w.TokenID}
	if err := c.check(); err != nil {
		return Principal{}, err
	}
	if now.Before(c.IssuedAt.Add(-tokenSkew)) {
		return Principal{}, unauth("node token issued in the future")
	}
	if !now.Before(c.ExpiresAt) {
		return Principal{}, unauth("node token expired")
	}
	return Principal{Kind: KindNode, Box: c.Box, BoxRole: boxRole, NodePath: c.NodePath, NodeRole: c.Role, TokenID: c.TokenID, ExpiresAt: c.ExpiresAt}, nil
}
