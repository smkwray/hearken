package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

const audioHelperMode = "--audio-helper"

func hideWindow(*exec.Cmd) {}

// The watchdog inherits a read end of a pipe and the daemon's already locked
// file. The daemon owns the only writer. On daemon exit the watchdog kills and
// reaps its own child before releasing the lock, so a successor can bind safely.
func guardAudioHelper(ctx context.Context, lock *os.File, helper *exec.Cmd) (*exec.Cmd, func(), error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	lifetime, owner, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	args := append([]string{audioHelperMode, helper.Path}, helper.Args[1:]...)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env, cmd.Dir = helper.Env, helper.Dir
	cmd.ExtraFiles = []*os.File{lifetime, lock}
	cmd.Cancel = owner.Close
	return cmd, func() {
		owner.Close()
		lifetime.Close()
	}, nil
}

func maybeRunAudioHelper() {
	if len(os.Args) < 3 || os.Args[1] != audioHelperMode {
		return
	}
	if err := runGuardedAudioHelper(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runGuardedAudioHelper(args []string) error {
	// ExtraFiles starts at fd 3. Neither file may reach the actual helper.
	lifetime := os.NewFile(3, "daemon lifetime")
	lock := os.NewFile(4, "daemon lock")
	defer lifetime.Close()
	defer lock.Close()
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		io.Copy(io.Discard, lifetime)
		cancel()
	}()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func acquireDaemonLock(lock *os.File) (bool, error) {
	// After a crash the watchdog may still be reaping its child. Wait briefly
	// for that lock to be released before treating this as a second launch.
	deadline := time.Now().Add(time.Second)
	for {
		ok, err := lockControlFile(lock)
		if ok || err != nil || time.Now().After(deadline) {
			return ok, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}
