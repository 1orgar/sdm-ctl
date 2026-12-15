package sdmlink

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

type mockSDMLinkBackend struct {
	mu       sync.Mutex
	gotFmt   uint32
	gotRate  int
	gotDSD   bool
	received bytes.Buffer
	doneCh   chan struct{}
	stopped  bool
}

func (m *mockSDMLinkBackend) SDMLinkAllowed() error { return nil }
func (m *mockSDMLinkBackend) StartSDMLinkStream(_, _ string, r io.Reader, alsaFmt uint32, _, alsaRate int, isDSD bool) error {
	m.mu.Lock()
	m.gotFmt = alsaFmt
	m.gotRate = alsaRate
	m.gotDSD = isDSD
	m.mu.Unlock()
	go func() {
		_, _ = io.Copy(&m.received, r)
		close(m.doneCh)
	}()
	return nil
}
func (m *mockSDMLinkBackend) StopSDMLinkStream() {
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
}
func (m *mockSDMLinkBackend) SDMLinkBufferFillPermille() (uint16, bool) { return 650, false }

func TestSDMLinkDSD512RoundTripWithCRC32(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &mockSDMLinkBackend{doneCh: make(chan struct{})}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	rawDSD := make([]byte, 4*1024*8)
	for i := range rawDSD {
		rawDSD[i] = byte((i*31 + 0x69) & 0xFF)
	}

	target := "127.0.0.1:" + strconv.Itoa(srv.Port())
	err := SendFrames(ctx, SendOptions{
		TargetAddr:   target,
		PeriodFrames: 1024,
		EnableCRC32:  true,
		UseUDPIso:    false, // test TCP mode
		DisablePace:  true,
	}, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagCRC32,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   705600,
		PeriodFrames: 1024,
		StreamName:   "test-dsd512-tcp.dff",
	}, player.FmtDSDU32BE, nil, bytes.NewReader(rawDSD))
	if err != nil {
		t.Fatalf("SendFrames TCP failed: %v", err)
	}

	select {
	case <-backend.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SDM-Link TCP server")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !bytes.Equal(backend.received.Bytes(), rawDSD) {
		t.Fatalf("TCP payload mismatch: got %d bytes want %d bytes", backend.received.Len(), len(rawDSD))
	}
}

func TestSDMLinkUDPIsochronousRoundTrip(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &mockSDMLinkBackend{doneCh: make(chan struct{})}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	// 24 MTU-locked packets (24 * 1344 bytes = 32,256 bytes = 4,032 DSD512 stereo frames)
	rawDSD := make([]byte, 24*DefaultUDPPayload)
	for i := range rawDSD {
		rawDSD[i] = byte((i*17 + 0x96) & 0xFF)
	}

	target := "127.0.0.1:" + strconv.Itoa(srv.Port())
	err := SendFrames(ctx, SendOptions{
		TargetAddr:  target,
		EnableCRC32: true,
		UseUDPIso:   true,
		DisablePace: true,
	}, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagCRC32 | FlagUDPIso,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   705600,
		PeriodFrames: uint32(DefaultUDPPayload / 8),
		StreamName:   "test-dsd512-udp-iso.dff",
	}, player.FmtDSDU32BE, nil, bytes.NewReader(rawDSD))
	if err != nil {
		t.Fatalf("SendFrames UDP-ISO failed: %v", err)
	}

	select {
	case <-backend.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SDM-Link UDP-ISO server")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !bytes.Equal(backend.received.Bytes(), rawDSD) {
		t.Fatalf("UDP-ISO payload mismatch: got %d bytes want %d bytes", backend.received.Len(), len(rawDSD))
	}
}

func TestSDMLinkUDPOutOfOrderAndNACKRetransmit(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &mockSDMLinkBackend{doneCh: make(chan struct{})}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	// Manually connect TCP control + UDP data to deliberately drop Seq=3 and reorder Seq=4,2,1,5..10!
	tcpConn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(srv.Port()))
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer tcpConn.Close()

	if err := WriteSessionHeader(tcpConn, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagCRC32 | FlagUDPIso,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   705600,
		PeriodFrames: 168,
		StreamName:   "test-arq",
	}); err != nil {
		t.Fatalf("write hdr: %v", err)
	}

	ack, err := ReadAck(tcpConn)
	if err != nil || (ack.StatusFlags&AckUDPIso) == 0 {
		t.Fatalf("expected AckUDPIso handshake, got %+v err=%v", ack, err)
	}
	sessID, udpPort := DecodeHandshakeUDP(ack.AckSeq)

	raddr, _ := net.ResolveUDPAddr("udp", "127.0.0.1:"+strconv.Itoa(int(udpPort)))
	udpConn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer udpConn.Close()

	const numPkts = 12
	pkts := make([][]byte, numPkts+1)
	var expected bytes.Buffer
	for seq := 1; seq <= numPkts; seq++ {
		p := bytes.Repeat([]byte{byte(seq)}, DefaultUDPPayload)
		pkts[seq] = p
		expected.Write(p)
	}

	sendSeq := func(seq int, flags uint16) {
		wire := EncodeUDPPacket(nil, UDPPacketHeader{
			SessionID: sessID,
			Seq:       uint32(seq),
			Flags:     flags,
		}, pkts[seq], true)
		_, _ = udpConn.Write(wire)
	}

	// Send out-of-order and OMIT seq=3 initially!
	for _, seq := range []int{2, 1, 4, 5, 6, 7, 8, 9, 10, 11, 12} {
		sendSeq(seq, 0)
	}

	// Expect an AckNACK requesting missing seq=3!
	_ = tcpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	gotNack := false
	for !gotNack {
		a, err := ReadAck(tcpConn)
		if err != nil {
			t.Fatalf("waiting for NACK failed: %v", err)
		}
		if (a.StatusFlags&AckNACK) != 0 && a.AckSeq == 3 {
			gotNack = true
			// Retransmit missing packet #3!
			sendSeq(3, UDPFlagRetransmit)
		}
	}

	// Send graceful EOS.
	_, _ = udpConn.Write(EncodeUDPPacket(nil, UDPPacketHeader{
		SessionID: sessID,
		Seq:       numPkts + 1,
		Flags:     UDPFlagEOS,
	}, nil, false))
	_ = WritePacket(tcpConn, numPkts+1, nil, false)

	select {
	case <-backend.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ARQ-recovered UDP stream completion")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !bytes.Equal(backend.received.Bytes(), expected.Bytes()) {
		t.Fatalf("ARQ recovered stream mismatch: got %d bytes want %d", backend.received.Len(), expected.Len())
	}
}

func TestParseSSDPResponseWithXSDMLinkHeader(t *testing.T) {
	raw := "HTTP/1.1 200 OK\r\n" +
		"LOCATION: http://192.0.2.55:49152/upnp/description.xml\r\n" +
		"ST: urn:sdm-lab:service:SDMLink:1\r\n" +
		"USN: uuid:1234::urn:sdm-lab:service:SDMLink:1\r\n" +
		"X-SDM-LINK: v1;port=49153;udp_port=49153;transport=udp-iso,tcp;mtu=1360;dsd=512;pcm=768000;formats=s16_le,s32_le,dsd_u32_be\r\n" +
		"X-SDM-LINK-NAME: SDM Audio Transport\r\n\r\n"

	ep, ok := parseSSDPResponse([]byte(raw), "198.51.100.1")
	if !ok {
		t.Fatal("expected parseSSDPResponse ok=true")
	}
	if ep.Host != "192.0.2.55" || ep.Port != 49153 || ep.UDPPort != 49153 || !ep.UDPIso || ep.MTU != 1360 || ep.MaxDSD != 512 || ep.MaxPCM != 768000 {
		t.Fatalf("unexpected parsed SSDP endpoint: %+v", ep)
	}
	if ep.Name != "SDM Audio Transport" {
		t.Fatalf("unexpected name: %q", ep.Name)
	}
}
