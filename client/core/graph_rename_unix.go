//go:build !windows

package core

import "os"

func graphRename(old, new string) error { return os.Rename(old, new) }
