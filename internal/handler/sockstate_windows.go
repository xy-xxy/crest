package handler

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procWSAPoll = windows.NewLazySystemDLL("ws2_32.dll").NewProc("WSAPoll") // Vista and later

// wsaPollFD is WSAPOLLFD.
type wsaPollFD struct {
	fd      uintptr
	events  int16
	revents int16
}

const pollRdNorm = 0x0100 // POLLRDNORM

// socketReadable reports whether reading from the socket fd would return
// something right now: data, the peer's FIN or an error (WSAPoll always reports
// POLLHUP and POLLERR). Trying to read, as on Unix, could block: Go's sockets are
// overlapped here, not non-blocking.
func socketReadable(fd uintptr) bool {
	p := wsaPollFD{fd: fd, events: pollRdNorm}
	n, _, _ := procWSAPoll.Call(uintptr(unsafe.Pointer(&p)), 1, 0)
	return int32(n) != 0 // SOCKET_ERROR says nothing good about the socket either
}
