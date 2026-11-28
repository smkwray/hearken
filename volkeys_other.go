//go:build !windows

package main

// Volume keys are taken over only on Windows senders, the one capture helper that
// applies live gain.
func setVolumeKeyHook(on bool, filter func(volKey, bool) bool) error { return nil }
