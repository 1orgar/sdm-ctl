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

func TestUniversalClockHoldWarmSinkReuseAndRateSwitch(t *testing.T) {
	wav44A := makeTestWAV(44100, 1000)
	wav44B := makeTestWAV(44100, 1200)
	wav96 := makeTestWAV(96000, 800)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	pl.SetClockHold(2 * time.Second)
	defer pl.Stop()

	var (
		mu         sync.Mutex
		sinks      []*recordingSink
		gateActive bool
	)
	pl.SetPlaybackStateHook(func(active bool, _ int) {
		mu.Lock()
		gateActive = active
		mu.Unlock()
	})
	pl.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		s := &recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels}
		mu.Lock()
		sinks = append(sinks, s)
		mu.Unlock()
		return s, nil
	}

	opts := PlayOptions{
		CardIndex:    1,
		DSDMode:      "native",
		BufferPreset: BufferPresetBalanced,
		IOMode:       IOModeRW,
		DACFormats:   []string{"S16_LE", "S32_LE"},
	}

	// Track 1 via PlayContainerStream (Music Assistant / SlimProto pattern — separate stream per track!)
	done1 := make(chan struct{})
	if err := pl.PlayContainerStream(opts, "slimproto", "Track 1", io.NopCloser(bytes.NewReader(wav44A)), "audio/wav", int64(len(wav44A)), func(error) {
		close(done1)
	}); err != nil {
		t.Fatal(err)
	}
	<-done1

	// Immediately after Track 1 ends, sink MUST remain open in warm Clock-Hold state (closed == 0)!
	stHold := pl.Status()
	if !stHold.ClockHold || stHold.ClockHoldRate != 44100 {
		t.Fatalf("expected warm ClockHold @ 44100 Hz after Track 1, got %+v", stHold)
	}
	mu.Lock()
	if len(sinks) != 1 || sinks[0].closed != 0 {
		mu.Unlock()
		t.Fatalf("expected 1 open sink in Clock-Hold, got len=%d closed=%d", len(sinks), sinks[0].closed)
	}
	mu.Unlock()

	time.Sleep(40 * time.Millisecond)

	// Track 2 at SAME 44.1 kHz rate -> MUST claim the warm sink in 0ms without opening a second ALSA sink!
	done2 := make(chan struct{})
	if err := pl.PlayContainerStream(opts, "slimproto", "Track 2", io.NopCloser(bytes.NewReader(wav44B)), "audio/wav", int64(len(wav44B)), func(error) {
		close(done2)
	}); err != nil {
		t.Fatal(err)
	}
	<-done2

	mu.Lock()
	if len(sinks) != 1 || sinks[0].closed != 0 {
		mu.Unlock()
		t.Fatalf("expected warm sink reuse (1 total open, 0 closes), got len=%d closed=%d", len(sinks), sinks[0].closed)
	}
	mu.Unlock()

	// Track 3 at DIFFERENT 96 kHz rate -> MUST cleanly close 44.1k warm sink and open 96k sink!
	done3 := make(chan struct{})
	if err := pl.PlayContainerStream(opts, "slimproto", "Track 3 (96k)", io.NopCloser(bytes.NewReader(wav96)), "audio/wav", int64(len(wav96)), func(error) {
		close(done3)
	}); err != nil {
		t.Fatal(err)
	}
	<-done3

	mu.Lock()
	if len(sinks) != 2 || sinks[0].closed != 1 || sinks[1].closed != 0 {
		mu.Unlock()
		t.Fatalf("expected rate switch to close sink[0] and keep sink[1] warm, got len=%d s0.closed=%d s1.closed=%d",
			len(sinks), sinks[0].closed, sinks[1].closed)
	}
	mu.Unlock()

	// Explicit Stop() releases warm Clock-Hold immediately.
	pl.Stop()
	time.Sleep(15 * time.Millisecond)
	mu.Lock()
	s1Closed := sinks[1].closed
	finalGate := gateActive
	mu.Unlock()
	if s1Closed != 1 || pl.Status().ClockHold || finalGate {
		t.Fatalf("expected Stop() to close warm sink & release hardware gate, closed=%d hold=%v gate=%v",
			s1Closed, pl.Status().ClockHold, finalGate)
	}
}

func TestFillClicklessSilenceDoPAndDSD(t *testing.T) {
	var dsd [16]byte
	fillClicklessSilence(dsd[:], "native", 2, 2, 8)
	for i, b := range dsd {
		if b != 0x69 {
			t.Fatalf("native DSD silence byte[%d] = 0x%02x, want 0x69", i, b)
		}
	}

	var dop [16]byte // 2 stereo S32_LE frames = 16 bytes
	fillClicklessSilence(dop[:], "dop", 2, 2, 8)
	if dop[3] != 0x05 || dop[7] != 0x05 || dop[11] != 0xFA || dop[15] != 0xFA || dop[1] != 0x69 || dop[2] != 0x69 {
		t.Fatalf("unexpected DoP zero-DC silence frame pattern: % x", dop)
	}
}

func TestMicroSliceQuantumAndBitProofWithAltsetGuard(t *testing.T) {
	// H12: Micro-slice quantum must be ~1ms and strictly even.
	if q := ComputeMicroSliceFrames(48000, 2400); q != 48 {
		t.Fatalf("ComputeMicroSliceFrames(48000) = %d, want 48", q)
	}
	if q := ComputeMicroSliceFrames(705600, 8192); q%2 != 0 || q < 700 || q > 710 {
		t.Fatalf("ComputeMicroSliceFrames(705600 DSD512) = %d, want ~706 even", q)
	}

	// H15 + H16: AltsetGuard injects out-of-band silence on DSD/PCM switch WITHOUT corrupting Bit-Perfect CRC32 proof!
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	pl.SetAltsetGuard(true)
	defer pl.Stop()

	pl.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		return &recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels}, nil
	}

	wav := makeTestWAV(48000, 960)
	opts := PlayOptions{
		CardIndex:    1,
		DSDMode:      "native",
		BufferPreset: BufferPresetBalanced,
		IOMode:       IOModeMMAPSlice,
		DACFormats:   []string{"S16_LE", "S32_LE", "DSD_U32_BE"},
	}

	done := make(chan struct{})
	if err := pl.PlayContainerStream(opts, "slimproto", "BitProof WAV", io.NopCloser(bytes.NewReader(wav)), "audio/wav", int64(len(wav)), func(error) {
		close(done)
	}); err != nil {
		t.Fatal(err)
	}
	<-done

	st := pl.Status()
	if st.BitProof.State != "verified" || st.BitProof.VerifiedFrames != 960 || st.BitProof.VerifiedTracks != 1 {
		t.Fatalf("expected BitProof verified (960 frames, 1 track), got %+v", st.BitProof)
	}
}
