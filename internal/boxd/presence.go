package boxd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const (
	spoolMaxSamples = 20160 // 7d at 30s cadence
	spoolChunk      = 200   // <= hub.MaxBackfillSamples
	maxDrainChunks  = 20    // drain up to 4000 samples per reconnect pass
)

var spoolMaxAge = store.DefaultRetention.BoxMetrics

// metricsSpool buffers box-metrics samples on disk while the hub is
// unreachable and drains them in chronological chunks once connectivity
// returns. Only presencePass reads and writes it (single writer).
type metricsSpool struct {
	path    string
	loaded  bool
	samples []hub.MetricsSample
}

func (s *metricsSpool) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.path == "" {
		return
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m hub.MetricsSample
		if json.Unmarshal(line, &m) == nil && !m.At.IsZero() {
			s.samples = append(s.samples, m)
		}
	}
}

func (s *metricsSpool) prune(now time.Time) bool {
	s.load()
	cutoff := now.Add(-spoolMaxAge)
	kept := s.samples[:0]
	for _, m := range s.samples {
		if !m.At.Before(cutoff) {
			kept = append(kept, m)
		}
	}
	changed := len(kept) != len(s.samples)
	s.samples = kept
	if len(s.samples) > spoolMaxSamples {
		s.samples = append([]hub.MetricsSample(nil), s.samples[len(s.samples)-spoolMaxSamples:]...)
		changed = true
	}
	return changed
}

func (s *metricsSpool) peek(n int) []hub.MetricsSample {
	s.load()
	if len(s.samples) == 0 {
		return nil
	}
	if n > len(s.samples) {
		n = len(s.samples)
	}
	out := make([]hub.MetricsSample, n)
	copy(out, s.samples[:n])
	return out
}

func (s *metricsSpool) appendSample(m hub.MetricsSample, now time.Time) error {
	s.load()
	s.samples = append(s.samples, m)
	if s.prune(now) {
		return s.save()
	}
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func (s *metricsSpool) dropMem(n int) {
	s.load()
	if n <= 0 {
		return
	}
	if n >= len(s.samples) {
		s.samples = nil
	} else {
		s.samples = append([]hub.MetricsSample(nil), s.samples[n:]...)
	}
}

func (s *metricsSpool) save() error {
	if s.path == "" {
		return nil
	}
	if len(s.samples) == 0 {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, m := range s.samples {
		if err := enc.Encode(m); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// RepoStatus is one registry repo as this box's disk holds it: the
// heartbeat's repos_json, keyed by repo name.
type RepoStatus struct {
	Cloned bool   `json:"cloned"`
	Head   string `json:"head,omitempty"`
	Branch string `json:"branch,omitempty"` // "" when detached
	Dirty  bool   `json:"dirty,omitempty"`
}

// diskStatus reads r's checkout from disk; an absent one is not cloned,
// whatever the registry says.
func (d *Daemon) diskStatus(ctx context.Context, dir string) RepoStatus {
	if !isCheckout(dir) {
		return RepoStatus{}
	}
	s := RepoStatus{Cloned: true}
	s.Head, _ = git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	s.Branch, _ = git(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if out, err := git(ctx, dir, "--no-optional-locks", "status", "--porcelain"); err == nil {
		s.Dirty = out != ""
	}
	return s
}

// presencePass sends the heartbeat: version, OS, the T3 sign-in's expiry,
// every registry repo's disk state, the box's CPU, memory and disk, and
// its notes.md (cut to hosts.NotesMax), so `bmesh box notes` on any box
// reads it. When the hub is unreachable, the sample is buffered to disk
// (up to 7 days) and drained in chunks on reconnect.
func (d *Daemon) presencePass(ctx context.Context, _ bool, _ []string) {
	repos := map[string]RepoStatus{}
	for _, r := range d.cache.Repos() {
		repos[r.Name] = d.diskStatus(ctx, d.repoPath(r))
	}
	now := d.cfg.Now().UTC()
	hb := hub.HeartbeatRequest{Version: d.cfg.VersionLabel, OS: d.cfg.OS, T3ExpiresAt: d.t3Expiry(), ReposJSON: mustJSON(repos)}
	if d.cfg.ConfigDir != "" {
		if notes, _, err := hosts.ReadNotes(d.cfg.ConfigDir); err == nil {
			hb.Notes = &notes
		} else {
			d.log.Warn("presence: notes", "err", err)
		}
	}
	var sampled bool
	if s, err := d.cfg.Sampler.Sample(ctx); err == nil {
		hb.Metrics = &s
		sampled = true
	} else {
		d.log.Warn("presence: sample", "err", err)
	}
	if d.spool.prune(now) {
		if err := d.spool.save(); err != nil {
			d.log.Warn("presence: spool prune", "err", err)
		}
	}
	hb.Backfill = d.spool.peek(spoolChunk)
	if err := d.hub.Heartbeat(ctx, d.cfg.BoxName, hb); err != nil {
		if ctx.Err() == nil {
			d.log.Warn("presence: heartbeat", "err", err)
		}
		if sampled {
			if serr := d.spool.appendSample(hub.MetricsSample{At: now, Sample: *hb.Metrics}, now); serr != nil {
				d.log.Warn("presence: spool append", "err", serr)
			}
		}
		return
	}
	if len(hb.Backfill) == 0 {
		return
	}
	d.spool.dropMem(len(hb.Backfill))
	for i := 0; i < maxDrainChunks && ctx.Err() == nil; i++ {
		chunk := d.spool.peek(spoolChunk)
		if len(chunk) == 0 {
			break
		}
		if err := d.hub.Heartbeat(ctx, d.cfg.BoxName, hub.HeartbeatRequest{Backfill: chunk}); err != nil {
			if ctx.Err() == nil {
				d.log.Warn("presence: backfill drain", "err", err)
			}
			break
		}
		d.spool.dropMem(len(chunk))
	}
	if err := d.spool.save(); err != nil {
		d.log.Warn("presence: spool save", "err", err)
	}
}

// t3Expiry is when this box's T3 sign-in expires; zero when unknown.
func (d *Daemon) t3Expiry() time.Time {
	if d.cfg.T3TokenPath == "" {
		return time.Time{}
	}
	t, err := t3mcp.ReadToken(d.cfg.T3TokenPath)
	if err != nil {
		return time.Time{}
	}
	return t.ExpiresAt
}
