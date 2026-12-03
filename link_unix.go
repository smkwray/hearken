//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func restrictConfigFile(f *os.File) error { return checkPrivateFile(f, false, securePrivate) }

func openPrivatePath(path string, dir bool, access privateAccess) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if dir {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open private path", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	if err := checkPrivateFile(f, dir, access); err != nil {
		f.Close()
		return nil, &os.PathError{Op: "verify private path", Path: path, Err: err}
	}
	return f, nil
}

func checkPrivateFile(f *os.File, dir bool, access privateAccess) error {
	var stat unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
		return err
	}
	if err := checkPrivateOwner(stat.Uid); err != nil {
		return err
	}
	wantType, wantMode := uint32(unix.S_IFREG), os.FileMode(0600)
	if dir {
		wantType, wantMode = unix.S_IFDIR, 0700
	}
	if uint32(stat.Mode)&unix.S_IFMT != wantType {
		return errors.New("unexpected file type")
	}
	if access == checkOwner {
		return nil
	}
	if access == securePrivate && os.FileMode(stat.Mode).Perm() != wantMode {
		if err := f.Chmod(wantMode); err != nil {
			return err
		}
		if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
			return err
		}
	}
	if os.FileMode(stat.Mode).Perm() & ^wantMode != 0 {
		return errors.New("permissions allow access by group or other users")
	}
	return checkExtendedACL(f.Fd(), access == securePrivate)
}

func checkPrivateOwner(uid uint32) error {
	if uid != uint32(os.Geteuid()) {
		return fmt.Errorf("owner UID %d is not the current user", uid)
	}
	return nil
}

func setLoopBuffers(fd uintptr) error {
	if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, loopBuffer); err != nil {
		return err
	}
	return unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, loopBuffer)
}

func effectiveReceiveBuffer(fd uintptr) (int, error) {
	return unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
}

func effectiveSendBuffer(fd uintptr) (int, error) {
	return unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF)
}

func lockControlFile(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}
