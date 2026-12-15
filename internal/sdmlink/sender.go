package sdmlink

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

const senderHistorySlots = 256

type sentUDPSlot struct {
	seq     uint32
	len     int
	payload [MaxUDPPayload]byte
}

// SendOptions configures the built-in SDM-Link host sender (Isochronous UDP + legacy TCP fallback).
type SendOptions struct {
	TargetAddr   string // e.g. "192.168.1.50:49153"
	SourcePath   string // file path or "-" for raw stdin
	StreamName   string
	RawFormat    string // required when SourcePath == "-": "s32_le", "dsd_u32_be", etc.
	RawRate      int    // required when SourcePath == "-": ALSA frame rate (e.g. 705600 for DSD512)
	RawChannels  int    // default 2
	PeriodFrames int    // pacing quantum for TCP mode (UDP uses MTU-locked OptimalUDPPayloadBytes)
	EnableCRC32  bool
	UseUDPIso    bool // true (default): Isochronous MTU-locked UDP audio + 50ms SACK / NACK ARQ
	DisablePace  bool // for unit tests / benchmarking
}

// SendFileOrStdin streams an audio file (WAV/FLAC/AIFF/DFF/DSF, decoded on the host) or raw PCM/DSD stdin
// over SDM-Link (Isochronous UDP by default, with automatic TCP fallback) to keep the remote NanoPi under flat load.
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
	if opts.RawChannels <= 0 {
		opts.RawChannels = 2
	}

	var (
		frameSrc   player.FrameSource
		rawReader  io.Reader
		wireFmt    uint16
		alsaFmt    uint32
		channels   int
		alsaRate   int
		isDSD      bool
		streamName = opts.StreamName
	)

	if opts.SourcePath == "-" || opts.SourcePath == "" {
		if opts.RawFormat == "" || opts.RawRate <= 0 {
			return errors.New("raw stdin mode requires --sdm-format (e.g. dsd_u32_be / s32_le) and --sdm-rate")
		}
		var err error
		wireFmt, isDSD, err = ParseFormatName(opts.RawFormat)
		if err != nil {
			return err
		}
		alsaFmt, _ = WireFormatToALSA(wireFmt)
		channels = opts.RawChannels
		alsaRate = opts.RawRate
		rawReader = os.Stdin
		if streamName == "" {
			streamName = "stdin"
		}
	} else {
		f, err := os.Open(opts.SourcePath)
		if err != nil {
			return fmt.Errorf("open %s: %w", opts.SourcePath, err)
		}
		defer f.Close()

		st, _ := f.Stat()
		var size int64 = -1
		if st != nil {
			size = st.Size()
		}
		br := bufio.NewReaderSize(f, 128*1024)
		info, err := player.ProbeAndParseStream(br, "", size)
		if err != nil {
			return fmt.Errorf("probe %s: %w", opts.SourcePath, err)
		}
		channels = info.Channels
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
				return err
			}
		}
		wireFmt, err = ALSAFormatToWire(alsaFmt)
		if err != nil {
			return err
		}
		if streamName == "" {
			streamName = filepath.Base(opts.SourcePath)
		}
	}

	frameBytes := player.BytesPerSample(alsaFmt) * channels
	periodFrames := pickPeriodFrames(opts.PeriodFrames, alsaRate)
	if opts.UseUDPIso && frameBytes > 0 {
		periodFrames = OptimalUDPPayloadBytes(frameBytes) / frameBytes
	}

	return SendFrames(ctx, opts, SessionHeader{
		Version:      ProtoVersion,
		Flags:        buildFlags(isDSD, opts.EnableCRC32, opts.UseUDPIso),
		Format:       wireFmt,
		Channels:     uint16(channels),
		SampleRate:   uint32(alsaRate),
		PeriodFrames: uint32(periodFrames),
		StreamName:   streamName,
	}, alsaFmt, frameSrc, rawReader)
}

// SendFrames connects to TargetAddr and streams either frameSrc or rawReader over SDM-Link
// (Isochronous MTU-locked UDP when negotiated, or symmetric-paced TCP).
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

	if err := WriteSessionHeader(conn, hdr); err != nil {
		return fmt.Errorf("write session header: %w", err)
	}

	ack, err := ReadAck(conn)
	if err != nil {
		return fmt.Errorf("read handshake ACK: %w", err)
	}
	if ack.StatusFlags&AckRejected != 0 {
		return errors.New("SDM-Link session rejected by endpoint (check Input Mode or DAC)")
	}

	// If server confirmed Isochronous UDP mode, switch to MTU-locked UDP data plane!
	if (hdr.Flags&FlagUDPIso) != 0 && (ack.StatusFlags&AckUDPIso) != 0 {
		sessID, udpPort := DecodeHandshakeUDP(ack.AckSeq)
		if sessID != 0 && udpPort != 0 {
			return sendFramesUDPIso(ctx, conn, opts, hdr, alsaFmt, sessID, udpPort, frameSrc, rawReader)
		}
	}

	return sendFramesTCP(ctx, conn, opts, hdr, alsaFmt, frameSrc, rawReader)
}

func sendFramesUDPIso(
	ctx context.Context,
	ctrlConn net.Conn,
	opts SendOptions,
	hdr SessionHeader,
	alsaFmt uint32,
	sessID, udpPort uint16,
	frameSrc player.FrameSource,
	rawReader io.Reader,
) error {
	host, _, err := net.SplitHostPort(opts.TargetAddr)
	if err != nil {
		return err
	}
	raddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(int(udpPort))))
	if err != nil {
		return err
	}
	udpConn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return fmt.Errorf("dial SDM-Link UDP %s: %w", raddr.String(), err)
	}
	defer udpConn.Close()
	_ = udpConn.SetWriteBuffer(1024 * 1024)

	withCRC := (hdr.Flags & FlagCRC32) != 0
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	pktPayloadBytes := OptimalUDPPayloadBytes(frameBytes)
	pktFrames := pktPayloadBytes / frameBytes
	if pktFrames <= 0 {
		pktFrames = 1
		pktPayloadBytes = frameBytes
	}

	var (
		histMu     sync.Mutex
		history    [senderHistorySlots]sentUDPSlot
		fillAtomic atomic.Uint32 // latest BufferFillPermille from 50ms SACK beacon
		xrunAtomic atomic.Bool
	)
	fillAtomic.Store(650)

	ctrlDone := make(chan struct{})
	defer func() { <-ctrlDone }()

	// Background control reader handles 50ms SACK beacons and instant selective NACK retransmits!
	go func() {
		defer close(ctrlDone)
		var retransPkt [MaxUDPDatagram]byte
		var copyBuf [MaxUDPPayload]byte
		for {
			ack, readErr := ReadAck(ctrlConn)
			if readErr != nil {
				return
			}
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
			fillAtomic.Store(uint32(ack.BufferFillPermille))
			xrunAtomic.Store((ack.StatusFlags & AckXRUN) != 0)
		}
	}()

	buf := make([]byte, pktPayloadBytes)
	var wirePkt [MaxUDPDatagram]byte

	// Isochronous clock accumulator in nanoseconds per MTU packet (works cleanly even at DSD512 0.238 ms/pkt!).
	nsPerPacket := float64(pktFrames) * 1e9 / float64(hdr.SampleRate)
	nextSend := time.Now()
	var seq uint32

	for {
		if ctx.Err() != nil {
			eosSeq := seq + 1
			_, _ = udpConn.Write(EncodeUDPPacket(wirePkt[:], UDPPacketHeader{
				SessionID: sessID,
				Seq:       eosSeq,
				Flags:     UDPFlagEOS,
			}, nil, false))
			_ = WritePacket(ctrlConn, eosSeq, nil, false)
			_ = ctrlConn.Close()
			return ctx.Err()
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
			seq++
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
			if _, err := udpConn.Write(wire); err != nil {
				_ = ctrlConn.Close()
				return fmt.Errorf("write UDP packet %d: %w", seq, err)
			}

			// Pre-burst first 10 datagrams, then pace isochronously around 650‰ target fill.
			if !opts.DisablePace && seq > 10 {
				stepNs := nsPerPacket
				fill := fillAtomic.Load()
				if xrunAtomic.Swap(false) || (fill > 0 && fill < 450) {
					stepNs *= 0.90
				} else if fill > 780 {
					stepNs *= 1.04
				}
				nextSend = nextSend.Add(time.Duration(stepNs))
				// Batch sleep only once accumulated wait >= 1.5 ms so OS timer granularity never starves DSD512!
				if wait := time.Until(nextSend); wait >= 1500*time.Microsecond {
					select {
					case <-ctx.Done():
						_ = ctrlConn.Close()
						return ctx.Err()
					case <-time.After(wait):
					}
				} else if -wait > 40*time.Millisecond {
					nextSend = time.Now()
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				eosSeq := seq + 1
				_, _ = udpConn.Write(EncodeUDPPacket(wirePkt[:], UDPPacketHeader{
					SessionID: sessID,
					Seq:       eosSeq,
					Flags:     UDPFlagEOS,
				}, nil, false))
				_ = WritePacket(ctrlConn, eosSeq, nil, false)
				// Wait up to 250ms for server to drain reorder ring & close control connection cleanly.
				_ = ctrlConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
				var tmp [16]byte
				for {
					if _, err := ctrlConn.Read(tmp[:]); err != nil {
						break
					}
				}
				_ = ctrlConn.Close()
				return nil
			}
			_ = ctrlConn.Close()
			return readErr
		}
	}
}

func sendFramesTCP(
	ctx context.Context,
	conn net.Conn,
	opts SendOptions,
	hdr SessionHeader,
	alsaFmt uint32,
	frameSrc player.FrameSource,
	rawReader io.Reader,
) error {
	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	periodFrames := int(hdr.PeriodFrames)
	if periodFrames <= 0 {
		periodFrames = pickPeriodFrames(0, int(hdr.SampleRate))
	}
	buf := make([]byte, periodFrames*frameBytes)
	withCRC := (hdr.Flags & FlagCRC32) != 0

	nominalInterval := time.Duration(int64(periodFrames)*int64(time.Second)/int64(hdr.SampleRate))
	if nominalInterval < time.Millisecond {
		nominalInterval = time.Millisecond
	}

	var seq uint32
	nextTick := time.Now()

	for {
		if ctx.Err() != nil {
			_ = WritePacket(conn, seq+1, nil, false)
			return ctx.Err()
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
			if err := WritePacket(conn, seq, buf[:nBytes], withCRC); err != nil {
				return fmt.Errorf("write packet %d: %w", seq, err)
			}

			ack, err := ReadAck(conn)
			if err != nil {
				return fmt.Errorf("read ACK %d: %w", seq, err)
			}

			if !opts.DisablePace && seq > 4 {
				pace := nominalInterval
				switch {
				case ack.BufferFillPermille > 780:
					pace = time.Duration(float64(nominalInterval) * 1.04)
				case ack.BufferFillPermille > 0 && ack.BufferFillPermille < 450:
					pace = time.Duration(float64(nominalInterval) * 0.90)
				}
				nextTick = nextTick.Add(pace)
				if wait := time.Until(nextTick); wait > 0 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(wait):
					}
				} else if -wait > 5*nominalInterval {
					nextTick = time.Now()
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				_ = WritePacket(conn, seq+1, nil, false)
				return nil
			}
			return readErr
		}
	}
}

func buildFlags(isDSD, crc, udpIso bool) uint8 {
	var f uint8
	if isDSD {
		f |= FlagDSD
	}
	if crc {
		f |= FlagCRC32
	}
	if udpIso {
		f |= FlagUDPIso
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
