package hub

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/sysmetrics"
)

// sampleFresh is how old a box's last metrics sample may be and still show.
const sampleFresh = 10 * time.Minute

// metrics is GET /metrics: the mesh as Prometheus/OpenMetrics text, read
// from the store on each scrape. It carries no credentials, so it sits only
// behind the Host allowlist and the listener's loopback/tailnet bind.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	if err := s.writeMetrics(r.Context(), &b); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprint(w, b.String())
}

var labelEsc = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// family writes one metric family: its samples keyed by their label set
// ("" for none), in key order.
func family(b *strings.Builder, name, typ, help string, samples map[string]float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	for _, k := range slices.Sorted(maps.Keys(samples)) {
		fmt.Fprintf(b, "%s%s %s\n", name, k, strconv.FormatFloat(samples[k], 'g', -1, 64))
	}
}

// labels is a label set from name, value pairs.
func labels(kv ...string) string {
	var parts []string
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, kv[i]+`="`+labelEsc.Replace(kv[i+1])+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (s *Server) writeMetrics(ctx context.Context, b *strings.Builder) error {
	now := s.now()
	boxes, err := s.st.ListBoxes(ctx)
	if err != nil {
		return err
	}
	samples := map[string]sysmetrics.Sample{}
	online, t3 := map[string]float64{}, map[string]float64{}
	for _, box := range boxes {
		online[labels("box", box.Name)] = 0
		if box.Online {
			online[labels("box", box.Name)] = 1
		}
		if !box.T3ExpiresAt.IsZero() {
			t3[labels("box", box.Name)] = box.T3ExpiresAt.Sub(now).Seconds()
		}
		ms, err := s.st.ListBoxMetrics(ctx, box.Name, now.Add(-sampleFresh))
		if err != nil {
			return err
		}
		if len(ms) > 0 {
			m := ms[len(ms)-1]
			samples[box.Name] = sysmetrics.Sample{CPUPct: m.CPUPct, MemUsedBytes: uint64(m.MemUsedBytes), MemTotalBytes: uint64(m.MemTotalBytes),
				DiskUsedBytes: uint64(m.DiskUsedBytes), DiskTotalBytes: uint64(m.DiskTotalBytes)}
		}
	}
	if err := sysmetrics.WriteBoxMetrics(b, samples); err != nil {
		return err
	}
	family(b, "bmesh_box_online", "gauge", "Whether the box has heartbeated within the hub's offline window.", online)
	family(b, "bmesh_t3_token_seconds_remaining", "gauge", "Seconds until the box's T3 sign-in expires; negative once expired.", t3)

	nodes, err := s.st.ListNodes(ctx, store.NodeFilter{})
	if err != nil {
		return err
	}
	active := map[string]float64{}
	for _, n := range nodes {
		if n.State != store.Done && n.State != store.Stopped {
			active[labels("role", n.Role)]++
		}
	}
	family(b, "bmesh_nodes_active", "gauge", "Nodes neither done nor stopped, by role.", active)

	// shortcut: counters are counted from rows still within retention, so
	// they drop when pruning removes old rows; scrapers read that as a reset.
	// Upgrade to persisted counters if long-range totals matter.
	landings := 0
	for after := int64(0); ; {
		evs, err := s.st.ListEvents(ctx, after, streamBatch, store.EventFilter{Kinds: []string{"landed"}})
		if err != nil {
			return err
		}
		landings += len(evs)
		if len(evs) < streamBatch {
			break
		}
		after = evs[len(evs)-1].Seq
	}
	family(b, "bmesh_landings_total", "counter", "Landings recorded in the event log.", map[string]float64{"": float64(landings)})

	jobs, err := s.st.ListJobs(ctx, store.JobFilter{Limit: 1 << 30})
	if err != nil {
		return err
	}
	routine := map[string]float64{}
	for _, j := range jobs {
		if kind, ok := strings.CutPrefix(j.Queue, "routine."); ok {
			routine[labels("kind", kind, "status", string(j.Status))]++
		}
	}
	family(b, "bmesh_routine_jobs_total", "counter", "Routine jobs, by kind and status.", routine)

	usage, err := s.st.ListUsage(ctx, time.Unix(0, 0))
	if err != nil {
		return err
	}
	tokens, cost := map[string]float64{}, map[string]float64{}
	for _, u := range usage {
		tokens[labels("model", u.Model, "type", "input")] += float64(u.InputTokens)
		tokens[labels("model", u.Model, "type", "output")] += float64(u.OutputTokens)
		tokens[labels("model", u.Model, "type", "cache_read")] += float64(u.CacheReadTokens)
		cost[labels("model", u.Model)] += u.CostUSD
	}
	family(b, "bmesh_tokens_total", "counter", "Model tokens used, by model and type.", tokens)
	family(b, "bmesh_cost_usd_total", "counter", "Model cost in US dollars, by model.", cost)
	b.WriteString("# EOF\n")
	return nil
}
