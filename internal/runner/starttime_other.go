//go:build !darwin && !linux && !windows

package runner

// startTime is unknown here, so a live pid is trusted as the turn's.
func startTime(pid int) (int64, bool) { return 0, false }
