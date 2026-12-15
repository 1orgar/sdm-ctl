package airplay

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
)

// SessionMetadata holds live track metadata pushed by an AirPlay sender.
type SessionMetadata struct {
	Active bool   `json:"active"`
	Client string `json:"client,omitempty"`
	Codec  string `json:"codec,omitempty"` // "ALAC" or "PCM"
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	Album  string `json:"album,omitempty"`
}

// Backend bridges the built-in AirPlay 1 (RAOP) server to the control plane & ALSA engine.
type Backend interface {
	// AirPlayAllowed returns nil if incoming AirPlay sessions are permitted by InputMode.
	AirPlayAllowed() error
	// StartAirPlayPCM stops any active UPnP stream and streams S16_LE 44.1 kHz stereo PCM directly to ALSA.
	StartAirPlayPCM(ctx context.Context, codec string, pcmReader io.Reader) error
	// StopAirPlayPCM stops the active AirPlay ALSA stream cleanly.
	StopAirPlayPCM()
	// FlushAirPlayALSA drops buffered ALSA audio immediately on RTSP FLUSH.
	FlushAirPlayALSA()
	// SetAirPlayVolume applies normalized 0..100 volume (ignored when Bit-Perfect Lock is ON).
	SetAirPlayVolume(pct int, muted bool)
}

// Server is a pure-Go AirPlay 1 (RAOP) RTSP/RTP receiver.
type Server struct {
	listenAddr string
	mac        [6]byte
	backend    Backend
	logger     *slog.Logger

	ln net.Listener

	mu          sync.Mutex
	running     bool
	listenPort  int
	activeSess  *rtspSession
	meta        SessionMetadata
}

// NewServer constructs a built-in AirPlay 1 (RAOP) server.
func NewServer(listenAddr string, mac [6]byte, backend Backend, logger *slog.Logger) *Server {
	if listenAddr == "" {
		listenAddr = ":5000"
	}
	return &Server{
		listenAddr: listenAddr,
		mac:        mac,
		backend:    backend,
		logger:     logger,
	}
}

// StatusString returns a compact status string for API/UI telemetry.
func (s *Server) StatusString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return "stopped"
	}
	if s.meta.Active {
		return fmt.Sprintf("streaming :%d", s.listenPort)
	}
	return fmt.Sprintf("built-in :%d", s.listenPort)
}

// Metadata returns current AirPlay session state and track metadata.
func (s *Server) Metadata() SessionMetadata {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

// Port returns the actual TCP port the RTSP server is listening on.
func (s *Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listenPort
}

// DisconnectActiveSession forcibly closes the current AirPlay session (used when UPnP takes over or Release is clicked).
func (s *Server) DisconnectActiveSession() {
	s.mu.Lock()
	sess := s.activeSess
	s.activeSess = nil
	s.meta = SessionMetadata{}
	s.mu.Unlock()

	if sess != nil {
		sess.close()
	}
}

// Start binds TCP :5000 and accepts AirPlay RTSP connections until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("airplay listen %s: %w", s.listenAddr, err)
	}
	port := 5000
	if ta, ok := ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
		port = ta.Port
	}

	s.mu.Lock()
	s.ln = ln
	s.running = true
	s.listenPort = port
	s.mu.Unlock()

	s.logger.Info("built-in AirPlay 1 (RAOP) listening", "addr", ln.Addr().String())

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

type rtspSession struct {
	srv        *Server
	conn       net.Conn
	id         string
	clientName string
	codec      string // "alac" or "pcm"
	aesKey     []byte
	aesIV      []byte

	mu       sync.Mutex
	receiver *rtpReceiver
	closed   bool
}

func (sess *rtspSession) close() {
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	rcv := sess.receiver
	sess.receiver = nil
	sess.mu.Unlock()

	if rcv != nil {
		rcv.Close()
	}
	_ = sess.conn.Close()
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	sess := &rtspSession{
		srv:  s,
		conn: conn,
		id:   randomSessionID(),
	}
	defer func() {
		s.clearSession(sess)
		sess.close()
	}()

	br := bufio.NewReaderSize(conn, 16384)
	for {
		if ctx.Err() != nil {
			return
		}
		req, err := readRTSPRequest(br)
		if err != nil {
			return
		}

		if ua := req.headers["user-agent"]; ua != "" && sess.clientName == "" {
			sess.clientName = ua
		}

		respHeaders := map[string]string{
			"Server": "AirTunes/130.14",
		}
		if cseq, ok := req.headers["cseq"]; ok {
			respHeaders["CSeq"] = cseq
		}
		if chal := req.headers["apple-challenge"]; chal != "" {
			if localTCP, ok := conn.LocalAddr().(*net.TCPAddr); ok {
				if signed, err := SignChallenge(chal, localTCP.IP, s.mac); err == nil {
					respHeaders["Apple-Response"] = signed
				}
			}
		}

		switch req.method {
		case "OPTIONS":
			respHeaders["Public"] = "ANNOUNCE, SETUP, RECORD, PAUSE, FLUSH, TEARDOWN, OPTIONS, GET_PARAMETER, SET_PARAMETER"
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "ANNOUNCE":
			if err := s.backend.AirPlayAllowed(); err != nil {
				s.logger.Info("rejected AirPlay ANNOUNCE (Input Mode locked)", "reason", err)
				writeRTSPResponse(conn, 453, "Not Enough Bandwidth", respHeaders, nil)
				return
			}
			if err := sess.parseSDP(string(req.body)); err != nil {
				s.logger.Warn("AirPlay ANNOUNCE SDP error", "err", err)
				writeRTSPResponse(conn, 400, "Bad Request", respHeaders, nil)
				return
			}
			// Take ownership as the single active AirPlay session.
			s.setActiveSession(sess)
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "SETUP":
			if err := s.backend.AirPlayAllowed(); err != nil {
				writeRTSPResponse(conn, 453, "Not Enough Bandwidth", respHeaders, nil)
				return
			}
			clientControl, clientTiming := parseTransportPorts(req.headers["transport"])
			var clientIP net.IP
			if ra, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
				clientIP = ra.IP
			}
			rcv, err := newRTPReceiver(s.logger, clientIP, clientControl, clientTiming, sess.codec, sess.aesKey, sess.aesIV)
			if err != nil {
				s.logger.Error("AirPlay SETUP UDP bind failed", "err", err)
				writeRTSPResponse(conn, 500, "Internal Server Error", respHeaders, nil)
				return
			}
			sess.mu.Lock()
			if sess.receiver != nil {
				sess.receiver.Close()
			}
			sess.receiver = rcv
			sess.mu.Unlock()

			respHeaders["Session"] = sess.id
			respHeaders["Transport"] = fmt.Sprintf(
				"RTP/AVP/UDP;unicast;mode=record;server_port=%d;control_port=%d;timing_port=%d",
				rcv.ServerPort(), rcv.ControlPort(), rcv.TimingPort(),
			)
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "RECORD":
			sess.mu.Lock()
			rcv := sess.receiver
			sess.mu.Unlock()
			if rcv == nil {
				writeRTSPResponse(conn, 455, "Method Not Valid in This State", respHeaders, nil)
				continue
			}

			s.mu.Lock()
			codecLabel := "ALAC"
			if sess.codec == "pcm" {
				codecLabel = "PCM"
			}
			s.meta = SessionMetadata{
				Active: true,
				Client: sess.clientName,
				Codec:  codecLabel,
			}
			s.mu.Unlock()

			rcv.Start(ctx)
			if err := s.backend.StartAirPlayPCM(ctx, codecLabel, rcv.PCMReader()); err != nil {
				s.logger.Error("AirPlay StartAirPlayPCM failed", "err", err)
				writeRTSPResponse(conn, 500, "Internal Server Error", respHeaders, nil)
				continue
			}

			respHeaders["Audio-Latency"] = "11025"
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "SET_PARAMETER":
			ct := strings.ToLower(req.headers["content-type"])
			switch {
			case strings.Contains(ct, "text/parameters"):
				s.handleTextParameters(string(req.body))
			case strings.Contains(ct, "x-dmap-tagged"):
				title, artist, album := ParseDMAPMetadata(req.body)
				if title != "" || artist != "" || album != "" {
					s.mu.Lock()
					if title != "" {
						s.meta.Title = title
					}
					if artist != "" {
						s.meta.Artist = artist
					}
					if album != "" {
						s.meta.Album = album
					}
					s.mu.Unlock()
				}
			}
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "GET_PARAMETER":
			body := []byte("volume: 0.000000\r\n")
			respHeaders["Content-Type"] = "text/parameters"
			writeRTSPResponse(conn, 200, "OK", respHeaders, body)

		case "FLUSH":
			flushSeq, hasSeq := parseRTPInfoSeq(req.headers["rtp-info"])
			sess.mu.Lock()
			rcv := sess.receiver
			sess.mu.Unlock()
			if rcv != nil {
				rcv.Flush(flushSeq, hasSeq)
			}
			s.backend.FlushAirPlayALSA()
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "PAUSE":
			s.backend.FlushAirPlayALSA()
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)

		case "TEARDOWN":
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)
			return

		default:
			writeRTSPResponse(conn, 200, "OK", respHeaders, nil)
		}
	}
}

func (s *Server) setActiveSession(sess *rtspSession) {
	s.mu.Lock()
	old := s.activeSess
	s.activeSess = sess
	s.mu.Unlock()

	if old != nil && old != sess {
		old.close()
	}
}

func (s *Server) clearSession(sess *rtspSession) {
	s.mu.Lock()
	wasActive := s.activeSess == sess
	if wasActive {
		s.activeSess = nil
		s.meta = SessionMetadata{}
	}
	s.mu.Unlock()

	if wasActive {
		s.backend.StopAirPlayPCM()
	}
}

func (s *Server) handleTextParameters(body string) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), "volume:") {
			raw := strings.TrimSpace(line[len("volume:"):])
			db, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				continue
			}
			// AirPlay volume: -144.0 = mute; -30.0..0.0 dB = 0..100%.
			if db <= -140.0 {
				s.backend.SetAirPlayVolume(0, true)
				continue
			}
			pct := int(math.Round(((db + 30.0) / 30.0) * 100.0))
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			s.backend.SetAirPlayVolume(pct, false)
		}
	}
}

func (sess *rtspSession) parseSDP(sdp string) error {
	sess.codec = "alac"
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "a=rtpmap:"):
			lower := strings.ToLower(line)
			if strings.Contains(lower, "l16/") {
				sess.codec = "pcm"
			} else if strings.Contains(lower, "applelossless") {
				sess.codec = "alac"
			}
		case strings.HasPrefix(line, "a=rsaaeskey:"):
			key, err := DecryptAESKey(strings.TrimPrefix(line, "a=rsaaeskey:"))
			if err != nil {
				return err
			}
			sess.aesKey = key
		case strings.HasPrefix(line, "a=aesiv:"):
			iv, err := DecodeBase64Flexible(strings.TrimPrefix(line, "a=aesiv:"))
			if err != nil {
				return fmt.Errorf("decode aesiv: %w", err)
			}
			sess.aesIV = iv
		}
	}
	return nil
}

type rtspRequest struct {
	method  string
	uri     string
	headers map[string]string
	body    []byte
}

func readRTSPRequest(br *bufio.Reader) (rtspRequest, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return rtspRequest{}, err
	}
	line = strings.TrimRight(line, "\r\n")
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return rtspRequest{}, fmt.Errorf("malformed RTSP request line: %q", line)
	}
	req := rtspRequest{
		method:  strings.ToUpper(parts[0]),
		uri:     parts[1],
		headers: make(map[string]string),
	}

	for {
		hline, err := br.ReadString('\n')
		if err != nil {
			return req, err
		}
		hline = strings.TrimRight(hline, "\r\n")
		if hline == "" {
			break
		}
		if idx := strings.IndexByte(hline, ':'); idx > 0 {
			k := strings.ToLower(strings.TrimSpace(hline[:idx]))
			v := strings.TrimSpace(hline[idx+1:])
			req.headers[k] = v
		}
	}

	if clStr, ok := req.headers["content-length"]; ok {
		if cl, err := strconv.Atoi(clStr); err == nil && cl > 0 && cl <= 1<<20 {
			req.body = make([]byte, cl)
			if _, err := io.ReadFull(br, req.body); err != nil {
				return req, err
			}
		}
	}
	return req, nil
}

func writeRTSPResponse(w io.Writer, code int, reason string, headers map[string]string, body []byte) {
	var b strings.Builder
	fmt.Fprintf(&b, "RTSP/1.0 %d %s\r\n", code, reason)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	if len(body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	_, _ = w.Write([]byte(b.String()))
	if len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func parseTransportPorts(hdr string) (controlPort, timingPort int) {
	for _, part := range strings.Split(hdr, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "control_port=") {
			controlPort, _ = strconv.Atoi(strings.TrimPrefix(part, "control_port="))
		} else if strings.HasPrefix(part, "timing_port=") {
			timingPort, _ = strconv.Atoi(strings.TrimPrefix(part, "timing_port="))
		}
	}
	return controlPort, timingPort
}

func parseRTPInfoSeq(hdr string) (uint16, bool) {
	for _, part := range strings.Split(hdr, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "seq=") {
			if v, err := strconv.Atoi(strings.TrimPrefix(part, "seq=")); err == nil {
				return uint16(v), true
			}
		}
	}
	return 0, false
}

func randomSessionID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// PrimaryMAC returns the first non-loopback interface's 6-byte MAC address (or a stable fallback).
func PrimaryMAC() [6]byte {
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 || len(iface.HardwareAddr) < 6 {
				continue
			}
			var mac [6]byte
			copy(mac[:], iface.HardwareAddr[:6])
			return mac
		}
	}
	return [6]byte{0x02, 0x53, 0x44, 0x4D, 0x00, 0x01}
}
