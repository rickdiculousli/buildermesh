package selfupdate

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Lock takes the lock <dir>.lock, waiting for another holder, so one
// process at a time moves a main checkout and builds from it (the daemon
// and a `bmesh update` share the daemon's checkout).
func Lock(dir string) (unlock func(), err error) {
	unlock, _, err = lockFile(dir+".lock", true)
	return unlock, err
}

// LockUpdate takes <state dir>/update.lock (UpdateLockPath), waiting for
// another holder: `bmesh update` holds it from before its swap to the end
// of its walk, so the daemon never restarts onto a binary mid-walk.
func LockUpdate(stateDir string) (unlock func(), err error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}
	unlock, _, err = lockFile(UpdateLockPath(stateDir), true)
	return unlock, err
}

// TryLock takes the lock <path>.lock without waiting; ok is false while
// another process holds it.
func TryLock(path string) (unlock func(), ok bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	return lockFile(path+".lock", false)
}

// TryLockUpdate takes <state dir>/update.lock without waiting; ok is false
// while another process holds it.
func TryLockUpdate(stateDir string) (unlock func(), ok bool, err error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, false, err
	}
	return lockFile(UpdateLockPath(stateDir), false)
}

// lockFile takes an exclusive LockFileEx lock on all of path, waiting when
// wait is set; ok is false when it doesn't wait and another holds it.
func lockFile(path string, wait bool) (unlock func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if !wait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	h := windows.Handle(f.Fd())
	const all = ^uint32(0) // lock the whole file, as far as it could grow
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, flags, 0, all, all, ol); err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		windows.UnlockFileEx(h, 0, all, all, ol)
		f.Close()
	}, true, nil
}
