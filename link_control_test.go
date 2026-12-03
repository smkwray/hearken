package main

import (
	"context"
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
			go rx.serveLinkControl(ctx, l, p)
			t.Cleanup(func() { cancel(); rx.wg.Wait(); rx.flushConfigSave() })
			tx := &App{runNetwork: p}
			t.Cleanup(tx.closeLinkControl)
			pct, muted, err := tx.linkCommand(loopIP, "step 7")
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
			if _, _, err := other.linkCommand(loopIP, "mute"); err == nil {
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
			pct, muted, err = tx.linkCommand(loopIP, "mute")
			if err != nil || pct != 49 || !muted {
				t.Fatalf("authenticated control failed after rejected attempts: %d %t %v", pct, muted, err)
			}
		})
	}
}
