//go:build !linux && !darwin

package handler

// unackedBytes is unknown here. SIO_TCP_INFO would tell, but not on Windows 7.
func unackedBytes(uintptr) int { return -1 }
