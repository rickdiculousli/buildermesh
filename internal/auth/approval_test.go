package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
)

// A level approval's signature holds for exactly the box, approval, repo
// and commit it was made over, and only under the key that made it.
func TestLevelApprovalSignature(t *testing.T) {
	t.Parallel()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	sig := SignLevelApproval(priv, "mac", "a1", "tools", "abc123")
	if !VerifyLevelApproval(pub, "mac", "a1", "tools", "abc123", sig) {
		t.Fatal("own signature refused")
	}
	for name, ok := range map[string]bool{
		"other key":    VerifyLevelApproval(other, "mac", "a1", "tools", "abc123", sig),
		"other box":    VerifyLevelApproval(pub, "k16", "a1", "tools", "abc123", sig),
		"other id":     VerifyLevelApproval(pub, "mac", "a2", "tools", "abc123", sig),
		"other repo":   VerifyLevelApproval(pub, "mac", "a1", "app", "abc123", sig),
		"other sha":    VerifyLevelApproval(pub, "mac", "a1", "tools", "abc124", sig),
		"no signature": VerifyLevelApproval(pub, "mac", "a1", "tools", "abc123", ""),
		"not hex":      VerifyLevelApproval(pub, "mac", "a1", "tools", "abc123", "zz"),
		"no key":       VerifyLevelApproval(nil, "mac", "a1", "tools", "abc123", sig),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
}
