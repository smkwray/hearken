package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAbruptDaemonExitReapsAudioHelpers(t *testing.T) {
	isolateConfig(t)
	dir := t.TempDir()
	t.Cleanup(func() { os.WriteFile(filepath.Join(dir, "stop"), nil, 0600) })

	start := func(bind [2]string) (*exec.Cmd, [2]string, [2]int) {
		t.Helper()
		for i := range bind {
			path := filepath.Join(dir, fmt.Sprint(i))
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		daemon := exec.Command(os.Args[0], "-test.run=^TestDaemonCrashFixture$")
		daemon.Env = append(os.Environ(), "HEARKEN_CRASH_DIR="+dir,
			"HEARKEN_CRASH_FIRST="+bind[0], "HEARKEN_CRASH_SECOND="+bind[1])
		daemon.Stdout, daemon.Stderr = os.Stderr, os.Stderr
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if daemon.ProcessState == nil {
				daemon.Process.Kill()
				daemon.Wait()
			}
		})
		var bound [2]string
		var pids [2]int
		for i := range bind {
			path := filepath.Join(dir, fmt.Sprint(i))
			waitFor(t, "audio helper did not bind "+bind[i], func() bool {
				b, _ := os.ReadFile(path)
				var err error
				addr, childPID, _ := strings.Cut(string(b), "\n")
				if !strings.HasSuffix(childPID, "\n") {
					return false
				}
				pids[i], err = strconv.Atoi(strings.TrimSuffix(childPID, "\n"))
				if err == nil {
					bound[i] = addr
				}
				return err == nil
			})
		}
		return daemon, bound, pids
	}

	first, addresses, oldPIDs := start([2]string{"127.0.0.1:0", "127.0.0.1:0"})
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err == nil {
		t.Fatal("fixture daemon exited normally")
	}
	// Launch immediately. The production lock acquisition must allow the new
	// run to start only after both old helpers have released their listeners.
	second, rebound, newPIDs := start(addresses)
	for _, pid := range oldPIDs {
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Fatalf("previous audio helper %d still exists: %v", pid, err)
		}
	}
	if rebound != addresses {
		t.Fatalf("the successor bound %v, want %v", rebound, addresses)
	}
	if err := second.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	second.Wait()
	t.Setenv("HOME", dir)
	lock, err := openDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if ok, err := acquireDaemonLock(lock); !ok || err != nil {
		t.Fatalf("watchdogs did not release the daemon lock: %v", err)
	}
	for _, pid := range newPIDs {
		if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
			t.Fatalf("successor audio helper %d still exists: %v", pid, err)
		}
	}
	for _, addr := range addresses {
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatalf("audio helper still holds %s: %v", addr, err)
		}
		ln.Close()
	}
}

func TestDaemonCrashFixture(t *testing.T) {
	dir := os.Getenv("HEARKEN_CRASH_DIR")
	if dir == "" {
		return
	}
	lock, err := openDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if ok, err := acquireDaemonLock(lock); !ok || err != nil {
		t.Fatalf("fixture daemon could not acquire its lock: %v", err)
	}
	a := &App{daemonLock: lock}
	ctx := context.Background()
	errs := make(chan error, 2)
	for i, bind := range []string{os.Getenv("HEARKEN_CRASH_FIRST"), os.Getenv("HEARKEN_CRASH_SECOND")} {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAudioCrashFixture$")
		cmd.Env = append(os.Environ(), "HEARKEN_CRASH_BIND="+bind, "HEARKEN_CRASH_READY="+filepath.Join(dir, fmt.Sprint(i)))
		go func() {
			errs <- a.runAudioChild(ctx, cmd, filepath.Join(dir, "children.log"), roleHostPlayServe, 1, "", false)
		}()
	}
	t.Fatalf("fixture helper exited while the daemon was live: %v", <-errs)
}

func TestAudioCrashFixture(t *testing.T) {
	bind := os.Getenv("HEARKEN_CRASH_BIND")
	if bind == "" {
		return
	}
	ln, err := net.Listen("tcp4", bind)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ready := fmt.Sprintf("%s\n%d\n", ln.Addr(), os.Getpid())
	if err := os.WriteFile(os.Getenv("HEARKEN_CRASH_READY"), []byte(ready), 0600); err != nil {
		t.Fatal(err)
	}
	// Permit the test to clean up after deliberately disabling the watchdog.
	go func() {
		stop := filepath.Join(os.Getenv("HEARKEN_CRASH_DIR"), "stop")
		for {
			_, err := os.Stat(stop)
			if err == nil || !os.IsNotExist(err) {
				ln.Close()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(15 * time.Second))
	if conn, err := ln.Accept(); err == nil {
		conn.Close()
	}
}
