package sdmlink

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
	"github.com/sdm-ctl/sdm-ctl/internal/rt"
)

const (
	senderHistorySlots     = 256
	txTimeLeadNs           = 300_000 // 300 µs hardware ETF launch lead time ahead of CLOCK_TAI/MONOTONIC
	udpCircuitBreakerLimit = 3 * time.Second
)

type sentUDPSlot struct {
	seq     uint32
	len     int
	payload [MaxUDPPayload]byte
}

// SendOptions configures the built-in SDM-Link host sender (Isochronous UDP + SO_TXTIME + In-Band Reconfig).
type SendOptions struct {
	TargetAddr    string // e.g. "192.168.1.50:49153" or "auto" (SSDP auto-discovery)
	SourcePath    string // file path, comma-separated file paths ("a.dff,b.flac"), or "-" for raw stdin
	StreamName    string
	RawFormat     string // required when SourcePath == "-": "s32_le", "dsd_u32_be", etc.
	RawRate       int    // required when SourcePath == "-": ALSA frame rate (e.g. 705600 for DSD512)
	RawChannels   int    // default 2
	PeriodFrames  int    // pacing quantum for TCP mode (UDP uses MTU-locked OptimalUDPPayloadBytes)
	ClockHoldMs   uint16 // DAC clock-hold timeout in ms (default 5000 when EnableClockHold is true)
	EnableClockHold bool // set FlagClockHold (0x10) so endpoint holds DAC PLL with 0x69/0x00 between tracks
	EnableCRC32   bool
	UseUDPIso     bool // true (default): Isochronous MTU-locked UDP audio + 50ms SACK / NACK ARQ
	EnableTxTime  bool // Linux only: enable SO_TXTIME / SCM_TXTIME hardware NIC ETF launch-time scheduling
	PrecisionPace bool // sub-millisecond per-packet hybrid sleep+spin pacer (eliminates 6-pkt OS sleep bursts)
	DisablePace   bool // for unit tests / benchmarking
}

type preparedSource struct {
	hdr       SessionHeader
	alsaFmt   uint32
	frameSrc  player.FrameSource
	rawReader io.Reader
	closer    io.Closer
}

func prepareSingleSource(path string, opts SendOptions) (*preparedSource, error) {
	if opts.RawChannels <= 0 {
		opts.RawChannels = 2
	}
	holdMs := opts.ClockHoldMs
	if opts.EnableClockHold && holdMs == 0 {
		holdMs = DefaultClockHoldMs
	}

	if path == "-" || path == "" {
		if opts.RawFormat == "" || opts.RawRate <= 0 {
			return nil, errors.New("raw stdin mode requires --sdm-format (e.g. dsd_u32_be / s32_le) and --sdm-rate")
		}
		wireFmt, isDSD, err := ParseFormatName(opts.RawFormat)
		if err != nil {
			return nil, err
		}
		alsaFmt, _ := WireFormatToALSA(wireFmt)
		ch := opts.RawChannels
		frameBytes := player.BytesPerSample(alsaFmt) * ch
		period := pickPeriodFrames(opts.PeriodFrames, opts.RawRate)
		if opts.UseUDPIso && frameBytes > 0 {
			period = OptimalUDPPayloadBytes(frameBytes) / frameBytes
		}
		name := opts.StreamName
		if name == "" {
			name = "stdin"
		}
		return &preparedSource{
			hdr: SessionHeader{
				Version:      ProtoVersion,
				Flags:        buildFlags(isDSD, opts.EnableCRC32, opts.UseUDPIso, opts.EnableClockHold),
				Format:       wireFmt,
				Channels:     uint16(ch),
				SampleRate:   uint32(opts.RawRate),
				PeriodFrames: uint32(period),
				ClockHoldMs:  holdMs,
				StreamName:   name,
			},
			alsaFmt:   alsaFmt,
			rawReader: os.Stdin,
		}, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	st, _ := f.Stat()
	var size int64 = -1
	if st != nil {
		size = st.Size()
	}
	br := bufio.NewReaderSize(f, 128*1024)
	info, err := player.ProbeAndParseStream(br, "", size)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("probe %s: %w", path, err)
	}

	var (
		frameSrc player.FrameSource
		alsaFmt  uint32
		alsaRate int
		isDSD    bool
	)
	if info.IsDSD {
		isDSD = true
		alsaFmt = player.FmtDSDU32BE
		alsaRate = info.SampleRate / 32
		frameSrc = player.NewDSDFrameSource(br, info, alsaFmt, false)
	} else if info.IsDoPInput {
		isDSD = true
		alsaFmt = player.FmtDSDU32BE
		alsaRate = info.SampleRate / 2
		frameSrc = player.NewDoPToNativeFrameSource(br, info, alsaFmt)
	} else {
		alsaFmt = player.FmtS32LE
		alsaRate = info.SampleRate
		if info.Kind == player.KindFLAC {
			frameSrc, err = player.NewFLACFrameSource(info, alsaFmt)
		} else {
			frameSrc, err = player.NewPCMFrameSource(br, info, alsaFmt)
		}
		if err != nil {
			_ = f.Close()
			return nil, err
		}
	}

	wireFmt, err := ALSAFormatToWire(alsaFmt)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	frameBytes := player.BytesPerSample(alsaFmt) * info.Channels
	period := pickPeriodFrames(opts.PeriodFrames, alsaRate)
	if opts.UseUDPIso && frameBytes > 0 {
		period = OptimalUDPPayloadBytes(frameBytes) / frameBytes
	}
	name := opts.StreamName
	if name == "" {
		name = filepath.Base(path)
	}

	return &preparedSource{
		hdr: SessionHeader{
			Version:      ProtoVersion,
			Flags:        buildFlags(isDSD, opts.EnableCRC32, opts.UseUDPIso, opts.EnableClockHold),
			Format:       wireFmt,
			Channels:     uint16(info.Channels),
			SampleRate:   uint32(alsaRate),
			PeriodFrames: uint32(period),
			ClockHoldMs:  holdMs,
			StreamName:   name,
		},
		alsaFmt:  alsaFmt,
		frameSrc: frameSrc,
		closer:   f,
	}, nil
}

// SendFileOrStdin streams one or more comma-separated audio files (using In-Band "SDMR" gapless/multi-rate switching
// over a single persistent session!) or raw PCM/DSD stdin over SDM-Link.
func SendFileOrStdin(ctx context.Context, opts SendOptions) error {
	if opts.TargetAddr == "" {
		return errors.New("SDM-Link target address is required")
	}
	if strings.EqualFold(opts.TargetAddr, "auto") {
		eps, err := DiscoverSSDP(ctx, 1200*time.Millisecond)
		if err != nil {
			return fmt.Errorf("SSDP auto-discovery failed: %w", err)
		}
		if len(eps) == 0 {
			return errors.New("no SDM-Link endpoints discovered via UPnP SSDP")
		}
		opts.TargetAddr = eps[0].Addr()
	}

	var paths []string
	if opts.SourcePath == "-" || opts.SourcePath == "" {
		paths = []string{"-"}
	} else {
		for _, p := range strings.Split(opts.SourcePath, ",") {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				paths = append(paths, trimmed)
			}
		}
	}
	if len(paths) == 0 {
		return errors.New("no SDM-Link input source provided")
	}

	dialer := &net.Dialer{Timeout: 8 * time.Second}
	ctrlConn, err := dialer.DialContext(ctx, "tcp", opts.TargetAddr)
	if err != nil {
		return fmt.Errorf("dial SDM-Link %s: %w", opts.TargetAddr, err)
	}
	defer ctrlConn.Close()
	if tc, ok := ctrlConn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	rt.ApplyAudioSocketQoS(ctrlConn)

	var lastSeq uint32
	for idx, path := range paths {
		src, prepErr := prepareSingleSource(path, opts)
		if prepErr != nil {
			return prepErr
		}
		isLast := idx == len(paths)-1
		if idx > 0 {
			// Seamless In-Band Reconfigure ("SDMR") on existing persistent TCP control socket!
			if err := WriteControlPacket(ctrlConn, lastSeq+1, CtrlMagicReconfig); err != nil {
				if src.closer != nil {
					_ = src.closer.Close()
				}
				return fmt.Errorf("send SDMR reconfig: %w", err)
			}
		}

		seqEnd, segErr := sendSegmentOnConn(ctx, ctrlConn, opts, src.hdr, src.alsaFmt, src.frameSrc, src.rawReader, isLast)
		if src.closer != nil {
			_ = src.closer.Close()
		}
		if segErr != nil {
			return segErr
		}
		lastSeq = seqEnd
	}
	return nil
}

// SendFrames connects to TargetAddr and streams a single segment over SDM-Link (UDP-ISO or TCP).
func SendFrames(
	ctx context.Context,
	opts SendOptions,
	hdr SessionHeader,
	alsaFmt uint32,
	frameSrc player.FrameSource,
	rawReader io.Reader,
) error {
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", opts.TargetAddr)
	if err != nil {
		return fmt.Errorf("dial SDM-Link %s: %w", opts.TargetAddr, err)
	}
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	rt.ApplyAudioSocketQoS(conn)
	_, err = sendSegmentOnConn(ctx, conn, opts, hdr, alsaFmt, frameSrc, rawReader, true)
	return err
}

func sendSegmentOnConn(
	ctx context.Context,
	ctrlConn net.Conn,
	opts SendOptions,
	hdr SessionHeader,
	alsaFmt uint32,
	frameSrc player.FrameSource,
	rawReader io.Reader,
	sendFinalEOS bool,
) (uint32, error) {
	if err := WriteSessionHeader(ctrlConn, hdr); err != nil {
		return 0, fmt.Errorf("write session header: %w", err)
	}

	ack, err := ReadAck(ctrlConn)
	if err != nil {
		return 0, fmt.Errorf("read handshake ACK: %w", err)
	}
	if ack.StatusFlags&AckRejected != 0 {
		return 0, errors.New("SDM-Link session rejected by endpoint (check Input Mode or DAC)")
	}
	verifyE2E := (hdr.Flags&FlagStreamCRC) != 0 && (ack.StatusFlags&AckStreamCRC) != 0

	if (hdr.Flags&FlagUDPIso) != 0 && (ack.StatusFlags&AckUDPIso) != 0 {
		sessID, udpPort := DecodeHandshakeUDP(ack.AckSeq)
		if sessID != 0 && udpPort != 0 {
			return sendSegmentUDPIso(ctx, ctrlConn, opts, hdr, alsaFmt, sessID, udpPort, verifyE2E, frameSrc, rawReader, sendFinalEOS)
		}
	}

	return sendSegmentTCP(ctx, ctrlConn, opts, hdr, alsaFmt, verifyE2E, frameSrc, rawReader, sendFinalEOS)
}

func sendSegmentUDPIso(
	ctx context.Context,
	ctrlConn net.Conn,
	opts SendOptions,
	hdr SessionHeader,
	alsaFmt uint32,
	sessID, udpPort uint16,
	verifyE2E bool,
	frameSrc player.FrameSource,
	rawReader io.Reader,
	sendFinalEOS bool,
) (uint32, error) {
	host, _, err := net.SplitHostPort(opts.TargetAddr)
	if err != nil {
		return 0, err
	}
	raddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(int(udpPort))))
	if err != nil {
		return 0, err
	}
	udpConn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return 0, fmt.Errorf("dial SDM-Link UDP %s: %w", raddr.String(), err)
	}
	defer udpConn.Close()
	_ = udpConn.SetWriteBuffer(1024 * 1024)
	rt.ApplyAudioSocketQoS(udpConn)

	txSock := newTxTimeSocket(udpConn, opts.EnableTxTime && !opts.DisablePace)

	withCRC := (hdr.Flags & FlagCRC32) != 0
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	pktPayloadBytes := OptimalUDPPayloadBytes(frameBytes)
	pktFrames := pktPayloadBytes / frameBytes
	if pktFrames <= 0 {
		pktFrames = 1
		pktPayloadBytes = frameBytes
	}

	var (
		histMu           sync.Mutex
		history          [senderHistorySlots]sentUDPSlot
		pacerMu          sync.Mutex
		pacer            = newPIPacer()
		lastCtrlBeaconNs atomic.Int64
		ctrlBroken       atomic.Bool
		stopCtrl         atomic.Bool
	)
	lastCtrlBeaconNs.Store(time.Now().UnixNano())

	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		var retransPkt [MaxUDPDatagram]byte
		var copyBuf [MaxUDPPayload]byte
		for !stopCtrl.Load() {
			_ = ctrlConn.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
			ack, readErr := ReadAck(ctrlConn)
			if readErr != nil {
				var ne net.Error
				if errors.As(readErr, &ne) && ne.Timeout() {
					continue
				}
				if !stopCtrl.Load() {
					ctrlBroken.Store(true)
				}
				return
			}
			lastCtrlBeaconNs.Store(time.Now().UnixNano())
			if ack.StatusFlags&AckNACK != 0 {
				startSeq := ack.AckSeq
				count := uint32(ack.BufferFillPermille)
				if count == 0 || count > 32 {
					count = 1
				}
				for s := startSeq; s < startSeq+count; s++ {
					histMu.Lock()
					slot := &history[s%senderHistorySlots]
					found := slot.seq == s && slot.len > 0
					var n int
					if found {
						n = slot.len
						copy(copyBuf[:n], slot.payload[:n])
					}
					histMu.Unlock()
					if found {
						wire := EncodeUDPPacket(retransPkt[:], UDPPacketHeader{
							SessionID: sessID,
							Seq:       s,
							Flags:     UDPFlagRetransmit,
						}, copyBuf[:n], withCRC)
						_, _ = udpConn.Write(wire)
					}
				}
				continue
			}
			nowBeacon := time.Now()
			pacerMu.Lock()
			pacer.ObserveBeacon(ack.BufferFillPermille, (ack.StatusFlags&AckXRUN) != 0, nowBeacon)
			pacerMu.Unlock()
		}
	}()

	stopCtrlReader := func() {
		stopCtrl.Store(true)
		<-ctrlDone
		_ = ctrlConn.SetReadDeadline(time.Time{})
	}

	buf := make([]byte, pktPayloadBytes)
	var wirePkt [MaxUDPDatagram]byte

	nsPerPacket := float64(pktFrames) * 1e9 / float64(hdr.SampleRate)
	nextSend := time.Now()
	nextTxClockNs := txSock.NowNs() + txTimeLeadNs
	var (
		seq       uint32
		streamCRC uint32
	)

	for {
		if ctx.Err() != nil {
			stopCtrlReader()
			eosSeq := seq + 1
			_, _ = udpConn.Write(EncodeUDPPacket(wirePkt[:], UDPPacketHeader{
				SessionID: sessID,
				Seq:       eosSeq,
				Flags:     UDPFlagEOS,
			}, nil, false))
			_ = WriteControlPacket(ctrlConn, eosSeq, CtrlMagicEOS)
			return seq, ctx.Err()
		}

		var (
			nBytes  int
			readErr error
		)
		if frameSrc != nil {
			var frames int
			frames, readErr = frameSrc.ReadFrames(buf, pktFrames)
			nBytes = frames * frameBytes
		} else {
			nBytes, readErr = io.ReadFull(rawReader, buf)
			nBytes -= nBytes % frameBytes
		}

		if nBytes > 0 {
			// RFC 8085 Section 3.1.10 UDP Circuit Breaker: abort immediately if TCP control died
			// or SACK beacons ceased arriving for > 3 seconds.
			if ctrlBroken.Load() || (!opts.DisablePace && time.Since(time.Unix(0, lastCtrlBeaconNs.Load())) > udpCircuitBreakerLimit) {
				stopCtrlReader()
				return seq, errors.New("SDM-Link UDP circuit breaker tripped: control channel or SACK beacon lost (RFC 8085)")
			}

			seq++
			if verifyE2E {
				streamCRC = crc32.Update(streamCRC, crc32.IEEETable, buf[:nBytes])
			}
			histMu.Lock()
			slot := &history[seq%senderHistorySlots]
			slot.seq = seq
			slot.len = nBytes
			copy(slot.payload[:nBytes], buf[:nBytes])
			histMu.Unlock()

			wire := EncodeUDPPacket(wirePkt[:], UDPPacketHeader{
				SessionID: sessID,
				Seq:       seq,
			}, buf[:nBytes], withCRC)

			var launchNs int64
			if !opts.DisablePace && seq > 10 && txSock.Enabled() {
				launchNs = nextTxClockNs
			}
			if _, err := txSock.WriteAt(wire, launchNs); err != nil {
				stopCtrlReader()
				return seq, fmt.Errorf("write UDP packet %d: %w", seq, err)
			}

			if !opts.DisablePace && seq > 10 {
				pacerMu.Lock()
				stepNs := pacer.NextStepNs(nsPerPacket)
				pacerMu.Unlock()

				nextSend = nextSend.Add(time.Duration(stepNs))
				nextTxClockNs += stepNs
				if nowClk := txSock.NowNs(); nextTxClockNs < nowClk {
					nextTxClockNs = nowClk + txTimeLeadNs
				}

				paceUntil(ctx, nextSend, opts.PrecisionPace && !txSock.Enabled())
				if time.Since(nextSend) > 40*time.Millisecond {
					nextSend = time.Now()
				}
			}
		}

		if readErr != nil {
			stopCtrlReader()
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				if verifyE2E && seq > 0 {
					if err := verifyStreamOnCtrl(ctrlConn, seq+1, streamCRC); err != nil {
						return seq, err
					}
				}
				if sendFinalEOS {
					eosSeq := seq + 1
					_, _ = udpConn.Write(EncodeUDPPacket(wirePkt[:], UDPPacketHeader{
						SessionID: sessID,
						Seq:       eosSeq,
						Flags:     UDPFlagEOS,
					}, nil, false))
					_ = WriteControlPacket(ctrlConn, eosSeq, CtrlMagicEOS)
					_ = ctrlConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
					var tmp [16]byte
					for {
						if _, err := ctrlConn.Read(tmp[:]); err != nil {
							break
						}
					}
				}
				return seq, nil
			}
			return seq, readErr
		}
	}
}

// paceUntil spaces individual MTU packets smoothly. When precision==true, sleeps coarsely until 350 µs
// before target and micro-yields the remaining sub-millisecond tail (~10 µs accuracy even at DSD512 238 µs/pkt).
func paceUntil(ctx context.Context, target time.Time, precision bool) {
	wait := time.Until(target)
	if wait <= 0 {
		return
	}
	if !precision {
		if wait >= 1500*time.Microsecond {
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		return
	}

	const spinMargin = 350 * time.Microsecond
	if wait > spinMargin+150*time.Microsecond {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait - spinMargin):
		}
	}
	for time.Now().Before(target) {
		if ctx.Err() != nil {
			return
		}
		runtime.Gosched()
	}
}

func sendSegmentTCP(
	ctx context.Context,
	conn net.Conn,
	opts SendOptions,
	hdr SessionHeader,
	alsaFmt uint32,
	verifyE2E bool,
	frameSrc player.FrameSource,
	rawReader io.Reader,
	sendFinalEOS bool,
) (uint32, error) {
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	periodFrames := int(hdr.PeriodFrames)
	if periodFrames <= 0 {
		periodFrames = pickPeriodFrames(0, int(hdr.SampleRate))
	}
	buf := make([]byte, periodFrames*frameBytes)
	withCRC := (hdr.Flags & FlagCRC32) != 0

	nominalNs := float64(periodFrames) * 1e9 / float64(hdr.SampleRate)
	if nominalNs < 1e6 {
		nominalNs = 1e6
	}
	nominalInterval := time.Duration(nominalNs)
	pacer := newPIPacer()

	var (
		seq       uint32
		streamCRC uint32
	)
	nextTick := time.Now()

	for {
		if ctx.Err() != nil {
			_ = WriteControlPacket(conn, seq+1, CtrlMagicEOS)
			return seq, ctx.Err()
		}

		var (
			nBytes  int
			readErr error
		)
		if frameSrc != nil {
			var frames int
			frames, readErr = frameSrc.ReadFrames(buf, periodFrames)
			nBytes = frames * frameBytes
		} else {
			nBytes, readErr = io.ReadFull(rawReader, buf)
			nBytes -= nBytes % frameBytes
		}

		if nBytes > 0 {
			seq++
			if verifyE2E {
				streamCRC = crc32.Update(streamCRC, crc32.IEEETable, buf[:nBytes])
			}
			if err := WritePacket(conn, seq, buf[:nBytes], withCRC); err != nil {
				return seq, fmt.Errorf("write packet %d: %w", seq, err)
			}

			ack, err := ReadAck(conn)
			if err != nil {
				return seq, fmt.Errorf("read ACK %d: %w", seq, err)
			}

			if !opts.DisablePace && seq > 4 {
				pacer.ObserveBeacon(ack.BufferFillPermille, (ack.StatusFlags&AckXRUN) != 0, time.Now())
				pace := time.Duration(pacer.NextStepNs(nominalNs))
				nextTick = nextTick.Add(pace)
				if wait := time.Until(nextTick); wait > 0 {
					select {
					case <-ctx.Done():
						return seq, ctx.Err()
					case <-time.After(wait):
					}
				} else if -wait > 5*nominalInterval {
					nextTick = time.Now()
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				if verifyE2E && seq > 0 {
					if err := verifyStreamOnCtrl(conn, seq+1, streamCRC); err != nil {
						return seq, err
					}
				}
				if sendFinalEOS {
					_ = WriteControlPacket(conn, seq+1, CtrlMagicEOS)
				}
				return seq, nil
			}
			return seq, readErr
		}
	}
}

func verifyStreamOnCtrl(ctrlConn net.Conn, nextSeq uint32, streamCRC uint32) error {
	if err := WriteVerifyPacket(ctrlConn, nextSeq, streamCRC); err != nil {
		return fmt.Errorf("write SDMV verify: %w", err)
	}
	_ = ctrlConn.SetReadDeadline(time.Now().Add(350 * time.Millisecond))
	defer func() { _ = ctrlConn.SetReadDeadline(time.Time{}) }()

	for i := 0; i < 12; i++ {
		ack, err := ReadAck(ctrlConn)
		if err != nil {
			return fmt.Errorf("read SDMV verify ACK: %w", err)
		}
		if (ack.StatusFlags & AckVerified) != 0 {
			if ack.BufferFillPermille != 1 {
				return fmt.Errorf("end-to-end Bit-Perfect CRC32 mismatch: sender=0x%08X endpoint=0x%08X", streamCRC, ack.AckSeq)
			}
			return nil
		}
	}
	return nil
}

func buildFlags(isDSD, crc, udpIso, clockHold bool) uint8 {
	var f uint8
	if isDSD {
		f |= FlagDSD
	}
	if crc {
		f |= FlagCRC32 | FlagStreamCRC
	}
	if udpIso {
		f |= FlagUDPIso
	}
	if clockHold {
		f |= FlagClockHold
	}
	return f
}

func pickPeriodFrames(requested, sampleRate int) int {
	if requested > 0 {
		return requested
	}
	p := sampleRate / 100
	if p < 256 {
		p = 256
	}
	if p > 8192 {
		p = 8192
	}
	return p
}
