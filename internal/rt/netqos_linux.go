//go:build linux

package rt

import (
	"net"
	"syscall"
)

const (
	// DSCP EF (Expedited Forwarding, RFC 3246): 46 << 2 = 184 (0xB8).
	// Instructs L2/L3 switches and inter-VLAN routers to place real-time audio in strict-priority queues.
	dscpExpeditedForwarding = 0xB8
	// Linux SO_PRIORITY 6 maps to TC_PRIO_INTERACTIVE / pfifo_fast Band 0 (highest NIC TX priority).
	linuxAudioSocketPrio = 6
)

type syscallConner interface {
	SyscallConn() (syscall.RawConn, error)
}

// ApplyAudioSocketQoS tags a TCP or UDP socket with DSCP EF (0xB8) and Linux SO_PRIORITY=6 (H11).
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
		_ = syscall.SetsockoptInt(sfd, syscall.SOL_SOCKET, syscall.SO_PRIORITY, linuxAudioSocketPrio)
		_ = syscall.SetsockoptInt(sfd, syscall.IPPROTO_IP, syscall.IP_TOS, dscpExpeditedForwarding)
		_ = syscall.SetsockoptInt(sfd, syscall.IPPROTO_IPV6, syscall.IPV6_TCLASS, dscpExpeditedForwarding)
	})
}
