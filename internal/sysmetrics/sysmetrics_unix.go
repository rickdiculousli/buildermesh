//go:build linux || darwin

package sysmetrics

import "golang.org/x/sys/unix"

func readDisk(path string) (used, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	return usedOf(st.Blocks, st.Bfree) * bs, st.Blocks * bs, nil
}
