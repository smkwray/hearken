package main

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points every OS's config directory at a temporary directory for the
// whole test process, so neither a test nor a timer that outlives one (the
// debounced config save) can write a real installation's config. Per-test
// overrides restore to this directory, never to the real one.
func TestMain(m *testing.M) {
	maybeRunAudioHelper()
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
