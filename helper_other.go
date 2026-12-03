//go:build !darwin

package main

import (
	"context"
	"os"
	"os/exec"
)

func maybeRunAudioHelper() {}

func guardAudioHelper(_ context.Context, _ *os.File, helper *exec.Cmd) (*exec.Cmd, func(), error) {
	return helper, func() {}, nil
}

func acquireDaemonLock(lock *os.File) (bool, error) { return lockControlFile(lock) }
