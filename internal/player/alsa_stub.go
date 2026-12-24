//go:build !linux

package player

import (
	"errors"
	"sync"
	"time"
)

// SinkConfig describes hardware stream parameters requested for the ALSA PCM device.
type SinkConfig struct {
	CardIndex      int
	Format         uint32
	Channels       int
	Rate           int
	BufferPreset   string
	IOMode         string
	ImmediateStart bool
}

// AudioSink is a direct hardware PCM/DSD output stream.
type AudioSink interface {
	WriteFrames(buf []byte, frames int) error
	PeriodFrames() int
	BufferFrames() int
	FrameBytes() int
	Format() uint32
	ActualIOMode() string
	Drop() error
	Drain() error
	Close() error
}

type stubALSASink struct {
	cfg        SinkConfig
	frameBytes int
	mu         sync.Mutex
	closed     bool
}

// OpenALSASink returns a real-time paced virtual sink on non-Linux hosts (macOS local dev).
func OpenALSASink(cfg SinkConfig) (AudioSink, error) {
	if cfg.IOMode == "" {
		cfg.IOMode = IOModeRW
	}
	return &stubALSASink{
		cfg:        cfg,
		frameBytes: BytesPerSample(cfg.Format) * cfg.Channels,
	}, nil
}

func (s *stubALSASink) PeriodFrames() int {
	periodMs, _ := BufferTargets(s.cfg.BufferPreset)
	return max(512, (s.cfg.Rate*periodMs)/1000)
}
func (s *stubALSASink) BufferFrames() int {
	_, periods := BufferTargets(s.cfg.BufferPreset)
	return s.PeriodFrames() * periods
}
func (s *stubALSASink) FrameBytes() int      { return s.frameBytes }
func (s *stubALSASink) Format() uint32       { return s.cfg.Format }
func (s *stubALSASink) ActualIOMode() string { return s.cfg.IOMode }

func (s *stubALSASink) WriteFrames(_ []byte, frames int) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errors.New("stub sink closed")
	}
	if s.cfg.Rate > 0 && frames > 0 {
		dur := time.Duration(float64(frames) / float64(s.cfg.Rate) * float64(time.Second))
		time.Sleep(dur)
	}
	return nil
}

func (s *stubALSASink) Drop() error  { return nil }
func (s *stubALSASink) Drain() error { return nil }
func (s *stubALSASink) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}
