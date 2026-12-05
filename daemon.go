package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"fyne.io/systray"
)

//go:embed assets/menubar-glyph.png
var menubarGlyph []byte // black elephant silhouette (macOS template — auto light/dark)

//go:embed assets/tray-glyph.ico
var trayGlyphICO []byte // teal elephant silhouette (Windows taskbar)

// superviseDaemon is the Windows launcher's entry point. The child exits
// successfully on tray Quit and when a second launch opens Settings.
func superviseDaemon() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for delay := minRelaunchWait; ; delay = min(2*delay, maxRelaunchWait) {
		started := time.Now()
		cmd := exec.Command(exe, "--supervised")
		// The daemon sees EOF if Windows ends the launcher. Wait closes the
		// write end after a normal daemon exit.
		if _, err := cmd.StdinPipe(); err != nil {
			return err
		}
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		if err == nil {
			return nil
		}
		if time.Since(started) >= healthyRun {
			delay = minRelaunchWait
		}
		if dir, pathErr := openPrivatePath(filepath.Dir(configPath()), true, verifyPrivate); pathErr == nil {
			logf("event=daemon_restart error=%v retry_in=%s", err, delay)
			dir.Close()
		}
		time.Sleep(delay)
	}
}

// runDaemon is the default (headless) mode: it owns the bridge, serves a local
// control API for the window, and shows a tray/menubar icon. No WebView.
func runDaemon(supervised bool) error {
	lock, err := openDaemonLock()
	if err != nil {
		return fmt.Errorf("secure the Hearken daemon lock: %w", err)
	}
	defer lock.Close()
	acquired, err := acquireDaemonLock(lock)
	if err != nil {
		logf("daemon lock: %v", err)
		return fmt.Errorf("acquire the Hearken daemon lock: %w", err)
	}
	if !acquired {
		openWindow()
		return nil
	}
	ln, endpoint, err := listenControl()
	if err != nil {
		return fmt.Errorf("secure the Hearken Settings endpoint: %w", err)
	}
	defer ln.Close()
	defer os.Remove(controlPath())
	app := NewApp()
	app.daemonLock = lock
	go app.serveControl(ln, endpoint.Token)
	app.autoStart()
	runTray(app, supervised) // blocks on the main thread (required for the menubar)
	return nil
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

func runTray(app *App, supervised bool) {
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

		var launcherExited <-chan struct{}
		if supervised {
			done := make(chan struct{})
			launcherExited = done
			go func() {
				io.Copy(io.Discard, os.Stdin)
				close(done)
			}()
		}
		go func() {
			for {
				select {
				case <-mOpen.ClickedCh:
					openWindow()
					continue
				case <-mQuit.ClickedCh:
				case <-launcherExited:
				}
				app.Stop()
				systray.Quit()
				return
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
