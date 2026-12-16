package player

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/bits"
	"mime"
	"strconv"
	"strings"

	"github.com/mewkiz/flac"
)

// StreamKind identifies the parsed container/codec of an incoming audio stream.
type StreamKind string

const (
	KindWAV  StreamKind = "WAV"
	KindAIFF StreamKind = "AIFF"
	KindLPCM StreamKind = "LPCM"
	KindFLAC StreamKind = "FLAC"
	KindDFF  StreamKind = "DFF"
	KindDSF  StreamKind = "DSF"
)

// StreamInfo describes the decoded audio stream header.
type StreamInfo struct {
	Kind          StreamKind
	IsDSD         bool
	IsDoPInput    bool    // true when a PCM stream (WAV/AIFF/LPCM) carries valid DoP 0x05/0xFA markers
	DoPDSDRate    int     // effective 1-bit DSD rate when IsDoPInput==true (SampleRate * 16)
	BigEndianPCM  bool    // true for AIFF and UPnP RAW LPCM (audio/L16, audio/L24)
	Channels      int
	SampleRate    int     // PCM Hz or DSD 1-bit Hz (e.g. 22579200 for DSD512)
	BitDepth      int     // 1 for DSD; 16, 24, 32 for PCM/FLAC
	DurationSec   float64 // 0 when streaming / unknown length
	DataOffset    int64   // exact byte offset where audio payload begins (for HTTP Range seek)
	DataBytes     int64   // -1 when streaming / unknown length
	DSFBlockSize  int     // DSF only (usually 4096)
	DSFLSBFirst   bool    // DSF only (true when bitsPerSample == 1)

	flacStream *flac.Stream // populated when Kind == KindFLAC
}

// FrameSource reads audio frames ready for the chosen ALSA output format.
type FrameSource interface {
	// ReadFrames fills dst with up to maxFrames interleaved ALSA frames and returns the frame count.
	// Returns (0, io.EOF) when the stream ends cleanly.
	ReadFrames(dst []byte, maxFrames int) (int, error)
	// SeekTo repositions playback to targetSec and returns the actual stream position in seconds.
	SeekTo(targetSec float64) (float64, error)
}

// probeReader is the minimal interface needed to probe and parse any stream (satisfied by *httpStream and *bufio.Reader wrapper).
type probeReader interface {
	io.Reader
	Peek(n int) ([]byte, error)
}

// positionProvider optionally reports current byte offset in the stream.
type positionProvider interface {
	Position() int64
}

var bitRevTable [256]byte

func init() {
	for i := 0; i < 256; i++ {
		bitRevTable[i] = bits.Reverse8(uint8(i))
	}
}

// ProbeAndParseHeader inspects magic bytes of r (or falls back to Content-Type for RAW LPCM)
// and parses WAV, AIFF, FLAC, DFF (DSDIFF), DSF, or LPCM headers.
func ProbeAndParseHeader(r *bufio.Reader) (StreamInfo, error) {
	return ProbeAndParseStream(r, "", -1)
}

// ProbeAndParseStream probes magic bytes and optional HTTP Content-Type / Content-Length.
func ProbeAndParseStream(r probeReader, contentType string, contentLength int64) (StreamInfo, error) {
	magic, err := r.Peek(4)
	if err != nil {
		return StreamInfo{}, fmt.Errorf("probe stream magic: %w", err)
	}

	var info StreamInfo
	switch string(magic) {
	case "RIFF":
		info, err = parseWAVHeader(r)
	case "FORM":
		info, err = parseAIFFHeader(r)
	case "fLaC":
		info, err = parseFLACHeader(r)
	case "FRM8":
		info, err = parseDFFHeader(r)
	case "DSD ":
		info, err = parseDSFHeader(r)
	default:
		if lpcmInfo, ok := parseLPCMContentType(contentType, contentLength); ok {
			detectDoPInPCM(r, &lpcmInfo)
			return lpcmInfo, nil
		}
		return StreamInfo{}, fmt.Errorf("unsupported audio stream magic %q (Content-Type: %q; supported: WAV, AIFF, FLAC, DFF, DSF, LPCM)", string(magic), contentType)
	}
	if err != nil {
		return StreamInfo{}, err
	}
	if pp, ok := r.(positionProvider); ok {
		info.DataOffset = pp.Position()
	}
	if !info.IsDSD && info.Kind != KindFLAC {
		detectDoPInPCM(r, &info)
	}
	return info, nil
}

// isDoPCarrierRate checks if a PCM sample rate is a valid DoP carrier (DSD64..DSD512, 44.1k or 48k family).
func isDoPCarrierRate(rate int) bool {
	switch rate {
	case 176400, 192000, 352800, 384000, 705600, 768000, 1411200, 1536000:
		return true
	default:
		return false
	}
}

// detectDoPInPCM peeks 32 frames of a 24- or 32-bit PCM stream without consuming bytes.
// If every channel's MSB strictly alternates 0x05 <-> 0xFA across all 32 frames, marks info.IsDoPInput = true.
func detectDoPInPCM(r probeReader, info *StreamInfo) {
	if info.IsDSD || (info.BitDepth != 24 && info.BitDepth != 32) || !isDoPCarrierRate(info.SampleRate) {
		return
	}
	const probeFrames = 32
	bps := info.BitDepth / 8
	frameBytes := bps * info.Channels
	need := probeFrames * frameBytes

	peeked, err := r.Peek(need)
	if err != nil && len(peeked) < need {
		return
	}
	if len(peeked) < need {
		return
	}

	var firstMarker byte
	for f := 0; f < probeFrames; f++ {
		frameOff := f * frameBytes
		for c := 0; c < info.Channels; c++ {
			sample := peeked[frameOff+c*bps : frameOff+(c+1)*bps]
			marker := dopMarkerByte(sample, info.BitDepth, info.BigEndianPCM)
			if f == 0 && c == 0 {
				if marker != 0x05 && marker != 0xFA {
					return
				}
				firstMarker = marker
				continue
			}
			expected := firstMarker
			if f%2 == 1 {
				expected = firstMarker ^ 0xFF // 0x05 <-> 0xFA
			}
			if marker != expected {
				return
			}
		}
	}

	info.IsDoPInput = true
	info.DoPDSDRate = info.SampleRate * 16
}

func dopMarkerByte(sample []byte, bitDepth int, bigEndian bool) byte {
	if bigEndian {
		return sample[0]
	}
	return sample[bitDepth/8-1]
}

// extractDoPPayload extracts the two DSD bytes (earlier b0, later b1) from one 24- or 32-bit DoP sample.
func extractDoPPayload(sample []byte, bitDepth int, bigEndian bool) (b0, b1 byte) {
	if bigEndian {
		// [marker, b0, b1] or [marker, b0, b1, 0x00]
		return sample[1], sample[2]
	}
	if bitDepth == 24 {
		// [b1, b0, marker]
		return sample[1], sample[0]
	}
	// 32-bit LE: [0x00, b1, b0, marker]
	return sample[2], sample[1]
}

// --- RAW LPCM (UPnP/DLNA audio/L16, audio/L24) ---

func parseLPCMContentType(contentType string, contentLength int64) (StreamInfo, bool) {
	if strings.TrimSpace(contentType) == "" {
		return StreamInfo{}, false
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return StreamInfo{}, false
	}
	var bitDepth int
	switch strings.ToLower(mediaType) {
	case "audio/l16":
		bitDepth = 16
	case "audio/l24":
		bitDepth = 24
	default:
		return StreamInfo{}, false
	}

	rate := 44100
	if v, ok := params["rate"]; ok {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			rate = parsed
		}
	}
	channels := 2
	if v, ok := params["channels"]; ok {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			channels = parsed
		}
	}

	dataBytes := int64(-1)
	var dur float64
	if contentLength > 0 {
		dataBytes = contentLength
		bytesPerSec := float64(rate * channels * (bitDepth / 8))
		if bytesPerSec > 0 {
			dur = float64(dataBytes) / bytesPerSec
		}
	}

	return StreamInfo{
		Kind:         KindLPCM,
		IsDSD:        false,
		BigEndianPCM: true, // UPnP/DLNA LPCM is big-endian signed PCM
		Channels:     channels,
		SampleRate:   rate,
		BitDepth:     bitDepth,
		DurationSec:  dur,
		DataOffset:   0,
		DataBytes:    dataBytes,
	}, true
}

// --- FLAC Parser (Pure Go, Zero CGO) ---

func parseFLACHeader(r probeReader) (StreamInfo, error) {
	var (
		fs  *flac.Stream
		err error
	)
	if hs, ok := r.(*httpStream); ok && hs.Seekable() {
		fs, err = flac.NewSeek(hs)
	} else if rs, ok := r.(io.ReadSeeker); ok {
		fs, err = flac.NewSeek(rs)
	} else {
		fs, err = flac.New(r)
	}
	if err != nil {
		return StreamInfo{}, fmt.Errorf("parse FLAC header: %w", err)
	}

	si := fs.Info
	if si == nil || si.NChannels == 0 || si.SampleRate == 0 || si.BitsPerSample == 0 {
		return StreamInfo{}, errors.New("invalid FLAC StreamInfo metadata")
	}

	var dur float64
	if si.NSamples > 0 {
		dur = float64(si.NSamples) / float64(si.SampleRate)
	}

	return StreamInfo{
		Kind:        KindFLAC,
		IsDSD:       false,
		Channels:    int(si.NChannels),
		SampleRate:  int(si.SampleRate),
		BitDepth:    int(si.BitsPerSample),
		DurationSec: dur,
		DataBytes:   -1,
		flacStream:  fs,
	}, nil
}

// --- WAV Parser ---

func parseWAVHeader(r io.Reader) (StreamInfo, error) {
	var riffHdr [12]byte
	if _, err := io.ReadFull(r, riffHdr[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("read wav riff header: %w", err)
	}
	if string(riffHdr[0:4]) != "RIFF" || string(riffHdr[8:12]) != "WAVE" {
		return StreamInfo{}, errors.New("invalid WAV RIFF/WAVE header")
	}

	var (
		gotFmt     bool
		channels   int
		sampleRate int
		bitDepth   int
	)

	for {
		var chunkHdr [8]byte
		if _, err := io.ReadFull(r, chunkHdr[:]); err != nil {
			return StreamInfo{}, fmt.Errorf("read wav chunk header: %w", err)
		}
		chunkID := string(chunkHdr[0:4])
		chunkSize := binary.LittleEndian.Uint32(chunkHdr[4:8])

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 || chunkSize > 1024 {
				return StreamInfo{}, fmt.Errorf("invalid wav fmt chunk size: %d", chunkSize)
			}
			buf := make([]byte, chunkSize)
			if _, err := io.ReadFull(r, buf); err != nil {
				return StreamInfo{}, fmt.Errorf("read wav fmt chunk: %w", err)
			}
			if chunkSize%2 == 1 {
				_, _ = io.CopyN(io.Discard, r, 1)
			}

			audioFmt := binary.LittleEndian.Uint16(buf[0:2])
			if audioFmt == 0xFFFE && len(buf) >= 40 {
				audioFmt = binary.LittleEndian.Uint16(buf[24:26])
			}
			if audioFmt != 1 {
				return StreamInfo{}, fmt.Errorf("unsupported WAV format tag %d (only linear PCM supported)", audioFmt)
			}
			channels = int(binary.LittleEndian.Uint16(buf[2:4]))
			sampleRate = int(binary.LittleEndian.Uint32(buf[4:8]))
			bitDepth = int(binary.LittleEndian.Uint16(buf[14:16]))
			if channels <= 0 || sampleRate <= 0 || (bitDepth != 16 && bitDepth != 24 && bitDepth != 32) {
				return StreamInfo{}, fmt.Errorf("unsupported WAV params: %dch %dHz %dbit", channels, sampleRate, bitDepth)
			}
			gotFmt = true

		case "data":
			if !gotFmt {
				return StreamInfo{}, errors.New("WAV data chunk appeared before fmt chunk")
			}
			dataBytes := int64(chunkSize)
			var dur float64
			if chunkSize == 0 || chunkSize == 0xFFFFFFFF || chunkSize == 0x7FFFFFFF {
				dataBytes = -1 // live streaming WAV
			} else {
				bytesPerSec := float64(sampleRate * channels * (bitDepth / 8))
				if bytesPerSec > 0 {
					dur = float64(dataBytes) / bytesPerSec
				}
			}
			return StreamInfo{
				Kind:        KindWAV,
				IsDSD:       false,
				Channels:    channels,
				SampleRate:  sampleRate,
				BitDepth:    bitDepth,
				DurationSec: dur,
				DataBytes:   dataBytes,
			}, nil

		default:
			skip := int64(chunkSize)
			if chunkSize%2 == 1 {
				skip++
			}
			if _, err := io.CopyN(io.Discard, r, skip); err != nil {
				return StreamInfo{}, fmt.Errorf("skip wav chunk %q: %w", chunkID, err)
			}
		}
	}
}

// --- AIFF / AIFC Parser ---

func parseAIFFHeader(r io.Reader) (StreamInfo, error) {
	var formHdr [12]byte
	if _, err := io.ReadFull(r, formHdr[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("read aiff FORM header: %w", err)
	}
	formType := string(formHdr[8:12])
	if string(formHdr[0:4]) != "FORM" || (formType != "AIFF" && formType != "AIFC") {
		return StreamInfo{}, fmt.Errorf("invalid AIFF header (%q / %q)", string(formHdr[0:4]), formType)
	}

	var (
		gotComm    bool
		channels   int
		numFrames  uint32
		bitDepth   int
		sampleRate int
		bigEndian  = true
	)

	for {
		var ch [8]byte
		if _, err := io.ReadFull(r, ch[:]); err != nil {
			return StreamInfo{}, fmt.Errorf("read aiff chunk header: %w", err)
		}
		chunkID := string(ch[0:4])
		chunkSize := binary.BigEndian.Uint32(ch[4:8])

		switch chunkID {
		case "COMM":
			if chunkSize < 18 || chunkSize > 1024 {
				return StreamInfo{}, fmt.Errorf("invalid aiff COMM size: %d", chunkSize)
			}
			buf := make([]byte, chunkSize)
			if _, err := io.ReadFull(r, buf); err != nil {
				return StreamInfo{}, fmt.Errorf("read aiff COMM: %w", err)
			}
			if chunkSize%2 == 1 {
				_, _ = io.CopyN(io.Discard, r, 1)
			}

			channels = int(binary.BigEndian.Uint16(buf[0:2]))
			numFrames = binary.BigEndian.Uint32(buf[2:6])
			bitDepth = int(binary.BigEndian.Uint16(buf[6:8]))
			sampleRate = int(math.Round(decodeIEEE80(buf[8:18])))

			if formType == "AIFC" && len(buf) >= 22 {
				comp := string(buf[18:22])
				switch comp {
				case "NONE", "twos":
					bigEndian = true
				case "sowt":
					bigEndian = false
				default:
					return StreamInfo{}, fmt.Errorf("unsupported AIFC compression %q", comp)
				}
			}

			if channels <= 0 || sampleRate <= 0 || (bitDepth != 16 && bitDepth != 24 && bitDepth != 32) {
				return StreamInfo{}, fmt.Errorf("unsupported AIFF params: %dch %dHz %dbit", channels, sampleRate, bitDepth)
			}
			gotComm = true

		case "SSND":
			if !gotComm {
				return StreamInfo{}, errors.New("AIFF SSND chunk appeared before COMM chunk")
			}
			var ssndHdr [8]byte
			if _, err := io.ReadFull(r, ssndHdr[:]); err != nil {
				return StreamInfo{}, fmt.Errorf("read aiff SSND header: %w", err)
			}
			offset := binary.BigEndian.Uint32(ssndHdr[0:4])
			if offset > 0 {
				if _, err := io.CopyN(io.Discard, r, int64(offset)); err != nil {
					return StreamInfo{}, fmt.Errorf("skip aiff SSND offset: %w", err)
				}
			}

			dataBytes := int64(-1)
			if chunkSize > 8+offset {
				dataBytes = int64(chunkSize - 8 - offset)
			}
			if numFrames > 0 {
				expected := int64(numFrames) * int64(channels) * int64(bitDepth/8)
				if dataBytes < 0 || expected < dataBytes {
					dataBytes = expected
				}
			}
			var dur float64
			if numFrames > 0 && sampleRate > 0 {
				dur = float64(numFrames) / float64(sampleRate)
			} else if dataBytes > 0 {
				dur = float64(dataBytes) / float64(sampleRate*channels*(bitDepth/8))
			}

			return StreamInfo{
				Kind:         KindAIFF,
				IsDSD:        false,
				BigEndianPCM: bigEndian,
				Channels:     channels,
				SampleRate:   sampleRate,
				BitDepth:     bitDepth,
				DurationSec:  dur,
				DataBytes:    dataBytes,
			}, nil

		default:
			skip := int64(chunkSize)
			if chunkSize%2 == 1 {
				skip++
			}
			if _, err := io.CopyN(io.Discard, r, skip); err != nil {
				return StreamInfo{}, fmt.Errorf("skip aiff chunk %q: %w", chunkID, err)
			}
		}
	}
}

// decodeIEEE80 decodes an 80-bit big-endian IEEE 754 extended float (used for AIFF sample rate).
func decodeIEEE80(b []byte) float64 {
	expon := int(binary.BigEndian.Uint16(b[0:2]))
	sign := (expon & 0x8000) != 0
	expon &= 0x7FFF
	mant := binary.BigEndian.Uint64(b[2:10])
	if expon == 0 && mant == 0 {
		return 0
	}
	if expon == 0x7FFF {
		return math.Inf(1)
	}
	val := math.Ldexp(float64(mant), expon-16383-63)
	if sign {
		return -val
	}
	return val
}

// --- DFF (DSDIFF) Parser ---

func parseDFFHeader(r io.Reader) (StreamInfo, error) {
	var hdr [16]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("read dff FRM8 header: %w", err)
	}
	if string(hdr[0:4]) != "FRM8" || string(hdr[12:16]) != "DSD " {
		return StreamInfo{}, errors.New("invalid DFF FRM8/DSD header")
	}

	var (
		sampleRate int
		channels   int
	)

	for {
		var ch [12]byte
		if _, err := io.ReadFull(r, ch[:]); err != nil {
			return StreamInfo{}, fmt.Errorf("read dff chunk header: %w", err)
		}
		id := string(ch[0:4])
		size := binary.BigEndian.Uint64(ch[4:12])

		switch id {
		case "PROP":
			if size < 4 || size > 1<<20 {
				return StreamInfo{}, fmt.Errorf("invalid DFF PROP size: %d", size)
			}
			propBuf := make([]byte, size)
			if _, err := io.ReadFull(r, propBuf); err != nil {
				return StreamInfo{}, fmt.Errorf("read dff PROP: %w", err)
			}
			if size%2 == 1 {
				_, _ = io.CopyN(io.Discard, r, 1)
			}
			if string(propBuf[0:4]) != "SND " {
				continue
			}
			pos := 4
			for pos+12 <= len(propBuf) {
				subID := string(propBuf[pos : pos+4])
				subSize := int(binary.BigEndian.Uint64(propBuf[pos+4 : pos+12]))
				pos += 12
				if subSize < 0 || pos+subSize > len(propBuf) {
					break
				}
				subData := propBuf[pos : pos+subSize]
				switch subID {
				case "FS  ":
					if len(subData) >= 4 {
						sampleRate = int(binary.BigEndian.Uint32(subData[0:4]))
					}
				case "CHNL":
					if len(subData) >= 2 {
						channels = int(binary.BigEndian.Uint16(subData[0:2]))
					}
				case "CMPR":
					if len(subData) >= 4 && string(subData[0:4]) != "DSD " {
						return StreamInfo{}, fmt.Errorf("unsupported compressed DFF format %q (only uncompressed DSD supported)", string(subData[0:4]))
					}
				}
				pos += subSize
				if subSize%2 == 1 {
					pos++
				}
			}

		case "DSD ":
			if sampleRate <= 0 || channels <= 0 {
				return StreamInfo{}, errors.New("DFF DSD chunk reached before valid PROP (FS/CHNL)")
			}
			dataBytes := int64(size)
			var dur float64
			if size == 0 || size >= (1<<60) {
				dataBytes = -1 // streaming DFF
			} else {
				bytesPerSec := float64(sampleRate) / 8.0 * float64(channels)
				if bytesPerSec > 0 {
					dur = float64(dataBytes) / bytesPerSec
				}
			}
			return StreamInfo{
				Kind:        KindDFF,
				IsDSD:       true,
				Channels:    channels,
				SampleRate:  sampleRate,
				BitDepth:    1,
				DurationSec: dur,
				DataBytes:   dataBytes,
			}, nil

		default:
			skip := int64(size)
			if size%2 == 1 {
				skip++
			}
			if _, err := io.CopyN(io.Discard, r, skip); err != nil {
				return StreamInfo{}, fmt.Errorf("skip dff chunk %q: %w", id, err)
			}
		}
	}
}

// --- DSF Parser ---

func parseDSFHeader(r io.Reader) (StreamInfo, error) {
	var dsdChunk [28]byte
	if _, err := io.ReadFull(r, dsdChunk[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("read dsf DSD header: %w", err)
	}
	if string(dsdChunk[0:4]) != "DSD " {
		return StreamInfo{}, errors.New("invalid DSF DSD header")
	}
	dsdChunkSize := binary.LittleEndian.Uint64(dsdChunk[4:12])
	if dsdChunkSize > 28 {
		if _, err := io.CopyN(io.Discard, r, int64(dsdChunkSize-28)); err != nil {
			return StreamInfo{}, err
		}
	}

	var fmtChunk [52]byte
	if _, err := io.ReadFull(r, fmtChunk[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("read dsf fmt chunk: %w", err)
	}
	if string(fmtChunk[0:4]) != "fmt " {
		return StreamInfo{}, errors.New("invalid DSF fmt chunk")
	}
	fmtSize := binary.LittleEndian.Uint64(fmtChunk[4:12])
	if fmtSize > 52 {
		if _, err := io.CopyN(io.Discard, r, int64(fmtSize-52)); err != nil {
			return StreamInfo{}, err
		}
	}

	channels := int(binary.LittleEndian.Uint32(fmtChunk[24:28]))
	sampleRate := int(binary.LittleEndian.Uint32(fmtChunk[28:32]))
	bitsPerSample := int(binary.LittleEndian.Uint32(fmtChunk[32:36]))
	sampleCount := binary.LittleEndian.Uint64(fmtChunk[36:44])
	blockSize := int(binary.LittleEndian.Uint32(fmtChunk[44:48]))

	if channels <= 0 || sampleRate <= 0 || blockSize <= 0 {
		return StreamInfo{}, fmt.Errorf("invalid DSF fmt params: ch=%d rate=%d block=%d", channels, sampleRate, blockSize)
	}

	var dataHdr [12]byte
	if _, err := io.ReadFull(r, dataHdr[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("read dsf data header: %w", err)
	}
	if string(dataHdr[0:4]) != "data" {
		return StreamInfo{}, errors.New("invalid DSF data header")
	}
	dataChunkSize := binary.LittleEndian.Uint64(dataHdr[4:12])
	dataBytes := int64(-1)
	if dataChunkSize > 12 {
		dataBytes = int64(dataChunkSize - 12)
	}
	var dur float64
	if sampleCount > 0 {
		dur = float64(sampleCount) / float64(sampleRate)
	}

	return StreamInfo{
		Kind:         KindDSF,
		IsDSD:        true,
		Channels:     channels,
		SampleRate:   sampleRate,
		BitDepth:     1,
		DurationSec:  dur,
		DataBytes:    dataBytes,
		DSFBlockSize: blockSize,
		DSFLSBFirst:  bitsPerSample == 1,
	}, nil
}

// --- Frame Sources (Bit-Perfect PCM/AIFF/LPCM, FLAC, Native DSD, DoP) ---

// NewPCMFrameSource adapts a WAV, AIFF, or RAW LPCM reader to outFmt
// (exact match, big-endian byte swap, or lossless widening to S32_LE).
func NewPCMFrameSource(r io.Reader, info StreamInfo, outFmt uint32) (FrameSource, error) {
	seeker, _ := r.(io.Seeker)
	return &pcmFrameSource{
		r:          r,
		seeker:     seeker,
		info:       info,
		outFmt:     outFmt,
		remaining:  info.DataBytes, // -1 means unbounded stream
		dataOffset: info.DataOffset,
	}, nil
}

type pcmFrameSource struct {
	r          io.Reader
	seeker     io.Seeker
	info       StreamInfo
	outFmt     uint32
	remaining  int64
	dataOffset int64
	scratch    []byte
}

func (p *pcmFrameSource) SeekTo(targetSec float64) (float64, error) {
	if p.seeker == nil {
		return 0, ErrSeekUnsupported
	}
	if targetSec < 0 {
		targetSec = 0
	}
	if p.info.DurationSec > 0 && targetSec > p.info.DurationSec {
		targetSec = p.info.DurationSec
	}
	inFrameBytes := int64((p.info.BitDepth / 8) * p.info.Channels)
	targetFrame := int64(targetSec * float64(p.info.SampleRate))
	byteDelta := targetFrame * inFrameBytes
	if p.info.DataBytes > 0 && byteDelta > p.info.DataBytes {
		byteDelta = p.info.DataBytes - (p.info.DataBytes % inFrameBytes)
		targetFrame = byteDelta / inFrameBytes
	}

	if _, err := p.seeker.Seek(p.dataOffset+byteDelta, io.SeekStart); err != nil {
		return 0, err
	}
	if p.info.DataBytes > 0 {
		p.remaining = p.info.DataBytes - byteDelta
	}
	return float64(targetFrame) / float64(p.info.SampleRate), nil
}

func (p *pcmFrameSource) ReadFrames(dst []byte, maxFrames int) (int, error) {
	if p.remaining == 0 {
		return 0, io.EOF
	}
	inBytesPerSample := p.info.BitDepth / 8
	inFrameBytes := inBytesPerSample * p.info.Channels
	outBytesPerSample := BytesPerSample(p.outFmt)
	outFrameBytes := outBytesPerSample * p.info.Channels

	if capFrames := len(dst) / outFrameBytes; capFrames < maxFrames {
		maxFrames = capFrames
	}
	if p.remaining > 0 {
		remFrames := int(p.remaining / int64(inFrameBytes))
		if remFrames <= 0 {
			p.remaining = 0
			return 0, io.EOF
		}
		if remFrames < maxFrames {
			maxFrames = remFrames
		}
	}
	if maxFrames <= 0 {
		return 0, nil
	}

	// Direct zero-copy pass-through when little-endian input matches ALSA format exactly.
	if !p.info.BigEndianPCM && ((p.info.BitDepth == 16 && p.outFmt == FmtS16LE) ||
		(p.info.BitDepth == 24 && p.outFmt == FmtS24_3LE) ||
		(p.info.BitDepth == 32 && p.outFmt == FmtS32LE)) {
		n, err := readFullOrPartial(p.r, dst[:maxFrames*inFrameBytes], inFrameBytes)
		if p.remaining > 0 {
			p.remaining -= int64(n)
		}
		return n / inFrameBytes, err
	}

	needIn := maxFrames * inFrameBytes
	if cap(p.scratch) < needIn {
		p.scratch = make([]byte, needIn)
	}
	inBuf := p.scratch[:needIn]
	n, err := readFullOrPartial(p.r, inBuf, inFrameBytes)
	if p.remaining > 0 {
		p.remaining -= int64(n)
	}
	frames := n / inFrameBytes
	if frames == 0 {
		return 0, err
	}

	totalSamples := frames * p.info.Channels
	be := p.info.BigEndianPCM

	switch p.outFmt {
	case FmtS16LE:
		if p.info.BitDepth != 16 {
			return 0, fmt.Errorf("cannot adapt %d-bit PCM to S16_LE", p.info.BitDepth)
		}
		for i := 0; i < totalSamples; i++ {
			si := i * 2
			dst[si] = inBuf[si+1]
			dst[si+1] = inBuf[si]
		}
	case FmtS24_3LE:
		if p.info.BitDepth != 24 {
			return 0, fmt.Errorf("cannot adapt %d-bit PCM to S24_3LE", p.info.BitDepth)
		}
		for i := 0; i < totalSamples; i++ {
			si := i * 3
			dst[si] = inBuf[si+2]
			dst[si+1] = inBuf[si+1]
			dst[si+2] = inBuf[si]
		}
	case FmtS32LE:
		switch p.info.BitDepth {
		case 16:
			for i := 0; i < totalSamples; i++ {
				si := i * 2
				di := i * 4
				dst[di] = 0
				dst[di+1] = 0
				if be {
					dst[di+2] = inBuf[si+1]
					dst[di+3] = inBuf[si]
				} else {
					dst[di+2] = inBuf[si]
					dst[di+3] = inBuf[si+1]
				}
			}
		case 24:
			for i := 0; i < totalSamples; i++ {
				si := i * 3
				di := i * 4
				dst[di] = 0
				if be {
					dst[di+1] = inBuf[si+2]
					dst[di+2] = inBuf[si+1]
					dst[di+3] = inBuf[si]
				} else {
					dst[di+1] = inBuf[si]
					dst[di+2] = inBuf[si+1]
					dst[di+3] = inBuf[si+2]
				}
			}
		case 32:
			for i := 0; i < totalSamples; i++ {
				si := i * 4
				if be {
					dst[si] = inBuf[si+3]
					dst[si+1] = inBuf[si+2]
					dst[si+2] = inBuf[si+1]
					dst[si+3] = inBuf[si]
				} else {
					copy(dst[si:si+4], inBuf[si:si+4])
				}
			}
		}
	default:
		return 0, fmt.Errorf("cannot adapt %d-bit PCM to %s", p.info.BitDepth, FormatName(p.outFmt))
	}

	return frames, err
}

// NewFLACFrameSource wraps a parsed FLAC stream for bit-perfect PCM output and native sample-accurate seeking.
func NewFLACFrameSource(info StreamInfo, outFmt uint32) (FrameSource, error) {
	if info.flacStream == nil {
		return nil, errors.New("missing parsed FLAC stream")
	}
	var (
		md5Hasher hash.Hash
		expectMD5 [16]byte
	)
	if si := info.flacStream.Info; si != nil && len(si.MD5sum) == 16 {
		nonZero := false
		for _, b := range si.MD5sum {
			if b != 0 {
				nonZero = true
				break
			}
		}
		if nonZero && (info.BitDepth == 16 || info.BitDepth == 24 || info.BitDepth == 32) {
			expectMD5 = si.MD5sum
			md5Hasher = md5.New()
		}
	}
	return &flacFrameSource{
		stream:    info.flacStream,
		channels:  info.Channels,
		rate:      info.SampleRate,
		bps:       info.BitDepth,
		outFmt:    outFmt,
		md5Hasher: md5Hasher,
		expectMD5: expectMD5,
	}, nil
}

type flacFrameSource struct {
	stream   *flac.Stream
	channels int
	rate     int
	bps      int
	outFmt   uint32

	md5Hasher  hash.Hash
	expectMD5  [16]byte
	md5Scratch []byte

	// Buffered decoded samples from the latest FLAC block (interleaved ALSA bytes).
	pending []byte
	pos     int
}

// VerifyMD5 compares the decoded FLAC PCM stream against STREAMINFO's mastering 128-bit MD5 signature (H16).
func (f *flacFrameSource) VerifyMD5() (hasMD5 bool, matched bool, expectedHex string) {
	if f.md5Hasher == nil {
		return false, false, ""
	}
	sum := f.md5Hasher.Sum(nil)
	expectedHex = hex.EncodeToString(f.expectMD5[:])
	return true, bytes.Equal(sum, f.expectMD5[:]), expectedHex
}

func (f *flacFrameSource) SeekTo(targetSec float64) (float64, error) {
	if targetSec < 0 {
		targetSec = 0
	}
	targetSample := uint64(targetSec * float64(f.rate))
	actual, err := f.stream.Seek(targetSample)
	if err != nil {
		return 0, err
	}
	f.md5Hasher = nil // mid-stream seek invalidates full-file MD5 check
	f.pending = f.pending[:0]
	f.pos = 0
	return float64(actual) / float64(f.rate), nil
}

func (f *flacFrameSource) ReadFrames(dst []byte, maxFrames int) (int, error) {
	frameBytes := BytesPerSample(f.outFmt) * f.channels
	if capFrames := len(dst) / frameBytes; capFrames < maxFrames {
		maxFrames = capFrames
	}
	if maxFrames <= 0 {
		return 0, nil
	}

	writtenFrames := 0
	for writtenFrames < maxFrames {
		if f.pos < len(f.pending) {
			availFrames := (len(f.pending) - f.pos) / frameBytes
			take := maxFrames - writtenFrames
			if availFrames < take {
				take = availFrames
			}
			nBytes := take * frameBytes
			copy(dst[writtenFrames*frameBytes:], f.pending[f.pos:f.pos+nBytes])
			f.pos += nBytes
			writtenFrames += take
			continue
		}

		// Decode next FLAC frame into f.pending.
		fr, err := f.stream.ParseNext()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if writtenFrames > 0 {
					return writtenFrames, nil
				}
				return 0, io.EOF
			}
			return writtenFrames, err
		}

		blockFrames := int(fr.BlockSize)
		if blockFrames <= 0 || len(fr.Subframes) < f.channels {
			continue
		}
		needBytes := blockFrames * frameBytes
		if cap(f.pending) < needBytes {
			f.pending = make([]byte, needBytes)
		} else {
			f.pending = f.pending[:needBytes]
		}
		f.pos = 0

		shift := uint(32 - f.bps)
		switch f.outFmt {
		case FmtS16LE:
			for i := 0; i < blockFrames; i++ {
				base := i * frameBytes
				for c := 0; c < f.channels; c++ {
					s := uint16(int16(fr.Subframes[c].Samples[i]))
					binary.LittleEndian.PutUint16(f.pending[base+c*2:], s)
				}
			}
		case FmtS24_3LE:
			for i := 0; i < blockFrames; i++ {
				base := i * frameBytes
				for c := 0; c < f.channels; c++ {
					u := uint32(fr.Subframes[c].Samples[i])
					off := base + c*3
					f.pending[off] = byte(u)
					f.pending[off+1] = byte(u >> 8)
					f.pending[off+2] = byte(u >> 16)
				}
			}
		case FmtS32LE:
			for i := 0; i < blockFrames; i++ {
				base := i * frameBytes
				for c := 0; c < f.channels; c++ {
					u := uint32(fr.Subframes[c].Samples[i]) << shift
					binary.LittleEndian.PutUint32(f.pending[base+c*4:], u)
				}
			}
		default:
			return writtenFrames, fmt.Errorf("unsupported FLAC ALSA output format %s", FormatName(f.outFmt))
		}

		// Update official FLAC STREAMINFO MD5 over raw interleaved little-endian samples (H16).
		if f.md5Hasher != nil {
			inBPS := f.bps / 8
			if (f.bps == 16 && f.outFmt == FmtS16LE) || (f.bps == 24 && f.outFmt == FmtS24_3LE) || (f.bps == 32 && f.outFmt == FmtS32LE) {
				_, _ = f.md5Hasher.Write(f.pending)
			} else if inBPS >= 2 && inBPS <= 4 {
				needMD5 := blockFrames * f.channels * inBPS
				if cap(f.md5Scratch) < needMD5 {
					f.md5Scratch = make([]byte, needMD5)
				} else {
					f.md5Scratch = f.md5Scratch[:needMD5]
				}
				off := 0
				for i := 0; i < blockFrames; i++ {
					for c := 0; c < f.channels; c++ {
						u := uint32(fr.Subframes[c].Samples[i])
						f.md5Scratch[off] = byte(u)
						f.md5Scratch[off+1] = byte(u >> 8)
						if inBPS >= 3 {
							f.md5Scratch[off+2] = byte(u >> 16)
						}
						if inBPS == 4 {
							f.md5Scratch[off+3] = byte(u >> 24)
						}
						off += inBPS
					}
				}
				_, _ = f.md5Hasher.Write(f.md5Scratch)
			}
		}
	}

	return writtenFrames, nil
}

// NewDoPToNativeFrameSource unpacks an incoming DoP-in-PCM stream (WAV/AIFF/LPCM with 0x05/0xFA markers)
// directly into bit-perfect Native DSD (DSD_U32_BE or DSD_U32_LE) at half the PCM carrier rate.
func NewDoPToNativeFrameSource(r io.Reader, info StreamInfo, outFmt uint32) FrameSource {
	seeker, _ := r.(io.Seeker)
	return &dopToNativeFrameSource{
		r:          r,
		seeker:     seeker,
		info:       info,
		outFmt:     outFmt,
		remaining:  info.DataBytes,
		dataOffset: info.DataOffset,
	}
}

type dopToNativeFrameSource struct {
	r          io.Reader
	seeker     io.Seeker
	info       StreamInfo
	outFmt     uint32
	remaining  int64
	dataOffset int64
	scratch    []byte
}

func (d *dopToNativeFrameSource) SeekTo(targetSec float64) (float64, error) {
	if d.seeker == nil {
		return 0, ErrSeekUnsupported
	}
	if targetSec < 0 {
		targetSec = 0
	}
	if d.info.DurationSec > 0 && targetSec > d.info.DurationSec {
		targetSec = d.info.DurationSec
	}
	// Align to pairs of DoP PCM frames (= 1 DSD_U32 frame).
	inFrameBytes := int64((d.info.BitDepth / 8) * d.info.Channels)
	pairBytes := inFrameBytes * 2
	pairIdx := int64(targetSec * float64(d.info.SampleRate) / 2.0)
	byteDelta := pairIdx * pairBytes
	if d.info.DataBytes > 0 && byteDelta > d.info.DataBytes {
		byteDelta = d.info.DataBytes - (d.info.DataBytes % pairBytes)
		pairIdx = byteDelta / pairBytes
	}

	if _, err := d.seeker.Seek(d.dataOffset+byteDelta, io.SeekStart); err != nil {
		return 0, err
	}
	if d.info.DataBytes > 0 {
		d.remaining = d.info.DataBytes - byteDelta
	}
	return float64(pairIdx*2) / float64(d.info.SampleRate), nil
}

func (d *dopToNativeFrameSource) ReadFrames(dst []byte, maxFrames int) (int, error) {
	if d.remaining == 0 {
		return 0, io.EOF
	}
	ch := d.info.Channels
	bps := d.info.BitDepth / 8
	inFrameBytes := bps * ch
	inPairBytes := inFrameBytes * 2
	outFrameBytes := 4 * ch

	if capFrames := len(dst) / outFrameBytes; capFrames < maxFrames {
		maxFrames = capFrames
	}
	if d.remaining > 0 {
		remPairs := int(d.remaining / int64(inPairBytes))
		if remPairs <= 0 {
			d.remaining = 0
			return 0, io.EOF
		}
		if remPairs < maxFrames {
			maxFrames = remPairs
		}
	}
	if maxFrames <= 0 {
		return 0, nil
	}

	needIn := maxFrames * inPairBytes
	if cap(d.scratch) < needIn {
		d.scratch = make([]byte, needIn)
	}
	inBuf := d.scratch[:needIn]
	n, err := readFullOrPartial(d.r, inBuf, inPairBytes)
	if d.remaining > 0 {
		d.remaining -= int64(n)
	}
	frames := n / inPairBytes
	if frames == 0 {
		return 0, err
	}

	le := d.outFmt == FmtDSDU32LE
	bePCM := d.info.BigEndianPCM
	for f := 0; f < frames; f++ {
		f0Off := f * inPairBytes
		f1Off := f0Off + inFrameBytes
		outOff := f * outFrameBytes
		for c := 0; c < ch; c++ {
			b0, b1 := extractDoPPayload(inBuf[f0Off+c*bps:f0Off+(c+1)*bps], d.info.BitDepth, bePCM)
			b2, b3 := extractDoPPayload(inBuf[f1Off+c*bps:f1Off+(c+1)*bps], d.info.BitDepth, bePCM)
			di := outOff + c*4
			if le {
				dst[di] = b3
				dst[di+1] = b2
				dst[di+2] = b1
				dst[di+3] = b0
			} else {
				dst[di] = b0
				dst[di+1] = b1
				dst[di+2] = b2
				dst[di+3] = b3
			}
		}
	}
	return frames, err
}

// NewDSDFrameSource wraps a DFF or DSF byte stream and packs bit-perfect Native DSD (DSD_U32_BE/LE) or DoP (S32_LE).
func NewDSDFrameSource(r io.Reader, info StreamInfo, outFmt uint32, useDoP bool) FrameSource {
	seeker, _ := r.(io.Seeker)
	src := &dsdFrameSource{
		rawReader:  r,
		seeker:     seeker,
		info:       info,
		channels:   info.Channels,
		outFmt:     outFmt,
		useDoP:     useDoP,
		marker:     0x05,
		remaining:  info.DataBytes,
		dataOffset: info.DataOffset,
	}
	if info.Kind == KindDSF {
		src.dsf = &dsfDeinterleaver{
			r:         src.readBoundedRaw,
			channels:  info.Channels,
			blockSize: info.DSFBlockSize,
			lsbFirst:  info.DSFLSBFirst,
			rawBlock:  make([]byte, info.Channels*info.DSFBlockSize),
			outBuf:    make([]byte, info.Channels*info.DSFBlockSize),
		}
	}
	return src
}

type dsdFrameSource struct {
	rawReader  io.Reader
	seeker     io.Seeker
	info       StreamInfo
	channels   int
	outFmt     uint32
	useDoP     bool
	marker     byte // alternates 0x05 <-> 0xFA per DoP frame
	remaining  int64
	dataOffset int64
	dsf        *dsfDeinterleaver
	scratch    []byte
}

func (d *dsdFrameSource) readBoundedRaw(p []byte) (int, error) {
	if d.remaining == 0 {
		return 0, io.EOF
	}
	if d.remaining > 0 && int64(len(p)) > d.remaining {
		p = p[:d.remaining]
	}
	n, err := d.rawReader.Read(p)
	if d.remaining > 0 {
		d.remaining -= int64(n)
	}
	return n, err
}

func (d *dsdFrameSource) SeekTo(targetSec float64) (float64, error) {
	if d.seeker == nil {
		return 0, ErrSeekUnsupported
	}
	if targetSec < 0 {
		targetSec = 0
	}
	if d.info.DurationSec > 0 && targetSec > d.info.DurationSec {
		targetSec = d.info.DurationSec
	}

	// DSD bytes per second across all channels = (SampleRate / 8) * channels
	bytesPerSec := float64(d.info.SampleRate) / 8.0 * float64(d.channels)
	var align int64
	if d.info.Kind == KindDSF {
		align = int64(d.channels * d.info.DSFBlockSize)
	} else if d.useDoP {
		align = int64(2 * d.channels)
	} else {
		align = int64(4 * d.channels)
	}

	byteDelta := int64(targetSec * bytesPerSec)
	byteDelta -= byteDelta % align
	if d.info.DataBytes > 0 && byteDelta > d.info.DataBytes {
		byteDelta = d.info.DataBytes - (d.info.DataBytes % align)
	}

	if _, err := d.seeker.Seek(d.dataOffset+byteDelta, io.SeekStart); err != nil {
		return 0, err
	}
	if d.info.DataBytes > 0 {
		d.remaining = d.info.DataBytes - byteDelta
	}
	if d.dsf != nil {
		d.dsf.pos = 0
		d.dsf.avail = 0
	}
	return float64(byteDelta) / bytesPerSec, nil
}

func (d *dsdFrameSource) readInterleavedDSD(p []byte) (int, error) {
	if d.dsf != nil {
		return d.dsf.Read(p)
	}
	return d.readBoundedRaw(p)
}

func (d *dsdFrameSource) ReadFrames(dst []byte, maxFrames int) (int, error) {
	ch := d.channels
	outFrameBytes := 4 * ch
	if capFrames := len(dst) / outFrameBytes; capFrames < maxFrames {
		maxFrames = capFrames
	}
	if maxFrames <= 0 {
		return 0, nil
	}

	reader := readerFunc(d.readInterleavedDSD)

	if d.useDoP {
		inFrameBytes := 2 * ch
		needIn := maxFrames * inFrameBytes
		if cap(d.scratch) < needIn {
			d.scratch = make([]byte, needIn)
		}
		inBuf := d.scratch[:needIn]
		n, err := readFullOrPartial(reader, inBuf, inFrameBytes)
		frames := n / inFrameBytes
		if frames == 0 {
			return 0, err
		}
		for f := 0; f < frames; f++ {
			m := d.marker
			if m == 0x05 {
				d.marker = 0xFA
			} else {
				d.marker = 0x05
			}
			baseIn := f * inFrameBytes
			baseOut := f * outFrameBytes
			for c := 0; c < ch; c++ {
				b0 := inBuf[baseIn+c]
				b1 := inBuf[baseIn+ch+c]
				di := baseOut + c*4
				dst[di] = 0x00
				dst[di+1] = b1
				dst[di+2] = b0
				dst[di+3] = m
			}
		}
		return frames, err
	}

	inFrameBytes := 4 * ch
	needIn := maxFrames * inFrameBytes
	if cap(d.scratch) < needIn {
		d.scratch = make([]byte, needIn)
	}
	inBuf := d.scratch[:needIn]
	n, err := readFullOrPartial(reader, inBuf, inFrameBytes)
	frames := n / inFrameBytes
	if frames == 0 {
		return 0, err
	}

	le := d.outFmt == FmtDSDU32LE
	for f := 0; f < frames; f++ {
		baseIn := f * inFrameBytes
		baseOut := f * outFrameBytes
		for c := 0; c < ch; c++ {
			b0 := inBuf[baseIn+c]
			b1 := inBuf[baseIn+ch+c]
			b2 := inBuf[baseIn+2*ch+c]
			b3 := inBuf[baseIn+3*ch+c]
			di := baseOut + c*4
			if le {
				dst[di] = b3
				dst[di+1] = b2
				dst[di+2] = b1
				dst[di+3] = b0
			} else {
				dst[di] = b0
				dst[di+1] = b1
				dst[di+2] = b2
				dst[di+3] = b3
			}
		}
	}
	return frames, err
}

type readerFunc func([]byte) (int, error)

func (fn readerFunc) Read(p []byte) (int, error) { return fn(p) }

// dsfDeinterleaver converts DSF channel-blocked LSB-first audio into DFF-style byte-interleaved MSB-first bytes.
type dsfDeinterleaver struct {
	r         func([]byte) (int, error)
	channels  int
	blockSize int
	lsbFirst  bool
	rawBlock  []byte
	outBuf    []byte
	pos       int
	avail     int
}

func (d *dsfDeinterleaver) Read(p []byte) (int, error) {
	if d.pos >= d.avail {
		if _, err := io.ReadFull(readerFunc(d.r), d.rawBlock); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return 0, io.EOF
			}
			return 0, err
		}
		ch := d.channels
		bs := d.blockSize
		for i := 0; i < bs; i++ {
			row := i * ch
			for c := 0; c < ch; c++ {
				b := d.rawBlock[c*bs+i]
				if d.lsbFirst {
					b = bitRevTable[b]
				}
				d.outBuf[row+c] = b
			}
		}
		d.pos = 0
		d.avail = ch * bs
	}
	n := copy(p, d.outBuf[d.pos:d.avail])
	d.pos += n
	return n, nil
}

// readFullOrPartial reads up to len(buf) bytes, returning at least one complete frame unless EOF occurs.
func readFullOrPartial(r io.Reader, buf []byte, frameAlign int) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) && total >= frameAlign {
				return total - (total % frameAlign), nil
			}
			return total - (total % frameAlign), err
		}
		if total >= frameAlign && total == len(buf) {
			break
		}
	}
	return total - (total % frameAlign), nil
}
