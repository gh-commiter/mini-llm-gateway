//go:build windows

package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestGraphPruneRenameRetriesSharingViolation(t *testing.T) {
	old := filepath.Join(t.TempDir(), "graph.db")
	dest := old + ".delete"
	if e := os.WriteFile(old, []byte("immutable"), 0600); e != nil {
		t.Fatal(e)
	}
	path, e := windows.UTF16PtrFromString(old)
	if e != nil {
		t.Fatal(e)
	}
	handle, e := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if e != nil {
		t.Fatal(e)
	}
	released := make(chan struct{})
	go func() { time.Sleep(50 * time.Millisecond); windows.CloseHandle(handle); close(released) }()
	start := time.Now()
	e = graphRename(old, dest)
	<-released
	if e != nil || time.Since(start) < 50*time.Millisecond {
		t.Fatal("sharing retry", e, time.Since(start))
	}
	if _, e = os.Stat(dest); e != nil {
		t.Fatal(e)
	}
}
