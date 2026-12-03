package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestLinkControlNetworkModes(t *testing.T) {
	for _, name := range []string{"plain", "encrypted"} {
		t.Run(name, func(t *testing.T) {
			isolateConfig(t)
			l := testListen(t, false)
			old := linkCtlPort
			linkCtlPort = l.Addr().(*net.TCPAddr).Port
			t.Cleanup(func() { linkCtlPort = old })
			rx := &App{cfg: Config{VolumePct: 42}}
			p := linkPolicy{encrypted: name == "encrypted", key: testLinkKey}
			ctx, cancel := context.WithCancel(context.Background())
			rx.wg.Add(1)
			go func() {
				defer rx.wg.Done()
				rx.serveLinkControl(ctx, l, p)
			}()
			t.Cleanup(func() { cancel(); rx.wg.Wait(); rx.flushConfigSave() })
			tx := &App{runNetwork: p}
			t.Cleanup(tx.closeLinkControl)
			pct, muted, err := tx.linkCommand(context.Background(), loopIP, "step 7")
			if err != nil || pct != 49 || muted || rx.GetConfig().VolumePct != 49 {
				t.Fatalf("link exchange did not apply the command once: %d %t %v", pct, muted, err)
			}
			if !p.encrypted {
				return
			}
			raw := testDial(t, l.Addr(), 0)
			if err := writeLink(raw, []byte("set 88\n")); err != nil {
				t.Fatal(err)
			}
			requireSilentEOF(t, raw)

			other := &App{runNetwork: linkPolicy{encrypted: true, key: [32]byte{99}}}
			t.Cleanup(other.closeLinkControl)
			if _, _, err := other.linkCommand(context.Background(), loopIP, "mute"); err == nil {
				t.Fatal("a pair with different keys changed link volume")
			}
			rx.mu.Lock()
			if rx.cfg.VolumePct != 49 || rx.linkMuted {
				rx.mu.Unlock()
				t.Fatal("an unauthenticated peer changed the link volume")
			}
			rx.mu.Unlock()

			c := testDial(t, l.Addr(), 0)
			if _, err := confirmLink(c, p.key, true, "talk", time.Second); err == nil {
				t.Fatal("control accepted an audio session proof")
			}
			pct, muted, err = tx.linkCommand(context.Background(), loopIP, "mute")
			if err != nil || pct != 49 || !muted {
				t.Fatalf("authenticated control failed after rejected attempts: %d %t %v", pct, muted, err)
			}
		})
	}
}

func TestStopCancelsOutboundControl(t *testing.T) {
	for _, tc := range []struct {
		name      string
		encrypted bool
		slider    bool
	}{
		{name: "confirmation", encrypted: true},
		{name: "poll reply"},
		{name: "slider reply", slider: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfig(t)
			remote := testListen(t, false)
			old := linkCtlPort
			linkCtlPort = remote.Addr().(*net.TCPAddr).Port
			t.Cleanup(func() { linkCtlPort = old })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a := &App{
				active: true, cancel: cancel, runContext: ctx, runPeer: loopIP,
				cfg:        Config{Role: "client", Direction: "clientToHost"},
				runNetwork: linkPolicy{encrypted: tc.encrypted, key: testLinkKey},
			}
			callerDone := make(chan struct{})
			if tc.slider {
				go func() { defer close(callerDone); a.SetVolume(42) }()
			} else {
				a.wg.Add(1)
				go func() { defer close(callerDone); a.pollLinkVolume(ctx, loopIP) }()
			}
			c := testAccept(t, remote)
			c.SetReadDeadline(time.Now().Add(time.Second))
			probeSize := len("get\n")
			if tc.encrypted {
				probeSize = helloSize
			} else if tc.slider {
				probeSize = len("set 42\n")
			}
			if _, err := io.ReadFull(c, make([]byte, probeSize)); err != nil {
				t.Fatalf("control never began the exchange: %v", err)
			}
			stopped := make(chan struct{})
			go func() { a.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(700 * time.Millisecond):
				c.Close()
				<-stopped
				t.Fatal("Stop waited for an outbound control deadline")
			}
			<-callerDone
			requireSilentEOF(t, c)
		})
	}
}
