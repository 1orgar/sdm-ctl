package slimproto

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockSlimBackend struct {
	mu           sync.Mutex
	started      bool
	stopped      bool
	paused       bool
	volPct       int
	muted        bool
	receivedBody []byte
	gotStreamCh  chan struct{}
}

func (m *mockSlimBackend) SlimProtoAllowed() error { return nil }
func (m *mockSlimBackend) SlimProtoCapabilities() (string, int, bool) {
	return "SDM TestBench", 768000, true
}
func (m *mockSlimBackend) StartSlimProtoContainer(_ string, rc io.ReadCloser, _ string, _ int64, onEnd func(error)) error {
	m.mu.Lock()
	m.started = true
	m.mu.Unlock()
	go func() {
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		m.mu.Lock()
		m.receivedBody = data
		m.mu.Unlock()
		close(m.gotStreamCh)
		if onEnd != nil {
			onEnd(nil)
		}
	}()
	return nil
}
func (m *mockSlimBackend) StartSlimProtoRawPCM(_ string, r io.Reader, _, _, _ int, _ bool, onEnd func(error)) error {
	_, _ = io.ReadAll(r)
	if onEnd != nil {
		onEnd(nil)
	}
	return nil
}
func (m *mockSlimBackend) StopSlimProto() {
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
}
func (m *mockSlimBackend) PauseSlimProto(p bool) {
	m.mu.Lock()
	m.paused = p
	m.mu.Unlock()
}
func (m *mockSlimBackend) SetSlimProtoVolume(pct int, muted bool) {
	m.mu.Lock()
	m.volPct = pct
	m.muted = muted
	m.mu.Unlock()
}
func (m *mockSlimBackend) SlimProtoElapsedMs() uint32 { return 12345 }

func readClientFrame(t *testing.T, r io.Reader) (string, []byte) {
	t.Helper()
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read client frame hdr: %v", err)
	}
	op := string(hdr[:4])
	n := binary.BigEndian.Uint32(hdr[4:8])
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("read client frame body: %v", err)
	}
	return op, buf
}

func TestSlimProtoHandshakeStreamAndHeartbeat(t *testing.T) {
	// 1. Mock Music Assistant HTTP audio endpoint.
	audioPayload := []byte("RIFFFAKEWAVSTREAMDATA1234567890")
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(audioPayload)
	}))
	defer httpSrv.Close()
	parsedURL, _ := url.Parse(httpSrv.URL)
	httpPort, _ := strconv.Atoi(parsedURL.Port())

	// 2. Mock SlimProto TCP server (Music Assistant aioslimproto).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		// Expect HELO first.
		op, body := readClientFrame(t, conn)
		if op != "HELO" {
			t.Errorf("expected HELO, got %q", op)
			return
		}
		if body[0] != DeviceIDSqueezelite || !strings.Contains(string(body[36:]), "CanDSD=1") {
			t.Errorf("unexpected HELO capabilities: %q", string(body[36:]))
			return
		}

		// Send audg (50% volume = 0x8000).
		audg := make([]byte, 22)
		binary.BigEndian.PutUint32(audg[10:14], 0x8000)
		binary.BigEndian.PutUint32(audg[14:18], 0x8000)
		_, _ = conn.Write(EncodeServerFrame("audg", audg))

		// Send strm 't' heartbeat with server timestamp 0x11223344.
		strmT := make([]byte, 24)
		strmT[0] = 't'
		binary.BigEndian.PutUint32(strmT[14:18], 0x11223344)
		_, _ = conn.Write(EncodeServerFrame("strm", strmT))

		op, body = readClientFrame(t, conn)
		if op != "STAT" || string(body[:4]) != "STMt" {
			t.Errorf("expected STAT STMt, got %s %q", op, string(body[:4]))
			return
		}
		if gotTS := binary.BigEndian.Uint32(body[47:51]); gotTS != 0x11223344 {
			t.Errorf("expected echoed timestamp 0x11223344, got 0x%x", gotTS)
			return
		}

		// Send strm 's' pointing to our HTTP WAV endpoint.
		reqStr := "GET /stream HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n"
		strmS := make([]byte, 24+len(reqStr))
		strmS[0] = 's'
		strmS[2] = 'p'
		strmS[3] = '?'
		strmS[4] = '?'
		strmS[5] = '?'
		strmS[6] = '?'
		binary.BigEndian.PutUint16(strmS[18:20], uint16(httpPort))
		copy(strmS[24:], reqStr)
		_, _ = conn.Write(EncodeServerFrame("strm", strmS))

		// Collect STMc, RESP, STMs, STMd, STMu.
		seen := map[string]bool{}
		for i := 0; i < 5; i++ {
			op, body = readClientFrame(t, conn)
			if op == "RESP" {
				seen["RESP"] = true
			} else if op == "STAT" && len(body) >= 4 {
				seen[string(body[:4])] = true
			}
		}
		for _, want := range []string{"STMc", "RESP", "STMs", "STMd", "STMu"} {
			if !seen[want] {
				t.Errorf("missing expected SlimProto event %s (seen=%v)", want, seen)
			}
		}
	}()

	backend := &mockSlimBackend{gotStreamCh: make(chan struct{})}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mac := [6]byte{0x02, 0x53, 0x44, 0x4D, 0x11, 0x22}
	client := NewClient(ln.Addr().String(), mac, backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.Start(ctx)

	select {
	case <-backend.gotStreamCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for SlimProto HTTP stream")
	}

	select {
	case <-serverDone:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for mock SlimProto server completion")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if string(backend.receivedBody) != string(audioPayload) {
		t.Fatalf("stream payload mismatch: got %q want %q", backend.receivedBody, audioPayload)
	}
	if backend.volPct != 50 || backend.muted {
		t.Fatalf("expected volume 50%% unmuted, got %d muted=%v", backend.volPct, backend.muted)
	}
}
