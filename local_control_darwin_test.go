package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsRejectsWritableControlAnchor(t *testing.T) {
	isolateConfig(t)
	dir := filepath.Dir(controlPath())
	if err := os.MkdirAll(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	ln, endpoint, err := listenControl()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go (&App{}).serveControl(ln, endpoint.Token)
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Errorf("the daemon did not tighten the existing directory: %v, %v", info, err)
	}
	window := &App{window: true}
	for _, path := range []string{dir, controlPath()} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, info.Mode().Perm()|0022); err != nil {
			t.Fatal(err)
		}
		if issue := window.GetStatus().NetworkIssue; !strings.Contains(issue, "group or other users") {
			t.Errorf("Settings trusted a writable endpoint or directory: %q", issue)
		}
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(controlPath(), 0666); err != nil {
		t.Fatal(err)
	}
	next, _, err := listenControl()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if info, err := os.Stat(controlPath()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("the new endpoint did not replace the writable stale file: %v, %v", info, err)
	}
}

func TestControlEndpointSymlinkIsRejected(t *testing.T) {
	isolateConfig(t)
	dir := filepath.Dir(controlPath())
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("keep"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, controlPath()); err != nil {
		t.Fatal(err)
	}
	ln, _, err := listenControl()
	if err == nil {
		ln.Close()
		t.Fatal("accepted a symlink as the stale endpoint")
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "keep" {
		t.Fatalf("symlink target changed: %q, %v", b, err)
	}
}

func TestControlAnchorRejectsForeignOwnerAndExtendedACL(t *testing.T) {
	if err := checkPrivateOwner(uint32(os.Geteuid()) + 1); err == nil {
		t.Fatal("accepted a foreign owner")
	}
	isolateConfig(t)
	ln, _, err := listenControl()
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	dir := filepath.Dir(controlPath())
	for _, path := range []string{dir, controlPath()} {
		out, err := exec.Command("chmod", "+a", "everyone allow write", path).CombinedOutput()
		if err != nil {
			t.Fatalf("grant extended permission: %v: %s", err, out)
		}
		window := &App{window: true}
		if issue := window.GetStatus().NetworkIssue; !strings.Contains(issue, "extended access permissions") {
			t.Fatalf("Settings did not reject the extended ACL: %q", issue)
		}
		next, _, err := listenControl()
		if err != nil {
			t.Fatal(err)
		}
		next.Close()
		if _, err := readPrivateFile(controlPath()); err != nil {
			t.Fatalf("daemon did not secure its endpoint: %v", err)
		}
	}
}
