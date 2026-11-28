package auth

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The invite's refusals.
var (
	ErrInviteExpired = errors.New("invite expired")
	ErrInviteUsed    = errors.New("invite already used")
	ErrInviteBurned  = errors.New("invite burned after 3 bad requests")
	ErrBadMAC        = errors.New("join request MAC does not verify")
)

// MaxBadJoins is how many join requests failing the MAC burn an invite.
const MaxBadJoins = 3

const (
	infoJoinRequest = "bmesh join request v2"
	infoJoinReply   = "bmesh join reply v2"
	tagJoinRequest  = "bmesh/join-request/v2"
	tagJoinReply    = "bmesh/join-reply/v2"
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// Invite is a one-time invite for one box, held only in the hub's memory
// while it waits. Its methods are safe for concurrent use.
type Invite struct {
	ID      string // 8 lowercase hex characters; not secret
	Secret  string // 128 random bits, base32 (upper case, no padding)
	Box     string // the box this invite is for
	Role    string // the role it joins with
	Expires time.Time

	mu   sync.Mutex
	bad  int
	used bool
}

// GenerateInvite is an invite for box, joining as role, good for ttl.
func GenerateInvite(box, role string, ttl time.Duration) (*Invite, error) {
	if !ValidBoxName(box) {
		return nil, fmt.Errorf("invite: %q is not a valid box name", box)
	}
	if !validBoxRole(role) {
		return nil, fmt.Errorf("invite: role %q, want admin, worker or secure", role)
	}
	if ttl <= 0 {
		return nil, errors.New("invite: ttl must be positive")
	}
	id := make([]byte, 4)
	secret := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return &Invite{
		ID:      hex.EncodeToString(id),
		Secret:  b32.EncodeToString(secret),
		Box:     box,
		Role:    role,
		Expires: time.Now().Add(ttl),
	}, nil
}

// ValidBoxName is whether name can name a box: 1-63 of a-z, 0-9 and '-',
// not starting with '-' and without "--".
func ValidBoxName(name string) bool {
	if name == "" || len(name) > 63 || name[0] == '-' || strings.Contains(name, "--") {
		return false
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// Code is what the operator hands the new box: "<id>-<secret>".
func (inv *Invite) Code() string { return inv.ID + "-" + inv.Secret }

// ParseInviteCode splits a code into its id and its secret bytes.
func ParseInviteCode(code string) (id string, secret []byte, err error) {
	id, s, ok := strings.Cut(strings.TrimSpace(code), "-")
	if b, err := hex.DecodeString(id); !ok || err != nil || len(b) != 4 || hex.EncodeToString(b) != id {
		return "", nil, errors.New("invite code: want <8 hex characters>-<secret>")
	}
	secret, err = b32.DecodeString(strings.ToUpper(s))
	if err != nil || len(secret) != 16 {
		return "", nil, errors.New("invite code: the secret is not 128 bits of base32")
	}
	return id, secret, nil
}

// joinKey is HKDF-SHA256(secret, salt=id, info), 32 bytes.
func joinKey(code, info string) ([]byte, error) {
	id, secret, err := ParseInviteCode(code)
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, secret, []byte(id), info, 32)
}

func macHex(key, b []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write(b)
	return hex.EncodeToString(m.Sum(nil))
}

func macOK(key, b []byte, got string) bool {
	g, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, key)
	m.Write(b)
	return hmac.Equal(m.Sum(nil), g)
}

// JoinRequest is what the new box sends: its name, its daemon's public key
// and optionally its approval key (the human's, in the Keychain), both
// hex, with a fresh salt the reply is bound to, MACed under the invite.
type JoinRequest struct {
	Box            string `json:"box"`
	PubKey         string `json:"pubkey"`
	ApprovalPubKey string `json:"approval_pubkey,omitempty"`
	Salt           string `json:"salt"`
	MAC            string `json:"mac"`
}

func (r JoinRequest) bytes() []byte {
	var e enc
	e.str(tagJoinRequest)
	e.str(r.Box)
	e.str(r.PubKey)
	e.str(r.ApprovalPubKey)
	e.str(r.Salt)
	return e.b
}

// JoinReply is the hub's answer: its own public key (hex) and an opaque
// payload for the new box, or an error; MACed and bound to the request's
// salt.
type JoinReply struct {
	HubKey  string `json:"hub_key"`
	Payload string `json:"payload"`
	Error   string `json:"error"`
	MAC     string `json:"mac"`
}

func (r JoinReply) bytes(reqSalt string) []byte {
	var e enc
	e.str(tagJoinReply)
	e.str(reqSalt)
	e.str(r.HubKey)
	e.str(r.Payload)
	e.str(r.Error)
	return e.b
}

// AuthenticateJoinRequest sets req's Salt and MAC under code; the caller
// sets Box, PubKey and any ApprovalPubKey.
func AuthenticateJoinRequest(code string, req *JoinRequest) error {
	key, err := joinKey(code, infoJoinRequest)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	req.Salt = hex.EncodeToString(salt)
	req.MAC = macHex(key, req.bytes())
	return nil
}

// VerifyJoinRequest checks req against inv at now. A request whose MAC
// fails counts against the invite and the MaxBadJoins-th burns it. One
// whose MAC verifies for an admin or secure invite but carries no
// approval key is refused and leaves the invite unused, for the box to
// join again with its key; any other uses it up, and is then refused
// unless it is for inv.Box with a well-formed Ed25519 key.
func (inv *Invite) VerifyJoinRequest(req JoinRequest, now time.Time) error {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	switch {
	case inv.bad >= MaxBadJoins:
		return ErrInviteBurned
	case inv.used:
		return ErrInviteUsed
	case !now.Before(inv.Expires):
		return ErrInviteExpired
	}
	key, err := joinKey(inv.Code(), infoJoinRequest)
	if err != nil {
		return err
	}
	if !macOK(key, req.bytes(), req.MAC) {
		inv.bad++
		if inv.bad >= MaxBadJoins {
			return ErrInviteBurned
		}
		return ErrBadMAC
	}
	if inv.Role != BoxWorker && req.ApprovalPubKey == "" {
		return fmt.Errorf("invite %s joins %s as %s, which needs an approval key: run bmesh init again with --role %s (the invite is still good)", inv.ID, inv.Box, inv.Role, inv.Role)
	}
	inv.used = true
	if req.Box != inv.Box {
		return fmt.Errorf("invite %s is for %s, not %s", inv.ID, inv.Box, req.Box)
	}
	if !keyHex(req.PubKey) {
		return fmt.Errorf("join request: key %q is not %d bytes of lowercase hex", req.PubKey, ed25519.PublicKeySize)
	}
	if req.ApprovalPubKey != "" && (!keyHex(req.ApprovalPubKey) || req.ApprovalPubKey == req.PubKey) {
		return fmt.Errorf("join request: approval key %q is not a second %d-byte lowercase hex key", req.ApprovalPubKey, ed25519.PublicKeySize)
	}
	return nil
}

func keyHex(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == ed25519.PublicKeySize && hex.EncodeToString(b) == s
}

// AuthenticateJoinReply sets rep's MAC under code, bound to req's salt.
func AuthenticateJoinReply(code string, req JoinRequest, rep *JoinReply) error {
	key, err := joinKey(code, infoJoinReply)
	if err != nil {
		return err
	}
	rep.MAC = macHex(key, rep.bytes(req.Salt))
	return nil
}

// VerifyJoinReply checks rep's MAC under code against the request it
// answers; a verified reply carrying Error is returned as "refused: ...".
func VerifyJoinReply(code string, req JoinRequest, rep JoinReply) error {
	key, err := joinKey(code, infoJoinReply)
	if err != nil {
		return err
	}
	if !macOK(key, rep.bytes(req.Salt), rep.MAC) {
		return errors.New("join reply MAC does not verify")
	}
	if rep.Error != "" {
		return fmt.Errorf("refused: %s", rep.Error)
	}
	return nil
}
