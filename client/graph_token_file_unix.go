//go:build !windows

package main

import (
	"os"
	"syscall"
)

func privateMachineTokenFile(f *os.File) bool {
	fi, e := f.Stat()
	if e != nil {
		return false
	}
	return privateMachineTokenInfo(fi)
}

func privateMachineTokenInfo(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Getuid()) && fi.Mode().IsRegular() && fi.Mode().Perm()&0077 == 0
}
