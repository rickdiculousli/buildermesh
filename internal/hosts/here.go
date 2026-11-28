package hosts

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// NotesMax is how much of notes.md travels to the hub; the rest is cut.
const NotesMax = 16 << 10

// NotesPath is the box's notes, <config dir>/notes.md.
func NotesPath(configDir string) string { return filepath.Join(configDir, "notes.md") }

// ReadNotes reads notes.md, cut to NotesMax on a character boundary (cut
// says so); "" when there is none.
func ReadNotes(configDir string) (notes string, cut bool, err error) {
	b, err := os.ReadFile(NotesPath(configDir))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	s := strings.ToValidUTF8(string(b), "")
	if len(s) > NotesMax {
		n := NotesMax
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s, cut = s[:n], true
	}
	return strings.TrimSpace(s), cut, nil
}

// HerePath is the session line serve writes each minute and `bmesh box
// here` prints: <state dir>/this-box.txt.
func HerePath(stateDir string) string { return filepath.Join(stateDir, "this-box.txt") }

// HereLine says which box this is and who else is on the mesh, for a
// session's first line: "this box is k16; secure: no; on the mesh:
// ricks-macbook (asleep 2h, secure, admin)". boxes is the hub's box rows
// (this box among them); pending is the approvals waiting on this box,
// named after the boxes, and a box with notes adds a pointer to `bmesh box
// notes`.
func HereLine(self string, boxes []store.Box, pending []store.Approval, now time.Time) string {
	head := "this box is " + self
	secure, notes := "no", false
	var others []string
	for _, b := range boxes {
		notes = notes || strings.TrimSpace(b.Notes) != ""
		if b.Name == self {
			if b.Role == auth.BoxAdmin {
				head += " (admin)"
			}
			if b.Role == auth.BoxSecure {
				secure = "yes"
			}
			continue
		}
		state := "awake"
		if !b.Online {
			state = "asleep"
			if !b.LastSeen.IsZero() {
				state += " " + ago(now.Sub(b.LastSeen))
			}
		}
		if b.Role == auth.BoxSecure || b.Role == auth.BoxAdmin {
			state += ", " + b.Role
		}
		others = append(others, b.Name+" ("+state+")")
	}
	line := head + "; secure: " + secure + "; on the mesh: "
	if len(others) == 0 {
		line += "no other box"
	} else {
		line += strings.Join(others, ", ")
	}
	if len(pending) > 0 {
		var what []string
		for _, a := range pending {
			what = append(what, quoteSummary(a.Summary))
		}
		line += "; waiting for your approval: " + strings.Join(what, ", ") + " (bmesh box approve)"
	}
	if notes {
		line += "; notes: `bmesh box notes`"
	}
	return line
}

// summaryMax is how many characters of an approval's summary the line
// carries.
const summaryMax = 80

// quoteSummary is an approval summary as the session line carries it: a
// box wrote it and every session reads it, so control characters go, it
// is cut to summaryMax and quoted, never read as more of the line.
func quoteSummary(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if r := []rune(strings.Join(strings.Fields(s), " ")); len(r) > summaryMax {
		s = string(r[:summaryMax-1]) + "…"
	} else {
		s = string(r)
	}
	return strconv.Quote(s)
}

// HereStaleAfter is how old this-box.txt may be before --here says so: the
// daemon rewrites it each minute while it runs and reaches the hub.
const HereStaleAfter = 3 * time.Minute

// HereText is the file's line as box here prints it: as written while fresh,
// else with "; as of <age> ago, not updated since" (a daemon stopped or cut
// off from the hub leaves the states and ages it last saw).
func HereText(line string, written, now time.Time) string {
	line = strings.TrimRight(line, "\n")
	if line == "" {
		return ""
	}
	if age := now.Sub(written); age > HereStaleAfter {
		line += fmt.Sprintf("; as of %s ago, not updated since", ago(age))
	}
	return line + "\n"
}

// ago is d in its largest whole unit: 5m, 2h, 3d.
func ago(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dm", int(d/time.Minute))
}

// WriteHere writes line to this-box.txt through a temporary file, so a
// session never reads half of it.
func WriteHere(stateDir, line string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, ".this-box-*")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(line + "\n"); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), HerePath(stateDir))
}
