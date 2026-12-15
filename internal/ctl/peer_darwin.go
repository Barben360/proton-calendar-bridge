package ctl

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// defaultPeerUID reads the peer's effective UID with LOCAL_PEERCRED, as
// peer_linux.go does with SO_PEERCRED: a connection whose credentials cannot
// be read reports -1, checked, and is refused.
func defaultPeerUID(c net.Conn) (int, bool) {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return -1, true
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return -1, true
	}
	var cred *unix.Xucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil || cerr != nil {
		return -1, true
	}
	return int(cred.Uid), true
}
