package auth

import (
	"errors"
	"testing"
)

var (
	operator  = Principal{Kind: KindOperator, Box: "mac"}
	adminBox  = Principal{Kind: KindBox, Box: "mac", BoxRole: BoxAdmin}
	workerBox = Principal{Kind: KindBox, Box: "k16", BoxRole: BoxWorker}
	secureBox = Principal{Kind: KindBox, Box: "lap", BoxRole: BoxSecure}
	lead      = Principal{Kind: KindNode, Box: "k16", BoxRole: BoxWorker, NodePath: "bm-7", NodeRole: RoleLead}
	executor  = Principal{Kind: KindNode, Box: "k16", BoxRole: BoxWorker, NodePath: "bm-7.api", NodeRole: RoleExecutor}
	fixer     = Principal{Kind: KindNode, Box: "k16", BoxRole: BoxWorker, NodePath: "bm-fix-1", NodeRole: RoleFixer}
)

func want(t *testing.T, name string, err error, allowed bool) {
	t.Helper()
	if allowed && err != nil {
		t.Errorf("%s: refused: %v", name, err)
	}
	if !allowed && !errors.Is(err, ErrForbidden) {
		t.Errorf("%s: got %v, want forbidden", name, err)
	}
}

func TestCanWriteNode(t *testing.T) {
	t.Parallel()
	state := []string{"state", "state_text"}
	cases := []struct {
		name    string
		p       Principal
		w       NodeWrite
		allowed bool
	}{
		{"lead sets own state", lead, NodeWrite{Path: "bm-7", Host: "k16", Fields: state}, true},
		{"lead sets own worktree", lead, NodeWrite{Path: "bm-7", Host: "k16", Fields: []string{"worktree"}}, false},
		{"lead sets own runner_thread", lead, NodeWrite{Path: "bm-7", Host: "k16", Fields: []string{"state", "runner_thread"}}, false},
		{"lead names no columns", lead, NodeWrite{Path: "bm-7", Host: "k16"}, false},
		{"lead writes its executor", lead, NodeWrite{Path: "bm-7.api", Host: "k16", Fields: state}, false},
		{"lead writes a node on the secure box", lead, NodeWrite{Path: "lap-3", Host: "lap", Fields: state}, false},
		{"lead writes its own path claimed on another box", lead, NodeWrite{Path: "bm-7", Host: "lap", Fields: state}, false},
		{"lead creates executor", lead, NodeWrite{Path: "bm-7.api", Host: "k16", Create: true, Role: RoleExecutor, Fields: []string{"role", "branch"}}, true},
		{"lead creates executor with worktree", lead, NodeWrite{Path: "bm-7.api", Host: "k16", Create: true, Role: RoleExecutor, Fields: []string{"worktree"}}, false},
		{"lead creates executor on secure box", lead, NodeWrite{Path: "bm-7.api", Host: "lap", Create: true, Role: RoleExecutor, Fields: []string{"role"}}, false},
		{"lead creates grandchild", lead, NodeWrite{Path: "bm-7.api.x", Host: "k16", Create: true, Role: RoleExecutor, Fields: []string{"role"}}, false},
		{"lead creates sibling by prefix", lead, NodeWrite{Path: "bm-70", Host: "k16", Create: true, Role: RoleExecutor, Fields: []string{"role"}}, false},
		{"lead creates empty child", lead, NodeWrite{Path: "bm-7.", Host: "k16", Create: true, Role: RoleExecutor, Fields: []string{"role"}}, false},
		{"lead creates a lead", lead, NodeWrite{Path: "bm-7.x", Host: "k16", Create: true, Role: RoleLead, Fields: []string{"role"}}, false},
		{"executor creates executor", executor, NodeWrite{Path: "bm-7.api.x", Host: "k16", Create: true, Role: RoleExecutor, Fields: []string{"role"}}, false},
		{"executor writes its lead", executor, NodeWrite{Path: "bm-7", Host: "k16", Fields: state}, false},
		{"box writes its own node's worktree", workerBox, NodeWrite{Path: "bm-7", Host: "k16", Fields: []string{"worktree"}}, true},
		{"box writes another box's node", workerBox, NodeWrite{Path: "lap-3", Host: "lap", Fields: state}, false},
		{"admin box writes another box's node", adminBox, NodeWrite{Path: "bm-7", Host: "k16", Fields: state}, false},
		{"operator writes anything", operator, NodeWrite{Path: "bm-7", Host: "k16", Fields: []string{"runner_thread"}}, true},
		{"no host", operator, NodeWrite{Path: "bm-7"}, false},
		{"malformed node principal", Principal{Kind: KindNode, Box: "k16", BoxRole: BoxWorker, NodePath: "bm-7"}, NodeWrite{Path: "bm-7", Host: "k16", Fields: state}, false},
		{"unknown kind", Principal{Kind: "root", Box: "k16"}, NodeWrite{Path: "bm-7", Host: "k16", Fields: state}, false},
	}
	for _, c := range cases {
		want(t, c.name, CanWriteNode(c.p, c.w), c.allowed)
	}
}

func TestCanEmitEvent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name              string
		p                 Principal
		path, host, actor string
		allowed           bool
	}{
		{"lead about itself", lead, "bm-7", "k16", "bm-7", true},
		{"lead spoofs actor", lead, "bm-7", "k16", "bm-8", false},
		{"lead spoofs operator", lead, "bm-7", "k16", "operator", false},
		{"lead about another node", lead, "bm-8", "k16", "bm-7", false},
		{"lead about secure box node", lead, "bm-7", "lap", "bm-7", false},
		{"box about its node", workerBox, "bm-7", "k16", "box:k16", true},
		{"box about another box's node", workerBox, "lap-1", "lap", "box:k16", false},
		{"box as a node", workerBox, "bm-7", "k16", "bm-7", false},
		{"operator", operator, "lap-1", "lap", "operator", true},
	}
	for _, c := range cases {
		want(t, c.name, CanEmitEvent(c.p, c.path, c.host, c.actor), c.allowed)
	}
}

func TestCanSetReady(t *testing.T) {
	t.Parallel()
	want(t, "lead own", CanSetReady(lead, "bm-7", "k16"), true)
	want(t, "lead on secure box", CanSetReady(lead, "lap-3", "lap"), false)
	want(t, "lead same path other box", CanSetReady(lead, "bm-7", "lap"), false)
	want(t, "executor sets its lead", CanSetReady(executor, "bm-7", "k16"), false)
	want(t, "owning box", CanSetReady(workerBox, "bm-7", "k16"), true)
	want(t, "other box", CanSetReady(secureBox, "bm-7", "k16"), false)
	want(t, "box with no host", CanSetReady(workerBox, "bm-7", ""), false)
	want(t, "operator", CanSetReady(operator, "bm-7", "k16"), true)
}

func TestCanManageRepos(t *testing.T) {
	t.Parallel()
	want(t, "operator", CanManageRepos(operator), true)
	want(t, "admin box", CanManageRepos(adminBox), true)
	for name, p := range map[string]Principal{"worker": workerBox, "secure": secureBox} {
		if err := CanManageRepos(p); !errors.Is(err, ErrNeedsApproval) || !errors.Is(err, ErrForbidden) {
			t.Errorf("%s box: got %v, want needs approval", name, err)
		}
	}
	for name, p := range map[string]Principal{"lead": lead, "fixer": fixer} {
		err := CanManageRepos(p)
		want(t, name, err, false)
		if errors.Is(err, ErrNeedsApproval) {
			t.Errorf("%s: a node may not even propose", name)
		}
	}
	// A node on the admin box is still a node.
	want(t, "lead on admin box", CanManageRepos(Principal{Kind: KindNode, Box: "mac", BoxRole: BoxAdmin, NodePath: "x", NodeRole: RoleLead}), false)
}

func TestCanManageBoxes(t *testing.T) {
	t.Parallel()
	want(t, "operator", CanManageBoxes(operator), true)
	want(t, "admin", CanManageBoxes(adminBox), true)
	want(t, "worker", CanManageBoxes(workerBox), false)
	want(t, "secure", CanManageBoxes(secureBox), false)
	want(t, "lead", CanManageBoxes(lead), false)
}

func TestCanResolveApproval(t *testing.T) {
	t.Parallel()
	want(t, "secure box its own", CanResolveApproval(secureBox, "lap"), true)
	want(t, "admin box another's", CanResolveApproval(adminBox, "lap"), false)
	want(t, "operator on that box", CanResolveApproval(Principal{Kind: KindOperator, Box: "lap"}, "lap"), true)
	want(t, "operator elsewhere", CanResolveApproval(operator, "lap"), false)
	want(t, "operator with no box", CanResolveApproval(Principal{Kind: KindOperator}, ""), false)
	want(t, "node on that box", CanResolveApproval(Principal{Kind: KindNode, Box: "lap", BoxRole: BoxSecure, NodePath: "x", NodeRole: RoleLead}, "lap"), false)
}

func TestCanSendInbox(t *testing.T) {
	t.Parallel()
	want(t, "lead as itself", CanSendInbox(lead, "bm-7"), true)
	want(t, "lead as another", CanSendInbox(lead, "bm-8"), false)
	want(t, "lead as box", CanSendInbox(lead, "box:k16"), false)
	want(t, "box as itself", CanSendInbox(workerBox, "box:k16"), true)
	want(t, "operator", CanSendInbox(operator, "operator"), true)
	want(t, "operator as node", CanSendInbox(operator, "bm-7"), false)
}
