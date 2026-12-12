package main

import (
	"bufio"
	"context"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// hearken — turnkey audio-bridge controller.
// The app OWNS the bridge: it spawns the capture/playback tools as child
// processes on launch, monitors + restarts them, and stops them on quit.
// Dependencies are installed separately (see install/ scripts); the app just
// detects + drives them.
//
//   Direction (user's POV):
//     mac2win = Mac audio heard on Windows via TCP 45000
//     win2mac = Windows audio heard on Mac via TCP 45001
//     both    = bidirectional
//   Mac is the TCP server; Windows is the client and is the side that needs the peer IP.
// ============================================================================

const hearPort = 45000
const talkPort = 45001
const blackholeUID = "BlackHole2ch_UID"
const windowLockAddr = "127.0.0.1:47601" // single-instance lock for the config window

type Config struct {
	PeerIP    string `json:"peerIP"`
	Role      string `json:"role"`      // "host" | "client" | "" (auto: host on macOS, client elsewhere)
	Direction string `json:"direction"` // both | hostToClient (legacy mac2win) | clientToHost (legacy win2mac)
	SndBufKB  int    `json:"sndBufKB"`
	CaptureMs int    `json:"captureMs"`
	RecvBufKB int    `json:"recvBufKB"` // legacy config field; retained for compatible config reads
	PlayoutMs int    `json:"playoutMs"` // prebuffer for the receive-only Mac host
	VolumePct int    `json:"volumePct"` // playback gain on THIS device, 0-100 (100 = unity); the link volume on a receive-only host
	// PeerTimeoutMs is how long a leg waits for bytes before declaring the link dead
	// and letting the supervisor relaunch it. Too low and a leg with no peer connected
	// restarts every few seconds forever; on macOS each restart opens a fresh AudioQueue
	// against coreaudiod, which starves the capture leg feeding the peer.
	PeerTimeoutMs int  `json:"peerTimeoutMs"`
	AutoStart     bool `json:"autoStart"`
	VolumeKeys    bool `json:"volumeKeys"` // a streaming send-only client mutes its own output and its volume keys drive the host's link volume

	NetworkMode        string `json:"networkMode"`
	Encrypt            bool   `json:"encrypt"`
	hostCode, peerCode string
}

const defaultPlayoutMs = 140

func macPlayoutMs(ms int) int {
	if ms == 0 {
		return defaultPlayoutMs
	}
	return min(240, max(50, ms))
}

func defaultConfig() Config {
	return Config{PeerIP: "", Role: "", Direction: "both", SndBufKB: 16, CaptureMs: 21, RecvBufKB: 16, PlayoutMs: defaultPlayoutMs, VolumePct: 100, PeerTimeoutMs: 8000, AutoStart: true, VolumeKeys: true}
}

// peerTimeoutUs renders the link read timeout for ffmpeg's tcp: URL, in microseconds.
// Clamped 2s–120s; 0/unset falls back to the 8s default so old config files still work.
func peerTimeoutUs(cfg Config) int {
	ms := cfg.PeerTimeoutMs
	if ms == 0 {
		ms = 8000
	}
	if ms < 2000 {
		ms = 2000
	}
	if ms > 120000 {
		ms = 120000
	}
	return ms * 1000
}

// gainArg renders this device's playback gain (0.000–1.000) for play.exe / ffmpeg.
func gainArg(cfg Config) string {
	v := cfg.VolumePct
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return strconv.FormatFloat(float64(v)/100, 'f', 3, 64)
}

// isHost reports whether THIS machine listens for the peer (host) or dials it (client).
// Role decoupled from OS so any pair works; "" = auto (macOS has the BlackHole capture
// rig so it defaults to host; other platforms default to client).
func isHost(cfg Config) bool {
	switch cfg.Role {
	case "host":
		return true
	case "client":
		return false
	default:
		return runtime.GOOS == "darwin"
	}
}

func roleName(cfg Config) string {
	if isHost(cfg) {
		return "host"
	}
	return "client"
}

// legsForDirection maps a direction to which audio streams are active.
// hostAudio = host's audio -> client (hearPort); clientAudio = client's audio -> host (talkPort).
// Accepts the new names and the legacy mac/win names (Mac was always host).
func legsForDirection(dir string) (hostAudio, clientAudio bool) {
	switch dir {
	case "hostToClient", "mac2win":
		return true, false
	case "clientToHost", "win2mac":
		return false, true
	default: // "both"
		return true, true
	}
}

func containsRole(rs []role, want role) bool {
	for _, r := range rs {
		if r == want {
			return true
		}
	}
	return false
}

type App struct {
	ctx         context.Context
	mu          sync.Mutex
	cfg         Config
	active      bool
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	logMu       sync.Mutex
	childLog    childLog // guarded by logMu
	note        string
	bridgeStart time.Time
	linkMu      sync.Mutex
	linkIn      io.Writer   // running player's stdin, for live link gain (guarded by linkMu)
	saveTimer   *time.Timer // coalesces key-driven config saves (guarded by linkMu)
	linkMuted   bool        // link mute: owned by the receiver, mirrored by the sender (guarded by mu; not persisted)
	remotePct   int         // sender: the receiver's link volume as last reported (guarded by mu)
	ctlMu       sync.Mutex
	ctlConn     net.Conn // sender: link-control connection to the receiver (guarded by ctlMu)
	ctlReader   *bufio.Reader
	ctlPeer     string          // the host ctlConn is connected to (guarded by ctlMu)
	ctlOK       atomic.Bool     // sender: the receiver answered the last link-control command
	keyCh       chan volKey     // this bridge run's queue of taken volume keys (guarded by life)
	runPeer     string          // the host this bridge run sends to and controls (guarded by life)
	runContext  context.Context // this bridge run's lifetime (guarded by life)
	holdMu      sync.Mutex
	holdStop    chan struct{} // closes to release the local output mute hold (guarded by holdMu)
	holdDone    chan struct{}

	configIssue          string
	configUnreadable     bool
	migrationNote        string
	networkIssues        map[string]string
	runNetwork           linkPolicy
	daemonLock           *os.File
	runSocketDir         string // private playback endpoint, owned by the bridge lifecycle
	listening, streaming [4]bool

	// life serializes bridge lifecycle transitions (start, stop, restart) and the
	// output takeover decided from them. Workers never take it, so a transition may
	// wait for them while holding it.
	life          sync.Mutex
	takeoverIssue string // why the output takeover is not fully active (guarded by mu)
	window        bool   // forwards Settings calls to the daemon
}

// NewApp creates the daemon-mode App that actually owns the bridge.
func NewApp() *App {
	a := &App{cfg: defaultConfig()}
	a.cfg = a.loadConfig()
	return a
}

// startup is the Wails hook for WINDOW mode — a thin client. The daemon owns the
// bridge, so this only stores the context; it must NOT auto-start anything.
func (a *App) startup(ctx context.Context) { a.ctx = ctx }

// shutdown: closing the config window must NOT stop the daemon's bridge.
func (a *App) shutdown(ctx context.Context) {
	if !a.window {
		a.Stop() // only relevant if ever run standalone
	}
}

// autoStart launches the bridge if configured. Called by the DAEMON at startup
// (host always; client once a peer IP is set).
func (a *App) autoStart() {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	deps := checkDeps(cfg)
	logf("daemon startup os=%s home=%s abDir=%s autostart=%v deps=%v", runtime.GOOS, home(), abDir(), cfg.AutoStart, deps)
	if cfg.AutoStart && len(deps) == 0 {
		if isHost(cfg) || cfg.PeerIP != "" {
			// Reserve startup before the tray can request a shutdown.
			a.life.Lock()
			go func() {
				defer a.life.Unlock()
				logf("event=autostart_result result=%q", a.startLocked())
			}()
		}
	}
}

// ---- paths / helpers ----------------------------------------------------

func home() string         { h, _ := os.UserHomeDir(); return h }
func abDir() string        { return filepath.Join(home(), "audio-bridge") }
func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// nativeExec reports whether the Mach-O at path can run natively on this host —
// i.e. it has a slice for the current CPU arch. A thin x86_64 binary on Apple
// silicon returns false: launching it would invoke Rosetta, which makes macOS
// flag hearken as an "Intel-based app" (the support-ending notification). Only
// meaningful on macOS; elsewhere we don't gate on arch. Unreadable/non-Mach-O -> false.
func nativeExec(path string) bool {
	if runtime.GOOS != "darwin" {
		return true
	}
	want := macho.CpuAmd64
	if runtime.GOARCH == "arm64" {
		want = macho.CpuArm64
	}
	if fat, err := macho.OpenFat(path); err == nil { // universal binary
		defer fat.Close()
		for _, a := range fat.Arches {
			if a.Cpu == want {
				return true
			}
		}
		return false
	}
	f, err := macho.Open(path) // thin binary
	if err != nil {
		return false
	}
	defer f.Close()
	return f.Cpu == want
}

// macTool resolves a macOS CLI helper (ffmpeg/ffplay), preferring an
// arch-native build so we never spawn an Intel binary under Rosetta. We skip a
// candidate that exists but isn't native; the bare name (PATH lookup) is the
// final fallback.
func macTool(name string) string {
	if runtime.GOOS != "darwin" {
		return name
	}
	for _, p := range []string{
		filepath.Join(home(), "bin", name), // user-provided
		"/opt/homebrew/bin/" + name,        // Homebrew (Apple silicon)
		"/usr/local/bin/" + name,           // Homebrew (Intel prefix) / manual
	} {
		if exists(p) && nativeExec(p) {
			return p
		}
	}
	return name
}
func ffmpegPath() string { return macTool("ffmpeg") }
func ffplayPath() string { return macTool("ffplay") }
func captureExe() string { return filepath.Join(abDir(), "lib", "capture.exe") }
func playExe() string    { return filepath.Join(abDir(), "lib", "play.exe") }

func run(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	hideWindow(c) // no console-window flash on Windows
	out, err := c.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return string(out), err
}

func checkNetworkHelper(helper, want string, args ...string) string {
	for attempt, timeout := range [...]time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second} {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		out, err := run(timeout, helper, args...)
		if err != nil {
			logf("event=network_probe_failed helper=%s check=%s attempt=%d timeout=%s error=%v output=%q",
				filepath.Base(helper), want, attempt+1, timeout, err, out)
			continue
		}
		if strings.TrimSpace(out) == want {
			return ""
		}
		logf("event=network_probe_mismatch helper=%s check=%s output=%q", filepath.Base(helper), want, out)
		return "Update " + filepath.Base(helper) + " for the selected network mode."
	}
	return "Could not run " + filepath.Base(helper) + "'s network check. See hearken.log."
}

var maxLogBytes int64 = 10 << 20 // rotate hearken.log at 10MB (one .old kept)

// rotateLog caps the log by renaming it to hearken.log.old once it exceeds
// maxLogBytes. On Windows the rename fails while another handle holds the
// file, which is why all children share one handle (childLog).
func rotateLog(path string) {
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxLogBytes {
		// Rename replaces the previous segment. Keep it intact if an open
		// Windows handle prevents rotation until the next child write.
		os.Rename(path, path+".old")
	}
}

// childLog is the single handle every supervised child writes telemetry
// through. Go opens files on Windows without FILE_SHARE_DELETE, so with one
// handle per child the rename in rotateLog always failed while both legs ran
// and the log grew without bound.
type childLog struct {
	path string
	f    *os.File
	refs int
}

func (a *App) openChildLog(path string) error {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	l := &a.childLog
	if l.f != nil && l.path != path {
		l.f.Close()
		l.f = nil
	}
	if l.f == nil {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		l.path, l.f = path, f
	}
	l.refs++
	return nil
}

func (a *App) closeChildLog() {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	l := &a.childLog
	if l.refs--; l.refs <= 0 && l.f != nil {
		l.f.Close()
		l.f, l.refs = nil, 0
	}
}

// keepChildLogCurrentLocked rotates the shared handle once it passes
// maxLogBytes, and reopens it when the path no longer names its file (logf or
// anything else renamed it), so writes never land in .old. Caller holds logMu.
func (a *App) keepChildLogCurrentLocked() {
	l := &a.childLog
	if l.f == nil {
		return
	}
	fi, err := l.f.Stat()
	if err != nil {
		return
	}
	if pi, err := os.Stat(l.path); err == nil && os.SameFile(fi, pi) && fi.Size() <= maxLogBytes {
		return
	}
	l.f.Close()
	rotateLog(l.path)
	l.f, _ = os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
}

func logf(format string, args ...any) {
	d, _ := os.UserConfigDir()
	dir := filepath.Join(d, "hearken")
	os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, "hearken.log")
	rotateLog(p)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, time.Now().Format("15:04:05 ")+format+"\n", args...)
}

// ---- config persistence -------------------------------------------------

func configPath() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "hearken", "config.json")
}

// ---- dependency detection ----------------------------------------------

func receiveOnlyMacHost(cfg Config) bool {
	hostAudio, _ := legsForDirection(cfg.Direction)
	return runtime.GOOS == "darwin" && isHost(cfg) && !hostAudio
}

// CheckDeps returns the dependencies missing for the configured direction.
func (a *App) CheckDeps() []string {
	if a.window {
		return a.GetStatus().MissingDeps
	}
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	return checkDeps(cfg)
}

func checkDeps(cfg Config) []string {
	if receiveOnlyMacHost(cfg) {
		if !exists(filepath.Join(abDir(), "hear-play")) {
			return []string{"hear-play"}
		}
		return nil
	}
	var miss []string
	if runtime.GOOS == "darwin" {
		if !exists("/Library/Audio/Plug-Ins/HAL/BlackHole2ch.driver") {
			miss = append(miss, "BlackHole 2ch (audio driver)")
		}
		if !exists(filepath.Join(abDir(), "hear-capture")) {
			miss = append(miss, "hear-capture")
		}
		if !exists(filepath.Join(abDir(), "make-bridge-out")) {
			miss = append(miss, "make-bridge-out")
		}
		if !exists(filepath.Join(abDir(), "find-output-index")) {
			miss = append(miss, "find-output-index")
		}
		if _, err := run(2*time.Second, ffmpegPath(), "-version"); err != nil {
			miss = append(miss, "ffmpeg")
		}
	} else {
		if !exists(captureExe()) {
			miss = append(miss, "capture.exe")
		}
		if !exists(playExe()) {
			miss = append(miss, "play.exe")
		}
	}
	return miss
}

// ---- status -------------------------------------------------------------

type Status struct {
	NetworkMode     string   `json:"networkMode"`
	Encrypt         bool     `json:"encrypt"`
	Paired          bool     `json:"paired"`
	NetworkIssue    string   `json:"networkIssue"`
	MigrationNote   string   `json:"migrationNote"`
	OS              string   `json:"os"`
	Self            string   `json:"self"`
	Peer            string   `json:"peer"`
	PeerIP          string   `json:"peerIP"`
	Active          bool     `json:"active"`
	BlackHole       bool     `json:"blackHole"`
	BridgeOut       bool     `json:"bridgeOut"`
	HearUp          bool     `json:"hearUp"`
	TalkUp          bool     `json:"talkUp"`
	PeerConnected   bool     `json:"peerConnected"`
	PingMs          int      `json:"pingMs"`
	Direction       string   `json:"direction"`
	SndBufKB        int      `json:"sndBufKB"`
	CaptureMs       int      `json:"captureMs"`
	RecvBufKB       int      `json:"recvBufKB"`
	PlayoutMs       int      `json:"playoutMs"`
	PeerTimeoutMs   int      `json:"peerTimeoutMs"`
	VolumePct       int      `json:"volumePct"`
	AutoStart       bool     `json:"autoStart"`
	LinkVolume      bool     `json:"linkVolume"`    // the Volume slider is the link volume
	LinkRemote      bool     `json:"linkRemote"`    // ...held by the peer this device sends to
	LinkReachable   bool     `json:"linkReachable"` // ...and that peer answers link control
	VolumeKeys      bool     `json:"volumeKeys"`
	LinkMuted       bool     `json:"linkMuted"`
	TakeoverIssue   string   `json:"takeoverIssue"` // why the output takeover is not fully active
	MissingDeps     []string `json:"missingDeps"`
	Note            string   `json:"note"`
	Role            string   `json:"role"`            // resolved: "host" (listens) | "client" (dials)
	RoleMode        string   `json:"roleMode"`        // raw setting: "" (auto) | "host" | "client"
	SelfTailscaleIP string   `json:"selfTailscaleIP"` // this device's Tailscale IP (for the peer to dial)
	SelfLANIP       string   `json:"selfLANIP"`       // this device's LAN IP
}

// PeerInfo is a Tailscale peer that is reachable AND has a hearken host port open.
type PeerInfo struct {
	IP   string `json:"ip"`
	Name string `json:"name"`
	OS   string `json:"os"`
}

func (a *App) GetStatus() Status {
	if a.window {
		var s Status
		data, issue := a.rpc("GetStatus")
		if issue == "" {
			if err := json.Unmarshal(data, &s); err == nil {
				return s
			}
			issue = daemonUnavailable
		}
		s = Status{OS: runtime.GOOS, PingMs: -1, NetworkIssue: issue, Note: issue}
		return s
	}
	a.mu.Lock()
	cfg := a.cfg
	active := a.active
	note := a.note
	muted := a.linkMuted
	remotePct := a.remotePct
	issue := a.takeoverIssue
	networkIssue, migrationNote := a.configIssue, a.migrationNote
	if effectiveMode(cfg) == modeRequired && networkIssue == "" {
		networkIssue = chooseNetwork
	}
	for _, channel := range []string{"start", "host-cap-serve", "host-play-serve", "client-play-dial", "client-cap-dial", "control"} {
		if networkIssue == "" {
			networkIssue = a.networkIssues[channel]
		}
	}
	policy := a.runNetwork
	listening, streaming := a.listening, a.streaming
	a.mu.Unlock()
	if active && effectiveMode(cfg) == modeTailscale && !localIPv4Assigned(policy.bind) {
		networkIssue = tailscaleUnavailable
		listening, streaming = [4]bool{}, [4]bool{}
	} else if active && !policy.encrypted {
		listening, streaming = directAudioStatus(cfg)
	}
	_, keyErr := cfg.pairingKey()

	s := Status{
		NetworkMode: effectiveMode(cfg), Encrypt: cfg.Encrypt, Paired: keyErr == nil,
		NetworkIssue: networkIssue, MigrationNote: migrationNote,
		OS: runtime.GOOS, PeerIP: cfg.PeerIP, Active: active, PingMs: -1,
		Direction: cfg.Direction, SndBufKB: cfg.SndBufKB, CaptureMs: cfg.CaptureMs,
		RecvBufKB: cfg.RecvBufKB, PlayoutMs: cfg.PlayoutMs, VolumePct: cfg.VolumePct,
		PeerTimeoutMs: peerTimeoutUs(cfg) / 1000, AutoStart: cfg.AutoStart,
		LinkVolume: receiveOnlyMacHost(cfg) || remoteLinkVolume(cfg), LinkRemote: remoteLinkVolume(cfg),
		VolumeKeys: cfg.VolumeKeys, LinkMuted: muted, TakeoverIssue: issue,
		MissingDeps: checkDeps(cfg), Note: note,
	}
	if s.LinkRemote {
		s.LinkReachable = active && a.ctlOK.Load()
		if s.LinkReachable {
			s.VolumePct = remotePct
		}
	}
	s.Role = roleName(cfg)
	s.RoleMode = cfg.Role
	s.SelfTailscaleIP, s.SelfLANIP = selfIPs()
	if runtime.GOOS == "darwin" {
		s.Self, s.Peer = "Mac", "Windows"
		s.BlackHole = exists("/Library/Audio/Plug-Ins/HAL/BlackHole2ch.driver")
		s.BridgeOut = bridgeOutIsDefault()
	} else {
		s.Self, s.Peer = "Windows", "Mac"
		s.BlackHole, s.BridgeOut = true, true // n/a on Windows
	}
	s.HearUp = listening[roleHostCapServe] || streaming[roleHostCapServe] || streaming[roleClientPlayDial]
	s.TalkUp = listening[roleHostPlayServe] || streaming[roleHostPlayServe] || streaming[roleClientCapDial]
	for _, up := range streaming {
		s.PeerConnected = s.PeerConnected || up
	}
	if s.NetworkIssue != "" {
		s.Note = s.NetworkIssue
	} else if migrationNote != "" {
		s.Note = migrationNote
	}
	if cfg.PeerIP != "" {
		s.PingMs = pingPeer(cfg.PeerIP)
	}
	return s
}

// ---- self IP + peer discovery -------------------------------------------

// routedIP returns the IPv4 this machine sources traffic from when reaching off
// the box, i.e. the address on the default-route interface. Connecting a UDP
// socket only fixes the local endpoint; no packets are sent. Returns nil when
// there is no route, or when the default route belongs to Tailscale (exit node)
// rather than to a LAN interface.
func routedIP() net.IP {
	c, err := net.Dial("udp4", "1.1.1.1:80")
	if err != nil {
		return nil
	}
	defer c.Close()
	ua, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok {
		return nil
	}
	ip4 := ua.IP.To4()
	if ip4 == nil || !ip4.IsPrivate() {
		return nil
	}
	return ip4
}

// selfIPs returns this device's Tailscale (100.64/10 CGNAT) and LAN (RFC1918) IPv4s.
func selfIPs() (tsIP, lanIP string) {
	// A Mac running internet sharing or holding a Thunderbolt/iPhone bridge up
	// carries several RFC1918 addresses, and InterfaceAddrs has no useful order:
	// bridge0's 192.168.2.1 routinely sorts ahead of en0. Handing that one to the
	// peer fails with no error on either side, so prefer the routed address.
	routed := routedIP()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 { // Tailscale CGNAT range
			if tsIP == "" {
				tsIP = ip4.String()
			}
		} else if ip4.IsPrivate() && lanIP == "" {
			lanIP = ip4.String() // fallback only; the routed address wins below
		}
	}
	if routed != nil {
		lanIP = routed.String()
	}
	return
}

type tsStatus struct {
	Peer map[string]tsPeer `json:"Peer"`
}
type tsPeer struct {
	HostName     string   `json:"HostName"`
	OS           string   `json:"OS"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Online       bool     `json:"Online"`
}

func firstIPv4(ips []string) string {
	for _, s := range ips {
		if strings.Contains(s, ".") && !strings.Contains(s, ":") {
			return s
		}
	}
	return ""
}

// probeHearken reports whether a hearken host port is open on ip. Non-disruptive:
// the OS completes the TCP handshake into the listen backlog without stealing an
// in-progress client from an accept-first capturer.
func probeHearken(ip string, timeout time.Duration) bool {
	for _, p := range []int{hearPort, talkPort} {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", ip, p), timeout)
		if err == nil {
			c.Close()
			return true
		}
	}
	return false
}

// DiscoverPeers lists online Tailscale peers with a hearken host port open — i.e.
// hosts this machine can connect to. Bound for the UI "Scan" button.
func (a *App) DiscoverPeers() []PeerInfo {
	if a.window {
		var p []PeerInfo
		data, _ := a.rpc("DiscoverPeers")
		json.Unmarshal(data, &p)
		return p
	}
	type cand struct{ ip, name, os string }
	selfTS, selfLAN := selfIPs()
	mode := effectiveMode(a.GetConfig())
	self := map[string]bool{}
	if selfTS != "" {
		self[selfTS] = true
	}
	if selfLAN != "" {
		self[selfLAN] = true
	}
	seen := map[string]bool{}
	var cands []cand

	// 1) Tailscale peers (carry hostnames/OS)
	if mode == modeTailscale {
		if out, err := run(6*time.Second, tailscaleBin(), "status", "--json"); err == nil {
			var st tsStatus
			if json.Unmarshal([]byte(out), &st) == nil {
				for _, peer := range st.Peer {
					if !peer.Online {
						continue
					}
					ip := firstIPv4(peer.TailscaleIPs)
					if !tailscaleAddress(ip) || self[ip] || seen[ip] {
						continue
					}
					seen[ip] = true
					cands = append(cands, cand{ip, peer.HostName, peer.OS})
				}
			}
		}
	}
	// 2) LAN subnet hosts (no Tailscale needed)
	if mode == modeLAN {
		for _, ip := range lanCandidates() {
			if self[ip] || seen[ip] {
				continue
			}
			seen[ip] = true
			cands = append(cands, cand{ip, "", ""})
		}
	}
	// Probe every candidate for an open hearken port, bounded concurrency.
	var wg sync.WaitGroup
	var mu sync.Mutex
	found := []PeerInfo{}
	sem := make(chan struct{}, 128)
	for _, c := range cands {
		wg.Add(1)
		sem <- struct{}{}
		go func(c cand) {
			defer wg.Done()
			defer func() { <-sem }()
			if probeHearken(c.ip, 500*time.Millisecond) {
				name := c.name
				if name == "" {
					name = "LAN host"
				}
				mu.Lock()
				found = append(found, PeerInfo{IP: c.ip, Name: name, OS: c.os})
				mu.Unlock()
			}
		}(c)
	}
	wg.Wait()
	sort.Slice(found, func(i, j int) bool { return found[i].IP < found[j].IP })
	logf("discover: %d hearken host(s) found of %d candidates", len(found), len(cands))
	return found
}

// lanCandidates returns every host IP on this machine's private /24-or-smaller
// subnets (for hearken discovery without Tailscale).
func lanCandidates() []string {
	// Scan only the subnet this machine actually routes through when one is
	// determinable. Sweeping every RFC1918 address on the box doubles the probe
	// count on any Mac with a bridge interface up and spends the extra half on a
	// subnet that by construction has no peers on it.
	routed := routedIP()
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipnet.IP.To4()
		if ip4 == nil || !ip4.IsPrivate() {
			continue
		}
		if routed != nil && !ip4.Equal(routed) {
			continue
		}
		ones, bits := ipnet.Mask.Size()
		if bits != 32 || ones < 24 { // only scan subnets up to 256 addresses
			continue
		}
		base := binary.BigEndian.Uint32(ip4.Mask(ipnet.Mask))
		count := uint32(1) << uint(32-ones)
		for i := uint32(1); i < count-1; i++ { // skip network + broadcast
			c := make(net.IP, 4)
			binary.BigEndian.PutUint32(c, base+i)
			out = append(out, c.String())
		}
	}
	return out
}

// ---- start / stop (process supervision) --------------------------------

type role int

// Roles are defined by (transport side × audio leg), independent of OS:
//
//	hearPort (45000) carries the HOST's audio -> client.
//	talkPort (45001) carries the CLIENT's audio -> host.
const (
	roleHostCapServe   role = iota // host: capture my audio, SERVE on hearPort (listen+accept)
	roleHostPlayServe              // host: LISTEN on talkPort, play received audio
	roleClientPlayDial             // client: DIAL hearPort, play received audio
	roleClientCapDial              // client: DIAL talkPort, send my captured audio
)

func (r role) label() string {
	switch r {
	case roleHostCapServe:
		return "host-cap-serve"
	case roleHostPlayServe:
		return "host-play-serve"
	case roleClientPlayDial:
		return "client-play-dial"
	case roleClientCapDial:
		return "client-cap-dial"
	default:
		return "unknown"
	}
}

// rolesForDirection picks this machine's roles from the direction + whether it is the host.
func rolesForDirection(dir string, host bool) []role {
	hostAudio, clientAudio := legsForDirection(dir)
	var rs []role
	if host {
		if hostAudio {
			rs = append(rs, roleHostCapServe)
		}
		if clientAudio {
			rs = append(rs, roleHostPlayServe)
		}
	} else {
		if hostAudio {
			rs = append(rs, roleClientPlayDial)
		}
		if clientAudio {
			rs = append(rs, roleClientCapDial)
		}
	}
	return rs
}

// Start launches the bridge per current config (idempotent).
func (a *App) Start() string {
	a.life.Lock()
	defer a.life.Unlock()
	return a.startLocked()
}

func (a *App) startLocked() string {
	a.mu.Lock()
	if a.active {
		a.mu.Unlock()
		return "already running"
	}
	cfg, configIssue := a.cfg, a.configIssue
	a.mu.Unlock()
	if configIssue != "" {
		return configIssue
	}
	fail := func(note string) string {
		a.setNetworkIssue("start", note)
		return note
	}
	policy, err := planLink(cfg)
	if err != nil {
		return fail(err.Error())
	}
	if !isHost(cfg) && cfg.PeerIP == "" {
		return fail("Set the host's IP first.")
	}
	if m := checkDeps(cfg); len(m) > 0 {
		return fail("Missing dependencies: " + strings.Join(m, ", "))
	}
	roles := rolesForDirection(cfg.Direction, isHost(cfg))
	var paths []audioPath
	for _, r := range roles {
		if r.supported(runtime.GOOS) {
			paths = append(paths, planAudio(r, policy, cfg))
		}
	}
	if len(paths) == 0 {
		return fail("This audio role is unavailable on this platform.")
	}
	for _, path := range paths {
		switch {
		case path.role == roleHostCapServe && path.ip != "0.0.0.0":
			capture := filepath.Join(abDir(), "hear-capture")
			if note := checkNetworkHelper(capture, "network-capture-v1", "--self-test", "--case=network-capture"); note != "" {
				return fail(note)
			}
		case path.role == roleClientCapDial && (path.sourceIP != "" || path.relay != nil):
			if note := checkNetworkHelper(captureExe(), "network-capture-v1", "--self-test", "network-capture"); note != "" {
				return fail(note)
			}
		case path.role.plays():
			protocol, option, helper := "tcp", "", ""
			if runtime.GOOS != "darwin" && (path.sourceIP != "" || path.relay != nil) {
				helper = playExe()
			} else if receiveOnlyMacHost(cfg) && path.relay != nil {
				helper = filepath.Join(abDir(), "hear-play")
			} else if path.sourceIP != "" {
				option = "-local_addr "
			} else if path.relay != nil {
				protocol, option = "unix", "-timeout "
			}
			if helper != "" {
				if note := checkNetworkHelper(helper, "network-play-v1", "--self-test", "network-play"); note != "" {
					return fail(note)
				}
			}
			if option != "" {
				out, err := run(2*time.Second, ffmpegPath(), "-hide_banner", "-h", "protocol="+protocol)
				if err != nil || !strings.Contains(out, option) {
					return fail("Update ffmpeg for the selected network mode.")
				}
			}
		}
	}
	a.disableLegacyServices() // migration: don't let old launchd/task fight us
	ctx, cancel := context.WithCancel(context.Background())
	var listening [4]bool
	var socketDir string
	abort := func(note string) string {
		cancel()
		for _, path := range paths {
			if path.relay != nil && path.relay.listener != nil {
				path.relay.listener.Close()
			}
		}
		removePlaybackSocket(socketDir)
		return fail(note)
	}
	for _, path := range paths {
		if path.relay != nil {
			if runtime.GOOS == "darwin" && path.plays() {
				// Darwin TCP can grow an explicitly sized receive buffer by
				// hundreds of KiB. Local Unix streams avoid that window growth.
				socketDir, err = os.MkdirTemp("", "hearken-")
				if err != nil {
					return abort("Could not create a private playback socket: " + err.Error())
				}
				path.relay.localSocket = filepath.Join(socketDir, "play")
				if len(path.relay.localSocket) > 103 {
					return abort("The temporary directory path is too long for the private playback socket.")
				}
			}
			if err := path.relay.listen(ctx, path.port); err != nil {
				return abort(fmt.Sprintf("Could not listen for %s: %v", path.channel(), err))
			}
			listening[path.role] = path.host()
		}
	}
	a.mu.Lock()
	a.cancel = cancel
	a.active = true
	a.bridgeStart = time.Now()
	a.note = "starting…"
	a.listening, a.runNetwork, a.runSocketDir = listening, policy, socketDir
	a.networkIssues = make(map[string]string)
	a.mu.Unlock()

	// Bridge Out (BlackHole multi-output) is only needed when this Mac captures its own audio.
	if runtime.GOOS == "darwin" && containsRole(roles, roleHostCapServe) {
		a.ensureBridgeOut()
	}
	for _, path := range paths {
		if path.relay != nil {
			a.wg.Add(1)
			go a.runRelay(ctx, *path.relay)
		}
		a.wg.Add(1)
		go a.supervise(ctx, path, cfg)
	}
	if receiveOnlyMacHost(cfg) {
		a.wg.Add(1)
		go a.runLinkControl(ctx, policy)
	}
	a.keyCh, a.runPeer, a.runContext = nil, "", ctx
	if remoteLinkVolume(cfg) {
		a.keyCh, a.runPeer = make(chan volKey, 16), cfg.PeerIP
		a.wg.Add(2)
		go a.pollLinkVolume(ctx, cfg.PeerIP)
		go a.forwardVolumeKeys(ctx, cfg.PeerIP, a.keyCh)
	}
	a.mu.Lock()
	a.note = "running"
	a.mu.Unlock()
	a.reconcileTakeoverLocked()
	return "Started (" + cfg.Direction + ")"
}

// Stop tears down all child processes and workers of the running bridge.
func (a *App) Stop() string {
	a.life.Lock()
	defer a.life.Unlock()
	return a.stopLocked()
}

func (a *App) stopLocked() string {
	a.mu.Lock()
	c := a.cancel
	a.cancel = nil
	a.active = false
	a.note = "stopped"
	a.mu.Unlock()
	if c != nil {
		c()
	}
	a.reconcileTakeoverLocked() // give the keys and speakers back before waiting
	a.wg.Wait()
	removePlaybackSocket(a.runSocketDir)
	a.runSocketDir = ""
	a.keyCh, a.runPeer, a.runContext = nil, "", nil
	a.closeLinkControl()
	a.mu.Lock()
	a.listening, a.streaming, a.runNetwork = [4]bool{}, [4]bool{}, linkPolicy{}
	a.networkIssues = nil
	a.mu.Unlock()
	a.flushConfigSave()
	return "Stopped"
}

func removePlaybackSocket(dir string) {
	if dir != "" {
		os.Remove(filepath.Join(dir, "play"))
		os.Remove(dir)
	}
}

// backoff limits for a failing leg.
const (
	minRelaunchWait = time.Second
	maxRelaunchWait = 30 * time.Second
	healthyRun      = 30 * time.Second // a child that lasted this long was doing its job
)

// growWait doubles d, capped at maxRelaunchWait.
func growWait(d time.Duration) time.Duration {
	if d *= 2; d > maxRelaunchWait {
		return maxRelaunchWait
	}
	return d
}

func (a *App) writeChildLine(bridgeStart time.Time, r role, generation, pid int, streamID, source, line string) {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	a.keepChildLogCurrentLocked()
	if a.childLog.f == nil {
		return
	}
	fmt.Fprintf(a.childLog.f, "wall=%s mono_ns=%d role=%s pid=%d generation=%d stream=%s source=%s msg=%s\n",
		time.Now().UTC().Format(time.RFC3339Nano), time.Since(bridgeStart).Nanoseconds(), r.label(),
		pid, generation, streamID, source, strconv.Quote(line))
}

func (a *App) pumpChildLines(bridgeStart time.Time, r role, generation, pid int, streamID, source string, scanner *bufio.Scanner, done *sync.WaitGroup) {
	defer done.Done()
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		a.writeChildLine(bridgeStart, r, generation, pid, streamID, source, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		a.writeChildLine(bridgeStart, r, generation, pid, streamID, "supervisor", "line_pump_error source="+source+" error="+err.Error())
	}
}

func pathType(peer string) string {
	ip := net.ParseIP(strings.TrimSpace(peer)).To4()
	if ip == nil {
		return "unknown"
	}
	// Tailscale IPv4 addresses occupy 100.64.0.0/10. Other private addresses
	// are plain LAN routes for the purposes of this two-machine bridge.
	if !(ip[0] == 100 && ip[1]&0xc0 == 64) {
		if ip.IsPrivate() {
			return "lan"
		}
		return "unknown"
	}
	out, err := run(6*time.Second, tailscaleBin(), "ping", "-c", "1", peer)
	if err != nil {
		return "tailscale-unknown"
	}
	lower := strings.ToLower(out)
	switch {
	case strings.Contains(lower, "derp"):
		return "derp"
	case strings.Contains(lower, "peer relay") || strings.Contains(lower, "peer-relay"):
		return "peer-relay"
	case strings.Contains(lower, "pong from"):
		return "tailscale-direct"
	default:
		return "tailscale-unknown"
	}
}

// liveGain gives the child a stdin pipe for live link gain.
func (a *App) runChildWithTelemetry(cmd *exec.Cmd, logPath string, r role, generation int, peer string, liveGain bool) error {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}
	if liveGain {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("stdin pipe: %w", err)
		}
		defer a.setLinkIn(nil)
		defer stdin.Close()
		a.setLinkIn(stdin)
		a.publishGain() // covers any change made while this player was launching
	}
	if err := a.openChildLog(logPath); err != nil {
		return fmt.Errorf("open child log: %w", err)
	}
	defer a.closeChildLog()
	if err := cmd.Start(); err != nil {
		return err
	}

	a.mu.Lock()
	bridgeStart := a.bridgeStart
	a.mu.Unlock()
	pid := cmd.Process.Pid
	streamID := fmt.Sprintf("%s-%d-%d", r.label(), generation, time.Now().UnixNano())
	var pumps sync.WaitGroup
	pumps.Add(2)
	go a.pumpChildLines(bridgeStart, r, generation, pid, streamID, "stdout", bufio.NewScanner(stdout), &pumps)
	go a.pumpChildLines(bridgeStart, r, generation, pid, streamID, "stderr", bufio.NewScanner(stderr), &pumps)
	a.writeChildLine(bridgeStart, r, generation, pid, streamID, "supervisor", "event=child_started")
	if peer != "" {
		a.writeChildLine(bridgeStart, r, generation, pid, streamID, "supervisor", "event=path path="+pathType(peer)+" peer="+peer)
	}
	err = cmd.Wait()
	pumps.Wait()
	return err
}

func (a *App) runAudioChild(ctx context.Context, cmd *exec.Cmd, logPath string, r role, generation int, peer string, liveGain bool) error {
	if a.daemonLock != nil {
		watched, cleanup, err := guardAudioHelper(ctx, a.daemonLock, cmd)
		if err != nil {
			return fmt.Errorf("could not guard the audio helper: %w", err)
		}
		defer cleanup()
		cmd = watched
	}
	return a.runChildWithTelemetry(cmd, logPath, r, generation, peer, liveGain)
}

// supervise runs one role's child, restarting it if it exits while active.
//
// The wait between relaunches grows while the child keeps dying fast and resets once
// one survives. That matters more than it looks: a leg with no peer on its socket exits
// every peerTimeout, and on macOS each relaunch opens a fresh AudioQueue against
// coreaudiod — a leg nobody is listening to can starve the capture leg that is actually
// carrying audio. A fixed 1s retry made that a permanent, self-inflicted load.
func (a *App) supervise(ctx context.Context, path audioPath, cfg Config) {
	defer a.wg.Done()
	r := path.role
	wait := minRelaunchWait
	generation := 0
	for {
		if ctx.Err() != nil {
			return
		}
		var cmd *exec.Cmd
		retryable := true
		var err error
		if r.host() && path.relay != nil && path.relay.localSocket != "" {
			// The previous player is reaped before its private socket is reused.
			err = os.Remove(path.relay.localSocket)
		}
		if err == nil || os.IsNotExist(err) {
			cmd, retryable = a.buildCmd(ctx, path, cfg)
		} else {
			a.setNetworkIssue(r.label(), "Could not reopen the private playback socket: "+err.Error())
		}
		if cmd == nil {
			if !retryable {
				// Unimplemented role for this OS (a stubbed same-OS cell). Don't spin.
				logf("supervise role=%d: no command on this OS — not supervising", r)
				return
			}
			logf("supervise role=%d: prerequisite unavailable, retrying in %v", r, wait)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			wait = growWait(wait)
			continue
		}
		hideWindow(cmd) // no console-window flash on Windows
		generation++
		logf("supervise role=%s generation=%d exec=%s args=%v", r.label(), generation, cmd.Path, cmd.Args[1:])
		d, _ := os.UserConfigDir()
		lp := filepath.Join(d, "hearken", "hearken.log")
		started := time.Now()
		err = a.runAudioChild(ctx, cmd, lp, r, generation, cfg.PeerIP, takesLiveGain(r, cfg))
		logf("supervise role=%s generation=%d exited after %v err=%v", r.label(), generation, time.Since(started).Round(time.Millisecond), err)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= healthyRun {
			wait = minRelaunchWait
		} else {
			wait = growWait(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// buildCmd resolves a role to the actual child process for THIS OS. The matrix has
// four working cells (Mac host + Windows client, the original bridge) and three
// future cells stubbed with TODOs so same-OS pairing can be completed + tested later.
// The bool reports whether a nil command is worth retrying: false means this role is
// not implemented on this OS (stop supervising it), true means a prerequisite is
// temporarily missing (e.g. no output device resolvable) and the supervisor should
// back off and try again rather than give up or launch a doomed child.
func (a *App) buildCmd(ctx context.Context, path audioPath, cfg Config) (*exec.Cmd, bool) {
	r := path.role
	port := strconv.Itoa(path.port)
	mac := runtime.GOOS == "darwin"

	// macPlay builds an ffmpeg playback leg, refusing to launch when the real output
	// device cannot be resolved — a guessed index lands on an input-only device and
	// ffmpeg dies instantly, which is precisely the loop this must not start.
	macPlay := func() (*exec.Cmd, bool) {
		idx := a.realOutputIndex()
		if idx == "" {
			logf("role=%d: no real output device resolvable — deferring playback leg", r)
			return nil, true
		}
		logf("role=%d: playback output device index=%s", r, idx)
		if path.relay != nil && path.relay.localSocket != "" {
			options := []string{"-timeout", strconv.Itoa(peerTimeoutUs(cfg) / 1000)}
			if path.host() {
				options = []string{"-listen", "1"} // wait indefinitely for the first peer
			}
			return ffmpegPlay(ctx, "unix:"+path.relay.localSocket, idx, gainArg(cfg), options...), true
		}
		return ffmpegPlay(ctx, ffmpegTCPInput(path, cfg), idx, gainArg(cfg)), true
	}

	switch r {

	case roleHostCapServe: // capture my system audio, serve it on hearPort
		if mac {
			args := []string{port, blackholeUID, path.ip}
			sendBuffer := cfg.SndBufKB * 1024
			if path.relay != nil {
				args = append(args, "--relay")
				sendBuffer = loopBuffer
			}
			c := exec.CommandContext(ctx, filepath.Join(abDir(), "hear-capture"), args...)
			c.Env = append(os.Environ(),
				fmt.Sprintf("BRIDGE_SNDBUF=%d", sendBuffer),
				fmt.Sprintf("BRIDGE_AQ_BUF_BYTES=%d", cfg.CaptureMs*48*4))
			return c, true
		}
		// TODO(win-host): capture.exe needs a server mode:
		//   capture.exe --listen <port>  (WASAPI loopback -> accept TCP -> stream s16le/48k/stereo)
		logf("UNIMPLEMENTED: Windows host capture-serve (needs capture.exe --listen %d)", hearPort)
		return nil, false

	case roleHostPlayServe: // listen on talkPort, play received audio
		if mac {
			if receiveOnlyMacHost(cfg) {
				a.mu.Lock()
				gain := playGain(a.cfg, a.linkMuted) // current, not the config captured at Start
				a.mu.Unlock()
				args := []string{path.ip, port, strconv.Itoa(peerTimeoutUs(cfg) / 1000), gain}
				if path.relay != nil && path.relay.localSocket != "" {
					args[0], args[1] = "--unix", path.relay.localSocket
					args = append(args, "--recv-buffer", strconv.Itoa(loopBuffer))
				}
				cmd := exec.CommandContext(ctx, filepath.Join(abDir(), "hear-play"), args...)
				cmd.Env = append(os.Environ(), fmt.Sprintf("BRIDGE_PLAYOUT_MS=%d", macPlayoutMs(cfg.PlayoutMs)))
				return cmd, true
			}
			// timeout: the sender keepalives every ≤2s even while squelched, so a silent
			// link for longer than this = half-open (peer slept/vanished). ffmpeg exits,
			// the supervisor relaunches it, and it listens again. Without it, one stale
			// client wedges the single-accept listener and every redial is refused.
			// It is configurable because when NO peer is connected this fires on every
			// cycle, and a short value turns that into a permanent relaunch loop.
			return macPlay()
		}
		// TODO(win-host): play.exe needs a server mode:
		//   play.exe --listen <port>  (accept TCP -> WASAPI render to current default device)
		logf("UNIMPLEMENTED: Windows host play-serve (needs play.exe --listen %d)", talkPort)
		return nil, false

	case roleClientPlayDial: // dial hearPort, play received audio
		if !mac {
			// play.exe (NAudio/WASAPI) plays to the CURRENT default device and
			// re-binds on default-device change (BT headphones, device switch).
			args := []string{path.ip, port, gainArg(cfg)}
			if path.sourceIP != "" {
				args = append(args, "--bind", path.sourceIP)
			} else if path.relay != nil {
				args = append(args, "--recv-buffer", strconv.Itoa(loopBuffer))
			}
			return exec.CommandContext(ctx, playExe(), args...), true
		}
		// Mac client: ffmpeg dials the host and plays to the real output device.
		return macPlay()

	case roleClientCapDial: // dial talkPort, send my captured audio
		if !mac {
			args := []string{path.ip, port}
			if path.relay != nil {
				args = append(args, "--relay", strconv.Itoa(loopBuffer))
			} else if path.sourceIP != "" {
				args = append(args, "--bind", path.sourceIP)
			}
			return exec.CommandContext(ctx, captureExe(), args...), true
		}
		// TODO(mac-client): hear-capture needs a dial mode:
		//   connect to <peer>:<talkPort> and stream BlackHole, instead of listening.
		logf("UNIMPLEMENTED: Mac client capture-dial (needs hear-capture dial mode to %s:%d)", cfg.PeerIP, talkPort)
		return nil, false
	}
	return nil, false
}

func ffmpegTCPInput(path audioPath, cfg Config) string {
	input := "tcp://" + address(path.ip, path.port) + "?"
	if path.host() {
		input += "listen=1&"
	}
	input += "timeout=" + strconv.Itoa(peerTimeoutUs(cfg))
	if path.sourceIP != "" {
		input += "&local_addr=" + path.sourceIP
	}
	return input
}

// ffmpegPlay reads s16le/48k/stereo from a socket and renders it to the macOS
// audiotoolbox device, applying playback gain (0.000–1.000) when below unity.
func ffmpegPlay(ctx context.Context, input, deviceIdx, gain string, inputOptions ...string) *exec.Cmd {
	args := []string{
		"-hide_banner", "-loglevel", "warning", "-nostdin",
		"-fflags", "nobuffer", "-flags", "low_delay",
		"-f", "s16le", "-ar", "48000", "-ch_layout", "stereo",
	}
	args = append(args, inputOptions...)
	args = append(args, "-i", input)
	if gain != "" && gain != "1.000" {
		args = append(args, "-af", "volume="+gain)
	}
	args = append(args, "-f", "audiotoolbox", "-audio_device_index", deviceIdx, "-y", os.DevNull)
	return exec.CommandContext(ctx, ffmpegPath(), args...)
}

// realOutputIndex resolves the raw kAudioHardwarePropertyDevices index of a REAL
// output device (never BlackHole, never the Bridge Out aggregate) for ffmpeg's
// -audio_device_index. Returns "" when none can be resolved.
//
// It must NOT guess. That raw list interleaves INPUT-ONLY devices — on a MacBook
// index 5 is the built-in microphone (0 output channels) and index 6 the speakers —
// so a wrong number makes AudioQueueStart fail with -66637. The previous "0"
// fallback was such a guess, and index 0 is routinely a microphone.
//
// The index is also positional, so it is resolved immediately before each launch:
// any device appearing or disappearing (USB interfaces, virtual devices) shifts
// every later index.
func (a *App) realOutputIndex() string {
	out, err := run(4*time.Second, filepath.Join(abDir(), "find-output-index"))
	if err != nil {
		logf("find-output-index failed: %v", err)
		return ""
	}
	v := strings.TrimSpace(out)
	if v == "" {
		logf("find-output-index resolved no real output device")
		return ""
	}
	return v
}

func (a *App) ensureBridgeOut() {
	if !bridgeOutIsDefault() {
		run(8*time.Second, filepath.Join(abDir(), "make-bridge-out"))
	}
}

// disableLegacyServices stops the old Windows task and its helpers.
func (a *App) disableLegacyServices() {
	if runtime.GOOS == "windows" {
		run(8*time.Second, "schtasks", "/End", "/TN", "HearMac")
		run(8*time.Second, "schtasks", "/Change", "/TN", "HearMac", "/DISABLE")
		run(5*time.Second, "taskkill", "/IM", "ffplay.exe", "/F")
		run(5*time.Second, "taskkill", "/IM", "play.exe", "/F")
		run(5*time.Second, "taskkill", "/IM", "capture.exe", "/F")
	}
}

// ---- config-changing bound methods -------------------------------------

func (a *App) GetConfig() Config {
	if a.window {
		var c Config
		data, _ := a.rpc("GetConfig")
		json.Unmarshal(data, &c)
		return c
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

func (a *App) SetPeerIP(ip string) string {
	if a.window {
		return a.rpcMessage("SetPeerIP", ip)
	}
	return a.reconfigure(func(c *Config) { c.PeerIP = strings.TrimSpace(ip) })
}

func (a *App) SetDirection(dir string) string {
	if a.window {
		return a.rpcMessage("SetDirection", dir)
	}
	return a.reconfigure(func(c *Config) { c.Direction = dir })
}

// SetRole switches whether this machine is the host (listens) or client (dials).
// "" (or anything else) = auto: host on macOS, client elsewhere.
func (a *App) SetRole(r string) string {
	if a.window {
		return a.rpcMessage("SetRole", r)
	}
	if r != "host" && r != "client" {
		r = ""
	}
	return a.reconfigure(func(c *Config) { c.Role = r })
}

func (a *App) ApplyParams(sndKB, captureMs, recvKB, playoutMs, peerTimeoutMs int) string {
	if a.window {
		return a.rpcMessage("ApplyParams", sndKB, captureMs, recvKB, playoutMs, peerTimeoutMs)
	}
	return a.reconfigure(func(c *Config) {
		if sndKB >= 4 {
			c.SndBufKB = sndKB
		}
		if captureMs >= 3 {
			c.CaptureMs = captureMs
		}
		if recvKB >= 4 {
			c.RecvBufKB = recvKB
		}
		if playoutMs >= 50 {
			c.PlayoutMs = macPlayoutMs(playoutMs)
		}
		if peerTimeoutMs >= 2000 {
			c.PeerTimeoutMs = peerTimeoutMs
		}
	})
}

// SetVolume sets the volume (0-100). Where it is the link volume it applies live
// and unmutes: on the receiving host directly, on a send-only client by asking
// the host. Otherwise it is playback gain, which the players take at launch, so
// the bridge restarts.
func (a *App) SetVolume(pct int) string {
	if a.window {
		return a.rpcMessage("SetVolume", pct)
	}
	pct = min(100, max(0, pct))
	cmd := "set " + strconv.Itoa(pct)
	// Choose the volume owner after any transition. Remote I/O uses that
	// run's context so Stop or a peer change can interrupt the exchange.
	a.life.Lock()
	a.mu.Lock()
	cfg, configIssue, unreadable := a.cfg, a.configIssue, a.configUnreadable
	a.mu.Unlock()
	if unreadable {
		a.life.Unlock()
		return configIssue
	}
	if remoteLinkVolume(cfg) {
		ctx, peer := a.runContext, a.runPeer
		a.life.Unlock()
		if ctx == nil || peer == "" {
			return "Start the bridge to change the link volume."
		}
		if _, _, err := a.linkCommand(ctx, peer, cmd); err != nil {
			return "Could not confirm the link volume change: the " + peerName() + " did not answer."
		}
		return fmt.Sprintf("Link volume %d%%", pct)
	}
	defer a.life.Unlock()
	if receiveOnlyMacHost(cfg) {
		a.adjustLink(cmd)
		a.mu.Lock()
		result := a.saveConfigLocked(a.cfg, false)
		a.mu.Unlock()
		if result != "saved" {
			return result
		}
		return fmt.Sprintf("Link volume %d%%", pct)
	}
	return a.reconfigureLocked(func(c *Config) { c.VolumePct = pct }, false)
}

func peerName() string {
	if runtime.GOOS == "darwin" {
		return "Windows machine"
	}
	return "Mac"
}

func (a *App) SetAutoStart(on bool) string {
	if a.window {
		return a.rpcMessage("SetAutoStart", on)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg := a.cfg
	cfg.AutoStart = on
	return a.saveConfigLocked(cfg, false)
}

// Toggle starts or stops the bridge.
func (a *App) Toggle() string {
	if a.window {
		return a.rpcMessage("Toggle")
	}
	a.life.Lock()
	defer a.life.Unlock()
	a.mu.Lock()
	on := a.active
	a.mu.Unlock()
	if on {
		return a.stopLocked()
	}
	return a.startLocked()
}

// MarkGlitch records the owner's audible observation on the supervisor's common
// monotonic clock so it can be joined to sender, receiver, link, and device events.
func (a *App) MarkGlitch() string {
	if a.window {
		return a.rpcMessage("MarkGlitch")
	}
	a.mu.Lock()
	start := a.bridgeStart
	active := a.active
	a.mu.Unlock()
	if !active || start.IsZero() {
		return "Bridge is not running."
	}
	mono := time.Since(start).Nanoseconds()
	logf("event=glitch_mark mono_ns=%d", mono)
	return "Glitch marked in diagnostics."
}

// reconfigure applies a config change and restarts a running bridge in one
// lifecycle transition, so nothing can act on the new config with the old run.
func (a *App) reconfigure(change func(*Config)) string {
	a.life.Lock()
	defer a.life.Unlock()
	return a.reconfigureLocked(change, false)
}

func (a *App) reconfigureLocked(change func(*Config), networkChoice bool) string {
	a.mu.Lock()
	if a.configUnreadable && !networkChoice {
		issue := a.configIssue
		a.mu.Unlock()
		return issue
	}
	cfg := a.cfg
	change(&cfg)
	if err := prepareConfig(&cfg); err != nil {
		a.mu.Unlock()
		return "Could not prepare network settings: " + err.Error()
	}
	if result := a.saveConfigLocked(cfg, networkChoice); result != "saved" {
		a.mu.Unlock()
		return result
	}
	a.migrationNote = ""
	delete(a.networkIssues, "start")
	wasActive := a.active
	a.mu.Unlock()
	if wasActive {
		a.stopLocked()
		return a.startLocked()
	}
	return "saved"
}

// Verify pings the peer and checks for an active stream.
func (a *App) Verify() string {
	if a.window {
		return a.rpcMessage("Verify")
	}
	a.mu.Lock()
	cfg := a.cfg
	active, encrypted := a.active, a.runNetwork.encrypted
	listening, streaming := a.listening, a.streaming
	a.mu.Unlock()
	if !encrypted && active {
		listening, streaming = directAudioStatus(cfg)
	}
	connected := false
	for _, up := range streaming {
		connected = connected || up
	}
	pip := cfg.PeerIP
	host := isHost(cfg)

	// The host listens (the peer dials in), so no peer IP is required here.
	if host && pip == "" {
		var b strings.Builder
		if listening[roleHostCapServe] || listening[roleHostPlayServe] {
			b.WriteString("This machine is the host — the peer connects to it (no peer IP needed here). ")
		} else {
			b.WriteString("This machine is the host, but nothing is listening yet — press Start. ")
		}
		if connected {
			b.WriteString("Peer connected, audio stream active.")
		} else {
			b.WriteString("Waiting for a peer to connect.")
		}
		return b.String()
	}
	if pip == "" {
		return "Enter the host IP above, then Verify."
	}
	ms := pingPeer(pip)
	var b strings.Builder
	if ms >= 0 {
		fmt.Fprintf(&b, "Peer %s reachable (%d ms). ", pip, ms)
	} else {
		fmt.Fprintf(&b, "Peer %s NOT reachable via Tailscale/LAN. ", pip)
	}
	if connected {
		b.WriteString("Audio stream connected.")
	} else {
		b.WriteString("No active audio stream yet.")
	}
	return b.String()
}

func directAudioStatus(cfg Config) (listening, streaming [4]bool) {
	for _, r := range rolesForDirection(cfg.Direction, isHost(cfg)) {
		if !r.supported(runtime.GOOS) {
			continue
		}
		if r.host() {
			streaming[r] = portEstablished(r.publicPort())
			listening[r] = streaming[r] || portListening(r.publicPort())
		} else {
			streaming[r] = connEstablishedToPeer(cfg.PeerIP, r.publicPort())
		}
	}
	return
}

// ---- platform probes (OS-aware: lsof on macOS, netstat on Windows) -------

// portListening: is a local TCP port in LISTEN state (host serving)?
func portListening(port int) bool {
	if runtime.GOOS == "windows" {
		return netstatHas(fmt.Sprintf(":%d", port), "LISTENING")
	}
	out, _ := run(3*time.Second, "lsof", "-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN")
	return strings.Contains(out, "LISTEN")
}

// portEstablished: is a peer connected to my local port (host side)?
func portEstablished(port int) bool {
	if runtime.GOOS == "windows" {
		return netstatHas(fmt.Sprintf(":%d", port), "ESTABLISHED")
	}
	out, _ := run(3*time.Second, "lsof", "-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:ESTABLISHED")
	return strings.Contains(out, "ESTABLISHED")
}

// connEstablishedToPeer: am I (client) connected out to peer:port?
func connEstablishedToPeer(pip string, port int) bool {
	if pip == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return netstatHas(fmt.Sprintf("%s:%d", pip, port), "ESTABLISHED")
	}
	out, _ := run(3*time.Second, "lsof", "-nP", fmt.Sprintf("-iTCP@%s:%d", pip, port), "-sTCP:ESTABLISHED")
	return strings.Contains(out, "ESTABLISHED")
}

func netstatHas(needle, state string) bool {
	out, _ := run(3*time.Second, "netstat", "-an")
	st := strings.ToUpper(state)
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, needle) && strings.Contains(strings.ToUpper(l), st) {
			return true
		}
	}
	return false
}

func bridgeOutIsDefault() bool {
	out, _ := run(5*time.Second, "system_profiler", "SPAudioDataType")
	inBridge := false
	for _, l := range strings.Split(out, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasSuffix(t, ":") && !strings.Contains(t, ": ") {
			inBridge = strings.EqualFold(t, "Bridge Out:")
		}
		if inBridge && strings.Contains(l, "Default Output Device: Yes") {
			return true
		}
	}
	return false
}

func tailscaleBin() string {
	if runtime.GOOS == "darwin" {
		for _, p := range []string{"/opt/homebrew/bin/tailscale", "/usr/local/bin/tailscale", "/Applications/Tailscale.app/Contents/MacOS/Tailscale"} {
			if exists(p) {
				return p
			}
		}
	}
	if runtime.GOOS == "windows" {
		for _, dir := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432")} {
			if p := filepath.Join(dir, "Tailscale", "tailscale.exe"); dir != "" && exists(p) {
				return p
			}
		}
	}
	return "tailscale"
}

func pingPeer(pip string) int {
	out, err := run(6*time.Second, tailscaleBin(), "ping", "-c", "1", pip)
	if err != nil {
		return -1
	}
	for _, tok := range strings.Fields(out) {
		if strings.HasSuffix(tok, "ms") {
			if n, err := strconv.Atoi(strings.TrimSuffix(tok, "ms")); err == nil {
				return n
			}
		}
	}
	return -1
}
