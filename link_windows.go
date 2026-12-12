package main

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func restrictConfigFile(f *os.File) error {
	private, err := openPrivatePath(f.Name(), false, securePrivate)
	if err != nil {
		return err
	}
	return private.Close()
}

func openPrivatePath(path string, dir bool, access privateAccess) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	rights := uint32(windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES)
	if access == verifyPrivate && !dir {
		rights |= windows.FILE_GENERIC_READ
	}
	if access == securePrivate {
		rights |= windows.WRITE_DAC
	}
	h, err := windows.CreateFile(name, rights, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open private path", Path: path, Err: err}
	}
	if err := checkPrivateHandle(h, dir, access); err != nil {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "verify private path", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func checkPrivateHandle(h windows.Handle, dir bool, access privateAccess) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir {
		return errors.New("unexpected file type or reparse point")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	const securityInfo = windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, securityInfo)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(user.User.Sid) {
		return errors.New("owner SID is not the current user")
	}
	if access == checkOwner {
		return nil
	}
	err = verifyUserDACL(sd, user.User.Sid, dir)
	if err == nil || access != securePrivate {
		return err
	}
	private, err := userDACL(user.User.Sid, dir)
	if err != nil {
		return err
	}
	dacl, _, err := private.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return err
	}
	sd, err = windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, securityInfo)
	if err != nil {
		return err
	}
	return verifyUserDACL(sd, user.User.Sid, dir)
}

func userDACL(sid *windows.SID, dir bool) (*windows.SECURITY_DESCRIPTOR, error) {
	flags := ""
	if dir {
		flags = "OICI"
	}
	return windows.SecurityDescriptorFromString("D:P(A;" + flags + ";FA;;;" + sid.String() + ")")
}

func verifyUserDACL(sd *windows.SECURITY_DESCRIPTOR, sid *windows.SID, dir bool) error {
	badACL := errors.New("expected a protected DACL granting access only to the current user")
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if control&windows.SE_DACL_PROTECTED == 0 || dacl == nil || dacl.AceCount != 1 {
		return badACL
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return err
	}
	flags := uint8(0)
	if dir {
		flags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != flags ||
		ace.Mask != fileAllAccess || !(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(sid) {
		return badACL
	}
	return nil
}

func setLoopBuffers(fd uintptr) error {
	h := windows.Handle(fd)
	if err := windows.SetsockoptInt(h, windows.SOL_SOCKET, windows.SO_RCVBUF, loopBuffer); err != nil {
		return err
	}
	// Winsock can complete another full PCM write into its send buffer
	// while the local player is stalled. Leave buffering to the receiver.
	return windows.SetsockoptInt(h, windows.SOL_SOCKET, windows.SO_SNDBUF, 0)
}

func effectiveReceiveBuffer(fd uintptr) (int, error) {
	return windows.GetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_RCVBUF)
}

func effectiveSendBuffer(fd uintptr) (int, error) {
	return windows.GetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_SNDBUF)
}

func lockControlFile(f *os.File) (bool, error) {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}
