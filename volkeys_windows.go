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
	hookFilter atomic.Pointer[func(volKey, bool) bool]
	hookMu     sync.Mutex
	hookTID    uintptr
	hookDone   chan struct{}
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
		if f := hookFilter.Load(); ok && f != nil {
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
		hookFilter.Store(nil)
		if hookDone != nil {
			// With the filter cleared the hook already passes every key on.
			if r, _, err := procPostThreadMessage.Call(hookTID, wmQuit, 0, 0); r == 0 {
				// Keep ownership of the thread so a later call retries the stop
				// instead of starting a second hook; with the filter cleared it
				// already passes every key on.
				return fmt.Errorf("stopping the keyboard hook: %v", err)
			}
			<-hookDone
			hookDone = nil
			logf("event=volume_keys state=off")
		}
		return nil
	}
	hookFilter.Store(&filter)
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
		hookFilter.Store(nil)
		return err
	}
	hookDone = done
	logf("event=volume_keys state=on")
	return nil
}

// ---- local output mute hold (Core Audio endpoint volume) ----------------

var (
	ole32                = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")

	clsidMMDeviceEnumerator = syscall.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C,
		Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator = syscall.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35,
		Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioEndpointVolume = syscall.GUID{Data1: 0x5CDF2C82, Data2: 0x841E, Data3: 0x4546,
		Data4: [8]byte{0x97, 0x22, 0x0C, 0xF7, 0x40, 0x78, 0x22, 0x9A}}
)

const (
	clsctxAll = 0x17
	eRender   = 0
	eConsole  = 0
)

// Vtable slots (IUnknown takes 0–2).
const (
	vtRelease         = 2
	vtEnumGetDefault  = 4 // IMMDeviceEnumerator::GetDefaultAudioEndpoint
	vtEnumGetDevice   = 5 // IMMDeviceEnumerator::GetDevice
	vtDeviceActivate  = 3 // IMMDevice::Activate
	vtDeviceGetID     = 5 // IMMDevice::GetId
	vtEndpointSetMute = 14
	vtEndpointGetMute = 15
)

// comCall invokes vtable slot idx of a COM object. Callers pass out-parameters
// as uintptr(unsafe.Pointer(p)); uintptrescapes keeps those objects on the heap
// and alive for the whole call, which a plain uintptr does not.
//
//go:uintptrescapes
func comCall(obj unsafe.Pointer, idx int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, idx*int(unsafe.Sizeof(uintptr(0)))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return r
}

func hresult(op string, hr uintptr) error {
	if int32(hr) < 0 {
		return fmt.Errorf("%s: HRESULT 0x%08X", op, uint32(hr))
	}
	return nil
}

type winOutput struct{ enum unsafe.Pointer }

// openLocalOutput opens Core Audio on the calling (locked) thread.
func openLocalOutput() (localOutput, func(), error) {
	if hr, _, _ := procCoInitializeEx.Call(0, 0); int32(hr) < 0 { // COINIT_MULTITHREADED
		return nil, nil, hresult("CoInitializeEx", hr)
	}
	enum := new(unsafe.Pointer)
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(enum)))
	if err := hresult("CoCreateInstance", hr); err != nil {
		procCoUninitialize.Call()
		return nil, nil, err
	}
	o := &winOutput{enum: *enum}
	return o, func() { comCall(o.enum, vtRelease); procCoUninitialize.Call() }, nil
}

// endpoint returns the endpoint-volume interface of a device (nil id = default).
func (o *winOutput) endpoint(id string) (vol unsafe.Pointer, devID string, err error) {
	dev := new(unsafe.Pointer)
	var hr uintptr
	if id == "" {
		hr = comCall(o.enum, vtEnumGetDefault, eRender, eConsole, uintptr(unsafe.Pointer(dev)))
	} else {
		w, _ := syscall.UTF16PtrFromString(id)
		hr = comCall(o.enum, vtEnumGetDevice, uintptr(unsafe.Pointer(w)), uintptr(unsafe.Pointer(dev)))
		runtime.KeepAlive(w)
	}
	if err := hresult("get device", hr); err != nil {
		return nil, "", err
	}
	defer comCall(*dev, vtRelease)
	devID = id
	if id == "" {
		pw := new(*uint16)
		if err := hresult("GetId", comCall(*dev, vtDeviceGetID, uintptr(unsafe.Pointer(pw)))); err != nil {
			return nil, "", err
		}
		devID = utf16PtrToString(*pw)
		procCoTaskMemFree.Call(uintptr(unsafe.Pointer(*pw)))
	}
	ep := new(unsafe.Pointer)
	hr = comCall(*dev, vtDeviceActivate, uintptr(unsafe.Pointer(&iidIAudioEndpointVolume)), clsctxAll, 0,
		uintptr(unsafe.Pointer(ep)))
	if err := hresult("Activate", hr); err != nil {
		return nil, "", err
	}
	return *ep, devID, nil
}

func (o *winOutput) defaultDevice() (string, bool, error) {
	vol, id, err := o.endpoint("")
	if err != nil {
		return "", false, err
	}
	defer comCall(vol, vtRelease)
	muted := new(int32)
	if err := hresult("GetMute", comCall(vol, vtEndpointGetMute, uintptr(unsafe.Pointer(muted)))); err != nil {
		return "", false, err
	}
	return id, *muted != 0, nil
}

func (o *winOutput) setMute(id string, muted bool) error {
	vol, _, err := o.endpoint(id)
	if err != nil {
		return err
	}
	defer comCall(vol, vtRelease)
	b := uintptr(0)
	if muted {
		b = 1
	}
	return hresult("SetMute", comCall(vol, vtEndpointSetMute, b, 0))
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}
