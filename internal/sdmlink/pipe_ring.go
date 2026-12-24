package sdmlink

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const sdmPipeRingBytes = 4 * 1024 * 1024 // 4 MiB decoupled ring (~742 ms @ DSD512, ~1.48 s @ DSD256, ~2.97 s @ DSD128)

// sdmRingPipe decouples the high-rate network packet receiver (4,200 pkt/s at DSD512)
// from the SCHED_FIFO ALSA DMA writer thread, eliminating 4,000+ synchronous io.Pipe context switches/sec
// and absorbing packets seamlessly during 80-150 ms USB UAC2 Altset transitions.
type sdmRingPipe struct {
	inUse    atomic.Bool
	mu       sync.Mutex
	notEmpty *sync.Cond
	notFull  *sync.Cond
	buf      []byte
	rPos     int
	wPos     int
	count    int
	gen      uint64
	eof      bool
	aborted  bool
}

func newSDMRingPipe(size int) *sdmRingPipe {
	if size <= 0 {
		size = sdmPipeRingBytes
	}
	p := &sdmRingPipe{
		buf: make([]byte, size),
	}
	p.notEmpty = sync.NewCond(&p.mu)
	p.notFull = sync.NewCond(&p.mu)
	return p
}

func (p *sdmRingPipe) Write(src []byte) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	written := 0
	capLen := len(p.buf)
	for written < len(src) {
		for p.count == capLen && !p.eof && !p.aborted {
			p.notFull.Wait()
		}
		if p.aborted || p.eof {
			return written, io.ErrClosedPipe
		}
		free := capLen - p.count
		toCopy := len(src) - written
		if toCopy > free {
			toCopy = free
		}
		first := capLen - p.wPos
		if first > toCopy {
			first = toCopy
		}
		copy(p.buf[p.wPos:p.wPos+first], src[written:written+first])
		if second := toCopy - first; second > 0 {
			copy(p.buf[0:second], src[written+first:written+toCopy])
		}
		p.wPos = (p.wPos + toCopy) % capLen
		p.count += toCopy
		written += toCopy
		p.notEmpty.Signal()
	}
	return written, nil
}

func (p *sdmRingPipe) Read(dst []byte) (int, error) {
	return p.readGen(0, dst)
}

func (p *sdmRingPipe) readGen(wantGen uint64, dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	for p.count == 0 && !p.eof && !p.aborted && (wantGen == 0 || p.gen == wantGen) {
		p.notEmpty.Wait()
	}
	if wantGen != 0 && p.gen != wantGen {
		return 0, io.ErrClosedPipe
	}
	if p.aborted {
		return 0, io.ErrClosedPipe
	}
	if p.count == 0 && p.eof {
		return 0, io.EOF
	}

	capLen := len(p.buf)
	toCopy := len(dst)
	if toCopy > p.count {
		toCopy = p.count
	}
	first := capLen - p.rPos
	if first > toCopy {
		first = toCopy
	}
	copy(dst[:first], p.buf[p.rPos:p.rPos+first])
	if second := toCopy - first; second > 0 {
		copy(dst[first:toCopy], p.buf[0:second])
	}
	p.rPos = (p.rPos + toCopy) % capLen
	p.count -= toCopy
	if p.count == 0 {
		p.notFull.Broadcast()
	} else {
		p.notFull.Signal()
	}
	return toCopy, nil
}

// Close implements io.ReadCloser (aborts reader & unblocks any waiting writer).
func (p *sdmRingPipe) Close() error {
	p.CloseAbort()
	return nil
}

// CloseEOF marks clean end-of-stream so the ALSA reader drains all remaining buffered bytes before seeing io.EOF.
func (p *sdmRingPipe) CloseEOF() {
	p.mu.Lock()
	p.eof = true
	p.notEmpty.Broadcast()
	p.notFull.Broadcast()
	p.mu.Unlock()
}

// CloseAbort immediately terminates both reader and writer (used on forced preemption or shutdown).
func (p *sdmRingPipe) CloseAbort() {
	p.mu.Lock()
	p.aborted = true
	p.eof = true
	p.count = 0
	p.notEmpty.Broadcast()
	p.notFull.Broadcast()
	p.mu.Unlock()
}

func (p *sdmRingPipe) closeAbortGen(wantGen uint64) {
	p.mu.Lock()
	if wantGen == 0 || p.gen == wantGen {
		p.aborted = true
		p.eof = true
		p.count = 0
		p.notEmpty.Broadcast()
		p.notFull.Broadcast()
	}
	p.mu.Unlock()
}

// TryClaimReusable claims and resets a pre-allocated sdmRingPipe if its previous reader has exited,
// avoiding 4 MiB heap allocations across track transitions!
func (p *sdmRingPipe) TryClaimReusable() bool {
	if !p.inUse.CompareAndSwap(false, true) {
		return false
	}
	p.mu.Lock()
	p.gen++
	if p.gen == 0 {
		p.gen = 1
	}
	p.rPos = 0
	p.wPos = 0
	p.count = 0
	p.eof = false
	p.aborted = false
	p.mu.Unlock()
	return true
}

// ReleaseReusable marks a pre-allocated sdmRingPipe available for reuse once its ALSA reader exits.
func (p *sdmRingPipe) ReleaseReusable() {
	p.inUse.Store(false)
}

func (p *sdmRingPipe) releaseReusableGen(wantGen uint64) {
	p.mu.Lock()
	same := wantGen == 0 || p.gen == wantGen
	p.mu.Unlock()
	if same {
		p.inUse.Store(false)
	}
}

type reusablePipeReader struct {
	rp       *sdmRingPipe
	gen      uint64
	released atomic.Bool
}

func newReusablePipeReader(rp *sdmRingPipe) *reusablePipeReader {
	rp.mu.Lock()
	g := rp.gen
	rp.mu.Unlock()
	return &reusablePipeReader{rp: rp, gen: g}
}

func (r *reusablePipeReader) Read(dst []byte) (int, error) {
	if r.released.Load() || r.rp == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := r.rp.readGen(r.gen, dst)
	if err != nil {
		if r.released.CompareAndSwap(false, true) {
			r.rp.releaseReusableGen(r.gen)
		}
	}
	return n, err
}

func (r *reusablePipeReader) Close() error {
	if r.released.CompareAndSwap(false, true) && r.rp != nil {
		r.rp.closeAbortGen(r.gen)
		r.rp.releaseReusableGen(r.gen)
	}
	return nil
}

// BufferedBytes returns the number of unread audio bytes currently queued in the pipe.
func (p *sdmRingPipe) BufferedBytes() int {
	p.mu.Lock()
	n := p.count
	p.mu.Unlock()
	return n
}

// WaitDrained waits up to maxWait for all queued bytes to be consumed by the ALSA reader,
// returning early if ctx is cancelled, the pipe is aborted, or abortIf() returns true.
func (p *sdmRingPipe) WaitDrained(ctx context.Context, maxWait time.Duration, abortIf func() bool) bool {
	deadline := time.Now().Add(maxWait)
	for {
		p.mu.Lock()
		done := p.count == 0 || p.aborted
		p.mu.Unlock()
		if done {
			return true
		}
		if ctx.Err() != nil || (abortIf != nil && abortIf()) || time.Now().After(deadline) {
			return false
		}
		time.Sleep(4 * time.Millisecond)
	}
}
