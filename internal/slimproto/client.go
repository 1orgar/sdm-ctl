package slimproto

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/rt"
)

// Backend bridges the built-in SlimProto (Music Assistant / Lyrion LMS) client to the control plane & ALSA engine.
type Backend interface {
	SlimProtoAllowed() error
	SlimProtoCapabilities() (friendlyName string, maxSampleRate int, supportsDSD bool)
	StartSlimProtoContainer(title string, rc io.ReadCloser, contentType string, contentLen int64, onEnd func(error)) error
	StartSlimProtoRawPCM(title string, r io.Reader, channels, sampleRate, bitDepth int, bigEndian bool, onEnd func(error)) error
	StopSlimProto()
	PauseSlimProto(paused bool)
	SetSlimProtoVolume(pct int, muted bool)
	SlimProtoElapsedMs() uint32
}

// Client is a pure-Go SlimProto (Squeezelite) receiver for Music Assistant and Lyrion Music Server.
type Client struct {
	mac     [6]byte
	uuid    [16]byte
	backend Backend
	logger  *slog.Logger

	startedAt time.Time

	mu           sync.Mutex
	configured   string // explicit host:port (empty = auto UDP discovery)
	connectedTo  string
	serverName   string
	streaming    bool
	conn         net.Conn
	writeMu      sync.Mutex
	streamConn   net.Conn
	bytesRecv    atomic.Uint64
	reconnectCh  chan struct{}
}

// NewClient constructs a built-in SlimProto client.
// serverAddr may be empty (enables automatic UDP :3483 discovery) or "host" / "host:3483".
func NewClient(serverAddr string, mac [6]byte, backend Backend, logger *slog.Logger) *Client {
	h := sha256.Sum256(append([]byte("sdm-ctl-slimproto-"), mac[:]...))
	var uuid [16]byte
	copy(uuid[:], h[:16])

	return &Client{
		mac:         mac,
		uuid:        uuid,
		backend:     backend,
		logger:      logger,
		startedAt:   time.Now(),
		configured:  normalizeServerAddr(serverAddr),
		reconnectCh: make(chan struct{}, 1),
	}
}

func normalizeServerAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return net.JoinHostPort(addr, strconv.Itoa(DefaultPort))
	}
	return addr
}

// ConfiguredServer returns the explicit server address (or "" for auto-discovery).
func (c *Client) ConfiguredServer() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.configured
}

// SetServer updates the target Music Assistant / LMS server address (empty = auto UDP discovery)
// and immediately triggers a reconnect.
func (c *Client) SetServer(addr string) {
	norm := normalizeServerAddr(addr)
	c.mu.Lock()
	c.configured = norm
	conn := c.conn
	c.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	select {
	case c.reconnectCh <- struct{}{}:
	default:
	}
}

// StatusString returns a compact live status string for API/UI telemetry.
func (c *Client) StatusString() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connectedTo != "" {
		label := c.serverName
		if label == "" {
			label = c.connectedTo
		}
		if c.streaming {
			return "playing · " + label
		}
		return "connected · " + label
	}
	if c.configured != "" {
		return "connecting · " + c.configured
	}
	return "discovering :3483"
}

// DisconnectStream stops any active SlimProto audio stream without tearing down the LMS control socket.
func (c *Client) DisconnectStream() {
	c.mu.Lock()
	sc := c.streamConn
	c.streamConn = nil
	c.streaming = false
	c.mu.Unlock()

	if sc != nil {
		_ = sc.Close()
	}
}

// Start runs the discovery + persistent SlimProto TCP session loop until ctx is cancelled.
func (c *Client) Start(ctx context.Context) {
	go c.runLoop(ctx)
}

func (c *Client) runLoop(ctx context.Context) {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}

		c.mu.Lock()
		target := c.configured
		c.mu.Unlock()

		srvName := ""
		if target == "" {
			if disc, ok := DiscoverServer(ctx, 2500*time.Millisecond); ok {
				target = net.JoinHostPort(disc.Host, strconv.Itoa(disc.Port))
				srvName = disc.Name
				c.logger.Info("discovered SlimProto server (Music Assistant / LMS)", "addr", target, "name", srvName)
			}
		}

		if target == "" {
			select {
			case <-ctx.Done():
				return
			case <-c.reconnectCh:
			case <-time.After(5 * time.Second):
			}
			continue
		}

		err := c.runSession(ctx, target, srvName)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.logger.Debug("SlimProto session ended", "target", target, "err", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-c.reconnectCh:
			backoff = 2 * time.Second
		case <-time.After(backoff):
			if backoff < 10*time.Second {
				backoff += 2 * time.Second
			}
		}
	}
}

func (c *Client) runSession(ctx context.Context, target, srvName string) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	rt.ApplyAudioSocketQoS(conn)

	c.mu.Lock()
	c.conn = conn
	c.connectedTo = target
	c.serverName = srvName
	c.mu.Unlock()

	defer func() {
		c.DisconnectStream()
		_ = conn.Close()
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
			c.connectedTo = ""
			c.serverName = ""
		}
		c.mu.Unlock()
	}()

	// Abort blocking reads on ctx cancel.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	name, maxRate, supportsDSD := c.backend.SlimProtoCapabilities()
	helo := BuildHELOPayload(c.mac, c.uuid, name, maxRate, supportsDSD)
	if err := c.sendFrame(conn, "HELO", helo); err != nil {
		return fmt.Errorf("send HELO: %w", err)
	}
	c.logger.Info("SlimProto connected (Music Assistant / LMS)", "server", target, "name", name, "max_rate", maxRate, "dsd", supportsDSD)

	peerIP := ""
	if ra, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		peerIP = ra.IP.String()
	}

	br := bufio.NewReaderSize(conn, 16384)
	for {
		frame, err := ReadServerFrame(br)
		if err != nil {
			return err
		}

		switch frame.Opcode {
		case "strm":
			cmd, err := ParseStrmCommand(frame.Payload)
			if err != nil {
				continue
			}
			c.handleStrm(ctx, conn, peerIP, cmd)

		case "audg":
			audg, err := ParseAudgCommand(frame.Payload)
			if err != nil {
				continue
			}
			c.handleAudg(audg)

		case "setd":
			// Server queries player name (id=0 with len=1) or sets player name.
			if len(frame.Payload) == 1 && frame.Payload[0] == 0 {
				fname, _, _ := c.backend.SlimProtoCapabilities()
				resp := append([]byte{0}, []byte(fname)...)
				_ = c.sendFrame(conn, "SETD", resp)
			}

		case "aude":
			// Audio output enable/disable (spdif, dac). Nothing to block; keep ALSA on-demand.

		case "vers":
			if len(frame.Payload) > 0 {
				c.logger.Debug("SlimProto server version", "version", string(frame.Payload))
			}

		case "serv":
			// Server redirect (4-byte IP + optional sync group). Reconnect on next loop if non-zero.
			if len(frame.Payload) >= 4 {
				ip := net.IPv4(frame.Payload[0], frame.Payload[1], frame.Payload[2], frame.Payload[3])
				if !ip.Equal(net.IPv4zero) {
					c.SetServer(net.JoinHostPort(ip.String(), strconv.Itoa(DefaultPort)))
					return nil
				}
			}
		}
	}
}

func (c *Client) handleStrm(ctx context.Context, ctrlConn net.Conn, peerIP string, cmd StrmCommand) {
	switch cmd.Command {
	case 't':
		// Periodic heartbeat / timestamp query.
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 't'}, cmd.ReplayGain)

	case 'q', 'f':
		// Stop / Flush current stream.
		c.DisconnectStream()
		c.backend.StopSlimProto()
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'f'}, 0)

	case 'p':
		c.backend.PauseSlimProto(true)
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'p'}, 0)

	case 'u':
		c.backend.PauseSlimProto(false)
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'r'}, 0)

	case 's':
		c.handleStartStream(ctx, ctrlConn, peerIP, cmd)
	}
}

func (c *Client) handleStartStream(ctx context.Context, ctrlConn net.Conn, peerIP string, cmd StrmCommand) {
	if err := c.backend.SlimProtoAllowed(); err != nil {
		c.logger.Info("rejected SlimProto stream (Input Mode locked)", "reason", err)
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'n'}, 0)
		return
	}

	c.DisconnectStream()

	host := peerIP
	if cmd.ServerIP != nil && !cmd.ServerIP.Equal(net.IPv4zero) {
		host = cmd.ServerIP.String()
	}
	port := int(cmd.ServerPort)
	if port == 0 {
		port = 9000
	}
	streamAddr := net.JoinHostPort(host, strconv.Itoa(port))

	dialer := &net.Dialer{Timeout: 8 * time.Second}
	sc, err := dialer.DialContext(ctx, "tcp", streamAddr)
	if err != nil {
		c.logger.Warn("SlimProto audio stream dial failed", "addr", streamAddr, "err", err)
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'n'}, 0)
		return
	}
	rt.ApplyAudioSocketQoS(sc)

	c.mu.Lock()
	c.streamConn = sc
	c.streaming = true
	c.mu.Unlock()
	c.bytesRecv.Store(0)

	c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'c'}, 0)

	reqStr := cmd.RequestString
	if reqStr == "" {
		reqStr = "GET /stream HTTP/1.0\r\n\r\n"
	}
	if _, err := io.WriteString(sc, reqStr); err != nil {
		c.logger.Warn("SlimProto HTTP request write failed", "err", err)
		c.DisconnectStream()
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'n'}, 0)
		return
	}

	br := bufio.NewReaderSize(sc, 64*1024)
	rawHead, contentType, contentLen, err := readHTTPResponseHead(br)
	if err != nil {
		c.logger.Warn("SlimProto HTTP response header read failed", "err", err)
		c.DisconnectStream()
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'n'}, 0)
		return
	}

	// Report server HTTP response headers back via RESP (required by LMS & Music Assistant aioslimproto).
	_ = c.sendFrame(ctrlConn, "RESP", rawHead)

	// Infer content-type hint from SlimProto format byte if HTTP header omitted it.
	if contentType == "" {
		switch cmd.Format {
		case 'f':
			contentType = "audio/flac"
		case 'd':
			contentType = "audio/x-dsf"
		case 'p':
			contentType = "audio/wav"
		}
	}

	countingRC := &countingReadCloser{
		r:      br,
		closer: sc,
		total:  &c.bytesRecv,
	}

	onEnd := func(playErr error) {
		c.mu.Lock()
		wasCurrent := c.streamConn == sc
		if wasCurrent {
			c.streamConn = nil
			c.streaming = false
		}
		c.mu.Unlock()
		_ = sc.Close()

		if wasCurrent {
			if playErr != nil && !errors.Is(playErr, context.Canceled) && !errors.Is(playErr, io.EOF) {
				c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'n'}, 0)
			} else if !errors.Is(playErr, context.Canceled) {
				// Signal decoder complete (STMd) + output complete (STMu) so Music Assistant advances cleanly.
				c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'd'}, 0)
				c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'u'}, 0)
			}
		}
	}

	title := fmt.Sprintf("Music Assistant (%s)", formatCodeName(cmd.Format))

	// Check if server requested headerless raw PCM vs container (FLAC/WAV/AIFF/DSF/DFF).
	var startErr error
	if cmd.Format == 'p' {
		if bits, rate, ch, bigEndian, isRaw := DecodePCMParams(cmd); isRaw {
			startErr = c.backend.StartSlimProtoRawPCM(title, countingRC, ch, rate, bits, bigEndian, onEnd)
		} else {
			startErr = c.backend.StartSlimProtoContainer(title, countingRC, contentType, contentLen, onEnd)
		}
	} else {
		startErr = c.backend.StartSlimProtoContainer(title, countingRC, contentType, contentLen, onEnd)
	}

	if startErr != nil {
		c.logger.Warn("SlimProto playback start failed", "err", startErr)
		c.DisconnectStream()
		c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 'n'}, 0)
		return
	}

	c.sendSTAT(ctrlConn, [4]byte{'S', 'T', 'M', 's'}, 0)
}

func (c *Client) handleAudg(audg AudgCommand) {
	gain := audg.GainL
	if audg.GainR > gain {
		gain = audg.GainR
	}
	if gain == 0 {
		c.backend.SetSlimProtoVolume(0, true)
		return
	}
	// 16.16 fixed point where 0x10000 = 100% linear gain.
	// Convert gently to 0..100 scale compatible with Music Assistant slider.
	ratio := float64(gain) / 65536.0
	if ratio > 1.0 {
		ratio = 1.0
	}
	pct := int(math.Round(ratio * 100.0))
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	c.backend.SetSlimProtoVolume(pct, false)
}

func (c *Client) sendSTAT(conn net.Conn, event [4]byte, serverTS uint32) {
	elapsedMs := c.backend.SlimProtoElapsedMs()
	jiffies := uint32(time.Since(c.startedAt).Milliseconds())

	c.mu.Lock()
	active := c.streaming
	c.mu.Unlock()

	var bufFull uint32
	if active {
		bufFull = 65536
	}

	payload := BuildSTATPayload(StatPayload{
		Event:           event,
		StreamBufSize:   131072,
		StreamBufFull:   bufFull,
		BytesReceived:   c.bytesRecv.Load(),
		SignalStrength:  0xFFFF, // wired Ethernet
		Jiffies:         jiffies,
		OutputBufSize:   131072,
		OutputBufFull:   bufFull,
		ElapsedSeconds:  elapsedMs / 1000,
		ElapsedMillis:   elapsedMs,
		ServerTimestamp: serverTS,
	})
	_ = c.sendFrame(conn, "STAT", payload)
}

func (c *Client) sendFrame(conn net.Conn, opcode string, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return WriteClientFrame(conn, opcode, payload)
}

func formatCodeName(f byte) string {
	switch f {
	case 'f':
		return "FLAC"
	case 'p':
		return "PCM/WAV"
	case 'd':
		return "DSD"
	case 'm':
		return "MP3"
	case 'a':
		return "AAC"
	default:
		return "Stream"
	}
}

type countingReadCloser struct {
	r      io.Reader
	closer io.Closer
	total  *atomic.Uint64
}

func (cr *countingReadCloser) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	if n > 0 {
		cr.total.Add(uint64(n))
	}
	return n, err
}

func (cr *countingReadCloser) Close() error {
	return cr.closer.Close()
}

// EncodeServerFrame builds a server->client SlimProto frame (exported for tests).
func EncodeServerFrame(opcode string, payload []byte) []byte {
	frame := make([]byte, 2+4+len(payload))
	binary.BigEndian.PutUint16(frame[0:2], uint16(4+len(payload)))
	copy(frame[2:6], opcode)
	copy(frame[6:], payload)
	return frame
}
