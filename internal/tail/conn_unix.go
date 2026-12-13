//go:build unix

package tail

import (
	"net"
	"syscall"
)

// peerClosed reports whether the server has closed the connection. Writing
// to a closed connection can appear to work, losing what was written. The
// receiver never sends anything, so a connection with something to read
// (end of stream, or data) or an error is over; only "nothing yet" means
// it's still open. It peeks without waiting.
func peerClosed(c net.Conn) bool {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return true
	}
	closed := false
	err = rc.Read(func(fd uintptr) bool {
		var b [1]byte
		_, _, rerr := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		closed = rerr != syscall.EAGAIN && rerr != syscall.EWOULDBLOCK && rerr != syscall.EINTR
		return true // done, whatever the outcome: don't wait for data
	})
	return err != nil || closed
}
