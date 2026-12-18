package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (a *app) cmdBox(args []string) error {
	return a.sub("box", args, map[string]func([]string) error{
		"list": a.boxList, "here": a.boxHere, "notes": a.boxNotes, "invite": a.boxInvite,
		"approve": a.boxApprove, "deny": a.boxDeny, "revoke": a.boxRevoke,
	})
}

// boxMetrics is one box's last sample, read from the hub's /metrics.
type boxMetrics struct {
	CPU                 float64
	MemUsed, MemTotal   float64
	DiskUsed, DiskTotal float64
	has                 bool
}

// readMetrics reads every box's last sample from the hub's /metrics.
func (a *app) readMetrics(ctx context.Context) map[string]*boxMetrics {
	out := map[string]*boxMetrics{}
	req, err := http.NewRequestWithContext(ctx, "GET", a.cfg.HubURL()+"/metrics", nil)
	if err != nil {
		return out
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		name, rest, ok := strings.Cut(line, `{box="`)
		if !ok || !strings.HasPrefix(name, "bmesh_box_") {
			continue
		}
		box, val, ok := strings.Cut(rest, `"} `)
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil {
			continue
		}
		m := out[box]
		if m == nil {
			m = &boxMetrics{}
			out[box] = m
		}
		m.has = true
		switch name {
		case "bmesh_box_cpu_percent":
			m.CPU = v
		case "bmesh_box_memory_used_bytes":
			m.MemUsed = v
		case "bmesh_box_memory_total_bytes":
			m.MemTotal = v
		case "bmesh_box_disk_used_bytes":
			m.DiskUsed = v
		case "bmesh_box_disk_total_bytes":
			m.DiskTotal = v
		}
	}
	return out
}

func (m *boxMetrics) String() string {
	if m == nil || !m.has {
		return "no sample"
	}
	pct := func(u, t float64) string {
		if t <= 0 {
			return "?"
		}
		return fmt.Sprintf("%.0f%%", 100*u/t)
	}
	return fmt.Sprintf("cpu %.0f%%, mem %s, disk %s", m.CPU, pct(m.MemUsed, m.MemTotal), pct(m.DiskUsed, m.DiskTotal))
}

// t3Line is a box's T3 sign-in as status warns of it.
func t3Line(b store.Box, now time.Time) string {
	switch {
	case b.T3ExpiresAt.IsZero():
		return ""
	case !b.T3ExpiresAt.After(now):
		return "T3 sign-in expired: bmesh t3 login on " + b.Name
	case b.T3ExpiresAt.Sub(now) < 7*24*time.Hour:
		return fmt.Sprintf("T3 sign-in ends in %dd: bmesh t3 login on %s", int(b.T3ExpiresAt.Sub(now).Hours()/24), b.Name)
	}
	return ""
}

func (a *app) boxList(args []string) error {
	if _, err := parse(a.flags("box list"), args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	boxes, err := c.ListBoxes(ctx)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(boxes)
	}
	ms := a.readMetrics(ctx)
	for _, b := range boxes {
		state := "offline"
		if b.Online {
			state = "online"
		}
		line := fmt.Sprintf("%s\t%s\t%s\t%s %s\t%s", b.Name, b.Role, state, dash(b.OS), dash(b.Version), ms[b.Name])
		if t := t3Line(b, time.Now()); t != "" {
			line += "\t" + t
		}
		fmt.Fprintln(a.stdout, line)
	}
	return nil
}

// boxHere prints the session hook's line, this-box.txt, never dialling
// the hub; nothing when the box isn't set up.
func (a *app) boxHere(args []string) error {
	if len(args) != 0 {
		return fail(exitUsage, "usage: bmesh box here")
	}
	p := hosts.HerePath(stateDir())
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	st, _ := os.Stat(p)
	fmt.Fprint(a.stdout, hosts.HereText(string(b), st.ModTime(), time.Now()))
	return nil
}

// boxNotes prints every box's notes as the hub holds them from their
// heartbeats (this box's from its notes.md, so they read the same before
// its first heartbeat), or one box's; with no hub, this box's own.
func (a *app) boxNotes(args []string) error {
	pos, err := parse(a.flags("box notes"), args)
	if err != nil || len(pos) > 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh box notes [<box>] [--json]"))
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	notes, _, err := hosts.ReadNotes(a.cfg.ConfigDir())
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	out := map[string]string{a.cfg.BoxName(): notes}
	if c, err := a.hub(); err != nil {
		fmt.Fprintf(a.stderr, "bmesh: no hub (%v): this box's notes only\n", err)
	} else if boxes, err := c.ListBoxes(ctx); err != nil {
		fmt.Fprintf(a.stderr, "bmesh: no hub (%v): this box's notes only\n", err)
	} else {
		for _, b := range boxes {
			if b.Name != a.cfg.BoxName() {
				out[b.Name] = b.Notes
			}
		}
	}
	if len(pos) == 1 {
		n, ok := out[pos[0]]
		if !ok {
			return fail(exitUsage, "no box %s on the mesh (bmesh box list)", pos[0])
		}
		if strings.TrimSpace(n) == "" && !a.json {
			fmt.Fprintf(a.stdout, "notes: none for %s\n", pos[0])
			return nil
		}
		out = map[string]string{pos[0]: n}
	}
	if a.json {
		return a.printJSON(out)
	}
	for _, name := range sortedKeys(out) {
		if strings.TrimSpace(out[name]) == "" {
			continue
		}
		fmt.Fprintf(a.stdout, "## %s\n\n%s\n\n", name, strings.TrimSpace(out[name]))
	}
	return nil
}

// signed runs write as this box, signed with the approval key when the
// hub wants the human's say-so for it.
func (a *app) signed(title string, details []string, write func(*hubclient.Client) error) error {
	c, err := a.hub()
	if err != nil {
		return err
	}
	if a.approvalPub() == nil {
		return write(c)
	}
	ac, _, err := a.approvalHub(title, details...)
	if err != nil {
		return err
	}
	return write(ac)
}

// refuseNotAdmin refuses what only the admin box does here, before any
// approval-key prompt.
func (a *app) refuseNotAdmin(what string) error {
	if a.cfg.Box.Role != auth.BoxAdmin {
		return fail(exitRefused, "refused: %s is a %s box; only the admin box may %s boxes", a.cfg.BoxName(), a.cfg.Box.Role, what)
	}
	return nil
}

func (a *app) boxInvite(args []string) error {
	fs := a.flags("box invite")
	role := fs.String("role", auth.BoxWorker, "worker, secure or admin")
	ttl := fs.Duration("ttl", time.Hour, "how long the code works")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh box invite <name> [--role worker|secure|admin] [--ttl D]"))
	}
	if !auth.ValidBoxName(pos[0]) {
		return fail(exitUsage, "box name %q", pos[0])
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	if err := a.refuseNotAdmin("invite"); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	var inv hub.InviteReply
	if err := a.signed("Invite box "+pos[0], []string{"role: " + *role, "expires in: " + ttl.String()}, func(c *hubclient.Client) error {
		var err error
		inv, err = c.Invite(ctx, pos[0], *role, *ttl)
		return err
	}); err != nil {
		return err
	}
	if a.json {
		return a.printJSON(inv)
	}
	fmt.Fprintf(a.stdout, "invite for %s (%s), good until %s:\n  %s\non %s: bmesh init --hub %s --invite <the code>\n",
		inv.Box, inv.Role, inv.Expires.Local().Format("15:04"), inv.Code, inv.Box, a.cfg.HubURL())
	return nil
}

func (a *app) boxRevoke(args []string) error {
	pos, err := parse(a.flags("box revoke"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh box revoke <name>"))
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	if err := a.refuseNotAdmin("revoke"); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	if err := a.signed("Revoke box "+pos[0], []string{"its key and every token it minted stop working"}, func(c *hubclient.Client) error {
		return c.DeleteBox(ctx, pos[0])
	}); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "revoked %s\n", pos[0])
	return nil
}

// pendingHere is this box's pending approvals, or the one id names.
func (a *app) pendingHere(ctx context.Context, c *hubclient.Client, id string) ([]store.Approval, error) {
	all, err := c.ListApprovals(ctx, a.cfg.BoxName(), store.ApprovalPending)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return all, nil
	}
	for _, x := range all {
		if x.ID == id || x.Target == id {
			return []store.Approval{x}, nil
		}
	}
	return nil, fail(exitUsage, "no pending approval %s on %s (bmesh status lists them)", id, a.cfg.BoxName())
}

// boxApprove approves this box's pending approvals (or the one named): a
// level is signed with the approval key, which the secure box checks
// before it moves; a repo edit is applied.
func (a *app) boxApprove(args []string) error {
	pos, err := parse(a.flags("box approve"), args)
	if err != nil || len(pos) > 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh box approve [<id>]"))
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	id := ""
	if len(pos) == 1 {
		id = pos[0]
	}
	todo, err := a.pendingHere(ctx, c, id)
	if err != nil {
		return err
	}
	if len(todo) == 0 {
		fmt.Fprintln(a.stdout, "approvals: none pending")
		return nil
	}
	for _, ap := range todo {
		details := []string{ap.Summary}
		var edit hub.RepoEdit
		if ap.Kind == "repo_edit" && json.Unmarshal([]byte(ap.PayloadJSON), &edit) == nil && edit.Repo != nil {
			var prev *store.Repo
			if cur, err := a.repo(ctx, edit.Repo.Name); err == nil {
				prev = &cur
			}
			details = append(details, "")
			details = append(details, repoDetails(prev, *edit.Repo)...)
		}
		if ap.Kind == "level" {
			var lp hub.LevelApproval
			json.Unmarshal([]byte(ap.PayloadJSON), &lp)
			if dir := a.repoDirNamed(ctx, lp.Repo); dir != "" {
				if log, err := gitOut(ctx, dir, "log", "--oneline", lp.FromSHA+".."+lp.SHA); err == nil && log != "" {
					details = append(details, "")
					for _, line := range strings.Split(log, "\n") {
						if line != "" {
							details = append(details, "  "+line)
						}
					}
				}
			}
		}
		if a.approvalPub() == nil {
			if ap.Kind == "level" {
				return fail(exitRefused, "refused: %s has no approval key to sign level %s with (bmesh init made none)", a.cfg.BoxName(), ap.ID)
			}
			if err := c.ResolveApproval(ctx, ap.ID, store.ApprovalApproved); err != nil {
				return err
			}
		} else {
			ac, key, err := a.approvalHub("Approve "+ap.Kind+" "+ap.Target, details...)
			if err != nil {
				return err
			}
			if ap.Kind == "level" {
				err = ac.ApproveLevel(ctx, ap, key)
			} else {
				err = ac.ResolveApproval(ctx, ap.ID, store.ApprovalApproved)
			}
			if err != nil {
				return err
			}
		}
		fmt.Fprintf(a.stdout, "approved %s: %s\n", ap.ID, ap.Summary)
	}
	return nil
}

func (a *app) repoDirNamed(ctx context.Context, name string) string {
	r, err := a.repo(ctx, name)
	if err != nil {
		return ""
	}
	return repoDir(r)
}

func (a *app) boxDeny(args []string) error {
	pos, err := parse(a.flags("box deny"), args)
	if err != nil || len(pos) > 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh box deny [<id>]"))
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	id := ""
	if len(pos) == 1 {
		id = pos[0]
	}
	todo, err := a.pendingHere(ctx, c, id)
	if err != nil {
		return err
	}
	if len(todo) != 1 {
		return fail(exitUsage, "%d approvals pending; name one (bmesh box deny <id>)", len(todo))
	}
	err = a.signed("Deny "+todo[0].Kind+" "+todo[0].Target, []string{todo[0].Summary}, func(c *hubclient.Client) error {
		return c.ResolveApproval(ctx, todo[0].ID, store.ApprovalDenied)
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "denied %s\n", todo[0].ID)
	return nil
}
