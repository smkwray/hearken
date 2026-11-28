package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReceiveOnlyHostUsesDefaultOutputHelper(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("HEARKEN_PLAY_BIND_IP", "192.0.2.1")
	app := NewApp()
	cfgFile := configPath()
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGE_PLAYOUT_MS", "99") // A launcher environment must not override the saved setting.
	for _, tc := range []struct {
		json string
		want int
	}{
		{"{}", 140},
		{"{\"playoutMs\":0}", 140},
		{"{\"playoutMs\":450}", 240},
		{"{\"playoutMs\":1}", 50},
		{"{\"playoutMs\":185}", 185},
	} {
		if err := os.WriteFile(cfgFile, []byte(tc.json), 0600); err != nil {
			t.Fatal(err)
		}
		if got := app.loadConfig().PlayoutMs; got != tc.want {
			t.Fatalf("%s: playout=%d, want %d", tc.json, got, tc.want)
		}
	}
	cfg := app.loadConfig()
	cfg.Direction = "win2mac" // Also exercise configs saved before role-based names.
	if deps := checkDeps(cfg); !slices.Equal(deps, []string{"hear-play"}) {
		t.Fatalf("missing dependencies: %v", deps)
	}
	player := filepath.Join(tmp, "audio-bridge", "hear-play")
	if err := os.MkdirAll(filepath.Dir(player), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(player, nil, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"win2mac", "clientToHost"} {
		cfg.Direction = dir
		roles := rolesForDirection(dir, isHost(cfg))
		if !slices.Equal(roles, []role{roleHostPlayServe}) || len(checkDeps(cfg)) != 0 {
			t.Fatalf("%s: roles=%v deps=%v", dir, roles, checkDeps(cfg))
		}
		cmd, retry := app.buildCmd(context.Background(), roles[0], cfg)
		want := []string{player, "192.0.2.1", "45001", "8000", "1.000"}
		if !retry || cmd == nil || !slices.Equal(cmd.Args, want) {
			t.Fatalf("%s: command=%v retry=%t", dir, cmd, retry)
		}
		if !slices.Contains(cmd.Environ(), "BRIDGE_PLAYOUT_MS=185") {
			t.Fatalf("%s: command did not receive the saved playout target", dir)
		}
	}
	cfg.Direction = "both"
	if receiveOnlyMacHost(cfg) {
		t.Fatal("duplex playback must avoid the capture aggregate")
	}
}
