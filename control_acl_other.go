//go:build !darwin && !windows

package main

// POSIX ACLs on these platforms are constrained by the group mode mask.
func checkExtendedACL(uintptr, bool) error { return nil }
