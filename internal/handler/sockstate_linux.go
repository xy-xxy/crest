package handler

import "golang.org/x/sys/unix"

// unackedBytes returns how many bytes written to the TCP socket fd its peer has
// not acknowledged, or -1 if that is unknown.
func unackedBytes(fd uintptr) int {
	n, err := unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
	if err != nil {
		return -1
	}
	return n
}
