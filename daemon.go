package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"fyne.io/systray"
)

//go:embed assets/menubar-glyph.png
var menubarGlyph []byte // black elephant silhouette (macOS template — auto light/dark)

//go:embed assets/tray-glyph.ico
var trayGlyphICO []byte // teal elephant silhouette (Windows taskbar)

// runDaemon is the default (headless) mode: it owns the bridge, serves a local
// control API for the window, and shows a tray/menubar icon. No WebView.
func runDaemon() {
	lock, err := openDaemonLock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not secure the Hearken daemon lock: %v\n", err)
		return
	}
	defer lock.Close()
	acquired, err := acquireDaemonLock(lock)
	if err != nil {
		logf("daemon lock: %v", err)
		return
	}
	if !acquired {
		openWindow()
		return
	}
	ln, endpoint, err := listenControl()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not secure the Hearken Settings endpoint: %v\n", err)
		return
	}
	defer ln.Close()
	defer os.Remove(controlPath())
	app := NewApp()
	app.daemonLock = lock
	go app.serveControl(ln, endpoint.Token)
	app.autoStart()
	runTray(app) // blocks on the main thread (required for the menubar)
}

// dispatch maps an RPC method name + JSON args to the real App method.
func (a *App) dispatch(m string, args []json.RawMessage) any {
	s := func(i int) (v string) {
		if i < len(args) {
			json.Unmarshal(args[i], &v)
		}
		return
	}
	n := func(i int) (v int) {
		if i < len(args) {
			json.Unmarshal(args[i], &v)
		}
		return
	}
	b := func(i int) (v bool) {
		if i < len(args) {
			json.Unmarshal(args[i], &v)
		}
		return
	}
	switch m {
	case "GetStatus":
		return a.GetStatus()
	case "GetConfig":
		return a.GetConfig()
	case "SetNetwork":
		return a.SetNetwork(s(0), b(1))
	case "SetPairingCode":
		return a.SetPairingCode(s(0))
	case "NewPairingCode":
		return a.NewPairingCode()
	case "SetPeerIP":
		return a.SetPeerIP(s(0))
	case "SetRole":
		return a.SetRole(s(0))
	case "SetDirection":
		return a.SetDirection(s(0))
	case "SetVolume":
		return a.SetVolume(n(0))
	case "ApplyParams":
		return a.ApplyParams(n(0), n(1), n(2), n(3), n(4))
	case "Toggle":
		return a.Toggle()
	case "MarkGlitch":
		return a.MarkGlitch()
	case "Verify":
		return a.Verify()
	case "DiscoverPeers":
		return a.DiscoverPeers()
	case "SetAutoStart":
		return a.SetAutoStart(b(0))
	case "SetVolumeKeys":
		return a.SetVolumeKeys(b(0))
	}
	return nil
}

// openWindow launches this same binary in window mode (the Wails config window).
func openWindow() {
	exe, err := os.Executable()
	if err != nil {
		logf("open window: cannot resolve own path: %v", err)
		return
	}
	cmd := exec.Command(exe, "--window")
	if err := cmd.Start(); err != nil {
		logf("open window: %v", err)
		return
	}
	go cmd.Wait() // reap it; otherwise every closed window leaves a zombie child
}

func runTray(app *App) {
	onReady := func() {
		if runtime.GOOS == "windows" {
			systray.SetIcon(trayGlyphICO)
		} else {
			systray.SetTemplateIcon(menubarGlyph, menubarGlyph) // macOS adapts to light/dark
		}
		systray.SetTooltip("hearken")
		installReopenHandler()
		mStatus := systray.AddMenuItem("starting…", "")
		mStatus.Disable()
		mOpen := systray.AddMenuItem("Open hearken", "Open the config window")
		systray.AddSeparator()
		mQuit := systray.AddMenuItem("Quit hearken", "Stop the bridge and quit")

		go func() {
			for {
				select {
				case <-mOpen.ClickedCh:
					openWindow()
				case <-mQuit.ClickedCh:
					app.Stop()
					systray.Quit()
					return
				}
			}
		}()
		go func() {
			// Avoid a synchronous AppKit menu-item update every 2s when the
			// displayed state is unchanged. The observed hang was in AppKit /
			// FrontBoard while drawing the status item; the process sample did
			// not establish these menu updates as its cause.
			prev := ""
			for {
				s := app.GetStatus()
				t := "Idle"
				if s.Active {
					if s.PeerConnected {
						t = "Streaming · peer connected"
					} else {
						t = "Streaming · waiting for peer"
					}
				}
				tip := "hearken"
				if s.Active && s.LinkVolume && (!s.LinkRemote || s.LinkReachable) {
					link := fmt.Sprintf("link %d%%", s.VolumePct)
					if s.LinkMuted {
						link = "link muted"
					}
					t += " · " + link
					tip += " · " + link
				}
				if t != prev {
					prev = t
					mStatus.SetTitle(t)
					systray.SetTooltip(tip)
				}
				time.Sleep(2 * time.Second)
			}
		}()
	}
	systray.Run(onReady, func() {})
}
