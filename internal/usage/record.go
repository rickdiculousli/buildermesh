// Package usage records every agent's token use on the hub: each box's
// daemon reads the Claude Code transcripts on its disk, decides once per
// file which agent it is, and adds the new calls as usage rows (one per
// model per segment); Summarize sums rows per agent for `bmesh node
// usage`. Unknown transcript lines are skipped: a missing number beats a
// wrong one.
package usage

import (
	"fmt"
	"strconv"
	"strings"
)

// Call is one model call (one message id), from the first transcript line
// that carries it.
type Call struct {
	At    string `json:"at"`
	ID    string `json:"id"`
	Model string `json:"model,omitempty"`
	In    int64  `json:"in"`            // input tokens
	CR    int64  `json:"cr"`            // cache read
	CW    int64  `json:"cw"`            // cache write
	Out   int64  `json:"out"`           // output tokens
	Ctx   int64  `json:"ctx"`           // in + cr + cw: the context the call read
	Sub   string `json:"sub,omitempty"` // the subagent's id, "" on the main thread
}

// Mark is a compaction: kind "compact".
type Mark struct {
	At   string `json:"at"`
	Kind string `json:"kind"`
	Sub  string `json:"sub,omitempty"`
}

// maxCalls is the most calls one segment of a file carries; a var for the tests.
var maxCalls = 500

// Coordinator is the role of a session no node owns.
const Coordinator = "coordinator"

// SessionAgent names a coordinator session: session.<host>.<id>.
func SessionAgent(host, id string) string { return "session." + host + "." + id }

// Short is how an agent prints: a session as session.<host>.<first 8>.
func Short(agent string) string {
	if rest, ok := strings.CutPrefix(agent, "session."); ok {
		host, id, _ := strings.Cut(rest, ".")
		return "session." + host + "." + id[:min(8, len(id))]
	}
	return agent
}

// Tokens writes a count in three figures: 845, 18.8k, 303k, 42.2M, 416M.
func Tokens(n int64) string {
	v, unit := float64(n), ""
	for _, u := range []string{"k", "M", "G"} {
		if v < 999.5 {
			break
		}
		v, unit = v/1000, u
	}
	if unit == "" {
		return strconv.FormatInt(n, 10)
	}
	if v >= 99.95 {
		return fmt.Sprintf("%.0f%s", v, unit)
	}
	return fmt.Sprintf("%.1f%s", v, unit)
}
