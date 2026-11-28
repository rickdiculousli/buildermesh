package usage

import (
	"sort"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/store"
)

// Agent is one agent's use in a window: a node's path, or a coordinator
// session (session.<box>.<id>).
type Agent struct {
	Agent  string   `json:"agent"`
	Role   string   `json:"role"`
	Box    string   `json:"box"`
	Repo   string   `json:"repo,omitempty"`
	Models []string `json:"models"`
	First  string   `json:"first"`
	Last   string   `json:"last"`
	In     int64    `json:"in"`  // input tokens, cache writes included
	CR     int64    `json:"cr"`  // cache reads
	Out    int64    `json:"out"` // output tokens
	Cost   float64  `json:"cost_usd"`
}

// Read is what the agent's calls read: input and cache reads.
func (a Agent) Read() int64 { return a.In + a.CR }

// Filter narrows Summarize: Agent is a node's path or a session agent
// (whole, or Short's form); Repo keeps one repo's agents.
type Filter struct {
	Agent string
	Repo  string
}

// Summarize sums rows per agent, most read first.
func Summarize(rows []store.Usage, f Filter) []Agent {
	by := map[string]*Agent{}
	for _, u := range rows {
		if f.Repo != "" && u.Repo != f.Repo || f.Agent != "" && f.Agent != u.NodePath && f.Agent != Short(u.NodePath) {
			continue
		}
		a := by[u.NodePath]
		if a == nil {
			a = &Agent{Agent: u.NodePath, Role: u.Role, Box: u.Box, Repo: u.Repo, First: stamp(u.At)}
			by[u.NodePath] = a
		}
		a.In += u.InputTokens
		a.CR += u.CacheReadTokens
		a.Out += u.OutputTokens
		a.Cost += u.CostUSD
		a.Last = stamp(u.At)
		if u.Model != "" && !contains(a.Models, u.Model) {
			a.Models = append(a.Models, u.Model)
		}
	}
	out := make([]Agent, 0, len(by))
	for _, a := range by {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Read() != out[j].Read() {
			return out[i].Read() > out[j].Read()
		}
		return out[i].Agent < out[j].Agent
	})
	return out
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
