package webv2

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/store"
)

type historySpec struct {
	window       time.Duration
	metricStep   time.Duration
	activityStep time.Duration
}

var historyRanges = map[string]historySpec{
	"1h":  {window: time.Hour, metricStep: time.Minute, activityStep: 5 * time.Minute},
	"6h":  {window: 6 * time.Hour, metricStep: 5 * time.Minute, activityStep: 30 * time.Minute},
	"24h": {window: 24 * time.Hour, metricStep: 15 * time.Minute, activityStep: time.Hour},
	"7d":  {window: 7 * 24 * time.Hour, metricStep: time.Hour, activityStep: 24 * time.Hour},
}

type historyJSON struct {
	Range        string           `json:"range"`
	Now          int64            `json:"now"`
	Since        int64            `json:"since"`
	MetricStep   int64            `json:"metric_step"`
	ActivityStep int64            `json:"activity_step"`
	Summary      historySummary   `json:"summary"`
	Boxes        []boxSeries      `json:"boxes"`
	Activity     []activityBucket `json:"activity"`
	Models       []modelSpend     `json:"models"`
}

type historySummary struct {
	BoxCount      int     `json:"box_count"`
	SampleCount   int     `json:"sample_count"`
	Landings      int     `json:"landings"`
	RoutinesOK    int     `json:"routines_ok"`
	RoutinesFail  int     `json:"routines_fail"`
	RoutinesTotal int     `json:"routines_total"`
	Tokens        int64   `json:"tokens"`
	CostUSD       float64 `json:"cost_usd"`
}

type metricPoint struct {
	At      int64    `json:"at"`
	CPUPct  *float64 `json:"cpu_pct,omitempty"`
	MemPct  *float64 `json:"mem_pct,omitempty"`
	DiskPct *float64 `json:"disk_pct,omitempty"`
}

type boxSeries struct {
	Name   string        `json:"name"`
	Role   string        `json:"role"`
	Online bool          `json:"online"`
	Points []metricPoint `json:"points"`
}

type activityBucket struct {
	At           int64            `json:"at"`
	Landings     int              `json:"landings"`
	RoutinesOK   int              `json:"routines_ok"`
	RoutinesFail int              `json:"routines_fail"`
	Tokens       int64            `json:"tokens"`
	CostUSD      float64          `json:"cost_usd"`
	ByModel      map[string]int64 `json:"by_model,omitempty"`
}

type modelSpend struct {
	Model        string  `json:"model"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CacheTokens  int64   `json:"cache_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func (c *console) history(r *http.Request) (any, error) {
	key := r.URL.Query().Get("range")
	if key == "" {
		key = "24h"
	}
	spec, ok := historyRanges[key]
	if !ok {
		return nil, httpError{http.StatusBadRequest, "bad range, want 1h, 6h, 24h or 7d"}
	}
	ctx, now := r.Context(), c.now()
	aStep := int64(spec.activityStep.Seconds())
	mStep := int64(spec.metricStep.Seconds())
	end := now.Unix()
	sinceSec := end - int64(spec.window.Seconds())
	since := time.Unix(sinceSec, 0).UTC()

	out := historyJSON{
		Range: key, Now: end, Since: sinceSec,
		MetricStep: mStep, ActivityStep: aStep,
		Boxes: []boxSeries{}, Models: []modelSpend{},
	}
	nAct := int(spec.window / spec.activityStep)
	out.Activity = make([]activityBucket, nAct)
	for i := range out.Activity {
		out.Activity[i].At = sinceSec + int64(i)*aStep
	}
	actIdx := func(t time.Time) int {
		u := t.Unix()
		if u < sinceSec || u > end {
			return -1
		}
		if u == end {
			return nAct - 1
		}
		i := int((u - sinceSec) / aStep)
		if i < 0 || i >= nAct {
			return -1
		}
		return i
	}

	// Box metrics: bucketed per box, omitting empty buckets so sleep/outage gaps stay visible.
	boxes, err := c.st.ListBoxes(ctx)
	if err != nil {
		return nil, err
	}
	out.Summary.BoxCount = len(boxes)
	for _, b := range boxes {
		ms, err := c.st.ListBoxMetrics(ctx, b.Name, since)
		if err != nil {
			return nil, err
		}
		out.Summary.SampleCount += len(ms)
		bs := boxSeries{Name: b.Name, Role: b.Role, Online: b.Online, Points: bucketBoxMetrics(ms, sinceSec, end, mStep)}
		out.Boxes = append(out.Boxes, bs)
	}

	// Landings from the event log.
	const batch = 500
	for after := int64(0); ; {
		evs, err := c.st.ListEvents(ctx, after, batch, store.EventFilter{Kinds: []string{"landed"}})
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			if i := actIdx(e.At); i >= 0 {
				out.Activity[i].Landings++
				out.Summary.Landings++
			}
		}
		if len(evs) < batch {
			break
		}
		after = evs[len(evs)-1].Seq
	}

	// Finished routine jobs (ok and fail only, matching the chart and pass rate).
	jobs, err := c.st.ListJobs(ctx, store.JobFilter{
		Statuses: []store.JobStatus{store.JobOK, store.JobFail},
		Limit:    5000,
	})
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if !strings.HasPrefix(j.Queue, "routine.") || j.FinishedAt.IsZero() {
			continue
		}
		if i := actIdx(j.FinishedAt); i >= 0 {
			out.Summary.RoutinesTotal++
			if j.Status == store.JobOK {
				out.Activity[i].RoutinesOK++
				out.Summary.RoutinesOK++
			} else if j.Status == store.JobFail {
				out.Activity[i].RoutinesFail++
				out.Summary.RoutinesFail++
			}
		}
	}

	// Tokens and spend.
	usage, err := c.st.ListUsage(ctx, since)
	if err != nil {
		return nil, err
	}
	byModel := map[string]*modelSpend{}
	for _, u := range usage {
		toks := u.InputTokens + u.OutputTokens + u.CacheReadTokens
		name := u.Model
		if name == "" {
			name = "(unknown)"
		}
		if i := actIdx(u.At); i >= 0 {
			out.Activity[i].Tokens += toks
			out.Activity[i].CostUSD += u.CostUSD
			if toks > 0 {
				if out.Activity[i].ByModel == nil {
					out.Activity[i].ByModel = map[string]int64{}
				}
				out.Activity[i].ByModel[name] += toks
			}
		}
		out.Summary.Tokens += toks
		out.Summary.CostUSD += u.CostUSD
		ms, ok := byModel[name]
		if !ok {
			ms = &modelSpend{Model: name}
			byModel[name] = ms
		}
		ms.InputTokens += u.InputTokens
		ms.OutputTokens += u.OutputTokens
		ms.CacheTokens += u.CacheReadTokens
		ms.CostUSD += u.CostUSD
	}
	for _, ms := range byModel {
		out.Models = append(out.Models, *ms)
	}
	slices.SortFunc(out.Models, func(a, b modelSpend) int {
		if a.CostUSD != b.CostUSD {
			if a.CostUSD > b.CostUSD {
				return -1
			}
			return 1
		}
		ta, tb := a.InputTokens+a.OutputTokens+a.CacheTokens, b.InputTokens+b.OutputTokens+b.CacheTokens
		if ta != tb {
			if ta > tb {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, b.Model)
	})
	return out, nil
}

func bucketBoxMetrics(ms []store.BoxMetrics, sinceSec, endSec, step int64) []metricPoint {
	type acc struct {
		at                      int64
		cpuSum, memSum, diskSum float64
		cpuN, memN, diskN       int
	}
	var buckets []acc
	lastBucket := endSec - step
	for _, m := range ms {
		at := m.At.Unix()
		if at < sinceSec || at > endSec {
			continue
		}
		bAt := sinceSec + ((at-sinceSec)/step)*step
		if bAt > lastBucket {
			bAt = lastBucket
		}
		if len(buckets) == 0 || buckets[len(buckets)-1].at != bAt {
			buckets = append(buckets, acc{at: bAt})
		}
		cur := &buckets[len(buckets)-1]
		cur.cpuSum += m.CPUPct
		cur.cpuN++
		if p := pct(m.MemUsedBytes, m.MemTotalBytes); p != nil {
			cur.memSum += *p
			cur.memN++
		}
		if p := pct(m.DiskUsedBytes, m.DiskTotalBytes); p != nil {
			cur.diskSum += *p
			cur.diskN++
		}
	}
	pts := make([]metricPoint, 0, len(buckets))
	for _, b := range buckets {
		p := metricPoint{At: b.at}
		if b.cpuN > 0 {
			v := round1(b.cpuSum / float64(b.cpuN))
			p.CPUPct = &v
		}
		if b.memN > 0 {
			v := round1(b.memSum / float64(b.memN))
			p.MemPct = &v
		}
		if b.diskN > 0 {
			v := round1(b.diskSum / float64(b.diskN))
			p.DiskPct = &v
		}
		pts = append(pts, p)
	}
	return pts
}
