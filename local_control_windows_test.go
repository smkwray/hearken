package main

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Elevated shells can create files owned by Administrators. Match the
// installed, non-elevated launcher's default owner for this test process
// only. The production ownership and DACL checks still run unchanged.
func init() {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return
	}
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, &token); err != nil {
		panic(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		panic(err)
	}
	owner := user.User.Sid // TOKEN_OWNER contains a single SID pointer.
	if err := windows.SetTokenInformation(token, windows.TokenOwner, (*byte)(unsafe.Pointer(&owner)), uint32(unsafe.Sizeof(owner))); err != nil {
		panic(err)
	}
}

func TestWindowsControlDACL(t *testing.T) {
	sid, err := windows.StringToSid("S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []bool{false, true} {
		sd, err := userDACL(sid, dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyUserDACL(sd, sid, dir); err != nil {
			t.Fatal(err)
		}
		if err := verifyUserDACL(sd, sid, !dir); err == nil {
			t.Fatal("accepted the wrong inheritance flags")
		}
	}
	for _, sddl := range []string{
		"D:(A;;FA;;;" + sid.String() + ")",              // unprotected
		"D:P(A;;FA;;;WD)",                               // wrong SID
		"D:P(A;;FA;;;" + sid.String() + ")(A;;FR;;;WD)", // extra principal
	} {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyUserDACL(sd, sid, false); err == nil {
			t.Fatalf("accepted an insecure DACL: %s", sddl)
		}
	}
}
