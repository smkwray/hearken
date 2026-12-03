package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSettingsRPCRequiresAuthenticatedDaemonAndClient(t *testing.T) {
	isolateConfig(t)
	a := NewApp()
	a.cfg.Role = "host"
	if status := a.SetNetwork(modeLAN, true); status != "saved" {
		t.Fatal(status)
	}

	ln, first, err := listenControl()
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	ln, endpoint, err := listenControl()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if first.Token == endpoint.Token || bytes.Equal(first.Cert, endpoint.Cert) {
		t.Fatal("daemon credentials did not rotate")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(controlPath())
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("daemon endpoint is not user-only")
		}
	}
	go a.serveControl(ln, endpoint.Token)
	window := &App{window: true}
	client, err := endpoint.client()
	if err != nil {
		t.Fatal(err)
	}

	for _, method := range []string{"SetNetwork", "SetPairingCode", "NewPairingCode", "SetPeerIP", "SetRole",
		"SetDirection", "SetVolume", "ApplyParams", "Toggle", "MarkGlitch", "SetAutoStart", "SetVolumeKeys"} {
		for _, token := range []string{"", first.Token} {
			req, err := http.NewRequest(http.MethodPost, endpoint.url(), strings.NewReader(fmt.Sprintf(`{"M":%q}`, method)))
			if err != nil {
				t.Fatal(err)
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s with missing or stale token returned %d", method, resp.StatusCode)
			}
		}
	}
	code := window.PairingCode()
	if _, err := parsePairing(code); err != nil {
		t.Fatal("window could not read its user's host code")
	}
	data, _ := window.rpc("GetConfig")
	if encoded := string(data); encoded == "" || strings.Contains(encoded, code) || strings.Contains(encoded, endpoint.Token) {
		t.Fatal("Settings could not read config or the RPC exposed a secret")
	}
	if r := window.SetNetwork(modeLAN, false); r != "saved" || a.GetConfig().encrypted() {
		t.Fatal("authenticated Settings window could not save network mode")
	}

	var requests atomic.Int32
	impostor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"r":"saved"}`)
	}))
	defer impostor.Close()
	endpoint.Port = impostor.Listener.Addr().(*net.TCPAddr).Port
	if err := writePrivateJSON(controlPath(), endpoint); err != nil {
		t.Fatal(err)
	}
	if r := window.SetPairingCode(code); r != daemonUnavailable || requests.Load() != 0 {
		t.Fatal("Settings sent an RPC to an endpoint that could not prove its identity")
	}
}

func TestDaemonLock(t *testing.T) {
	isolateConfig(t)
	first, err := openDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := openDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if ok, err := lockControlFile(first); !ok || err != nil {
		t.Fatalf("first daemon could not lock its config directory: %v", err)
	}
	if ok, err := lockControlFile(second); ok || err != nil {
		t.Fatalf("second daemon did not detect the held lock: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, err := lockControlFile(second); !ok || err != nil {
		t.Fatalf("daemon lock could not be reclaimed: %v", err)
	}
}
