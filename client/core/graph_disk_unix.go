//go:build !windows

package core

import "golang.org/x/sys/unix"

func graphFree(path string) (uint64, error) {
	var st unix.Statfs_t
	e := unix.Statfs(path, &st)
	return uint64(st.Bavail) * uint64(st.Bsize), e
}
