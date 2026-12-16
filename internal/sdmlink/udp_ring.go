package sdmlink

import (
	"sync"
	"time"
)

const (
	udpRingSize      = 64
	udpPrebufferPkts = 8 // prebuffer 8 MTU datagrams before feeding ALSA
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

// udpReorderRing is a zero-allocation 64-slot O(1) sequence reorder & ARQ recovery buffer
// for Isochronous UDP audio datagrams.
type udpReorderRing struct {
	mu          sync.Mutex
	slots       [udpRingSize]udpSlot
	hasInit     bool
	started     bool
	eosSeen     bool
	eosSeq      uint32
	nextSeq     uint32
	maxSeq      uint32
	buffered    int
	lastPktSize int
	isDSD       bool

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

// Reset reinitializes the pre-allocated 64-slot reorder ring in-place with zero heap allocations (H6).
func (r *udpReorderRing) Reset(isDSD bool, defaultChunkBytes int) {
	if defaultChunkBytes <= 0 || defaultChunkBytes > MaxUDPPayload {
		defaultChunkBytes = DefaultUDPPayload
	}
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
	r.lastPktSize = defaultChunkBytes
	r.isDSD = isDSD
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
			// Large jump forward: resync ring to avoid deadlock.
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

	if !r.started && r.buffered >= udpPrebufferPkts {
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

// Pop copies the next contiguous audio chunk into dst (len >= MaxUDPPayload).
// If a sequence gap is detected, returns nackCount > 0 so the server immediately issues an AckNACK.
// If the gap exceeds udpGapMaxWait (45 ms), substitutes clickless silence (0x69 for DSD, 0x00 for PCM).
func (r *udpReorderRing) Pop(dst []byte) (nBytes int, nackSeq uint32, nackCount uint16, done bool) {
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

	idx := r.nextSeq % udpRingSize
	if r.slots[idx].valid && r.slots[idx].seq == r.nextSeq {
		n := r.slots[idx].len
		copy(dst[:n], r.slots[idx].data[:n])
		r.slots[idx].valid = false
		if r.buffered > 0 {
			r.buffered--
		}
		r.nextSeq++
		return n, 0, 0, false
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
	if gapTotal >= udpRingSize-8 || r.eosSeen || (newest.valid && now.Sub(newest.received) > udpGapMaxWait) {
		fillBytes := r.lastPktSize
		if fillBytes <= 0 || fillBytes > len(dst) {
			fillBytes = DefaultUDPPayload
		}
		silByte := byte(0x00)
		if r.isDSD {
			silByte = 0x69 // zero-DC DSD silence
		}
		for i := 0; i < fillBytes; i++ {
			dst[i] = silByte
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
