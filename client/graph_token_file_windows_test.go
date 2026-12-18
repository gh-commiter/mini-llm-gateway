//go:build windows

package main

import (
	"golang.org/x/sys/windows"
	"testing"
)

func TestMachineTokenFileOwner(t *testing.T) {
	user, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		t.Fatal(e)
	}
	sid := user.User.Sid.String()
	for _, tc := range []struct {
		owner, acl string
		want       bool
	}{
		{sid, sid, true},
		{"S-1-5-19", sid, false},
		{sid, "S-1-1-0", false},
	} {
		sd, e := windows.SecurityDescriptorFromString("O:" + tc.owner + "D:(A;;FA;;;" + tc.acl + ")")
		if e != nil {
			t.Fatal(e)
		}
		if got := privateMachineTokenSecurity(sd); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}
