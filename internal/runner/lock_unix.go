//go:build !windows

package runner

import (
	"os"
	"syscall"
)

// lockFile takes the exclusive advisory lock on path, waiting for another
// holder. The kernel drops it when the holder's process dies, so a crashed
// holder never wedges the thread and a slow one is never taken over.
func lockFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // closing releases the lock
}
