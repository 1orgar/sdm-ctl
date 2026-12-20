//go:build linux && !386

package sdmlink

import (
	"encoding/binary"
	"net"
	"syscall"
	"time"
	"unsafe"
)

const (
	soTxTime         = 61 // SO_TXTIME / SCM_TXTIME on Linux 4.19+
	clockMonotonic   = 1
	clockTAI         = 11
	sysClockGettime  = syscall.SYS_CLOCK_GETTIME
)

// sockTxTime matches Linux UAPI `struct sock_txtime` (8 bytes).
type sockTxTime struct {
	ClockID int32
	Flags   uint32
}

// txTimeSocket wraps a connected *net.UDPConn with optional Linux SO_TXTIME / SCM_TXTIME
// hardware NIC launch-time scheduling (Intel i210/i225/stmmac ETF qdisc).
type txTimeSocket struct {
	conn    *net.UDPConn
	enabled bool
	clockID int32
	oobLen  int
	tsOff   int
	oob     [24]byte // 16B cmsghdr + 8B uint64 on 64-bit (24B); 12B cmsghdr + 8B uint64 on 32-bit (20B)
}

func newTxTimeSocket(conn *net.UDPConn, enable bool) *txTimeSocket {
	s := &txTimeSocket{conn: conn}
	if !enable {
		return s
	}
	rc, err := conn.SyscallConn()
	if err != nil {
		return s
	}

	// Probe CLOCK_TAI first (standard for hardware IEEE 802.1Qbv / ETF offload), then CLOCK_MONOTONIC.
	for _, clk := range []int32{clockTAI, clockMonotonic} {
		cfg := sockTxTime{ClockID: clk, Flags: 0}
		var sockErr syscall.Errno
		_ = rc.Control(func(fd uintptr) {
			_, _, sockErr = syscall.Syscall6(
				syscall.SYS_SETSOCKOPT,
				fd,
				uintptr(syscall.SOL_SOCKET),
				uintptr(soTxTime),
				uintptr(unsafe.Pointer(&cfg)),
				uintptr(unsafe.Sizeof(cfg)),
				0,
			)
		})
		if sockErr == 0 {
			s.enabled = true
			s.clockID = clk
			if unsafe.Sizeof(uintptr(0)) == 8 {
				s.tsOff = 16
				s.oobLen = 24
				binary.LittleEndian.PutUint64(s.oob[0:8], 24)
				binary.LittleEndian.PutUint32(s.oob[8:12], uint32(syscall.SOL_SOCKET))
				binary.LittleEndian.PutUint32(s.oob[12:16], uint32(soTxTime))
			} else {
				s.tsOff = 12
				s.oobLen = 20
				binary.LittleEndian.PutUint32(s.oob[0:4], 20)
				binary.LittleEndian.PutUint32(s.oob[4:8], uint32(syscall.SOL_SOCKET))
				binary.LittleEndian.PutUint32(s.oob[8:12], uint32(soTxTime))
			}
			break
		}
	}
	return s
}

func (s *txTimeSocket) Enabled() bool {
	return s.enabled
}

func (s *txTimeSocket) NowNs() int64 {
	if !s.enabled {
		return time.Now().UnixNano()
	}
	var ts syscall.Timespec
	_, _, errno := syscall.Syscall(sysClockGettime, uintptr(s.clockID), uintptr(unsafe.Pointer(&ts)), 0)
	if errno != 0 {
		return time.Now().UnixNano()
	}
	return int64(ts.Sec)*1_000_000_000 + int64(ts.Nsec)
}

// WriteAt sends wire immediately, or attaches SCM_TXTIME launch timestamp launchNs when SO_TXTIME is active.
// Automatically falls back to plain Write if the egress interface does not have sch_etf configured.
func (s *txTimeSocket) WriteAt(wire []byte, launchNs int64) (int, error) {
	if !s.enabled || launchNs <= 0 {
		return s.conn.Write(wire)
	}
	binary.LittleEndian.PutUint64(s.oob[s.tsOff:s.tsOff+8], uint64(launchNs))
	n, _, err := s.conn.WriteMsgUDP(wire, s.oob[:s.oobLen], nil)
	if err != nil {
		// Interface lacks ETF qdisc -> disable SO_TXTIME fallback seamlessly for remaining packets.
		s.enabled = false
		return s.conn.Write(wire)
	}
	return n, nil
}
