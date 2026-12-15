package sdmlink

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

type mockSDMLinkBackend struct {
	mu        sync.Mutex
	gotFmt    uint32
	gotRate   int
	gotDSD    bool
	received  bytes.Buffer
	doneCh    chan struct{}
	stopped   bool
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

	// Build 4 periods of deterministic Native DSD512 payload (1024 frames * 8 bytes/frame).
	rawDSD := make([]byte, 4*1024*8)
	for i := range rawDSD {
		rawDSD[i] = byte((i*31 + 0x69) & 0xFF)
	}

	target := "127.0.0.1:" + itoa(srv.Port())
	err := SendFrames(ctx, SendOptions{
		TargetAddr:   target,
		PeriodFrames: 1024,
		EnableCRC32:  true,
		DisablePace:  true,
	}, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagDSD | FlagCRC32,
		Format:       WireFmtDSDU32BE,
		Channels:     2,
		SampleRate:   705600, // DSD512 ALSA frame rate
		PeriodFrames: 1024,
		StreamName:   "test-dsd512.dff",
	}, player.FmtDSDU32BE, nil, bytes.NewReader(rawDSD))
	if err != nil {
		t.Fatalf("SendFrames failed: %v", err)
	}

	select {
	case <-backend.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SDM-Link server to receive all DSD512 frames")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !backend.gotDSD || backend.gotFmt != player.FmtDSDU32BE || backend.gotRate != 705600 {
		t.Fatalf("unexpected format metadata: dsd=%v fmt=%d rate=%d", backend.gotDSD, backend.gotFmt, backend.gotRate)
	}
	if !bytes.Equal(backend.received.Bytes(), rawDSD) {
		t.Fatalf("payload mismatch: got %d bytes want %d bytes", backend.received.Len(), len(rawDSD))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
