//go:build linux && !386

package sdmlink

import (
	"net"
	"syscall"
	"time"
	"unsafe"
)

const udpBatchSize = 16

// mmsghdr matches Linux kernel `struct mmsghdr` (64 bytes on 64-bit, 32 bytes on 32-bit armv7).
type mmsghdr struct {
	Hdr syscall.Msghdr
	Len uint32
}

var (
	_ [8*unsafe.Sizeof(uintptr(0)) - unsafe.Sizeof(mmsghdr{})]byte
	_ [unsafe.Sizeof(mmsghdr{}) - 8*unsafe.Sizeof(uintptr(0))]byte
)

// udpBatchReader reads up to 16 UDP datagrams per single Linux SYS_RECVMMSG syscall
// to minimize kernel boundary crossings and NIC wakeup overhead during DSD512 streaming.
type udpBatchReader struct {
	conn     *net.UDPConn
	raw      syscall.RawConn
	onPacket func(pkt []byte)
	readFn   func(fd uintptr) bool

	count  int
	sysErr error
	bufs   [udpBatchSize][MaxUDPDatagram]byte
	iovs   [udpBatchSize]syscall.Iovec
	msgs   [udpBatchSize]mmsghdr
	lens   [udpBatchSize]int
}

func newUDPBatchReader(conn *net.UDPConn, onPacket func(pkt []byte)) *udpBatchReader {
	r := &udpBatchReader{
		conn:     conn,
		onPacket: onPacket,
	}
	if raw, err := conn.SyscallConn(); err == nil {
		r.raw = raw
		for i := 0; i < udpBatchSize; i++ {
			r.iovs[i].Base = &r.bufs[i][0]
			r.iovs[i].SetLen(MaxUDPDatagram)
			r.msgs[i].Hdr.Iov = &r.iovs[i]
			r.msgs[i].Hdr.Iovlen = 1
		}
		r.readFn = r.doRecvmmsg
	}
	return r
}

func (r *udpBatchReader) doRecvmmsg(fd uintptr) bool {
	for i := 0; i < udpBatchSize; i++ {
		r.msgs[i].Len = 0
		r.msgs[i].Hdr.Flags = 0
	}
	// MSG_DONTWAIT after Go netpoller indicates socket readability drains all queued packets without blocking.
	n, _, errno := syscall.Syscall6(
		syscall.SYS_RECVMMSG,
		fd,
		uintptr(unsafe.Pointer(&r.msgs[0])),
		uintptr(udpBatchSize),
		uintptr(syscall.MSG_DONTWAIT),
		0,
		0,
	)
	if errno == syscall.EAGAIN || errno == syscall.EWOULDBLOCK {
		return false // park on Go netpoller until readable or deadline
	}
	if errno != 0 {
		r.sysErr = errno
		return true
	}
	r.count = int(n)
	for i := 0; i < r.count; i++ {
		r.lens[i] = int(r.msgs[i].Len)
	}
	return true
}

// ReadBatch waits up to timeout for at least 1 datagram and drains up to 16 queued datagrams in one zero-alloc syscall.
func (r *udpBatchReader) ReadBatch(timeout time.Duration) error {
	_ = r.conn.SetReadDeadline(time.Now().Add(timeout))

	if r.raw == nil {
		n, _, err := r.conn.ReadFromUDP(r.bufs[0][:])
		if err != nil {
			return err
		}
		r.onPacket(r.bufs[0][:n])
		return nil
	}

	r.count = 0
	r.sysErr = nil
	err := r.raw.Read(r.readFn)
	if err != nil {
		return err
	}
	if r.sysErr != nil {
		return r.sysErr
	}
	for i := 0; i < r.count; i++ {
		if r.lens[i] > 0 && r.lens[i] <= MaxUDPDatagram {
			r.onPacket(r.bufs[i][:r.lens[i]])
		}
	}
	return nil
}
