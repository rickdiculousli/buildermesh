//go:build !windows

package plugin

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// swap makes dir a symlink to tmp: a new link beside it renamed over dir,
// so dir always names a whole tree. The tree dir named before goes after,
// and only that one: another writer's trees beside it are never touched.
// A dir that is still a real one (an older bmesh wrote it) moves aside
// first, so on that one upgrade dir is briefly missing.
func swap(tmp, dir, _ string) error {
	parent := filepath.Dir(dir)
	prev, legacy := "", ""
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if t, err := os.Readlink(dir); err == nil {
				prev = t
			}
		} else {
			legacy = tmp + "-legacy"
			if err := os.Rename(dir, legacy); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
				legacy = "" // another writer moved it first
			}
		}
	}
	link := tmp + "-link"
	if err := os.Symlink(filepath.Base(tmp), link); err != nil {
		putBack(legacy, dir)
		return err
	}
	if err := os.Rename(link, dir); err != nil {
		os.Remove(link)
		putBack(legacy, dir)
		return err
	}
	if legacy != "" {
		os.RemoveAll(legacy)
	}
	if prev != "" {
		if !filepath.IsAbs(prev) {
			prev = filepath.Join(parent, prev)
		}
		if filepath.Dir(prev) == parent && strings.HasPrefix(filepath.Base(prev), treePrefix(dir)) && prev != tmp {
			os.RemoveAll(prev)
		}
	}
	return nil
}

func putBack(legacy, dir string) {
	if legacy != "" {
		_ = os.Rename(legacy, dir)
	}
}
