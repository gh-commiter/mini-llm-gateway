//go:build windows

package coreapi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWriteFileAtomicLockedDestination(t *testing.T) {
	for _, release := range []bool{true, false} {
		name := "budget exhausted"
		if release {
			name = "released"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "minigw.exe")
			if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			ready := make(chan error, 1)
			stop := make(chan struct{})
			begin := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				p, err := windows.UTF16PtrFromString(path)
				if err != nil {
					ready <- err
					return
				}
				h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
				ready <- err
				if err != nil {
					return
				}
				if release {
					<-begin
					select {
					case <-time.After(200 * time.Millisecond):
					case <-stop:
					}
				} else {
					<-stop
				}
				done <- windows.CloseHandle(h)
			}()
			if err := <-ready; err != nil {
				t.Fatal(err)
			}
			defer func() {
				close(stop)
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			start := time.Now()
			close(begin)
			err := writeFileAtomic(path, []byte("new"))
			elapsed := time.Since(start)
			want := "new"
			if release {
				if err != nil {
					t.Fatal(err)
				}
				if elapsed < 200*time.Millisecond {
					t.Fatalf("returned before release: %v", elapsed)
				}
			} else {
				want = "old"
				if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
					t.Fatalf("expected lock error, got %v", err)
				}
				if elapsed < 2*time.Second || elapsed > 4*time.Second {
					t.Fatalf("retry budget: %v", elapsed)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != want {
				t.Fatalf("destination = %q, %v; want %q", data, err, want)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "minigw.exe" {
				t.Fatalf("temporary file remains: %v", entries)
			}
		})
	}
}

func TestRenameReplaceOtherError(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	err := renameReplace(filepath.Join(dir, "missing"), filepath.Join(dir, "destination"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing source error, got %v", err)
	}
	if time.Since(start) >= time.Second {
		t.Fatal("retried a non-lock error")
	}
}
