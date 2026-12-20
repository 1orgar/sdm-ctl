package airplay

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/airplay/alac"
	"github.com/sdm-ctl/sdm-ctl/internal/rt"
)

const (
	raopFramesPerPacket = 352
	raopRingSize        = 256
	raopPrebufferPkts   = 10 // ~80 ms initial jitter buffer before feeding ALSA
)

type rtpSlot struct {
	seq      uint16
	valid    bool
	payload  []byte
	received time.Time
}

// rtpReceiver manages the 3 RAOP UDP sockets (audio, control, timing),
// reorders packets, requests retransmits, decrypts + decodes ALAC/L16,
// and streams S16_LE 44.1 kHz stereo PCM into pipeW.
type rtpReceiver struct {
	logger *slog.Logger

	audioConn   *net.UDPConn
	controlConn *net.UDPConn
	timingConn  *net.UDPConn

	clientIP          net.IP
	clientControlPort int
	clientTimingPort  int

	codec  string // "alac" or "pcm"
	aesKey []byte
	aesIV  []byte
	alac   *alac.Alac

	mu        sync.Mutex
	slots     [raopRingSize]rtpSlot
	hasInit   bool
	started   bool
	nextSeq   uint16
	maxSeq    uint16
	buffered  int
	retransAt map[uint16]time.Time
	notifyCh  chan struct{}

	pipeR *io.PipeReader
	pipeW *io.PipeWriter

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newRTPReceiver(
	logger *slog.Logger,
	clientIP net.IP,
	clientControlPort, clientTimingPort int,
	codec string,
	aesKey, aesIV []byte,
) (*rtpReceiver, error) {
	audioConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, fmt.Errorf("listen audio udp: %w", err)
	}
	controlConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		_ = audioConn.Close()
		return nil, fmt.Errorf("listen control udp: %w", err)
	}
	timingConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		_ = audioConn.Close()
		_ = controlConn.Close()
		return nil, fmt.Errorf("listen timing udp: %w", err)
	}

	_ = audioConn.SetReadBuffer(262144)
	_ = controlConn.SetReadBuffer(65536)
	rt.ApplyAudioSocketQoS(audioConn)
	rt.ApplyAudioSocketQoS(controlConn)
	rt.ApplyAudioSocketQoS(timingConn)

	var alacDec *alac.Alac
	if codec == "alac" {
		alacDec, err = alac.New()
		if err != nil {
			_ = audioConn.Close()
			_ = controlConn.Close()
			_ = timingConn.Close()
			return nil, fmt.Errorf("init ALAC decoder: %w", err)
		}
	}

	pr, pw := io.Pipe()

	return &rtpReceiver{
		logger:            logger,
		audioConn:         audioConn,
		controlConn:       controlConn,
		timingConn:        timingConn,
		clientIP:          clientIP,
		clientControlPort: clientControlPort,
		clientTimingPort:  clientTimingPort,
		codec:             codec,
		aesKey:            aesKey,
		aesIV:             aesIV,
		alac:              alacDec,
		retransAt:         make(map[uint16]time.Time),
		notifyCh:          make(chan struct{}, 1),
		pipeR:             pr,
		pipeW:             pw,
	}, nil
}

func (r *rtpReceiver) ServerPort() int  { return r.audioConn.LocalAddr().(*net.UDPAddr).Port }
func (r *rtpReceiver) ControlPort() int { return r.controlConn.LocalAddr().(*net.UDPAddr).Port }
func (r *rtpReceiver) TimingPort() int  { return r.timingConn.LocalAddr().(*net.UDPAddr).Port }
func (r *rtpReceiver) PCMReader() io.Reader {
	return r.pipeR
}

func (r *rtpReceiver) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	r.cancel = cancel

	r.wg.Add(4)
	go r.readAudioLoop(ctx)
	go r.readControlLoop(ctx)
	go r.readTimingLoop(ctx)
	go r.drainLoop(ctx)
}

func (r *rtpReceiver) Flush(flushSeq uint16, hasSeq bool) {
	r.mu.Lock()
	for i := range r.slots {
		r.slots[i].valid = false
		r.slots[i].payload = nil
	}
	r.buffered = 0
	r.started = false
	if hasSeq {
		r.hasInit = true
		r.nextSeq = flushSeq
		r.maxSeq = flushSeq - 1
	} else {
		r.hasInit = false
	}
	clear(r.retransAt)
	r.mu.Unlock()
}

func (r *rtpReceiver) Close() {
	if r.cancel != nil {
		r.cancel()
	}
	_ = r.pipeW.Close()
	_ = r.pipeR.Close()
	_ = r.audioConn.Close()
	_ = r.controlConn.Close()
	_ = r.timingConn.Close()
	r.wg.Wait()
}

func (r *rtpReceiver) readAudioLoop(ctx context.Context) {
	defer r.wg.Done()
	buf := make([]byte, 4096)
	for {
		_ = r.audioConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := r.audioConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n <= 12 {
			continue
		}
		pt := buf[1] & 0x7F
		if pt != 0x60 {
			continue
		}
		seq := binary.BigEndian.Uint16(buf[2:4])
		payload := append([]byte(nil), buf[12:n]...)
		r.enqueuePacket(seq, payload)
	}
}

func (r *rtpReceiver) readControlLoop(ctx context.Context) {
	defer r.wg.Done()
	buf := make([]byte, 4096)
	for {
		_ = r.controlConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := r.controlConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 8 {
			continue
		}
		pt := buf[1] & 0x7F
		switch pt {
		case 0x56:
			// Retransmitted audio packet: 4-byte wrapper + 12-byte RTP header + payload.
			if n <= 16 {
				continue
			}
			seq := binary.BigEndian.Uint16(buf[6:8])
			payload := append([]byte(nil), buf[16:n]...)
			r.enqueuePacket(seq, payload)
		case 0x54:
			// Sync packet (nothing required for simple un-clocked ALSA sink).
		}
	}
}

func (r *rtpReceiver) readTimingLoop(ctx context.Context) {
	defer r.wg.Done()
	buf := make([]byte, 128)
	for {
		_ = r.timingConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, src, err := r.timingConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 32 {
			continue
		}
		pt := buf[1] & 0x7F
		if pt != 0x52 {
			continue
		}
		rxNTP := nowNTP()
		var resp [32]byte
		resp[0] = 0x80
		resp[1] = 0xD3 // PT 0x53 | marker bit
		resp[2] = 0x00
		resp[3] = 0x07
		copy(resp[8:16], buf[24:32]) // reference timestamp = client's send timestamp
		binary.BigEndian.PutUint64(resp[16:24], rxNTP)
		binary.BigEndian.PutUint64(resp[24:32], nowNTP())
		_, _ = r.timingConn.WriteToUDP(resp[:], src)
	}
}

func (r *rtpReceiver) enqueuePacket(seq uint16, payload []byte) {
	now := time.Now()
	r.mu.Lock()
	if !r.hasInit {
		r.hasInit = true
		r.nextSeq = seq
		r.maxSeq = seq
	} else {
		diff := seqDiff(seq, r.nextSeq)
		if diff < 0 {
			// Stale packet already played or flushed -> drop cleanly.
			r.mu.Unlock()
			return
		}
		if diff >= raopRingSize {
			// Big forward discontinuity -> resync ring cleanly.
			r.nextSeq = seq
			r.maxSeq = seq
			r.buffered = 0
			for i := range r.slots {
				r.slots[i].valid = false
				r.slots[i].payload = nil
			}
		}
		if seqDiff(seq, r.maxSeq) > 0 {
			r.maxSeq = seq
		}
	}

	idx := seq % raopRingSize
	if !r.slots[idx].valid || r.slots[idx].seq != seq {
		r.slots[idx] = rtpSlot{
			seq:      seq,
			valid:    true,
			payload:  payload,
			received: now,
		}
		r.buffered++
	}
	if !r.started && r.buffered >= raopPrebufferPkts {
		r.started = true
	}
	r.mu.Unlock()

	select {
	case r.notifyCh <- struct{}{}:
	default:
	}
}

func (r *rtpReceiver) drainLoop(ctx context.Context) {
	defer r.wg.Done()
	defer r.pipeW.Close()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	silence := make([]byte, raopFramesPerPacket*4)

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.notifyCh:
		case <-ticker.C:
		}

		for {
			if ctx.Err() != nil {
				return
			}
			payload, emitSilence, ok := r.popNextPacket()
			if !ok {
				break
			}
			var pcm []byte
			if emitSilence {
				pcm = silence
			} else {
				decoded, err := r.decodePacket(payload)
				if err != nil || len(decoded) == 0 {
					continue
				}
				pcm = decoded
			}
			if _, err := r.pipeW.Write(pcm); err != nil {
				return
			}
		}
	}
}

func (r *rtpReceiver) popNextPacket() (payload []byte, emitSilence bool, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.hasInit || !r.started {
		return nil, false, false
	}

	idx := r.nextSeq % raopRingSize
	if r.slots[idx].valid && r.slots[idx].seq == r.nextSeq {
		p := r.slots[idx].payload
		r.slots[idx].valid = false
		r.slots[idx].payload = nil
		if r.buffered > 0 {
			r.buffered--
		}
		delete(r.retransAt, r.nextSeq)
		r.nextSeq++
		return p, false, true
	}

	// Next expected packet is missing; check if newer packets are waiting behind it.
	gap := seqDiff(r.maxSeq, r.nextSeq)
	if gap <= 0 {
		return nil, false, false
	}

	// Request retransmit once every 15 ms if clientControlPort is known.
	now := time.Now()
	lastReq, requested := r.retransAt[r.nextSeq]
	if !requested || now.Sub(lastReq) > 15*time.Millisecond {
		r.retransAt[r.nextSeq] = now
		missedSeq := r.nextSeq
		go r.requestRetransmit(missedSeq, 1)
	}

	// If gap grows beyond ~15 packets (~120ms) or oldest waiting packet waited >60ms, skip missing packet cleanly.
	maxSlot := r.slots[r.maxSeq%raopRingSize]
	if gap >= 15 || (maxSlot.valid && now.Sub(maxSlot.received) > 60*time.Millisecond) {
		delete(r.retransAt, r.nextSeq)
		r.nextSeq++
		return nil, true, true
	}

	return nil, false, false
}

func (r *rtpReceiver) requestRetransmit(seq, count uint16) {
	if r.clientIP == nil || r.clientControlPort <= 0 {
		return
	}
	var req [8]byte
	req[0] = 0x80
	req[1] = 0xD5 // PT 0x55 | marker
	req[2] = 0x00
	req[3] = 0x01
	binary.BigEndian.PutUint16(req[4:6], seq)
	binary.BigEndian.PutUint16(req[6:8], count)
	_, _ = r.controlConn.WriteToUDP(req[:], &net.UDPAddr{IP: r.clientIP, Port: r.clientControlPort})
}

func (r *rtpReceiver) decodePacket(payload []byte) ([]byte, error) {
	if err := DecryptAudioPayload(payload, r.aesKey, r.aesIV); err != nil {
		return nil, err
	}
	if r.codec == "pcm" {
		// RAOP L16 is big-endian 16-bit PCM -> swap to S16_LE.
		n := len(payload) &^ 1
		out := make([]byte, n)
		for i := 0; i < n; i += 2 {
			out[i] = payload[i+1]
			out[i+1] = payload[i]
		}
		return out, nil
	}
	if r.alac == nil {
		return nil, nil
	}
	return r.alac.Decode(payload), nil
}

// seqDiff computes signed 16-bit wrap-aware difference (a - b).
func seqDiff(a, b uint16) int {
	return int(int16(a - b))
}

func nowNTP() uint64 {
	const ntpEpochOffset = 2208988800 // seconds between 1900-01-01 and 1970-01-01
	t := time.Now()
	secs := uint64(t.Unix() + ntpEpochOffset)
	frac := (uint64(t.Nanosecond()) << 32) / 1_000_000_000
	return (secs << 32) | (frac & 0xFFFFFFFF)
}

// ParseDMAPMetadata extracts track title ("minm"), artist ("asar"), and album ("asal")
// from an AirPlay `application/x-dmap-tagged` SET_PARAMETER body.
func ParseDMAPMetadata(data []byte) (title, artist, album string) {
	var walk func(b []byte)
	walk = func(b []byte) {
		for len(b) >= 8 {
			tag := string(b[0:4])
			size := int(binary.BigEndian.Uint32(b[4:8]))
			b = b[8:]
			if size < 0 || size > len(b) {
				return
			}
			val := b[:size]
			b = b[size:]
			switch tag {
			case "mlit", "mdcl", "mlcl", "adbs":
				walk(val)
			case "minm":
				title = string(val)
			case "asar":
				artist = string(val)
			case "asal":
				album = string(val)
			}
		}
	}
	walk(data)
	return title, artist, album
}
