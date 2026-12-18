//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type machineTokenInfo struct {
	os.FileInfo
	uid uint32
}

func (f machineTokenInfo) Sys() any {
	st := *f.FileInfo.Sys().(*syscall.Stat_t)
	st.Uid = f.uid
	return &st
}
func TestMachineTokenFileOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if e := os.WriteFile(path, []byte("token"), 0600); e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if !privateMachineTokenFile(f) {
		t.Fatal("owner file refused")
	}
	fi, e := f.Stat()
	if e != nil {
		t.Fatal(e)
	}
	if privateMachineTokenInfo(machineTokenInfo{fi, uint32(os.Getuid()) + 1}) {
		t.Fatal("foreign owner accepted")
	}
	if e = os.Chmod(path, 0644); e != nil {
		t.Fatal(e)
	}
	if privateMachineTokenFile(f) {
		t.Fatal("public file accepted")
	}
}
