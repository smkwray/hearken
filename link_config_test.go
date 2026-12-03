package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTailscaleBinding(t *testing.T) {
	old := deviceTailscaleIP
	t.Cleanup(func() { deviceTailscaleIP = old })
	cfg := Config{NetworkMode: modeTailscale, Role: "host"}
	for _, missing := range []string{"", "192.0.2.1"} {
		deviceTailscaleIP = func() string { return missing }
		a := &App{cfg: cfg}
		result := a.Start()
		if a.active || result != a.networkIssues["start"] || !strings.Contains(result, "Tailscale IPv4 unavailable") {
			t.Fatalf("Start should refuse and expose the fault, got active=%t status=%q", a.active, result)
		}
	}
	deviceTailscaleIP = old
	ip := deviceTailscaleIP()
	if ip == "" {
		t.Skip("actual listener and dial address require an assigned Tailscale IPv4")
	}
	p, err := planLink(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, port := range []int{hearPort, talkPort, linkCtlPort} {
		// Use an ephemeral port so the test never touches a live bridge.
		ln, err := p.listen(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		local := ln.Addr().(*net.TCPAddr)
		if local.IP.String() != ip {
			t.Fatalf("listener for %d bound to another interface", port)
		}
		client, err := p.dial(ctx, local.String())
		if err != nil {
			t.Fatal(err)
		}
		client.Close()
		if client.LocalAddr().(*net.TCPAddr).IP.String() != ip {
			t.Fatalf("client to %d sourced from another interface", port)
		}
		if loop, err := net.Dial("tcp4", address(loopIP, local.Port)); err == nil {
			loop.Close()
			t.Fatalf("Tailscale listener for %d also accepted loopback traffic", port)
		}
	}
	cfg.Role, cfg.PeerIP = "client", "192.0.2.1"
	if _, err := planLink(cfg); err == nil || !strings.Contains(err.Error(), "host's Tailscale IPv4") {
		t.Fatalf("accepted a non-Tailscale peer address: %v", err)
	}
	t.Log("all three listener roles used the assigned Tailscale IPv4 and rejected loopback; client source matched")
}

func TestTailscaleLossStatus(t *testing.T) {
	a := &App{
		cfg:        Config{Role: "client", NetworkMode: modeTailscale},
		active:     true,
		runNetwork: linkPolicy{bind: "192.0.2.1"},
	}
	if status := a.GetStatus(); status.NetworkIssue != tailscaleUnavailable || status.PeerConnected {
		t.Fatalf("lost source address did not invalidate the audio status: %+v", status)
	}
}

func TestNetworkConfigMigration(t *testing.T) {
	old := deviceTailscaleIP
	t.Cleanup(func() { deviceTailscaleIP = old })
	isolateConfig(t)
	deviceTailscaleIP = func() string { return "" }
	newHost := NewApp()
	if newHost.cfg.NetworkMode != modeLAN || !newHost.cfg.Encrypt || newHost.configIssue != "" {
		t.Fatal("new install without Tailscale should default to encrypted Local network")
	}
	if isHost(newHost.cfg) {
		if _, err := parsePairing(newHost.PairingCode()); err != nil {
			t.Fatal("new host did not generate a pairing code")
		}
	}
	if err := os.Remove(configPath()); err != nil {
		t.Fatal(err)
	}
	deviceTailscaleIP = func() string { return "100.64.0.1" }
	if c := NewApp().cfg; c.NetworkMode != modeTailscale || c.encrypted() {
		t.Fatal("new install with Tailscale should select Tailscale without app encryption")
	}
	for _, tc := range []struct{ peer, mode string }{
		{"100.64.0.1", modeTailscale},
		{"100.127.255.254", modeTailscale},
		{"100.128.0.1", modeLAN},
		{"192.0.2.1", modeLAN},
		{"", modeLAN},
	} {
		if err := os.Remove(configPath()); err != nil {
			t.Fatal(err)
		}
		legacy, _ := json.Marshal(map[string]any{"peerIP": tc.peer, "volumePct": 29, "role": "host", "sndBufKB": 32})
		if err := os.WriteFile(configPath(), legacy, 0644); err != nil {
			t.Fatal(err)
		}
		a := NewApp()
		c := a.cfg
		if c.NetworkMode != tc.mode || c.Encrypt || c.PeerIP != tc.peer ||
			c.VolumePct != 29 || c.SndBufKB != 32 || a.migrationNote == "" || a.configIssue != "" {
			t.Fatalf("legacy peer %s did not migrate to %s with existing values", tc.peer, tc.mode)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(configPath())
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("old config did not become user-only")
			}
		}
		if a := NewApp(); a.migrationNote != "" {
			t.Fatal("migration note repeated after reopening the persisted configuration")
		}
	}
}

func TestLegacyPlaybackBindMigration(t *testing.T) {
	old := deviceTailscaleIP
	t.Cleanup(func() { deviceTailscaleIP = old })
	for _, tc := range []struct{ name, bind, assigned, mode string }{
		{"matching", "100.64.0.1", "100.64.0.1", modeTailscale},
		{"tunnel down", "100.64.0.1", "", modeRequired},
		{"other interface", "192.0.2.1", "100.64.0.1", modeRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfig(t)
			t.Setenv("HEARKEN_PLAY_BIND_IP", tc.bind)
			deviceTailscaleIP = func() string { return tc.assigned }
			if err := os.MkdirAll(filepath.Dir(configPath()), 0700); err != nil {
				t.Fatal(err)
			}
			legacy := []byte(`{"peerIP":"","role":"host","direction":"clientToHost"}`)
			if err := os.WriteFile(configPath(), legacy, 0600); err != nil {
				t.Fatal(err)
			}
			a := NewApp()
			if a.cfg.NetworkMode != tc.mode || a.cfg.Encrypt {
				t.Fatalf("migration selected %+v, want %s without encryption", a.cfg, tc.mode)
			}
			if tc.mode == modeTailscale {
				if p, err := planLink(a.cfg); err != nil || p.bind != tc.bind {
					t.Fatalf("legacy bind was lost: %s, %v", p.bind, err)
				}
				return
			}
			t.Setenv("HEARKEN_PLAY_BIND_IP", "")
			a = NewApp()
			if r := a.Start(); r != chooseNetwork || a.active || a.GetStatus().NetworkIssue != chooseNetwork {
				t.Fatalf("Start did not block for a network choice: %q", r)
			}
			if r := a.SetNetwork(modeLAN, false); r != "saved" || NewApp().cfg.NetworkMode != modeLAN {
				t.Fatalf("explicit choice failed: %q", r)
			}
		})
	}
}

func TestUnreadableConfigRequiresExplicitNetworkChoice(t *testing.T) {
	code := formatPairing([32]byte{0, 1, 2, 3, 19, 255})
	for _, tc := range []struct{ name, invalid string }{
		{"malformed JSON", `{"networkMode":`},
		{"empty mode", `{"networkMode":""}`},
		{"unknown mode", `{"networkMode":"other"}`},
		{"null config", `null`},
		{"encrypted config missing mode", `{"role":"client","encrypt":true,"peerCode":"` + code + `"}`},
		{"local mode missing encrypt", `{"role":"client","networkMode":"local","peerCode":"` + code + `"}`},
		{"local mode with null encrypt", `{"role":"client","networkMode":"local","encrypt":null,"peerCode":"` + code + `"}`},
		{"pairing code without mode", `{"role":"client","peerCode":"` + code + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := tc.invalid
			isolateConfig(t)
			path := configPath()
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
				t.Fatal(err)
			}
			a := NewApp()
			status := a.GetStatus()
			if got := a.Start(); got == "" || got != status.NetworkIssue || status.NetworkMode != modeRequired || a.active {
				t.Errorf("Start returned %q in mode %q with status %q", got, status.NetworkMode, status.NetworkIssue)
			}
			for _, got := range []string{a.SetAutoStart(false), a.SetVolumeKeys(false), a.SetPeerIP("192.0.2.1"), a.SetVolume(20)} {
				if got == "" || got != status.NetworkIssue {
					t.Errorf("unrelated setter did not refuse the write: %q", got)
				}
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != invalid {
				t.Errorf("an unrelated setter changed the unreadable config: %s, %v", data, err)
			}
			if got := a.SetNetwork(modeLAN, true); got != "saved" {
				t.Fatal(got)
			}
			entries, err := filepath.Glob(filepath.Join(filepath.Dir(path), "config-unreadable-*", "config.json"))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected one preserved config: %v, %v", entries, err)
			}
			if data, err := os.ReadFile(entries[0]); err != nil || string(data) != invalid {
				t.Fatalf("unreadable config was not preserved: %s, %v", data, err)
			}
			next := NewApp().GetConfig()
			if !next.encrypted() || !next.AutoStart || !next.VolumeKeys || next.PeerIP != "" || next.VolumePct != 100 {
				t.Fatalf("recovery did not retain defaults and the explicit choice: %+v", next)
			}
		})
	}
}

func TestInvalidNetworkModeCannotPlanPlainLAN(t *testing.T) {
	for _, mode := range []string{"", "other"} {
		if _, err := planLink(Config{NetworkMode: mode, Role: "host"}); err == nil {
			t.Errorf("planned a link with network mode %q", mode)
		}
	}
}

func TestPairingCode(t *testing.T) {
	key := [32]byte{0, 1, 2, 3, 19, 255}
	code := formatPairing(key)
	raw := strings.ReplaceAll(code, "-", "")
	if len(raw) != 56 {
		t.Fatal("expected 52 data symbols and a four-symbol checksum")
	}
	typed := "\n" + strings.ReplaceAll(strings.ToLower(code), "-", " ") + "\n"
	decoded, err := parsePairing(typed)
	if decoded != key || err != nil {
		t.Fatalf("normalized code failed to decode: %v", err)
	}
	for i, c := range raw {
		typo := byte('0')
		if c == '0' {
			typo = '1'
		}
		if _, err := parsePairing(raw[:i] + string(typo) + raw[i+1:]); err == nil {
			t.Fatalf("one-character typo at %d accepted", i)
		}
	}
	for _, wrong := range []string{raw[:55], raw + "1", "U" + raw[1:]} {
		if _, err := parsePairing(wrong); err == nil {
			t.Fatal("malformed code accepted")
		}
	}

	isolateConfig(t)
	a := NewApp()
	a.cfg.Role = "host"
	if result := a.SetNetwork(modeLAN, true); result != "saved" {
		t.Fatal(result)
	}
	first := a.PairingCode()
	if _, err := parsePairing(first); err != nil {
		t.Fatal("enabling encryption on the host did not create a valid code")
	}
	if r := a.NewPairingCode(); r != "saved" {
		t.Fatal(r)
	}
	if second := NewApp().PairingCode(); second == first || second == "" {
		t.Fatal("replacement host code did not persist")
	}
	if r := a.SetRole("client"); r != "saved" {
		t.Fatal(r)
	}
	if _, err := planLink(a.cfg); err == nil {
		t.Fatal("generated host code leaked into client role")
	}
	if r := a.SetPairingCode(typed); r != "saved" {
		t.Fatal(r)
	}
	client := NewApp()
	p, err := planLink(client.cfg)
	if err != nil || p.key != key || !p.encrypted {
		t.Fatalf("saved pairing code does not configure the production session: %v", err)
	}
	if r := client.SetPairingCode("incorrect"); r == "saved" {
		t.Fatal("invalid code was saved")
	}
	if p, _ := planLink(NewApp().cfg); p.key != key {
		t.Fatal("rejecting a typo changed the saved key")
	}
}
