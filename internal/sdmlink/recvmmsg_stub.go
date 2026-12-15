//go:build !linux

package sdmlink

import (
	"net"
	"time"
)

type udpBatchReader struct {
	conn *net.UDPConn
	buf  [MaxUDPDatagram]byte
}

func newUDPBatchReader(conn *net.UDPConn) *udpBatchReader {
	return &udpBatchReader{conn: conn}
}

func (r *udpBatchReader) ReadBatch(timeout time.Duration, fn func(pkt []byte)) error {
	_ = r.conn.SetReadDeadline(time.Now().Add(timeout))
	n, _, err := r.conn.ReadFromUDP(r.buf[:])
	if err != nil {
		return err
	}
	fn(r.buf[:n])
	return nil
}
