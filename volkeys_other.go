//go:build !windows

package main

import "errors"

// Only the Windows client sends while the host receives, so only Windows takes
// over its output.
func setVolumeKeyHook(on bool, filter func(volKey, bool) bool) error { return nil }

func openLocalOutput() (localOutput, func(), error) {
	return nil, nil, errors.New("local output hold is implemented on Windows only")
}
