package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

// The receive-only player owns the link volume: supervision must give it the live
// gain channel, and a player launched mid-run must start at the current volume,
// not the volume captured when the bridge started.
func TestReceiverPlayerStartsAtCurrentLinkVolume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	app := NewApp()
	stale := defaultConfig()
	stale.Role, stale.Direction, stale.VolumePct = "host", "clientToHost", 35
	if !takesLiveGain(roleHostPlayServe, stale) {
		t.Fatal("the receive-only player is not given the live gain channel")
	}
	both := stale
	both.Direction = "both"
	if takesLiveGain(roleHostPlayServe, both) {
		t.Fatal("the ffmpeg player (Both) would be given gain lines on its stdin")
	}
	app.cfg = stale
	app.cfg.VolumePct = 80
	cmd, _ := app.buildCmd(context.Background(), roleHostPlayServe, stale)
	if cmd == nil || cmd.Args[len(cmd.Args)-1] != "0.800" {
		t.Fatalf("player launched with %v, want gain 0.800", cmd)
	}
	app.linkMuted = true
	cmd, _ = app.buildCmd(context.Background(), roleHostPlayServe, stale)
	if cmd.Args[len(cmd.Args)-1] != "0.000" {
		t.Fatalf("muted link launched the player at %s", cmd.Args[len(cmd.Args)-1])
	}
}

// A volume change made while the direction is changing must be applied in the
// mode the bridge ends up in. Taking the old receive-only path would report the
// change while the new (Both) player keeps playing at the old gain.
func TestSetVolumeSerializesDirectionChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no helpers installed, so the restart cannot launch anything
	app := NewApp()
	app.cfg.Role, app.cfg.Direction, app.cfg.VolumePct = "host", "clientToHost", 80
	app.active = true // a running receive-only bridge
	sink := &lineSink{}
	app.setLinkIn(sink) // the receive-only player's live gain channel

	app.life.Lock() // a direction change has begun
	done := make(chan string, 1)
	go func() { done <- app.SetVolume(0) }()
	select {
	case r := <-done:
		app.life.Unlock()
		t.Fatalf("SetVolume acted during the transition, through the old mode: %q (player got %q)", r, sink.last())
	case <-time.After(150 * time.Millisecond):
	}
	// The production transition: change direction, stop, start again.
	restart := app.reconfigureLocked(func(c *Config) { c.Direction = "both" })
	app.setLinkIn(nil) // the Both player (ffmpeg) has no live gain channel
	app.life.Unlock()
	if !strings.Contains(restart, "Missing dependencies") {
		t.Fatalf("test restart was not contained: %q", restart)
	}
	var r string
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SetVolume never finished after the transition (lifecycle deadlock)")
	}
	if strings.Contains(r, "Link volume") || sink.last() != "" {
		t.Fatalf("volume applied through the live receive-only path: %q, player got %q", r, sink.last())
	}
	// The Both player is ffmpeg, launched by buildCmd with gainArg of the run's config.
	play := ffmpegPlay(context.Background(), "tcp://0.0.0.0:45001?listen=1", "0", gainArg(app.cfg))
	if app.cfg.VolumePct != 0 || !slices.Contains(play.Args, "volume=0.000") {
		t.Fatalf("the Both player would launch with %v (stored %d), want volume=0.000", play.Args, app.cfg.VolumePct)
	}
}
