//go:build !windows

package main

import "os"

func renameReplace(old, new string) error {
	return os.Rename(old, new)
}
