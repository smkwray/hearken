package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	modeTailscale = "tailscale"
	modeLAN       = "local"
	modeRequired  = "choose"
	chooseNetwork = "The previous bind address requires a network choice. Choose Tailscale or Local network."
)

var (
	tailscaleRange    = netip.MustParsePrefix("100.64.0.0/10")
	pairingBase32     = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)
	pairingInvalid    = errors.New("Invalid pairing code. Check the code and paste it again.")
	deviceTailscaleIP = localTailscaleIP
)

type diskConfig struct {
	Config
	HostCode string `json:"hostCode,omitempty"`
	PeerCode string `json:"peerCode,omitempty"`
	Token    string `json:"localToken,omitempty"`
}

func tailscaleAddress(s string) bool {
	ip, err := netip.ParseAddr(s)
	return err == nil && tailscaleRange.Contains(ip)
}

// Require both the local Tailscale daemon's address and an actual assigned
// interface address. A CGNAT address by itself does not identify Tailscale.
func localTailscaleIP() string {
	out, err := run(2*time.Second, tailscaleBin(), "ip", "-4")
	ip := strings.TrimSpace(out)
	if err != nil || !tailscaleAddress(ip) {
		return ""
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		assigned, _, _ := strings.Cut(a.String(), "/")
		if ip == assigned {
			return ip
		}
	}
	return ""
}

func effectiveMode(c Config) string {
	if c.NetworkMode != "" {
		return c.NetworkMode
	}
	if tailscaleAddress(c.PeerIP) {
		return modeTailscale
	}
	return modeLAN
}

func (c Config) encrypted() bool { return effectiveMode(c) == modeLAN && c.Encrypt }

func formatPairing(key [32]byte) string {
	check := sha256.Sum256(key[:])
	s := pairingBase32.EncodeToString(key[:]) + pairingBase32.EncodeToString(check[:3])[:4]
	var groups []string
	for len(s) > 0 {
		n := min(4, len(s))
		groups = append(groups, s[:n])
		s = s[n:]
	}
	return strings.Join(groups, "-")
}

func parsePairing(code string) ([32]byte, error) {
	var key [32]byte
	s := strings.Map(func(r rune) rune {
		switch r {
		case '-', ' ', '\t', '\n', '\r':
			return -1
		case 'O':
			return '0'
		case 'I', 'L':
			return '1'
		}
		return r
	}, strings.ToUpper(code))
	if len(s) != 56 {
		return key, pairingInvalid
	}
	b, err := pairingBase32.DecodeString(s[:52])
	if err != nil || len(b) != len(key) {
		return key, pairingInvalid
	}
	copy(key[:], b)
	if strings.ReplaceAll(formatPairing(key), "-", "") != s {
		return [32]byte{}, pairingInvalid
	}
	return key, nil
}

func newPairingCode() (string, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	return formatPairing(key), nil
}

func (c Config) pairingKey() ([32]byte, error) {
	code := c.peerCode
	if isHost(c) {
		code = c.hostCode
	}
	return parsePairing(code)
}

func prepareConfig(c *Config) error {
	if c.localToken == "" {
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		c.localToken = hex.EncodeToString(token[:])
	}
	if c.encrypted() && isHost(*c) && c.hostCode == "" {
		code, err := newPairingCode()
		if err != nil {
			return err
		}
		c.hostCode = code
	}
	return nil
}

func readConfig(path string) (Config, string, error) {
	c := defaultConfig()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		c.NetworkMode, c.Encrypt = modeLAN, true
		if ip := deviceTailscaleIP(); tailscaleAddress(ip) {
			c.NetworkMode = modeTailscale
		}
		return c, "", nil
	}
	if err != nil {
		return c, "", err
	}
	d := diskConfig{Config: c}
	if err := json.Unmarshal(b, &d); err != nil {
		return c, "", err
	}
	c = d.Config
	c.hostCode, c.peerCode, c.localToken = d.HostCode, d.PeerCode, d.Token
	c.PlayoutMs = macPlayoutMs(c.PlayoutMs)
	var note string
	switch c.NetworkMode {
	case "":
		c.NetworkMode, c.Encrypt = effectiveMode(c), false
		note = "Network set to Local network. Encryption is off for the existing configuration."
		if c.NetworkMode == modeTailscale {
			note = "Network set to Tailscale for the existing peer address."
		}
		if bind := os.Getenv("HEARKEN_PLAY_BIND_IP"); bind != "" && bind != "0.0.0.0" {
			if tailscaleAddress(bind) && bind == deviceTailscaleIP() {
				c.NetworkMode = modeTailscale
				note = "Network set to Tailscale for the existing bind address."
			} else {
				c.NetworkMode, note = modeRequired, ""
			}
		}
	case modeLAN, modeTailscale, modeRequired:
	default:
		return c, "", errors.New("invalid network mode")
	}
	return c, note, nil
}

func readPrivateConfig() (diskConfig, error) {
	var d diskConfig
	b, err := os.ReadFile(configPath())
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	return d, err
}

// Write to a temporary file in the same directory. Restrict permissions before
// writing any secret, then atomically replace the previous config and its ACL.
func writeConfig(path string, c Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := restrictConfigFile(f); err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(diskConfig{c, c.hostCode, c.peerCode, c.localToken}); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (a *App) loadConfig() Config {
	c, note, err := readConfig(configPath())
	if err == nil {
		err = prepareConfig(&c)
		if err == nil {
			err = writeConfig(configPath(), c)
		}
	}
	if err != nil {
		a.configIssue = "Could not load or secure the configuration: " + err.Error()
	} else {
		a.migrationNote = note
	}
	return c
}

// saveConfig is called with a.mu held, including from the debounced link save.
func (a *App) saveConfig() {
	if err := writeConfig(configPath(), a.cfg); err != nil {
		a.configIssue = "Could not save the configuration: " + err.Error()
		logf("event=config_save_failed error=%v", err)
	} else {
		a.configIssue = ""
	}
}

func (a *App) SetNetwork(mode string, encrypt bool) string {
	if a.daemon != "" {
		return a.networkRPC("SetNetwork", mode, encrypt)
	}
	if mode != modeLAN && mode != modeTailscale {
		return "Choose Tailscale or Local network."
	}
	return a.reconfigure(func(c *Config) { c.NetworkMode, c.Encrypt = mode, encrypt })
}

func (a *App) SetPairingCode(code string) string {
	if a.daemon != "" {
		return a.networkRPC("SetPairingCode", code)
	}
	key, err := parsePairing(code)
	if err != nil {
		return err.Error()
	}
	a.life.Lock()
	defer a.life.Unlock()
	if isHost(a.GetConfig()) {
		return "Copy the host's code to the client."
	}
	return a.reconfigureLocked(func(c *Config) { c.peerCode = formatPairing(key) })
}

func (a *App) NewPairingCode() string {
	if a.daemon != "" {
		return a.networkRPC("NewPairingCode")
	}
	a.life.Lock()
	defer a.life.Unlock()
	if c := a.GetConfig(); !isHost(c) || !c.encrypted() {
		return "Enable encryption on the host first."
	}
	code, err := newPairingCode()
	if err != nil {
		return "Could not generate a pairing code."
	}
	return a.reconfigureLocked(func(c *Config) { c.hostCode = code })
}

// The Settings window reads the host code from its own user's private file.
func (a *App) PairingCode() string {
	if a.daemon != "" {
		d, err := readPrivateConfig()
		if err == nil && isHost(d.Config) && d.Config.encrypted() {
			return d.HostCode
		}
		return ""
	}
	c := a.GetConfig()
	if c.encrypted() && isHost(c) {
		return c.hostCode
	}
	return ""
}

func (a *App) networkRPC(method string, args ...any) string {
	var reply string
	if err := json.Unmarshal(a.rpc(method, args...), &reply); err != nil {
		return "Could not save network settings."
	}
	return reply
}

func planLink(c Config) (linkPolicy, error) {
	p := linkPolicy{bind: "0.0.0.0", encrypted: c.encrypted()}
	switch effectiveMode(c) {
	case modeTailscale:
		p.bind = deviceTailscaleIP()
		if !tailscaleAddress(p.bind) {
			return p, errors.New("Tailscale IPv4 unavailable. Connect Tailscale or choose Local network.")
		}
		if !isHost(c) && !tailscaleAddress(c.PeerIP) {
			return p, errors.New("Set the host's Tailscale IPv4 address.")
		}
	case modeLAN:
	case modeRequired:
		return p, errors.New(chooseNetwork)
	default:
		return p, fmt.Errorf("Invalid network mode %q.", c.NetworkMode)
	}
	if p.encrypted {
		key, err := c.pairingKey()
		if err != nil {
			return p, errors.New("Set a valid pairing code before starting encrypted audio.")
		}
		p.key = key
	}
	return p, nil
}
