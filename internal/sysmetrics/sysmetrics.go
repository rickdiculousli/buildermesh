// Package sysmetrics samples a box's three heartbeat numbers (CPU busy
// percent, memory used and total, disk used and total) from OS calls alone:
// no subprocess, no per-process table.
package sysmetrics

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Sample is one reading of a box.
type Sample struct {
	CPUPct         float64 `json:"cpu_pct"`
	MemUsedBytes   uint64  `json:"mem_used_bytes"`
	MemTotalBytes  uint64  `json:"mem_total_bytes"`
	DiskUsedBytes  uint64  `json:"disk_used_bytes"`
	DiskTotalBytes uint64  `json:"disk_total_bytes"`
}

// cpuTicks is the machine's cumulative CPU time, all cores, in the OS's unit.
type cpuTicks struct{ idle, total uint64 }

// Sampler keeps the last CPU reading, so each Sample's CPUPct covers the
// time since the one before; the first Sample's CPUPct is 0.
type Sampler struct {
	diskPath string

	mu   sync.Mutex
	prev cpuTicks
	have bool
}

// NewSampler returns a Sampler whose disk numbers are for the filesystem
// holding diskPath.
func NewSampler(diskPath string) *Sampler { return &Sampler{diskPath: diskPath} }

// Sample reads the box now.
func (s *Sampler) Sample(ctx context.Context) (Sample, error) {
	if err := ctx.Err(); err != nil {
		return Sample{}, err
	}
	var out Sample
	cur, err := readCPU()
	if err != nil {
		return Sample{}, fmt.Errorf("sysmetrics: cpu: %w", err)
	}
	if out.MemUsedBytes, out.MemTotalBytes, err = readMem(); err != nil {
		return Sample{}, fmt.Errorf("sysmetrics: memory: %w", err)
	}
	if out.DiskUsedBytes, out.DiskTotalBytes, err = readDisk(s.diskPath); err != nil {
		return Sample{}, fmt.Errorf("sysmetrics: disk %s: %w", s.diskPath, err)
	}
	s.mu.Lock()
	if s.have {
		out.CPUPct = cpuPct(s.prev, cur)
	}
	s.prev, s.have = cur, true
	s.mu.Unlock()
	return out, nil
}

// cpuPct is the busy share of the CPU time between two readings, 0 to 100;
// 0 when no time passed or the counters went backwards.
func cpuPct(prev, cur cpuTicks) float64 {
	if cur.total <= prev.total || cur.idle < prev.idle {
		return 0
	}
	dt, di := cur.total-prev.total, cur.idle-prev.idle
	if di >= dt {
		return 0
	}
	return float64(dt-di) * 100 / float64(dt)
}

// usedOf is total less free, 0 when free exceeds total.
func usedOf(total, free uint64) uint64 {
	if free > total {
		return 0
	}
	return total - free
}

var boxMetrics = []struct {
	name, help string
	value      func(Sample) string
}{
	{"bmesh_box_cpu_percent", "Busy share of the box's CPU time since its previous sample, 0 to 100.",
		func(s Sample) string { return strconv.FormatFloat(s.CPUPct, 'g', -1, 64) }},
	{"bmesh_box_memory_used_bytes", "Memory the box has in use, in bytes.",
		func(s Sample) string { return strconv.FormatUint(s.MemUsedBytes, 10) }},
	{"bmesh_box_memory_total_bytes", "Physical memory of the box, in bytes.",
		func(s Sample) string { return strconv.FormatUint(s.MemTotalBytes, 10) }},
	{"bmesh_box_disk_used_bytes", "Space used on the box's sampled filesystem, in bytes.",
		func(s Sample) string { return strconv.FormatUint(s.DiskUsedBytes, 10) }},
	{"bmesh_box_disk_total_bytes", "Size of the box's sampled filesystem, in bytes.",
		func(s Sample) string { return strconv.FormatUint(s.DiskTotalBytes, 10) }},
}

// WriteBoxMetrics writes samples, keyed by box name, as OpenMetrics text
// gauges labelled box="<name>", boxes sorted by name. It writes no "# EOF":
// the caller ends the exposition after its own metrics.
func WriteBoxMetrics(w io.Writer, samples map[string]Sample) error {
	boxes := slices.Sorted(maps.Keys(samples))
	var b strings.Builder
	for _, m := range boxMetrics {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", m.name, m.help, m.name)
		for _, box := range boxes {
			fmt.Fprintf(&b, "%s{box=\"%s\"} %s\n", m.name, labelEscaper.Replace(box), m.value(samples[box]))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
