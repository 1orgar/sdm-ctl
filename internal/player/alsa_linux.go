//go:build linux

package player

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// SinkConfig describes hardware stream parameters requested for the ALSA PCM device.
type SinkConfig struct {
	CardIndex      int
	Format         uint32 // FmtDSDU32BE, FmtS32LE, etc.
	Channels       int
	Rate           int    // ALSA frame rate (e.g. 705600 for DSD512, 44100 for CD PCM)
	BufferPreset   string // "low", "balanced", "safe"
	IOMode         string // "rw", "mmap"
	ImmediateStart bool   // start USB ISO URBs on the very first period (used by UAC2 hardware primer)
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

type linuxALSASink struct {
	fd           int
	format       uint32
	channels     int
	rate         int
	frameBytes   int
	periodFrames int
	bufferFrames int
	startFrames  uframes
	boundary     uframes
	ioMode       string

	// MMAP_INTERLEAVED fields (nil when ioMode == "rw").
	mmapBuf            []byte
	applPtr            uframes
	lastBufferedFrames uframes

	// H12: Diretta-style 1 ms Constant-Load Micro-Slice MMAP pacing.
	microSlice  bool
	sliceFrames int
	nextSliceAt time.Time

	mu     sync.Mutex
	closed bool
}

// OpenALSASink opens /dev/snd/pcmC<cardIndex>D0p directly via Linux ALSA ioctls (zero CGO, zero libasound).
// When IOMode=="mmap" or "mmap_slice", attempts zero-copy MMAP_INTERLEAVED and gracefully falls back to RW_INTERLEAVED if unsupported.
func OpenALSASink(cfg SinkConfig) (AudioSink, error) {
	if cfg.IOMode == IOModeMMAP || cfg.IOMode == IOModeMMAPSlice {
		if sink, err := openALSASinkWithAccess(cfg, sndPCMAccessMMAPInterleaved, cfg.IOMode); err == nil {
			return sink, nil
		}
		// Fallback to RW_INTERLEAVED if the USB driver rejects mmap.
	}
	return openALSASinkWithAccess(cfg, sndPCMAccessRWInterleaved, IOModeRW)
}

func openALSASinkWithAccess(cfg SinkConfig, accessMode uint32, modeLabel string) (AudioSink, error) {
	devPath := fmt.Sprintf("/dev/snd/pcmC%dD0p", cfg.CardIndex)
	fd, err := syscall.Open(devPath, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", devPath, err)
	}

	ok := false
	defer func() {
		if !ok {
			_ = syscall.Close(fd)
		}
	}()

	var hw sndPCMHWParams
	hw.initAny()
	hw.setMask(hwParamAccess, accessMode)
	hw.setMask(hwParamFormat, cfg.Format)
	hw.setMask(hwParamSubformat, 0) // STD
	hw.setIntervalExact(hwParamChannels, uint32(cfg.Channels))
	hw.setIntervalExact(hwParamRate, uint32(cfg.Rate))

	if err := ioctlPtr(fd, ioctlPCMHWRefine, unsafe.Pointer(&hw)); err != nil {
		return nil, fmt.Errorf("alsa hw_refine (%s %s @ %dHz, %dch): %w",
			modeLabel, FormatName(cfg.Format), cfg.Rate, cfg.Channels, err)
	}

	minPeriod, maxPeriod := hw.getInterval(hwParamPeriodSize)
	minBuf, maxBuf := hw.getInterval(hwParamBufferSize)

	periodMs, numPeriods := BufferTargets(cfg.BufferPreset)
	targetPeriod := uint32((int64(cfg.Rate) * int64(periodMs)) / 1000)
	if targetPeriod == 0 {
		targetPeriod = 256
	}
	wantPeriod := clampU32(targetPeriod, minPeriod, maxPeriod)
	if wantPeriod == 0 {
		wantPeriod = minPeriod
	}
	wantBuf := clampU32(wantPeriod*uint32(numPeriods), minBuf, maxBuf)

	hwPinned := hw
	hwPinned.RMask = 0xFFFFFFFF
	maxWantPeriod := clampU32(wantPeriod*2, wantPeriod, maxPeriod)
	maxWantBuf := clampU32(wantBuf+wantPeriod*2, wantBuf, maxBuf)
	hwPinned.setIntervalRange(hwParamPeriodSize, wantPeriod, maxWantPeriod)
	hwPinned.setIntervalRange(hwParamBufferSize, wantBuf, maxWantBuf)

	if err := ioctlPtr(fd, ioctlPCMHWParams, unsafe.Pointer(&hwPinned)); err != nil {
		// Fallback 1: relax upper bounds if the USB driver requires a specific power-of-two/URB multiple.
		hwWide := hw
		hwWide.RMask = 0xFFFFFFFF
		hwWide.setIntervalRange(hwParamPeriodSize, wantPeriod, maxPeriod)
		hwWide.setIntervalRange(hwParamBufferSize, wantBuf, maxBuf)
		if errWide := ioctlPtr(fd, ioctlPCMHWParams, unsafe.Pointer(&hwWide)); errWide == nil {
			hwPinned = hwWide
		} else {
			hw.RMask = 0xFFFFFFFF
			if err2 := ioctlPtr(fd, ioctlPCMHWParams, unsafe.Pointer(&hw)); err2 != nil {
				return nil, fmt.Errorf("alsa hw_params (%s %s @ %dHz): %w", modeLabel, FormatName(cfg.Format), cfg.Rate, err2)
			}
			hwPinned = hw
		}
	}

	actualPeriod, _ := hwPinned.getInterval(hwParamPeriodSize)
	actualBuf, _ := hwPinned.getInterval(hwParamBufferSize)
	if actualPeriod == 0 {
		actualPeriod = 1024
	}
	if actualBuf == 0 {
		actualBuf = actualPeriod * 4
	}

	// Build a 50% pre-start DMA cushion (clamped to <= 120 ms max start delay on oversized driver buffers)
	// so real-time 1.000x live modulators (AMR DSD128-DSD512) never ride on the razor's edge of 1 period!
	startFrames := uframes(actualBuf / 2)
	if cfg.ImmediateStart {
		startFrames = uframes(actualPeriod)
	} else {
		if maxStart := uframes((int64(cfg.Rate) * 120) / 1000); maxStart > uframes(actualPeriod*2) && startFrames > maxStart {
			startFrames = maxStart
		}
		if minStart := uframes(actualPeriod * 2); minStart <= uframes(actualBuf) && startFrames < minStart {
			startFrames = minStart
		}
	}
	if startFrames == 0 || startFrames > uframes(actualBuf) {
		startFrames = uframes(actualPeriod)
	}

	sw := sndPCMSWParams{
		TStampMode:     1,
		PeriodStep:     1,
		AvailMin:       uframes(actualPeriod),
		XferAlign:      1,
		StartThreshold: startFrames,
		StopThreshold:  uframes(actualBuf),
	}
	if err := ioctlPtr(fd, ioctlPCMSWParams, unsafe.Pointer(&sw)); err != nil {
		return nil, fmt.Errorf("alsa sw_params: %w", err)
	}

	if err := ioctlNoArg(fd, ioctlPCMPrepare); err != nil {
		return nil, fmt.Errorf("alsa prepare: %w", err)
	}

	frameBytes := BytesPerSample(cfg.Format) * cfg.Channels
	var mmapBuf []byte
	if accessMode == sndPCMAccessMMAPInterleaved {
		mmapSize := int(actualBuf) * frameBytes
		mapped, err := syscall.Mmap(fd, 0, mmapSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			return nil, fmt.Errorf("alsa mmap (%d bytes): %w", mmapSize, err)
		}
		mmapBuf = mapped
	}

	boundary := sw.Boundary
	if boundary == 0 {
		boundary = uframes(actualBuf)
	}

	ok = true
	return &linuxALSASink{
		fd:           fd,
		format:       cfg.Format,
		channels:     cfg.Channels,
		rate:         cfg.Rate,
		frameBytes:   frameBytes,
		periodFrames: int(actualPeriod),
		bufferFrames: int(actualBuf),
		startFrames:  startFrames,
		boundary:     boundary,
		ioMode:       modeLabel,
		mmapBuf:      mmapBuf,
		microSlice:   modeLabel == IOModeMMAPSlice,
		sliceFrames:  ComputeMicroSliceFrames(cfg.Rate, int(actualPeriod)),
	}, nil
}

func (s *linuxALSASink) PeriodFrames() int    { return s.periodFrames }
func (s *linuxALSASink) BufferFrames() int    { return s.bufferFrames }
func (s *linuxALSASink) FrameBytes() int      { return s.frameBytes }
func (s *linuxALSASink) Format() uint32       { return s.format }
func (s *linuxALSASink) ActualIOMode() string { return s.ioMode }

func (s *linuxALSASink) WriteFrames(buf []byte, frames int) error {
	if frames <= 0 {
		return nil
	}
	if s.mmapBuf != nil {
		if s.microSlice {
			return s.writeFramesMMAPSlice(buf, frames)
		}
		return s.writeFramesMMAP(buf, frames)
	}
	return s.writeFramesRW(buf, frames)
}

// writeFramesMMAPSlice feeds the MMAP DMA ring in uniform ~1.0 ms micro-slices (H12: Diretta-style constant load),
// preventing large 20-100 Hz burst copies on the SBC DRAM bus once the hardware start cushion is established.
func (s *linuxALSASink) writeFramesMMAPSlice(buf []byte, frames int) error {
	step := s.sliceFrames
	if step <= 0 || step >= frames {
		return s.writeFramesMMAP(buf, frames)
	}
	off := 0
	rem := frames
	for rem > 0 {
		chunk := step
		if chunk > rem {
			chunk = rem
		}
		nBytes := chunk * s.frameBytes
		if err := s.writeFramesMMAP(buf[off:off+nBytes], chunk); err != nil {
			return err
		}
		off += nBytes
		rem -= chunk

		// Pace only when ring buffer has >= 2 periods of safety cushion; never delay pre-fill or recovery!
		if rem > 0 && s.rate > 0 && s.lastBufferedFrames >= uframes(s.periodFrames*2) {
			chunkDur := time.Duration(int64(chunk) * int64(time.Second) / int64(s.rate))
			now := time.Now()
			if s.nextSliceAt.IsZero() || now.Sub(s.nextSliceAt) > 10*time.Millisecond {
				s.nextSliceAt = now.Add(chunkDur)
			} else {
				s.nextSliceAt = s.nextSliceAt.Add(chunkDur)
			}
			if wait := time.Until(s.nextSliceAt); wait > 150*time.Microsecond {
				// Sleep directly via Linux kernel high-resolution hrtimer on this locked SCHED_FIFO thread.
				// NsecToTimespec handles 32-bit vs 64-bit Timespec fields across armv7 and arm64.
				ts := syscall.NsecToTimespec(wait.Nanoseconds())
				_ = syscall.Nanosleep(&ts, nil)
			}
		}
	}
	return nil
}

func (s *linuxALSASink) writeFramesRW(buf []byte, frames int) error {
	offset := 0
	remaining := frames

	for remaining > 0 {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errors.New("alsa sink closed")
		}
		fd := s.fd
		s.mu.Unlock()

		xfer := sndXferi{
			Buf:    uintptr(unsafe.Pointer(&buf[offset])),
			Frames: uframes(remaining),
		}
		err := ioctlPtr(fd, ioctlPCMWriteIFrames, unsafe.Pointer(&xfer))
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ESTRPIPE) || errors.Is(err, syscall.EBADFD) {
				if prepErr := ioctlNoArg(fd, ioctlPCMPrepare); prepErr != nil {
					return fmt.Errorf("alsa xrun/setup recovery prepare: %w", prepErr)
				}
				continue
			}
			return fmt.Errorf("alsa writei_frames: %w", err)
		}

		written := int(xfer.Result)
		if written <= 0 {
			continue
		}
		remaining -= written
		offset += written * s.frameBytes
	}
	return nil
}

func (s *linuxALSASink) writeFramesMMAP(buf []byte, frames int) error {
	offset := 0
	remaining := frames
	bufSize := uframes(s.bufferFrames)

	for remaining > 0 {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errors.New("alsa sink closed")
		}
		fd := s.fd
		s.mu.Unlock()

		// Query hardware pointer & stream state from kernel.
		var sp sndPCMSyncPtr
		sp.Flags = sndPCMSyncPtrHWSync | sndPCMSyncPtrAppl | sndPCMSyncPtrAvailMin
		sp.ApplPtr = s.applPtr
		sp.AvailMin = uframes(s.periodFrames)
		if err := ioctlPtr(fd, ioctlPCMSyncPtr, unsafe.Pointer(&sp)); err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ESTRPIPE) || errors.Is(err, syscall.EBADFD) {
				if prepErr := ioctlNoArg(fd, ioctlPCMPrepare); prepErr != nil {
					return fmt.Errorf("alsa mmap sync_ptr recovery prepare: %w", prepErr)
				}
				s.applPtr = 0
				s.lastBufferedFrames = 0
				s.nextSliceAt = time.Time{}
				continue
			}
			return fmt.Errorf("alsa sync_ptr: %w", err)
		}

		if sp.State == sndPCMStateXRun || sp.State == sndPCMStateSetup || sp.State == sndPCMStateSuspended || sp.State == 0 {
			if err := ioctlNoArg(fd, ioctlPCMPrepare); err != nil {
				return fmt.Errorf("alsa mmap xrun/setup prepare: %w", err)
			}
			s.applPtr = 0
			s.lastBufferedFrames = 0
			s.nextSliceAt = time.Time{}
			continue
		}

		// Compute free frames in the ring buffer (modulo boundary).
		var avail uframes
		if sp.HWPtr+bufSize >= s.applPtr {
			avail = sp.HWPtr + bufSize - s.applPtr
		} else {
			avail = sp.HWPtr + bufSize + s.boundary - s.applPtr
		}
		if avail > bufSize {
			avail %= s.boundary
			if avail > bufSize {
				avail = bufSize
			}
		}

		if avail == 0 {
			if err := waitPollOut(fd, 500); err != nil {
				return err
			}
			continue
		}

		toCopy := uframes(remaining)
		if toCopy > avail {
			toCopy = avail
		}

		// Zero-copy write into mapped DMA ring buffer (handling wrap-around).
		ringPos := s.applPtr % bufSize
		first := bufSize - ringPos
		if first > toCopy {
			first = toCopy
		}
		n1 := int(first) * s.frameBytes
		copy(s.mmapBuf[int(ringPos)*s.frameBytes:int(ringPos)*s.frameBytes+n1], buf[offset:offset+n1])
		offset += n1

		if toCopy > first {
			second := toCopy - first
			n2 := int(second) * s.frameBytes
			copy(s.mmapBuf[0:n2], buf[offset:offset+n2])
			offset += n2
		}

		s.applPtr += toCopy
		if avail >= toCopy {
			s.lastBufferedFrames = bufSize - (avail - toCopy)
		}
		if s.boundary > 0 && s.applPtr >= s.boundary {
			s.applPtr %= s.boundary
		}
		remaining -= int(toCopy)

		// Commit updated appl_ptr to kernel.
		var commit sndPCMSyncPtr
		commit.Flags = 0 // write appl_ptr & avail_min to kernel
		commit.ApplPtr = s.applPtr
		commit.AvailMin = uframes(s.periodFrames)
		if err := ioctlPtr(fd, ioctlPCMSyncPtr, unsafe.Pointer(&commit)); err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ESTRPIPE) || errors.Is(err, syscall.EBADFD) {
				if prepErr := ioctlNoArg(fd, ioctlPCMPrepare); prepErr != nil {
					return fmt.Errorf("alsa mmap commit recovery prepare: %w", prepErr)
				}
				s.applPtr = 0
				s.lastBufferedFrames = 0
				s.nextSliceAt = time.Time{}
				continue
			}
			return fmt.Errorf("alsa mmap commit sync_ptr: %w", err)
		}

		// Start playback once start threshold cushion is filled in PREPARED state.
		thresh := s.startFrames
		if thresh == 0 {
			thresh = uframes(s.periodFrames)
		}
		if sp.State == sndPCMStatePrepared && s.applPtr >= thresh {
			if err := ioctlNoArg(fd, ioctlPCMStart); err != nil && !errors.Is(err, syscall.EBADFD) {
				if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ESTRPIPE) {
					if prepErr := ioctlNoArg(fd, ioctlPCMPrepare); prepErr != nil {
						return fmt.Errorf("alsa mmap start recovery prepare: %w", prepErr)
					}
					s.applPtr = 0
					s.lastBufferedFrames = 0
					s.nextSliceAt = time.Time{}
					continue
				}
				return fmt.Errorf("alsa mmap start: %w", err)
			}
		}
	}
	return nil
}

type linuxPollFD struct {
	Fd      int32
	Events  int16
	Revents int16
}

func waitPollOut(fd int, timeoutMs int) error {
	const pollOut = 0x0004
	pfd := linuxPollFD{Fd: int32(fd), Events: pollOut}
	ts := syscall.NsecToTimespec(int64(timeoutMs) * 1_000_000)
	_, _, errno := syscall.Syscall6(
		syscall.SYS_PPOLL,
		uintptr(unsafe.Pointer(&pfd)),
		1,
		uintptr(unsafe.Pointer(&ts)),
		0,
		0,
		0,
	)
	if errno != 0 && errno != syscall.EINTR {
		return errno
	}
	return nil
}

func (s *linuxALSASink) Drop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.applPtr = 0
	s.lastBufferedFrames = 0
	s.nextSliceAt = time.Time{}
	if err := ioctlNoArg(s.fd, ioctlPCMDrop); err != nil {
		return err
	}
	// Leave an open sink in PREPARED rather than SETUP so subsequent writes resume without EBADFD.
	_ = ioctlNoArg(s.fd, ioctlPCMPrepare)
	return nil
}

func (s *linuxALSASink) Drain() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.mmapBuf != nil && s.applPtr > 0 {
		_ = ioctlNoArg(s.fd, ioctlPCMStart)
	}
	return ioctlNoArg(s.fd, ioctlPCMDrain)
}

func (s *linuxALSASink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	_ = ioctlNoArg(s.fd, ioctlPCMDrop)
	if s.mmapBuf != nil {
		_ = syscall.Munmap(s.mmapBuf)
		s.mmapBuf = nil
	}
	_ = ioctlNoArg(s.fd, ioctlPCMHWFree)
	return syscall.Close(s.fd)
}

func ioctlPtr(fd int, req uintptr, ptr unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(ptr))
	if errno != 0 {
		return errno
	}
	return nil
}

func ioctlNoArg(fd int, req uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func clampU32(v, lo, hi uint32) uint32 {
	if v < lo {
		return lo
	}
	if hi > 0 && v > hi {
		return hi
	}
	return v
}
