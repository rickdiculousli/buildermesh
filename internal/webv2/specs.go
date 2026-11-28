package webv2

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/store"
)

// specJSON is one spec from a repo's local docs/proposals. Status reads
// "building" while a live lead holds a spec not yet done.
type specJSON struct {
	Repo   string `json:"repo"`
	ID     int    `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Size   string `json:"size,omitempty"`
	Lead   string `json:"lead,omitempty"`
	Text   string `json:"text,omitempty"` // only in a lead's detail
}

const proposalsDir = "docs/proposals"

func defaultRepoDir(p store.Repo) string {
	if rest, ok := strings.CutPrefix(p.Path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, rest)
	}
	return p.Path
}

// frontmatter is the flat "key: value" lines between a file's opening
// "---" fences; nil when it has none.
func frontmatter(text string) map[string]string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return nil
	}
	head, _, ok := strings.Cut(rest, "\n---")
	if !ok {
		return nil
	}
	f := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(line, "#") {
			f[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return f
}

// readSpec is the spec at file (named NNN-slug.md), or false when it
// can't be read or carries no id.
func readSpec(repo, file string) (specJSON, string, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return specJSON{}, "", false
	}
	f := frontmatter(string(b))
	base := strings.TrimSuffix(filepath.Base(file), ".md")
	num, slug, _ := strings.Cut(base, "-")
	id, err := strconv.Atoi(f["id"])
	if err != nil {
		if id, err = strconv.Atoi(num); err != nil {
			return specJSON{}, "", false
		}
	}
	title := f["title"]
	if title == "" {
		title = slug
	}
	return specJSON{Repo: repo, ID: id, Title: title, Status: f["status"], Size: f["size"]}, string(b), true
}

func (c *console) specFiles(p store.Repo) []string {
	dir := c.opts.RepoDir(p)
	if dir == "" {
		return nil
	}
	ents, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(proposalsDir)))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if n := e.Name(); !e.IsDir() && strings.HasSuffix(n, ".md") && n != "README.md" && n[0] >= '0' && n[0] <= '9' {
			out = append(out, filepath.Join(dir, filepath.FromSlash(proposalsDir), n))
		}
	}
	return out
}

// repoSpecs is p's specs, each marked building when a live lead holds it.
func (c *console) repoSpecs(p store.Repo, nodes []store.Node) []specJSON {
	leads := map[int]string{}
	for _, n := range nodes {
		if n.Repo == p.Name && n.SpecID != 0 && n.Parent == "" && live(n) {
			leads[n.SpecID] = n.Path
		}
	}
	var out []specJSON
	for _, file := range c.specFiles(p) {
		s, _, ok := readSpec(p.Name, file)
		if !ok {
			continue
		}
		if s.Lead = leads[s.ID]; s.Lead != "" && s.Status != "done" {
			s.Status = "building"
		}
		out = append(out, s)
	}
	return out
}

// specByID is p's spec id with its text, or nil when there is no local copy.
func (c *console) specByID(p store.Repo, id int) *specJSON {
	for _, file := range c.specFiles(p) {
		if s, text, ok := readSpec(p.Name, file); ok && s.ID == id {
			s.Text = text
			return &s
		}
	}
	return nil
}
