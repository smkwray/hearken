package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Link volume. The device that plays the link owns one volume: its Volume slider
// (VolumePct, linear, plus an in-memory mute). The player takes changes live on
// stdin, so nothing restarts. A send-only client controls that same volume over a
// small line protocol on linkCtlPort. With the volumeKeys setting on, a streaming
// client takes over its own output: its volume keys step the link volume and never
// reach the OS, and its speakers are held muted (capture is unaffected), so its
// audio plays only on the receiver. The receiver's own keys keep controlling its
// output, so the listener hears link volume × receiver volume.
//
// Protocol (one line each way): "get" | "step <±n>" | "mute" | "set <n>"
// → "vol <pct> <muted 0|1>"; anything else → "err".

var linkCtlPort = 45002 // a var so tests can use a free port

// Seams, replaced in tests.
var (
	installKeyHook = setVolumeKeyHook
	openOutput     = openLocalOutput
	linkCtlTarget  = func(peer string) string { return net.JoinHostPort(peer, strconv.Itoa(linkCtlPort)) }
)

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

// takesLiveGain reports whether a role's child is the player that owns the link
// volume, and so is given the live gain channel.
func takesLiveGain(r role, cfg Config) bool { return r == roleHostPlayServe && receiveOnlyMacHost(cfg) }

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

// publishGain writes the receiver's current link gain to the running player, if
// any. The state is read after taking linkMu, so whichever publisher writes last
// writes the newest state, and concurrent changes cannot land out of order. The
// player ramps to it across one render callback: no restart, no click.
func (a *App) publishGain() {
	a.linkMu.Lock()
	defer a.linkMu.Unlock()
	if a.linkIn == nil {
		return
	}
	a.mu.Lock()
	gain := playGain(a.cfg, a.linkMuted)
	a.mu.Unlock()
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
	switch {
	case len(f) == 1 && f[0] == "get":
		a.mu.Unlock()
		return pct, muted, true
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
	a.mu.Unlock()
	a.publishGain()
	a.saveConfigSoon()
	logf("event=link_volume cmd=%q pct=%d muted=%t", cmd, pct, muted)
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
		a.saveConfigLocked(a.cfg, false)
		a.mu.Unlock()
	})
}

// flushConfigSave writes a pending coalesced save now, so a stop or quit right
// after a volume change keeps it.
func (a *App) flushConfigSave() {
	a.linkMu.Lock()
	pending := a.saveTimer != nil && a.saveTimer.Stop()
	a.saveTimer = nil
	a.linkMu.Unlock()
	if pending {
		a.mu.Lock()
		a.saveConfigLocked(a.cfg, false)
		a.mu.Unlock()
	}
}

// runLinkControl owns its listener independently of the audio legs.
func (a *App) runLinkControl(ctx context.Context, p linkPolicy) {
	defer a.wg.Done()
	for ctx.Err() == nil {
		ln, err := p.listen(ctx, linkCtlPort)
		if err == nil {
			a.setNetworkIssue("control", "")
			a.serveLinkControl(ctx, ln, p)
		} else {
			a.setNetworkIssue("control", fmt.Sprintf("Link volume unavailable: could not listen on port %d.", linkCtlPort))
			logf("event=link_control_unavailable error=%v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// Each link-control connection uses the same network mode as the audio
// listeners in this run.
func (a *App) serveLinkControl(ctx context.Context, ln net.Listener, p linkPolicy) {
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	logf("event=link_control_listening addr=%s encrypted=%t", ln.Addr(), p.encrypted)
	slots := make(chan struct{}, 16)
	for ctx.Err() == nil {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				a.setNetworkIssue("control", "Could not accept link control: "+err.Error())
			}
			return
		}
		select {
		case slots <- struct{}{}:
			a.wg.Add(1)
			go func() {
				defer a.wg.Done()
				defer func() { <-slots }()
				a.linkControlConn(ctx, c, p)
			}()
		default:
			c.Close()
		}
	}
}

func (a *App) linkControlConn(ctx context.Context, raw net.Conn, p linkPolicy) {
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	c, err := p.protect(raw, false, "control")
	if err != nil {
		a.controlFailure(ctx, err)
		return
	}

	r := bufio.NewReader(io.LimitReader(c, 1<<20))
	for {
		c.SetReadDeadline(time.Now().Add(30 * time.Second)) // the sender polls every few seconds
		line, err := r.ReadString('\n')
		if err != nil || ctx.Err() != nil { // a stopped bridge applies nothing still buffered
			if p.encrypted && err != nil && !isTimeout(err) {
				a.controlFailure(ctx, err)
			}
			return
		}
		reply := "err\n"
		if pct, muted, ok := a.adjustLink(strings.TrimSpace(line)); ok {
			a.setNetworkIssue("control", "")
			reply = volLine(pct, muted)
		}
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.WriteString(c, reply); err != nil {
			return
		}
	}
}

func (a *App) controlFailure(ctx context.Context, err error) {
	if ctx.Err() == nil && mismatch(err) {
		a.setNetworkIssue("control", linkMismatch)
		logf("event=link_control_rejected reason=%q", err.Error())
	}
}

// ---- sender: controls the receiver's volume ---------------------------------

// linkExchange sends one command on the control connection, dialing if needed.
// sent reports whether any of the command may have reached the receiver.
func (a *App) linkExchange(ctx context.Context, peer, cmd string) (pct int, muted, sent bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, false, err
	}
	if a.ctlConn != nil && a.ctlPeer != peer { // never send to a host other than the one asked for
		a.ctlConn.Close()
		a.ctlConn = nil
	}
	a.mu.Lock()
	p := a.runNetwork
	a.mu.Unlock()
	if a.ctlConn == nil {
		dialCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		c, err := p.dial(dialCtx, linkCtlTarget(peer))
		cancel()
		if err != nil {
			return 0, false, false, err
		}
		stop := context.AfterFunc(ctx, func() { c.Close() })
		secured, err := p.protect(c, true, "control")
		stop()
		if err != nil {
			c.Close()
			a.controlFailure(ctx, err)
			if isTimeout(err) {
				err = fmt.Errorf("%w: %w", errLinkMode, err)
			}
			return 0, false, false, err
		}
		a.ctlConn, a.ctlReader, a.ctlPeer = secured, bufio.NewReader(secured), peer
	}
	conn := a.ctlConn
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := ctx.Err(); err != nil {
		return 0, false, false, err
	}
	conn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	var line string
	if _, err = io.WriteString(a.ctlConn, cmd+"\n"); err == nil {
		if line, err = a.ctlReader.ReadString('\n'); err == nil {
			pct, muted, err = parseVolLine(line)
		}
	}
	if err != nil {
		a.ctlConn.Close()
		a.ctlConn = nil
		if p.encrypted && !isTimeout(err) {
			a.controlFailure(ctx, err)
		}
	} else {
		a.setNetworkIssue("control", "")
	}
	return pct, muted, true, err
}

// linkCommand sends one command to the receiver and records the volume it
// reports. A read-only "get", or a command that never left this machine, is
// retried once on a fresh connection. A change whose outcome is unknown is never
// resent, since resending "mute" would undo it and resending a step would double
// it; the view is refreshed with a "get" instead and the change reported as
// unconfirmed.
func (a *App) linkCommand(ctx context.Context, peer, cmd string) (pct int, muted bool, err error) {
	a.ctlMu.Lock()
	defer a.ctlMu.Unlock()
	pct, muted, sent, err := a.linkExchange(ctx, peer, cmd)
	if ctx.Err() == nil && err != nil && !linkProtocolError(err) && (!sent || cmd == "get") {
		pct, muted, _, err = a.linkExchange(ctx, peer, cmd)
	}
	if ctx.Err() != nil {
		return 0, false, ctx.Err()
	}
	view, viewErr := err == nil, err
	if err != nil && cmd != "get" {
		if sent {
			if p, m, _, gerr := a.linkExchange(ctx, peer, "get"); gerr == nil {
				pct, muted, view, viewErr = p, m, true, nil
			}
		}
		err = fmt.Errorf("%q not confirmed: %w", cmd, err)
	}
	if view {
		a.mu.Lock()
		a.remotePct, a.linkMuted = pct, muted
		a.mu.Unlock()
		a.ctlOK.Store(true)
	} else if a.ctlOK.Swap(false) {
		logf("event=link_control_lost peer=%s error=%v", peer, viewErr)
	}
	return pct, muted, err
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
// and tray follow changes made on the receiver.
func (a *App) pollLinkVolume(ctx context.Context, peer string) {
	defer a.wg.Done()
	for {
		a.linkCommand(ctx, peer, "get")
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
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

// forwardVolumeKeys sends this bridge run's taken keys to the receiver. Presses
// still queued when the run stops are dropped.
func (a *App) forwardVolumeKeys(ctx context.Context, peer string, keys <-chan volKey) {
	defer a.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case k := <-keys:
			if ctx.Err() != nil {
				return
			}
			if _, _, err := a.linkCommand(ctx, peer, keyCommand(k)); err != nil {
				logf("event=link_volume_key_failed key=%d error=%v", k, err)
			}
		}
	}
}

// keyFilter returns the hook filter for one bridge run. It runs on the OS hook
// thread and must return at once. While the hook is installed every volume key
// belongs to the link, even while the receiver is not answering: passing one to
// the OS would unmute this machine's speakers.
func keyFilter(keys chan<- volKey) func(volKey, bool) bool {
	return func(k volKey, down bool) bool {
		if down {
			select {
			case keys <- k:
			default: // a burst beyond the queue is dropped rather than blocking input
			}
		}
		return true
	}
}

// reconcileTakeoverLocked takes over this machine's output exactly while it
// should: the setting is on, the bridge is running, and this device only sends
// to a host. The caller holds a.life, so no other transition can interleave.
func (a *App) reconcileTakeoverLocked() {
	a.mu.Lock()
	want := a.cfg.VolumeKeys && a.active && remoteLinkVolume(a.cfg) && a.keyCh != nil
	a.mu.Unlock()
	var issues []string
	if err := a.setMuteHold(want); err != nil {
		issues = append(issues, "could not mute this machine's speakers: "+err.Error())
	}
	var filter func(volKey, bool) bool
	if want {
		filter = keyFilter(a.keyCh)
	}
	if err := installKeyHook(want, filter); err != nil {
		issues = append(issues, "could not take the volume keys: "+err.Error())
	}
	issue := strings.Join(issues, "; ")
	a.mu.Lock()
	changed := issue != a.takeoverIssue
	a.takeoverIssue = issue
	a.mu.Unlock()
	if changed && issue != "" {
		logf("event=takeover_incomplete issue=%q", issue)
	}
}

// SetVolumeKeys turns the output takeover on or off.
func (a *App) SetVolumeKeys(on bool) string {
	if a.window {
		return a.rpcMessage("SetVolumeKeys", on)
	}
	a.life.Lock()
	defer a.life.Unlock()
	a.mu.Lock()
	cfg := a.cfg
	cfg.VolumeKeys = on
	result := a.saveConfigLocked(cfg, false)
	a.mu.Unlock()
	if result == "saved" {
		a.reconcileTakeoverLocked()
	}
	return result
}

// ---- local output mute hold ---------------------------------------------

// localOutput is this machine's default playback device, as the mute hold sees it.
type localOutput interface {
	defaultDevice() (id string, muted bool, err error)
	setMute(id string, muted bool) error
}

// muteHold keeps whatever device is the default output muted, and remembers each
// device's state before the hold so releasing it puts things back.
type muteHold struct {
	out   localOutput
	prior map[string]bool // device id → muted before the hold
	err   string          // last error, logged once
}

// step mutes the current default output, and reports whether it could.
func (h *muteHold) step() error {
	id, muted, err := h.out.defaultDevice()
	if err == nil && !muted {
		err = h.out.setMute(id, true)
	}
	if err != nil {
		if err.Error() != h.err {
			h.err = err.Error()
			logf("event=local_output_hold_error error=%v", err)
		}
		return err
	}
	h.err = ""
	if _, seen := h.prior[id]; !seen {
		h.prior[id] = muted
	}
	if !muted {
		logf("event=local_output_muted device=%s", id)
	}
	return nil
}

// release restores every device the hold touched to its state before the hold.
func (h *muteHold) release() {
	for id, was := range h.prior {
		if err := h.out.setMute(id, was); err != nil {
			logf("event=local_output_restore_failed device=%s error=%v", id, err)
		}
	}
	h.prior = map[string]bool{}
}

// muteHoldInterval bounds how long anything that unmutes the output (a touchpad
// volume gesture, another app) can play before the hold mutes it again.
const muteHoldInterval = 100 * time.Millisecond

// setMuteHold starts or stops the mute hold. Starting waits until the hold has
// opened the OS audio API and muted the output once, and returns any failure
// with nothing left running, so a later call can try again.
func (a *App) setMuteHold(on bool) error {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if on == (a.holdStop != nil) {
		return nil
	}
	if !on {
		close(a.holdStop)
		<-a.holdDone
		a.holdStop, a.holdDone = nil, nil
		return nil
	}
	stop, done, ready := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		runtime.LockOSThread() // the OS audio API is bound to the thread that opened it
		defer runtime.UnlockOSThread()
		out, closeOut, err := openOutput()
		if err != nil {
			ready <- err
			return
		}
		defer closeOut()
		h := &muteHold{out: out, prior: map[string]bool{}}
		if err := h.step(); err != nil { // not ready until the output is actually muted
			ready <- err
			return
		}
		ready <- nil
		logf("event=local_output_hold state=on")
		t := time.NewTicker(muteHoldInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				h.release()
				logf("event=local_output_hold state=off")
				return
			case <-t.C:
				h.step()
			}
		}
	}()
	if err := <-ready; err != nil {
		<-done
		return err
	}
	a.holdStop, a.holdDone = stop, done
	return nil
}
