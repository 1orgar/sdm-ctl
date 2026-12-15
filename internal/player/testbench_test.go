package player

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
	"testing"
)

func TestTestbenchSineJTestMultitoneAndDSD(t *testing.T) {
	// 1. Sine wave 1 kHz @ -6 dBFS
	src := newTestbenchFrameSource(TestbenchConfig{
		Signal:      "sine",
		FreqHz:      1000,
		LevelDB:     -6,
		SampleRate:  48000,
		ChannelMode: "left",
	}, FmtS32LE, 48000)

	buf := make([]byte, 480*8)
	n, err := src.ReadFrames(buf, 480)
	if err != nil || n != 480 {
		t.Fatalf("expected 480 sine frames, got %d err=%v", n, err)
	}
	var maxL, maxR int32
	for i := 0; i < n; i++ {
		l := int32(binary.LittleEndian.Uint32(buf[i*8 : i*8+4]))
		r := int32(binary.LittleEndian.Uint32(buf[i*8+4 : i*8+8]))
		if l < 0 {
			l = -l
		}
		if r < 0 {
			r = -r
		}
		if l > maxL {
			maxL = l
		}
		if r > maxR {
			maxR = r
		}
	}
	// -6 dBFS ~ 0.501 * 2^31
	expectedPeak := float64(1<<31) * math.Pow(10, -6.0/20.0)
	if math.Abs(float64(maxL)-expectedPeak)/expectedPeak > 0.02 {
		t.Fatalf("sine peak mismatch: got %d want ~%.0f", maxL, expectedPeak)
	}
	if maxR != 0 {
		t.Fatalf("expected silent right channel in left-only mode, got %d", maxR)
	}

	// 2. J-Test 24-bit
	jt := newTestbenchFrameSource(TestbenchConfig{Signal: "jtest", SampleRate: 48000}, FmtS32LE, 48000)
	if n, err := jt.ReadFrames(buf, 256); err != nil || n != 256 {
		t.Fatalf("jtest read failed: n=%d err=%v", n, err)
	}

	// 3. Multitone & Pink noise
	for _, sig := range []string{"multitone", "pink", "white"} {
		g := newTestbenchFrameSource(TestbenchConfig{Signal: sig, LevelDB: -12, SampleRate: 96000}, FmtS32LE, 96000)
		if n, err := g.ReadFrames(buf, 128); err != nil || n != 128 {
			t.Fatalf("%s read failed: n=%d err=%v", sig, n, err)
		}
	}

	// 4. Native DSD silence 0x69
	dsd := newTestbenchFrameSource(TestbenchConfig{Signal: "dsd_silence", SampleRate: 22579200}, FmtDSDU32BE, 705600)
	dsdBuf := make([]byte, 64*8)
	n, err = dsd.ReadFrames(dsdBuf, 64)
	if err != nil || n != 64 {
		t.Fatalf("dsd_silence failed: n=%d err=%v", n, err)
	}
	for i := 0; i < len(dsdBuf); i++ {
		if dsdBuf[i] != 0x69 {
			t.Fatalf("expected 0x69 DSD silence byte at %d, got 0x%02x", i, dsdBuf[i])
		}
	}
}

func TestRunDACRateSweepWithMockSink(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl := New(logger)
	pl.openSinkFn = func(cfg SinkConfig) (AudioSink, error) {
		return &recordingSink{
			cfg:        cfg,
			frameBytes: BytesPerSample(cfg.Format) * cfg.Channels,
		}, nil
	}

	results := pl.RunDACRateSweep(context.Background(), PlayOptions{
		CardIndex:  1,
		DACFormats: []string{"S32_LE", "DSD_U32_BE"},
	}, 768000, true)

	if len(results) != 14 { // 10 PCM + 4 DSD
		t.Fatalf("expected 14 sweep cases, got %d", len(results))
	}
	for _, r := range results {
		if !r.OK {
			t.Fatalf("sweep case %s failed: %s", r.Label, r.Error)
		}
	}
}
