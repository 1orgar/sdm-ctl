package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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

func TestTrackTransitionPreemptionKeepsWarmSinkZeroDropAndIdempotentPlay(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	pl.SetClockHold(3 * time.Second)
	pl.SetAltsetGuard(true)
	defer pl.Stop()

	var (
		mu          sync.Mutex
		sinks       []*recordingSink
		gateOffHits int
	)
	pl.SetPlaybackStateHook(func(active bool, _ int) {
		if !active {
			mu.Lock()
			gateOffHits++
			mu.Unlock()
		}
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
		DACFormats:   []string{"DSD_U32_BE", "S32_LE"},
	}

	// 1. SDM-Link DSD512 manual track skip (Stream 1 preempted mid-stream by Stream 2):
	pr1, pw1 := io.Pipe()
	if err := pl.PlayRawFrameStream(opts, "sdmlink", "DSD512 Track 1", "SDM-Link", pr1, FmtDSDU32BE, 2, 705600, true, nil); err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte{0x69}, 512*8)
	if _, err := pw1.Write(chunk); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	// Preempt mid-stream with Track 2 at the same DSD512 705.6 kHz rate:
	pr2, pw2 := io.Pipe()
	done2 := make(chan struct{})
	if err := pl.PlayRawFrameStream(opts, "sdmlink", "DSD512 Track 2", "SDM-Link", pr2, FmtDSDU32BE, 2, 705600, true, func(error) {
		close(done2)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pw2.Write(chunk); err != nil {
		t.Fatal(err)
	}
	_ = pw2.Close()
	<-done2

	mu.Lock()
	if len(sinks) != 2 {
		mu.Unlock()
		t.Fatalf("expected cold-start 44.1k primer + 1 warm DSD512 ALSA sink across SDM-Link skip, got %d opens", len(sinks))
	}
	if !sinks[0].cfg.ImmediateStart || sinks[0].cfg.Format != FmtS32LE || sinks[0].cfg.Rate != 44100 {
		cfg0 := sinks[0].cfg
		mu.Unlock()
		t.Fatalf("expected sinks[0] to be 44.1k ImmediateStart primer, got %+v", cfg0)
	}
	sinks[1].mu.Lock()
	dropped, closed := sinks[1].dropped, sinks[1].closed
	sinks[1].mu.Unlock()
	offHits := gateOffHits
	mu.Unlock()

	if dropped != 0 || closed != 0 || offHits != 0 {
		t.Fatalf("expected 0 Drop(), 0 Close(), 0 DarkGate flaps across DSD512 skip; got drop=%d close=%d gateOff=%d",
			dropped, closed, offHits)
	}

	// 2. UPnP SOAP Stop -> Load -> duplicate Play (3ms apart) must preserve warm sink & ignore duplicate Play:
	wavA := makeTestWAV(44100, 44100) // 1.0s
	var httpHits int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		httpHits++
		mu.Unlock()
		http.ServeContent(w, r, "a.wav", time.Now(), bytes.NewReader(wavA))
	}))
	defer ts.Close()

	pl.Load(ts.URL+"/a.wav", "UPnP A")
	if err := pl.Play(opts); err != nil {
		t.Fatal(err)
	}
	// Duplicate SOAP Play 2ms later for the exact same URI must be a no-op!
	time.Sleep(2 * time.Millisecond)
	if err := pl.Play(opts); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	// Soft UPnP SOAP Stop -> Load -> Play Track B at same 44.1 kHz rate:
	pl.StopKeepWarm()
	pl.Load(ts.URL+"/b.wav", "UPnP B")
	if err := pl.Play(opts); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)

	mu.Lock()
	totalOpens := len(sinks) // sink[0] = primer, sink[1] = DSD512, sink[2] = 44.1k WAV reused across UPnP A -> SOAP Stop -> UPnP B!
	var s2Drop, s2Close int
	if len(sinks) >= 3 {
		sinks[2].mu.Lock()
		s2Drop, s2Close = sinks[2].dropped, sinks[2].closed
		sinks[2].mu.Unlock()
	}
	hits := httpHits
	offHits2 := gateOffHits
	mu.Unlock()

	if totalOpens != 3 || s2Drop != 0 || s2Close != 0 || hits != 2 || offHits2 != 0 {
		t.Fatalf("UPnP warm transition failed: totalOpens=%d (want 3), s2Drop=%d, s2Close=%d, httpHits=%d (want 2), gateOff=%d",
			totalOpens, s2Drop, s2Close, hits, offHits2)
	}
}

type failingSink struct {
	recordingSink
	failErr error
}

func (s *failingSink) WriteFrames(_ []byte, _ int) error {
	return s.failErr
}

func TestPlayRawFrameLoopWriteErrorClosesReaderAndUnblocksWriter(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	defer pl.Stop()

	pl.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		return &failingSink{
			recordingSink: recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels},
			failErr:       errors.New("simulated alsa write failure"),
		}, nil
	}

	pr, pw := io.Pipe()
	endCh := make(chan error, 1)
	opts := PlayOptions{
		CardIndex:    1,
		DSDMode:      "native",
		BufferPreset: BufferPresetBalanced,
		IOMode:       IOModeMMAP,
		DACFormats:   []string{"DSD_U32_BE"},
	}
	if err := pl.PlayRawFrameStream(opts, "sdmlink", "Fail Stream", "SDM-Link", pr, FmtDSDU32BE, 2, 705600, true, func(err error) {
		endCh <- err
	}); err != nil {
		t.Fatal(err)
	}

	// Writer continuously pushes chunks; once WriteFrames errors, playRawFrameLoop MUST close pr so pw.Write unblocks with ErrClosedPipe!
	writerErrCh := make(chan error, 1)
	go func() {
		chunk := bytes.Repeat([]byte{0x69}, 4096)
		for i := 0; i < 64; i++ {
			if _, err := pw.Write(chunk); err != nil {
				writerErrCh <- err
				return
			}
		}
		writerErrCh <- nil
	}()

	select {
	case wErr := <-writerErrCh:
		if !errors.Is(wErr, io.ErrClosedPipe) {
			t.Fatalf("expected pw.Write to unblock with io.ErrClosedPipe, got %v", wErr)
		}
	case <-time.After(500 * time.Millisecond):
		_ = pw.Close()
		t.Fatal("deadlock: pw.Write stayed blocked after playRawFrameLoop WriteFrames failure")
	}

	select {
	case pErr := <-endCh:
		if pErr == nil {
			t.Fatal("expected non-nil playErr on WriteFrames failure")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("playRawFrameLoop did not finish")
	}
}

func makeTestDoPWAV(rate, frames int) []byte {
	dataSize := frames * 2 * 3 // 24-bit stereo DoP (6 bytes/frame)
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate*6))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(6))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(24))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	payload := make([]byte, dataSize)
	for f := 0; f < frames; f++ {
		marker := byte(0x05)
		if f&1 == 1 {
			marker = 0xFA
		}
		for ch := 0; ch < 2; ch++ {
			off := (f*2 + ch) * 3
			payload[off+0] = 0x69
			payload[off+1] = 0x69
			payload[off+2] = marker
		}
	}
	buf.Write(payload)
	return buf.Bytes()
}

func TestBaseRateAltset1PCMPrimerOnCrossFamilyDSDAndHighRateNOSPCM(t *testing.T) {
	// 1. Decision matrix verification for needsBaseRatePCMPrimer:
	cases := []struct {
		name     string
		prevMode string
		prevRate int
		outMode  string
		alsaRate int
		want     bool
	}{
		{"cold start Native DSD512 44.1k", "", 0, "native", 705600, true},
		{"cold start Native DSD512 48k", "", 0, "native", 768000, true},
		{"cold start HQ NOS PCM 768k", "", 0, "pcm", 768000, true},
		{"cold start base PCM 96k", "", 0, "pcm", 96000, false},
		{"same-family Native DSD512 44.1k -> 44.1k", "native", 705600, "native", 705600, false},
		{"same-family Native DSD256 -> DSD512 44.1k", "native", 352800, "native", 705600, false},
		{"cross-family Native DSD512 705.6k -> 768k", "native", 705600, "native", 768000, true},
		{"cross-family Native DSD512 768k -> 705.6k", "native", 768000, "native", 705600, true},
		{"same-family Native DSD512 768k -> NOS PCM 768k", "native", 768000, "pcm", 768000, true},
		{"cross-family DoP 352.8k -> NOS PCM 768k", "dop", 352800, "pcm", 768000, true},
		{"same-family NOS PCM 176.4k -> NOS PCM 352.8k", "pcm", 176400, "pcm", 352800, true},
		{"same-family base PCM 96k -> NOS PCM 768k", "pcm", 96000, "pcm", 768000, true},
		{"same-family NOS PCM 768k -> NOS PCM 768k", "pcm", 768000, "pcm", 768000, false},
		{"same-family Native DSD512 705.6k -> base PCM 44.1k", "native", 705600, "pcm", 44100, false},
		{"cross-family NOS PCM 705.6k -> NOS PCM 768k", "pcm", 705600, "pcm", 768000, true},
		{"cross-family base PCM 44.1k -> base PCM 48k", "pcm", 44100, "pcm", 48000, false},
	}
	for _, tc := range cases {
		if got := needsBaseRatePCMPrimer(tc.prevMode, tc.prevRate, tc.outMode, tc.alsaRate); got != tc.want {
			t.Fatalf("%s: needsBaseRatePCMPrimer(%q, %d, %q, %d) = %v, want %v",
				tc.name, tc.prevMode, tc.prevRate, tc.outMode, tc.alsaRate, got, tc.want)
		}
	}

	// 2. End-to-end sink opening sequence on 32-bit-only single-Altset DDC (DACFormats without S24_3LE):
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	pl.SetClockHold(2 * time.Second)
	pl.SetAltsetGuard(true)
	defer pl.Stop()

	var (
		mu    sync.Mutex
		sinks []*recordingSink
	)
	pl.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		s := &recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels}
		mu.Lock()
		sinks = append(sinks, s)
		mu.Unlock()
		return s, nil
	}

	optsNative := PlayOptions{
		CardIndex:    1,
		DSDMode:      "native",
		BufferPreset: BufferPresetBalanced,
		IOMode:       IOModeMMAP,
		DACFormats:   []string{"DSD_U32_BE", "S32_LE"},
	}
	dsdChunk := bytes.Repeat([]byte{0x69}, 512*8)

	// Step A: Cold start Native DSD512 @ 705,600 Hz (44.1k crystal, 22.5792 MHz):
	// Must run cold-start 44,100 Hz S32_LE primer (sinks[0]) -> 705,600 Hz DSD (sinks[1]).
	doneA := make(chan struct{})
	if err := pl.PlayRawFrameStream(optsNative, "sdmlink", "Like Flames (44.1k)", "SDM-Link",
		bytes.NewReader(dsdChunk), FmtDSDU32BE, 2, 705600, true, func(error) { close(doneA) }); err != nil {
		t.Fatal(err)
	}
	<-doneA

	// Step B: Switch directly to Native DSD512 @ 768,000 Hz (48k crystal, 24.576 MHz):
	// Must execute intermediate Altset 1 FmtS32LE @ 48,000 Hz (IOModeRW, ImmediateStart) primer (sinks[2]) -> FmtDSDU32BE @ 768,000 Hz (sinks[3])!
	doneB := make(chan struct{})
	if err := pl.PlayRawFrameStream(optsNative, "sdmlink", "Prove (48k)", "SDM-Link",
		bytes.NewReader(dsdChunk), FmtDSDU32BE, 2, 768000, true, func(error) { close(doneB) }); err != nil {
		t.Fatal(err)
	}
	<-doneB

	mu.Lock()
	if len(sinks) != 4 {
		mu.Unlock()
		t.Fatalf("expected 4 sink opens (44.1k primer -> 705.6k DSD -> 48k primer -> 768k DSD), got %d", len(sinks))
	}
	coldPrimer := sinks[0]
	primer1 := sinks[2]
	target1 := sinks[3]
	mu.Unlock()

	if coldPrimer.cfg.Format != FmtS32LE || coldPrimer.cfg.Rate != 44100 || !coldPrimer.cfg.ImmediateStart {
		t.Fatalf("unexpected cold-start DSD primer: %+v", coldPrimer.cfg)
	}
	primer1.mu.Lock()
	p1Cfg, p1Frames, p1Drained, p1Closed := primer1.cfg, primer1.frames, primer1.drained, primer1.closed
	primer1.mu.Unlock()
	if p1Cfg.Format != FmtS32LE || p1Cfg.Rate != 48000 || p1Cfg.IOMode != IOModeRW || !p1Cfg.ImmediateStart || p1Frames < 2000 || p1Drained != 1 || p1Closed != 1 {
		t.Fatalf("unexpected cross-family DSD primer sink: cfg=%+v frames=%d drained=%d closed=%d",
			p1Cfg, p1Frames, p1Drained, p1Closed)
	}
	if target1.cfg.Format != FmtDSDU32BE || target1.cfg.Rate != 768000 {
		t.Fatalf("expected target DSD512 768k sink after primer, got %+v", target1.cfg)
	}

	// Step C: Play DoP @ 352,800 Hz (44.1k crystal) -> HQ NOS PCM @ 768,000 Hz (48k crystal):
	optsDoP := optsNative
	optsDoP.DSDMode = "dop"
	dopWAV := makeTestDoPWAV(352800, 256)
	doneC := make(chan struct{})
	if err := pl.PlayContainerStream(optsDoP, "upnp", "DoP 352.8k", io.NopCloser(bytes.NewReader(dopWAV)), "audio/wav", int64(len(dopWAV)), func(error) {
		close(doneC)
	}); err != nil {
		t.Fatal(err)
	}
	<-doneC

	pcmChunk := make([]byte, 512*8)
	doneD := make(chan struct{})
	if err := pl.PlayRawFrameStream(optsDoP, "sdmlink", "WINNER HQ NOS 768k", "SDM-Link",
		bytes.NewReader(pcmChunk), FmtS32LE, 2, 768000, false, func(error) { close(doneD) }); err != nil {
		t.Fatal(err)
	}
	<-doneD

	mu.Lock()
	if len(sinks) != 8 {
		mu.Unlock()
		t.Fatalf("expected 8 total sink opens after DoP 352.8k -> PCM 768k, got %d", len(sinks))
	}
	primer44 := sinks[4]
	dopSink := sinks[5]
	primer48 := sinks[6]
	nosSink := sinks[7]
	mu.Unlock()

	if primer44.cfg.Format != FmtS32LE || primer44.cfg.Rate != 44100 || !primer44.cfg.ImmediateStart || dopSink.cfg.Format != FmtS32LE || dopSink.cfg.Rate != 352800 {
		t.Fatalf("unexpected 44.1k primer / DoP 352.8k sequence: primer=%+v dop=%+v", primer44.cfg, dopSink.cfg)
	}
	primer48.mu.Lock()
	p48Cfg, p48Drained, p48Closed := primer48.cfg, primer48.drained, primer48.closed
	primer48.mu.Unlock()
	if p48Cfg.Format != FmtS32LE || p48Cfg.Rate != 48000 || p48Cfg.IOMode != IOModeRW || !p48Cfg.ImmediateStart || p48Drained != 1 || p48Closed != 1 {
		t.Fatalf("expected 48k S32_LE primer before 768k NOS PCM, got cfg=%+v drained=%d closed=%d", p48Cfg, p48Drained, p48Closed)
	}
	if nosSink.cfg.Format != FmtS32LE || nosSink.cfg.Rate != 768000 {
		t.Fatalf("expected 768k S32_LE NOS PCM target sink, got %+v", nosSink.cfg)
	}
}

func TestTargetRateAltset2S24PrimerSkipsBaseRateDetourOnDualAltsetDAC(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Topping E30 II Lite dual-Altset PCM profile (Altset 1 = S32_LE, Altset 2 = S24_3LE, Altset 3 = DSD_U32_BE):
	opts := PlayOptions{
		CardIndex:    1,
		DSDMode:      "native",
		BufferPreset: BufferPresetBalanced,
		IOMode:       IOModeMMAP,
		DACFormats:   []string{"S32_LE", "S24_3LE", "DSD_U32_BE"},
	}
	pcmChunk := make([]byte, 512*8)

	// 1. Cold start directly into HQ NOS 768 kHz S32_LE:
	// Must prime via Altset 2 (FmtS24_3LE @ 768,000 Hz, ImmediateStart) without dropping to 44.1/48 kHz!
	pl1 := New(logger)
	pl1.SetClockHold(2 * time.Second)
	pl1.SetAltsetGuard(true)
	defer pl1.Stop()

	var (
		mu1    sync.Mutex
		sinks1 []*recordingSink
	)
	pl1.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		s := &recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels}
		mu1.Lock()
		sinks1 = append(sinks1, s)
		mu1.Unlock()
		return s, nil
	}

	done1 := make(chan struct{})
	if err := pl1.PlayRawFrameStream(opts, "sdmlink", "Cold Start NOS 768k", "SDM-Link",
		bytes.NewReader(pcmChunk), FmtS32LE, 2, 768000, false, func(error) { close(done1) }); err != nil {
		t.Fatal(err)
	}
	<-done1

	mu1.Lock()
	if len(sinks1) != 2 {
		mu1.Unlock()
		t.Fatalf("expected 2 opens (768k S24_3LE primer -> 768k S32_LE target), got %d", len(sinks1))
	}
	cPrimer, cTarget := sinks1[0], sinks1[1]
	mu1.Unlock()

	if cPrimer.cfg.Format != FmtS24_3LE || cPrimer.cfg.Rate != 768000 || !cPrimer.cfg.ImmediateStart || cPrimer.cfg.IOMode != IOModeRW {
		t.Fatalf("expected target-rate 768k S24_3LE Altset 2 primer, got %+v", cPrimer.cfg)
	}
	if cTarget.cfg.Format != FmtS32LE || cTarget.cfg.Rate != 768000 {
		t.Fatalf("expected 768k S32_LE target sink, got %+v", cTarget.cfg)
	}

	// 2. Same-grid NOS rate step 176.4 kHz -> 352.8 kHz:
	// 176.4 kHz cold start opens directly (1 open), then -> 352.8 kHz primes via FmtS24_3LE @ 352,800 Hz (no 44.1 kHz detour)!
	pl2 := New(logger)
	pl2.SetClockHold(2 * time.Second)
	pl2.SetAltsetGuard(true)
	defer pl2.Stop()

	var (
		mu2    sync.Mutex
		sinks2 []*recordingSink
	)
	pl2.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		s := &recordingSink{cfg: cfg, frameBytes: BytesPerSample(cfg.Format) * cfg.Channels}
		mu2.Lock()
		sinks2 = append(sinks2, s)
		mu2.Unlock()
		return s, nil
	}

	doneA := make(chan struct{})
	if err := pl2.PlayRawFrameStream(opts, "sdmlink", "NOS 176.4k", "SDM-Link",
		bytes.NewReader(pcmChunk), FmtS32LE, 2, 176400, false, func(error) { close(doneA) }); err != nil {
		t.Fatal(err)
	}
	<-doneA

	doneB := make(chan struct{})
	if err := pl2.PlayRawFrameStream(opts, "sdmlink", "NOS 352.8k", "SDM-Link",
		bytes.NewReader(pcmChunk), FmtS32LE, 2, 352800, false, func(error) { close(doneB) }); err != nil {
		t.Fatal(err)
	}
	<-doneB

	mu2.Lock()
	if len(sinks2) != 3 {
		mu2.Unlock()
		t.Fatalf("expected 3 opens (176.4k S32_LE -> 352.8k S24_3LE primer -> 352.8k S32_LE), got %d", len(sinks2))
	}
	s176, s352Primer, s352Target := sinks2[0], sinks2[1], sinks2[2]
	mu2.Unlock()

	if s176.cfg.Format != FmtS32LE || s176.cfg.Rate != 176400 {
		t.Fatalf("unexpected 176.4k sink: %+v", s176.cfg)
	}
	if s352Primer.cfg.Format != FmtS24_3LE || s352Primer.cfg.Rate != 352800 || !s352Primer.cfg.ImmediateStart {
		t.Fatalf("expected same-grid 352.8k S24_3LE Altset 2 primer without 44.1k jump, got %+v", s352Primer.cfg)
	}
	if s352Target.cfg.Format != FmtS32LE || s352Target.cfg.Rate != 352800 {
		t.Fatalf("expected 352.8k S32_LE target sink, got %+v", s352Target.cfg)
	}
}
