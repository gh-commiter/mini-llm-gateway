//go:build !windows

package main

import "os"

func privateMachineTokenFile(f *os.File) bool {
	fi, e := f.Stat()
	return e == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0077 == 0
}
