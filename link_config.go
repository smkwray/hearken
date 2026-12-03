package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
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
	modeTailscale        = "tailscale"
	modeLAN              = "local"
	modeRequired         = "choose"
	tailscaleUnavailable = "Tailscale IPv4 unavailable. Connect Tailscale or choose Local network."
	chooseNetwork        = "The previous bind address requires a network choice. Choose Tailscale or Local network."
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
	if err != nil || !tailscaleAddress(ip) || !localIPv4Assigned(ip) {
		return ""
	}
	return ip
}

func localIPv4Assigned(ip string) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		assigned, _, _ := strings.Cut(a.String(), "/")
		if ip == assigned {
			return true
		}
	}
	return false
}

func effectiveMode(c Config) string {
	switch c.NetworkMode {
	case modeLAN, modeTailscale:
		return c.NetworkMode
	default:
		return modeRequired
	}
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
		// A dangling link is an existing unreadable config, not a new install.
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return c, "", err
		}
		c.NetworkMode, c.Encrypt = modeLAN, true
		if ip := deviceTailscaleIP(); tailscaleAddress(ip) {
			c.NetworkMode = modeTailscale
		}
		return c, "", nil
	}
	if err != nil {
		return c, "", err
	}
	d := &struct {
		Config
		Mode       json.RawMessage `json:"networkMode"`
		Encryption json.RawMessage `json:"encrypt"`
		HostCode   json.RawMessage `json:"hostCode"`
		PeerCode   json.RawMessage `json:"peerCode"`
	}{Config: c}
	if err := json.Unmarshal(b, &d); err != nil {
		return c, "", err
	}
	if d == nil {
		return c, "", errors.New("expected a configuration object")
	}
	legacy := d.Mode == nil && d.Encryption == nil && d.HostCode == nil && d.PeerCode == nil
	if !legacy {
		if d.Mode == nil {
			return c, "", errors.New("missing network mode")
		}
		if err := json.Unmarshal(d.Mode, &d.NetworkMode); err != nil {
			return c, "", err
		}
		if effectiveMode(d.Config) == modeRequired && d.NetworkMode != modeRequired {
			return c, "", errors.New("invalid network mode")
		}
		var encrypt *bool
		if d.Encryption != nil {
			if err := json.Unmarshal(d.Encryption, &encrypt); err != nil {
				return c, "", err
			}
		}
		if d.NetworkMode == modeLAN && encrypt == nil {
			return c, "", errors.New("Local network requires an encryption setting")
		}
		if encrypt != nil {
			d.Encrypt = *encrypt
		}
		if d.HostCode != nil {
			if err := json.Unmarshal(d.HostCode, &d.hostCode); err != nil {
				return c, "", err
			}
		}
		if d.PeerCode != nil {
			if err := json.Unmarshal(d.PeerCode, &d.peerCode); err != nil {
				return c, "", err
			}
		}
	}
	c = d.Config
	c.PlayoutMs = macPlayoutMs(c.PlayoutMs)
	var note string
	if legacy {
		// Only a successfully decoded config predating Network mode can
		// migrate to legacy plaintext LAN without a fresh user choice.
		c.NetworkMode, c.Encrypt = modeLAN, false
		note = "Network set to Local network. Encryption is off for the existing configuration."
		if tailscaleAddress(c.PeerIP) {
			c.NetworkMode = modeTailscale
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
	}
	return c, note, nil
}

func readPrivateConfig() (diskConfig, error) {
	var d diskConfig
	b, err := readPrivateFile(configPath())
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	return d, err
}

// Write to a temporary file in the same directory. Restrict permissions before
// writing any secret, then atomically replace the previous config and its ACL.
func writeConfig(path string, c Config) error {
	return writePrivateJSON(path, diskConfig{c, c.hostCode, c.peerCode})
}

func writePrivateJSON(path string, value any) error {
	staged, err := stagePrivateJSON(filepath.Dir(path), value)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	return os.Rename(staged, path)
}

func stagePrivateJSON(dir string, value any) (path string, err error) {
	if err := ensurePrivateDir(dir); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return "", err
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	if err := restrictConfigFile(f); err != nil {
		return "", err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return f.Name(), f.Close()
}

func (a *App) loadConfig() Config {
	c, note, err := readConfig(configPath())
	if err != nil {
		a.configUnreadable = true
		a.configIssue = "Could not load the configuration. Choose Tailscale or Local network to save a new configuration. The original will be kept. " + err.Error()
		c.NetworkMode = modeRequired
		return c
	}
	if err = prepareConfig(&c); err == nil {
		err = writeConfig(configPath(), c)
	}
	if err != nil {
		a.configIssue = "Could not secure the configuration: " + err.Error()
	} else {
		a.migrationNote = note
	}
	return c
}

// saveConfigLocked is shared by the setters and the debounced link volume save.
func (a *App) saveConfigLocked(cfg Config, networkChoice bool) string {
	if a.configUnreadable && !networkChoice {
		return a.configIssue
	}
	path := configPath()
	var err error
	if a.configUnreadable {
		err = replaceUnreadableConfig(path, cfg)
	} else {
		err = writeConfig(path, cfg)
	}
	if err != nil {
		message := "Could not save the configuration: " + err.Error()
		if !a.configUnreadable {
			a.configIssue = message
		}
		logf("event=config_save_failed error=%v", err)
		return message
	}
	a.cfg, a.configIssue, a.configUnreadable = cfg, "", false
	return "saved"
}

func replaceUnreadableConfig(path string, c Config) error {
	base := filepath.Dir(path)
	staged, err := stagePrivateJSON(base, diskConfig{c, c.hostCode, c.peerCode})
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	dir, err := os.MkdirTemp(base, "config-unreadable-")
	if err != nil {
		return err
	}
	defer os.Remove(dir) // retains a nonempty backup directory
	backup := filepath.Join(dir, filepath.Base(path))
	if err := os.Rename(path, backup); err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		if restoreErr := os.Rename(backup, path); restoreErr != nil {
			return fmt.Errorf("%w (original configuration kept at %s, restore failed: %v)", err, backup, restoreErr)
		}
		return err
	}
	return nil
}

func (a *App) SetNetwork(mode string, encrypt bool) string {
	if a.window {
		return a.rpcMessage("SetNetwork", mode, encrypt)
	}
	if effectiveMode(Config{NetworkMode: mode}) == modeRequired {
		return "Choose Tailscale or Local network."
	}
	a.life.Lock()
	defer a.life.Unlock()
	return a.reconfigureLocked(func(c *Config) { c.NetworkMode, c.Encrypt = mode, encrypt }, true)
}

func (a *App) SetPairingCode(code string) string {
	if a.window {
		return a.rpcMessage("SetPairingCode", code)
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
	return a.reconfigureLocked(func(c *Config) { c.peerCode = formatPairing(key) }, false)
}

func (a *App) NewPairingCode() string {
	if a.window {
		return a.rpcMessage("NewPairingCode")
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
	return a.reconfigureLocked(func(c *Config) { c.hostCode = code }, false)
}

// The Settings window reads the host code from its own user's private file.
func (a *App) PairingCode() string {
	if a.window {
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

func planLink(c Config) (linkPolicy, error) {
	p := linkPolicy{bind: "0.0.0.0", encrypted: c.encrypted()}
	switch effectiveMode(c) {
	case modeTailscale:
		p.bind = deviceTailscaleIP()
		if !tailscaleAddress(p.bind) {
			return p, errors.New(tailscaleUnavailable)
		}
		if !isHost(c) && !tailscaleAddress(c.PeerIP) {
			return p, errors.New("Set the host's Tailscale IPv4 address.")
		}
	case modeLAN:
	case modeRequired:
		return p, errors.New(chooseNetwork)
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
