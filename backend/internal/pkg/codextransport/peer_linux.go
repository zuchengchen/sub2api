//go:build linux

package codextransport

import (
	"golang.org/x/sys/unix"
	"net"
	"os"
)

func sameUser(c *net.UnixConn) bool {
	socket, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var ok bool
	err = socket.Control(func(fd uintptr) {
		cred, e := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		ok = e == nil && int(cred.Uid) == os.Geteuid()
	})
	return err == nil && ok
}
