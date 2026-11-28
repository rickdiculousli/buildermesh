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
