package main

import (
	"bytes"
	"context"
	"io"
	"net"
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
		cmd, retry := app.buildCmd(context.Background(), planAudio(roles[0], linkPolicy{bind: "0.0.0.0"}, cfg), cfg)
		want := []string{player, "0.0.0.0", "45001", "8000", "1.000"}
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

func TestMacAudioPathCommands(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	helperDir := filepath.Join(tmp, "audio-bridge")
	if err := os.MkdirAll(helperDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperDir, "find-output-index"), []byte("#!/bin/sh\nprintf '1\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	old := deviceTailscaleIP
	t.Cleanup(func() { deviceTailscaleIP = old })
	deviceTailscaleIP = func() string { return "100.64.0.1" }
	for _, tc := range []struct {
		name, mode, bind, peer string
		encrypted              bool
		capturePort, playPort  string
	}{
		{"plain", modeLAN, "0.0.0.0", "192.0.2.1", false, "45000", "45001"},
		{"tailscale", modeTailscale, "100.64.0.1", "100.64.0.2", false, "45000", "45001"},
		{"encrypted", modeLAN, loopIP, loopIP, true, "45100", "45101"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Role, cfg.Direction, cfg.NetworkMode, cfg.Encrypt = "host", "both", tc.mode, tc.encrypted
			cfg.hostCode = formatPairing(testLinkKey)
			cfg.PeerIP = tc.peer
			policy, err := planLink(cfg)
			if err != nil {
				t.Fatal(err)
			}
			app := &App{cfg: cfg}
			path := planAudio(roleHostCapServe, policy, cfg)
			if (path.relay != nil) != tc.encrypted {
				t.Fatalf("relay selection: %+v", path)
			}
			capture, _ := app.buildCmd(ctx, path, cfg)
			want := []string{tc.capturePort, blackholeUID, tc.bind}
			if tc.encrypted {
				want = append(want, "--relay")
			}
			if !slices.Equal(capture.Args[1:], want) {
				t.Fatalf("capture args = %v, want %v", capture.Args[1:], want)
			}
			path = planAudio(roleHostPlayServe, policy, cfg)
			const socket = "play.sock"
			wantListen := "tcp://" + tc.bind + ":" + tc.playPort + "?listen=1&timeout=8000000"
			if tc.encrypted {
				path.relay.localSocket = socket
				wantListen = "unix:" + socket
			}
			play, _ := app.buildCmd(ctx, path, cfg)
			if play == nil || !slices.Contains(play.Args, wantListen) ||
				(tc.encrypted && !slices.Contains(play.Args, "-listen")) {
				t.Fatalf("duplex player command = %v", play)
			}
			cfg.Direction = "clientToHost"
			play, _ = app.buildCmd(ctx, path, cfg)
			wantPlayer := []string{tc.bind, tc.playPort, "8000", "1.000"}
			if tc.encrypted {
				wantPlayer = []string{"--unix", socket, "8000", "1.000", "--recv-buffer", "4096"}
			}
			if !slices.Equal(play.Args[1:], wantPlayer) {
				t.Fatalf("receive-only player command = %v", play.Args)
			}
			cfg.Role, cfg.Direction = "client", "hostToClient"
			path = planAudio(roleClientPlayDial, policy, cfg)
			wantDial := "tcp://" + tc.peer + ":" + tc.capturePort + "?timeout=8000000"
			if tc.mode == modeTailscale {
				wantDial += "&local_addr=" + tc.bind
			} else if tc.encrypted {
				path.relay.localSocket = socket
				wantDial = "unix:" + socket
			}
			play, _ = app.buildCmd(ctx, path, cfg)
			if play == nil || !slices.Contains(play.Args, wantDial) || (tc.encrypted && slices.Contains(play.Args, "-listen")) {
				t.Fatalf("dialing player command = %v", play)
			}
		})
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
	cmd, _ := app.buildCmd(context.Background(), planAudio(roleHostPlayServe, linkPolicy{bind: "0.0.0.0"}, stale), stale)
	if cmd == nil || cmd.Args[len(cmd.Args)-1] != "0.800" {
		t.Fatalf("player launched with %v, want gain 0.800", cmd)
	}
	app.linkMuted = true
	cmd, _ = app.buildCmd(context.Background(), planAudio(roleHostPlayServe, linkPolicy{bind: "0.0.0.0"}, stale), stale)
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
	restart := app.reconfigureLocked(func(c *Config) { c.Direction = "both" }, false)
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

func TestBusyControlPortLeavesAudioRunning(t *testing.T) {
	isolateConfig(t)
	dir := abDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Both the legacy sweep and the player use test executables. The only real
	// listener is an ephemeral link-control port.
	t.Setenv("PATH", dir)
	marker := filepath.Join(dir, "player-started")
	t.Setenv("HEARKEN_TEST_MARKER", marker)
	if err := os.WriteFile(filepath.Join(dir, "pkill"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	player := []byte("#!/bin/sh\nprintf started > \"$HEARKEN_TEST_MARKER\"\nexec /bin/sleep 30\n")
	if err := os.WriteFile(filepath.Join(dir, "hear-play"), player, 0700); err != nil {
		t.Fatal(err)
	}
	busy, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	old := linkCtlPort
	linkCtlPort = busy.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { linkCtlPort = old })
	a := &App{cfg: Config{Role: "host", Direction: "clientToHost", NetworkMode: modeLAN}}
	if result := a.Start(); !strings.HasPrefix(result, "Started") {
		t.Fatalf("busy control port blocked audio Start: %q", result)
	}
	t.Cleanup(func() { a.Stop() })
	waitFor(t, "audio did not start with a busy control port", func() bool { return exists(marker) })
	waitFor(t, "busy control port was not reported", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return strings.Contains(a.networkIssues["control"], "Link volume unavailable")
	})
	busy.Close()
	tx := &App{}
	defer tx.closeLinkControl()
	deadline := time.Now().Add(7 * time.Second)
	for {
		if _, _, err := tx.linkCommand(context.Background(), loopIP, "get"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control never acquired the released port")
		}
		time.Sleep(25 * time.Millisecond)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || a.networkIssues["control"] != "" {
		t.Fatal("control retry did not clear its status with audio still active")
	}
}

func TestRelayUnixDialingPlayer(t *testing.T) {
	public := testListen(t, false)
	dir, err := os.MkdirTemp("", "hearken-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer removePlaybackSocket(dir)
	policy := linkPolicy{encrypted: true, key: testLinkKey}
	ctx, cancel := context.WithCancel(context.Background())
	r := audioRelay{role: roleClientPlayDial, policy: policy, target: public.Addr().String(),
		localSocket: filepath.Join(dir, "play"), readLimit: time.Second}
	if err := r.listen(ctx, 0); err != nil {
		cancel()
		t.Fatal(err)
	}
	a := &App{}
	a.wg.Add(1)
	go a.runRelay(ctx, r)
	defer func() { cancel(); a.wg.Wait() }()

	player, err := loopDial(ctx, "unix", r.localSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer player.Close()
	peer, err := confirmLink(testAccept(t, public), policy.key, false, "hear", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	pcm := bytes.Repeat([]byte{42, 1, 27, 9}, 960)
	if err := writeLink(peer, pcm); err != nil {
		t.Fatal(err)
	}
	player.SetDeadline(time.Now().Add(time.Second))
	got := make([]byte, len(pcm))
	if _, err := io.ReadFull(player, got); err != nil || !bytes.Equal(got, pcm) {
		t.Fatalf("Unix player did not receive the sealed peer's PCM: %v", err)
	}
}
