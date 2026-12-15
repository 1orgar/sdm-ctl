package sdmlink

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net"
	"sync"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

// Backend bridges the built-in SDM-Link receiver to the control plane & Direct ALSA engine.
type Backend interface {
	SDMLinkAllowed() error
	StartSDMLinkStream(title, inputPath string, r io.Reader, alsaFmt uint32, channels, alsaRate int, isDSD bool) error
	StopSDMLinkStream()
	SDMLinkBufferFillPermille() (permille uint16, xrun bool)
}

// SessionInfo exposes live SDM-Link transport telemetry.
type SessionInfo struct {
	Active     bool   `json:"active"`
	Client     string `json:"client,omitempty"`
	StreamName string `json:"stream_name,omitempty"`
	Format     string `json:"format,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	IsDSD      bool   `json:"is_dsd,omitempty"`
	Packets    uint64 `json:"packets"`
	CRCErrors  uint64 `json:"crc_errors"`
}

// Server is the built-in NAA / Diretta-style ultra-low-noise raw PCM/DSD network sink.
type Server struct {
	listenAddr string
	backend    Backend
	logger     *slog.Logger

	mu         sync.Mutex
	running    bool
	listenPort int
	activeConn net.Conn
	info       SessionInfo
}

// NewServer constructs an SDM-Link v1 receiver.
func NewServer(listenAddr string, backend Backend, logger *slog.Logger) *Server {
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	return &Server{
		listenAddr: listenAddr,
		backend:    backend,
		logger:     logger,
	}
}

// Port returns the actual TCP port the SDM-Link server is listening on.
func (s *Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listenPort
}

// StatusString returns a compact live status string for API/UI telemetry.
func (s *Server) StatusString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return "stopped"
	}
	if s.info.Active {
		return fmt.Sprintf("streaming :%d", s.listenPort)
	}
	return fmt.Sprintf("ready :%d", s.listenPort)
}

// SessionInfo returns live SDM-Link session metrics.
func (s *Server) SessionInfo() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// DisconnectActiveSession closes any active SDM-Link client cleanly.
func (s *Server) DisconnectActiveSession() {
	s.mu.Lock()
	c := s.activeConn
	s.activeConn = nil
	s.info = SessionInfo{}
	s.mu.Unlock()

	if c != nil {
		_ = c.Close()
	}
}

// Start binds TCP :49153 and accepts SDM-Link raw PCM/DSD connections until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("sdm-link listen %s: %w", s.listenAddr, err)
	}
	port := DefaultPort
	if ta, ok := ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
		port = ta.Port
	}

	s.mu.Lock()
	s.running = true
	s.listenPort = port
	s.mu.Unlock()

	s.logger.Info("built-in SDM-Link v1 listening", "addr", ln.Addr().String())

	go func() {
		<-ctx.Done()
		_ = ln.Close()
		s.DisconnectActiveSession()
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
			go s.handleConn(ctx, conn)
		}
	}()

	return nil
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetReadBuffer(262144)
	}
	defer conn.Close()

	br := bufio.NewReaderSize(conn, 128*1024)
	hdr, err := ReadSessionHeader(br)
	if err != nil {
		s.logger.Warn("SDM-Link invalid session header", "remote", conn.RemoteAddr(), "err", err)
		return
	}

	if err := s.backend.SDMLinkAllowed(); err != nil {
		s.logger.Info("rejected SDM-Link session (Input Mode locked)", "reason", err)
		_ = WriteAck(conn, AckPacket{StatusFlags: AckRejected})
		return
	}

	alsaFmt, err := WireFormatToALSA(hdr.Format)
	if err != nil {
		_ = WriteAck(conn, AckPacket{StatusFlags: AckRejected})
		return
	}
	isDSD := (hdr.Flags&FlagDSD) != 0 || alsaFmt == player.FmtDSDU32BE || alsaFmt == player.FmtDSDU32LE
	checkCRC := (hdr.Flags & FlagCRC32) != 0

	// Preempt any previous SDM-Link session cleanly.
	s.mu.Lock()
	oldConn := s.activeConn
	s.activeConn = conn
	s.info = SessionInfo{
		Active:     true,
		Client:     conn.RemoteAddr().String(),
		StreamName: hdr.StreamName,
		Format:     player.FormatName(alsaFmt),
		SampleRate: int(hdr.SampleRate),
		IsDSD:      isDSD,
	}
	s.mu.Unlock()
	if oldConn != nil && oldConn != conn {
		_ = oldConn.Close()
	}

	pr, pw := io.Pipe()
	defer func() {
		_ = pw.Close()
		_ = pr.Close()
		s.mu.Lock()
		wasCurrent := s.activeConn == conn
		if wasCurrent {
			s.activeConn = nil
			s.info = SessionInfo{}
		}
		s.mu.Unlock()
		if wasCurrent {
			s.backend.StopSDMLinkStream()
		}
	}()

	title := hdr.StreamName
	if title == "" {
		title = "SDM-Link (" + conn.RemoteAddr().String() + ")"
	}
	khz := fmt.Sprintf("%.1f kHz", float64(hdr.SampleRate)/1000.0)
	if hdr.SampleRate%1000 == 0 {
		khz = fmt.Sprintf("%d kHz", hdr.SampleRate/1000)
	}
	inputPath := fmt.Sprintf("SDM-Link · %s (%s)", player.FormatName(alsaFmt), khz)
	if isDSD {
		inputPath = fmt.Sprintf("SDM-Link · Raw DSD %s (%s/fr)", player.FormatName(alsaFmt), khz)
	}

	if err := s.backend.StartSDMLinkStream(title, inputPath, pr, alsaFmt, int(hdr.Channels), int(hdr.SampleRate), isDSD); err != nil {
		s.logger.Error("SDM-Link start ALSA failed", "err", err)
		_ = WriteAck(conn, AckPacket{StatusFlags: AckRejected})
		return
	}

	// Send initial handshake ACK so sender begins symmetric paced streaming.
	if err := WriteAck(conn, AckPacket{AckSeq: 0, BufferFillPermille: 0, StatusFlags: AckOK}); err != nil {
		return
	}

	s.logger.Info("SDM-Link session started",
		"remote", conn.RemoteAddr().String(),
		"name", title,
		"format", player.FormatName(alsaFmt),
		"alsa_rate", hdr.SampleRate,
		"dsd", isDSD,
		"crc32", checkCRC,
	)

	var buf []byte
	for {
		if ctx.Err() != nil {
			return
		}
		ph, err := ReadPacketHeader(br)
		if err != nil {
			return
		}
		if ph.PayloadLen == 0 {
			// Graceful EOS packet.
			return
		}
		if cap(buf) < int(ph.PayloadLen) {
			buf = make([]byte, ph.PayloadLen)
		}
		payload := buf[:ph.PayloadLen]
		if _, err := io.ReadFull(br, payload); err != nil {
			return
		}

		if checkCRC && crc32.ChecksumIEEE(payload) != ph.CRC32 {
			s.mu.Lock()
			s.info.CRCErrors++
			s.mu.Unlock()
			s.logger.Warn("SDM-Link CRC32 mismatch; dropping corrupted packet", "seq", ph.Seq)
			continue
		}

		if _, err := pw.Write(payload); err != nil {
			return
		}

		s.mu.Lock()
		s.info.Packets++
		s.mu.Unlock()

		fill, xrun := s.backend.SDMLinkBufferFillPermille()
		flags := AckOK
		if xrun {
			flags |= AckXRUN
		}
		if err := WriteAck(conn, AckPacket{
			AckSeq:             ph.Seq,
			BufferFillPermille: fill,
			StatusFlags:        flags,
		}); err != nil {
			return
		}
	}
}
