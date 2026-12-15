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
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

// Backend bridges the built-in SDM-Link receiver to the control plane & Direct ALSA engine.
type Backend interface {
	SDMLinkAllowed() error
	StartSDMLinkStream(title, inputPath string, r io.Reader, alsaFmt uint32, channels, alsaRate int, isDSD bool) error
	StopSDMLinkStream()
	SDMLinkBufferFillPermille() (permille uint16, xrun bool)
}

// SessionInfo exposes live SDM-Link transport telemetry (both Isochronous UDP and TCP modes).
type SessionInfo struct {
	Active      bool   `json:"active"`
	Transport   string `json:"transport,omitempty"` // "udp-iso" or "tcp"
	Client      string `json:"client,omitempty"`
	StreamName  string `json:"stream_name,omitempty"`
	Format      string `json:"format,omitempty"`
	SampleRate  int    `json:"sample_rate,omitempty"`
	IsDSD       bool   `json:"is_dsd,omitempty"`
	Packets     uint64 `json:"packets"`
	Retransmits uint64 `json:"retransmits"`
	Substituted uint64 `json:"substituted"`
	CRCErrors   uint64 `json:"crc_errors"`
}

type activeUDPSession struct {
	id       uint16
	checkCRC bool
	ring     *udpReorderRing
	packets  atomic.Uint64
	crcErrs  atomic.Uint64
}

// Server is the built-in NAA / Diretta-style ultra-low-noise raw PCM/DSD network sink,
// supporting both Isochronous MTU-locked UDP (:49153/udp) and legacy TCP (:49153/tcp).
type Server struct {
	listenAddr string
	backend    Backend
	logger     *slog.Logger

	udpConn *net.UDPConn

	mu         sync.Mutex
	running    bool
	listenPort int
	udpPort    int
	nextSessID uint16
	activeConn net.Conn
	udpSess    atomic.Pointer[activeUDPSession]
	info       SessionInfo
}

// NewServer constructs an SDM-Link v1 receiver (TCP control/fallback + Isochronous UDP audio).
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

// Port returns the actual TCP control port the SDM-Link server is listening on.
func (s *Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listenPort
}

// UDPPort returns the actual UDP isochronous audio port the SDM-Link server is listening on.
func (s *Server) UDPPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.udpPort
}

// StatusString returns a compact live status string for API/UI telemetry.
func (s *Server) StatusString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return "stopped"
	}
	if s.info.Active {
		mode := s.info.Transport
		if mode == "" {
			mode = "tcp"
		}
		return fmt.Sprintf("%s :%d", mode, s.listenPort)
	}
	return fmt.Sprintf("ready :%d (tcp+udp)", s.listenPort)
}

// SessionInfo returns live SDM-Link session metrics.
func (s *Server) SessionInfo() SessionInfo {
	s.mu.Lock()
	info := s.info
	s.mu.Unlock()

	if us := s.udpSess.Load(); us != nil {
		_, retrans, subst := us.ring.Stats()
		info.Packets = us.packets.Load()
		info.Retransmits = retrans
		info.Substituted = subst
		info.CRCErrors = us.crcErrs.Load()
	}
	return info
}

// DisconnectActiveSession closes any active SDM-Link client cleanly.
func (s *Server) DisconnectActiveSession() {
	s.udpSess.Store(nil)
	s.mu.Lock()
	c := s.activeConn
	s.activeConn = nil
	s.info = SessionInfo{}
	s.mu.Unlock()

	if c != nil {
		_ = c.Close()
	}
}

// Start binds TCP :49153 and UDP :49153 (falling back to ephemeral UDP if occupied) until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("sdm-link tcp listen %s: %w", s.listenAddr, err)
	}
	tcpPort := DefaultPort
	host := ""
	if h, _, splitErr := net.SplitHostPort(s.listenAddr); splitErr == nil {
		host = h
	}
	if ta, ok := ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
		tcpPort = ta.Port
	}

	// Bind Isochronous UDP audio socket on the same port as TCP (or ephemeral fallback).
	udpAddrStr := net.JoinHostPort(host, strconv.Itoa(tcpPort))
	udpAddr, err := net.ResolveUDPAddr("udp", udpAddrStr)
	var udpConn *net.UDPConn
	if err == nil {
		udpConn, err = net.ListenUDP("udp", udpAddr)
	}
	if err != nil {
		fallbackAddr, _ := net.ResolveUDPAddr("udp", net.JoinHostPort(host, "0"))
		udpConn, err = net.ListenUDP("udp", fallbackAddr)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("sdm-link udp listen: %w", err)
		}
	}
	_ = udpConn.SetReadBuffer(1024 * 1024) // 1 MiB kernel socket buffer for DSD512+

	udpPort := tcpPort
	if ua, ok := udpConn.LocalAddr().(*net.UDPAddr); ok && ua.Port > 0 {
		udpPort = ua.Port
	}

	s.mu.Lock()
	s.udpConn = udpConn
	s.running = true
	s.listenPort = tcpPort
	s.udpPort = udpPort
	s.mu.Unlock()

	s.logger.Info("built-in SDM-Link v1 listening",
		"tcp_addr", ln.Addr().String(),
		"udp_addr", udpConn.LocalAddr().String(),
	)

	go func() {
		<-ctx.Done()
		_ = ln.Close()
		_ = udpConn.Close()
		s.DisconnectActiveSession()
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	go s.udpReceiveLoop(ctx, udpConn)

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

// udpReceiveLoop drains up to 16 datagrams per syscall (via SYS_RECVMMSG on Linux) into the active session's reorder ring.
func (s *Server) udpReceiveLoop(ctx context.Context, udpConn *net.UDPConn) {
	batchReader := newUDPBatchReader(udpConn)
	for {
		if ctx.Err() != nil {
			return
		}
		err := batchReader.ReadBatch(500*time.Millisecond, func(pkt []byte) {
			us := s.udpSess.Load()
			if us == nil {
				return
			}
			hdr, payload, parseErr := ParseUDPPacket(pkt)
			if parseErr != nil || hdr.SessionID != us.id {
				return
			}
			if us.checkCRC && len(payload) > 0 && crc32.ChecksumIEEE(payload) != hdr.CRC32 {
				us.crcErrs.Add(1)
				return
			}
			us.packets.Add(1)
			us.ring.Push(hdr.Seq, hdr.Flags, payload)
		})
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
		}
	}
}

func (s *Server) allocSessionID() uint16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSessID++
	if s.nextSessID == 0 {
		s.nextSessID = 1
	}
	return s.nextSessID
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
	wantUDPIso := (hdr.Flags & FlagUDPIso) != 0

	transportMode := "tcp"
	if wantUDPIso {
		transportMode = "udp-iso"
	}

	// Preempt any previous SDM-Link session cleanly.
	s.udpSess.Store(nil)
	s.mu.Lock()
	oldConn := s.activeConn
	s.activeConn = conn
	udpPort := s.udpPort
	s.info = SessionInfo{
		Active:     true,
		Transport:  transportMode,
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
		s.udpSess.Store(nil)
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
	tag := "TCP"
	if wantUDPIso {
		tag = "UDP-ISO"
	}
	inputPath := fmt.Sprintf("SDM-Link [%s] · %s (%s)", tag, player.FormatName(alsaFmt), khz)
	if isDSD {
		inputPath = fmt.Sprintf("SDM-Link [%s] · Raw DSD %s (%s/fr)", tag, player.FormatName(alsaFmt), khz)
	}

	if err := s.backend.StartSDMLinkStream(title, inputPath, pr, alsaFmt, int(hdr.Channels), int(hdr.SampleRate), isDSD); err != nil {
		s.logger.Error("SDM-Link start ALSA failed", "err", err)
		_ = WriteAck(conn, AckPacket{StatusFlags: AckRejected})
		return
	}

	if wantUDPIso {
		s.serveUDPIsoSession(ctx, conn, br, pw, hdr, alsaFmt, isDSD, checkCRC, uint16(udpPort), title)
		return
	}

	// --- Mode B: Legacy TCP Data Plane ---
	if err := WriteAck(conn, AckPacket{AckSeq: 0, BufferFillPermille: 0, StatusFlags: AckOK}); err != nil {
		return
	}

	s.logger.Info("SDM-Link TCP session started",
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

func (s *Server) serveUDPIsoSession(
	ctx context.Context,
	conn net.Conn,
	br *bufio.Reader,
	pw *io.PipeWriter,
	hdr SessionHeader,
	alsaFmt uint32,
	isDSD, checkCRC bool,
	udpPort uint16,
	title string,
) {
	sessID := s.allocSessionID()
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	ring := newUDPReorderRing(isDSD, OptimalUDPPayloadBytes(frameBytes))

	us := &activeUDPSession{
		id:       sessID,
		checkCRC: checkCRC,
		ring:     ring,
	}
	s.udpSess.Store(us)

	// Handshake ACK encodes (SessionID << 16) | ServerUDPPort and sets AckUDPIso.
	var writeMu sync.Mutex
	sendCtrlAck := func(ack AckPacket) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteAck(conn, ack)
	}

	if err := sendCtrlAck(AckPacket{
		AckSeq:             EncodeHandshakeUDP(sessID, udpPort),
		BufferFillPermille: 0,
		StatusFlags:        AckOK | AckUDPIso,
	}); err != nil {
		return
	}

	s.logger.Info("SDM-Link Isochronous UDP session started",
		"remote", conn.RemoteAddr().String(),
		"session_id", sessID,
		"udp_port", udpPort,
		"name", title,
		"format", player.FormatName(alsaFmt),
		"alsa_rate", hdr.SampleRate,
		"dsd", isDSD,
		"crc32", checkCRC,
	)

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Watch TCP control socket for graceful EOS PacketHeader{PayloadLen: 0} or disconnect.
	go func() {
		ph, err := ReadPacketHeader(br)
		if err == nil && ph.PayloadLen == 0 && ph.Seq > 0 {
			// Give in-flight UDP packets up to 60ms to reach the reorder ring before forcing EOS.
			deadline := time.Now().Add(60 * time.Millisecond)
			for time.Now().Before(deadline) {
				gotSeq, _, _ := ring.Stats()
				if gotSeq+1 >= uint64(ph.Seq) {
					break
				}
				time.Sleep(3 * time.Millisecond)
			}
			ring.Push(ph.Seq, UDPFlagEOS, nil)
			return
		}
		// Peer disconnected abruptly -> wait briefly for tail UDP packets and close.
		time.Sleep(15 * time.Millisecond)
		ring.MarkEOS()
		cancel()
	}()

	// Periodic 50ms SACK beacon (20 Hz instead of 4000 Hz per-packet TCP ACKs!).
	beaconTicker := time.NewTicker(50 * time.Millisecond)
	defer beaconTicker.Stop()

	drainTicker := time.NewTicker(4 * time.Millisecond)
	defer drainTicker.Stop()

	var chunk [MaxUDPPayload]byte
	for {
		select {
		case <-sessCtx.Done():
			return

		case <-beaconTicker.C:
			lastSeq, _, _ := ring.Stats()
			fill, xrun := s.backend.SDMLinkBufferFillPermille()
			flags := AckOK | AckUDPIso
			if xrun {
				flags |= AckXRUN
			}
			if err := sendCtrlAck(AckPacket{
				AckSeq:             uint32(lastSeq),
				BufferFillPermille: fill,
				StatusFlags:        flags,
			}); err != nil {
				return
			}

		case <-ring.notifyCh:
		case <-drainTicker.C:
		}

		for {
			n, nackSeq, nackCnt, done := ring.Pop(chunk[:])
			if nackCnt > 0 {
				// Issue instant selective ARQ retransmit request over TCP_NODELAY control channel!
				_ = sendCtrlAck(AckPacket{
					AckSeq:             nackSeq,
					BufferFillPermille: nackCnt,
					StatusFlags:        AckNACK | AckUDPIso,
				})
			}
			if n > 0 {
				if _, err := pw.Write(chunk[:n]); err != nil {
					return
				}
			}
			if done {
				return
			}
			if n == 0 {
				break
			}
		}
	}
}
