// Package hosts is a box's keys: its Ed25519 box key (host.key), the
// approval key held behind the macOS Keychain and a bmesh dialog (or a
// passphrase-sealed file elsewhere), and the session line naming this box
// and the others on the mesh.
package hosts

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// sign is the hex Ed25519 signature over SHA-256 of b. Ed25519 is
// deterministic, so one message gives one signature everywhere.
func sign(key ed25519.PrivateKey, b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(ed25519.Sign(key, sum[:]))
}

// KeyHex is a public key as bmesh prints it: lowercase hex.
func KeyHex(pub ed25519.PublicKey) string { return hex.EncodeToString(pub) }

// ParseKey reads a hex public key.
func ParseKey(s string) (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize || hex.EncodeToString(b) != s {
		return nil, fmt.Errorf("key %q: want %d bytes in lowercase hex", s, ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}

// Fingerprint is the first 16 hex characters of the SHA-256 of a public
// key's bytes.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])[:16]
}
