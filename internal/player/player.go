package player

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/rt"
)

// Status represents the live state of the built-in bit-perfect ALSA player.
type Status struct {
	State      string  `json:"state"`            // "play", "pause", "stop"
	Source     string  `json:"source,omitempty"` // "upnp" or "airplay"
	URI        string  `json:"uri,omitempty"`
	Title      string  `json:"title,omitempty"`
	StreamKind string  `json:"stream_kind,omitempty"` // "DFF", "DSF", "WAV", "FLAC", "AIFF", "LPCM", "RAOP"
	IsDoPInput bool    `json:"is_dop_input,omitempty"`
	InputPath  string  `json:"input_path,omitempty"`  // e.g. "WAV · DoP DSD128 (352.8k/24b)"
	OutputPath string  `json:"output_path,omitempty"` // e.g. "Native DSD128 · DSD_U32_BE (176.4k/fr)"
	OutputMode string  `json:"output_mode,omitempty"` // "native", "dop", "pcm"
	ALSAFormat string  `json:"alsa_format,omitempty"`
	IOMode     string  `json:"io_mode,omitempty"` // "rw" or "mmap"
	Elapsed         float64 `json:"elapsed"`
	Duration        float64 `json:"duration"`
	ClockHold       bool           `json:"clock_hold,omitempty"`
	ClockHoldRemMs  int            `json:"clock_hold_rem_ms,omitempty"`
	ClockHoldFormat string         `json:"clock_hold_format,omitempty"`
	ClockHoldRate   int            `json:"clock_hold_rate,omitempty"`
	AltsetGuards    uint64         `json:"altset_guards"`
	BitProof        BitProofStatus `json:"bit_proof"`
	Error           string         `json:"error,omitempty"`
}

// PlayOptions configures hardware output parameters for a playback session.
type PlayOptions struct {
	CardIndex    int
	DSDMode      string   // "native" or "dop"
	BufferPreset string   // "low", "balanced", "safe"
	IOMode       string   // "rw", "mmap"
	DACFormats   []string // reported UAC2 formats from stream0
	StartSec     float64  // optional initial seek offset (used for hot-reload)
}

// Player streams HTTP audio (FLAC, WAV, AIFF, LPCM, DFF, DSF) directly to ALSA hardware (/dev/snd/pcmC<N>D0p)
// with true gapless transitions and HTTP Range seeking.
type Player struct {
	logger     *slog.Logger
	httpClient *http.Client
	openSinkFn func(SinkConfig) (AudioSink, error)
	scope      *rt.DeterminismScope

	mu          sync.Mutex
	state       string // "stop", "play", "pause"
	source      string // "upnp" or "airplay"
	loadedURI   string
	loadedTitle string
	nextURI     string
	nextTitle   string
	streamKind  string
	isDoPInput  bool
	inputPath   string
	outputPath  string
	outputMode  string
	alsaFormat  string
	ioMode      string
	elapsed     float64
	duration    float64
	lastErr     string

	cancel       context.CancelFunc
	done         chan struct{}
	activeSink   AudioSink
	activeURI    string
	activeOpts   PlayOptions
	activeCloser io.Closer
	keepWarmNext bool
	sinkBroken   bool
	seekCh       chan float64
	pauseCond    *sync.Cond
	paused       bool
	clockHoldDur time.Duration
	altsetGuard  bool

	warmMu           sync.Mutex
	warm             *warmALSASink
	lastHWOutMode    string
	lastHWRate       int
	lastHWCloseAt    time.Time
	altsetGuardCount uint64

	bitProof bitProofTracker

	gateMu          sync.Mutex
	onPlaybackState func(active bool, cardIndex int)
	gateWakeCh      chan struct{}
	gateWorkerOnce  sync.Once
	hwStreamActive  bool
	hwWarmActive    bool
	hwLastNotified  bool
	gateForceIdle   bool
	hwCardIndex     int

	// Permanent dedicated RT OS threads (locked once via runtime.LockOSThread and NEVER unlocked into Go's pool).
	rtWorkerOnce   sync.Once
	rtExecCh       chan func()
	warmWorkerOnce sync.Once
	warmExecCh     chan func()

	// Pre-pinned zero-allocation DMA transfer arenas (H6: 0 heap allocs during playback).
	dmaArenaIn  [262144]byte
	dmaArenaOut [262144]byte
	holdArena   [262144]byte
}

// New constructs a built-in direct ALSA Player.
func New(logger *slog.Logger) *Player {
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	p := &Player{
		logger:     logger,
		state:      "stop",
		openSinkFn: OpenALSASink,
		httpClient: &http.Client{
			// No total request timeout so live/long HTTP streams never get killed mid-playback.
			Transport: &http.Transport{
				ResponseHeaderTimeout: 10 * time.Second,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := dialer.DialContext(ctx, network, addr)
					if err == nil {
						rt.ApplyAudioSocketQoS(conn)
					}
					return conn, err
				},
			},
		},
	}
	p.pauseCond = sync.NewCond(&p.mu)
	return p
}

// MeasuredDMARateHz returns the monotonic wall-clock ALSA frame consumption rate (H13 fallback).
func (p *Player) MeasuredDMARateHz() float64 {
	_, hz := p.bitProof.snapshot()
	return hz
}

// VerifySDMLinkCRC32 verifies the remote SDM-Link sender's pre-network StreamCRC32 against the local ALSA DMA CRC32 (H16).
func (p *Player) VerifySDMLinkCRC32(expectedCRC uint32, expectedBytes, substituted uint64) (uint32, bool) {
	return p.bitProof.verifyExternalCRC(expectedCRC, expectedBytes, substituted, 1200*time.Millisecond)
}

func computeExpectedALSAFrames(info StreamInfo, alsaRate int) int64 {
	if info.DataBytes <= 0 {
		return -1
	}
	if info.IsDSD {
		// DataBytes across all channels; 1 byte = 8 DSD 1-bit samples per channel.
		if info.Channels <= 0 {
			return -1
		}
		dsdBitsPerCh := (info.DataBytes / int64(info.Channels)) * 8
		if info.SampleRate > 0 && alsaRate > 0 {
			ratio := int64(info.SampleRate / alsaRate)
			if ratio > 0 && dsdBitsPerCh%ratio == 0 {
				return dsdBitsPerCh / ratio
			}
		}
		return -1
	}
	bps := info.BitDepth / 8
	if bps <= 0 || info.Channels <= 0 {
		return -1
	}
	inFrames := info.DataBytes / int64(bps*info.Channels)
	if info.IsDoPInput && alsaRate == info.SampleRate/2 {
		return inFrames / 2
	}
	return inFrames
}

func (p *Player) finalizeDecodedStreamProof(src FrameSource, info StreamInfo, alsaRate int, ingressCRC uint32) {
	var (
		hasMD5      bool
		md5Matched  bool
		expectedHex string
	)
	if fs, ok := src.(*flacFrameSource); ok {
		hasMD5, md5Matched, expectedHex = fs.VerifyMD5()
	}
	expFrames := computeExpectedALSAFrames(info, alsaRate)
	p.bitProof.finalizeDecoderTrack("DECODER→DMA CRC32", hasMD5, md5Matched, expectedHex, expFrames, ingressCRC)
}

// SetScope attaches a DeterminismScope to record ALSA RT thread pinning and DMA write latency.
func (p *Player) SetScope(sc *rt.DeterminismScope) {
	p.scope = sc
}

func (p *Player) dispatchAudioJob(fn func()) {
	p.rtWorkerOnce.Do(func() {
		p.rtExecCh = make(chan func(), 4)
		ready := make(chan struct{})
		go func() {
			// Permanently lock this OS thread to AudioCore @ SCHED_FIFO 85 for the lifetime of the process.
			// Never calling runtime.UnlockOSThread() guarantees Go's runtime worker pool is NEVER polluted!
			runtime.LockOSThread()
			st := rt.ApplyAudioThreadRT(p.logger)
			if p.scope != nil {
				p.scope.SetThreadRTStatus(st)
				p.scope.MarkIdle()
			}
			close(ready)
			for job := range p.rtExecCh {
				if p.scope != nil {
					p.scope.SetThreadRTStatus(st)
				}
				job()
				if p.scope != nil {
					p.scope.MarkIdle()
				}
			}
		}()
		<-ready
	})
	p.rtExecCh <- fn
}

func (p *Player) dispatchWarmHoldJob(fn func()) {
	p.warmWorkerOnce.Do(func() {
		p.warmExecCh = make(chan func(), 4)
		ready := make(chan struct{})
		go func() {
			// Permanent zero-DC Clock-Hold keeper thread on AudioCore @ SCHED_FIFO 84 (sleeps 100% during playback).
			runtime.LockOSThread()
			_ = rt.PinDedicatedRTThread(rt.AudioCoreIndex(), 84, -16, "alsa-clockhold", p.logger)
			close(ready)
			for job := range p.warmExecCh {
				job()
			}
		}()
		<-ready
	})
	p.warmExecCh <- fn
}

func (p *Player) recordPeriod(readWait, writeDur time.Duration, frames, alsaRate int) {
	if p.scope == nil || alsaRate <= 0 || frames <= 0 {
		return
	}
	expected := time.Duration(int64(frames)*int64(time.Second)/int64(alsaRate))
	p.scope.RecordPeriod(readWait, writeDur, expected)
}

// Load sets the active URI to play next, stopping any currently playing stream while preserving warm Clock-Hold.
func (p *Player) Load(uri, title string) {
	p.stopStreamKeepWarm()
	p.mu.Lock()
	p.loadedURI = uri
	p.loadedTitle = title
	p.nextURI = ""
	p.nextTitle = ""
	p.lastErr = ""
	p.mu.Unlock()
}

// QueueNext sets the next URI to play automatically (gapless when audio params match).
func (p *Player) QueueNext(uri, title string) {
	p.mu.Lock()
	p.nextURI = uri
	p.nextTitle = title
	p.mu.Unlock()
}

func (p *Player) samePlayConfigLocked(opts PlayOptions) bool {
	return p.activeOpts.CardIndex == opts.CardIndex &&
		p.activeOpts.DSDMode == opts.DSDMode &&
		p.activeOpts.BufferPreset == opts.BufferPreset &&
		p.activeOpts.IOMode == opts.IOMode
}

func (p *Player) consumeStreamTeardownFlags() (keepWarm, broken bool) {
	p.mu.Lock()
	keepWarm = p.keepWarmNext
	broken = p.sinkBroken
	p.keepWarmNext = false
	p.sinkBroken = false
	p.mu.Unlock()
	return keepWarm, broken
}

func (p *Player) markSinkBroken() {
	p.mu.Lock()
	p.sinkBroken = true
	p.mu.Unlock()
}

// Play starts playback of the loaded URI on opts.CardIndex.
func (p *Player) Play(opts PlayOptions) error {
	p.mu.Lock()
	if p.state == "pause" && p.cancel != nil && opts.StartSec == 0 {
		p.paused = false
		p.state = "play"
		p.pauseCond.Broadcast()
		p.mu.Unlock()
		return nil
	}
	uri := p.loadedURI
	title := p.loadedTitle
	// Ignore duplicate UPnP SOAP Play commands sent back-to-back for the already-active URI.
	if p.state == "play" && p.source == "upnp" && p.cancel != nil && opts.StartSec == 0 &&
		uri != "" && p.activeURI == uri && p.samePlayConfigLocked(opts) {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	if strings.TrimSpace(uri) == "" {
		return errors.New("no stream URI loaded")
	}

	if opts.StartSec > 0 {
		p.Stop()
	} else {
		p.stopStreamKeepWarm()
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	seekCh := make(chan float64, 1)

	p.mu.Lock()
	p.cancel = cancel
	p.done = done
	p.seekCh = seekCh
	p.activeURI = uri
	p.activeOpts = opts
	p.activeCloser = nil
	p.keepWarmNext = false
	p.sinkBroken = false
	p.state = "play"
	p.source = "upnp"
	p.paused = false
	p.elapsed = opts.StartSec
	p.duration = 0
	p.lastErr = ""
	p.mu.Unlock()

	p.dispatchAudioJob(func() {
		p.playLoop(ctx, done, seekCh, uri, title, opts)
	})
	return nil
}

// PlayRawPCMStream streams raw little-endian PCM directly from an io.Reader (e.g. built-in AirPlay RAOP)
// into the unified ALSA engine (supporting S16_LE / S32_LE widening, RW / MMAP, and buffer presets).
func (p *Player) PlayRawPCMStream(opts PlayOptions, sourceTag, inputPath string, r io.Reader, channels, sampleRate, bitDepth int) error {
	p.stopStreamKeepWarm()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var closer io.Closer
	if c, ok := r.(io.Closer); ok {
		closer = c
	}

	p.mu.Lock()
	p.cancel = cancel
	p.done = done
	p.seekCh = nil
	p.activeURI = ""
	p.activeOpts = opts
	p.activeCloser = closer
	p.keepWarmNext = false
	p.sinkBroken = false
	p.state = "play"
	p.source = sourceTag
	p.loadedURI = ""
	p.loadedTitle = ""
	p.streamKind = "RAOP"
	p.inputPath = inputPath
	p.paused = false
	p.elapsed = 0
	p.duration = 0
	p.lastErr = ""
	p.mu.Unlock()

	p.dispatchAudioJob(func() {
		p.playRawPCMLoop(ctx, done, opts, inputPath, r, channels, sampleRate, bitDepth)
	})
	return nil
}

// PlayContainerStream streams an already-open container reader (FLAC, WAV, AIFF, DFF, DSF — e.g. from SlimProto / Music Assistant)
// straight through the bit-perfect ALSA engine, invoking onEnd when the stream completes or stops.
func (p *Player) PlayContainerStream(
	opts PlayOptions,
	sourceTag, title string,
	rc io.ReadCloser,
	contentType string,
	contentLen int64,
	onEnd func(error),
) error {
	p.stopStreamKeepWarm()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	p.mu.Lock()
	p.cancel = cancel
	p.done = done
	p.seekCh = nil
	p.activeURI = ""
	p.activeOpts = opts
	p.activeCloser = rc
	p.keepWarmNext = false
	p.sinkBroken = false
	p.state = "play"
	p.source = sourceTag
	p.loadedURI = ""
	p.loadedTitle = title
	p.paused = false
	p.elapsed = 0
	p.duration = 0
	p.lastErr = ""
	p.mu.Unlock()

	p.dispatchAudioJob(func() {
		p.playContainerLoop(ctx, done, opts, title, rc, contentType, contentLen, onEnd)
	})
	return nil
}

// PlayRawFrameStream streams pre-formatted raw PCM or Native DSD frames directly to ALSA with zero decoding
// (used by SDM-Link NAA/Diretta-style transport and SlimProto raw PCM).
func (p *Player) PlayRawFrameStream(
	opts PlayOptions,
	sourceTag, title, inputPath string,
	r io.Reader,
	reqFmt uint32,
	channels, alsaRate int,
	isDSD bool,
	onEnd func(error),
) error {
	return p.PlayRawFrameStreamWithDoP(opts, sourceTag, title, inputPath, r, reqFmt, channels, alsaRate, isDSD, false, onEnd)
}

// PlayRawFrameStreamWithDoP streams pre-formatted raw PCM, DoP (S32_LE), or Native DSD frames directly to ALSA.
func (p *Player) PlayRawFrameStreamWithDoP(
	opts PlayOptions,
	sourceTag, title, inputPath string,
	r io.Reader,
	reqFmt uint32,
	channels, alsaRate int,
	isDSD, isDoP bool,
	onEnd func(error),
) error {
	p.stopStreamKeepWarm()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var closer io.Closer
	if c, ok := r.(io.Closer); ok {
		closer = c
	}

	p.mu.Lock()
	p.cancel = cancel
	p.done = done
	p.seekCh = nil
	p.activeURI = ""
	p.activeOpts = opts
	p.activeCloser = closer
	p.keepWarmNext = false
	p.sinkBroken = false
	p.state = "play"
	p.source = sourceTag
	p.loadedURI = ""
	p.loadedTitle = title
	p.streamKind = strings.ToUpper(sourceTag)
	p.isDoPInput = isDoP
	p.inputPath = inputPath
	p.paused = false
	p.elapsed = 0
	p.duration = 0
	p.lastErr = ""
	p.mu.Unlock()

	p.dispatchAudioJob(func() {
		p.playRawFrameLoop(ctx, done, opts, inputPath, r, reqFmt, channels, alsaRate, isDSD, isDoP, onEnd)
	})
	return nil
}

// PlayTestbench starts the built-in 64-bit precision audio signal generator directly on ALSA hardware.
func (p *Player) PlayTestbench(opts PlayOptions, cfg TestbenchConfig) error {
	cfg = normalizeTestbenchConfig(cfg)
	p.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	p.mu.Lock()
	p.cancel = cancel
	p.done = done
	p.seekCh = nil
	p.activeURI = ""
	p.activeOpts = opts
	p.activeCloser = nil
	p.keepWarmNext = false
	p.sinkBroken = false
	p.state = "play"
	p.source = "testbench"
	p.loadedURI = ""
	p.loadedTitle = "DAC Testbench: " + cfg.Signal
	p.streamKind = "TESTBENCH"
	p.paused = false
	p.elapsed = 0
	p.duration = 0
	p.lastErr = ""
	p.mu.Unlock()

	p.dispatchAudioJob(func() {
		p.playTestbenchLoop(ctx, done, opts, cfg)
	})
	return nil
}

// FlushActiveSink drops currently buffered ALSA frames without closing the session (used by AirPlay FLUSH).
func (p *Player) FlushActiveSink() {
	p.mu.Lock()
	sink := p.activeSink
	p.mu.Unlock()
	if sink != nil {
		_ = sink.Drop()
	}
}

// Seek requests a seek to targetSec on the currently playing stream (via HTTP Range / FLAC Seek).
func (p *Player) Seek(targetSec float64) error {
	p.mu.Lock()
	ch := p.seekCh
	active := p.cancel != nil
	p.mu.Unlock()

	if !active || ch == nil {
		return errors.New("no active stream to seek")
	}
	if targetSec < 0 {
		targetSec = 0
	}

	// Replace any queued unconsumed seek so rapid scrubbing stays responsive.
	select {
	case <-ch:
	default:
	}
	ch <- targetSec
	return nil
}

// Pause pauses or resumes active playback (preserving DAC PLL lock via zero-DC Clock-Hold when enabled).
func (p *Player) Pause(pause bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel == nil {
		return
	}
	p.paused = pause
	if pause {
		p.state = "pause"
		if p.activeSink != nil && p.clockHoldDur <= 0 {
			_ = p.activeSink.Drop()
		}
	} else {
		p.state = "play"
	}
	p.pauseCond.Broadcast()
}

func (p *Player) waitWhilePaused(ctx context.Context, sink AudioSink, outMode string, channels, alsaRate int) {
	p.mu.Lock()
	if !p.paused {
		p.mu.Unlock()
		return
	}
	holdDur := p.clockHoldDur
	p.mu.Unlock()

	if holdDur <= 0 || sink == nil {
		p.mu.Lock()
		for p.paused && ctx.Err() == nil {
			p.pauseCond.Wait()
		}
		p.mu.Unlock()
		return
	}

	// Keep DAC PLL phase-locked with zero-DC silence up to max(holdDur, 15s) while paused.
	maxHold := holdDur
	if maxHold < 15*time.Second {
		maxHold = 15 * time.Second
	}
	deadline := time.Now().Add(maxHold)
	frameBytes := sink.FrameBytes()
	frames := alsaRate / 100
	if frames < 128 {
		frames = 128
	}
	if maxF := len(p.holdArena) / frameBytes; frames > maxF {
		frames = maxF
	}
	if frames%2 != 0 {
		frames--
	}
	silBuf := p.holdArena[:frames*frameBytes]
	fillClicklessSilence(silBuf, outMode, channels, frames, frameBytes)
	nomDur := 10 * time.Millisecond
	if alsaRate > 0 {
		if d := time.Duration(int64(frames) * int64(time.Second) / int64(alsaRate)); d > time.Millisecond {
			nomDur = d
		}
	}

	for {
		p.mu.Lock()
		stillPaused := p.paused && ctx.Err() == nil
		p.mu.Unlock()
		if !stillPaused {
			return
		}
		if time.Now().After(deadline) {
			_ = sink.Drain()
			_ = sink.Drop()
			p.mu.Lock()
			for p.paused && ctx.Err() == nil {
				p.pauseCond.Wait()
			}
			resumed := ctx.Err() == nil
			p.mu.Unlock()
			if resumed && p.AltsetGuard() && (outMode == "native" || outMode == "dop") {
				p.writeAltsetGuardSilence(sink, outMode, channels, alsaRate, 15)
			}
			return
		}
		t0 := time.Now()
		if err := sink.WriteFrames(silBuf, frames); err != nil {
			return
		}
		if elapsed := time.Since(t0); elapsed < nomDur {
			time.Sleep(nomDur - elapsed)
		}
	}
}

func (p *Player) stopStream(keepWarm bool) {
	p.mu.Lock()
	cancel := p.cancel
	done := p.done
	sink := p.activeSink
	closer := p.activeCloser
	if cancel != nil {
		p.keepWarmNext = keepWarm
	} else {
		p.keepWarmNext = false
	}
	p.paused = false
	p.pauseCond.Broadcast()
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if closer != nil {
		_ = closer.Close()
	}
	if !keepWarm && sink != nil {
		_ = sink.Drop()
	}
	if done != nil {
		if keepWarm {
			// Let the single in-flight ALSA period write finish without interrupting USB URBs
			// so the live PLL-locked sink parks seamlessly into zero-DC Clock-Hold!
			timer := time.NewTimer(250 * time.Millisecond)
			select {
			case <-done:
				timer.Stop()
			case <-timer.C:
				p.markSinkBroken()
				if sink != nil {
					_ = sink.Drop()
				}
				<-done
			}
		} else {
			<-done
		}
	}

	p.mu.Lock()
	p.state = "stop"
	p.source = ""
	p.activeURI = ""
	p.activeCloser = nil
	p.elapsed = 0
	p.streamKind = ""
	p.isDoPInput = false
	p.inputPath = ""
	p.outputPath = ""
	p.outputMode = ""
	p.alsaFormat = ""
	p.ioMode = ""
	p.mu.Unlock()
}

func (p *Player) stopStreamKeepWarm() {
	p.stopStream(true)
}

// StopKeepWarm stops active playback while parking the running ALSA sink in zero-DC Clock-Hold
// (when ClockHoldDuration > 0) so track transitions preserve DAC PLL & USB UAC2 Altset lock.
func (p *Player) StopKeepWarm() {
	p.stopStream(true)
}

// StopSourceKeepWarm stops an active stream owned by sourceTag while preserving any warm Clock-Hold ALSA sink.
func (p *Player) StopSourceKeepWarm(sourceTag string) {
	p.mu.Lock()
	same := p.source == sourceTag && p.cancel != nil
	p.mu.Unlock()
	if same {
		p.stopStream(true)
	}
}

// Stop terminates playback, releases any warm Clock-Hold sink, and immediately frees the ALSA hardware device and DarkGate.
func (p *Player) Stop() {
	p.stopStream(false)
	p.CloseWarmSink()
	p.warmMu.Lock()
	p.lastHWOutMode = ""
	p.lastHWRate = 0
	p.warmMu.Unlock()
	p.flushHardwareGateIdle()
}

// Status returns a snapshot of the built-in player's state, including warm Clock-Hold & Bit-Perfect CRC32 proof.
func (p *Player) Status() Status {
	holdOn, holdRem, holdFmt, holdRate := p.warmClockHoldStatus()
	bpSnap, _ := p.bitProof.snapshot()

	p.warmMu.Lock()
	guards := p.altsetGuardCount
	p.warmMu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	return Status{
		State:           p.state,
		Source:          p.source,
		URI:             p.loadedURI,
		Title:           p.loadedTitle,
		StreamKind:      p.streamKind,
		IsDoPInput:      p.isDoPInput,
		InputPath:       p.inputPath,
		OutputPath:      p.outputPath,
		OutputMode:      p.outputMode,
		ALSAFormat:      p.alsaFormat,
		IOMode:          p.ioMode,
		Elapsed:         p.elapsed,
		Duration:        p.duration,
		ClockHold:       holdOn && p.state == "stop",
		ClockHoldRemMs:  holdRem,
		ClockHoldFormat: holdFmt,
		ClockHoldRate:   holdRate,
		AltsetGuards:    guards,
		BitProof:        bpSnap,
		Error:           p.lastErr,
	}
}

// gaplessSink holds an open ALSA device and its active hardware parameters across consecutive tracks.
type gaplessSink struct {
	sink     AudioSink
	format   uint32
	outMode  string
	channels int
	rate     int
}

func (g *gaplessSink) matches(candidates []uint32, channels, rate int) (uint32, bool) {
	if g.sink == nil || g.channels != channels || g.rate != rate {
		return 0, false
	}
	for _, c := range candidates {
		if c == g.format {
			return c, true
		}
	}
	return 0, false
}

func (g *gaplessSink) drainAndClose() {
	if g.sink != nil {
		_ = g.sink.Drain()
		_ = g.sink.Close()
		g.sink = nil
	}
}

func (g *gaplessSink) dropAndClose() {
	if g.sink != nil {
		_ = g.sink.Drop()
		_ = g.sink.Close()
		g.sink = nil
	}
}

func (p *Player) playLoop(ctx context.Context, done chan struct{}, seekCh chan float64, uri, title string, opts PlayOptions) {
	defer close(done)

	var (
		gs      gaplessSink
		loopErr error
	)
	defer func() {
		keepWarm, broken := p.consumeStreamTeardownFlags()
		allowHold := !broken && ((ctx.Err() == nil && loopErr == nil) || keepWarm)
		dropOnClose := !allowHold && (ctx.Err() != nil || broken)
		p.releaseOrParkSink(gs.sink, opts, gs.outMode, gs.channels, gs.rate, allowHold, dropOnClose)
		gs.sink = nil
		p.mu.Lock()
		if p.done == done {
			p.activeSink = nil
			p.activeURI = ""
			p.activeCloser = nil
			p.cancel = nil
			p.done = nil
			p.seekCh = nil
			if p.state != "stop" {
				p.state = "stop"
			}
		}
		p.mu.Unlock()
	}()

	curURI := uri
	curTitle := title
	startSec := opts.StartSec

	for curURI != "" {
		err := p.streamOne(ctx, seekCh, &gs, curURI, opts, startSec)
		startSec = 0 // only apply initial startSec to the first track
		if err != nil && !errors.Is(err, context.Canceled) {
			loopErr = err
			p.logger.Error("stream playback error", "uri", curURI, "err", err)
			p.mu.Lock()
			p.lastErr = err.Error()
			p.mu.Unlock()
			return
		}
		if ctx.Err() != nil {
			return
		}

		// Peek queued next track for true gapless continuation.
		p.mu.Lock()
		curURI = p.nextURI
		curTitle = p.nextTitle
		p.nextURI = ""
		p.nextTitle = ""
		if curURI != "" {
			p.loadedURI = curURI
			p.loadedTitle = curTitle
			p.activeURI = curURI
			p.elapsed = 0
			p.duration = 0
		}
		p.mu.Unlock()
	}
}

func (p *Player) streamOne(ctx context.Context, seekCh chan float64, gs *gaplessSink, uri string, opts PlayOptions, startSec float64) error {
	hs, err := openHTTPStream(ctx, p.httpClient, uri)
	if err != nil {
		return err
	}
	defer hs.Close()

	info, err := ProbeAndParseStream(hs, hs.ContentType(), hs.ContentLength())
	if err != nil {
		return err
	}

	candidates, outMode, alsaRate := planALSAOutput(opts.DSDMode, opts.DACFormats, info)

	// True gapless: reuse already-open ALSA sink when format, channels, and frame rate match!
	reused := false
	if matchedFmt, ok := gs.matches(candidates, info.Channels, alsaRate); ok && gs.outMode == outMode {
		reused = true
		p.logger.Info("gapless handoff on existing ALSA stream",
			"uri", uri,
			"kind", info.Kind,
			"format", FormatName(matchedFmt),
			"rate", alsaRate,
		)
	} else {
		if gs.sink != nil {
			p.closeIncompatibleSink(gs.sink, gs.outMode, gs.channels, gs.rate)
			gs.sink = nil
		}
		newSink, warmReused, openErr := p.acquireOrOpenSink(opts, candidates, outMode, info.Channels, alsaRate)
		if newSink == nil {
			return fmt.Errorf("open ALSA sink (%s %s @ %dHz): %w", info.Kind, outMode, alsaRate, openErr)
		}
		reused = warmReused
		gs.sink = newSink
		gs.format = newSink.Format()
		gs.outMode = outMode
		gs.channels = info.Channels
		gs.rate = alsaRate
	}

	src, err := buildFrameSource(hs, info, gs.format, outMode)
	if err != nil {
		return err
	}

	var totalFrames uint64
	if startSec > 0 {
		if actualSec, seekErr := src.SeekTo(startSec); seekErr == nil {
			totalFrames = uint64(actualSec * float64(alsaRate))
			p.mu.Lock()
			p.elapsed = actualSec
			p.mu.Unlock()
		}
	}

	inLabel, outLabel := describeSignalPath(info, outMode, gs.format, alsaRate)

	p.mu.Lock()
	p.activeSink = gs.sink
	p.streamKind = string(info.Kind)
	p.isDoPInput = info.IsDoPInput
	p.inputPath = inLabel
	p.outputPath = outLabel
	p.outputMode = outMode
	p.alsaFormat = FormatName(gs.format)
	p.ioMode = gs.sink.ActualIOMode()
	p.duration = info.DurationSec
	p.mu.Unlock()

	if !reused {
		p.logger.Info("streaming directly to ALSA",
			"uri", uri,
			"input", inLabel,
			"output", outLabel,
			"io_mode", gs.sink.ActualIOMode(),
			"buffer_preset", opts.BufferPreset,
			"channels", info.Channels,
			"period_frames", gs.sink.PeriodFrames(),
			"buffer_frames", gs.sink.BufferFrames(),
		)
	}

	chunkFrames := gs.sink.PeriodFrames()
	if chunkFrames <= 0 || chunkFrames > 32768 {
		chunkFrames = 4096
	}
	frameBytes := gs.sink.FrameBytes()
	buf := p.dmaBufIn(chunkFrames * frameBytes)
	p.bitProof.beginTrack("DECODER→DMA CRC32", alsaRate, startSec)
	var ingressCRC uint32

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Handle pending seek request cleanly on the worker goroutine.
		select {
		case targetSec := <-seekCh:
			_ = gs.sink.Drop()
			p.bitProof.markSeeked()
			actualSec, seekErr := src.SeekTo(targetSec)
			if seekErr != nil {
				p.logger.Warn("seek failed", "target_sec", targetSec, "err", seekErr)
			} else {
				totalFrames = uint64(actualSec * float64(alsaRate))
				p.mu.Lock()
				p.elapsed = actualSec
				p.mu.Unlock()
				p.logger.Info("seek completed", "target_sec", targetSec, "actual_sec", actualSec)
			}
		default:
		}

		// Wait cleanly while paused (maintaining zero-DC DAC Clock-Hold when enabled).
		p.waitWhilePaused(ctx, gs.sink, outMode, info.Channels, alsaRate)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		tRead := time.Now()
		frames, readErr := src.ReadFrames(buf, chunkFrames)
		readWait := time.Since(tRead)
		if frames > 0 {
			dmaSlice := buf[:frames*frameBytes]
			ingressCRC = crc32.Update(ingressCRC, crc32.IEEETable, dmaSlice)
			tWrite := time.Now()
			if err := gs.sink.WriteFrames(dmaSlice, frames); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				p.markSinkBroken()
				return err
			}
			p.bitProof.recordDMAWrite(dmaSlice, frames)
			p.recordPeriod(readWait, time.Since(tWrite), frames, alsaRate)
			totalFrames += uint64(frames)
			if alsaRate > 0 {
				p.mu.Lock()
				p.elapsed = float64(totalFrames) / float64(alsaRate)
				p.mu.Unlock()
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				p.finalizeDecodedStreamProof(src, info, alsaRate, ingressCRC)
				// Return without draining/closing so the next track can continue gaplessly.
				return nil
			}
			return readErr
		}
	}
}

func planALSAOutput(dsdMode string, dacFormats []string, info StreamInfo) (candidates []uint32, outMode string, alsaRate int) {
	dacHasNativeDSD := len(dacFormats) == 0 || hasFormat(dacFormats, "DSD_U32_BE") || hasFormat(dacFormats, "DSD_U32_LE")
	nativeDSDCands := []uint32{FmtDSDU32BE, FmtDSDU32LE}
	if hasFormat(dacFormats, "DSD_U32_LE") && !hasFormat(dacFormats, "DSD_U32_BE") {
		nativeDSDCands = []uint32{FmtDSDU32LE, FmtDSDU32BE}
	}

	// Case 1: Native DSD container (DFF / DSF)
	if info.IsDSD {
		if dsdMode == "dop" || !dacHasNativeDSD {
			return []uint32{FmtS32LE}, "dop", info.SampleRate / 16
		}
		return nativeDSDCands, "native", info.SampleRate / 32
	}

	// Case 2: Incoming DoP embedded inside PCM (WAV / AIFF / LPCM with 0x05/0xFA markers)
	if info.IsDoPInput {
		if dsdMode == "native" && dacHasNativeDSD {
			// Unpack DoP -> Native DSD directly!
			return nativeDSDCands, "native", info.SampleRate / 2
		}
		// Keep bit-perfect DoP pass-through inside S32_LE.
		return []uint32{FmtS32LE}, "dop", info.SampleRate
	}

	// Case 3: Pure PCM (WAV / AIFF / FLAC / LPCM)
	switch info.BitDepth {
	case 16:
		return []uint32{FmtS16LE, FmtS32LE}, "pcm", info.SampleRate
	case 24:
		return []uint32{FmtS24_3LE, FmtS32LE}, "pcm", info.SampleRate
	default:
		return []uint32{FmtS32LE}, "pcm", info.SampleRate
	}
}

func buildFrameSource(r io.Reader, info StreamInfo, outFmt uint32, outMode string) (FrameSource, error) {
	if info.IsDSD {
		return NewDSDFrameSource(r, info, outFmt, outMode == "dop"), nil
	}
	if info.IsDoPInput && outMode == "native" {
		return NewDoPToNativeFrameSource(r, info, outFmt), nil
	}
	if info.Kind == KindFLAC {
		return NewFLACFrameSource(info, outFmt)
	}
	return NewPCMFrameSource(r, info, outFmt)
}

func describeSignalPath(info StreamInfo, outMode string, outFmt uint32, alsaRate int) (inPath, outPath string) {
	dsdTag := func(bitRate int) string {
		switch {
		case bitRate >= 22000000 && bitRate <= 25000000:
			return "DSD512"
		case bitRate >= 11000000 && bitRate <= 13000000:
			return "DSD256"
		case bitRate >= 5500000 && bitRate <= 6500000:
			return "DSD128"
		case bitRate >= 2700000 && bitRate <= 3200000:
			return "DSD64"
		default:
			return "DSD"
		}
	}

	khz := func(r int) string {
		if r%1000 == 0 {
			return fmt.Sprintf("%d kHz", r/1000)
		}
		return fmt.Sprintf("%.1f kHz", float64(r)/1000.0)
	}

	if info.IsDSD {
		tag := dsdTag(info.SampleRate)
		inPath = fmt.Sprintf("%s · %s (%.2f MHz)", info.Kind, tag, float64(info.SampleRate)/1e6)
		if outMode == "native" {
			outPath = fmt.Sprintf("Native %s · %s (%s/fr)", tag, FormatName(outFmt), khz(alsaRate))
		} else {
			outPath = fmt.Sprintf("DoP %s · %s (%s)", tag, FormatName(outFmt), khz(alsaRate))
		}
		return inPath, outPath
	}

	if info.IsDoPInput {
		tag := dsdTag(info.DoPDSDRate)
		inPath = fmt.Sprintf("%s · DoP %s (%s/%db)", info.Kind, tag, khz(info.SampleRate), info.BitDepth)
		if outMode == "native" {
			outPath = fmt.Sprintf("Unpack → Native %s · %s (%s/fr)", tag, FormatName(outFmt), khz(alsaRate))
		} else {
			outPath = fmt.Sprintf("DoP Pass-Through · %s (%s)", FormatName(outFmt), khz(alsaRate))
		}
		return inPath, outPath
	}

	inPath = fmt.Sprintf("%s · PCM %s / %d-bit", info.Kind, khz(info.SampleRate), info.BitDepth)
	outPath = fmt.Sprintf("PCM Direct · %s (%s)", FormatName(outFmt), khz(alsaRate))
	return inPath, outPath
}

func (p *Player) playRawPCMLoop(ctx context.Context, done chan struct{}, opts PlayOptions, inputPath string, r io.Reader, channels, sampleRate, bitDepth int) {
	defer close(done)
	var reachedEOF bool
	defer func() {
		if !reachedEOF {
			if c, ok := r.(io.Closer); ok {
				_ = c.Close()
			}
		}
	}()

	info := StreamInfo{
		Kind:         KindLPCM,
		IsDSD:        false,
		BigEndianPCM: false, // decoded ALAC/RAOP is S16_LE
		Channels:     channels,
		SampleRate:   sampleRate,
		BitDepth:     bitDepth,
		DataBytes:    -1,
	}
	candidates, outMode, alsaRate := planALSAOutput(opts.DSDMode, opts.DACFormats, info)

	sink, _, openErr := p.acquireOrOpenSink(opts, candidates, outMode, channels, alsaRate)
	if sink == nil {
		p.logger.Error("open ALSA sink for AirPlay stream failed", "err", openErr)
		p.mu.Lock()
		p.lastErr = openErr.Error()
		p.state = "stop"
		p.source = ""
		p.cancel = nil
		p.done = nil
		p.mu.Unlock()
		return
	}

	var writeErr error
	defer func() {
		keepWarm, broken := p.consumeStreamTeardownFlags()
		allowHold := !broken && ((ctx.Err() == nil && writeErr == nil) || keepWarm)
		dropOnClose := !allowHold
		p.releaseOrParkSink(sink, opts, outMode, channels, alsaRate, allowHold, dropOnClose)
		p.mu.Lock()
		if p.done == done {
			p.activeSink = nil
			p.activeCloser = nil
			p.cancel = nil
			p.done = nil
			p.state = "stop"
			p.source = ""
		}
		p.mu.Unlock()
	}()

	src, err := NewPCMFrameSource(r, info, sink.Format())
	if err != nil {
		p.logger.Error("init PCM frame source for AirPlay failed", "err", err)
		return
	}

	khz := fmt.Sprintf("%.1f kHz", float64(alsaRate)/1000.0)
	outLabel := fmt.Sprintf("PCM Direct · %s (%s)", FormatName(sink.Format()), khz)

	p.mu.Lock()
	p.activeSink = sink
	p.inputPath = inputPath
	p.outputPath = outLabel
	p.outputMode = outMode
	p.alsaFormat = FormatName(sink.Format())
	p.ioMode = sink.ActualIOMode()
	p.mu.Unlock()

	p.logger.Info("streaming AirPlay directly to ALSA",
		"input", inputPath,
		"output", outLabel,
		"io_mode", sink.ActualIOMode(),
		"period_frames", sink.PeriodFrames(),
		"buffer_frames", sink.BufferFrames(),
	)

	chunkFrames := sink.PeriodFrames()
	if chunkFrames <= 0 || chunkFrames > 8192 {
		chunkFrames = 1408 // 4x352 AirPlay packets
	}
	frameBytes := sink.FrameBytes()
	buf := p.dmaBufIn(chunkFrames * frameBytes)
	p.bitProof.beginTrack("RAOP→DMA CRC32", alsaRate, 0)
	var ingressCRC uint32
	var totalFrames uint64

	for {
		if ctx.Err() != nil {
			return
		}
		tRead := time.Now()
		frames, readErr := src.ReadFrames(buf, chunkFrames)
		readWait := time.Since(tRead)
		if frames > 0 {
			dmaSlice := buf[:frames*frameBytes]
			ingressCRC = crc32.Update(ingressCRC, crc32.IEEETable, dmaSlice)
			tWrite := time.Now()
			if err := sink.WriteFrames(dmaSlice, frames); err != nil {
				writeErr = err
				if ctx.Err() == nil {
					p.markSinkBroken()
					p.logger.Warn("AirPlay ALSA write error", "err", err)
				}
				return
			}
			p.bitProof.recordDMAWrite(dmaSlice, frames)
			p.recordPeriod(readWait, time.Since(tWrite), frames, alsaRate)
			totalFrames += uint64(frames)
			if alsaRate > 0 {
				p.mu.Lock()
				p.elapsed = float64(totalFrames) / float64(alsaRate)
				p.mu.Unlock()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				reachedEOF = true
				p.bitProof.finalizeDecoderTrack("RAOP→DMA CRC32", false, false, "", -1, ingressCRC)
			}
			return
		}
	}
}

func (p *Player) playContainerLoop(
	ctx context.Context,
	done chan struct{},
	opts PlayOptions,
	title string,
	rc io.ReadCloser,
	contentType string,
	contentLen int64,
	onEnd func(error),
) {
	defer close(done)
	defer rc.Close()

	var playErr error
	defer func() {
		p.mu.Lock()
		if p.done == done {
			p.activeSink = nil
			p.activeCloser = nil
			p.cancel = nil
			p.done = nil
			if playErr != nil && ctx.Err() == nil &&
				!errors.Is(playErr, context.Canceled) &&
				!errors.Is(playErr, io.EOF) &&
				!errors.Is(playErr, io.ErrClosedPipe) {
				p.lastErr = playErr.Error()
			}
			p.state = "stop"
			p.source = ""
		}
		p.mu.Unlock()
		if onEnd != nil {
			onEnd(playErr)
		}
	}()

	br := bufio.NewReaderSize(rc, 64*1024)
	info, err := ProbeAndParseStream(br, contentType, contentLen)
	if err != nil {
		playErr = err
		if ctx.Err() == nil {
			p.logger.Error("container stream probe failed", "title", title, "err", err)
		}
		return
	}

	candidates, outMode, alsaRate := planALSAOutput(opts.DSDMode, opts.DACFormats, info)
	sink, _, openErr := p.acquireOrOpenSink(opts, candidates, outMode, info.Channels, alsaRate)
	if sink == nil {
		playErr = fmt.Errorf("open ALSA sink (%s %s @ %dHz): %w", info.Kind, outMode, alsaRate, openErr)
		p.logger.Error("container ALSA open failed", "err", playErr)
		return
	}
	defer func() {
		keepWarm, broken := p.consumeStreamTeardownFlags()
		allowHold := !broken && ((ctx.Err() == nil && playErr == nil) || keepWarm)
		dropOnClose := !allowHold && (ctx.Err() != nil || broken)
		p.releaseOrParkSink(sink, opts, outMode, info.Channels, alsaRate, allowHold, dropOnClose)
	}()

	src, err := buildFrameSource(br, info, sink.Format(), outMode)
	if err != nil {
		playErr = err
		return
	}

	inLabel, outLabel := describeSignalPath(info, outMode, sink.Format(), alsaRate)
	p.mu.Lock()
	p.activeSink = sink
	p.streamKind = string(info.Kind)
	p.isDoPInput = info.IsDoPInput
	p.inputPath = inLabel
	p.outputPath = outLabel
	p.outputMode = outMode
	p.alsaFormat = FormatName(sink.Format())
	p.ioMode = sink.ActualIOMode()
	p.duration = info.DurationSec
	p.mu.Unlock()

	chunkFrames := sink.PeriodFrames()
	if chunkFrames <= 0 || chunkFrames > 32768 {
		chunkFrames = 4096
	}
	frameBytes := sink.FrameBytes()
	buf := p.dmaBufIn(chunkFrames * frameBytes)
	p.bitProof.beginTrack("DECODER→DMA CRC32", alsaRate, 0)
	var ingressCRC uint32
	var totalFrames uint64

	for {
		if ctx.Err() != nil {
			playErr = ctx.Err()
			return
		}
		p.waitWhilePaused(ctx, sink, outMode, info.Channels, alsaRate)
		if ctx.Err() != nil {
			playErr = ctx.Err()
			return
		}

		tRead := time.Now()
		frames, readErr := src.ReadFrames(buf, chunkFrames)
		readWait := time.Since(tRead)
		if frames > 0 {
			dmaSlice := buf[:frames*frameBytes]
			ingressCRC = crc32.Update(ingressCRC, crc32.IEEETable, dmaSlice)
			tWrite := time.Now()
			if err := sink.WriteFrames(dmaSlice, frames); err != nil {
				if ctx.Err() == nil {
					p.markSinkBroken()
				}
				playErr = err
				return
			}
			p.bitProof.recordDMAWrite(dmaSlice, frames)
			p.recordPeriod(readWait, time.Since(tWrite), frames, alsaRate)
			totalFrames += uint64(frames)
			if alsaRate > 0 {
				p.mu.Lock()
				p.elapsed = float64(totalFrames) / float64(alsaRate)
				p.mu.Unlock()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				p.finalizeDecodedStreamProof(src, info, alsaRate, ingressCRC)
			} else {
				playErr = readErr
			}
			return
		}
	}
}

func (p *Player) playRawFrameLoop(
	ctx context.Context,
	done chan struct{},
	opts PlayOptions,
	inputPath string,
	r io.Reader,
	reqFmt uint32,
	channels, alsaRate int,
	isDSD, isDoP bool,
	onEnd func(error),
) {
	defer close(done)

	var (
		playErr    error
		reachedEOF bool
	)
	defer func() {
		if !reachedEOF {
			if c, ok := r.(io.Closer); ok {
				_ = c.Close()
			}
		}
	}()
	defer func() {
		p.mu.Lock()
		if p.done == done {
			p.activeSink = nil
			p.activeCloser = nil
			p.cancel = nil
			p.done = nil
			if playErr != nil && ctx.Err() == nil &&
				!errors.Is(playErr, context.Canceled) &&
				!errors.Is(playErr, io.EOF) &&
				!errors.Is(playErr, io.ErrClosedPipe) {
				p.lastErr = playErr.Error()
			}
			p.state = "stop"
			p.source = ""
		}
		p.mu.Unlock()
		if onEnd != nil {
			onEnd(playErr)
		}
	}()

	// Choose ALSA format candidates: exact requested format first, then compatible widening fallback for PCM.
	candidates := []uint32{reqFmt}
	if !isDSD && reqFmt != FmtS32LE {
		candidates = append(candidates, FmtS32LE)
	}
	if isDSD && reqFmt == FmtDSDU32BE {
		candidates = append(candidates, FmtDSDU32LE)
	} else if isDSD && reqFmt == FmtDSDU32LE {
		candidates = append(candidates, FmtDSDU32BE)
	}

	outMode := "pcm"
	if isDSD {
		outMode = "native"
	} else if isDoP && reqFmt == FmtS32LE {
		outMode = "dop"
	}
	sink, _, openErr := p.acquireOrOpenSink(opts, candidates, outMode, channels, alsaRate)
	if sink == nil {
		playErr = fmt.Errorf("open ALSA sink for raw frame stream (%s @ %dHz): %w", FormatName(reqFmt), alsaRate, openErr)
		p.logger.Error("raw frame ALSA open failed", "err", playErr)
		return
	}
	defer func() {
		keepWarm, broken := p.consumeStreamTeardownFlags()
		allowHold := !broken && ((ctx.Err() == nil && playErr == nil) || keepWarm)
		dropOnClose := !allowHold && (ctx.Err() != nil || broken)
		p.releaseOrParkSink(sink, opts, outMode, channels, alsaRate, allowHold, dropOnClose)
	}()

	khz := fmt.Sprintf("%.1f kHz", float64(alsaRate)/1000.0)
	if alsaRate%1000 == 0 {
		khz = fmt.Sprintf("%d kHz", alsaRate/1000)
	}
	outLabel := fmt.Sprintf("PCM Direct · %s (%s)", FormatName(sink.Format()), khz)
	if isDSD {
		outLabel = fmt.Sprintf("Native %s · %s (%s/fr)", dsdRateTag(alsaRate*32), FormatName(sink.Format()), khz)
	} else if outMode == "dop" {
		outLabel = fmt.Sprintf("DoP %s · %s (%s)", dsdRateTag(alsaRate*16), FormatName(sink.Format()), khz)
	}

	p.mu.Lock()
	p.activeSink = sink
	p.inputPath = inputPath
	p.outputPath = outLabel
	p.outputMode = outMode
	p.alsaFormat = FormatName(sink.Format())
	p.ioMode = sink.ActualIOMode()
	p.mu.Unlock()

	chunkFrames := sink.PeriodFrames()
	if chunkFrames <= 0 {
		chunkFrames = 2048
	} else if chunkFrames > 32768 {
		chunkFrames = 32768
	}

	inFrameBytes := BytesPerSample(reqFmt) * channels
	outFrameBytes := sink.FrameBytes()
	inBuf := p.dmaBufIn(chunkFrames * inFrameBytes)
	outBuf := inBuf
	if sink.Format() != reqFmt {
		outBuf = p.dmaBufOut(chunkFrames * outFrameBytes)
	}

	p.bitProof.beginTrack("SDM-LINK E2E CRC32", alsaRate, 0)
	var totalFrames uint64
	for {
		if ctx.Err() != nil {
			playErr = ctx.Err()
			return
		}
		tRead := time.Now()
		n, readErr := io.ReadFull(r, inBuf)
		readWait := time.Since(tRead)
		frames := n / inFrameBytes
		if frames > 0 {
			rawInSlice := inBuf[:frames*inFrameBytes]
			writeSlice := rawInSlice
			if sink.Format() != reqFmt {
				convertRawFrameBytes(outBuf, inBuf, frames, channels, reqFmt, sink.Format())
				writeSlice = outBuf[:frames*outFrameBytes]
			}
			tWrite := time.Now()
			if err := sink.WriteFrames(writeSlice, frames); err != nil {
				if ctx.Err() == nil {
					p.markSinkBroken()
				}
				playErr = err
				return
			}
			// Hash pre-widening wire bytes so sender wire StreamCRC32 matches 1-to-1 even if S16_LE widened to S32_LE!
			p.bitProof.recordDMAWrite(rawInSlice, frames)
			p.recordPeriod(readWait, time.Since(tWrite), frames, alsaRate)
			totalFrames += uint64(frames)
			if alsaRate > 0 {
				p.mu.Lock()
				p.elapsed = float64(totalFrames) / float64(alsaRate)
				p.mu.Unlock()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				reachedEOF = true
			} else {
				playErr = readErr
			}
			return
		}
	}
}

func convertRawFrameBytes(dst, src []byte, frames, channels int, srcFmt, dstFmt uint32) {
	samples := frames * channels
	switch {
	case srcFmt == FmtS16LE && dstFmt == FmtS32LE:
		for i := 0; i < samples; i++ {
			dst[i*4+0] = 0
			dst[i*4+1] = 0
			dst[i*4+2] = src[i*2+0]
			dst[i*4+3] = src[i*2+1]
		}
	case srcFmt == FmtS24_3LE && dstFmt == FmtS32LE:
		for i := 0; i < samples; i++ {
			dst[i*4+0] = 0
			dst[i*4+1] = src[i*3+0]
			dst[i*4+2] = src[i*3+1]
			dst[i*4+3] = src[i*3+2]
		}
	case (srcFmt == FmtDSDU32BE && dstFmt == FmtDSDU32LE) || (srcFmt == FmtDSDU32LE && dstFmt == FmtDSDU32BE):
		for i := 0; i < samples; i++ {
			dst[i*4+0] = src[i*4+3]
			dst[i*4+1] = src[i*4+2]
			dst[i*4+2] = src[i*4+1]
			dst[i*4+3] = src[i*4+0]
		}
	default:
		copy(dst, src)
	}
}

func (p *Player) playTestbenchLoop(ctx context.Context, done chan struct{}, opts PlayOptions, cfg TestbenchConfig) {
	defer close(done)

	isDSD := cfg.Signal == "dsd_silence" || cfg.Signal == "dsd_tone"
	alsaRate := cfg.SampleRate
	var candidates []uint32
	outMode := "pcm"
	if isDSD {
		alsaRate = cfg.SampleRate / 32
		outMode = "native"
		candidates = []uint32{FmtDSDU32BE, FmtDSDU32LE}
		if hasFormat(opts.DACFormats, "DSD_U32_LE") && !hasFormat(opts.DACFormats, "DSD_U32_BE") {
			candidates = []uint32{FmtDSDU32LE, FmtDSDU32BE}
		}
	} else {
		candidates = []uint32{FmtS32LE, FmtS24_3LE, FmtS16LE}
	}

	var (
		sink    AudioSink
		openErr error
	)
	for _, f := range candidates {
		sink, openErr = p.openSinkFn(SinkConfig{
			CardIndex:    opts.CardIndex,
			Format:       f,
			Channels:     2,
			Rate:         alsaRate,
			BufferPreset: opts.BufferPreset,
			IOMode:       opts.IOMode,
		})
		if openErr == nil {
			break
		}
	}
	if sink == nil {
		p.logger.Error("testbench ALSA open failed", "err", openErr)
		p.mu.Lock()
		p.lastErr = openErr.Error()
		p.state = "stop"
		p.source = ""
		p.cancel = nil
		p.done = nil
		p.mu.Unlock()
		return
	}
	p.setStreamHardwareActive(true, opts.CardIndex)
	defer func() {
		_ = sink.Drop()
		_ = sink.Close()
		p.setStreamHardwareActive(false, opts.CardIndex)
		p.mu.Lock()
		p.activeSink = nil
		p.cancel = nil
		p.done = nil
		p.state = "stop"
		p.source = ""
		p.mu.Unlock()
	}()

	src := newTestbenchFrameSource(cfg, sink.Format(), alsaRate)
	inLabel, outLabel := describeTestbench(cfg, sink.Format(), alsaRate)

	p.mu.Lock()
	p.activeSink = sink
	p.inputPath = inLabel
	p.outputPath = outLabel
	p.outputMode = outMode
	p.alsaFormat = FormatName(sink.Format())
	p.ioMode = sink.ActualIOMode()
	p.mu.Unlock()

	chunkFrames := sink.PeriodFrames()
	if chunkFrames <= 0 {
		chunkFrames = 2048
	} else if chunkFrames > 32768 {
		chunkFrames = 32768
	}
	buf := p.dmaBufIn(chunkFrames * sink.FrameBytes())
	var totalFrames uint64

	for {
		if ctx.Err() != nil {
			return
		}
		tRead := time.Now()
		frames, _ := src.ReadFrames(buf, chunkFrames)
		readWait := time.Since(tRead)
		if frames > 0 {
			tWrite := time.Now()
			if err := sink.WriteFrames(buf, frames); err != nil {
				if ctx.Err() == nil {
					p.logger.Warn("testbench ALSA write error", "err", err)
				}
				return
			}
			p.recordPeriod(readWait, time.Since(tWrite), frames, alsaRate)
			totalFrames += uint64(frames)
			if alsaRate > 0 {
				p.mu.Lock()
				p.elapsed = float64(totalFrames) / float64(alsaRate)
				p.mu.Unlock()
			}
		}
	}
}

func hasFormat(list []string, target string) bool {
	for _, f := range list {
		if f == target {
			return true
		}
	}
	return false
}
