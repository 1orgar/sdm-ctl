package player

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"time"
)

// TestbenchConfig configures the built-in 64-bit precision audio signal generator.
type TestbenchConfig struct {
	Signal      string  `json:"signal"`       // "sine", "jtest", "multitone", "white", "pink", "dsd_silence", "dsd_tone"
	FreqHz      float64 `json:"freq_hz"`      // sine frequency in Hz (default 1000)
	LevelDB     float64 `json:"level_db"`     // level in dBFS (default -6, range -120..0)
	SampleRate  int     `json:"sample_rate"`  // PCM Hz (44100..768000) or DSD bit rate (2822400..22579200)
	ChannelMode string  `json:"channel_mode"` // "stereo", "left", "right", "invert"
}

// SweepResult reports the ALSA lock & write test outcome for a single PCM or DSD rate.
type SweepResult struct {
	Label      string  `json:"label"`
	Mode       string  `json:"mode"`   // "PCM" or "Native DSD"
	Format     string  `json:"format"` // e.g. "S32_LE", "DSD_U32_BE"
	ALSARate   int     `json:"alsa_rate"`
	OK         bool    `json:"ok"`
	LockMs     float64 `json:"lock_ms"`
	PeriodSize int     `json:"period_size,omitempty"`
	Error      string  `json:"error,omitempty"`
}

func normalizeTestbenchConfig(cfg TestbenchConfig) TestbenchConfig {
	switch cfg.Signal {
	case "sine", "jtest", "multitone", "white", "pink", "dsd_silence", "dsd_tone":
	default:
		cfg.Signal = "sine"
	}
	if cfg.FreqHz <= 0 {
		cfg.FreqHz = 1000
	}
	if cfg.LevelDB > 0 {
		cfg.LevelDB = 0
	}
	if cfg.LevelDB < -120 {
		cfg.LevelDB = -120
	}
	if cfg.SampleRate <= 0 {
		if cfg.Signal == "dsd_silence" || cfg.Signal == "dsd_tone" {
			cfg.SampleRate = 2822400 // DSD64
		} else {
			cfg.SampleRate = 48000
		}
	}
	switch cfg.ChannelMode {
	case "stereo", "left", "right", "invert":
	default:
		cfg.ChannelMode = "stereo"
	}
	return cfg
}

// testbenchFrameSource synthesizes mathematically pure 64-bit float PCM or Native DSD frames on the fly.
type testbenchFrameSource struct {
	cfg      TestbenchConfig
	outFmt   uint32
	channels int
	alsaRate int
	amp      float64

	sampleIdx uint64
	phase     float64
	phaseInc  float64

	// Multitone (32 logarithmic tones 20 Hz .. 20 kHz)
	mtPhases []float64
	mtIncs   []float64

	// Noise RNG + Voss-McCartney pink filter state
	rng      *rand.Rand
	pinkRows [16]float64
	pinkSum  float64
}

func newTestbenchFrameSource(cfg TestbenchConfig, outFmt uint32, alsaRate int) *testbenchFrameSource {
	cfg = normalizeTestbenchConfig(cfg)
	amp := math.Pow(10.0, cfg.LevelDB/20.0)
	if cfg.LevelDB <= -120 {
		amp = 0
	}

	s := &testbenchFrameSource{
		cfg:      cfg,
		outFmt:   outFmt,
		channels: 2,
		alsaRate: alsaRate,
		amp:      amp,
		phaseInc: 2.0 * math.Pi * cfg.FreqHz / float64(alsaRate),
		rng:      rand.New(rand.NewSource(0x53444D31)),
	}

	if cfg.Signal == "multitone" {
		const nTones = 32
		s.mtPhases = make([]float64, nTones)
		s.mtIncs = make([]float64, nTones)
		minF := 20.0
		maxF := math.Min(20000.0, float64(alsaRate)*0.45)
		ratio := math.Pow(maxF/minF, 1.0/float64(nTones-1))
		for i := 0; i < nTones; i++ {
			f := minF * math.Pow(ratio, float64(i))
			s.mtIncs[i] = 2.0 * math.Pi * f / float64(alsaRate)
			// Schroeder phase distribution for low crest factor.
			s.mtPhases[i] = math.Pi * float64(i*(i+1)) / float64(nTones)
		}
	}

	return s
}

func (s *testbenchFrameSource) SeekTo(_ float64) (float64, error) {
	return 0, errors.New("testbench signal generator does not support seeking")
}

func (s *testbenchFrameSource) ReadFrames(dst []byte, maxFrames int) (int, error) {
	if s.cfg.Signal == "dsd_silence" || s.cfg.Signal == "dsd_tone" {
		return s.readDSDFrames(dst, maxFrames), nil
	}

	frameBytes := BytesPerSample(s.outFmt) * s.channels
	if frameBytes <= 0 || maxFrames <= 0 {
		return 0, nil
	}
	if len(dst) < maxFrames*frameBytes {
		maxFrames = len(dst) / frameBytes
	}

	off := 0
	for i := 0; i < maxFrames; i++ {
		var l, r float64
		switch s.cfg.Signal {
		case "sine":
			v := math.Sin(s.phase) * s.amp
			s.phase += s.phaseInc
			if s.phase >= 2.0*math.Pi {
				s.phase -= 2.0 * math.Pi
			}
			l, r = v, v

		case "jtest":
			// AES/Dunn 24-bit J-Test:
			// Carrier at Fs/4 (period 4 samples: -0.5, -0.5, +0.5, +0.5 scaled to 24-bit code 0xC00000 / 0x400000),
			// modulated by Fs/192 LSB toggle (bit 0 of 24-bit word toggles every 96 samples).
			idx := s.sampleIdx
			var code int32
			if (idx/2)%2 == 0 {
				code = -0x400000 // -0.5 FS in 24-bit
			} else {
				code = 0x3FFFFF // +0.5 FS - 1 LSB
			}
			if (idx/96)%2 == 1 {
				code ^= 1
			}
			v := float64(code) / float64(1<<23)
			l, r = v, v

		case "multitone":
			var sum float64
			for t := range s.mtPhases {
				sum += math.Sin(s.mtPhases[t])
				s.mtPhases[t] += s.mtIncs[t]
				if s.mtPhases[t] >= 2.0*math.Pi {
					s.mtPhases[t] -= 2.0 * math.Pi
				}
			}
			// Normalize 32 tones so peak stays below 0 dBFS.
			v := (sum / 10.0) * s.amp
			l, r = v, v

		case "white":
			v := (s.rng.Float64()*2.0 - 1.0) * s.amp
			l, r = v, v

		case "pink":
			// Voss-McCartney 16-row pink noise generator.
			k := s.sampleIdx
			if k > 0 {
				// Find trailing zeros to choose row to update.
				row := 0
				for tmp := k; (tmp&1) == 0 && row < 15; tmp >>= 1 {
					row++
				}
				s.pinkSum -= s.pinkRows[row]
				nv := s.rng.Float64()*2.0 - 1.0
				s.pinkRows[row] = nv
				s.pinkSum += nv
			}
			white := s.rng.Float64()*2.0 - 1.0
			v := ((s.pinkSum + white) / 6.0) * s.amp
			l, r = v, v
		}

		s.sampleIdx++

		switch s.cfg.ChannelMode {
		case "left":
			r = 0
		case "right":
			l = 0
		case "invert":
			r = -r
		}

		// Clamp safely to [-1.0, +1.0).
		l = clampFloat(l)
		r = clampFloat(r)

		writeSample(dst[off:], s.outFmt, l)
		off += BytesPerSample(s.outFmt)
		writeSample(dst[off:], s.outFmt, r)
		off += BytesPerSample(s.outFmt)
	}

	return maxFrames, nil
}

func (s *testbenchFrameSource) readDSDFrames(dst []byte, maxFrames int) int {
	// Native DSD frame = 4 bytes per channel (32 DSD bits per channel per ALSA frame).
	const frameBytes = 8
	if len(dst) < maxFrames*frameBytes {
		maxFrames = len(dst) / frameBytes
	}

	off := 0
	for i := 0; i < maxFrames; i++ {
		var w uint32
		if s.cfg.Signal == "dsd_silence" {
			// True zero-DC DSD silence pattern (alternating 0x69 bytes = 01101001).
			w = 0x69696969
		} else {
			// Subtle PDM-modulated tone pattern around neutral 50% duty cycle for DSD lock verification.
			// Alternates slightly dense (0x77) vs slightly sparse (0x66) at ~1 kHz rate.
			halfPeriod := uint64(s.alsaRate / int(math.Max(20, s.cfg.FreqHz)) / 2)
			if halfPeriod == 0 {
				halfPeriod = 1
			}
			if (s.sampleIdx/halfPeriod)%2 == 0 {
				w = 0x76767676 // ~56% density
			} else {
				w = 0x62626262 // ~44% density
			}
		}
		s.sampleIdx++

		lWord, rWord := w, w
		switch s.cfg.ChannelMode {
		case "left":
			rWord = 0x69696969
		case "right":
			lWord = 0x69696969
		case "invert":
			rWord = ^rWord
		}

		if s.outFmt == FmtDSDU32LE {
			binary.LittleEndian.PutUint32(dst[off:off+4], lWord)
			binary.LittleEndian.PutUint32(dst[off+4:off+8], rWord)
		} else {
			binary.BigEndian.PutUint32(dst[off:off+4], lWord)
			binary.BigEndian.PutUint32(dst[off+4:off+8], rWord)
		}
		off += frameBytes
	}
	return maxFrames
}

func writeSample(dst []byte, outFmt uint32, v float64) {
	switch outFmt {
	case FmtS16LE:
		s16 := int16(math.Round(v * 32767.0))
		binary.LittleEndian.PutUint16(dst[:2], uint16(s16))
	case FmtS24_3LE:
		s24 := int32(math.Round(v * 8388607.0))
		dst[0] = byte(s24)
		dst[1] = byte(s24 >> 8)
		dst[2] = byte(s24 >> 16)
	default: // FmtS32LE
		s32 := int32(math.Round(v * 2147483647.0))
		binary.LittleEndian.PutUint32(dst[:4], uint32(s32))
	}
}

func clampFloat(v float64) float64 {
	if v > 0.9999999 {
		return 0.9999999
	}
	if v < -0.9999999 {
		return -0.9999999
	}
	return v
}

// describeTestbench builds clear Input -> Output labels for the OLED UI.
func describeTestbench(cfg TestbenchConfig, outFmt uint32, alsaRate int) (inPath, outPath string) {
	cfg = normalizeTestbenchConfig(cfg)
	khz := func(r int) string {
		if r%1000 == 0 {
			return fmt.Sprintf("%d kHz", r/1000)
		}
		return fmt.Sprintf("%.1f kHz", float64(r)/1000.0)
	}

	if cfg.Signal == "dsd_silence" || cfg.Signal == "dsd_tone" {
		tag := dsdRateTag(cfg.SampleRate)
		sigLabel := "DSD Silence 0x69"
		if cfg.Signal == "dsd_tone" {
			sigLabel = fmt.Sprintf("DSD Tone %.0f Hz", cfg.FreqHz)
		}
		inPath = fmt.Sprintf("TESTBENCH · %s (%s)", sigLabel, tag)
		outPath = fmt.Sprintf("Native %s · %s (%s/fr)", tag, FormatName(outFmt), khz(alsaRate))
		return inPath, outPath
	}

	var sigLabel string
	switch cfg.Signal {
	case "sine":
		sigLabel = fmt.Sprintf("Sine %.0f Hz @ %.1f dBFS", cfg.FreqHz, cfg.LevelDB)
	case "jtest":
		sigLabel = "24-bit J-Test (Fs/4 + Fs/192)"
	case "multitone":
		sigLabel = fmt.Sprintf("32-Tone Multitone @ %.1f dBFS", cfg.LevelDB)
	case "white":
		sigLabel = fmt.Sprintf("White Noise @ %.1f dBFS", cfg.LevelDB)
	case "pink":
		sigLabel = fmt.Sprintf("Pink Noise @ %.1f dBFS", cfg.LevelDB)
	}
	inPath = fmt.Sprintf("TESTBENCH · %s (%s)", sigLabel, khz(cfg.SampleRate))
	outPath = fmt.Sprintf("PCM Direct · %s (%s)", FormatName(outFmt), khz(alsaRate))
	return inPath, outPath
}

func dsdRateTag(bitRate int) string {
	switch {
	case bitRate >= 44000000:
		return "DSD1024"
	case bitRate >= 22000000:
		return "DSD512"
	case bitRate >= 11000000:
		return "DSD256"
	case bitRate >= 5500000:
		return "DSD128"
	default:
		return "DSD64"
	}
}

// RunDACRateSweep tests opening & writing 2 periods across standard PCM and Native DSD rates on the selected DAC.
func (p *Player) RunDACRateSweep(ctx context.Context, opts PlayOptions, maxSampleRate int, supportsDSD bool) []SweepResult {
	p.Stop()

	type probeCase struct {
		label    string
		mode     string
		isDSD    bool
		alsaRate int
		fmts     []uint32
	}

	pcmRates := []int{44100, 48000, 88200, 96000, 176400, 192000, 352800, 384000, 705600, 768000}
	cases := make([]probeCase, 0, len(pcmRates)+4)
	for _, r := range pcmRates {
		if maxSampleRate > 0 && r > maxSampleRate {
			continue
		}
		label := fmt.Sprintf("%.1f kHz", float64(r)/1000.0)
		if r%1000 == 0 {
			label = fmt.Sprintf("%d kHz", r/1000)
		}
		cases = append(cases, probeCase{
			label:    "PCM " + label,
			mode:     "PCM",
			alsaRate: r,
			fmts:     []uint32{FmtS32LE, FmtS24_3LE, FmtS16LE},
		})
	}

	if supportsDSD {
		dsdFmts := []uint32{FmtDSDU32BE, FmtDSDU32LE}
		if hasFormat(opts.DACFormats, "DSD_U32_LE") && !hasFormat(opts.DACFormats, "DSD_U32_BE") {
			dsdFmts = []uint32{FmtDSDU32LE, FmtDSDU32BE}
		}
		dsdCases := []struct {
			label    string
			alsaRate int
		}{
			{"DSD64 (2.82 MHz)", 88200},
			{"DSD128 (5.64 MHz)", 176400},
			{"DSD256 (11.29 MHz)", 352800},
			{"DSD512 (22.58 MHz)", 705600},
		}
		for _, dc := range dsdCases {
			if maxSampleRate > 0 && dc.alsaRate > maxSampleRate {
				continue
			}
			cases = append(cases, probeCase{
				label:    dc.label,
				mode:     "Native DSD",
				isDSD:    true,
				alsaRate: dc.alsaRate,
				fmts:     dsdFmts,
			})
		}
	}

	results := make([]SweepResult, 0, len(cases))
	for _, c := range cases {
		if ctx.Err() != nil {
			break
		}
		start := time.Now()
		var (
			sink    AudioSink
			openErr error
		)
		for _, f := range c.fmts {
			sink, openErr = p.openSinkFn(SinkConfig{
				CardIndex:    opts.CardIndex,
				Format:       f,
				Channels:     2,
				Rate:         c.alsaRate,
				BufferPreset: BufferPresetLow,
				IOMode:       opts.IOMode,
			})
			if openErr == nil {
				break
			}
		}

		res := SweepResult{
			Label:    c.label,
			Mode:     c.mode,
			ALSARate: c.alsaRate,
		}
		if sink == nil {
			res.OK = false
			res.LockMs = float64(time.Since(start).Microseconds()) / 1000.0
			if openErr != nil {
				res.Error = openErr.Error()
			}
			results = append(results, res)
			continue
		}

		res.Format = FormatName(sink.Format())
		res.PeriodSize = sink.PeriodFrames()

		// Write 2 periods of true silence (0x69 for DSD, 0x00 for PCM) to verify clock lock without pops.
		frames := sink.PeriodFrames()
		if frames <= 0 || frames > 16384 {
			frames = 1024
		}
		buf := make([]byte, frames*sink.FrameBytes())
		if c.isDSD {
			for i := range buf {
				buf[i] = 0x69
			}
		}

		writeErr := sink.WriteFrames(buf, frames)
		if writeErr == nil {
			writeErr = sink.WriteFrames(buf, frames)
		}
		_ = sink.Drop()
		_ = sink.Close()

		res.LockMs = math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
		if writeErr != nil {
			res.OK = false
			res.Error = writeErr.Error()
		} else {
			res.OK = true
		}
		results = append(results, res)
	}

	return results
}
