package sysmetrics

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSamplerReadsThisBox(t *testing.T) {
	s := NewSampler(".")
	first, err := s.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.CPUPct != 0 {
		t.Errorf("first CPUPct = %v, want 0", first.CPUPct)
	}
	// Spin a little so the second sample has CPU time to measure.
	for end := time.Now().Add(50 * time.Millisecond); time.Now().Before(end); {
	}
	start := time.Now()
	got, err := s.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("Sample took %v", d)
	}
	if got.MemTotalBytes == 0 || got.MemUsedBytes == 0 || got.MemUsedBytes > got.MemTotalBytes {
		t.Errorf("memory used %d of %d", got.MemUsedBytes, got.MemTotalBytes)
	}
	if got.DiskTotalBytes == 0 || got.DiskUsedBytes == 0 || got.DiskUsedBytes > got.DiskTotalBytes {
		t.Errorf("disk used %d of %d", got.DiskUsedBytes, got.DiskTotalBytes)
	}
	if got.CPUPct < 0 || got.CPUPct > 100 {
		t.Errorf("CPUPct = %v", got.CPUPct)
	}
	t.Logf("%+v", got)
}

func TestSampleHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewSampler(".").Sample(ctx); err == nil {
		t.Fatal("Sample with a cancelled context succeeded")
	}
}

func TestCPUPct(t *testing.T) {
	for _, c := range []struct {
		prev, cur cpuTicks
		want      float64
	}{
		{cpuTicks{idle: 100, total: 200}, cpuTicks{idle: 150, total: 400}, 75},
		{cpuTicks{idle: 100, total: 200}, cpuTicks{idle: 300, total: 400}, 0},
		{cpuTicks{idle: 100, total: 200}, cpuTicks{idle: 100, total: 300}, 100},
		{cpuTicks{idle: 100, total: 200}, cpuTicks{idle: 100, total: 200}, 0}, // no time passed
		{cpuTicks{idle: 100, total: 200}, cpuTicks{idle: 10, total: 20}, 0},   // counters reset
		{cpuTicks{idle: 100, total: 200}, cpuTicks{idle: 400, total: 300}, 0}, // idle ran past total
	} {
		if got := cpuPct(c.prev, c.cur); got != c.want {
			t.Errorf("cpuPct(%+v, %+v) = %v, want %v", c.prev, c.cur, got, c.want)
		}
	}
}

func TestParseProcStat(t *testing.T) {
	data := []byte("cpu  10 2 30 400 5 6 7 8 90 1\ncpu0 1 1 1 1 1 1 1 1 0 0\nintr 1\n")
	got, err := parseProcStat(data)
	if err != nil {
		t.Fatal(err)
	}
	if want := (cpuTicks{idle: 405, total: 468}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	// An old kernel's four-column line still parses.
	if got, err := parseProcStat([]byte("cpu 1 2 3 4\n")); err != nil || got != (cpuTicks{idle: 4, total: 10}) {
		t.Errorf("four columns: %+v, %v", got, err)
	}
	for _, bad := range []string{"", "cpu0 1 2 3 4\n", "cpu 1 x 3 4\n"} {
		if _, err := parseProcStat([]byte(bad)); err == nil {
			t.Errorf("parseProcStat(%q) succeeded", bad)
		}
	}
}

func TestParseMeminfo(t *testing.T) {
	data := []byte("MemTotal:       16000 kB\nMemFree:         1000 kB\nMemAvailable:    4000 kB\nBuffers: 1 kB\n")
	used, total, err := parseMeminfo(data)
	if err != nil {
		t.Fatal(err)
	}
	if used != 12000*1024 || total != 16000*1024 {
		t.Errorf("used %d total %d", used, total)
	}
	for _, bad := range []string{"MemTotal: 16000 kB\n", "MemTotal: x kB\nMemAvailable: 1 kB\n", "MemTotal:\nMemAvailable: 1 kB\n"} {
		if _, _, err := parseMeminfo([]byte(bad)); err == nil {
			t.Errorf("parseMeminfo(%q) succeeded", bad)
		}
	}
}

func TestWriteBoxMetrics(t *testing.T) {
	var b strings.Builder
	err := WriteBoxMetrics(&b, map[string]Sample{
		"mac":       {CPUPct: 12.5, MemUsedBytes: 1, MemTotalBytes: 2, DiskUsedBytes: 3, DiskTotalBytes: 4},
		"k16":       {CPUPct: 0, MemUsedBytes: 5, MemTotalBytes: 6, DiskUsedBytes: 7, DiskTotalBytes: 8},
		"a\"b\\c\n": {},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `# HELP bmesh_box_cpu_percent Busy share of the box's CPU time since its previous sample, 0 to 100.
# TYPE bmesh_box_cpu_percent gauge
bmesh_box_cpu_percent{box="a\"b\\c\n"} 0
bmesh_box_cpu_percent{box="k16"} 0
bmesh_box_cpu_percent{box="mac"} 12.5
# HELP bmesh_box_memory_used_bytes Memory the box has in use, in bytes.
# TYPE bmesh_box_memory_used_bytes gauge
bmesh_box_memory_used_bytes{box="a\"b\\c\n"} 0
bmesh_box_memory_used_bytes{box="k16"} 5
bmesh_box_memory_used_bytes{box="mac"} 1
# HELP bmesh_box_memory_total_bytes Physical memory of the box, in bytes.
# TYPE bmesh_box_memory_total_bytes gauge
bmesh_box_memory_total_bytes{box="a\"b\\c\n"} 0
bmesh_box_memory_total_bytes{box="k16"} 6
bmesh_box_memory_total_bytes{box="mac"} 2
# HELP bmesh_box_disk_used_bytes Space used on the box's sampled filesystem, in bytes.
# TYPE bmesh_box_disk_used_bytes gauge
bmesh_box_disk_used_bytes{box="a\"b\\c\n"} 0
bmesh_box_disk_used_bytes{box="k16"} 7
bmesh_box_disk_used_bytes{box="mac"} 3
# HELP bmesh_box_disk_total_bytes Size of the box's sampled filesystem, in bytes.
# TYPE bmesh_box_disk_total_bytes gauge
bmesh_box_disk_total_bytes{box="a\"b\\c\n"} 0
bmesh_box_disk_total_bytes{box="k16"} 8
bmesh_box_disk_total_bytes{box="mac"} 4
`
	if got := b.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
