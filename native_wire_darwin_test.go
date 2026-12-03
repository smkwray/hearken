package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func nativeWireListen(t *testing.T, ctx context.Context, cmd *exec.Cmd, network, target string) net.Conn {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	for ctx.Err() == nil {
		c, err := dialer.DialContext(ctx, network, target)
		if err == nil {
			t.Cleanup(func() { c.Close() })
			c.SetDeadline(time.Now().Add(2 * time.Second))
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("helper did not listen")
	return nil
}

func TestNativeMacRawWire(t *testing.T) {
	if os.Getenv("HEARKEN_NATIVE_WIRE") != "1" {
		t.Skip("run against the rebuilt Swift helpers with HEARKEN_NATIVE_WIRE=1")
	}
	pcm := bytes.Repeat([]byte{0x2a, 0xf1, 0x77, 0x04}, 1101)
	for _, name := range []string{"capture", "play", "play-loopback-buffer"} {
		t.Run(name, func(t *testing.T) {
			l := testListen(t, false)
			port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
			l.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var out, diagnostics bytes.Buffer
			network, target := "tcp4", net.JoinHostPort(loopIP, port)
			args := []string{loopIP, port, "2000", "1"}
			helper := "mac/hear-play"
			if name == "capture" {
				helper = "mac/hear-capture"
				args = []string{port, blackholeUID, loopIP}
			} else if name == "play-loopback-buffer" {
				dir, err := os.MkdirTemp("", "hearken-wire-")
				if err != nil {
					t.Fatal(err)
				}
				defer removePlaybackSocket(dir)
				network, target = "unix", filepath.Join(dir, "play")
				args = []string{"--unix", target, "2000", "1", "--recv-buffer", strconv.Itoa(loopBuffer)}
			}
			cmd := exec.CommandContext(ctx, helper, append(args, "--wire-test")...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(pcm), &out, &diagnostics
			c := nativeWireListen(t, ctx, cmd, network, target)
			if name == "capture" {
				got, err := io.ReadAll(c)
				if err != nil || !bytes.Equal(got, pcm) {
					t.Fatalf("capture wire was not raw PCM: read %d bytes, wanted %d, %v", len(got), len(pcm), err)
				}
			} else {
				if err := writeLink(c, pcm); err != nil {
					t.Fatal(err)
				}
				if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				reverse, err := io.ReadAll(c)
				if err != nil || len(reverse) != 0 {
					t.Fatalf("raw playback sent %d reverse bytes: %v", len(reverse), err)
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("helper exited: %v (%s)", err, &diagnostics)
			}
			if name != "capture" && !bytes.Equal(out.Bytes(), pcm) {
				t.Fatalf("playback read %d bytes, expected %d bytes of raw PCM", out.Len(), len(pcm))
			}
			if name == "play-loopback-buffer" {
				want := "loopback receive buffer=" + strconv.Itoa(loopBuffer)
				if !strings.Contains(diagnostics.String(), want+"\n") {
					t.Fatalf("native receive buffer readback: %s", &diagnostics)
				}
				t.Log(want)
			}
			t.Logf("%d raw PCM bytes, no header or reverse traffic", len(pcm))
		})
	}
}
