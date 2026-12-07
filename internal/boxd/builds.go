package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// BuildSlots is how many leads a build keeps working on one repo at once.
const BuildSlots = 3

// BuildQueue is the hub queue holding specs waiting to build on box.
func BuildQueue(box string) string { return "build." + box }

// QueuedBuild is the payload of a build.<box> job: one spec waiting on a
// repo slot, a box max_leads slot or an unsettled lower spec.
type QueuedBuild struct {
	SpecID  int    `json:"spec_id"`
	Title   string `json:"title,omitempty"`
	Family  string `json:"family"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Hold    string `json:"hold,omitempty"`
	Context string `json:"context,omitempty"`
	Force   bool   `json:"force,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ParseQueuedBuild decodes j's payload as a QueuedBuild.
func ParseQueuedBuild(j store.Job) (QueuedBuild, bool) {
	var qb QueuedBuild
	if j.PayloadJSON == "" || json.Unmarshal([]byte(j.PayloadJSON), &qb) != nil || qb.SpecID <= 0 {
		return QueuedBuild{}, false
	}
	return qb, true
}

// queuedBuildFamilies returns the families with at least one queued or
// running build on this box, plus ok=false if the hub query failed (so
// startFixers does not jump ahead on a transient read error).
func (d *Daemon) queuedBuildFamilies(ctx context.Context) (map[string]bool, bool) {
	jobs, err := d.hub.ListJobs(ctx, store.JobFilter{
		Queue:    BuildQueue(d.cfg.BoxName),
		Statuses: []store.JobStatus{store.JobQueued, store.JobRunning},
	})
	if err != nil {
		return nil, false
	}
	fams := map[string]bool{}
	for _, j := range jobs {
		if qb, ok := ParseQueuedBuild(j); ok && qb.Family != "" {
			fams[qb.Family] = true
		}
	}
	return fams, true
}

// settleJob claims id on queue and immediately completes it with status and
// msg without spawning a heartbeat goroutine.
func (d *Daemon) settleJob(ctx context.Context, queue, id string, status store.JobStatus, msg string) bool {
	claimed, got, err := d.hub.ClaimID(ctx, queue, id, 0)
	if err != nil || !got {
		return false
	}
	if err := d.hub.Complete(ctx, claimed.ID, status, msg, ""); err != nil {
		d.log.Warn("builds: settle job", "job", claimed.ID, "err", err)
		return false
	}
	return true
}

// drainBuilds starts queued (and stale reclaimed running) build.<box> specs
// whose repo slot, box max_leads slot, family gate and lower-spec
// dependencies are now clear, oldest first.
func (d *Daemon) drainBuilds(ctx context.Context) {
	if d.cfg.RPC == nil {
		return
	}
	queue := BuildQueue(d.cfg.BoxName)
	jobs, err := d.hub.ListJobs(ctx, store.JobFilter{
		Queue:    queue,
		Statuses: []store.JobStatus{store.JobQueued, store.JobRunning},
	})
	if err != nil || len(jobs) == 0 {
		return
	}
	// ListJobs returns newest first; drain oldest first (FIFO).
	slices.Reverse(jobs)

	nodes := d.cache.Nodes()
	repoLive := map[string]int{}
	liveSpec := map[string]bool{}
	activeFams := map[string]map[string]bool{} // repo -> family -> has live lead
	boxLive := 0
	for _, n := range nodes {
		if n.Role != auth.RoleLead || terminal(n.State) {
			continue
		}
		repoLive[n.Repo]++
		if n.SpecID > 0 {
			liveSpec[fmt.Sprintf("%s:%d", n.Repo, n.SpecID)] = true
		}
		if n.Family != "" {
			if activeFams[n.Repo] == nil {
				activeFams[n.Repo] = map[string]bool{}
			}
			activeFams[n.Repo][n.Family] = true
		}
		if n.Host == d.cfg.BoxName {
			boxLive++
		}
	}

	// Track families with remaining queued/running jobs per repo so we don't
	// claim a non-forced job that cmdBuild's familyGate would immediately fail.
	queuedFams := map[string]map[string]int{} // repo -> family -> count
	for _, j := range jobs {
		if qb, ok := ParseQueuedBuild(j); ok && qb.Family != "" {
			if queuedFams[j.Repo] == nil {
				queuedFams[j.Repo] = map[string]int{}
			}
			queuedFams[j.Repo][qb.Family]++
		}
	}
	dropQueued := func(repo, family string) {
		if family == "" || queuedFams[repo] == nil {
			return
		}
		queuedFams[repo][family]--
		if queuedFams[repo][family] <= 0 {
			delete(queuedFams[repo], family)
		}
	}

	specsByRepo := map[string][]*spec.Spec{}
	scanFailed := map[string]bool{}
	scanSpecs := func(r store.Repo) ([]*spec.Spec, bool) {
		if s, ok := specsByRepo[r.Name]; ok {
			return s, true
		}
		if scanFailed[r.Name] {
			return nil, false
		}
		dir := d.repoPath(r)
		if !isCheckout(dir) {
			scanFailed[r.Name] = true
			return nil, false
		}
		specs, err := spec.ScanRef(dir, d.cfg.SpecGlob, "main")
		if err != nil {
			scanFailed[r.Name] = true
			return nil, false
		}
		specsByRepo[r.Name] = specs
		return specs, true
	}

	fbPending := map[string]bool{} // family -> has pending feedback (cached per pass)
	fbChecked := map[string]bool{}
	otherFamilyBlocked := func(repo, family string) bool {
		cleared := map[string]bool{}
		for _, n := range nodes {
			if family != "" && n.Path == family && n.Role == auth.RoleFixer {
				cleared[n.Family] = true
			}
		}
		for fam := range activeFams[repo] {
			if fam != family && !cleared[fam] {
				return true
			}
		}
		for fam, count := range queuedFams[repo] {
			if count > 0 && fam != family && !cleared[fam] {
				return true
			}
		}
		seen := map[string]bool{}
		for _, n := range nodes {
			if n.Repo != repo || n.Role != auth.RoleLead || n.Family == "" || n.Family == family || cleared[n.Family] || seen[n.Family] {
				continue
			}
			seen[n.Family] = true
			if !fbChecked[n.Family] {
				fb, err := d.hub.ListFeedback(ctx, n.Family, true)
				if err != nil {
					return true // transient error: wait rather than fail the job
				}
				fbChecked[n.Family] = true
				fbPending[n.Family] = len(fb) > 0
			}
			if fbPending[n.Family] {
				return true
			}
		}
		return false
	}

	changed := false
	for _, j := range jobs {
		if ctx.Err() != nil {
			return
		}
		qb, ok := ParseQueuedBuild(j)
		if !ok {
			if d.settleJob(ctx, queue, j.ID, store.JobFail, "bad queued build payload") {
				changed = true
			}
			continue
		}
		r, ok := d.cache.Repo(j.Repo)
		if !ok {
			continue
		}
		specKey := fmt.Sprintf("%s:%d", j.Repo, qb.SpecID)
		if liveSpec[specKey] {
			if d.settleJob(ctx, queue, j.ID, store.JobOK, fmt.Sprintf("spec %03d already building", qb.SpecID)) {
				dropQueued(j.Repo, qb.Family)
				changed = true
			}
			continue
		}
		specs, scanned := scanSpecs(r)
		if !scanned {
			continue
		}
		s, found := spec.Find(specs, qb.SpecID)
		if !found {
			if d.settleJob(ctx, queue, j.ID, store.JobFail, fmt.Sprintf("no spec %03d on main in %s", qb.SpecID, r.Name)) {
				dropQueued(j.Repo, qb.Family)
				changed = true
			}
			continue
		}
		if st := s.Status(); st == "done" || st == "rejected" {
			if d.settleJob(ctx, queue, j.ID, store.JobOK, fmt.Sprintf("spec %03d already %s", qb.SpecID, st)) {
				dropQueued(j.Repo, qb.Family)
				changed = true
			}
			continue
		}
		if waits := spec.WaitsOn(s, specs); len(waits) > 0 {
			continue
		}
		if repoLive[j.Repo] >= BuildSlots || (d.cfg.MaxLeads > 0 && boxLive >= d.cfg.MaxLeads) {
			continue
		}
		if !qb.Force && otherFamilyBlocked(j.Repo, qb.Family) {
			continue
		}
		claimed, got, err := d.hub.ClaimID(ctx, queue, j.ID, 0)
		if err != nil || !got {
			continue
		}
		argsJSON, _ := json.Marshal(struct {
			IDs     []int  `json:"IDs"`
			Model   string `json:"Model,omitempty"`
			Effort  string `json:"Effort,omitempty"`
			Family  string `json:"Family,omitempty"`
			Hold    string `json:"Hold,omitempty"`
			Context string `json:"Context,omitempty"`
			Force   bool   `json:"Force,omitempty"`
		}{
			IDs: []int{qb.SpecID}, Model: qb.Model, Effort: qb.Effort,
			Family: qb.Family, Hold: qb.Hold, Context: qb.Context, Force: qb.Force,
		})
		var started bool
		d.runJob(ctx, claimed, func(ctx context.Context, j store.Job) (store.JobStatus, string, string) {
			out, err := d.cfg.RPC.Execute(ctx, RPCRequest{Op: "build", Repo: j.Repo, Family: qb.Family, Args: argsJSON, Job: j})
			if err != nil {
				d.log.Warn("builds: start queued build", "repo", j.Repo, "spec", qb.SpecID, "job", j.ID, "err", err)
				return store.JobFail, strings.TrimSpace(out + "\n" + err.Error()), ""
			}
			started = !strings.HasPrefix(strings.TrimSpace(out), "queued ")
			// Refresh cached nodes BEFORE Complete marks this job done so
			// startFixers sees the new lead node immediately and cannot race ahead.
			if started {
				if err := d.cache.refresh(ctx, d.hub, d.cfg.BoxName, dirtyNodes); err != nil && ctx.Err() == nil {
					d.log.Warn("builds: refresh nodes", "repo", j.Repo, "spec", qb.SpecID, "err", err)
				}
			}
			d.log.Info("builds: started queued build", "repo", j.Repo, "spec", qb.SpecID, "job", j.ID, "out", cut(out, 200))
			return store.JobOK, out, ""
		})
		changed = true
		dropQueued(j.Repo, qb.Family)
		if started {
			repoLive[j.Repo]++
			boxLive++
			liveSpec[specKey] = true
			if qb.Family != "" {
				if activeFams[j.Repo] == nil {
					activeFams[j.Repo] = map[string]bool{}
				}
				activeFams[j.Repo][qb.Family] = true
			}
		}
	}
	if changed {
		d.sessionT.fire("")
	}
}
