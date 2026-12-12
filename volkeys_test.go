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

// isolateConfig points every OS's config directory at a temp dir, so a test that
// saves config can never touch a real installation's (on Windows that is
// %AppData%, which HOME does not move).
func isolateConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	if p := configPath(); !strings.HasPrefix(p, dir) {
		t.Fatalf("config path %s escapes the test directory", p)
	}
}

// startReceiver runs a receiver's link-control server on a free loopback port.
func startReceiver(t *testing.T, pct int) (*App, *lineSink, context.CancelFunc) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	old := linkCtlPort
	linkCtlPort = port
	t.Cleanup(func() { linkCtlPort = old })

	rx := NewApp()
	rx.cfg.VolumePct = pct
	sink := &lineSink{}
	rx.setLinkIn(sink)
	ctx, cancel := context.WithCancel(context.Background())
	rx.wg.Add(1)
	go func() {
		defer rx.wg.Done()
		rx.serveLinkControl(ctx, ln, linkPolicy{})
	}()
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
	isolateConfig(t)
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
		pct, muted, err := tx.linkCommand(context.Background(), "127.0.0.1", keyCommand(s.k))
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
	if pct, _, _ := tx.linkCommand(context.Background(), "127.0.0.1", "get"); pct != 60 {
		t.Fatalf("sender sees %d after the receiver set 60", pct)
	}
	if pct, _, _ := tx.linkCommand(context.Background(), "127.0.0.1", "step 50"); pct != 100 {
		t.Fatalf("step past the top gave %d, want 100", pct)
	}
	if pct, _, _ := tx.linkCommand(context.Background(), "127.0.0.1", "set -4"); pct != 0 {
		t.Fatalf("set below zero gave %d, want 0", pct)
	}
	if _, _, err := tx.linkCommand(context.Background(), "127.0.0.1", "louder please"); err == nil {
		t.Fatal("an unknown command was accepted")
	}
	if rx.cfg.VolumePct != 0 || rx.linkMuted || sink.last() != "gain 0.000" {
		t.Fatalf("an unknown command changed the receiver: %d %t %q", rx.cfg.VolumePct, rx.linkMuted, sink.last())
	}

	// The receiver persists the volume, so it survives its own restart.
	tx.linkCommand(context.Background(), "127.0.0.1", "set 45")
	deadline := time.Now().Add(3 * time.Second)
	for {
		var saved Config
		b, err := os.ReadFile(configPath())
		if err == nil && json.Unmarshal(b, &saved) == nil && saved.VolumePct == 45 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("receiver volume was not saved: %s %v", b, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// While the takeover is on, no volume key may reach the OS, even when the
// receiver is not answering or the queue is full: on Windows a volume key
// unmutes the speakers, which is exactly the audio this setting keeps off them.
// The filter runs on the OS hook thread, so it must never block.
func TestTakenKeysNeverReachTheOS(t *testing.T) {
	keys := make(chan volKey, 2)
	f := keyFilter(keys)
	done := make(chan bool)
	go func() {
		ok := true
		for _, k := range []volKey{keyVolUp, keyVolDown, keyVolMute, keyVolUp} { // one more than fits
			ok = f(k, true) && f(k, false) && ok
		}
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("a volume key was passed to the OS")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the hook filter blocked on a full queue")
	}
	if len(keys) != 2 || <-keys != keyVolUp || <-keys != keyVolDown {
		t.Fatal("presses were not queued in order (key up must not be queued)")
	}
}

// A change whose reply is lost must not be applied twice: resending "mute" would
// unmute, resending a step would double it. Reads may still reconnect.
func TestLinkCommandDoesNotReplayMutation(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	old := linkCtlPort
	linkCtlPort = ln.Addr().(*net.TCPAddr).Port
	defer func() { linkCtlPort = old }()
	var mu sync.Mutex
	pct, muted, applied, dropNext := 35, false, 0, true
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					mu.Lock()
					switch f := strings.Fields(line); f[0] {
					case "mute":
						muted, applied = !muted, applied+1
					case "step":
						var n int
						fmt.Sscan(f[1], &n)
						pct, applied = pct+n, applied+1
					}
					drop := dropNext && f0(line) != "get"
					if drop {
						dropNext = false
					}
					reply := volLine(pct, muted)
					mu.Unlock()
					if drop {
						return // applied, but the reply is lost
					}
					c.Write([]byte(reply))
				}
			}(c)
		}
	}()
	tx := &App{}
	for _, cmd := range []string{"mute", "step 5"} {
		mu.Lock()
		applied, dropNext = 0, true
		mu.Unlock()
		_, _, err := tx.linkCommand(context.Background(), "127.0.0.1", cmd)
		if err == nil {
			t.Fatalf("%s: a lost reply was reported as confirmed", cmd)
		}
		mu.Lock()
		n := applied
		mu.Unlock()
		if n != 1 {
			t.Fatalf("%s applied %d times", cmd, n)
		}
	}
	if !muted || pct != 40 || !tx.linkMuted || tx.remotePct != 40 {
		t.Fatalf("receiver %d/%t, sender view %d/%t; want 40/true on both", pct, muted, tx.remotePct, tx.linkMuted)
	}
	if !tx.ctlOK.Load() {
		t.Fatal("the read-only refresh did not reconnect")
	}
}

func f0(line string) string {
	if f := strings.Fields(line); len(f) > 0 {
		return f[0]
	}
	return ""
}

type fakeOutput struct {
	def     string
	muted   map[string]bool
	fail    bool // the default device cannot be read
	failSet bool // the mute cannot be set
}

func (f *fakeOutput) defaultDevice() (string, bool, error) {
	if f.fail {
		return "", false, fmt.Errorf("no output device")
	}
	return f.def, f.muted[f.def], nil
}

func (f *fakeOutput) setMute(id string, m bool) error {
	if f.failSet {
		return fmt.Errorf("mute refused")
	}
	f.muted[id] = m
	return nil
}

// The sender's speakers must stay silent for the whole stream: whatever becomes
// the default output is muted, and anything that unmutes it is undone. Stopping
// must put back exactly what was there, without unmuting a device that was muted.
func TestMuteHoldSilencesEveryDefaultOutputAndRestores(t *testing.T) {
	out := &fakeOutput{def: "speakers", muted: map[string]bool{"speakers": false, "headset": true, "dock": false}}
	h := &muteHold{out: out, prior: map[string]bool{}}
	h.step()
	if !out.muted["speakers"] {
		t.Fatal("default output left playing")
	}
	out.muted["speakers"] = false // a touchpad volume gesture unmutes it
	h.step()
	if !out.muted["speakers"] {
		t.Fatal("an unmute during the stream was not undone")
	}
	out.def = "headset" // already muted
	h.step()
	out.def = "dock"
	h.step()
	h.step() // held muted: must not be mistaken for its state before the stream
	if !out.muted["dock"] {
		t.Fatal("a new default output was left playing")
	}
	out.fail = true
	h.step()                     // no device: nothing recorded, nothing changed
	out.muted["headset"] = false // unmuted elsewhere just before the stream stops
	h.release()
	if out.muted["speakers"] || out.muted["dock"] {
		t.Fatalf("release did not restore unmuted devices: %v", out.muted)
	}
	if !out.muted["headset"] {
		t.Fatal("release left unmuted a device that was muted before the stream")
	}
}

func TestChildHelperProcess(t *testing.T) {
	if os.Getenv("HEARKEN_TEST_LINK_CHILD") != "1" {
		return
	}
	got := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(os.Stdin).ReadString('\n'); got <- line }()
	select {
	case line := <-got:
		fmt.Fprintln(os.Stderr, "received "+strings.TrimSpace(line))
	case <-time.After(3 * time.Second):
		fmt.Fprintln(os.Stderr, "received nothing")
		os.Exit(0) // the stdin reader would keep the process alive
	}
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

// A player that restarts (reconnect, output change) must play the current link
// volume, not the one the bridge started with, without waiting for another key.
func TestLinkGainSurvivesPlayerRestart(t *testing.T) {
	isolateConfig(t)
	rx := &App{bridgeStart: time.Now(), cfg: defaultConfig()}
	rx.cfg.VolumePct = 0
	attachOnly := func() {}
	for _, step := range []struct{ change, want string }{
		{"", "0.000"},
		{"set 80", "0.800"}, // changed while no player was attached
		{"mute", "0.000"},
		{"step 5", "0.850"},
	} {
		if step.change != "" {
			rx.adjustLink(step.change)
		}
		log := runLinkChild(t, rx, roleHostPlayServe, true, attachOnly)
		if !strings.Contains(log, `msg="received gain `+step.want+`"`) {
			t.Fatalf("after %q the restarted player did not start at %s:\n%s", step.change, step.want, log)
		}
	}
	if rx.linkIn != nil {
		t.Fatal("gain channel outlived the player")
	}
}

// Concurrent changes (several control connections, the receiver's own slider)
// must leave the player at the volume that is reported, never an older one.
func TestLinkGainConcurrentUpdates(t *testing.T) {
	isolateConfig(t)
	rx := &App{cfg: defaultConfig()}
	sink := &lineSink{}
	rx.setLinkIn(sink)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			rx.adjustLink(fmt.Sprintf("set %d", n))
		}(i)
	}
	wg.Wait()
	rx.flushConfigSave()
	if want := strings.TrimSuffix(gainLine(playGain(rx.cfg, rx.linkMuted)), "\n"); sink.last() != want {
		t.Fatalf("player left at %q while the reported volume is %d", sink.last(), rx.cfg.VolumePct)
	}
}

type fakeHook struct {
	mu      sync.Mutex
	on      bool
	enabled chan struct{} // closed when an enabling call reaches the hook
	release chan struct{} // an enabling call waits on this
}

func (h *fakeHook) install(on bool, _ func(volKey, bool) bool) error {
	if on && h.enabled != nil {
		close(h.enabled)
		h.enabled = nil
		<-h.release
	}
	h.mu.Lock()
	h.on = on
	h.mu.Unlock()
	return nil
}

func (h *fakeHook) isOn() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.on }

func withSeams(t *testing.T, hook func(bool, func(volKey, bool) bool) error, out func() (localOutput, func(), error)) {
	t.Helper()
	oldHook, oldOut := installKeyHook, openOutput
	installKeyHook, openOutput = hook, out
	t.Cleanup(func() { installKeyHook, openOutput = oldHook, oldOut })
}

func (a *App) issue() string { a.mu.Lock(); defer a.mu.Unlock(); return a.takeoverIssue }

func streamingClient(t *testing.T) *App {
	isolateConfig(t)
	a := NewApp()
	a.cfg.Role, a.cfg.Direction, a.cfg.PeerIP, a.cfg.VolumeKeys = "client", "clientToHost", "127.0.0.1", true
	a.active = true
	a.keyCh = make(chan volKey, 16)
	return a
}

// A takeover being switched on while the bridge stops must not survive the stop:
// that would leave the speakers muted and the keys swallowed with nothing running.
func TestTakeoverLifecycle(t *testing.T) {
	hook := &fakeHook{enabled: make(chan struct{}), release: make(chan struct{})}
	out := &fakeOutput{def: "speakers", muted: map[string]bool{"speakers": false}}
	withSeams(t, hook.install, func() (localOutput, func(), error) { return out, func() {}, nil })
	a := streamingClient(t)
	a.cfg.VolumeKeys = false

	enabled := hook.enabled
	result := make(chan string, 1)
	go func() { result <- a.SetVolumeKeys(true) }()
	select {
	case <-enabled: // paused inside the enabling call
	case r := <-result:
		t.Fatalf("SetVolumeKeys returned before installing the hook: %s", r)
	case <-time.After(5 * time.Second):
		t.Fatal("SetVolumeKeys did not reach the hook")
	}
	stopped := make(chan struct{})
	go func() { a.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop finished while an enabling call was still in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(hook.release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not finish after the hook was released")
	}
	if hook.isOn() || a.holdStop != nil {
		t.Fatalf("takeover outlived Stop: hook=%t hold=%t", hook.isOn(), a.holdStop != nil)
	}
	if out.muted["speakers"] {
		t.Fatal("Stop did not give the speakers back")
	}
}

// If the speakers cannot be muted the problem must be reported, not hidden, and
// a later attempt must be able to take over once it works.
func TestMuteHoldFailureRecovery(t *testing.T) {
	hook := &fakeHook{}
	out := &fakeOutput{def: "speakers", muted: map[string]bool{"speakers": false}}
	broken := true
	withSeams(t, hook.install, func() (localOutput, func(), error) {
		if broken {
			return nil, nil, fmt.Errorf("audio service unavailable")
		}
		return out, func() {}, nil
	})
	a := streamingClient(t)
	a.SetVolumeKeys(true)
	if a.issue() == "" || a.holdStop != nil {
		t.Fatalf("failure not reported (issue %q, hold running %t)", a.issue(), a.holdStop != nil)
	}
	if !hook.isOn() {
		t.Fatal("keys were not taken although only the mute failed")
	}
	broken = false
	a.SetVolumeKeys(true)
	if a.issue() != "" || a.holdStop == nil || !out.muted["speakers"] {
		t.Fatalf("takeover did not recover: issue %q", a.issue())
	}
	a.Stop()
	if out.muted["speakers"] || hook.isOn() {
		t.Fatal("Stop did not release a recovered takeover")
	}
}

// Turning the setting off while the bridge keeps streaming must hand the machine
// straight back: its keys reach the OS again and its speakers return to their
// state before the takeover, so headphones plugged into it can be used.
func TestTakeoverOffWhileStreamingGivesOutputBack(t *testing.T) {
	hook := &fakeHook{}
	out := &fakeOutput{def: "speakers", muted: map[string]bool{"speakers": false}}
	withSeams(t, hook.install, func() (localOutput, func(), error) { return out, func() {}, nil })
	a := streamingClient(t)
	a.SetVolumeKeys(true)
	if !hook.isOn() || !out.muted["speakers"] {
		t.Fatal("takeover did not start")
	}
	a.SetVolumeKeys(false)
	if hook.isOn() || out.muted["speakers"] || a.holdStop != nil {
		t.Fatalf("output not handed back: hook=%t muted=%t", hook.isOn(), out.muted["speakers"])
	}
	if !a.active {
		t.Fatal("turning the setting off stopped the bridge")
	}
}

// The takeover must not claim the speakers are muted when the first attempt to
// mute them failed, whether reading the device or setting its mute, and it must
// take over once the device works again.
func TestMuteHoldInitialStepFailureRecovery(t *testing.T) {
	for _, mode := range []string{"device unreadable", "mute refused"} {
		hook := &fakeHook{}
		out := &fakeOutput{def: "speakers", muted: map[string]bool{"speakers": false}}
		out.fail, out.failSet = mode == "device unreadable", mode == "mute refused"
		withSeams(t, hook.install, func() (localOutput, func(), error) { return out, func() {}, nil })
		a := streamingClient(t)
		a.SetVolumeKeys(true)
		if a.issue() == "" || a.holdStop != nil {
			t.Fatalf("%s: reported ready (issue %q, hold running %t)", mode, a.issue(), a.holdStop != nil)
		}
		out.fail, out.failSet = false, false
		a.SetVolumeKeys(true)
		if a.issue() != "" || a.holdStop == nil || !out.muted["speakers"] {
			t.Fatalf("%s: did not recover (issue %q, muted %t)", mode, a.issue(), out.muted["speakers"])
		}
		a.Stop()
		if out.muted["speakers"] {
			t.Fatalf("%s: Stop did not restore the speakers", mode)
		}
	}
}

// receiverAt runs a receiver's link control on its own free loopback port.
func receiverAt(t *testing.T, pct int) (*App, string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	rx := NewApp()
	rx.cfg.VolumePct = pct
	ctx, cancel := context.WithCancel(context.Background())
	rx.wg.Add(1)
	go func() {
		defer rx.wg.Done()
		rx.serveLinkControl(ctx, ln, linkPolicy{})
	}()
	waitFor(t, "receiver never listened", func() bool {
		c, err := net.Dial("tcp4", addr)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	t.Cleanup(func() { cancel(); rx.wg.Wait(); rx.flushConfigSave() })
	return rx, addr
}

// After the sender switches to another host, every command must reach the new
// host: a cached connection to the old one must not be reused, and a volume
// request made around the switch must not land on the old host.
func TestLinkControlStaysWithSelectedPeer(t *testing.T) {
	isolateConfig(t)
	rxA, addrA := receiverAt(t, 35)
	rxB, addrB := receiverAt(t, 20)
	old := linkCtlTarget
	linkCtlTarget = func(peer string) string { return map[string]string{"A": addrA, "B": addrB}[peer] }
	t.Cleanup(func() { linkCtlTarget = old })

	tx := NewApp()
	tx.cfg.Role, tx.cfg.Direction = "client", "clientToHost"
	if pct, _, err := tx.linkCommand(context.Background(), "A", "get"); err != nil || pct != 35 {
		t.Fatalf("A: %d %v", pct, err)
	}
	if pct, _, err := tx.linkCommand(context.Background(), "B", "set 80"); err != nil || pct != 80 || rxB.cfg.VolumePct != 80 {
		t.Fatalf("command for B went elsewhere: reply %d, B has %d, err %v", pct, rxB.cfg.VolumePct, err)
	}
	if rxA.cfg.VolumePct != 35 {
		t.Fatalf("A changed to %d by a command for B", rxA.cfg.VolumePct)
	}

	// A slider request issued while a peer change is in progress waits for it and
	// then controls the new run's host.
	tx.runPeer = "A"
	tx.runContext = context.Background()
	tx.life.Lock() // a transition is in progress
	done := make(chan string)
	go func() { done <- tx.SetVolume(60) }()
	select {
	case r := <-done:
		t.Fatalf("SetVolume ran during a lifecycle transition: %s", r)
	case <-time.After(100 * time.Millisecond):
	}
	tx.mu.Lock()
	tx.cfg.PeerIP = "B"
	tx.mu.Unlock()
	tx.runPeer = "B" // the new run
	tx.life.Unlock()
	if r := <-done; !strings.Contains(r, "60") {
		t.Fatalf("SetVolume: %s", r)
	}
	if rxB.cfg.VolumePct != 60 || rxA.cfg.VolumePct != 35 {
		t.Fatalf("after the switch A=%d B=%d, want A=35 B=60", rxA.cfg.VolumePct, rxB.cfg.VolumePct)
	}
}
