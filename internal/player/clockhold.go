package player

import (
	"context"
	"time"
)

type warmALSASink struct {
	sink         AudioSink
	cardIndex    int
	format       uint32
	outMode      string // "pcm", "native", "dop"
	channels     int
	rate         int
	bufferPreset string
	ioMode       string
	expiresAt    time.Time
	cancel       context.CancelFunc
	done         chan struct{}
}

// SetClockHold configures the universal ALSA DAC PLL Clock-Hold window (0 disables inter-track warm hold).
func (p *Player) SetClockHold(d time.Duration) {
	if d < 0 {
		d = 0
	}
	p.mu.Lock()
	p.clockHoldDur = d
	p.mu.Unlock()
	if d == 0 {
		p.CloseWarmSink()
	}
}

// ClockHoldDuration returns the active universal Clock-Hold duration.
func (p *Player) ClockHoldDuration() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clockHoldDur
}

// SetPlaybackStateHook registers an instant serialized callback invoked whenever ALSA hardware
// transitions between IDLE and ACTIVE (covering both real streaming and Clock-Hold).
func (p *Player) SetPlaybackStateHook(fn func(active bool, cardIndex int)) {
	p.gateMu.Lock()
	p.onPlaybackState = fn
	if p.gateWakeCh == nil {
		p.gateWakeCh = make(chan struct{}, 1)
	}
	ch := p.gateWakeCh
	p.gateMu.Unlock()

	p.gateWorkerOnce.Do(func() {
		go p.runHardwareGateNotifier(ch)
	})
}

func (p *Player) runHardwareGateNotifier(ch <-chan struct{}) {
	for range ch {
		for {
			p.gateMu.Lock()
			want := p.hwStreamActive || p.hwWarmActive
			if want == p.hwLastNotified {
				p.gateMu.Unlock()
				break
			}
			p.hwLastNotified = want
			fn := p.onPlaybackState
			card := p.hwCardIndex
			p.gateMu.Unlock()

			if fn != nil {
				fn(want, card)
			}
		}
	}
}

func (p *Player) setStreamHardwareActive(active bool, cardIndex int) {
	p.gateMu.Lock()
	p.hwStreamActive = active
	if cardIndex >= 0 {
		p.hwCardIndex = cardIndex
	}
	ch := p.gateWakeCh
	p.gateMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (p *Player) setWarmHardwareActive(active bool, cardIndex int) {
	p.gateMu.Lock()
	p.hwWarmActive = active
	if cardIndex >= 0 {
		p.hwCardIndex = cardIndex
	}
	ch := p.gateWakeCh
	p.gateMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// CloseWarmSink immediately stops any background Clock-Hold silence feeder and closes the warm ALSA sink.
func (p *Player) CloseWarmSink() {
	p.warmMu.Lock()
	w := p.warm
	p.warm = nil
	p.warmMu.Unlock()

	if w != nil {
		w.cancel()
		<-w.done
		_ = w.sink.Drop()
		_ = w.sink.Close()
		p.setWarmHardwareActive(false, w.cardIndex)
	}
}

func (p *Player) warmClockHoldStatus() (active bool, remMs int, fmtName string, rate int) {
	p.warmMu.Lock()
	w := p.warm
	p.warmMu.Unlock()
	if w == nil {
		return false, 0, "", 0
	}
	rem := time.Until(w.expiresAt).Milliseconds()
	if rem <= 0 {
		return false, 0, "", 0
	}
	return true, int(rem), FormatName(w.format), w.rate
}

// acquireOrOpenSink claims an already-open warm Clock-Hold ALSA sink in 0 ms when hardware parameters match,
// or closes any incompatible warm sink and opens ALSA fresh.
func (p *Player) acquireOrOpenSink(
	opts PlayOptions,
	candidates []uint32,
	outMode string,
	channels, alsaRate int,
) (AudioSink, bool, error) {
	p.warmMu.Lock()
	w := p.warm
	p.warm = nil
	p.warmMu.Unlock()

	if w != nil {
		w.cancel()
		<-w.done

		matched := false
		if w.cardIndex == opts.CardIndex &&
			w.channels == channels &&
			w.rate == alsaRate &&
			w.outMode == outMode &&
			w.bufferPreset == opts.BufferPreset &&
			w.ioMode == opts.IOMode {
			for _, c := range candidates {
				if c == w.format {
					matched = true
					break
				}
			}
		}

		if matched {
			p.setStreamHardwareActive(true, opts.CardIndex)
			p.setWarmHardwareActive(false, opts.CardIndex)
			if p.logger != nil {
				p.logger.Info("claimed warm PLL-locked ALSA sink (0ms Clock-Hold handoff)",
					"format", FormatName(w.format),
					"out_mode", outMode,
					"rate", alsaRate,
				)
			}
			return w.sink, true, nil
		}

		_ = w.sink.Drain()
		_ = w.sink.Close()
		p.setWarmHardwareActive(false, w.cardIndex)
	}

	var (
		newSink AudioSink
		openErr error
	)
	for _, f := range candidates {
		newSink, openErr = p.openSinkFn(SinkConfig{
			CardIndex:    opts.CardIndex,
			Format:       f,
			Channels:     channels,
			Rate:         alsaRate,
			BufferPreset: opts.BufferPreset,
			IOMode:       opts.IOMode,
		})
		if openErr == nil {
			p.setStreamHardwareActive(true, opts.CardIndex)
			return newSink, false, nil
		}
	}
	return nil, false, openErr
}

// releaseOrParkSink parks sink in the zero-DC Clock-Hold keeper when allowHold is true and ClockHoldDuration > 0,
// or closes sink immediately otherwise.
func (p *Player) releaseOrParkSink(
	sink AudioSink,
	opts PlayOptions,
	outMode string,
	channels, alsaRate int,
	allowHold bool,
	dropOnClose bool,
) {
	if sink == nil {
		p.setStreamHardwareActive(false, opts.CardIndex)
		return
	}

	holdDur := p.ClockHoldDuration()
	if !allowHold || holdDur <= 0 {
		if dropOnClose {
			_ = sink.Drop()
		} else {
			_ = sink.Drain()
		}
		_ = sink.Close()
		p.setStreamHardwareActive(false, opts.CardIndex)
		return
	}

	// Replace any older warm sink first (defensive).
	p.CloseWarmSink()

	holdCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := &warmALSASink{
		sink:         sink,
		cardIndex:    opts.CardIndex,
		format:       sink.Format(),
		outMode:      outMode,
		channels:     channels,
		rate:         alsaRate,
		bufferPreset: opts.BufferPreset,
		ioMode:       opts.IOMode,
		expiresAt:    time.Now().Add(holdDur),
		cancel:       cancel,
		done:         done,
	}

	p.warmMu.Lock()
	p.warm = w
	p.warmMu.Unlock()

	p.setWarmHardwareActive(true, opts.CardIndex)
	p.setStreamHardwareActive(false, opts.CardIndex)

	go p.runWarmClockHoldLoop(holdCtx, w)
}

func (p *Player) runWarmClockHoldLoop(ctx context.Context, w *warmALSASink) {
	defer close(w.done)

	frameBytes := w.sink.FrameBytes()
	if frameBytes <= 0 {
		frameBytes = 8
	}
	// ~10 ms silence quantum, strictly even number of frames so DoP 0x05/0xFA alternating marker parity never shifts!
	frames := w.rate / 100
	if frames < 128 {
		frames = 128
	}
	maxFrames := len(p.holdArena) / frameBytes
	if maxFrames < 2 {
		return
	}
	if frames > maxFrames {
		frames = maxFrames
	}
	if frames%2 != 0 {
		frames--
	}
	nBytes := frames * frameBytes
	buf := p.holdArena[:nBytes]
	fillClicklessSilence(buf, w.outMode, w.channels, frames, frameBytes)

	nomDur := 10 * time.Millisecond
	if w.rate > 0 {
		if d := time.Duration(int64(frames) * int64(time.Second) / int64(w.rate)); d > time.Millisecond {
			nomDur = d
		}
	}

	// Keep a crisp ~25-30ms silence cushion rather than stuffing a 500ms ALSA buffer full of silence,
	// so the next track starts with <30ms latency upon claiming the warm sink!
	chunksWritten := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if time.Now().After(w.expiresAt) {
			break
		}
		t0 := time.Now()
		if err := w.sink.WriteFrames(buf, frames); err != nil {
			break
		}
		chunksWritten++
		elapsed := time.Since(t0)
		if chunksWritten >= 3 && elapsed < nomDur {
			wait := nomDur - elapsed
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}

	// Hold window expired naturally without a new track claiming w: detach & close cleanly.
	p.warmMu.Lock()
	stillOwned := p.warm == w
	if stillOwned {
		p.warm = nil
	}
	p.warmMu.Unlock()

	if stillOwned {
		_ = w.sink.Drain()
		_ = w.sink.Close()
		p.setWarmHardwareActive(false, w.cardIndex)
	}
}

// fillClicklessSilence fills buf (frames * frameBytes, frames should be even for DoP)
// with zero-DC digital silence matching the active DAC output mode:
//   - "native" (DSD_U32_BE/LE): 0x69 balanced 1-bit PDM silence
//   - "dop"    (S32_LE DoP):    alternating 0x05696900 / 0xFA696900 markers per frame
//   - "pcm"    (S16/S24/S32):   0x00 PCM silence
func fillClicklessSilence(buf []byte, outMode string, channels, frames, frameBytes int) {
	switch outMode {
	case "native":
		for i := range buf {
			buf[i] = 0x69
		}
	case "dop":
		if channels > 0 && frameBytes == channels*4 {
			off := 0
			for f := 0; f < frames; f++ {
				marker := byte(0x05)
				if f&1 == 1 {
					marker = 0xFA
				}
				for ch := 0; ch < channels; ch++ {
					buf[off+0] = 0x00
					buf[off+1] = 0x69
					buf[off+2] = 0x69
					buf[off+3] = marker
					off += 4
				}
			}
			return
		}
		for i := range buf {
			buf[i] = 0
		}
	default:
		for i := range buf {
			buf[i] = 0
		}
	}
}

// dmaBufIn returns a zero-allocation slice from Player's pre-pinned 256 KB input DMA arena.
func (p *Player) dmaBufIn(n int) []byte {
	if n <= len(p.dmaArenaIn) {
		return p.dmaArenaIn[:n]
	}
	return make([]byte, n)
}

// dmaBufOut returns a zero-allocation slice from Player's pre-pinned 256 KB output DMA arena.
func (p *Player) dmaBufOut(n int) []byte {
	if n <= len(p.dmaArenaOut) {
		return p.dmaArenaOut[:n]
	}
	return make([]byte, n)
}
