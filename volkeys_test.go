package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Only a client that only sends hands its volume to the link: it can reach the
// host it sends to. A receiving or bidirectional device keeps its own keys.
func TestOnlyPureSendingClientsControlTheLinkVolume(t *testing.T) {
	for _, tc := range []struct {
		role, dir string
		want      bool
	}{
		{"client", "clientToHost", true}, // Windows sender dialing a Mac listener
		{"client", "win2mac", true},      // legacy name for the same direction
		{"host", "hostToClient", false},  // a sending host cannot dial its client's control
		{"client", "hostToClient", false},
		{"host", "clientToHost", false}, // the receiver owns the volume and keeps its keys
		{"client", "both", false},
		{"host", "both", false},
	} {
		cfg := defaultConfig()
		cfg.Role, cfg.Direction = tc.role, tc.dir
		if got := remoteLinkVolume(cfg); got != tc.want {
			t.Errorf("%s %s: remoteLinkVolume=%t, want %t", tc.role, tc.dir, got, tc.want)
		}
	}
}

type lineSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *lineSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

func (s *lineSink) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lines) == 0 {
		return ""
	}
	return s.lines[len(s.lines)-1]
}

// startReceiver runs a receiver's link-control server on a free loopback port.
func startReceiver(t *testing.T, pct int) (*App, *lineSink, context.CancelFunc) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	old := linkCtlPort
	linkCtlPort = port
	t.Cleanup(func() { linkCtlPort = old })

	rx := NewApp()
	rx.cfg.VolumePct = pct
	sink := &lineSink{}
	rx.setLinkIn(sink)
	ctx, cancel := context.WithCancel(context.Background())
	rx.wg.Add(1)
	go rx.serveLinkControl(ctx, fmt.Sprintf("127.0.0.1:%d", port))
	deadline := time.Now().Add(3 * time.Second)
	for {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("receiver never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { cancel(); rx.wg.Wait() })
	return rx, sink, cancel
}

// The sender's keys must change the volume the receiver actually plays, live, and
// the sender must show the receiver's real value, not a copy of its own.
func TestSenderKeysChangeTheReceiversLiveVolume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rx, sink, _ := startReceiver(t, 35)
	tx := NewApp()
	tx.cfg.VolumePct = 100 // the sender's own setting must play no part

	steps := []struct {
		k     volKey
		pct   int
		muted bool
		gain  string
	}{
		{keyVolUp, 40, false, "gain 0.400"},
		{keyVolMute, 40, true, "gain 0.000"},
		{keyVolDown, 35, false, "gain 0.350"}, // a volume key unmutes, as the OS keys do
	}
	for _, s := range steps {
		pct, muted, err := tx.linkCommand("127.0.0.1", keyCommand(s.k))
		if err != nil {
			t.Fatalf("key %d: %v", s.k, err)
		}
		if pct != s.pct || muted != s.muted || rx.cfg.VolumePct != s.pct || rx.linkMuted != s.muted {
			t.Fatalf("key %d: sender sees %d/%t, receiver has %d/%t, want %d/%t",
				s.k, pct, muted, rx.cfg.VolumePct, rx.linkMuted, s.pct, s.muted)
		}
		if sink.last() != s.gain {
			t.Fatalf("key %d: player got %q, want %q", s.k, sink.last(), s.gain)
		}
		if tx.remotePct != s.pct || tx.linkMuted != s.muted {
			t.Fatalf("key %d: sender display %d/%t, want %d/%t", s.k, tx.remotePct, tx.linkMuted, s.pct, s.muted)
		}
	}
	if tx.cfg.VolumePct != 100 {
		t.Fatalf("sender's own volume changed to %d", tx.cfg.VolumePct)
	}

	// A change made on the receiver is what the sender's next poll reports.
	rx.adjustLink("set 60")
	if pct, _, _ := tx.linkCommand("127.0.0.1", "get"); pct != 60 {
		t.Fatalf("sender sees %d after the receiver set 60", pct)
	}
	if pct, _, _ := tx.linkCommand("127.0.0.1", "step 50"); pct != 100 {
		t.Fatalf("step past the top gave %d, want 100", pct)
	}
	if pct, _, _ := tx.linkCommand("127.0.0.1", "set -4"); pct != 0 {
		t.Fatalf("set below zero gave %d, want 0", pct)
	}
	if _, _, err := tx.linkCommand("127.0.0.1", "louder please"); err == nil {
		t.Fatal("an unknown command was accepted")
	}

	// The receiver persists the volume, so it survives its own restart.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var saved Config
		b, err := os.ReadFile(configPath())
		if err == nil && json.Unmarshal(b, &saved) == nil && saved.VolumePct == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("receiver volume was not saved: %s %v", b, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Keys are taken only while the stream is up and the receiver answers. A sender
// away from its listener, or paired with a receiver that has no link control (an
// older build), must keep its ordinary volume keys.
func TestSenderKeysPassThroughUnlessTheReceiverAnswers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, _, stopRx := startReceiver(t, 35)
	tx := NewApp()
	tx.keyCh = make(chan volKey, 4)
	tx.noteCaptureLine("connected")
	if tx.volumeKeyFilter(keyVolUp, true) {
		t.Fatal("key swallowed before the receiver answered")
	}
	if _, _, err := tx.linkCommand("127.0.0.1", "get"); err != nil {
		t.Fatal(err)
	}
	if !tx.volumeKeyFilter(keyVolUp, true) || !tx.volumeKeyFilter(keyVolUp, false) {
		t.Fatal("key down/up not taken while linked and answered")
	}
	if len(tx.keyCh) != 1 {
		t.Fatalf("queued %d presses, want 1 (key up is swallowed, not applied)", len(tx.keyCh))
	}
	tx.noteCaptureLine("link down (connection reset); retrying...")
	if tx.volumeKeyFilter(keyVolDown, true) {
		t.Fatal("key swallowed after the stream went down")
	}
	tx.noteCaptureLine("connected")
	stopRx()
	if _, _, err := tx.linkCommand("127.0.0.1", "get"); err == nil {
		t.Fatal("command succeeded with the receiver stopped")
	}
	if tx.volumeKeyFilter(keyVolDown, true) {
		t.Fatal("key swallowed after the receiver stopped answering")
	}
}

func TestChildHelperProcess(t *testing.T) {
	if os.Getenv("HEARKEN_TEST_LINK_CHILD") != "1" {
		return
	}
	fmt.Println("connected")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if line == "" {
		time.Sleep(500 * time.Millisecond) // no stdin: stay up long enough to be observed
	}
	fmt.Fprintln(os.Stderr, "received "+strings.TrimSpace(line))
}

func runLinkChild(t *testing.T, a *App, r role, liveGain bool, during func()) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestChildHelperProcess")
	cmd.Env = append(os.Environ(), "HEARKEN_TEST_LINK_CHILD=1")
	logPath := filepath.Join(t.TempDir(), "hearken.log")
	done := make(chan error, 1)
	go func() { done <- a.runChildWithTelemetry(cmd, logPath, r, 1, "", liveGain) }()
	during()
	if err := <-done; err != nil {
		t.Fatalf("child: %v", err)
	}
	b, _ := os.ReadFile(logPath)
	return string(b)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The production supervisor path must give the player a live gain channel, and
// must track the capture helper's link state from its own output.
func TestSupervisedChildrenCarryLinkState(t *testing.T) {
	rx := &App{bridgeStart: time.Now()}
	log := runLinkChild(t, rx, roleHostPlayServe, true, func() {
		waitFor(t, "player stdin never attached", func() bool {
			rx.linkMu.Lock()
			defer rx.linkMu.Unlock()
			return rx.linkIn != nil
		})
		rx.pushLinkGain("0.250")
	})
	if !strings.Contains(log, `msg="received gain 0.250"`) {
		t.Fatalf("player did not receive the gain:\n%s", log)
	}
	if rx.linkIn != nil {
		t.Fatal("gain channel outlived the player")
	}

	tx := &App{bridgeStart: time.Now()}
	sawUp := false
	runLinkChild(t, tx, roleClientCapDial, false, func() {
		waitFor(t, "link never reported up", tx.linkUp.Load)
		sawUp = true
	})
	if !sawUp || tx.linkUp.Load() {
		t.Fatal("link state did not follow the capture child")
	}
	if tx.linkIn != nil {
		t.Fatal("capture child was given a gain channel")
	}
}
