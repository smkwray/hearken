package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"
)

const (
	relayLatencyLimit = 3 * time.Millisecond
	relayCPULimit     = 3.0 // percentage points of one core
	relayPerfSamples  = 500
	relayCPUSamples   = 150
	relayPerfInterval = 20 * time.Millisecond
)

type perfPath struct {
	in, out  net.Conn
	capture  bool
	received <-chan perfArrival
}

type perfArrival struct {
	at    time.Time
	valid bool
	err   error
}

// Each path spans the writer and the actual reader, including the relay's
// local socket, public socket and the peer's framing where applicable.
func TestRelayLatency(t *testing.T) {
	if os.Getenv("HEARKEN_PERF") != "1" {
		t.Skip("measure on an otherwise idle machine with HEARKEN_PERF=1")
	}
	p := linkPolicy{encrypted: true, key: testLinkKey}
	t.Run("sending", func(t *testing.T) {
		public := testListen(t, false)
		_, addr := testRelay(t, roleClientCapDial, p, public.Addr(), 16)
		capture := testDial(t, addr, loopBuffer)
		peer, err := confirmLink(testAccept(t, public), p.key, true, "talk", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		measureRelay(t, perfPath{in: capture, out: peer, capture: true})
	})
	t.Run("receiving", func(t *testing.T) {
		local := testPlaybackListener(t)
		_, addr := testRelay(t, roleHostPlayServe, p, local.Addr(), 16)
		peer, err := confirmLink(testDial(t, addr, 16*1024), p.key, false, "talk", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		player := acceptPlayback(t, local)
		measureRelay(t, perfPath{in: peer, out: player})
	})
}

func measureRelay(t *testing.T, relay perfPath) {
	t.Helper()
	reference := testListen(t, false)
	direct := perfPath{in: testDial(t, reference.Addr(), 16*1024), out: testAccept(t, reference)}
	const chunk = 3840
	payload := bytes.Repeat([]byte{19, 27, 0xff, 0x93}, chunk/4)
	captureBlock := make([]byte, chunk+2)
	binary.BigEndian.PutUint16(captureBlock[:2], chunk)
	copy(captureBlock[2:], payload)
	// A live player's worker is already waiting on its socket when capture
	// writes. Timestamp at that reader, before waking the measurement driver.
	startReader := func(c net.Conn) <-chan perfArrival {
		received := make(chan perfArrival, 1)
		stop, done := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() {
			close(stop)
			c.Close()
			<-done
		})
		go func() {
			defer close(done)
			output := make([]byte, chunk)
			for {
				_, err := io.ReadFull(c, output)
				arrival := perfArrival{at: time.Now(), valid: bytes.Equal(output, payload), err: err}
				select {
				case received <- arrival:
				case <-stop:
					return
				}
				if err != nil {
					return
				}
			}
		}()
		return received
	}
	direct.received, relay.received = startReader(direct.out), startReader(relay.out)
	probe := func(path perfPath) time.Duration {
		t.Helper()
		wire := payload
		if path.capture {
			wire = captureBlock
		}
		start := time.Now()
		if err := writeLink(path.in, wire); err != nil {
			t.Fatal(err)
		}
		arrival := <-path.received
		if arrival.err != nil || !arrival.valid {
			t.Fatalf("read error %v or changed PCM", arrival.err)
		}
		if path.capture {
			if err := readCaptureACK(path.in); err != nil {
				t.Fatal(err)
			}
		}
		return arrival.at.Sub(start)
	}
	// Use separate exclusive windows at the same rate for measured CPU.
	cpu := func(path perfPath) float64 {
		t.Helper()
		probe(path)
		ticker := time.NewTicker(relayPerfInterval)
		defer ticker.Stop()
		before := time.Now()
		start := relayCPUTime(t)
		for range relayCPUSamples {
			<-ticker.C
			probe(path)
		}
		return 100 * float64(relayCPUTime(t)-start) / float64(time.Since(before))
	}

	// A receiving relay measures inactivity on its public socket. Keep its
	// idle interval below that timeout while sampling the direct baseline.
	for _, conn := range []net.Conn{direct.in, direct.out, relay.in, relay.out} {
		if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	probe(relay)
	directCPU, relayCPU := cpu(direct), cpu(relay)

	// Pair samples to a nearby direct observation and alternate their order
	// so daytime load and scheduler wakes affect the two paths comparably.
	ref, path, added := make([]time.Duration, 0, relayPerfSamples), make([]time.Duration, 0, relayPerfSamples), make([]time.Duration, 0, relayPerfSamples)
	ticker := time.NewTicker(relayPerfInterval)
	defer ticker.Stop()
	for i := range relayPerfSamples + 5 {
		<-ticker.C
		var base, via time.Duration
		if i%2 == 0 {
			base, via = probe(direct), probe(relay)
		} else {
			via, base = probe(relay), probe(direct)
		}
		if i >= 5 {
			ref, path, added = append(ref, base), append(path, via), append(added, via-base)
		}
	}
	p99 := func(samples []time.Duration) time.Duration {
		slices.Sort(samples)
		return samples[(len(samples)*99+99)/100-1]
	}
	overhead, cpuDelta := p99(added), relayCPU-directCPU
	t.Logf("%d latency samples and %d samples per CPU window at 1.536 Mbit/s: direct p99=%.3f ms, relay p99=%.3f ms, paired added p99=%.3f ms; CPU direct=%.3f%%, relay=%.3f%%, added=%.3f points",
		relayPerfSamples, relayCPUSamples, float64(p99(ref))/float64(time.Millisecond), float64(p99(path))/float64(time.Millisecond),
		float64(overhead)/float64(time.Millisecond), directCPU, relayCPU, cpuDelta)
	if overhead > relayLatencyLimit {
		t.Errorf("relay added p99 %v exceeds %v", overhead, relayLatencyLimit)
	}
	if cpuDelta > relayCPULimit {
		t.Errorf("relay added CPU %.3f points exceeds %.3f points", cpuDelta, relayCPULimit)
	}
}
