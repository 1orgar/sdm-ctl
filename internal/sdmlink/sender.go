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
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

// SendOptions configures the built-in SDM-Link host sender (Diretta/NAA-style symmetric pacer).
type SendOptions struct {
	TargetAddr   string // e.g. "192.168.1.50:49153"
	SourcePath   string // file path or "-" for raw stdin
	StreamName   string
	RawFormat    string // required when SourcePath == "-": "s32_le", "dsd_u32_be", etc.
	RawRate      int    // required when SourcePath == "-": ALSA frame rate (e.g. 705600 for DSD512)
	RawChannels  int    // default 2
	PeriodFrames int    // pacing quantum (default ~10ms of frames)
	EnableCRC32  bool
	DisablePace  bool // for unit tests / benchmarking
}

// SendFileOrStdin streams an audio file (WAV/FLAC/AIFF/DFF/DSF, decoded on the host) or raw PCM/DSD stdin
// over SDM-Link with symmetric micro-packet pacing to keep the remote NanoPi endpoint under flat low load.
func SendFileOrStdin(ctx context.Context, opts SendOptions) error {
	if opts.TargetAddr == "" {
		return errors.New("SDM-Link target address is required")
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
		closer     io.Closer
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
		closer = f
		defer closer.Close()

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

	return SendFrames(ctx, opts, SessionHeader{
		Version:      ProtoVersion,
		Flags:        buildFlags(isDSD, opts.EnableCRC32),
		Format:       wireFmt,
		Channels:     uint16(channels),
		SampleRate:   uint32(alsaRate),
		PeriodFrames: uint32(pickPeriodFrames(opts.PeriodFrames, alsaRate)),
		StreamName:   streamName,
	}, alsaFmt, frameSrc, rawReader)
}

// SendFrames connects to TargetAddr and streams either frameSrc or rawReader over SDM-Link with symmetric pacing.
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

	frameBytes := player.BytesPerSample(alsaFmt) * int(hdr.Channels)
	periodFrames := int(hdr.PeriodFrames)
	if periodFrames <= 0 {
		periodFrames = pickPeriodFrames(0, int(hdr.SampleRate))
	}
	buf := make([]byte, periodFrames*frameBytes)
	withCRC := (hdr.Flags & FlagCRC32) != 0

	// Nominal symmetric packet interval (e.g. 10 ms).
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

			ack, err = ReadAck(conn)
			if err != nil {
				return fmt.Errorf("read ACK %d: %w", seq, err)
			}

			// Symmetric Diretta-style pacing: target ~65% endpoint buffer fill (650 permille)
			// so network traffic stays smooth and continuous without bursty CPU wakeups.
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

func buildFlags(isDSD, crc bool) uint8 {
	var f uint8
	if isDSD {
		f |= FlagDSD
	}
	if crc {
		f |= FlagCRC32
	}
	return f
}

func pickPeriodFrames(requested, sampleRate int) int {
	if requested > 0 {
		return requested
	}
	// ~10 ms symmetric micro-packet quantum (e.g. 441 frames @ 44.1k, 7056 frames @ DSD512).
	p := sampleRate / 100
	if p < 256 {
		p = 256
	}
	if p > 8192 {
		p = 8192
	}
	return p
}
