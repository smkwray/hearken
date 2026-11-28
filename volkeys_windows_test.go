//go:build windows

package main

import (
	"runtime"
	"testing"
)

// The Core Audio adapter's out-parameters (device, endpoint, id string, mute flag)
// must come back intact across GC and fresh goroutine stacks. It only re-applies
// the current mute value, so the machine's audio is left as it was.
func TestWindowsCOMOutParameters(t *testing.T) {
	for g := 0; g < 4; g++ {
		done := make(chan error, 1)
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			out, closeOut, err := openLocalOutput()
			if err != nil {
				done <- err
				return
			}
			defer closeOut()
			first, firstMuted, err := out.defaultDevice()
			if err != nil {
				done <- err // a machine under test must have an output device
				return
			}
			for i := 0; i < 200; i++ {
				runtime.GC()
				id, muted, err := out.defaultDevice()
				if err != nil || id == "" || id != first || muted != firstMuted {
					t.Errorf("read %d: id=%q muted=%t err=%v (first %q %t)", i, id, muted, err, first, firstMuted)
					break
				}
				if err := out.setMute(id, muted); err != nil {
					t.Errorf("re-applying mute=%t: %v", muted, err)
					break
				}
			}
			done <- nil
		}()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
