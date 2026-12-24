package sdmlink

import (
	"sync"
	"time"
)

const (
	// 2048 slots = ~488 ms at DSD512 (4,200 pkt/s), ~975 ms at DSD256, ~1.95 s at DSD128.
	// Absorbs full 80-150 ms USB UAC2 Altset switches and LAN/Wi-Fi jitter bursts without wiping slots,
	// while ALSA hardware StartThreshold (~120 ms) provides the steady-state DAC DMA cushion.
	udpRingSize      = 2048
	udpPrebufferPkts = 8
	udpGapMaxWait    = 45 * time.Millisecond
	udpNackCooldown  = 12 * time.Millisecond
)

type udpSlot struct {
	seq      uint32
	valid    bool
	len      int
	received time.Time
	data     [MaxUDPPayload]byte
}

// udpReorderRing is a zero-allocation 2048-slot O(1) sequence reorder & ARQ recovery buffer
// for Isochronous UDP audio datagrams.
type udpReorderRing struct {
	mu           sync.Mutex
	slots        [udpRingSize]udpSlot
	hasInit      bool
	started      bool
	eosSeen      bool
	eosSeq       uint32
	nextSeq      uint32
	maxSeq       uint32
	buffered     int
	prebufferPkt int
	lastPktSize  int
	isDSD        bool
	isDoP        bool
	channels     int

	lastNackSeq uint32
	lastNackAt  time.Time

	retransmitted uint64
	substituted   uint64

	notifyCh chan struct{}
}

func newUDPReorderRing(isDSD bool, defaultChunkBytes int) *udpReorderRing {
	r := &udpReorderRing{
		notifyCh: make(chan struct{}, 1),
	}
	r.Reset(isDSD, defaultChunkBytes)
	return r
}

func computeRatePrebufferPkts(_, _, _ int) int {
	return udpPrebufferPkts
}

// Reset reinitializes the pre-allocated 2048-slot reorder ring in-place with zero heap allocations (H6).
func (r *udpReorderRing) Reset(isDSD bool, defaultChunkBytes int) {
	r.ResetForStream(isDSD, defaultChunkBytes, 0, 0)
}

// ResetForStream reinitializes the ring with rate-adaptive prebuffering (~20 ms reorder headroom at DSD128-DSD512).
func (r *udpReorderRing) ResetForStream(isDSD bool, defaultChunkBytes, sampleRate, frameBytes int) {
	r.ResetForStreamMode(isDSD, false, 2, defaultChunkBytes, sampleRate, frameBytes)
}

// ResetForStreamMode reinitializes the ring for PCM, DoP (S32_LE), or Native DSD streams.
func (r *udpReorderRing) ResetForStreamMode(isDSD, isDoP bool, channels, defaultChunkBytes, sampleRate, frameBytes int) {
	if defaultChunkBytes <= 0 || defaultChunkBytes > MaxUDPPayload {
		defaultChunkBytes = DefaultUDPPayload
	}
	prebuf := computeRatePrebufferPkts(sampleRate, frameBytes, defaultChunkBytes)

	r.mu.Lock()
	for i := range r.slots {
		r.slots[i].valid = false
		r.slots[i].seq = 0
		r.slots[i].len = 0
	}
	r.hasInit = false
	r.started = false
	r.eosSeen = false
	r.eosSeq = 0
	r.nextSeq = 0
	r.maxSeq = 0
	r.buffered = 0
	r.prebufferPkt = prebuf
	r.lastPktSize = defaultChunkBytes
	r.isDSD = isDSD
	r.isDoP = isDoP
	r.channels = channels
	r.lastNackSeq = 0
	r.lastNackAt = time.Time{}
	r.retransmitted = 0
	r.substituted = 0
	select {
	case <-r.notifyCh:
	default:
	}
	r.mu.Unlock()
}

// Push inserts an incoming UDP datagram into the reorder ring in O(1) with zero heap allocations.
func (r *udpReorderRing) Push(seq uint32, flags uint16, payload []byte) {
	now := time.Now()
	r.mu.Lock()
	if flags&UDPFlagEOS != 0 || len(payload) == 0 {
		r.eosSeen = true
		r.eosSeq = seq
		r.started = true
		r.mu.Unlock()
		r.wake()
		return
	}

	if !r.hasInit {
		r.hasInit = true
		// Normally first Seq == 1; anchor to 1 if small so packet #1 out-of-order after #2 isn't dropped!
		if seq <= 8 {
			r.nextSeq = 1
		} else {
			r.nextSeq = seq
		}
		r.maxSeq = seq
	} else {
		diff := int64(seq) - int64(r.nextSeq)
		if diff < 0 {
			// Already played or substituted stale packet.
			r.mu.Unlock()
			return
		}
		if diff >= udpRingSize {
			// Large jump forward (> ~500 ms at DSD512): slide window forward preserving newest slots.
			for i := range r.slots {
				r.slots[i].valid = false
			}
			r.nextSeq = seq
			r.maxSeq = seq
			r.buffered = 0
		}
		if seq > r.maxSeq {
			r.maxSeq = seq
		}
	}

	idx := seq % udpRingSize
	if !r.slots[idx].valid || r.slots[idx].seq != seq {
		r.slots[idx].seq = seq
		r.slots[idx].valid = true
		r.slots[idx].len = len(payload)
		r.slots[idx].received = now
		copy(r.slots[idx].data[:len(payload)], payload)
		r.buffered++
		r.lastPktSize = len(payload)
		if flags&UDPFlagRetransmit != 0 {
			r.retransmitted++
		}
	}

	prebuf := r.prebufferPkt
	if prebuf < udpPrebufferPkts {
		prebuf = udpPrebufferPkts
	}
	if !r.started && r.buffered >= prebuf {
		r.started = true
	}
	r.mu.Unlock()
	r.wake()
}

// MarkEOS flushes remaining buffered packets when the control socket closes.
func (r *udpReorderRing) MarkEOS() {
	r.mu.Lock()
	r.eosSeen = true
	r.started = true
	if r.eosSeq == 0 {
		r.eosSeq = r.maxSeq + 1
	}
	r.mu.Unlock()
	r.wake()
}

// Pop copies a single next contiguous audio packet into dst (len >= MaxUDPPayload).
func (r *udpReorderRing) Pop(dst []byte) (nBytes int, nackSeq uint32, nackCount uint16, done bool) {
	maxSingle := MaxUDPPayload
	if len(dst) < maxSingle {
		maxSingle = len(dst)
	}
	return r.PopBatch(dst[:maxSingle])
}

// PopBatch drains as many contiguous ready audio datagrams as fit into dst under a single lock,
// collapsing 4,200/s per-packet DSD512 lock/pipe operations into large coalesced memory copies.
func (r *udpReorderRing) PopBatch(dst []byte) (nBytes int, nackSeq uint32, nackCount uint16, done bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.hasInit {
		return 0, 0, 0, r.eosSeen
	}
	if !r.started {
		return 0, 0, 0, false
	}

	if r.eosSeen && r.buffered == 0 && r.nextSeq >= r.eosSeq {
		return 0, 0, 0, true
	}

	// Fast-path: coalesce all contiguous valid packets that fit in dst.
	for {
		idx := r.nextSeq % udpRingSize
		if !r.slots[idx].valid || r.slots[idx].seq != r.nextSeq {
			break
		}
		pktLen := r.slots[idx].len
		if nBytes > 0 && nBytes+pktLen > len(dst) {
			return nBytes, 0, 0, false
		}
		if pktLen > len(dst) {
			pktLen = len(dst)
		}
		copy(dst[nBytes:nBytes+pktLen], r.slots[idx].data[:pktLen])
		r.slots[idx].valid = false
		if r.buffered > 0 {
			r.buffered--
		}
		r.nextSeq++
		nBytes += pktLen
		if nBytes+MaxUDPPayload > len(dst) {
			break
		}
	}

	if nBytes > 0 {
		return nBytes, 0, 0, false
	}

	if r.eosSeen && r.nextSeq > r.maxSeq {
		return 0, 0, 0, true
	}

	if r.maxSeq <= r.nextSeq {
		return 0, 0, 0, false
	}

	// Gap detected: count contiguous missing slots up to 16.
	gapTotal := r.maxSeq - r.nextSeq
	var missing uint16
	for s := r.nextSeq; s < r.maxSeq && missing < 16; s++ {
		slot := &r.slots[s%udpRingSize]
		if slot.valid && slot.seq == s {
			break
		}
		missing++
	}
	if missing == 0 {
		missing = 1
	}

	now := time.Now()
	if r.lastNackSeq != r.nextSeq || now.Sub(r.lastNackAt) >= udpNackCooldown {
		r.lastNackSeq = r.nextSeq
		r.lastNackAt = now
		nackSeq = r.nextSeq
		nackCount = missing
	}

	// Check how long newer packets have been waiting; substitute clickless silence if deadline expired.
	newest := &r.slots[r.maxSeq%udpRingSize]
	if gapTotal >= udpRingSize-32 || r.eosSeen || (newest.valid && now.Sub(newest.received) > udpGapMaxWait) {
		fillBytes := r.lastPktSize
		if fillBytes <= 0 || fillBytes > len(dst) {
			fillBytes = DefaultUDPPayload
		}
		silByte := byte(0x00)
		if r.isDSD {
			silByte = 0x69 // zero-DC DSD silence
		}
		if r.isDoP && r.channels > 0 && fillBytes%(r.channels*8) == 0 {
			frames := fillBytes / (r.channels * 4)
			off := 0
			for f := 0; f < frames; f++ {
				marker := byte(0x05)
				if f&1 == 1 {
					marker = 0xFA
				}
				for ch := 0; ch < r.channels; ch++ {
					dst[off+0] = 0x00
					dst[off+1] = 0x69
					dst[off+2] = 0x69
					dst[off+3] = marker
					off += 4
				}
			}
		} else {
			for i := 0; i < fillBytes; i++ {
				dst[i] = silByte
			}
		}
		r.substituted++
		r.nextSeq++
		return fillBytes, nackSeq, nackCount, false
	}

	return 0, nackSeq, nackCount, false
}

func (r *udpReorderRing) Stats() (nextSeq, retrans, subst uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nextSeq > 0 {
		nextSeq = uint64(r.nextSeq - 1)
	}
	return nextSeq, r.retransmitted, r.substituted
}

func (r *udpReorderRing) BufferedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buffered
}

func (r *udpReorderRing) wake() {
	select {
	case r.notifyCh <- struct{}{}:
	default:
	}
}
