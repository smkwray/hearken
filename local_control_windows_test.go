package main

import (
	"testing"

	"golang.org/x/sys/windows"
)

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
