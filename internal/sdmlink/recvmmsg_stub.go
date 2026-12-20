//go:build !linux || 386

package sdmlink

import (
	"net"
	"time"
)

type udpBatchReader struct {
	conn     *net.UDPConn
	onPacket func(pkt []byte)
	buf      [MaxUDPDatagram]byte
}

func newUDPBatchReader(conn *net.UDPConn, onPacket func(pkt []byte)) *udpBatchReader {
	return &udpBatchReader{conn: conn, onPacket: onPacket}
}

func (r *udpBatchReader) ReadBatch(timeout time.Duration) error {
	_ = r.conn.SetReadDeadline(time.Now().Add(timeout))
	n, _, err := r.conn.ReadFromUDP(r.buf[:])
	if err != nil {
		return err
	}
	r.onPacket(r.buf[:n])
	return nil
}
