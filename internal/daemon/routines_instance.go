package daemon

import (
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/mesh"
)

// freshRun runs one job of a fresh kind as routine.<kind>.f<id8> in a
// checkout of its own, removed afterwards with the instance's node.
func (r *routineSet) freshRun(g *group, dl *delivery, model string) {
	path := "routine." + g.k.Name + ".f" + freshID(dl.job.ID)
	dl.note(path, "held")
	release := r.claimPath(r.ctx, path)
	if release == nil {
		dl.nak()
		return
	}
	defer release()
	dir, err := r.ensureCheckout(g.repoPath, path)
	if err != nil {
		if r.ctx.Err() != nil {
			dl.nak()
			return
		}
		r.reply(dl, mesh.Reply{Output: err.Error(), By: path})
		dl.ack()
		return
	}
	w := &worker{r: r, g: g, path: path, model: model, dir: dir}
	w.begin()
	w.handle(dl)
	w.end()
	if err := r.removeCheckout(g.repoPath, dir); err != nil {
		r.d.Log.Warn("routines: remove checkout", "path", path, "err", err)
		return // the node stays done; the rescan forgets it after keep_done
	}
	// Its events stay in the stream; the node, state and runner sample go.
	ctx, cancel := r.settleCtx()
	defer cancel()
	if err := mesh.ForgetNode(ctx, r.d.Client, path); err != nil {
		r.d.Log.Warn("routines: forget node", "path", path, "err", err)
	}
}

// freshID is the first 8 characters of a job id, lowercased, each one
// outside [a-z0-9] made an x so the path stays valid.
func freshID(id string) string {
	if len(id) > 8 {
		id = id[:8]
	}
	id = strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			return c
		}
		return 'x'
	}, strings.ToLower(id))
	if id == "" {
		return "x"
	}
	return id
}
