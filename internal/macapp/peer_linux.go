//go:build linux

package macapp

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerUID is the user the program on the other end of c runs as.
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		var u *unix.Ucred
		if u, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); cerr == nil {
			uid = u.Uid
		}
	}); err != nil {
		return 0, err
	}
	return uid, cerr
}
