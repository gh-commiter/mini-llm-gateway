//go:build !windows

package core

import (
	"os"
	"path/filepath"
)

func graphRename(old, new string) error { return os.Rename(old, new) }

func graphSyncPublication(path string) error { return syncDir(filepath.Dir(path)) }
