//go:build windows

package main

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// Keep in sync with coreapi/rename_windows.go; antivirus handles can briefly block replacement.
func renameReplace(old, new string) error {
	deadline := time.Now().Add(2 * time.Second)
	delay := 5 * time.Millisecond
	for {
		err := os.Rename(old, new)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}
		time.Sleep(min(delay, remaining))
		if time.Until(deadline) <= 0 {
			return err
		}
		delay = min(2*delay, 500*time.Millisecond)
	}
}
