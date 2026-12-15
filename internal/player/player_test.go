package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type recordingSink struct {
	cfg        SinkConfig
	frameBytes int
	mu         sync.Mutex
	frames     int
	drained    int
	dropped    int
	closed     int
}

func (s *recordingSink) WriteFrames(_ []byte, frames int) error {
	s.mu.Lock()
	s.frames += frames
	s.mu.Unlock()
	return nil
}
func (s *recordingSink) PeriodFrames() int { return 512 }
func (s *recordingSink) BufferFrames() int { return 2048 }
func (s *recordingSink) FrameBytes() int      { return s.frameBytes }
func (s *recordingSink) Format() uint32       { return s.cfg.Format }
func (s *recordingSink) ActualIOMode() string { return IOModeRW }
func (s *recordingSink) Drop() error {
	s.mu.Lock()
	s.dropped++
	s.mu.Unlock()
	return nil
}
func (s *recordingSink) Drain() error {
	s.mu.Lock()
	s.drained++
	s.mu.Unlock()
	return nil
}
func (s *recordingSink) Close() error {
	s.mu.Lock()
	s.closed++
	s.mu.Unlock()
	return nil
}

func makeTestWAV(rate, frames int) []byte {
	dataSize := frames * 2 * 2 // 16-bit stereo
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate*4))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

func TestGaplessPlaybackReusesSinkAndSwitchesOnRateChange(t *testing.T) {
	wav44A := makeTestWAV(44100, 1000)
	wav44B := makeTestWAV(44100, 1500)
	wav96 := makeTestWAV(96000, 800)

	mux := http.NewServeMux()
	mux.HandleFunc("/a.wav", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.wav", time.Now(), bytes.NewReader(wav44A))
	})
	mux.HandleFunc("/b.wav", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "b.wav", time.Now(), bytes.NewReader(wav44B))
	})
	mux.HandleFunc("/c96.wav", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "c96.wav", time.Now(), bytes.NewReader(wav96))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Two 44.1kHz tracks queued -> must open ALSA sink ONLY ONCE (true gapless).
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	var mu sync.Mutex
	var sinks []*recordingSink
	pl.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		s := &recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels}
		mu.Lock()
		sinks = append(sinks, s)
		mu.Unlock()
		return s, nil
	}

	pl.Load(ts.URL+"/a.wav", "Track A")
	pl.QueueNext(ts.URL+"/b.wav", "Track B")
	if err := pl.Play(PlayOptions{CardIndex: 0, DSDMode: "native", BufferPreset: BufferPresetBalanced, IOMode: IOModeRW, DACFormats: []string{"S16_LE", "S32_LE"}}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pl.Status().State == "stop" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	if len(sinks) != 1 {
		t.Fatalf("gapless expected 1 sink open, got %d", len(sinks))
	}
	if sinks[0].frames != 2500 {
		t.Fatalf("gapless expected 2500 total frames, got %d", sinks[0].frames)
	}
	mu.Unlock()

	// 2. 44.1kHz followed by 96kHz -> must drain & reopen sink (2 opens).
	sinks = nil
	pl.Load(ts.URL+"/a.wav", "Track A 44k")
	pl.QueueNext(ts.URL+"/c96.wav", "Track C 96k")
	if err := pl.Play(PlayOptions{CardIndex: 0, DSDMode: "native", BufferPreset: BufferPresetBalanced, IOMode: IOModeRW, DACFormats: []string{"S16_LE", "S32_LE"}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pl.Status().State == "stop" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(sinks) != 2 {
		t.Fatalf("rate change expected 2 sink opens, got %d", len(sinks))
	}
	if sinks[0].frames != 1000 || sinks[1].frames != 800 {
		t.Fatalf("unexpected frame counts: [%d, %d]", sinks[0].frames, sinks[1].frames)
	}
	mu.Unlock()
}

func TestHTTPRangeSeekOnWAV(t *testing.T) {
	wav := makeTestWAV(44100, 44100) // exactly 1.0s
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "test.wav", time.Now(), bytes.NewReader(wav))
	}))
	defer ts.Close()

	hs, err := openHTTPStream(context.Background(), ts.Client(), ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()

	info, err := ProbeAndParseStream(hs, hs.ContentType(), hs.ContentLength())
	if err != nil {
		t.Fatal(err)
	}
	src, err := NewPCMFrameSource(hs, info, FmtS16LE)
	if err != nil {
		t.Fatal(err)
	}

	// Seek to 0.5s -> should have exactly 22050 frames remaining.
	actual, err := src.SeekTo(0.5)
	if err != nil {
		t.Fatalf("SeekTo(0.5): %v", err)
	}
	if actual < 0.49 || actual > 0.51 {
		t.Fatalf("SeekTo actual = %f, want ~0.5", actual)
	}

	buf := make([]byte, 4096*4)
	total := 0
	for {
		n, err := src.ReadFrames(buf, 4096)
		total += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if total != 22050 {
		t.Fatalf("frames after 0.5s seek = %d, want 22050", total)
	}
}
