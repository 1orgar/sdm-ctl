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

// SetAltsetGuard enables or disables clickless DSD/PCM UAC2 Altset transition protection (H15).
// When enabled, switching between PCM and Native DSD/DoP (or changing DSD rates) injects 15ms of
// out-of-band zero-DC silence (0x69 / 0x05·FA / 0x00) and enforces a 25ms XMOS multiplexer settle window.
func (p *Player) SetAltsetGuard(enabled bool) {
	p.mu.Lock()
	p.altsetGuard = enabled
	p.mu.Unlock()
}

// AltsetGuard reports whether clickless DSD/PCM Altset protection is enabled.
func (p *Player) AltsetGuard() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.altsetGuard
}

func (p *Player) writeAltsetGuardSilence(sink AudioSink, outMode string, channels, alsaRate, durMs int) {
	if sink == nil || alsaRate <= 0 || durMs <= 0 {
		return
	}
	frameBytes := sink.FrameBytes()
	if frameBytes <= 0 {
		return
	}
	totalFrames := (alsaRate * durMs) / 1000
	if totalFrames < 64 {
		totalFrames = 64
	}
	if totalFrames%2 != 0 {
		totalFrames--
	}
	maxChunk := (len(p.holdArena) / frameBytes) &^ 1
	if maxChunk < 2 {
		return
	}
	for rem := totalFrames; rem >= 2; {
		n := rem
		if n > maxChunk {
			n = maxChunk
		}
		buf := p.holdArena[:n*frameBytes]
		fillClicklessSilence(buf, outMode, channels, n, frameBytes)
		if err := sink.WriteFrames(buf, n); err != nil {
			return
		}
		rem -= n
	}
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

const hardwareGateIdleDebounce = 1500 * time.Millisecond

func (p *Player) runHardwareGateNotifier(ch <-chan struct{}) {
	var (
		idleTimer   *time.Timer
		idleTimerCh <-chan time.Time
	)
	stopIdleTimer := func() {
		if idleTimer != nil {
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimerCh = nil
		}
	}

	for {
		select {
		case <-ch:
		case <-idleTimerCh:
			idleTimerCh = nil
			p.gateMu.Lock()
			want := p.hwStreamActive || p.hwWarmActive
			if !want && p.hwLastNotified {
				p.hwLastNotified = false
				p.gateForceIdle = false
				fn := p.onPlaybackState
				card := p.hwCardIndex
				p.gateMu.Unlock()
				if fn != nil {
					fn(false, card)
				}
				continue
			}
			p.gateMu.Unlock()
			continue
		}

		for {
			p.gateMu.Lock()
			want := p.hwStreamActive || p.hwWarmActive
			forceIdle := p.gateForceIdle
			if want {
				p.gateForceIdle = false
				stopIdleTimer()
				if p.hwLastNotified {
					p.gateMu.Unlock()
					break
				}
				p.hwLastNotified = true
				fn := p.onPlaybackState
				card := p.hwCardIndex
				p.gateMu.Unlock()
				if fn != nil {
					fn(true, card)
				}
				continue
			}

			if !p.hwLastNotified {
				p.gateForceIdle = false
				stopIdleTimer()
				p.gateMu.Unlock()
				break
			}
			if forceIdle {
				p.hwLastNotified = false
				p.gateForceIdle = false
				stopIdleTimer()
				fn := p.onPlaybackState
				card := p.hwCardIndex
				p.gateMu.Unlock()
				if fn != nil {
					fn(false, card)
				}
				continue
			}
			// Keep DarkGate & USB runtime PM steady across inter-track and UAC2 Altset transitions.
			if idleTimerCh == nil {
				if idleTimer == nil {
					idleTimer = time.NewTimer(hardwareGateIdleDebounce)
				} else {
					idleTimer.Reset(hardwareGateIdleDebounce)
				}
				idleTimerCh = idleTimer.C
			}
			p.gateMu.Unlock()
			break
		}
	}
}

func (p *Player) setStreamHardwareActive(active bool, cardIndex int) {
	p.gateMu.Lock()
	p.hwStreamActive = active
	if active {
		p.gateForceIdle = false
	}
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
	if active {
		p.gateForceIdle = false
	}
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

func (p *Player) flushHardwareGateIdle() {
	p.gateMu.Lock()
	p.hwStreamActive = false
	p.hwWarmActive = false
	p.gateForceIdle = true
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

func is48kClockFamily(alsaRate int) bool {
	return alsaRate > 0 && alsaRate%48000 == 0 && alsaRate%44100 != 0
}

func dacSupportsFormatName(dacFormats []string, want string) bool {
	for _, f := range dacFormats {
		if f == want {
			return true
		}
	}
	return false
}

// needsBaseRatePCMPrimer reports whether the UAC2 XMOS/AKM/ESS clock mux & 64fs I2S bit-framing
// divider must be primed before opening target rate:
//  1. Cold start (prevRate == 0) into high-rate PCM (>= 352.8 kHz) or into DSD ("native" / "dop"),
//     guaranteeing MCLK crystal selection and clean I2S/DEM framing right after boot or hot-plug.
//  2. Transitioning from DSD ("native" or "dop") into high-rate PCM (>= 176.4 kHz).
//  3. Any rate change (prevRate != alsaRate, including same-grid 176.4 -> 352.8 -> 705.6 kHz and
//     96 -> 384 -> 768 kHz) entering >= 352.8 kHz high-speed NOS PCM.
//  4. Crossing MCLK crystal oscillator families (45.1584 MHz <-> 49.1520 MHz) when either side uses
//     Native DSD (Altset 3), DoP, or >= 176.4 kHz high-speed PCM.
func needsBaseRatePCMPrimer(prevMode string, prevRate int, outMode string, alsaRate int) bool {
	if alsaRate <= 0 {
		return false
	}
	if prevRate <= 0 {
		return outMode == "native" || outMode == "dop" || (outMode == "pcm" && alsaRate >= 352800)
	}
	if (prevMode == "native" || prevMode == "dop") && outMode == "pcm" && alsaRate >= 176400 {
		return true
	}
	if outMode == "pcm" && alsaRate >= 352800 && prevRate != alsaRate {
		return true
	}
	if is48kClockFamily(prevRate) != is48kClockFamily(alsaRate) {
		if outMode == "native" || outMode == "dop" ||
			prevMode == "native" || prevMode == "dop" ||
			alsaRate >= 176400 || prevRate >= 176400 {
			return true
		}
	}
	return false
}

// runUAC2ClockAndFramingPrimer primes the USB Audio Class 2.0 interface before opening the target stream:
//   - Mode A (Target-Rate Altset 2 S24_3LE Primer): when entering high-rate PCM (>= 352.8 kHz) in FmtS32LE
//     (Altset 1), neither side is Native DSD (Altset 3), and the DAC advertises S24_3LE (Altset 2 — e.g.
//     Topping E30 II Lite, SMSL, Gustard), opens FmtS24_3LE directly at targetALSARate (no 44.1/48 kHz
//     display jump!), clocks 42 ms of zero-DC PCM with ImmediateStart, closes Altset 2, and waits 75 ms
//     so the subsequent FmtS32LE open forces USB SET_INTERFACE(1, 1) on an already-locked target MCLK.
//   - Mode B (Base-Rate 44.1 / 48.0 kHz Altset 1 MCLK-Mux Primer): used whenever Native DSD (Altset 3)
//     is involved (XMOS XU208 switches GPIO MCLK_SEL only via base-rate Altset 1) or as automatic fallback
//     on single-Altset 32-bit-only DDCs (e.g. Singxer SU-2).
func (p *Player) runUAC2ClockAndFramingPrimer(
	opts PlayOptions,
	primaryTargetFmt uint32,
	prevMode, outMode string,
	channels, targetALSARate int,
) {
	postDrainWait := 65 * time.Millisecond
	if targetALSARate >= 352800 || outMode == "native" || outMode == "dop" {
		postDrainWait = 75 * time.Millisecond
	}

	canTryTargetRateAltset2 := outMode == "pcm" &&
		prevMode != "native" &&
		targetALSARate >= 352800 &&
		primaryTargetFmt == FmtS32LE &&
		dacSupportsFormatName(opts.DACFormats, "S24_3LE")

	if canTryTargetRateAltset2 {
		primerSink, err := p.openSinkFn(SinkConfig{
			CardIndex:      opts.CardIndex,
			Format:         FmtS24_3LE,
			Channels:       channels,
			Rate:           targetALSARate,
			BufferPreset:   opts.BufferPreset,
			IOMode:         IOModeRW,
			ImmediateStart: true,
		})
		if err == nil {
			p.writeAltsetGuardSilence(primerSink, "pcm", channels, targetALSARate, 42)
			_ = primerSink.Drain()
			_ = primerSink.Close()
			if p.logger != nil {
				p.logger.Info("executed UAC2 Altset 2 target-rate framing primer",
					"primer_rate", targetALSARate,
					"primer_fmt", "S24_3LE",
					"target_fmt", FormatName(primaryTargetFmt),
				)
			}
			time.Sleep(postDrainWait)
			return
		}
	}

	primerRate := 44100
	if is48kClockFamily(targetALSARate) {
		primerRate = 48000
	}
	for _, primerFmt := range []uint32{FmtS32LE, FmtS24_3LE, FmtS16LE} {
		primerSink, err := p.openSinkFn(SinkConfig{
			CardIndex:      opts.CardIndex,
			Format:         primerFmt,
			Channels:       channels,
			Rate:           primerRate,
			BufferPreset:   opts.BufferPreset,
			IOMode:         IOModeRW,
			ImmediateStart: true,
		})
		if err != nil {
			continue
		}
		p.writeAltsetGuardSilence(primerSink, "pcm", channels, primerRate, 42)
		_ = primerSink.Drain()
		_ = primerSink.Close()
		if p.logger != nil {
			p.logger.Info("executed UAC2 Altset 1 base-rate MCLK primer",
				"primer_rate", primerRate,
				"primer_fmt", FormatName(primerFmt),
				"target_rate", targetALSARate,
			)
		}
		time.Sleep(postDrainWait)
		return
	}
}

func (p *Player) closeIncompatibleSink(sink AudioSink, outMode string, channels, alsaRate int) {
	if sink == nil {
		return
	}
	if p.AltsetGuard() {
		p.writeAltsetGuardSilence(sink, outMode, channels, alsaRate, 25)
	}
	_ = sink.Drain()
	_ = sink.Close()
	p.warmMu.Lock()
	p.lastHWOutMode = outMode
	p.lastHWRate = alsaRate
	p.lastHWCloseAt = time.Now()
	p.warmMu.Unlock()
}

// acquireOrOpenSink claims an already-open warm Clock-Hold ALSA sink in 0 ms when hardware parameters match,
// or smoothly drains/closes any incompatible warm sink and opens ALSA with zero-DC AltsetGuard protection.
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

		// Keep hardware gate engaged across the close -> settle -> reopen sequence.
		p.setStreamHardwareActive(true, opts.CardIndex)
		p.closeIncompatibleSink(w.sink, w.outMode, w.channels, w.rate)
		p.setWarmHardwareActive(false, w.cardIndex)
	}

	guardOn := p.AltsetGuard()
	p.warmMu.Lock()
	prevMode := p.lastHWOutMode
	prevRate := p.lastHWRate
	prevClose := p.lastHWCloseAt
	p.warmMu.Unlock()

	isModeSwitch := prevMode != "" && prevMode != outMode
	isRateSwitch := prevRate > 0 && prevRate != alsaRate
	isAltsetSwitch := isModeSwitch || isRateSwitch
	usePrimer := guardOn && needsBaseRatePCMPrimer(prevMode, prevRate, outMode, alsaRate)

	if guardOn && (isAltsetSwitch || usePrimer) && !prevClose.IsZero() {
		settle := 55 * time.Millisecond
		if usePrimer {
			settle = 85 * time.Millisecond
		} else if alsaRate >= 352800 || prevRate >= 352800 {
			settle = 75 * time.Millisecond
		} else if prevMode == "pcm" && outMode == "pcm" {
			settle = 30 * time.Millisecond
		}
		if wait := settle - time.Since(prevClose); wait > 0 {
			time.Sleep(wait)
		}
	}

	if usePrimer {
		var primaryFmt uint32
		if len(candidates) > 0 {
			primaryFmt = candidates[0]
		}
		p.setStreamHardwareActive(true, opts.CardIndex)
		p.runUAC2ClockAndFramingPrimer(opts, primaryFmt, prevMode, outMode, channels, alsaRate)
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
			p.warmMu.Lock()
			p.lastHWOutMode = outMode
			p.lastHWRate = alsaRate
			if guardOn && (isAltsetSwitch || outMode != "pcm") {
				p.altsetGuardCount++
			}
			p.warmMu.Unlock()

			p.setStreamHardwareActive(true, opts.CardIndex)
			if guardOn && (isAltsetSwitch || outMode != "pcm") {
				p.writeAltsetGuardSilence(newSink, outMode, channels, alsaRate, 25)
			}
			return newSink, false, nil
		}
	}
	p.setStreamHardwareActive(false, opts.CardIndex)
	return nil, false, openErr
}

// releaseOrParkSink parks sink in the zero-DC Clock-Hold keeper when allowHold is true and ClockHoldDuration > 0,
// or closes sink cleanly otherwise.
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
			if p.AltsetGuard() && (outMode == "native" || outMode == "dop") {
				// Even on hard stop of DSD, flush a tiny 10ms 0x69 zero-DC guard if hardware is still alive.
				p.writeAltsetGuardSilence(sink, outMode, channels, alsaRate, 10)
			}
			_ = sink.Drop()
		} else {
			if p.AltsetGuard() {
				p.writeAltsetGuardSilence(sink, outMode, channels, alsaRate, 25)
			}
			_ = sink.Drain()
		}
		_ = sink.Close()
		p.warmMu.Lock()
		p.lastHWOutMode = outMode
		p.lastHWRate = alsaRate
		p.lastHWCloseAt = time.Now()
		p.warmMu.Unlock()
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

	p.dispatchWarmHoldJob(func() {
		p.runWarmClockHoldLoop(holdCtx, w)
	})
}

func (p *Player) runWarmClockHoldLoop(ctx context.Context, w *warmALSASink) {
	defer close(w.done)

	frameBytes := w.sink.FrameBytes()
	if frameBytes <= 0 {
		frameBytes = 8
	}
	// ~20 ms silence quantum (122.8 KB @ 768 kHz DSD512 48x), strictly even number of frames
	// so DoP 0x05/0xFA alternating marker parity never shifts!
	frames := w.rate / 50
	if frames < 256 {
		frames = 256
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

	nomDur := 20 * time.Millisecond
	if w.rate > 0 {
		if d := time.Duration(int64(frames) * int64(time.Second) / int64(w.rate)); d > time.Millisecond {
			nomDur = d
		}
	}

	// Maintain a crisp ~40ms zero-DC silence cushion (2 x 20ms chunks) so DSD512 768kHz never underruns
	// during Clock-Hold while keeping next-track handoff latency <40ms!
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
		if chunksWritten >= 2 && elapsed < nomDur {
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
		if p.AltsetGuard() {
			p.writeAltsetGuardSilence(w.sink, w.outMode, w.channels, w.rate, 20)
		}
		_ = w.sink.Drain()
		_ = w.sink.Close()
		p.warmMu.Lock()
		p.lastHWOutMode = w.outMode
		p.lastHWRate = w.rate
		p.lastHWCloseAt = time.Now()
		p.warmMu.Unlock()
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
