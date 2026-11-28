package auth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func leadClaims(box string) Claims {
	return Claims{Box: box, NodePath: "buildermesh-7", Role: RoleLead, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)}
}

func TestNodeTokenRoundTrip(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	tok, err := MintNodeToken(k16.priv, leadClaims("k16"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := VerifyNodeToken(tok, keysOf(k16), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != KindNode || p.Box != "k16" || p.BoxRole != BoxWorker || p.NodePath != "buildermesh-7" || p.NodeRole != RoleLead || len(p.TokenID) != 32 {
		t.Fatalf("principal %+v", p)
	}
}

func TestNodeTokenRefusals(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	mac := newBox(t, "mac", BoxSecure)
	keys := keysOf(k16, mac)
	good, err := MintNodeToken(k16.priv, leadClaims("k16"))
	if err != nil {
		t.Fatal(err)
	}
	// k16 mints a token claiming to be a node on mac: signed by the wrong key.
	forged, err := MintNodeToken(k16.priv, leadClaims("mac"))
	if err != nil {
		t.Fatal(err)
	}
	payload, sig, _ := strings.Cut(strings.TrimPrefix(good, tokenPrefix), ".")
	other, err := MintNodeToken(k16.priv, Claims{Box: "k16", NodePath: "other", Role: RoleLead, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	otherPayload, _, _ := strings.Cut(strings.TrimPrefix(other, tokenPrefix), ".")
	cases := map[string]struct {
		tok string
		now time.Time
	}{
		"cross-box forgery":   {forged, t0},
		"expired":             {good, t0.Add(time.Hour)},
		"issued in future":    {good, t0.Add(-3 * time.Minute)},
		"swapped payload":     {tokenPrefix + otherPayload + "." + sig, t0},
		"no prefix":           {strings.TrimPrefix(good, tokenPrefix), t0},
		"no signature":        {tokenPrefix + payload, t0},
		"truncated signature": {good[:len(good)-4], t0},
		"empty":               {"", t0},
	}
	for name, c := range cases {
		if _, err := VerifyNodeToken(c.tok, keys, c.now); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// An unknown box: keys without k16.
	if _, err := VerifyNodeToken(good, keysOf(mac), t0); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("unknown box: got %v", err)
	}
}

func TestMintRefusesBadClaims(t *testing.T) {
	t.Parallel()
	k16 := newBox(t, "k16", BoxWorker)
	for name, c := range map[string]Claims{
		"no box":       {NodePath: "a", Role: RoleLead, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)},
		"no node":      {Box: "k16", Role: RoleLead, IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)},
		"bad role":     {Box: "k16", NodePath: "a", Role: "admin", IssuedAt: t0, ExpiresAt: t0.Add(time.Hour)},
		"backwards":    {Box: "k16", NodePath: "a", Role: RoleLead, IssuedAt: t0, ExpiresAt: t0},
		"too long ttl": {Box: "k16", NodePath: "a", Role: RoleLead, IssuedAt: t0, ExpiresAt: t0.Add(MaxTokenTTL + time.Second)},
	} {
		if _, err := MintNodeToken(k16.priv, c); err == nil {
			t.Errorf("%s: minted", name)
		}
	}
}
