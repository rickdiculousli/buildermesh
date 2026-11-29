package usage

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// line is one transcript line, as far as the reader reads it.
type line struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsMeta    bool   `json:"isMeta"`
	UUID      string `json:"uuid"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
	Message   *struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			Input       int `json:"input_tokens"`
			CacheRead   int `json:"cache_read_input_tokens"`
			CacheCreate int `json:"cache_creation_input_tokens"`
			Output      int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// State is what a file's reader carries from one pass to the next.
type State struct {
	LastID   string `json:"last_id,omitempty"`   // newest Claude call's message id
	LastStep int    `json:"last_step,omitempty"` // newest Antigravity step_index
	Model    string `json:"model,omitempty"`     // latest Codex turn_context model
	CodexIn  int64  `json:"codex_in,omitempty"`  // cumulative Codex uncached input tokens
	CodexCR  int64  `json:"codex_cr,omitempty"`  // cumulative Codex cached input tokens
	CodexCW  int64  `json:"codex_cw,omitempty"`  // cumulative Codex cache write tokens
	CodexOut int64  `json:"codex_out,omitempty"` // cumulative Codex output tokens
}

// how is how a file is read: Sub is a subagent file's id, set on its
// calls and marks; Since drops older calls and marks.
type how struct {
	Sub   string
	Since time.Time
}

// read is what one segment of a file gives: its calls and marks, the
// offset it read up to and the lines it does not read.
type read struct {
	calls   []Call
	marks   []Mark
	end     int64
	skipped int
}

// parsed is one line of a buffer, with its offsets in the file.
type parsed struct {
	off, end int64
	l        line
	ok       bool // it parsed
	request  bool // an api-request* line, not parsed further
}

// lines splits buf, which starts at file offset off and ends at a newline,
// into its lines, parsed. An api-request line is only marked: its blob is
// most of a transcript's bytes and none of its use.
func lines(buf []byte, off int64) []parsed {
	var out []parsed
	for len(buf) > 0 {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			i = len(buf) - 1
		}
		b := bytes.TrimSpace(buf[:i+1])
		p := parsed{off: off, end: off + int64(i+1)}
		switch {
		case len(b) == 0:
			p.ok = true
		case bytes.HasPrefix(b, []byte(`{"type":"api-request`)):
			p.ok, p.request = true, true
		default:
			p.ok = json.Unmarshal(b, &p.l) == nil
		}
		out = append(out, p)
		off, buf = p.end, buf[i+1:]
	}
	return out
}

// isCall reports whether l is a model call's line: an assistant message
// whose usage sums above 0 (a message Claude Code makes up has all zeros).
func isCall(l line) bool {
	if l.Type != "assistant" || l.Message == nil || l.Message.Usage == nil {
		return false
	}
	u := l.Message.Usage
	return u.Input+u.CacheRead+u.CacheCreate+u.Output > 0
}

func callID(l line) string { return cmpOr(l.Message.ID, l.UUID) }

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// cut is how many of ls a pass may read: all of them, unless the newest
// call began among them and no later line shows it finished (a later
// call, an api-request, a compaction) while the file is fresh; then up to
// that call's first line, so it is read whole. last is the newest call id
// read in an earlier pass.
func cut(ls []parsed, last string, quiet bool) int {
	if quiet {
		return len(ls)
	}
	for i := len(ls) - 1; i >= 0; i-- {
		p := ls[i]
		if p.request || p.ok && p.l.Type == "system" && p.l.Subtype == "compact_boundary" {
			return len(ls)
		}
		if p.ok && isCall(p.l) {
			id := callID(p.l)
			if id == last {
				return len(ls)
			}
			first := i
			for j := i - 1; j >= 0; j-- {
				if q := ls[j]; q.ok && isCall(q.l) && callID(q.l) == id {
					first = j
				} else if q.request || q.ok && isCall(q.l) {
					break
				}
			}
			return first
		}
	}
	return len(ls)
}

// segment reads ls in order into st until maxCalls calls are read and
// another would start; its end is the offset after the last line read.
func (st *State) segment(ls []parsed, h how, end int64) (read, []parsed) {
	r := read{end: end}
	for i, p := range ls {
		if !p.ok {
			r.skipped++
			continue
		}
		l := p.l
		switch {
		case p.request:
		case l.Type == "system" && l.Subtype == "compact_boundary":
			if at, ok := keep(l.Timestamp, h.Since); ok {
				r.marks = append(r.marks, Mark{At: at, Kind: "compact", Sub: h.Sub})
			}
		case isCall(l):
			id := callID(l)
			if id == st.LastID {
				continue
			}
			if len(r.calls) == maxCalls {
				r.end = p.off
				return r, ls[i:]
			}
			st.LastID = id
			u := l.Message.Usage
			c := Call{At: l.Timestamp, ID: id, Model: l.Message.Model,
				In: int64(u.Input), CR: int64(u.CacheRead), CW: int64(u.CacheCreate), Out: int64(u.Output), Sub: h.Sub}
			c.Ctx = c.In + c.CR + c.CW
			if _, ok := keep(c.At, h.Since); ok {
				r.calls = append(r.calls, c)
			}
		case l.Type == "assistant" && l.Message != nil && l.Message.Usage == nil:
			r.skipped++ // a model's message with no usage: a format this reader doesn't know
		}
	}
	return r, nil
}

// keep is at, when it is a time at or after since.
func keep(at string, since time.Time) (string, bool) {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return "", false
	}
	return at, !t.Before(since)
}

// text is a line's message text: its text blocks joined, or its content
// when that is a plain string.
func text(l line) string {
	if l.Message == nil || len(l.Message.Content) == 0 {
		return ""
	}
	var s string
	if l.Message.Content[0] == '"' {
		json.Unmarshal(l.Message.Content, &s)
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	json.Unmarshal(l.Message.Content, &blocks)
	for _, b := range blocks {
		if b.Type == "text" {
			s += b.Text
		}
	}
	return s
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
