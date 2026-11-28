//go:build windows

package main

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// A low-level keyboard hook sees the volume keys before the shell turns them into
// a master-volume change, and can swallow them. It lives on its own locked OS
// thread with a message loop, and is installed only while it should act.

var (
	user32                 = syscall.NewLazyDLL("user32.dll")
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procSetWindowsHookEx   = user32.NewProc("SetWindowsHookExW")
	procCallNextHookEx     = user32.NewProc("CallNextHookEx")
	procUnhookWindowsHook  = user32.NewProc("UnhookWindowsHookEx")
	procGetMessage         = user32.NewProc("GetMessageW")
	procPeekMessage        = user32.NewProc("PeekMessageW")
	procPostThreadMessage  = user32.NewProc("PostThreadMessageW")
	procGetCurrentThreadID = kernel32.NewProc("GetCurrentThreadId")
	procGetModuleHandle    = kernel32.NewProc("GetModuleHandleW")
)

const (
	whKeyboardLL = 13
	wmKeyDown    = 0x0100
	wmKeyUp      = 0x0101
	wmSysKeyDown = 0x0104
	wmSysKeyUp   = 0x0105
	wmQuit       = 0x0012
	vkVolumeMute = 0xAD
	vkVolumeDown = 0xAE
	vkVolumeUp   = 0xAF
)

type kbdllHookStruct struct {
	VkCode, ScanCode, Flags, Time uint32
	ExtraInfo                     uintptr
}

type winMsg struct {
	Hwnd           uintptr
	Message        uint32
	WParam, LParam uintptr
	Time           uint32
	Pt             [2]int32
	Private        uint32
}

var (
	keyFilter atomic.Pointer[func(volKey, bool) bool]
	hookMu    sync.Mutex
	hookTID   uintptr
	hookDone  chan struct{}
)

var hookProc = syscall.NewCallback(func(code int, wParam, lParam uintptr) uintptr {
	if code == 0 {
		kb := *(**kbdllHookStruct)(unsafe.Pointer(&lParam)) // lParam points at the hook struct
		k, ok := volKey(0), true
		switch kb.VkCode {
		case vkVolumeUp:
			k = keyVolUp
		case vkVolumeDown:
			k = keyVolDown
		case vkVolumeMute:
			k = keyVolMute
		default:
			ok = false
		}
		if f := keyFilter.Load(); ok && f != nil {
			down := wParam == wmKeyDown || wParam == wmSysKeyDown
			if (down || wParam == wmKeyUp || wParam == wmSysKeyUp) && (*f)(k, down) {
				return 1
			}
		}
	}
	r, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
	return r
})

func setVolumeKeyHook(on bool, filter func(volKey, bool) bool) error {
	hookMu.Lock()
	defer hookMu.Unlock()
	if !on {
		keyFilter.Store(nil)
		if hookDone != nil {
			procPostThreadMessage.Call(hookTID, wmQuit, 0, 0)
			<-hookDone
			hookDone = nil
			logf("event=volume_keys state=off")
		}
		return nil
	}
	keyFilter.Store(&filter)
	if hookDone != nil {
		return nil
	}
	started := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer close(done)
		var m winMsg
		procPeekMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 0) // create the queue before WM_QUIT can be posted
		mod, _, _ := procGetModuleHandle.Call(0)
		hook, _, err := procSetWindowsHookEx.Call(whKeyboardLL, hookProc, mod, 0)
		if hook == 0 {
			started <- fmt.Errorf("SetWindowsHookEx: %v", err)
			return
		}
		tid, _, _ := procGetCurrentThreadID.Call()
		hookTID = tid
		started <- nil
		for {
			if r, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0); int32(r) <= 0 {
				break
			}
		}
		procUnhookWindowsHook.Call(hook)
	}()
	if err := <-started; err != nil {
		<-done
		keyFilter.Store(nil)
		return err
	}
	hookDone = done
	logf("event=volume_keys state=on")
	return nil
}
