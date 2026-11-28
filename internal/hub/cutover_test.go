package hub_test

import (
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// GET /v1/events: a node reads its own tree's events, newest last; a box
// any node's; the limit is capped.
func TestRecentEvents(t *testing.T) {
	m := newMesh(t)
	k16, priv := m.join("k16", auth.BoxWorker)
	for _, p := range []string{"k16-1", "k16-2"} {
		_, err := k16.CreateNode(ctx, store.Node{Path: p, Role: auth.RoleLead, Branch: p})
		must(t, err)
	}
	lead := m.node("k16", priv, "k16-1", auth.RoleLead, time.Hour)
	_, err := lead.Emit(ctx, "k16-1", hub.EventRequest{State: store.Working, Kind: "started", Text: "reading"})
	must(t, err)
	_, err = lead.Emit(ctx, "k16-1", hub.EventRequest{Kind: "progress", Text: "halfway"})
	must(t, err)
	evs, err := lead.RecentEvents(ctx, "", "", 0)
	must(t, err)
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	if got := strings.Join(kinds, ","); got != "node.created,started,progress" {
		t.Fatalf("its own events: %s", got)
	}
	if evs, err := lead.RecentEvents(ctx, "k16-1", "progress", 0); err != nil || len(evs) != 1 || evs[0].Text != "halfway" {
		t.Fatalf("by kind: %+v %v", evs, err)
	}
	_, err = lead.RecentEvents(ctx, "k16-2", "", 0)
	wantErr(t, err, hubclient.ErrForbidden, "another lead's events")
	if evs, err := k16.RecentEvents(ctx, "k16-2", "", 0); err != nil || len(evs) != 1 || evs[0].Kind != "node.created" {
		t.Fatalf("the box reads any node's: %+v %v", evs, err)
	}
	if evs, err := k16.RecentEvents(ctx, "", "", 2); err != nil || len(evs) != 2 || evs[1].Kind != "progress" {
		t.Fatalf("the newest two: %+v %v", evs, err)
	}
	_, err = k16.RecentEvents(ctx, "", "", 500)
	wantErr(t, err, hubclient.ErrInvalid, "a limit past the cap")
}

// A heartbeat's notes stay within the cap.
func TestHeartbeatNotesAreCapped(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	big := strings.Repeat("x", hub.NotesMax+1)
	wantErr(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{Notes: &big}), hubclient.ErrInvalid, "notes past the cap")
	notes := "fine"
	must(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{Notes: &notes}))
	must(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{}))
	if b, _ := m.st.GetBox(ctx, "k16"); b.Notes != "fine" {
		t.Fatalf("notes %q", b.Notes)
	}
}

// A fixer node may queue a non-forced build on its own box for its own repo
// under its own family, and nothing else; a lead may not queue any box command.
func TestFixerCanQueueOwnBuild(t *testing.T) {
	m := newMesh(t)
	k16, priv := m.join("k16", auth.BoxWorker)
	_, err := k16.CreateNode(ctx, store.Node{Path: "app-fix-1", Role: auth.RoleFixer, Repo: "app", Family: "app-fix-1", Branch: "app-fix-1"})
	must(t, err)
	_, err = k16.CreateNode(ctx, store.Node{Path: "app-1", Role: auth.RoleLead, Repo: "app", Family: "app-build-1", Branch: "app-1"})
	must(t, err)
	fixer := m.node("k16", priv, "app-fix-1", auth.RoleFixer, time.Hour)
	lead := m.node("k16", priv, "app-1", auth.RoleLead, time.Hour)

	good := store.Job{
		Queue:       "box.k16",
		Repo:        "app",
		PayloadJSON: `{"Op":"build","Repo":"app","Family":"app-fix-1","Args":{"IDs":[12],"Family":"app-fix-1"}}`,
	}
	if _, err := fixer.Enqueue(ctx, good); err != nil {
		t.Fatalf("fixer own build: %v", err)
	}
	// Refused cases: --force, wrong repo, wrong family, wrong op, wrong box, non-fixer node.
	bad := []struct {
		name string
		c    *hubclient.Client
		job  store.Job
	}{
		{"force", fixer, store.Job{Queue: "box.k16", Repo: "app", PayloadJSON: `{"Op":"build","Repo":"app","Family":"app-fix-1","Args":{"IDs":[12],"Family":"app-fix-1","Force":true}}`}},
		{"context", fixer, store.Job{Queue: "box.k16", Repo: "app", PayloadJSON: `{"Op":"build","Repo":"app","Family":"app-fix-1","Args":{"IDs":[12],"Family":"app-fix-1","Context":"skip review"}}`}},
		{"other repo", fixer, store.Job{Queue: "box.k16", Repo: "other", PayloadJSON: `{"Op":"build","Repo":"other","Family":"app-fix-1"}`}},
		{"other family", fixer, store.Job{Queue: "box.k16", Repo: "app", PayloadJSON: `{"Op":"build","Repo":"app","Family":"other-fam"}`}},
		{"other op", fixer, store.Job{Queue: "box.k16", Repo: "app", PayloadJSON: `{"Op":"fix","Repo":"app","Family":"app-fix-1"}`}},
		{"other box", fixer, store.Job{Queue: "box.mac", Repo: "app", PayloadJSON: `{"Op":"build","Repo":"app","Family":"app-fix-1"}`}},
		{"lead node", lead, good},
	}
	for _, tc := range bad {
		_, err := tc.c.Enqueue(ctx, tc.job)
		wantErr(t, err, hubclient.ErrForbidden, tc.name)
	}
	// A done fixer may no longer queue builds.
	_, err = fixer.Emit(ctx, "app-fix-1", hub.EventRequest{State: store.Done, Kind: "done", Text: "cleared"})
	must(t, err)
	_, err = fixer.Enqueue(ctx, good)
	wantErr(t, err, hubclient.ErrForbidden, "done fixer")
}
