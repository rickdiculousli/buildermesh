package auth

import (
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func joinFor(t *testing.T, code, box string) JoinRequest {
	t.Helper()
	b := newBox(t, box, BoxWorker)
	req := JoinRequest{Box: box, PubKey: hex.EncodeToString(b.pub)}
	if err := AuthenticateJoinRequest(code, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestInviteHandshake(t *testing.T) {
	t.Parallel()
	inv, err := GenerateInvite("k16", BoxWorker, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	code := inv.Code()
	req := joinFor(t, strings.ToLower(code), "k16") // codes are case-insensitive
	if err := inv.VerifyJoinRequest(req, time.Now()); err != nil {
		t.Fatal(err)
	}
	rep := JoinReply{HubKey: strings.Repeat("ab", 32), Payload: `{"boxes":["mac"]}`}
	if err := AuthenticateJoinReply(code, req, &rep); err != nil {
		t.Fatal(err)
	}
	if err := VerifyJoinReply(code, req, rep); err != nil {
		t.Fatal(err)
	}
	tampered := rep
	tampered.Payload = `{"boxes":["evil"]}`
	if VerifyJoinReply(code, req, tampered) == nil {
		t.Error("tampered reply verified")
	}
	other := joinFor(t, code, "k16")
	if VerifyJoinReply(code, other, rep) == nil {
		t.Error("reply verified against another request's salt")
	}
	refusal := JoinReply{Error: "no"}
	if err := AuthenticateJoinReply(code, req, &refusal); err != nil {
		t.Fatal(err)
	}
	if err := VerifyJoinReply(code, req, refusal); err == nil || !strings.Contains(err.Error(), "refused: no") {
		t.Errorf("refusal: %v", err)
	}
	// Single use.
	if err := inv.VerifyJoinRequest(joinFor(t, code, "k16"), time.Now()); !errors.Is(err, ErrInviteUsed) {
		t.Fatalf("second use: %v", err)
	}
}

func TestInviteBurnsAfterThreeBadMACs(t *testing.T) {
	t.Parallel()
	inv, err := GenerateInvite("k16", BoxWorker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := GenerateInvite("k16", BoxWorker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wrongCode := inv.ID + "-" + wrong.Secret
	for i := 1; i <= 2; i++ {
		if err := inv.VerifyJoinRequest(joinFor(t, wrongCode, "k16"), time.Now()); !errors.Is(err, ErrBadMAC) {
			t.Fatalf("bad %d: %v", i, err)
		}
	}
	if err := inv.VerifyJoinRequest(joinFor(t, wrongCode, "k16"), time.Now()); !errors.Is(err, ErrInviteBurned) {
		t.Fatalf("bad 3: %v", err)
	}
	if err := inv.VerifyJoinRequest(joinFor(t, inv.Code(), "k16"), time.Now()); !errors.Is(err, ErrInviteBurned) {
		t.Fatalf("good after burn: %v", err)
	}
}

func TestInviteRefusals(t *testing.T) {
	t.Parallel()
	inv, err := GenerateInvite("k16", BoxWorker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := inv.VerifyJoinRequest(joinFor(t, inv.Code(), "k16"), time.Now().Add(time.Minute)); !errors.Is(err, ErrInviteExpired) {
		t.Errorf("expired: %v", err)
	}
	// A verified request for another box uses the invite up and is refused.
	if err := inv.VerifyJoinRequest(joinFor(t, inv.Code(), "evil"), time.Now()); err == nil || !strings.Contains(err.Error(), "is for k16") {
		t.Errorf("wrong box: %v", err)
	}
	if err := inv.VerifyJoinRequest(joinFor(t, inv.Code(), "k16"), time.Now()); !errors.Is(err, ErrInviteUsed) {
		t.Errorf("after wrong box: %v", err)
	}
	inv2, _ := GenerateInvite("k16", BoxWorker, time.Minute)
	bad := JoinRequest{Box: "k16", PubKey: "not-hex"}
	if err := AuthenticateJoinRequest(inv2.Code(), &bad); err != nil {
		t.Fatal(err)
	}
	if err := inv2.VerifyJoinRequest(bad, time.Now()); err == nil {
		t.Error("bad key accepted")
	}
	for _, args := range [][2]string{{"K16", BoxWorker}, {"", BoxWorker}, {"k16", "root"}, {"a--b", BoxAdmin}} {
		if _, err := GenerateInvite(args[0], args[1], time.Minute); err == nil {
			t.Errorf("GenerateInvite(%q, %q) succeeded", args[0], args[1])
		}
	}
	for _, code := range []string{"", "zz-AAAA", "0011223-ABC", inv.ID + "-SHORT"} {
		if _, _, err := ParseInviteCode(code); err == nil {
			t.Errorf("ParseInviteCode(%q) succeeded", code)
		}
	}
}

func TestInviteConcurrentJoinsUseOnce(t *testing.T) {
	t.Parallel()
	inv, err := GenerateInvite("k16", BoxWorker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reqs := make([]JoinRequest, 16)
	for i := range reqs {
		reqs[i] = joinFor(t, inv.Code(), "k16")
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for _, r := range reqs {
		wg.Go(func() {
			if inv.VerifyJoinRequest(r, time.Now()) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d joins accepted, want 1", ok)
	}
}
