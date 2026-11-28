package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Link volume. The device that plays the link owns one volume: its Volume slider
// (VolumePct, linear, plus an in-memory mute). The player takes changes live on
// stdin, so nothing restarts. A send-only client controls that same volume over a
// small line protocol on linkCtlPort, and while the stream is up its volume keys
// step it instead of the sender's own speakers. The receiver's own keys keep
// controlling its output, so the listener hears link volume × receiver volume.
//
// Protocol (one line each way): "get" | "step <±n>" | "mute" | "set <n>"
// → "vol <pct> <muted 0|1>"; anything else → "err".

var linkCtlPort = 45002 // a var so tests can use a free port

type volKey int

const (
	keyVolUp volKey = iota
	keyVolDown
	keyVolMute
)

const volumeKeyStep = 5 // percent per key press, matching the slider's step

// sendOnly reports whether this device only sends audio in the configured direction.
func sendOnly(cfg Config) bool {
	rs := rolesForDirection(cfg.Direction, isHost(cfg))
	return len(rs) == 1 && (rs[0] == roleHostCapServe || rs[0] == roleClientCapDial)
}

// remoteLinkVolume reports whether this device's volume control is the link
// volume held by the host it sends to.
func remoteLinkVolume(cfg Config) bool { return !isHost(cfg) && sendOnly(cfg) }

// playGain renders the receiver's link gain for the player (0.000–1.000).
func playGain(cfg Config, muted bool) string {
	if muted {
		return "0.000"
	}
	return gainArg(cfg)
}

func gainLine(gain string) string { return "gain " + gain + "\n" }

func volLine(pct int, muted bool) string {
	m := 0
	if muted {
		m = 1
	}
	return fmt.Sprintf("vol %d %d\n", pct, m)
}

func parseVolLine(line string) (pct int, muted bool, err error) {
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != "vol" || (f[2] != "0" && f[2] != "1") {
		return 0, false, fmt.Errorf("bad reply %q", line)
	}
	pct, err = strconv.Atoi(f[1])
	if err != nil || pct < 0 || pct > 100 {
		return 0, false, fmt.Errorf("bad reply %q", line)
	}
	return pct, f[2] == "1", nil
}

// ---- receiver: owns the volume ------------------------------------------

// setLinkIn records the running player's stdin, or clears it.
func (a *App) setLinkIn(w io.Writer) {
	a.linkMu.Lock()
	a.linkIn = w
	a.linkMu.Unlock()
}

// pushLinkGain sends a gain to the running player, if any. The player ramps to
// it across one render callback, so there is no restart and no click.
func (a *App) pushLinkGain(gain string) {
	a.linkMu.Lock()
	defer a.linkMu.Unlock()
	if a.linkIn == nil {
		return
	}
	if _, err := io.WriteString(a.linkIn, gainLine(gain)); err != nil {
		logf("event=link_gain_write_failed error=%v", err)
	}
}

// adjustLink applies one control command to the receiver's link volume and
// returns the result. An unknown command changes nothing.
func (a *App) adjustLink(cmd string) (pct int, muted bool, ok bool) {
	f := strings.Fields(cmd)
	a.mu.Lock()
	pct, muted = a.cfg.VolumePct, a.linkMuted
	changed := true
	switch {
	case len(f) == 1 && f[0] == "get":
		changed = false
	case len(f) == 1 && f[0] == "mute":
		muted = !muted
	case len(f) == 2 && (f[0] == "step" || f[0] == "set"):
		n, err := strconv.Atoi(f[1])
		if err != nil {
			a.mu.Unlock()
			return pct, muted, false
		}
		if f[0] == "step" {
			n += pct
		}
		pct, muted = min(100, max(0, n)), false // a volume change unmutes, as the OS keys do
	default:
		a.mu.Unlock()
		return pct, muted, false
	}
	a.cfg.VolumePct, a.linkMuted = pct, muted
	cfg := a.cfg
	a.mu.Unlock()
	if changed {
		a.pushLinkGain(playGain(cfg, muted))
		a.saveConfigSoon()
		logf("event=link_volume cmd=%q pct=%d muted=%t", cmd, pct, muted)
	}
	return pct, muted, true
}

// saveConfigSoon coalesces the saves from a held key into one write.
func (a *App) saveConfigSoon() {
	a.linkMu.Lock()
	defer a.linkMu.Unlock()
	if a.saveTimer != nil {
		a.saveTimer.Stop()
	}
	a.saveTimer = time.AfterFunc(time.Second, func() {
		a.mu.Lock()
		a.saveConfig()
		a.mu.Unlock()
	})
}

// linkCtlAddr is where the receiver serves link control: the same address its
// player binds, so it is reachable exactly where the audio is.
func linkCtlAddr() string {
	ip := os.Getenv("HEARKEN_PLAY_BIND_IP")
	if ip == "" {
		ip = "0.0.0.0"
	}
	return net.JoinHostPort(ip, strconv.Itoa(linkCtlPort))
}

// serveLinkControl answers link-control commands until ctx ends, retrying the
// bind while the port is taken.
func (a *App) serveLinkControl(ctx context.Context, addr string) {
	defer a.wg.Done()
	for ctx.Err() == nil {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			logf("event=link_control_unavailable addr=%s error=%v", addr, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		logf("event=link_control_listening addr=%s", addr)
		go func() { <-ctx.Done(); ln.Close() }()
		for {
			c, err := ln.Accept()
			if err != nil {
				break
			}
			go a.linkControlConn(ctx, c)
		}
	}
}

func (a *App) linkControlConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	r := bufio.NewReader(io.LimitReader(c, 1<<20))
	for {
		c.SetReadDeadline(time.Now().Add(30 * time.Second)) // the sender polls every few seconds
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		reply := "err\n"
		if pct, muted, ok := a.adjustLink(strings.TrimSpace(line)); ok {
			reply = volLine(pct, muted)
		}
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.WriteString(c, reply); err != nil {
			return
		}
	}
}

// ---- sender: controls the receiver's volume ---------------------------------

// linkCommand sends one command to the receiver and records the volume it
// reports. One reconnect covers a connection the receiver has since dropped.
func (a *App) linkCommand(peer, cmd string) (pct int, muted bool, err error) {
	a.ctlMu.Lock()
	defer a.ctlMu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		if a.ctlConn == nil {
			c, derr := net.DialTimeout("tcp", net.JoinHostPort(peer, strconv.Itoa(linkCtlPort)), 1500*time.Millisecond)
			if derr != nil {
				err = derr
				break
			}
			a.ctlConn, a.ctlReader = c, bufio.NewReader(c)
		}
		a.ctlConn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
		var line string
		if _, err = io.WriteString(a.ctlConn, cmd+"\n"); err == nil {
			line, err = a.ctlReader.ReadString('\n')
		}
		if err == nil {
			pct, muted, err = parseVolLine(line)
			if err == nil {
				a.mu.Lock()
				a.remotePct, a.linkMuted = pct, muted
				a.mu.Unlock()
				a.ctlOK.Store(true)
				return pct, muted, nil
			}
		}
		a.ctlConn.Close()
		a.ctlConn = nil
	}
	if a.ctlOK.Swap(false) {
		logf("event=link_control_lost peer=%s error=%v", peer, err)
	}
	return 0, false, err
}

func (a *App) closeLinkControl() {
	a.ctlMu.Lock()
	if a.ctlConn != nil {
		a.ctlConn.Close()
		a.ctlConn = nil
	}
	a.ctlMu.Unlock()
	a.ctlOK.Store(false)
}

// pollLinkVolume keeps the sender's view of the link volume current, so its UI
// and tray follow changes made on the receiver, and so the keys are taken over
// only while the receiver answers.
func (a *App) pollLinkVolume(ctx context.Context, peer string) {
	defer a.wg.Done()
	defer a.closeLinkControl()
	for {
		a.linkCommand(peer, "get")
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// noteCaptureLine tracks whether the capture helper holds a connection to the
// peer, from its own "connected" / "link down" lines.
func (a *App) noteCaptureLine(line string) {
	switch {
	case line == "connected":
		a.linkUp.Store(true)
	case strings.HasPrefix(line, "link down"):
		a.linkUp.Store(false)
	}
}

func keyCommand(k volKey) string {
	switch k {
	case keyVolUp:
		return "step " + strconv.Itoa(volumeKeyStep)
	case keyVolDown:
		return "step -" + strconv.Itoa(volumeKeyStep)
	default:
		return "mute"
	}
}

// volumeKeyFilter runs on the OS hook thread and must return at once. It reports
// whether to swallow the key: only while the stream is up and the receiver
// answers, so a sender away from its listener keeps its ordinary keys.
func (a *App) volumeKeyFilter(k volKey, down bool) bool {
	if !a.linkUp.Load() || !a.ctlOK.Load() {
		return false
	}
	if down {
		select {
		case a.keyCh <- k:
		default: // a burst beyond the queue is dropped rather than blocking input
		}
	}
	return true
}

// syncVolumeKeys installs the volume-key hook exactly while it could act: the
// setting is on, the bridge is running, and this device only sends to a host.
func (a *App) syncVolumeKeys() {
	a.mu.Lock()
	want := a.cfg.VolumeKeys && a.active && remoteLinkVolume(a.cfg)
	a.mu.Unlock()
	a.keyOnce.Do(func() {
		a.keyCh = make(chan volKey, 16)
		go func() {
			for k := range a.keyCh {
				a.mu.Lock()
				p := a.cfg.PeerIP
				a.mu.Unlock()
				if _, _, err := a.linkCommand(p, keyCommand(k)); err != nil {
					logf("event=link_volume_key_failed key=%d error=%v", k, err)
				}
			}
		}()
	})
	if err := setVolumeKeyHook(want, a.volumeKeyFilter); err != nil {
		logf("event=volume_keys_unavailable error=%v", err)
	}
}

// SetVolumeKeys turns the volume-key takeover on or off.
func (a *App) SetVolumeKeys(on bool) string {
	if a.daemon != "" {
		var r string
		json.Unmarshal(a.rpc("SetVolumeKeys", on), &r)
		return r
	}
	a.mu.Lock()
	a.cfg.VolumeKeys = on
	a.saveConfig()
	a.mu.Unlock()
	a.syncVolumeKeys()
	return "saved"
}
