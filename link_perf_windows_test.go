package main

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func relayCPUTime(t *testing.T) time.Duration {
	t.Helper()
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	duration := func(f windows.Filetime) time.Duration {
		return time.Duration(uint64(f.HighDateTime)<<32|uint64(f.LowDateTime)) * 100 * time.Nanosecond
	}
	return duration(kernel) + duration(user)
}
