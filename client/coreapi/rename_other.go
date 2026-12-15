//go:build !windows

package coreapi

import "os"

func renameReplace(old, new string) error {
	return os.Rename(old, new)
}
