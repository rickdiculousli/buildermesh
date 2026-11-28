package auth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Principal kinds.
const (
	KindOperator = "operator" // the human, acting on Box
	KindBox      = "box"      // a box daemon, by its Ed25519 key or local token
	KindNode     = "node"     // an agent session, by its node token
)

// Box roles.
const (
	BoxAdmin  = "admin"
	BoxWorker = "worker"
	BoxSecure = "secure"
)

// IsSecure is whether a box in role holds plugin-bearing checkouts behind its
// approval key: every secure box and every admin box (admin implies secure).
func IsSecure(role string) bool { return role == BoxSecure || role == BoxAdmin }

// Node roles.
const (
	RoleLead     = "lead"
	RoleExecutor = "executor"
	RoleRound    = "round"
	RoleEngineer = "engineer"
	RoleFixer    = "fixer"
	RoleRoutine  = "routine"
)

var (
	boxRoles  = []string{BoxAdmin, BoxWorker, BoxSecure}
	nodeRoles = []string{RoleLead, RoleExecutor, RoleRound, RoleEngineer, RoleFixer, RoleRoutine}
)

func validBoxRole(r string) bool  { return slices.Contains(boxRoles, r) }
func validNodeRole(r string) bool { return slices.Contains(nodeRoles, r) }

// ValidNodePath is whether p can name a node: at most 255 bytes of
// dot-separated segments, each [a-z0-9][a-z0-9_-]*. That rules out every
// other actor's spelling ("operator", "box:<name>") and any path separator,
// so a node's path is never mistaken for another principal or a file path.
func ValidNodePath(p string) bool {
	if p == "" || len(p) > 255 || p == KindOperator {
		return false
	}
	for _, seg := range strings.Split(p, ".") {
		if seg == "" || !isLowerAlnum(seg[0]) {
			return false
		}
		for i := 1; i < len(seg); i++ {
			if c := seg[i]; !isLowerAlnum(c) && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}

// ValidRepoName is whether r can name a registry repo: a directory name of
// at most 100 bytes from [A-Za-z0-9_.-], starting with a letter or digit,
// with no "..".
func ValidRepoName(r string) bool {
	if r == "" || len(r) > 100 || strings.Contains(r, "..") || !isAlnum(r[0]) {
		return false
	}
	for i := 1; i < len(r); i++ {
		if c := r[i]; !isAlnum(c) && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }
func isAlnum(c byte) bool      { return isLowerAlnum(c) || c >= 'A' && c <= 'Z' }

// Principal is who a request speaks for. Box is set for every kind (for an
// operator, the box they act on); BoxRole for box and node; NodePath,
// NodeRole, TokenID and ExpiresAt for node only. Approved is whether the
// request carries the human's say-so: signed with the box's approval key
// rather than its daemon key, or the single-box operator on a box with no
// approval key.
type Principal struct {
	Kind      string
	Box       string
	BoxRole   string
	NodePath  string
	NodeRole  string
	TokenID   string
	ExpiresAt time.Time
	Approved  bool
}

// Actor is the from_actor this principal's writes carry: "operator",
// "box:<name>" or the node's path.
func (p Principal) Actor() string {
	switch p.Kind {
	case KindOperator:
		return "operator"
	case KindBox:
		return "box:" + p.Box
	case KindNode:
		return p.NodePath
	}
	return ""
}

// valid is whether p is a well-formed principal; anything else is refused.
func (p Principal) valid() bool {
	switch p.Kind {
	case KindOperator:
		return true
	case KindBox:
		return p.Box != "" && validBoxRole(p.BoxRole)
	case KindNode:
		return p.Box != "" && validBoxRole(p.BoxRole) && p.NodePath != "" && validNodeRole(p.NodeRole)
	}
	return false
}

// ErrForbidden is what every refusal wraps.
var ErrForbidden = errors.New("forbidden")

// ErrNeedsApproval refuses a direct write that may instead be proposed as
// an approval for the admin; it wraps ErrForbidden.
var ErrNeedsApproval = fmt.Errorf("%w: propose it for the admin's approval", ErrForbidden)

func forbid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrForbidden, fmt.Sprintf(format, a...))
}

func checkValid(p Principal) error {
	if !p.valid() {
		return forbid("malformed principal %+v", p)
	}
	return nil
}

// NodeWrite is one write to a nodes row: the node's path and host as the
// hub holds them (or as requested, for a create), whether it creates the
// row, the new row's role, and the columns it sets.
type NodeWrite struct {
	Path   string
	Host   string
	Create bool
	Role   string   // the node's role; required for a create
	Fields []string // the columns written, as the nodes table names them
}

// nodeSelfFields are the only columns a node may set on its own row.
var nodeSelfFields = []string{"state", "state_text"}

// daemonOnlyFields are columns only the box daemon or operator ever set:
// the session's trusted local ground truth.
var daemonOnlyFields = []string{"worktree", "runner_thread", "runner_kind", "host"}

// CanWriteNode is whether p may make write w. The operator may write any
// node; a box daemon only nodes on its own host. A node may set only its
// own state and state_text, never another node or another box's; a lead
// may also create an executor at "<its path>.<name>" on its own box,
// without setting the daemon's columns.
func CanWriteNode(p Principal, w NodeWrite) error {
	if err := checkValid(p); err != nil {
		return err
	}
	if w.Path == "" || w.Host == "" {
		return forbid("node write without path or host")
	}
	switch p.Kind {
	case KindOperator:
		return nil
	case KindBox:
		if w.Host != p.Box {
			return forbid("box %s may not write node %s on box %s", p.Box, w.Path, w.Host)
		}
		return nil
	}
	if w.Host != p.Box {
		return forbid("node %s on box %s may not write node %s on box %s", p.NodePath, p.Box, w.Path, w.Host)
	}
	if len(w.Fields) == 0 {
		return forbid("node write names no columns")
	}
	if !w.Create {
		if w.Path != p.NodePath {
			return forbid("node %s may not write node %s", p.NodePath, w.Path)
		}
		for _, f := range w.Fields {
			if !slices.Contains(nodeSelfFields, f) {
				return forbid("node %s may not set %s", p.NodePath, f)
			}
		}
		return nil
	}
	name, under := strings.CutPrefix(w.Path, p.NodePath+".")
	switch {
	case p.NodeRole != RoleLead:
		return forbid("a %s may not create nodes", p.NodeRole)
	case w.Role != RoleExecutor:
		return forbid("a lead may create only executors, not a %q", w.Role)
	case !under || name == "" || strings.Contains(name, "."):
		return forbid("lead %s may create only %s.<name>, not %s", p.NodePath, p.NodePath, w.Path)
	}
	for _, f := range w.Fields {
		if slices.Contains(daemonOnlyFields, f) {
			return forbid("lead %s may not set %s", p.NodePath, f)
		}
	}
	return nil
}

// CanEmitEvent is whether p may emit an event about node targetPath on box
// targetHost from fromActor. fromActor is always p.Actor(); a node emits
// only about itself, a box only about its own nodes.
func CanEmitEvent(p Principal, targetPath, targetHost, fromActor string) error {
	if err := checkValid(p); err != nil {
		return err
	}
	if fromActor != p.Actor() {
		return forbid("%s may not emit as %q", p.Actor(), fromActor)
	}
	return ownsNode(p, targetPath, targetHost)
}

// ownsNode: the operator owns every node, a box those on it, a node itself.
func ownsNode(p Principal, targetPath, targetHost string) error {
	switch p.Kind {
	case KindOperator:
		return nil
	case KindBox:
		if targetHost == "" || targetHost != p.Box {
			return forbid("box %s does not own node %s on box %s", p.Box, targetPath, targetHost)
		}
		return nil
	}
	if targetPath != p.NodePath || targetHost != p.Box {
		return forbid("node %s on box %s does not own node %s on box %s", p.NodePath, p.Box, targetPath, targetHost)
	}
	return nil
}

// CanSetReady is whether p may set node targetPath's ready: only the node
// itself, the daemon of the box it runs on, or the operator.
func CanSetReady(p Principal, targetPath, targetHost string) error {
	if err := checkValid(p); err != nil {
		return err
	}
	return ownsNode(p, targetPath, targetHost)
}

// CanManageRepos is whether p may write the repo registry directly. The
// operator and the admin box may; another box gets ErrNeedsApproval (it
// may propose the edit as an approval); a node never may.
func CanManageRepos(p Principal) error {
	if err := checkValid(p); err != nil {
		return err
	}
	switch {
	case p.Kind == KindOperator, p.Kind == KindBox && p.BoxRole == BoxAdmin:
		return nil
	case p.Kind == KindBox:
		return ErrNeedsApproval
	}
	return forbid("node %s may not manage repos", p.NodePath)
}

// CanManageBoxes is whether p may invite, revoke or edit boxes: the
// operator and the admin box only.
func CanManageBoxes(p Principal) error {
	if err := checkValid(p); err != nil {
		return err
	}
	if p.Kind == KindOperator || p.Kind == KindBox && p.BoxRole == BoxAdmin {
		return nil
	}
	return forbid("%s may not manage boxes", p.Actor())
}

// CanResolveApproval is whether p may approve or deny an approval owned by
// approvalBox: only that box's daemon, or the operator acting on it.
func CanResolveApproval(p Principal, approvalBox string) error {
	if err := checkValid(p); err != nil {
		return err
	}
	if (p.Kind == KindOperator || p.Kind == KindBox) && approvalBox != "" && p.Box == approvalBox {
		return nil
	}
	return forbid("%s may not resolve an approval of box %s", p.Actor(), approvalBox)
}

// CanSendInbox is whether p may send an inbox message from fromActor: only
// as itself.
func CanSendInbox(p Principal, fromActor string) error {
	if err := checkValid(p); err != nil {
		return err
	}
	if fromActor != p.Actor() {
		return forbid("%s may not send as %q", p.Actor(), fromActor)
	}
	return nil
}
