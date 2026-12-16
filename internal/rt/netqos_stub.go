//go:build !linux

package rt

import (
	"net"
	"syscall"
)

const dscpExpeditedForwarding = 0xB8

type syscallConner interface {
	SyscallConn() (syscall.RawConn, error)
}

// ApplyAudioSocketQoS tags a TCP or UDP socket with DSCP EF (0xB8) on macOS/BSD hosts (H11).
func ApplyAudioSocketQoS(conn any) {
	if conn == nil {
		return
	}
	sc, ok := conn.(syscallConner)
	if !ok {
		if nc, ok2 := conn.(net.Conn); ok2 {
			sc, ok = nc.(syscallConner)
		}
	}
	if !ok || sc == nil {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil || raw == nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		sfd := int(fd)
		_ = syscall.SetsockoptInt(sfd, syscall.IPPROTO_IP, syscall.IP_TOS, dscpExpeditedForwarding)
	})
}
