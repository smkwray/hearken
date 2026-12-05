package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMain points every OS's config directory at a temporary directory for the
// whole test process, so neither a test nor a timer that outlives one (the
// debounced config save) can write a real installation's config. Per-test
// overrides restore to this directory, never to the real one.
func TestMain(m *testing.M) {
	maybeRunAudioHelper()
	if len(os.Args) == 4 && os.Args[1] == "--test-network-probe" {
		if marker := os.Args[2]; marker != "" {
			f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil {
				f.Close()
				time.Sleep(30 * time.Second) // Force the first probe to time out.
			} else if !os.IsExist(err) {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		fmt.Println(os.Args[3])
		os.Exit(0)
	}
	if fixtureDir := os.Getenv("HEARKEN_CRASH_DIR"); fixtureDir != "" {
		os.Setenv("HOME", fixtureDir)
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "hearken-test-config-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, k := range []string{"HOME", "AppData", "XDG_CONFIG_HOME"} {
		os.Setenv(k, dir)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestNetworkHelperProbe(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const want = "network-play-v1"
	marker := filepath.Join(t.TempDir(), "first-attempt")
	if note := checkNetworkHelper(exe, want, "--test-network-probe", marker, want); note != "" {
		t.Fatalf("probe did not recover after a timeout: %s", note)
	}
	if note := checkNetworkHelper(exe, want, "--test-network-probe", "", "network-play-v0"); note != "Update "+filepath.Base(exe)+" for the selected network mode." {
		t.Fatalf("probe accepted an incompatible helper or reported the wrong issue: %q", note)
	}
}
