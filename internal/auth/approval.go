package auth

import (
	"crypto/ed25519"
	"encoding/hex"
)

// TagLevelApprove separates a level approval's signature from every other
// bmesh signature.
const TagLevelApprove = "bmesh/level-approve/v2"

func levelApproveBytes(box, id, repo, sha string) []byte {
	var e enc
	e.str(TagLevelApprove)
	e.str(box)
	e.str(id)
	e.str(repo)
	e.str(sha)
	return e.b
}

// SignLevelApproval is the hex signature, by box's approval key, saying the
// human approved moving repo to sha on box under approval id.
func SignLevelApproval(approvalPriv ed25519.PrivateKey, box, id, repo, sha string) string {
	return hex.EncodeToString(ed25519.Sign(approvalPriv, levelApproveBytes(box, id, repo, sha)))
}

// VerifyLevelApproval reports whether sigHex is approvalPub's
// SignLevelApproval of exactly (box, id, repo, sha).
func VerifyLevelApproval(approvalPub ed25519.PublicKey, box, id, repo, sha, sigHex string) bool {
	sig, err := hex.DecodeString(sigHex)
	return err == nil && len(approvalPub) == ed25519.PublicKeySize && len(sig) == ed25519.SignatureSize &&
		ed25519.Verify(approvalPub, levelApproveBytes(box, id, repo, sha), sig)
}
