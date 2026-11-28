//go:build windows

package plugin

import "os"

// swap moves tmp to dir. A dir can't be renamed over a non-empty one (and
// a symlink needs a privilege Windows rarely grants), so the old dir moves
// aside under a name of this write's own and is put back when the second
// rename fails. When that fails because another writer put a dir with the
// same stamp in place first, the write has happened. Only the dir this
// write moved aside is removed after: another writer's are never touched.
func swap(tmp, dir, stamp string) error {
	old := ""
	if _, err := os.Lstat(dir); err == nil {
		old = tmp + "-old"
		if err := os.Rename(dir, old); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		if cur, _, ok := Written(dir); !ok || cur != stamp {
			if old != "" {
				_ = os.Rename(old, dir)
			}
			return err
		}
		os.RemoveAll(tmp)
	}
	if old != "" {
		os.RemoveAll(old)
	}
	return nil
}
