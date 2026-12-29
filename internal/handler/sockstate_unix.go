//go:build unix

package handler

import "syscall"

// socketReadable reports whether reading from the socket fd would return
// something right now: data, the peer's FIN or an error. It never blocks, but
// consumes a byte if there is one, so that the connection is of no more use.
func socketReadable(fd uintptr) bool {
	var b [1]byte
	for {
		_, err := syscall.Read(int(fd), b[:]) // Go's sockets are non-blocking
		if err != syscall.EINTR {
			return err != syscall.EAGAIN && err != syscall.EWOULDBLOCK
		}
	}
}
