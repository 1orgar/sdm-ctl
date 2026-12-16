package player

import (
	"fmt"
	"hash/crc32"
	"sync"
	"time"
)

// BitProofStatus exposes mathematical end-to-end bit-perfect verification results (H16).
type BitProofStatus struct {
	State          string `json:"state"`                   // "idle", "tracking", "verified", "mismatch"
	Method         string `json:"method,omitempty"`        // "SDM-LINK E2E CRC32", "FLAC MD5 + DMA CRC32", "DECODER→DMA CRC32"
	DMACRC32       string `json:"dma_crc32,omitempty"`     // CRC32-IEEE of exact audio frames written into ALSA DMA
	ExpectedHash   string `json:"expected_hash,omitempty"` // Sender pre-network CRC32 or FLAC STREAMINFO MD5
	VerifiedFrames uint64 `json:"verified_frames"`
	VerifiedTracks uint64 `json:"verified_tracks"`
}

type bitProofTracker struct {
	mu             sync.Mutex
	state          string
	method         string
	curCRC         uint32
	curBytes       uint64
	curFrames      uint64
	seekTainted    bool
	lastDMACRC     string
	lastExpected   string
	verifiedFrames uint64
	verifiedTracks uint64

	// Monotonic DMA frame throughput estimator (H13 fallback when UAC2 Momentary freq is absent).
	rateStartAt    time.Time
	rateStartFrame uint64
	nominalRate    int
	measuredHz     float64
}

func (b *bitProofTracker) beginTrack(method string, nominalRate int, seekOffset float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = "tracking"
	b.method = method
	b.curCRC = 0
	b.curBytes = 0
	b.curFrames = 0
	b.seekTainted = seekOffset > 0
	b.lastDMACRC = ""
	b.lastExpected = ""
	b.nominalRate = nominalRate
	b.rateStartAt = time.Time{}
	b.rateStartFrame = 0
	b.measuredHz = 0
}

func (b *bitProofTracker) markSeeked() {
	b.mu.Lock()
	b.seekTainted = true
	b.rateStartAt = time.Time{}
	b.mu.Unlock()
}

func (b *bitProofTracker) recordDMAWrite(dmaSlice []byte, frames int) {
	if len(dmaSlice) == 0 || frames <= 0 {
		return
	}
	crcChunk := crc32.ChecksumIEEE(dmaSlice)
	now := time.Now()

	b.mu.Lock()
	if b.curBytes == 0 {
		b.curCRC = crcChunk
	} else {
		b.curCRC = crc32.Update(b.curCRC, crc32.IEEETable, dmaSlice)
	}
	b.curBytes += uint64(len(dmaSlice))
	b.curFrames += uint64(frames)

	if b.rateStartAt.IsZero() {
		b.rateStartAt = now
		b.rateStartFrame = b.curFrames
	} else if dt := now.Sub(b.rateStartAt).Seconds(); dt >= 1.2 && b.curFrames > b.rateStartFrame {
		instHz := float64(b.curFrames-b.rateStartFrame) / dt
		if b.measuredHz == 0 {
			b.measuredHz = instHz
		} else {
			b.measuredHz = 0.3*instHz + 0.7*b.measuredHz
		}
	}
	b.mu.Unlock()
}

func (b *bitProofTracker) finalizeDecoderTrack(
	method string,
	hasFLACMD5 bool,
	flacMD5Match bool,
	flacExpectedHex string,
	expectedTotalFrames int64,
	ingressCRC uint32,
) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.curFrames == 0 || b.seekTainted {
		if b.verifiedTracks == 0 {
			b.state = "idle"
		}
		return
	}
	dmaHex := fmt.Sprintf("0x%08X", b.curCRC)
	b.lastDMACRC = dmaHex

	if hasFLACMD5 {
		b.method = "FLAC MD5 + DMA CRC32"
		b.lastExpected = flacExpectedHex
		if flacMD5Match {
			b.state = "verified"
			b.verifiedFrames = b.curFrames
			b.verifiedTracks++
		} else {
			b.state = "mismatch"
		}
		return
	}

	b.method = method
	inHex := fmt.Sprintf("0x%08X", ingressCRC)
	b.lastExpected = inHex
	framesOK := expectedTotalFrames <= 0 || int64(b.curFrames) == expectedTotalFrames
	if b.curCRC == ingressCRC && framesOK {
		b.state = "verified"
		b.verifiedFrames = b.curFrames
		b.verifiedTracks++
	} else {
		b.state = "mismatch"
	}
}

// verifyExternalCRC waits briefly (up to maxWait) for ALSA DMA to consume expectedBytes on an active pipe
// and verifies the exact end-to-end CRC32 from a remote SDM-Link sender against the local ALSA DMA CRC32.
func (b *bitProofTracker) verifyExternalCRC(expectedCRC uint32, expectedBytes uint64, substituted uint64, maxWait time.Duration) (dmaCRC uint32, matched bool) {
	if expectedBytes > 0 && maxWait > 0 {
		deadline := time.Now().Add(maxWait)
		for time.Now().Before(deadline) {
			b.mu.Lock()
			got := b.curBytes
			b.mu.Unlock()
			if got >= expectedBytes {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	dmaCRC = b.curCRC
	b.method = "SDM-LINK E2E CRC32"
	b.lastDMACRC = fmt.Sprintf("0x%08X", dmaCRC)
	b.lastExpected = fmt.Sprintf("0x%08X", expectedCRC)
	matched = (dmaCRC == expectedCRC) && (substituted == 0) && (expectedBytes == 0 || b.curBytes == expectedBytes)
	if matched {
		b.state = "verified"
		b.verifiedFrames = b.curFrames
		b.verifiedTracks++
	} else {
		b.state = "mismatch"
	}
	// Reset running accumulators cleanly in case an In-Band SDMR segment immediately follows on the same pipe!
	b.curCRC = 0
	b.curBytes = 0
	b.curFrames = 0
	return dmaCRC, matched
}

func (b *bitProofTracker) snapshot() (BitProofStatus, float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.state
	if st == "" {
		st = "idle"
	}
	dmaHex := b.lastDMACRC
	frames := b.verifiedFrames
	if st == "tracking" && b.curFrames > 0 {
		dmaHex = fmt.Sprintf("0x%08X", b.curCRC)
		frames = b.curFrames
	}
	return BitProofStatus{
		State:          st,
		Method:         b.method,
		DMACRC32:       dmaHex,
		ExpectedHash:   b.lastExpected,
		VerifiedFrames: frames,
		VerifiedTracks: b.verifiedTracks,
	}, b.measuredHz
}
