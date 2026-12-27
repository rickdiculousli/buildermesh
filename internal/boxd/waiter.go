package boxd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
)

// WaiterLockPath is the base path of a node's local waiter lock
// (<stateDir>/waiters/<path>, to which selfupdate.TryLock appends ".lock").
func WaiterLockPath(stateDir, nodePath string) (string, error) {
	if !auth.ValidNodePath(nodePath) {
		return "", fmt.Errorf("waiter lock: %q is not a node path", nodePath)
	}
	return filepath.Join(stateDir, "waiters", nodePath), nil
}

// AcquireWaiterLock takes the non-blocking exclusive advisory lock for a
// `bmesh node wait` process on nodePath. ok is false when another waiter
// already holds it. Retries briefly so a transient microsecond WaiterActive
// probe by boxd never causes a spurious refusal. Never unlink the lock file
// on normal exit (that lets two processes lock different inodes);
// RemoveWaiterLock cleans it up when the session is forgotten.
func AcquireWaiterLock(stateDir, nodePath string) (unlock func(), ok bool, err error) {
	base, err := WaiterLockPath(stateDir, nodePath)
	if err != nil {
		return nil, false, err
	}
	for i := 0; i < 5; i++ {
		unlock, ok, err = selfupdate.TryLock(base)
		if err != nil || ok {
			return unlock, ok, err
		}
		if i < 4 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return nil, false, nil
}

// WaiterActive reports whether a `bmesh node wait` process on this box
// currently holds nodePath's waiter lock. It checks os.Stat first so polling
// nodes that never ran `wait` creates no lock files on disk.
func WaiterActive(stateDir, nodePath string) bool {
	if stateDir == "" {
		return false
	}
	base, err := WaiterLockPath(stateDir, nodePath)
	if err != nil {
		return false
	}
	if _, err := os.Stat(base + ".lock"); errors.Is(err, os.ErrNotExist) {
		return false
	}
	unlock, ok, err := selfupdate.TryLock(base)
	if err != nil {
		return false
	}
	if !ok {
		return true
	}
	unlock()
	return false
}

// RemoveWaiterLock removes nodePath's waiter lock file once the node has
// been forgotten/pruned. Missing files are not an error.
func RemoveWaiterLock(stateDir, nodePath string) {
	if stateDir == "" {
		return
	}
	base, err := WaiterLockPath(stateDir, nodePath)
	if err != nil {
		return
	}
	_ = os.Remove(base + ".lock")
}

// waiterPhase is the daemon's explicit view of a local node's waiter:
//
//	waiterNone   -> waiterLive   (WaiterActive == true)
//	waiterLive   -> waiterExited (WaiterActive transitions true -> false; exitedAt = now)
//	waiterNone   -> waiterExited (d.tell deferred a closing wake on ErrRunning)
//	waiterExited -> waiterNone   (turn observed running, fallback wake sent, or settled)
type waiterPhase int

const (
	waiterNone waiterPhase = iota
	waiterLive
	waiterExited
)

type waiterTrack struct {
	phase         waiterPhase
	exitedAt      time.Time
	deferredMsgID int64
}

func (d *Daemon) observeWaiter(path string, active bool, now time.Time) waiterTrack {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.waiters[path]
	switch {
	case active:
		w.phase = waiterLive
		w.exitedAt = time.Time{}
		d.waiters[path] = w
	case w.phase == waiterLive:
		w.phase = waiterExited
		w.exitedAt = now
		d.waiters[path] = w
	}
	return w
}

func (d *Daemon) deferWake(path string, msgID int64, active bool, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.waiters[path]
	if msgID > w.deferredMsgID {
		w.deferredMsgID = msgID
	}
	if active {
		w.phase = waiterLive
		w.exitedAt = time.Time{}
	} else if w.phase != waiterLive {
		w.phase = waiterExited
		if w.exitedAt.IsZero() {
			w.exitedAt = now
		}
	}
	d.waiters[path] = w
}

func (d *Daemon) clearWaiter(path string) {
	d.mu.Lock()
	delete(d.waiters, path)
	d.mu.Unlock()
}
