//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func restrictConfigFile(f *os.File) error { return f.Chmod(0600) }

func setLoopBuffers(fd uintptr) error {
	if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, loopBuffer); err != nil {
		return err
	}
	return unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, loopBuffer)
}

func effectiveSendBuffer(fd uintptr) (int, error) {
	return unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF)
}
