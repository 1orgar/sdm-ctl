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

type multiSegmentBackend struct {
	mu      sync.Mutex
	opens   int
	streams [][]byte
	formats []uint32
	rates   []int
	allDone chan struct{}
	wantCnt int
}

func (m *multiSegmentBackend) SDMLinkAllowed() error { return nil }
func (m *multiSegmentBackend) StartSDMLinkStream(_, _ string, r io.Reader, alsaFmt uint32, _, alsaRate int, _ bool) error {
	m.mu.Lock()
	m.opens++
	idx := len(m.streams)
	m.streams = append(m.streams, nil)
	m.formats = append(m.formats, alsaFmt)
	m.rates = append(m.rates, alsaRate)
	m.mu.Unlock()

	go func(slot int) {
		data, _ := io.ReadAll(r)
		m.mu.Lock()
		m.streams[slot] = data
		done := slot+1 == m.wantCnt
		m.mu.Unlock()
		if done {
			close(m.allDone)
		}
	}(idx)
	return nil
}
func (m *multiSegmentBackend) StopSDMLinkStream() {}
func (m *multiSegmentBackend) SDMLinkBufferFillPermille() (uint16, bool) { return 400, false }

func TestSDMLinkInBandReconfigGaplessAndRateSwitch(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Expect ONLY 2 ALSA opens for 3 tracks:
	// Track 1 (DSD512) + Track 2 (DSD512) -> 1 continuous ALSA stream (AckGapless)!
	// Track 3 (PCM 96k) -> 2nd ALSA stream inside the exact same TCP/UDP session!
	backend := &multiSegmentBackend{allDone: make(chan struct{}), wantCnt: 2}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	tcpConn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(srv.Port()))
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer tcpConn.Close()

	sendUDPSegment := func(hdr SessionHeader, fillByte byte, expectGapless bool, nextCtrl uint32) []byte {
		if err := WriteSessionHeader(tcpConn, hdr); err != nil {
			t.Fatalf("write session hdr: %v", err)
		}
		ack, err := ReadAck(tcpConn)
		if err != nil || (ack.StatusFlags&AckUDPIso) == 0 {
			t.Fatalf("handshake failed: %+v err=%v", ack, err)
		}
		gotGapless := (ack.StatusFlags & AckGapless) != 0
		if gotGapless != expectGapless {
			t.Fatalf("segment %s: expected AckGapless=%v, got %v", hdr.StreamName, expectGapless, gotGapless)
		}
		sessID, udpPort := DecodeHandshakeUDP(ack.AckSeq)
		raddr, _ := net.ResolveUDPAddr("udp", "127.0.0.1:"+strconv.Itoa(int(udpPort)))
		uconn, err := net.DialUDP("udp", nil, raddr)
		if err != nil {
			t.Fatalf("dial udp: %v", err)
		}
		defer uconn.Close()

		var total bytes.Buffer
		for seq := uint32(1); seq <= 10; seq++ {
			payload := bytes.Repeat([]byte{fillByte}, DefaultUDPPayload)
			total.Write(payload)
			wire := EncodeUDPPacket(nil, UDPPacketHeader{SessionID: sessID, Seq: seq}, payload, true)
			_, _ = uconn.Write(wire)
		}
		if err := WriteControlPacket(tcpConn, 11, nextCtrl); err != nil {
			t.Fatalf("write control packet: %v", err)
		}
		return total.Bytes()
	}

	t1 := sendUDPSegment(SessionHeader{
		Version: ProtoVersion, Flags: FlagDSD | FlagCRC32 | FlagUDPIso,
		Format: WireFmtDSDU32BE, Channels: 2, SampleRate: 705600, PeriodFrames: 168, StreamName: "track1.dff",
	}, 0xA1, false, CtrlMagicReconfig)

	t2 := sendUDPSegment(SessionHeader{
		Version: ProtoVersion, Flags: FlagDSD | FlagCRC32 | FlagUDPIso,
		Format: WireFmtDSDU32BE, Channels: 2, SampleRate: 705600, PeriodFrames: 168, StreamName: "track2.dff",
	}, 0xB2, true, CtrlMagicReconfig)

	t3 := sendUDPSegment(SessionHeader{
		Version: ProtoVersion, Flags: FlagCRC32 | FlagUDPIso,
		Format: WireFmtS32LE, Channels: 2, SampleRate: 96000, PeriodFrames: 168, StreamName: "track3.wav",
	}, 0x3C, false, CtrlMagicEOS)

	select {
	case <-backend.allDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for multi-segment In-Band SDMR stream")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.opens != 2 {
		t.Fatalf("expected exactly 2 ALSA opens (gapless DSD512 + switched PCM96k), got %d", backend.opens)
	}
	wantDSD := append(append([]byte(nil), t1...), t2...)
	if !bytes.Equal(backend.streams[0], wantDSD) {
		t.Fatalf("gapless DSD512 stream mismatch: got %d bytes want %d", len(backend.streams[0]), len(wantDSD))
	}
	if !bytes.Equal(backend.streams[1], t3) {
		t.Fatalf("switched PCM96k stream mismatch: got %d bytes want %d", len(backend.streams[1]), len(t3))
	}
}

func TestSDMLinkClockHoldInjectsClicklessDSDSilence(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &multiSegmentBackend{allDone: make(chan struct{}), wantCnt: 1}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	tcpConn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(srv.Port()))
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer tcpConn.Close()

	if err := WriteSessionHeader(tcpConn, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagUDPIso | FlagClockHold,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   88200, // DSD64
		PeriodFrames: 168,
		ClockHoldMs:  500,
		StreamName:   "hold-test.dff",
	}); err != nil {
		t.Fatalf("write hdr: %v", err)
	}
	ack, err := ReadAck(tcpConn)
	if err != nil || (ack.StatusFlags&AckUDPIso) == 0 {
		t.Fatalf("handshake failed: %+v err=%v", ack, err)
	}

	// Trigger explicit Clock-Hold ("SDMH") for ~45ms, then send graceful EOS!
	if err := WriteControlPacket(tcpConn, 1, CtrlMagicHold); err != nil {
		t.Fatalf("write SDMH: %v", err)
	}
	time.Sleep(45 * time.Millisecond)
	if err := WriteControlPacket(tcpConn, 1, CtrlMagicEOS); err != nil {
		t.Fatalf("write EOS: %v", err)
	}

	select {
	case <-backend.allDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Clock-Hold test completion")
	}

	backend.mu.Lock()
	got := backend.streams[0]
	backend.mu.Unlock()
	if len(got) == 0 {
		t.Fatal("expected clickless 0x69 DSD silence bytes injected during Clock-Hold, got 0 bytes")
	}
	for i, b := range got {
		if b != 0x69 {
			t.Fatalf("expected 0x69 zero-DC DSD silence at byte %d, got 0x%02x", i, b)
		}
	}
}

func TestRunComplianceSuiteAgainstReferenceServer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &multiSegmentBackend{allDone: make(chan struct{}), wantCnt: 99}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	checks, err := RunComplianceSuite(ctx, "127.0.0.1:"+strconv.Itoa(srv.Port()))
	if err != nil {
		t.Fatalf("RunComplianceSuite error: %v", err)
	}
	if len(checks) != 7 {
		t.Fatalf("expected 7 compliance checks, got %d", len(checks))
	}
	for _, c := range checks {
		if !c.Passed {
			t.Fatalf("compliance check %s (%s) FAILED: %s", c.ID, c.Name, c.Detail)
		}
	}
}

func TestPIPacerConvergenceAndSubNanosecondCarry(t *testing.T) {
	p := newPIPacer()

	// 1. Sub-nanosecond fractional carry accuracy over 100,000 DSD512 packets (168 / 705600 = 238095.238095... ns).
	nominal := 168.0 * 1e9 / 705600.0
	var sumNs int64
	for i := 0; i < 100000; i++ {
		sumNs += p.NextStepNs(nominal)
	}
	expectedNs := int64(nominal*100000.0 + 0.5)
	diff := sumNs - expectedNs
	if diff < -1 || diff > 1 {
		t.Fatalf("sub-nanosecond carry drifted by %d ns over 100k packets (got %d, want %d)", diff, sumNs, expectedNs)
	}

	// 2. Buffer below target (480‰ vs 600‰) -> positive ppm boost => shorter stepNs.
	now := time.Now()
	adjFast := p.ObserveBeacon(480, false, now)
	if adjFast <= 0 || p.NextStepNs(1_000_000) >= 1_000_000 {
		t.Fatalf("expected positive ppm acceleration when fill=480‰, got adj=%f", adjFast)
	}

	// 3. Buffer above target (750‰ vs 600‰) -> negative ppm slowdown => longer stepNs.
	p2 := newPIPacer()
	adjSlow := p2.ObserveBeacon(750, false, now)
	if adjSlow >= 0 || p2.NextStepNs(1_000_000) <= 1_000_000 {
		t.Fatalf("expected negative ppm slowdown when fill=750‰, got adj=%f", adjSlow)
	}
}

func TestSDMLinkEndToEndStreamCRC32Proof(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &mockSDMLinkBackend{doneCh: make(chan struct{})}
	srv := NewServer("127.0.0.1:0", backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	rawAudio := make([]byte, 1344*16)
	for i := range rawAudio {
		rawAudio[i] = byte((i*17 + 5) & 0xFF)
	}

	target := "127.0.0.1:" + strconv.Itoa(srv.Port())
	err := SendFrames(ctx, SendOptions{
		TargetAddr:  target,
		EnableCRC32: true,
		UseUDPIso:   true,
		DisablePace: true,
	}, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagCRC32 | FlagStreamCRC | FlagUDPIso,
		Format:       WireFmtS32LE,
		Channels:     2,
		SampleRate:   96000,
		PeriodFrames: 168,
		StreamName:   "e2e-crc32-proof",
	}, player.FmtS32LE, nil, bytes.NewReader(rawAudio))
	if err != nil {
		t.Fatalf("SendFrames with E2E StreamCRC32 failed: %v", err)
	}

	<-backend.doneCh
	if !bytes.Equal(backend.received.Bytes(), rawAudio) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", backend.received.Len(), len(rawAudio))
	}
}

type stalledSDMLinkBackend struct {
	mu      sync.Mutex
	readers []io.Reader
}

func (b *stalledSDMLinkBackend) SDMLinkAllowed() error { return nil }
func (b *stalledSDMLinkBackend) StartSDMLinkStream(_, _ string, r io.Reader, _ uint32, _, _ int, _ bool) error {
	b.mu.Lock()
	b.readers = append(b.readers, r) // intentionally never read to force full sdmRingPipe!
	b.mu.Unlock()
	return nil
}
func (b *stalledSDMLinkBackend) StopSDMLinkStream() {}
func (b *stalledSDMLinkBackend) SDMLinkBufferFillPermille() (uint16, bool) {
	return 1000, false
}

type closingErrSDMLinkBackend struct{}

func (b *closingErrSDMLinkBackend) SDMLinkAllowed() error { return nil }
func (b *closingErrSDMLinkBackend) StartSDMLinkStream(_, _ string, r io.Reader, _ uint32, _, _ int, _ bool) error {
	go func() {
		var tmp [4096]byte
		_, _ = io.ReadFull(r, tmp[:])
		// Simulate playRawFrameLoop closing reader upon ALSA WriteFrames error while pipe is filling:
		if c, ok := r.(io.Closer); ok {
			_ = c.Close()
		}
	}()
	return nil
}
func (b *closingErrSDMLinkBackend) StopSDMLinkStream()                        {}
func (b *closingErrSDMLinkBackend) SDMLinkBufferFillPermille() (uint16, bool) { return 500, false }

func TestUDPIsoFullPipeUnblocksOnTCPDropWithoutSDME(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &stalledSDMLinkBackend{}
	srv := NewServer("127.0.0.1:0", backend, logger)
	// Use a 32 KiB ring pipe so 40 UDP datagrams completely saturate pw and park serveUDPIsoSegment inside pw.Write!
	srv.reusablePipe = newSDMRingPipe(32 * 1024)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	tcpAddr := "127.0.0.1:" + strconv.Itoa(srv.Port())
	ctrlConn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hdr := SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagUDPIso,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   705600,
		PeriodFrames: 168,
		StreamName:   "stalled-pipe-test",
	}
	if err := WriteSessionHeader(ctrlConn, hdr); err != nil {
		t.Fatal(err)
	}
	ack, err := ReadAck(ctrlConn)
	if err != nil {
		t.Fatal(err)
	}
	sessID, udpPort := DecodeHandshakeUDP(ack.AckSeq)

	udpConn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: int(udpPort)})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	// Blast 80 UDP packets (80 * 1344 = 107.5 KB > 32 KB pipe capacity) so serveUDPIsoSegment blocks inside pw.Write!
	payload := bytes.Repeat([]byte{0x69}, 1344)
	var pktBuf [MaxUDPDatagram]byte
	for seq := uint32(1); seq <= 80; seq++ {
		pkt := EncodeUDPPacket(pktBuf[:], UDPPacketHeader{
			SessionID: sessID,
			Flags:     0,
			Seq:       seq,
		}, payload, false)
		_, _ = udpConn.Write(pkt)
	}
	time.Sleep(35 * time.Millisecond)

	if !srv.SessionInfo().Active {
		t.Fatal("expected session active while blocked on full pipe")
	}

	// Abruptly drop TCP control connection WITHOUT sending "SDME"!
	tDrop := time.Now()
	_ = ctrlConn.Close()

	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !srv.SessionInfo().Active {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if srv.SessionInfo().Active {
		t.Fatalf("deadlock: handleConn failed to exit within 100ms (elapsed %v) after TCP drop on full pipe", time.Since(tDrop))
	}
}

func TestReusablePipeReturnedAfterReaderErrorClose(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := &closingErrSDMLinkBackend{}
	srv := NewServer("127.0.0.1:0", backend, logger)
	srv.reusablePipe = newSDMRingPipe(16 * 1024)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start failed: %v", err)
	}

	tcpAddr := "127.0.0.1:" + strconv.Itoa(srv.Port())
	ctrlConn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteSessionHeader(ctrlConn, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagUDPIso,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   705600,
		PeriodFrames: 168,
		StreamName:   "reader-error-test",
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := ReadAck(ctrlConn)
	if err != nil {
		t.Fatal(err)
	}
	sessID, udpPort := DecodeHandshakeUDP(ack.AckSeq)
	udpConn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: int(udpPort)})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	payload := bytes.Repeat([]byte{0x69}, 1344)
	var pktBuf [MaxUDPDatagram]byte
	for seq := uint32(1); seq <= 40; seq++ {
		pkt := EncodeUDPPacket(pktBuf[:], UDPPacketHeader{SessionID: sessID, Seq: seq}, payload, false)
		_, _ = udpConn.Write(pkt)
	}
	_ = ctrlConn.Close()

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !srv.SessionInfo().Active {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if srv.SessionInfo().Active {
		t.Fatal("expected session inactive after reader error close")
	}
	if !srv.reusablePipe.TryClaimReusable() {
		t.Fatal("reusablePipe leaked (inUse remained true after reader closed on error)")
	}
	srv.reusablePipe.ReleaseReusable()
}
