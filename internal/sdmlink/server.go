package sdmlink

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
	"github.com/sdm-ctl/sdm-ctl/internal/rt"
)

// Backend bridges the built-in SDM-Link receiver to the control plane & Direct ALSA engine.
type Backend interface {
	SDMLinkAllowed() error
	StartSDMLinkStream(title, inputPath string, r io.Reader, alsaFmt uint32, channels, alsaRate int, isDSD bool) error
	StopSDMLinkStream()
	SDMLinkBufferFillPermille() (permille uint16, xrun bool)
}

// StreamCRCVerifier is an optional Backend extension enabling end-to-end StreamCRC32 verification
// directly against the ALSA DMA write slice (H16).
type StreamCRCVerifier interface {
	VerifySDMLinkStreamCRC(expectedCRC uint32, expectedBytes, substituted uint64) (dmaCRC uint32, matched bool)
}

// DoPStreamStarter is an optional Backend extension passing the explicit FlagDoP (0x02) mode
// through to the ALSA Player so Clock-Hold & AltsetGuard emit alternating 0x05/0xFA DoP markers.
type DoPStreamStarter interface {
	StartSDMLinkStreamWithDoP(title, inputPath string, r io.Reader, alsaFmt uint32, channels, alsaRate int, isDSD, isDoP bool) error
}

// SessionInfo exposes live SDM-Link transport telemetry (Isochronous UDP, TCP, Clock-Hold & Gapless Reconfig).
type SessionInfo struct {
	Active         bool   `json:"active"`
	Transport      string `json:"transport,omitempty"` // "udp-iso" or "tcp"
	ClockHold      bool   `json:"clock_hold,omitempty"`
	Client         string `json:"client,omitempty"`
	StreamName     string `json:"stream_name,omitempty"`
	Format         string `json:"format,omitempty"`
	SampleRate     int    `json:"sample_rate,omitempty"`
	IsDSD          bool   `json:"is_dsd,omitempty"`
	Segments       uint64 `json:"segments"`
	Packets        uint64 `json:"packets"`
	Retransmits    uint64 `json:"retransmits"`
	Substituted    uint64 `json:"substituted"`
	CRCErrors      uint64 `json:"crc_errors"`
	StreamVerified bool   `json:"stream_verified,omitempty"`
	StreamCRC32    string `json:"stream_crc32,omitempty"`
}

type activeUDPSession struct {
	id       uint16
	checkCRC bool
	ring     *udpReorderRing
	packets  atomic.Uint64
	crcErrs  atomic.Uint64
}

type openALSAPipe struct {
	rp         *sdmRingPipe
	alsaFmt    uint32
	channels   int
	sampleRate uint32
	isDSD      bool
	isDoP      bool
	streamName string
}

func (p *openALSAPipe) closeEOF() {
	if p.rp != nil {
		p.rp.CloseEOF()
		p.rp = nil
	}
}

func (p *openALSAPipe) closeEOFAndWait(ctx context.Context, maxWait time.Duration, abortIf func() bool) {
	if p.rp != nil {
		rp := p.rp
		p.rp = nil
		rp.CloseEOF()
		rp.WaitDrained(ctx, maxWait, abortIf)
	}
}

func (p *openALSAPipe) closeAbort() {
	if p.rp != nil {
		p.rp.CloseAbort()
		p.rp = nil
	}
}

// Server is the built-in NAA / Diretta-style ultra-low-noise raw PCM/DSD network sink,
// supporting Isochronous MTU-locked UDP (:49153/udp), TCP fallback (:49153/tcp),
// In-Band gapless/multi-rate reconfiguration ("SDMR"), and zero-DC Clock-Hold ("SDMH").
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
	activePipe *sdmRingPipe
	udpSess    atomic.Pointer[activeUDPSession]
	netCore    atomic.Int32
	netTID     atomic.Int32
	netPinned  chan struct{}
	info       SessionInfo

	// Pre-pinned streaming arenas (H6: 0 heap allocations across segments / In-Band SDMR / reconnects).
	reusableRing    *udpReorderRing
	reusablePipe    *sdmRingPipe
	tcpPayloadArena [131072]byte
}

// NewServer constructs an SDM-Link v1 receiver.
func NewServer(listenAddr string, backend Backend, logger *slog.Logger) *Server {
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	return &Server{
		listenAddr:   listenAddr,
		backend:      backend,
		logger:       logger,
		netPinned:    make(chan struct{}),
		reusableRing: newUDPReorderRing(false, DefaultUDPPayload),
		reusablePipe: newSDMRingPipe(sdmPipeRingBytes),
	}
}

// NetRTInfo waits briefly for the UDP ingress thread to lock its core/TID and returns (netCore, netTID).
func (s *Server) NetRTInfo() (int, int) {
	select {
	case <-s.netPinned:
	case <-time.After(100 * time.Millisecond):
	}
	return int(s.netCore.Load()), int(s.netTID.Load())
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
		if s.info.ClockHold {
			return fmt.Sprintf("%s · hold :%d", mode, s.listenPort)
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
		info.Packets += us.packets.Load()
		info.Retransmits += retrans
		info.Substituted += subst
		info.CRCErrors += us.crcErrs.Load()
	}
	return info
}

// DisconnectActiveSession closes any active SDM-Link client cleanly.
func (s *Server) DisconnectActiveSession() {
	s.udpSess.Store(nil)
	s.mu.Lock()
	c := s.activeConn
	rp := s.activePipe
	s.activeConn = nil
	s.activePipe = nil
	s.info = SessionInfo{}
	s.mu.Unlock()

	if rp != nil {
		rp.CloseAbort()
	}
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
	_ = udpConn.SetReadBuffer(4 * 1024 * 1024)
	rt.ApplyAudioSocketQoS(udpConn)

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

// udpReceiveLoop drains up to 16 datagrams per syscall (via SYS_RECVMMSG on Linux) into the active session's reorder ring,
// running on a dedicated permanent runtime.LockOSThread()-pinned Network RT thread (SCHED_FIFO 72 on CPU 1).
func (s *Server) udpReceiveLoop(ctx context.Context, udpConn *net.UDPConn) {
	runtime.LockOSThread()
	layout := rt.ComputeCoreLayout(runtime.NumCPU())
	st := rt.PinDedicatedRTThread(layout.NetThreadCore, 72, -12, "sdmlink-udp", s.logger)
	s.netCore.Store(int32(layout.NetThreadCore))
	s.netTID.Store(int32(st.AudioTID))
	select {
	case <-s.netPinned:
	default:
		close(s.netPinned)
	}

	batchReader := newUDPBatchReader(udpConn, s.ingestUDPPacket)
	for {
		if ctx.Err() != nil {
			return
		}
		err := batchReader.ReadBatch(500 * time.Millisecond)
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

func (s *Server) ingestUDPPacket(pkt []byte) {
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
}

func (s *Server) isCurrentConn(conn net.Conn) bool {
	s.mu.Lock()
	same := s.activeConn == conn
	s.mu.Unlock()
	return same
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

func (s *Server) setClockHoldState(conn net.Conn, active bool) {
	s.mu.Lock()
	if s.activeConn == conn {
		s.info.ClockHold = active
	}
	s.mu.Unlock()
}

func (s *Server) verifySegmentCRC(conn net.Conn, expectedCRC, pipeCRC uint32, pipeBytes, substituted uint64) (uint32, bool) {
	actualCRC := pipeCRC
	matched := (pipeCRC == expectedCRC) && (substituted == 0)
	if verifier, ok := s.backend.(StreamCRCVerifier); ok {
		actualCRC, matched = verifier.VerifySDMLinkStreamCRC(expectedCRC, pipeBytes, substituted)
	}
	s.mu.Lock()
	if s.activeConn == conn {
		s.info.StreamVerified = matched
		s.info.StreamCRC32 = fmt.Sprintf("0x%08X", actualCRC)
	}
	s.mu.Unlock()
	return actualCRC, matched
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetReadBuffer(1024 * 1024)
	}
	rt.ApplyAudioSocketQoS(conn)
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

	// Preempt any previous SDM-Link session cleanly.
	s.udpSess.Store(nil)
	s.mu.Lock()
	oldConn := s.activeConn
	oldPipe := s.activePipe
	s.activeConn = conn
	s.activePipe = nil
	udpPort := s.udpPort
	s.info = SessionInfo{
		Active: true,
		Client: conn.RemoteAddr().String(),
	}
	s.mu.Unlock()
	if oldPipe != nil && oldConn != conn {
		oldPipe.CloseAbort()
	}
	if oldConn != nil && oldConn != conn {
		_ = oldConn.Close()
	}

	var pipe openALSAPipe
	defer func() {
		s.udpSess.Store(nil)
		s.mu.Lock()
		wasCurrent := s.activeConn == conn
		if wasCurrent {
			s.activeConn = nil
			s.activePipe = nil
			s.info = SessionInfo{}
		}
		s.mu.Unlock()

		if ctx.Err() != nil || !wasCurrent {
			pipe.closeAbort()
			if wasCurrent {
				s.backend.StopSDMLinkStream()
			}
		} else {
			// Signal clean EOF on pipe writer so Player finishes tail frames and enters warm DAC Clock-Hold!
			pipe.closeEOF()
		}
	}()

	// Multi-segment loop handles seamless In-Band Reconfiguration ("SDMR") without dropping the TCP/UDP session!
	curHdr := hdr
	for {
		if ctx.Err() != nil {
			return
		}
		alsaFmt, fmtErr := WireFormatToALSA(curHdr.Format)
		if fmtErr != nil {
			_ = WriteAck(conn, AckPacket{StatusFlags: AckRejected})
			return
		}
		isDSD := (curHdr.Flags&FlagDSD) != 0 || alsaFmt == player.FmtDSDU32BE || alsaFmt == player.FmtDSDU32LE
		isDoP := !isDSD && (curHdr.Flags&FlagDoP) != 0 && alsaFmt == player.FmtS32LE
		checkCRC := (curHdr.Flags & FlagCRC32) != 0
		wantUDPIso := (curHdr.Flags & FlagUDPIso) != 0

		transportMode := "tcp"
		tag := "TCP"
		if wantUDPIso {
			transportMode = "udp-iso"
			tag = "UDP-ISO"
		}

		title := curHdr.StreamName
		if title == "" {
			title = "SDM-Link (" + conn.RemoteAddr().String() + ")"
		}
		khz := fmt.Sprintf("%.1f kHz", float64(curHdr.SampleRate)/1000.0)
		if curHdr.SampleRate%1000 == 0 {
			khz = fmt.Sprintf("%d kHz", curHdr.SampleRate/1000)
		}
		inputPath := fmt.Sprintf("SDM-Link [%s] · %s (%s)", tag, player.FormatName(alsaFmt), khz)
		if isDSD {
			inputPath = fmt.Sprintf("SDM-Link [%s] · Raw DSD %s (%s/fr)", tag, player.FormatName(alsaFmt), khz)
		} else if isDoP {
			inputPath = fmt.Sprintf("SDM-Link [%s] · DoP %s (%s)", tag, player.FormatName(alsaFmt), khz)
		}

		// True Gapless check: if ALSA pipe is already open with identical hardware parameters, keep DAC clock locked!
		gaplessReused := false
		if pipe.rp != nil &&
			pipe.alsaFmt == alsaFmt &&
			pipe.channels == int(curHdr.Channels) &&
			pipe.sampleRate == curHdr.SampleRate &&
			pipe.isDSD == isDSD &&
			pipe.isDoP == isDoP {
			gaplessReused = true
			pipe.streamName = curHdr.StreamName
		} else {
			isSameTrackSwitch := pipe.streamName != "" && curHdr.StreamName != "" && pipe.streamName == curHdr.StreamName
			if isSameTrackSwitch {
				// Live DSP rate/mode switch on the currently playing track: discard stale audio in the 4 MiB ring immediately!
				pipe.closeAbort()
			} else {
				pipe.closeEOFAndWait(ctx, 450*time.Millisecond, func() bool { return !s.isCurrentConn(conn) })
			}
			var rp *sdmRingPipe
			isReusable := false
			if s.reusablePipe != nil && s.reusablePipe.TryClaimReusable() {
				rp = s.reusablePipe
				isReusable = true
			} else {
				rp = newSDMRingPipe(sdmPipeRingBytes)
			}
			var reader io.Reader = rp
			if isReusable {
				reader = newReusablePipeReader(rp)
			}
			var startErr error
			if dopStarter, ok := s.backend.(DoPStreamStarter); ok {
				startErr = dopStarter.StartSDMLinkStreamWithDoP(title, inputPath, reader, alsaFmt, int(curHdr.Channels), int(curHdr.SampleRate), isDSD, isDoP)
			} else {
				startErr = s.backend.StartSDMLinkStream(title, inputPath, reader, alsaFmt, int(curHdr.Channels), int(curHdr.SampleRate), isDSD)
			}
			if startErr != nil {
				rp.CloseAbort()
				if isReusable {
					rp.ReleaseReusable()
				}
				s.logger.Error("SDM-Link start ALSA failed", "err", startErr)
				_ = WriteAck(conn, AckPacket{StatusFlags: AckRejected})
				return
			}
			pipe = openALSAPipe{
				rp:         rp,
				alsaFmt:    alsaFmt,
				channels:   int(curHdr.Channels),
				sampleRate: curHdr.SampleRate,
				isDSD:      isDSD,
				isDoP:      isDoP,
				streamName: curHdr.StreamName,
			}
		}

		s.mu.Lock()
		if s.activeConn == conn {
			s.activePipe = pipe.rp
			s.info.Transport = transportMode
			s.info.ClockHold = false
			s.info.StreamName = curHdr.StreamName
			s.info.Format = player.FormatName(alsaFmt)
			s.info.SampleRate = int(curHdr.SampleRate)
			s.info.IsDSD = isDSD || isDoP
			s.info.Segments++
		}
		s.mu.Unlock()

		var (
			nextHdr SessionHeader
			hasNext bool
		)
		if wantUDPIso {
			nextHdr, hasNext = s.serveUDPIsoSegment(ctx, conn, br, pipe.rp, curHdr, alsaFmt, isDSD, isDoP, checkCRC, gaplessReused, uint16(udpPort), title)
		} else {
			nextHdr, hasNext = s.serveTCPSegment(ctx, conn, br, pipe.rp, curHdr, alsaFmt, isDSD, isDoP, checkCRC, gaplessReused, title)
		}

		// Accumulate finished UDP segment counters into persistent SessionInfo before moving to next segment.
		if us := s.udpSess.Swap(nil); us != nil {
			_, retrans, subst := us.ring.Stats()
			s.mu.Lock()
			if s.activeConn == conn {
				s.info.Packets += us.packets.Load()
				s.info.Retransmits += retrans
				s.info.Substituted += subst
				s.info.CRCErrors += us.crcErrs.Load()
			}
			s.mu.Unlock()
		}

		if !hasNext {
			return
		}
		curHdr = nextHdr
	}
}

func (s *Server) serveTCPSegment(
	ctx context.Context,
	conn net.Conn,
	br *bufio.Reader,
	pw *sdmRingPipe,
	hdr SessionHeader,
	alsaFmt uint32,
	isDSD, isDoP, checkCRC, gaplessReused bool,
	title string,
) (SessionHeader, bool) {
	ackFlags := AckOK
	if gaplessReused {
		ackFlags |= AckGapless
	}
	if (hdr.Flags & FlagStreamCRC) != 0 {
		ackFlags |= AckStreamCRC
	}
	if err := WriteAck(conn, AckPacket{AckSeq: 0, BufferFillPermille: 0, StatusFlags: ackFlags}); err != nil {
		return SessionHeader{}, false
	}

	s.logger.Info("SDM-Link TCP segment active",
		"remote", conn.RemoteAddr().String(),
		"name", title,
		"format", player.FormatName(alsaFmt),
		"alsa_rate", hdr.SampleRate,
		"gapless_reused", gaplessReused,
	)

	holdMs := hdr.EffectiveClockHoldMs()
	if holdMs <= 0 {
		holdMs = DefaultClockHoldMs
	}
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	silenceChunk := makeSilenceChunk(frameBytes, int(hdr.Channels), int(hdr.SampleRate), isDSD, isDoP)

	buf := s.tcpPayloadArena[:]
	var (
		segCRC   uint32
		segBytes uint64
	)
	for {
		if ctx.Err() != nil {
			return SessionHeader{}, false
		}
		_ = conn.SetReadDeadline(time.Time{})
		ph, err := ReadPacketHeader(br)
		if err != nil {
			return SessionHeader{}, false
		}

		if ph.PayloadLen == 0 {
			switch ph.CRC32 {
			case CtrlMagicVerify:
				var crcRaw [4]byte
				if _, rErr := io.ReadFull(br, crcRaw[:]); rErr != nil {
					return SessionHeader{}, false
				}
				expectedCRC := binary.BigEndian.Uint32(crcRaw[:])
				dmaCRC, matched := s.verifySegmentCRC(conn, expectedCRC, segCRC, segBytes, 0)
				segCRC = 0
				segBytes = 0
				var okFlag uint16
				if matched {
					okFlag = 1
				}
				_ = WriteAck(conn, AckPacket{
					AckSeq:             dmaCRC,
					BufferFillPermille: okFlag,
					StatusFlags:        AckOK | AckVerified,
				})
				continue

			case CtrlMagicReconfig:
				nextHdr, readErr := ReadSessionHeader(br)
				if readErr != nil {
					return SessionHeader{}, false
				}
				return nextHdr, true

			case CtrlMagicHold:
				// Clock-Hold loop: feed clickless 0x69/0x05·FA/0x00 silence every 10ms (capped at ~175ms in sdmRingPipe)
				// until next TCP frame arrives or holdMs expires.
				s.setClockHoldState(conn, true)
				_ = WriteAck(conn, AckPacket{AckSeq: ph.Seq, StatusFlags: AckOK})
				maxPipeHoldBytes := len(silenceChunk) * 7 // ~175ms ceiling in sdmRingPipe
				deadline := time.Now().Add(time.Duration(holdMs) * time.Millisecond)
				for time.Now().Before(deadline) {
					_ = conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
					_, peekErr := br.Peek(1)
					if peekErr == nil {
						_ = conn.SetReadDeadline(time.Time{})
						s.setClockHoldState(conn, false)
						break
					}
					var ne net.Error
					if !errors.As(peekErr, &ne) || !ne.Timeout() {
						return SessionHeader{}, false
					}
					fill, _ := s.backend.SDMLinkBufferFillPermille()
					if fill < 700 && pw.BufferedBytes() < maxPipeHoldBytes {
						if _, wErr := pw.Write(silenceChunk); wErr != nil {
							return SessionHeader{}, false
						}
					}
				}
				if time.Now().After(deadline) {
					return SessionHeader{}, false
				}
				continue

			default: // CtrlMagicEOS
				return SessionHeader{}, false
			}
		}

		if cap(buf) < int(ph.PayloadLen) {
			buf = make([]byte, ph.PayloadLen)
		}
		payload := buf[:ph.PayloadLen]
		if _, err := io.ReadFull(br, payload); err != nil {
			return SessionHeader{}, false
		}

		if checkCRC && crc32.ChecksumIEEE(payload) != ph.CRC32 {
			s.mu.Lock()
			s.info.CRCErrors++
			s.mu.Unlock()
			continue
		}

		if _, err := pw.Write(payload); err != nil {
			return SessionHeader{}, false
		}
		segCRC = crc32.Update(segCRC, crc32.IEEETable, payload)
		segBytes += uint64(len(payload))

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
			return SessionHeader{}, false
		}
	}
}

func (s *Server) serveUDPIsoSegment(
	ctx context.Context,
	conn net.Conn,
	br *bufio.Reader,
	pw *sdmRingPipe,
	hdr SessionHeader,
	alsaFmt uint32,
	isDSD, isDoP, checkCRC, gaplessReused bool,
	udpPort uint16,
	title string,
) (SessionHeader, bool) {
	sessID := s.allocSessionID()
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	ring := s.reusableRing
	ring.ResetForStreamMode(isDSD, isDoP, int(hdr.Channels), OptimalUDPPayloadBytes(frameBytes), int(hdr.SampleRate), frameBytes)

	us := &activeUDPSession{
		id:       sessID,
		checkCRC: checkCRC,
		ring:     ring,
	}
	s.udpSess.Store(us)

	var writeMu sync.Mutex
	sendCtrlAck := func(ack AckPacket) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteAck(conn, ack)
	}

	ackFlags := AckOK | AckUDPIso
	if gaplessReused {
		ackFlags |= AckGapless
	}
	wantStreamCRC := (hdr.Flags & FlagStreamCRC) != 0
	if wantStreamCRC {
		ackFlags |= AckStreamCRC
	}
	if err := sendCtrlAck(AckPacket{
		AckSeq:             EncodeHandshakeUDP(sessID, udpPort),
		BufferFillPermille: 0,
		StatusFlags:        ackFlags,
	}); err != nil {
		return SessionHeader{}, false
	}

	s.logger.Info("SDM-Link Isochronous UDP segment active",
		"remote", conn.RemoteAddr().String(),
		"session_id", sessID,
		"udp_port", udpPort,
		"name", title,
		"format", player.FormatName(alsaFmt),
		"alsa_rate", hdr.SampleRate,
		"gapless_reused", gaplessReused,
		"clock_hold_ms", hdr.EffectiveClockHoldMs(),
	)

	segCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		reconfigMu  sync.Mutex
		reconfigHdr SessionHeader
		hasReconfig bool
		holding     atomic.Bool
		holdUntilNs atomic.Int64
	)

	type udpVerifyReq struct {
		expectedCRC uint32
		replyCh     chan AckPacket
	}
	verifyCh := make(chan udpVerifyReq, 1)

	holdDurMs := hdr.EffectiveClockHoldMs()
	silenceChunk := makeSilenceChunk(frameBytes, int(hdr.Channels), int(hdr.SampleRate), isDSD, isDoP)

	unblockPipeOnCtrlDrop := func() {
		if ctx.Err() != nil || !s.isCurrentConn(conn) {
			pw.CloseAbort()
		} else {
			pw.CloseEOF()
		}
	}

	// TCP control watcher handles SDMV (E2E CRC32), SDMH (Clock-Hold), SDMR (In-Band Reconfig), and EOS!
	go func() {
		for {
			ph, err := ReadPacketHeader(br)
			if err != nil {
				time.Sleep(15 * time.Millisecond)
				ring.MarkEOS()
				unblockPipeOnCtrlDrop()
				cancel()
				return
			}
			if ph.PayloadLen != 0 {
				continue
			}

			switch ph.CRC32 {
			case CtrlMagicVerify:
				var crcRaw [4]byte
				if _, rErr := io.ReadFull(br, crcRaw[:]); rErr != nil {
					ring.MarkEOS()
					unblockPipeOnCtrlDrop()
					cancel()
					return
				}
				expectedCRC := binary.BigEndian.Uint32(crcRaw[:])
				waitForUDPTail(ring, ph.Seq, 80*time.Millisecond)
				req := udpVerifyReq{
					expectedCRC: expectedCRC,
					replyCh:     make(chan AckPacket, 1),
				}
				select {
				case verifyCh <- req:
					ring.wake()
					select {
					case ack := <-req.replyCh:
						_ = sendCtrlAck(ack)
					case <-segCtx.Done():
						return
					}
				case <-segCtx.Done():
					return
				}
				continue

			case CtrlMagicHold:
				ms := holdDurMs
				if ms <= 0 {
					ms = DefaultClockHoldMs
				}
				holdUntilNs.Store(time.Now().Add(time.Duration(ms) * time.Millisecond).UnixNano())
				holding.Store(true)
				s.setClockHoldState(conn, true)
				ring.wake()
				continue

			case CtrlMagicReconfig:
				nextHdr, readErr := ReadSessionHeader(br)
				if readErr != nil {
					ring.MarkEOS()
					unblockPipeOnCtrlDrop()
					cancel()
					return
				}
				reconfigMu.Lock()
				reconfigHdr = nextHdr
				hasReconfig = true
				reconfigMu.Unlock()

				sameTrackParamChange := hdr.StreamName != "" && nextHdr.StreamName == hdr.StreamName &&
					(nextHdr.SampleRate != hdr.SampleRate ||
						nextHdr.Format != hdr.Format ||
						nextHdr.Channels != hdr.Channels ||
						(nextHdr.Flags&(FlagDSD|FlagDoP)) != (hdr.Flags&(FlagDSD|FlagDoP)))

				holding.Store(false)
				s.setClockHoldState(conn, false)
				if sameTrackParamChange {
					pw.CloseAbort()
					cancel()
					return
				}
				waitForUDPTail(ring, ph.Seq, 60*time.Millisecond)
				ring.Push(ph.Seq, UDPFlagEOS, nil)
				return

			default: // CtrlMagicEOS
				holding.Store(false)
				s.setClockHoldState(conn, false)
				waitForUDPTail(ring, ph.Seq, 60*time.Millisecond)
				ring.Push(ph.Seq, UDPFlagEOS, nil)
				return
			}
		}
	}()

	beaconTicker := time.NewTicker(50 * time.Millisecond)
	defer beaconTicker.Stop()

	drainTicker := time.NewTicker(5 * time.Millisecond)
	defer drainTicker.Stop()

	lastAudioAt := time.Now()
	lastHoldWrite := time.Time{}
	var (
		batchBuf [65536]byte // coalesce up to 48 UDP datagrams (8,064 stereo DSD frames) per lock/write!
		segCRC   uint32
		segBytes uint64
	)

	var smoothedFill float64 = -1
	effectiveFillPermille := func() (uint16, bool) {
		fill, xrun := s.backend.SDMLinkBufferFillPermille()
		// Account smoothly for bytes queued in the 4 MiB decoupled pipe:
		// - During PREPARED pre-start (fill == 0), map pipe occupancy onto 0..500‰ of a nominal 240 ms ALSA buffer.
		// - During RUNNING burst absorption (fill > 0), map pipe occupancy smoothly onto the remaining (fill..1000‰) headroom.
		if pipeBytes := pw.BufferedBytes(); pipeBytes > 0 && frameBytes > 0 && hdr.SampleRate > 0 {
			if fill == 0 {
				nomBufBytes := (int(hdr.SampleRate) * frameBytes * 240) / 1000
				if nomBufBytes > 0 {
					pre := (pipeBytes * 1000) / nomBufBytes
					if pre > 500 {
						pre = 500
					}
					fill = uint16(pre)
				}
			} else if fill < 1000 {
				headroom := 1000 - int(fill)
				extra := (pipeBytes * headroom) / (sdmPipeRingBytes / 2)
				if extra > headroom {
					extra = headroom
				}
				fill = uint16(int(fill) + extra)
			}
		}
		// EMA low-pass filter (alpha = 0.30) removes discrete ALSA period pointer steps so sender PI-PLL never hunts!
		if smoothedFill < 0 || xrun {
			smoothedFill = float64(fill)
		} else {
			smoothedFill += 0.30 * (float64(fill) - smoothedFill)
		}
		out := uint16(smoothedFill + 0.5)
		if out > 1000 {
			out = 1000
		}
		return out, xrun
	}

	for {
		select {
		case <-segCtx.Done():
			reconfigMu.Lock()
			nh, ok := reconfigHdr, hasReconfig
			reconfigMu.Unlock()
			return nh, ok

		case <-beaconTicker.C:
			reconfigMu.Lock()
			reconfiguring := hasReconfig
			reconfigMu.Unlock()
			if reconfiguring {
				// Suppress late periodic SACK beacons once In-Band SDMR has arrived on TCP so
				// the next segment's Handshake SACK is never preceded by a stale beacon.
				break
			}
			lastSeq, _, _ := ring.Stats()
			fill, xrun := effectiveFillPermille()
			flags := AckOK | AckUDPIso
			if xrun {
				flags |= AckXRUN
			}
			if err := sendCtrlAck(AckPacket{
				AckSeq:             uint32(lastSeq),
				BufferFillPermille: fill,
				StatusFlags:        flags,
			}); err != nil {
				return SessionHeader{}, false
			}

		case <-ring.notifyCh:
		case <-drainTicker.C:
		}

		wroteRealAudio := false
		for {
			n, nackSeq, nackCnt, done := ring.PopBatch(batchBuf[:])
			if nackCnt > 0 {
				_ = sendCtrlAck(AckPacket{
					AckSeq:             nackSeq,
					BufferFillPermille: nackCnt,
					StatusFlags:        AckNACK | AckUDPIso,
				})
			}
			if n > 0 {
				if _, err := pw.Write(batchBuf[:n]); err != nil {
					reconfigMu.Lock()
					nh, ok := reconfigHdr, hasReconfig
					reconfigMu.Unlock()
					return nh, ok
				}
				segCRC = crc32.Update(segCRC, crc32.IEEETable, batchBuf[:n])
				segBytes += uint64(n)
				wroteRealAudio = true
				lastAudioAt = time.Now()
				if holding.Swap(false) {
					s.setClockHoldState(conn, false)
				}
				if holdDurMs > 0 {
					holdUntilNs.Store(lastAudioAt.Add(time.Duration(holdDurMs) * time.Millisecond).UnixNano())
				}
			}
			if done {
				reconfigMu.Lock()
				nh, ok := reconfigHdr, hasReconfig
				reconfigMu.Unlock()
				return nh, ok
			}
			if n == 0 {
				break
			}
		}

		// Fulfill any pending E2E StreamCRC32 verification request once reorder ring is drained into pipe.
		if ring.BufferedCount() == 0 {
			select {
			case req := <-verifyCh:
				_, _, subst := ring.Stats()
				dmaCRC, matched := s.verifySegmentCRC(conn, req.expectedCRC, segCRC, segBytes, subst)
				segCRC = 0
				segBytes = 0
				var okFlag uint16
				if matched {
					okFlag = 1
				}
				req.replyCh <- AckPacket{
					AckSeq:             dmaCRC,
					BufferFillPermille: okFlag,
					StatusFlags:        AckOK | AckUDPIso | AckVerified,
				}
			default:
			}
		}

		// Clock-Hold zero-DC silence injection: keeps DAC PLL locked during explicit SDMH pause
		// (or critical ALSA starvation when E2E StreamCRC32 bit-exact proof is not active).
		if !wroteRealAudio {
			now := time.Now()
			isExplicitHold := holding.Load()
			isAutoHold := !wantStreamCRC && holdDurMs > 0 && now.Sub(lastAudioAt) >= 40*time.Millisecond && holdUntilNs.Load() > 0
			if isExplicitHold || isAutoHold {
				until := holdUntilNs.Load()
				if until > 0 && now.UnixNano() > until {
					if isExplicitHold {
						return SessionHeader{}, false
					}
				} else if now.Sub(lastHoldWrite) >= 10*time.Millisecond {
					fill, _ := s.backend.SDMLinkBufferFillPermille()
					maxFill := uint16(700)
					maxPipeHoldBytes := len(silenceChunk) * 7 // ~175ms ceiling in sdmRingPipe
					if !isExplicitHold {
						maxFill = 150
						maxPipeHoldBytes = len(silenceChunk) * 2
					}
					if fill < maxFill && pw.BufferedBytes() < maxPipeHoldBytes {
						if _, err := pw.Write(silenceChunk); err != nil {
							return SessionHeader{}, false
						}
						lastHoldWrite = now
					}
				}
			}
		}
	}
}

func waitForUDPTail(ring *udpReorderRing, targetEOSSeq uint32, maxWait time.Duration) {
	if targetEOSSeq <= 1 {
		return
	}
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		gotSeq, _, _ := ring.Stats()
		if gotSeq+1 >= uint64(targetEOSSeq) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// makeSilenceChunk builds ~25ms of even-frame-aligned clickless silence (0x69 for Native DSD,
// alternating 0x05696900 / 0xFA696900 for DoP, 0x00 for PCM) so 10-15ms Clock-Hold ticks easily
// outpace DSD512/DSD1024 consumption without underruns or DoP marker phase inversions during SDMH pause.
func makeSilenceChunk(frameBytes, channels, sampleRate int, isDSD, isDoP bool) []byte {
	if frameBytes <= 0 {
		frameBytes = 8
	}
	frames := sampleRate / 40 // ~25ms (e.g. 17,640 frames at DSD512)
	if frames < 168 {
		frames = 168
	}
	if frames > 32768 {
		frames = 32768
	}
	if frames%2 != 0 {
		frames++
	}
	buf := make([]byte, frames*frameBytes)
	if isDSD {
		for i := range buf {
			buf[i] = 0x69
		}
	} else if isDoP && channels > 0 && frameBytes == channels*4 {
		off := 0
		for f := 0; f < frames; f++ {
			marker := byte(0x05)
			if f&1 == 1 {
				marker = 0xFA
			}
			for ch := 0; ch < channels; ch++ {
				buf[off+0] = 0x00
				buf[off+1] = 0x69
				buf[off+2] = 0x69
				buf[off+3] = marker
				off += 4
			}
		}
	}
	return buf
}
