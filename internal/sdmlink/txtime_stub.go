//go:build !linux || 386

package sdmlink

import (
	"net"
	"time"
)

type txTimeSocket struct {
	conn *net.UDPConn
}

func newTxTimeSocket(conn *net.UDPConn, _ bool) *txTimeSocket {
	return &txTimeSocket{conn: conn}
}

func (s *txTimeSocket) Enabled() bool { return false }

func (s *txTimeSocket) NowNs() int64 { return time.Now().UnixNano() }

func (s *txTimeSocket) WriteAt(wire []byte, _ int64) (int, error) {
	return s.conn.Write(wire)
}
