package auth

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidNodePath(t *testing.T) {
	t.Parallel()
	for p, ok := range map[string]bool{
		"k16-1": true, "buildermesh-7.api": true, "a_b.c-d.e9": true, "routine.verify.1": true,
		"": false, "operator": false, "box:k16": false, "a/b": false, `a\b`: false, "a..b": false, ".a": false,
		"a.": false, "A": false, "-a": false, "a b": false, strings.Repeat("a", 256): false,
	} {
		if got := ValidNodePath(p); got != ok {
			t.Errorf("ValidNodePath(%q) = %v", p, got)
		}
	}
}

func TestValidRepoName(t *testing.T) {
	t.Parallel()
	for r, ok := range map[string]bool{
		"buildermesh": true, "openGym": true, "TCGCharting": true, "a.b_c-d": true,
		"": false, "..": false, "a..b": false, ".git": false, "-x": false, "a/b": false, `a\b`: false, "a:b": false,
		strings.Repeat("a", 101): false,
	} {
		if got := ValidRepoName(r); got != ok {
			t.Errorf("ValidRepoName(%q) = %v", r, got)
		}
	}
}

func TestMintRefusesForeignPaths(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	for _, p := range []string{"operator", "box:k16", "a/b", "K16-1"} {
		if _, err := MintNodeToken(k16.priv, Claims{Box: "k16", NodePath: p, Role: RoleLead, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)}); err == nil {
			t.Errorf("minted a token for %q", p)
		}
	}
	tok, err := MintNodeToken(k16.priv, leadClaims("k16"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := VerifyNodeToken(tok, keysOf(k16), t0)
	if err != nil || !p.ExpiresAt.Equal(leadClaims("k16").ExpiresAt) {
		t.Fatalf("principal %+v %v", p, err)
	}
}

func TestVerifyApprovalKey(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxAdmin)
	human := newBox(t, "k16", BoxAdmin)
	stranger := newBox(t, "k16", BoxAdmin)
	v := verifierAt(keysOf(k16), t0)
	v.ApprovalKey = func(box string) (ed25519.PublicKey, bool) { return human.pub, box == "k16" }
	if p, err := v.Verify(signed(t, k16, "GET", "/v1/boxes", nil, t0), nil); err != nil || p.Approved {
		t.Fatalf("daemon key: %+v %v", p, err)
	}
	if p, err := v.Verify(signed(t, human, "POST", "/v1/boxes/invite", nil, t0), nil); err != nil || !p.Approved || p.Box != "k16" {
		t.Fatalf("approval key: %+v %v", p, err)
	}
	if _, err := v.Verify(signed(t, stranger, "GET", "/v1/boxes", nil, t0), nil); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a third key: %v", err)
	}
}

func TestJoinRequestCarriesTheApprovalKey(t *testing.T) {
	t.Parallel()
	inv, err := GenerateInvite("k16", BoxWorker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b, human := newBox(t, "k16", BoxWorker), newBox(t, "k16", BoxWorker)
	req := JoinRequest{Box: "k16", PubKey: hex.EncodeToString(b.pub), ApprovalPubKey: hex.EncodeToString(human.pub)}
	if err := AuthenticateJoinRequest(inv.Code(), &req); err != nil {
		t.Fatal(err)
	}
	swapped := req
	swapped.ApprovalPubKey = hex.EncodeToString(newBox(t, "k16", BoxWorker).pub)
	if err := inv.VerifyJoinRequest(swapped, time.Now()); !errors.Is(err, ErrBadMAC) {
		t.Fatalf("swapped approval key: %v", err)
	}
	if err := inv.VerifyJoinRequest(req, time.Now()); err != nil {
		t.Fatal(err)
	}

	inv2, _ := GenerateInvite("k16", BoxWorker, time.Minute)
	same := JoinRequest{Box: "k16", PubKey: req.PubKey, ApprovalPubKey: req.PubKey}
	if err := AuthenticateJoinRequest(inv2.Code(), &same); err != nil {
		t.Fatal(err)
	}
	if err := inv2.VerifyJoinRequest(same, time.Now()); err == nil {
		t.Fatal("approval key equal to the daemon key accepted")
	}
	// A malformed approval key is refused before the invite is spent.
	bad := JoinRequest{Box: "k16", PubKey: req.PubKey, ApprovalPubKey: "ABC"}
	if err := AuthenticateJoinRequest(inv2.Code(), &bad); err != nil {
		t.Fatal(err)
	}
	if err := inv2.VerifyJoinRequest(bad, time.Now()); err == nil || errors.Is(err, ErrInviteUsed) {
		t.Fatalf("malformed approval key: %v", err)
	}
	good := JoinRequest{Box: "k16", PubKey: req.PubKey, ApprovalPubKey: hex.EncodeToString(human.pub)}
	if err := AuthenticateJoinRequest(inv2.Code(), &good); err != nil {
		t.Fatal(err)
	}
	if err := inv2.VerifyJoinRequest(good, time.Now()); err != nil {
		t.Fatalf("the invite after a malformed key: %v", err)
	}
}
