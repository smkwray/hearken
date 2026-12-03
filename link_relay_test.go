package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sort"
	"testing"
	"time"
)

var testLinkKey = [32]byte{1, 2, 3, 4}

func testListen(t *testing.T, loop bool) *net.TCPListener {
	t.Helper()
	var l net.Listener
	var err error
	if loop {
		l, err = loopListen(context.Background(), 0)
	} else {
		l, err = (linkPolicy{bind: loopIP}).listen(context.Background(), 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l.(*net.TCPListener)
}

func testDial(t *testing.T, addr net.Addr, sendBuffer int) *net.TCPConn {
	t.Helper()
	opt := net.Dialer{Timeout: time.Second}
	if sendBuffer == loopBuffer {
		opt.Control = loopOptions
	}
	c, err := opt.Dial("tcp4", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	tcp := c.(*net.TCPConn)
	if sendBuffer != 0 {
		if err := tcp.SetWriteBuffer(sendBuffer); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { tcp.Close() })
	return tcp
}

func testAccept(t *testing.T, l *net.TCPListener) *net.TCPConn {
	t.Helper()
	l.SetDeadline(time.Now().Add(4 * time.Second))
	c, err := l.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func testRelay(t *testing.T, r role, p linkPolicy, target net.Addr, sendKB int) (*App, net.Addr) {
	t.Helper()
	l := testListen(t, !r.host())
	a := &App{}
	ctx, cancel := context.WithCancel(context.Background())
	a.wg.Add(1)
	go a.runRelay(ctx, audioRelay{role: r, policy: p, listener: l, target: target.String(), sendKB: sendKB, readLimit: 5 * time.Second})
	t.Cleanup(func() { cancel(); a.wg.Wait() })
	return a, l.Addr()
}

func relayPair(t *testing.T, hostRole role, hostPolicy, clientPolicy linkPolicy) (capture, player *net.TCPConn) {
	t.Helper()
	hostChild := testListen(t, true)
	_, host := testRelay(t, hostRole, hostPolicy, hostChild.Addr(), 16)
	clientRole := roleClientCapDial
	if hostRole == roleHostCapServe {
		clientRole = roleClientPlayDial
	}
	_, client := testRelay(t, clientRole, clientPolicy, host, 16)
	clientChild := testDial(t, client, loopBuffer)
	hostEnd := testAccept(t, hostChild)
	if hostRole == roleHostCapServe {
		return hostEnd, clientChild
	}
	return clientChild, hostEnd
}

func sendCaptureBlock(c net.Conn, data []byte) error {
	var block [frameMax + 2]byte
	binary.BigEndian.PutUint16(block[:2], uint16(len(data)))
	copy(block[2:], data)
	return writeLink(c, block[:len(data)+2])
}

func readCaptureACK(c net.Conn) error {
	var ack [1]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil {
		return err
	}
	if ack[0] != 1 {
		return fmt.Errorf("unexpected loopback acknowledgement %d", ack[0])
	}
	return nil
}

func fakeCapture(c net.Conn, data []byte) error {
	for len(data) != 0 {
		n := min(len(data), frameMax)
		if err := sendCaptureBlock(c, data[:n]); err != nil {
			return err
		}
		if err := readCaptureACK(c); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func TestRelayRoundTrip(t *testing.T) {
	for _, name := range []string{"plain", "encrypted"} {
		for _, r := range []role{roleHostCapServe, roleHostPlayServe} {
			t.Run(name+"/"+r.channel(), func(t *testing.T) {
				p := linkPolicy{encrypted: name == "encrypted", key: testLinkKey}
				capture, player := relayPair(t, r, p, p)
				wanted := bytes.Repeat([]byte{0, 1, 0xff, 3, 17, 5, 'H', 'K', 'N', '1'}, 1873)
				got := make([]byte, len(wanted))
				capture.SetWriteDeadline(time.Now().Add(2 * time.Second))
				player.SetReadDeadline(time.Now().Add(2 * time.Second))
				sent := make(chan error, 1)
				go func() { sent <- fakeCapture(capture, wanted) }()
				_, readErr := io.ReadFull(player, got)
				if err := <-sent; err != nil {
					t.Fatal(err)
				}
				if readErr != nil || !bytes.Equal(wanted, got) {
					t.Fatalf("PCM changed: %v", readErr)
				}
				// Player closure must propagate upstream even when the source is idle.
				player.Close()
				capture.SetReadDeadline(time.Now().Add(time.Second))
				if n, err := capture.Read(make([]byte, 1)); n != 0 || err != io.EOF {
					t.Fatalf("capture stayed attached after player closed: %d %v", n, err)
				}
			})
		}
	}
}

func TestRelayPlainWireCompatibility(t *testing.T) {
	payload := bytes.Repeat([]byte{14, 0, 12, 4}, 1280)
	for _, r := range []role{roleHostCapServe, roleHostPlayServe} {
		t.Run(r.channel(), func(t *testing.T) {
			child := testListen(t, true)
			_, addr := testRelay(t, r, linkPolicy{}, child.Addr(), 16)
			raw := testDial(t, addr, 0)
			c := testAccept(t, child)
			for _, s := range []net.Conn{raw, c} {
				s.SetDeadline(time.Now().Add(time.Second))
			}
			sent := make(chan error, 1)
			player := raw
			if r.plays() {
				player = c
				go func() { sent <- writeLink(raw, payload); raw.Close() }()
			} else {
				go func() { sent <- fakeCapture(c, payload); c.Close() }()
			}
			b, err := io.ReadAll(player)
			if sendErr := <-sent; sendErr != nil || err != nil || !bytes.Equal(b, payload) {
				t.Fatalf("plain wire bytes changed: sent=%v, read=%v, bytes=%d", sendErr, err, len(b))
			}
		})
	}
}

type recordWrites struct {
	net.Conn
	recorded bytes.Buffer
	forward  bool
}

func (c *recordWrites) Write(b []byte) (int, error) {
	c.recorded.Write(b)
	if c.forward {
		return c.Conn.Write(b)
	}
	return len(b), nil
}

func captureFrame(t *testing.T, c *sealedConn, data string) []byte {
	t.Helper()
	raw := c.Conn
	rec := &recordWrites{Conn: raw}
	c.Conn = rec
	err := c.writeFrame([]byte(data))
	c.Conn = raw
	if err != nil {
		t.Fatal(err)
	}
	return rec.recorded.Bytes()
}

func requireSilentEOF(t *testing.T, c net.Conn) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(4 * time.Second))
	b, err := io.ReadAll(c)
	if len(b) != 0 || isTimeout(err) {
		t.Fatalf("wanted silent close, got %d bytes, error %v", len(b), err)
	}
}

func noAcceptedChild(t *testing.T, l *net.TCPListener) {
	t.Helper()
	l.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if c, err := l.Accept(); !isTimeout(err) {
		if c != nil {
			c.Close()
		}
		t.Fatalf("failed handshake must leave the player untouched: %v", err)
	}
}

func TestRelayRejectsUnauthenticatedFrames(t *testing.T) {
	for _, scenario := range []string{"wrong-key", "tampered", "truncated", "replayed", "reordered", "length"} {
		t.Run(scenario, func(t *testing.T) {
			l := testListen(t, true)
			p := linkPolicy{encrypted: true, key: testLinkKey}
			a, addr := testRelay(t, roleHostPlayServe, p, l.Addr(), 16)
			raw := testDial(t, addr, 0)
			if scenario == "wrong-key" {
				if _, err := confirmLink(raw, [32]byte{19}, false, "talk", time.Second); err == nil {
					t.Fatal("wrong key confirmed")
				}
				raw.Close()
				noAcceptedChild(t, l)
			} else {
				rec := &recordWrites{Conn: raw, forward: true}
				c, err := confirmLink(rec, p.key, false, "talk", time.Second)
				if err != nil {
					t.Fatal(err)
				}
				player := testAccept(t, l)
				var frame []byte
				if scenario == "replayed" {
					// Replay a real authenticated record from sequence zero before
					// any PCM. Confirmation has already consumed that sequence.
					frame = rec.recorded.Bytes()[helloSize:]
				} else {
					frame = captureFrame(t, c, "before this frame is verified, the child must see zero bytes")
				}
				switch scenario {
				case "tampered":
					frame[len(frame)-1] ^= 0x80
				case "truncated":
					frame = frame[:len(frame)-1]
				case "reordered":
					frame = captureFrame(t, c, "second frame at the first payload sequence")
				case "length":
					frame[0], frame[1] = 0xff, 0xff
				}
				if err := writeLink(raw, frame); err != nil {
					t.Fatal(err)
				}
				if err := raw.CloseWrite(); err != nil {
					t.Fatal(err)
				}
				requireSilentEOF(t, player)
			}
			waitFor(t, "authentication failure did not reach status", func() bool {
				a.mu.Lock()
				defer a.mu.Unlock()
				return a.networkIssues[roleHostPlayServe.label()] == linkMismatch
			})
		})
	}
}

func TestRelayMixedModesStaySilent(t *testing.T) {
	sealed := linkPolicy{encrypted: true, key: testLinkKey}
	plain := linkPolicy{}
	for _, scenario := range []string{"plain-to-encrypted", "encrypted-to-plain", "legacy-sender", "legacy-player"} {
		for _, r := range []role{roleHostCapServe, roleHostPlayServe} {
			t.Run(scenario+"/"+r.channel(), func(t *testing.T) {
				capRole, playRole := roleHostCapServe, roleClientPlayDial
				if r == roleHostPlayServe {
					capRole, playRole = roleClientCapDial, r
				}
				fake := testListen(t, true)
				audio := []byte("existing raw PCM bytes from source")
				switch scenario {
				case "plain-to-encrypted", "legacy-sender":
					target := fake.Addr()
					if playRole.host() {
						_, on := testRelay(t, playRole, sealed, target, 16)
						if scenario == "plain-to-encrypted" {
							_, capt := testRelay(t, capRole, plain, on, 16)
							sendCaptureBlock(testDial(t, capt, loopBuffer), audio)
						} else {
							testDial(t, on, 0).Write(audio)
						}
						noAcceptedChild(t, fake)
						return
					}
					if scenario == "plain-to-encrypted" {
						_, target = testRelay(t, capRole, plain, target, 16)
					}
					_, on := testRelay(t, playRole, sealed, target, 16)
					player := testDial(t, on, loopBuffer)
					capture := testAccept(t, fake)
					// A new plain sender may already have closed on the
					// unexpected reverse bytes. An old sender ignores them.
					if scenario == "plain-to-encrypted" {
						sendCaptureBlock(capture, audio)
					} else {
						capture.Write(audio)
					}
					requireSilentEOF(t, player)
				case "encrypted-to-plain", "legacy-player":
					if capRole.host() {
						_, capt := testRelay(t, capRole, sealed, fake.Addr(), 16)
						if scenario == "legacy-player" {
							requireSilentEOF(t, testDial(t, capt, 0))
						} else {
							_, on := testRelay(t, playRole, plain, capt, 16)
							requireSilentEOF(t, testDial(t, on, loopBuffer))
						}
						noAcceptedChild(t, fake)
						return
					}
					target := fake.Addr()
					if scenario == "encrypted-to-plain" {
						_, target = testRelay(t, playRole, plain, target, 16)
					}
					_, capt := testRelay(t, capRole, sealed, target, 16)
					source := testDial(t, capt, loopBuffer)
					if err := sendCaptureBlock(source, audio); err != nil {
						t.Fatal(err)
					}
					requireSilentEOF(t, testAccept(t, fake))
				}
			})
		}
	}
}

func TestRelayLatency(t *testing.T) {
	for _, name := range []string{"direct", "plain", "encrypted"} {
		t.Run(name, func(t *testing.T) {
			control := testListen(t, false)
			directIn, directOut := testDial(t, control.Addr(), 16*1024), testAccept(t, control)
			if name == "direct" {
				base := testListen(t, false)
				in, out := testDial(t, base.Addr(), 16*1024), testAccept(t, base)
				measureRelayLatency(t, in, out, directIn, directOut, false)
				return
			}
			p := linkPolicy{encrypted: name == "encrypted", key: testLinkKey}
			peer := testListen(t, false)
			a, relay := testRelay(t, roleClientCapDial, p, peer.Addr(), 16)
			capture := testDial(t, relay, loopBuffer)
			raw := testAccept(t, peer)
			var player net.Conn = raw
			if p.encrypted {
				var err error
				player, err = confirmLink(raw, p.key, true, "talk", time.Second)
				if err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, "sender relay never became ready", func() bool {
				a.mu.Lock()
				defer a.mu.Unlock()
				return a.streaming[roleClientCapDial]
			})
			measureRelayLatency(t, capture, player, directIn, directOut, true)
		})
	}
}

func measureRelayLatency(t *testing.T, capture, player, directIn, directOut net.Conn, relay bool) {
	const chunk = 3840 // 20 ms of stereo s16le at 48 kHz
	payload := bytes.Repeat([]byte{19, 27, 0xff, 0x93}, chunk/4)
	out := make([]byte, len(payload))
	const samples = 150
	path, control, added := make([]time.Duration, 0, samples), make([]time.Duration, 0, samples), make([]time.Duration, 0, samples)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.Now().Add(10 * time.Second)
	for _, c := range []net.Conn{capture, player, directIn, directOut} {
		c.SetDeadline(deadline)
	}
	probe := func(in, outConn net.Conn, relay bool) time.Duration {
		before := time.Now()
		send := writeLink
		if relay {
			send = sendCaptureBlock
		}
		if err := send(in, payload); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(outConn, out); err != nil || !bytes.Equal(out, payload) {
			t.Fatalf("read error %v or changed PCM", err)
		}
		elapsed := time.Since(before)
		if relay {
			if err := readCaptureACK(in); err != nil {
				t.Fatal(err)
			}
		}
		return elapsed
	}
	for i := 0; i < samples+5; i++ {
		<-ticker.C
		var direct, via time.Duration
		if i%2 == 0 {
			direct, via = probe(directIn, directOut, false), probe(capture, player, relay)
		} else {
			via, direct = probe(capture, player, relay), probe(directIn, directOut, false)
		}
		if i >= 5 {
			path = append(path, via)
			control = append(control, direct)
			added = append(added, via-direct)
		}
	}
	p99 := func(v []time.Duration) time.Duration {
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		return v[(len(v)*99+99)/100-1]
	}
	baseline, total, overhead := p99(control), p99(path), p99(added)
	t.Logf("%d samples, 1.536 Mbit/s: direct p99=%v relay p99=%v paired added p99=%v", samples, baseline, total, overhead)
	if relay && overhead >= time.Millisecond {
		t.Fatalf("relay added p99 %v exceeds 1 ms", overhead)
	}
}

func TestRelayBackpressure(t *testing.T) {
	for _, kb := range []int{4, 16, 64} {
		for _, sealed := range []bool{false, true} {
			t.Run(fmt.Sprintf("send-%dKiB/sealed-%t", kb, sealed), func(t *testing.T) {
				public := testListen(t, false)
				loop := testListen(t, true)
				p := linkPolicy{encrypted: sealed, key: testLinkKey}
				r := audioRelay{role: roleClientCapDial, policy: p, target: public.Addr().String(), sendKB: kb}
				capture := testDial(t, loop.Addr(), loopBuffer)
				accepted := testAccept(t, loop)
				done, ready := make(chan relayStats, 1), make(chan struct{})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() {
					s, _ := r.connect(ctx, accepted, func(up bool) {
						if up {
							close(ready)
						}
					})
					done <- s
				}()
				// Do not read any payload. The initial exchange in encrypted
				// mode lets the sender open the session before the stall.
				target := testAccept(t, public)
				if err := target.SetReadBuffer(8 * 1024); err != nil {
					t.Fatal(err)
				}
				if sealed {
					if _, err := confirmLink(target, p.key, true, "talk", time.Second); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case <-ready:
				case <-time.After(time.Second):
					t.Fatal("the sending relay was not ready")
				}
				deadline := time.Now().Add(400 * time.Millisecond)
				capture.SetDeadline(deadline)
				var acked, inFlight int
				var err error
				chunk := make([]byte, 3840)
				for acked < 2*1024*1024 {
					if err = sendCaptureBlock(capture, chunk); err != nil {
						break
					}
					inFlight = len(chunk)
					if err = readCaptureACK(capture); err != nil {
						break
					}
					acked += inFlight
					inFlight = 0
				}
				if !isTimeout(err) || inFlight == 0 {
					t.Fatalf("expected a blocked capture worker waiting for acknowledgement, wrote %d: %v", acked, err)
				}
				cancel()
				s := <-done
				extra := int64(acked) - s.bytes
				t.Logf("capture acknowledged=%d bytes (%.2f ms), forwarded=%d, extra queued=%d, in-flight=%d bytes, public sndbuf=%d, write stall=%v",
					acked, float64(acked)/192, s.bytes, extra, inFlight, s.sendBuffer, s.maxWrite)
				if s.sendBuffer < kb*1024 || s.sendBuffer > kb*2048 {
					t.Fatalf("public socket send buffer=%d, wanted %d KiB subject to kernel accounting", s.sendBuffer, kb)
				}
				if extra != 0 {
					t.Fatalf("acknowledged %d bytes beyond public writes", extra)
				}
				if s.maxWrite < 100*time.Millisecond {
					t.Fatal("capture stalled without measured backpressure at the public socket")
				}
			})
		}
	}
}
