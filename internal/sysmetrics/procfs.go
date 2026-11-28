package sysmetrics

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// parseProcStat reads the aggregate "cpu " line of Linux's /proc/stat.
// Idle time counts idle and iowait; total counts user through steal (guest
// time is already inside user and nice).
func parseProcStat(data []byte) (cpuTicks, error) {
	for line := range bytes.Lines(data) {
		f := strings.Fields(string(line))
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		var t cpuTicks
		for i, v := range f[1:min(len(f), 9)] {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return cpuTicks{}, err
			}
			t.total += n
			if i == 3 || i == 4 { // idle, iowait
				t.idle += n
			}
		}
		return t, nil
	}
	return cpuTicks{}, errors.New(`no "cpu" line in /proc/stat`)
}

// parseMeminfo reads MemTotal and MemAvailable (in kB) from Linux's
// /proc/meminfo; used is total less available.
func parseMeminfo(data []byte) (used, total uint64, err error) {
	var avail uint64
	var seen int
	for line := range bytes.Lines(data) {
		key, rest, ok := strings.Cut(string(line), ":")
		if !ok || (key != "MemTotal" && key != "MemAvailable") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return 0, 0, errors.New("empty " + key)
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			return 0, 0, err
		}
		if key == "MemTotal" {
			total = n * 1024
		} else {
			avail = n * 1024
		}
		seen++
	}
	if seen != 2 {
		return 0, 0, errors.New("/proc/meminfo lacks MemTotal or MemAvailable")
	}
	return usedOf(total, avail), total, nil
}
