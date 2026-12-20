package player

import "unsafe"

// ALSA PCM access modes (include/uapi/sound/asound.h).
const (
	sndPCMAccessMMAPInterleaved = 0
	sndPCMAccessRWInterleaved   = 3
)

// ALSA PCM states & sync_ptr flags (include/uapi/sound/asound.h).
const (
	sndPCMStateSetup     = 1
	sndPCMStatePrepared  = 2
	sndPCMStateRunning   = 3
	sndPCMStateXRun      = 4
	sndPCMStateSuspended = 7

	sndPCMSyncPtrHWSync   = 1 << 0
	sndPCMSyncPtrAppl     = 1 << 1
	sndPCMSyncPtrAvailMin = 1 << 2
)

// BufferPreset defines latency vs jitter immunity targets for ALSA hardware buffering.
const (
	BufferPresetLow      = "low"      // ~40 ms total (10 ms period x 4) — SDM Low-Latency
	BufferPresetBalanced = "balanced" // ~200 ms total (50 ms period x 4) — Default
	BufferPresetSafe     = "safe"     // ~500 ms total (100 ms period x 5) — Wi-Fi / High-Jitter
)

// IOMode selects ALSA frame transfer mode.
const (
	IOModeRW        = "rw"         // SNDRV_PCM_ACCESS_RW_INTERLEAVED
	IOModeMMAP      = "mmap"       // SNDRV_PCM_ACCESS_MMAP_INTERLEAVED (zero-copy DMA ring buffer)
	IOModeMMAPSlice = "mmap_slice" // Diretta-style 1 ms Constant-Load Micro-Slice MMAP pacing (H12)
)

// ComputeMicroSliceFrames computes an even ~1.0 ms frame quantum (aligned to 8 x 125 us USB 2.0 microframes)
// for Diretta-style Constant-Load MMAP pacing (H12), keeping CPU/DRAM current ripple >= 1 kHz above audible bass.
func ComputeMicroSliceFrames(rate, periodFrames int) int {
	if rate <= 0 {
		return 64
	}
	// 1.0 ms quantum = rate / 1000 frames.
	q := (rate + 500) / 1000
	if q < 32 {
		q = 32
	}
	if periodFrames >= 64 && q > periodFrames/2 {
		q = periodFrames / 2
	}
	// Always even so DoP 0x05/0xFA alternating frame parity is preserved across slices.
	if q%2 != 0 {
		q++
	}
	return q
}

// BufferTargets returns (periodMs, periods) for a named buffer preset.
// Using fine 4-10 ms hardware periods keeps DSD256/DSD512 DMA chunks inside the 32 KB Cortex-A53 L1 D-cache
// and eliminates coarse 20 ms ALSA pointer staircase jitter while preserving full 240-500 ms ring cushion!
func BufferTargets(preset string) (periodMs int, periods int) {
	switch preset {
	case BufferPresetLow:
		return 4, 12 // ~48 ms total (12 x 4 ms)
	case BufferPresetSafe:
		return 10, 50 // ~500 ms total (50 x 10 ms)
	default:
		return 5, 48 // ~240 ms total (48 x 5 ms, ~120 ms pre-start hardware cushion, 28 KB L1-resident @ DSD512)
	}
}

// ALSA PCM sample formats (include/uapi/sound/asound.h).
const (
	FmtS16LE    = 2
	FmtS24LE    = 6
	FmtS32LE    = 10
	FmtS24_3LE  = 32
	FmtDSDU8    = 48
	FmtDSDU16LE = 49
	FmtDSDU32LE = 50
	FmtDSDU16BE = 51
	FmtDSDU32BE = 52
)

// ALSA HW parameter indices.
const (
	hwParamAccess     = 0
	hwParamFormat     = 1
	hwParamSubformat  = 2
	hwParamFirstMask  = 0
	hwParamLastMask   = 2

	hwParamFirstInterval = 8
	hwParamSampleBits    = 8
	hwParamFrameBits     = 9
	hwParamChannels      = 10
	hwParamRate          = 11
	hwParamPeriodTime    = 12
	hwParamPeriodSize    = 13
	hwParamPeriodBytes   = 14
	hwParamPeriods       = 15
	hwParamBufferTime    = 16
	hwParamBufferSize    = 17
	hwParamBufferBytes   = 18
	hwParamTickTime      = 19
	hwParamLastInterval  = 19
)

// Linux generic ioctl encoding (identical on arm64 and amd64).
const (
	iocNone  = 0
	iocWrite = 1
	iocRead  = 2
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (typ << 8) | nr
}

var (
	ioctlPCMHWRefine     = ioc(iocRead|iocWrite, 'A', 0x10, unsafe.Sizeof(sndPCMHWParams{}))
	ioctlPCMHWParams     = ioc(iocRead|iocWrite, 'A', 0x11, unsafe.Sizeof(sndPCMHWParams{}))
	ioctlPCMHWFree       = ioc(iocNone, 'A', 0x12, 0)
	ioctlPCMSWParams     = ioc(iocRead|iocWrite, 'A', 0x13, unsafe.Sizeof(sndPCMSWParams{}))
	ioctlPCMSyncPtr      = ioc(iocRead|iocWrite, 'A', 0x23, unsafe.Sizeof(sndPCMSyncPtr{}))
	ioctlPCMPrepare      = ioc(iocNone, 'A', 0x40, 0)
	ioctlPCMStart        = ioc(iocNone, 'A', 0x42, 0)
	ioctlPCMDrop         = ioc(iocNone, 'A', 0x43, 0)
	ioctlPCMDrain        = ioc(iocNone, 'A', 0x44, 0)
	ioctlPCMWriteIFrames = ioc(iocWrite, 'A', 0x50, unsafe.Sizeof(sndXferi{}))
)

type sndMask struct {
	Bits [8]uint32
}

type sndInterval struct {
	Min   uint32
	Max   uint32
	Flags uint32 // bit0: openmin, bit1: openmax, bit2: integer, bit3: empty
}

// sndPCMHWParams matches Linux 64-bit `struct snd_pcm_hw_params` (608 bytes).
type sndPCMHWParams struct {
	Flags     uint32
	Masks     [hwParamLastMask - hwParamFirstMask + 1]sndMask
	MRes      [5]sndMask
	Intervals [hwParamLastInterval - hwParamFirstInterval + 1]sndInterval
	IRes      [9]sndInterval
	RMask     uint32
	CMask     uint32
	Info      uint32
	MSBits    uint32
	RateNum   uint32
	RateDen   uint32
	FIFOSize  uint64
	Reserved  [64]byte
}

// sndPCMSWParams matches Linux 64-bit `struct snd_pcm_sw_params` (136 bytes).
type sndPCMSWParams struct {
	TStampMode       int32
	PeriodStep       uint32
	SleepMin         uint32
	_                uint32 // 64-bit alignment padding before uint64
	AvailMin         uint64
	XferAlign        uint64
	StartThreshold   uint64
	StopThreshold    uint64
	SilenceThreshold uint64
	SilenceSize      uint64
	Boundary         uint64
	Proto            uint32
	TStampType       uint32
	Reserved         [56]byte
}

// sndXferi matches Linux 64-bit `struct snd_xferi` (24 bytes).
type sndXferi struct {
	Result int64
	Buf    uintptr
	Frames uint64
}

// sndPCMSyncPtr matches Linux 64-bit `struct snd_pcm_sync_ptr` (136 bytes).
type sndPCMSyncPtr struct {
	Flags uint32
	_     uint32 // 8-byte alignment padding before union s
	// union s: struct snd_pcm_mmap_status (56 bytes) padded to 64 bytes
	State          int32
	Pad1           int32
	HWPtr          uint64
	TStamp         [2]int64
	SuspendedState int32
	Pad3           int32
	AudioTStamp    [2]int64
	SPad           [8]byte
	// union c: struct snd_pcm_mmap_control (16 bytes) padded to 64 bytes
	ApplPtr  uint64
	AvailMin uint64
	CPad     [48]byte
}

func (p *sndPCMHWParams) initAny() {
	*p = sndPCMHWParams{}
	for i := range p.Masks {
		for j := range p.Masks[i].Bits {
			p.Masks[i].Bits[j] = 0xFFFFFFFF
		}
	}
	for i := range p.Intervals {
		p.Intervals[i].Min = 0
		p.Intervals[i].Max = 0xFFFFFFFF
		p.Intervals[i].Flags = 0
	}
	p.RMask = 0xFFFFFFFF
}

func (p *sndPCMHWParams) setMask(param int, bit uint32) {
	m := &p.Masks[param-hwParamFirstMask]
	for i := range m.Bits {
		m.Bits[i] = 0
	}
	m.Bits[bit/32] = 1 << (bit % 32)
}

func (p *sndPCMHWParams) setIntervalExact(param int, val uint32) {
	iv := &p.Intervals[param-hwParamFirstInterval]
	iv.Min = val
	iv.Max = val
	iv.Flags = 1 << 2 // integer
}

func (p *sndPCMHWParams) setIntervalRange(param int, minVal, maxVal uint32) {
	iv := &p.Intervals[param-hwParamFirstInterval]
	iv.Min = minVal
	iv.Max = maxVal
	iv.Flags = 1 << 2 // integer
}

func (p *sndPCMHWParams) getInterval(param int) (minVal, maxVal uint32) {
	iv := &p.Intervals[param-hwParamFirstInterval]
	return iv.Min, iv.Max
}

// FormatName returns the ALSA string name for an ALSA format enum.
func FormatName(fmtID uint32) string {
	switch fmtID {
	case FmtS16LE:
		return "S16_LE"
	case FmtS24LE:
		return "S24_LE"
	case FmtS24_3LE:
		return "S24_3LE"
	case FmtS32LE:
		return "S32_LE"
	case FmtDSDU8:
		return "DSD_U8"
	case FmtDSDU16LE:
		return "DSD_U16_LE"
	case FmtDSDU16BE:
		return "DSD_U16_BE"
	case FmtDSDU32LE:
		return "DSD_U32_LE"
	case FmtDSDU32BE:
		return "DSD_U32_BE"
	default:
		return "UNKNOWN"
	}
}

// BytesPerSample returns the byte width of one channel sample for fmtID.
func BytesPerSample(fmtID uint32) int {
	switch fmtID {
	case FmtS16LE, FmtDSDU16LE, FmtDSDU16BE:
		return 2
	case FmtS24_3LE:
		return 3
	case FmtS24LE, FmtS32LE, FmtDSDU32LE, FmtDSDU32BE:
		return 4
	case FmtDSDU8:
		return 1
	default:
		return 4
	}
}
