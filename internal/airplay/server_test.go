package airplay

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeAirPlayBackend struct {
	mu      sync.Mutex
	started bool
	codec   string
	stopped bool
	volPct  int
	muted   bool
}

func (f *fakeAirPlayBackend) AirPlayAllowed() error { return nil }
func (f *fakeAirPlayBackend) StartAirPlayPCM(_ context.Context, codec string, r io.Reader) error {
	f.mu.Lock()
	f.started = true
	f.codec = codec
	f.mu.Unlock()
	go func() { _, _ = io.Copy(io.Discard, r) }()
	return nil
}
func (f *fakeAirPlayBackend) StopAirPlayPCM() {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
}
func (f *fakeAirPlayBackend) FlushAirPlayALSA() {}
func (f *fakeAirPlayBackend) SetAirPlayVolume(pct int, muted bool) {
	f.mu.Lock()
	f.volPct = pct
	f.muted = muted
	f.mu.Unlock()
}

func TestRTSPFullSessionFlow(t *testing.T) {
	backend := &fakeAirPlayBackend{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer("127.0.0.1:0", [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, backend, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", srv.Port()), 2*time.Second)
	if err != nil {
		t.Fatalf("dial rtsp: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)

	send := func(req string) (string, map[string]string) {
		t.Helper()
		if _, err := io.WriteString(conn, req); err != nil {
			t.Fatal(err)
		}
		statusLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		hdrs := make(map[string]string)
		for {
			l, err := br.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			l = strings.TrimRight(l, "\r\n")
			if l == "" {
				break
			}
			if idx := strings.IndexByte(l, ':'); idx > 0 {
				hdrs[strings.ToLower(strings.TrimSpace(l[:idx]))] = strings.TrimSpace(l[idx+1:])
			}
		}
		return strings.TrimSpace(statusLine), hdrs
	}

	// 1. OPTIONS with Apple-Challenge
	chal := base64.RawStdEncoding.EncodeToString([]byte("1234567890abcdef"))
	st, hdrs := send("OPTIONS * RTSP/1.0\r\nCSeq: 1\r\nUser-Agent: iTunes/12.0\r\nApple-Challenge: " + chal + "\r\n\r\n")
	if !strings.Contains(st, "200 OK") || hdrs["apple-response"] == "" {
		t.Fatalf("OPTIONS failed: status=%q hdrs=%v", st, hdrs)
	}

	// 2. ANNOUNCE with RSA-OAEP encrypted AES key
	aesKey := []byte("0123456789abcdef")
	ct, _ := rsa.EncryptOAEP(sha1.New(), rand.Reader, &raopPrivKey.PublicKey, aesKey, nil)
	sdp := "v=0\r\n" +
		"m=audio 0 RTP/AVP 96\r\n" +
		"a=rtpmap:96 AppleLossless\r\n" +
		"a=fmtp:96 352 0 16 40 10 14 2 255 0 0 44100\r\n" +
		"a=rsaaeskey:" + base64.RawStdEncoding.EncodeToString(ct) + "\r\n" +
		"a=aesiv:" + base64.RawStdEncoding.EncodeToString([]byte("fedcba9876543210")) + "\r\n"
	st, _ = send(fmt.Sprintf("ANNOUNCE rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 2\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", len(sdp), sdp))
	if !strings.Contains(st, "200 OK") {
		t.Fatalf("ANNOUNCE failed: %q", st)
	}

	// 3. SETUP
	st, hdrs = send("SETUP rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 3\r\nTransport: RTP/AVP/UDP;unicast;interleaved=0-1;mode=record;control_port=6001;timing_port=6002\r\n\r\n")
	if !strings.Contains(st, "200 OK") || !strings.Contains(hdrs["transport"], "server_port=") {
		t.Fatalf("SETUP failed: status=%q transport=%q", st, hdrs["transport"])
	}

	// 4. RECORD
	st, _ = send("RECORD rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 4\r\n\r\n")
	if !strings.Contains(st, "200 OK") {
		t.Fatalf("RECORD failed: %q", st)
	}
	backend.mu.Lock()
	started, codec := backend.started, backend.codec
	backend.mu.Unlock()
	if !started || codec != "ALAC" {
		t.Fatalf("expected backend started with ALAC, got started=%v codec=%q", started, codec)
	}

	// 5. SET_PARAMETER (volume + DMAP metadata)
	volBody := "volume: -15.000000\r\n"
	st, _ = send(fmt.Sprintf("SET_PARAMETER rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 5\r\nContent-Type: text/parameters\r\nContent-Length: %d\r\n\r\n%s", len(volBody), volBody))
	if !strings.Contains(st, "200 OK") {
		t.Fatalf("SET_PARAMETER volume failed: %q", st)
	}
	backend.mu.Lock()
	volPct := backend.volPct
	backend.mu.Unlock()
	if volPct != 50 {
		t.Fatalf("expected volume 50%% for -15dB, got %d%%", volPct)
	}

	// DMAP: mlit -> minm("Test Song") + asar("Test Artist")
	dmap := makeDMAPTag("mlit", append(makeDMAPTag("minm", []byte("Test Song")), makeDMAPTag("asar", []byte("Test Artist"))...))
	st, _ = send(fmt.Sprintf("SET_PARAMETER rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 6\r\nContent-Type: application/x-dmap-tagged\r\nContent-Length: %d\r\n\r\n%s", len(dmap), string(dmap)))
	if !strings.Contains(st, "200 OK") {
		t.Fatalf("SET_PARAMETER dmap failed: %q", st)
	}
	meta := srv.Metadata()
	if meta.Title != "Test Song" || meta.Artist != "Test Artist" {
		t.Fatalf("unexpected DMAP metadata: %+v", meta)
	}

	// 6. TEARDOWN
	st, _ = send("TEARDOWN rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 7\r\n\r\n")
	if !strings.Contains(st, "200 OK") {
		t.Fatalf("TEARDOWN failed: %q", st)
	}
}

func makeDMAPTag(tag string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	copy(out[0:4], tag)
	binary.BigEndian.PutUint32(out[4:8], uint32(len(payload)))
	copy(out[8:], payload)
	return out
}
