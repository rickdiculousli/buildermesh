package runner

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// startTime is when pid's process started (clock ticks since boot, field 22
// of /proc/<pid>/stat), compared only with another startTime of the same
// pid; false when it can't be read.
func startTime(pid int) (int64, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// The command name may hold spaces and parens: fields resume after the last ')'.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 { // f[0] is field 3, so starttime is f[19]
		return 0, false
	}
	v, err := strconv.ParseInt(f[19], 10, 64)
	return v, err == nil
}
