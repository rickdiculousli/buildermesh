package runner

import "golang.org/x/sys/unix"

// startTime is when pid's process started, as an opaque value compared only
// with another startTime of the same pid; false when it can't be read.
func startTime(pid int) (int64, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return 0, false
	}
	return unix.TimevalToNsec(kp.Proc.P_starttime), true
}
