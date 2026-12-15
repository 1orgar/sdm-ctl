package player

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/mewkiz/flac"
	"github.com/mewkiz/flac/frame"
	"github.com/mewkiz/flac/meta"
)

func TestWAV24BitToS32LE(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+6))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(192000))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(192000*6))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(6))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(24))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(6))
	buf.Write([]byte{0x33, 0x22, 0x11, 0x66, 0x55, 0x44})

	br := bufio.NewReader(&buf)
	info, err := ProbeAndParseHeader(br)
	if err != nil {
		t.Fatalf("ProbeAndParseHeader: %v", err)
	}
	if info.Kind != KindWAV || info.SampleRate != 192000 || info.BitDepth != 24 || info.Channels != 2 {
		t.Fatalf("unexpected WAV info: %+v", info)
	}

	src, err := NewPCMFrameSource(br, info, FmtS32LE)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 8)
	frames, err := src.ReadFrames(out, 1)
	if err != nil || frames != 1 {
		t.Fatalf("ReadFrames = (%d, %v), want (1, nil)", frames, err)
	}
	want := []byte{0x00, 0x33, 0x22, 0x11, 0x00, 0x66, 0x55, 0x44}
	if !bytes.Equal(out, want) {
		t.Fatalf("S32_LE widened bytes = %x, want %x", out, want)
	}
}

func TestAIFF24BitBigEndianToS32LE(t *testing.T) {
	// Encode 96000 Hz as 80-bit big-endian IEEE 754 extended float:
	// 96000 = 1.46484375 * 2^16 -> exp = 16383 + 16 = 16399 (0x400F), mant = 96000 << 47
	var rate80 [10]byte
	binary.BigEndian.PutUint16(rate80[0:2], 16383+16)
	binary.BigEndian.PutUint64(rate80[2:10], uint64(96000)<<47)
	if math.Round(decodeIEEE80(rate80[:])) != 96000 {
		t.Fatalf("decodeIEEE80 failed: got %f", decodeIEEE80(rate80[:]))
	}

	var buf bytes.Buffer
	buf.WriteString("FORM")
	_ = binary.Write(&buf, binary.BigEndian, uint32(4+26+22))
	buf.WriteString("AIFF")
	buf.WriteString("COMM")
	_ = binary.Write(&buf, binary.BigEndian, uint32(18))
	_ = binary.Write(&buf, binary.BigEndian, uint16(2))  // 2 ch
	_ = binary.Write(&buf, binary.BigEndian, uint32(1))  // 1 frame
	_ = binary.Write(&buf, binary.BigEndian, uint16(24)) // 24-bit
	buf.Write(rate80[:])
	buf.WriteString("SSND")
	_ = binary.Write(&buf, binary.BigEndian, uint32(8+6))
	_ = binary.Write(&buf, binary.BigEndian, uint32(0)) // offset
	_ = binary.Write(&buf, binary.BigEndian, uint32(0)) // blockSize
	// Big-endian 24-bit stereo sample: L=0x112233, R=0x445566
	buf.Write([]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})

	br := bufio.NewReader(&buf)
	info, err := ProbeAndParseHeader(br)
	if err != nil {
		t.Fatalf("ProbeAndParseHeader AIFF: %v", err)
	}
	if info.Kind != KindAIFF || !info.BigEndianPCM || info.SampleRate != 96000 || info.BitDepth != 24 {
		t.Fatalf("unexpected AIFF info: %+v", info)
	}

	src, err := NewPCMFrameSource(br, info, FmtS32LE)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 8)
	frames, err := src.ReadFrames(out, 1)
	if err != nil || frames != 1 {
		t.Fatalf("ReadFrames AIFF = (%d, %v)", frames, err)
	}
	want := []byte{0x00, 0x33, 0x22, 0x11, 0x00, 0x66, 0x55, 0x44}
	if !bytes.Equal(out, want) {
		t.Fatalf("AIFF->S32_LE = %x, want %x", out, want)
	}
}

func TestRAWLPCML24ToS32LE(t *testing.T) {
	// UPnP audio/L24 big-endian stereo: L=0x010203, R=0x7F0001
	raw := bytes.NewReader([]byte{0x01, 0x02, 0x03, 0x7F, 0x00, 0x01})
	br := bufio.NewReader(raw)
	info, err := ProbeAndParseStream(br, "audio/L24;rate=96000;channels=2", 6)
	if err != nil {
		t.Fatalf("ProbeAndParseStream LPCM: %v", err)
	}
	if info.Kind != KindLPCM || info.SampleRate != 96000 || info.BitDepth != 24 || info.Channels != 2 {
		t.Fatalf("unexpected LPCM info: %+v", info)
	}

	src, err := NewPCMFrameSource(br, info, FmtS32LE)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 8)
	n, err := src.ReadFrames(out, 1)
	if err != nil || n != 1 {
		t.Fatalf("ReadFrames LPCM = (%d, %v)", n, err)
	}
	want := []byte{0x00, 0x03, 0x02, 0x01, 0x00, 0x01, 0x00, 0x7F}
	if !bytes.Equal(out, want) {
		t.Fatalf("LPCM->S32_LE = %x, want %x", out, want)
	}
}

func TestFLAC24BitDecodeToS32LE(t *testing.T) {
	var encoded bytes.Buffer
	si := &meta.StreamInfo{
		BlockSizeMin:  16,
		BlockSizeMax:  16,
		SampleRate:    96000,
		NChannels:     2,
		BitsPerSample: 24,
		NSamples:      16,
	}
	enc, err := flac.NewEncoder(&encoded, si)
	if err != nil {
		t.Fatalf("flac.NewEncoder: %v", err)
	}

	left := make([]int32, 16)
	right := make([]int32, 16)
	for i := 0; i < 16; i++ {
		left[i] = int32(0x112200 + i)
		right[i] = int32(0x334400 + i)
	}
	fr := &frame.Frame{
		Header: frame.Header{
			HasFixedBlockSize: true,
			BlockSize:         16,
			SampleRate:        96000,
			Channels:          frame.ChannelsLR,
			BitsPerSample:     24,
		},
		Subframes: []*frame.Subframe{
			{SubHeader: frame.SubHeader{Pred: frame.PredVerbatim}, Samples: left, NSamples: 16},
			{SubHeader: frame.SubHeader{Pred: frame.PredVerbatim}, Samples: right, NSamples: 16},
		},
	}
	if err := enc.WriteFrame(fr); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("enc.Close: %v", err)
	}

	br := bufio.NewReader(bytes.NewReader(encoded.Bytes()))
	info, err := ProbeAndParseHeader(br)
	if err != nil {
		t.Fatalf("ProbeAndParseHeader FLAC: %v", err)
	}
	if info.Kind != KindFLAC || info.SampleRate != 96000 || info.BitDepth != 24 || info.Channels != 2 {
		t.Fatalf("unexpected FLAC info: %+v", info)
	}

	src, err := NewFLACFrameSource(info, FmtS32LE)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 16*8)
	n, err := src.ReadFrames(out, 16)
	if err != nil || n != 16 {
		t.Fatalf("FLAC ReadFrames = (%d, %v), want (16, nil)", n, err)
	}
	// Verify sample 0: L=0x112200 << 8 = 0x11220000, R=0x334400 << 8 = 0x33440000
	gotL := binary.LittleEndian.Uint32(out[0:4])
	gotR := binary.LittleEndian.Uint32(out[4:8])
	if gotL != 0x11220000 || gotR != 0x33440000 {
		t.Fatalf("FLAC sample 0 = (0x%08x, 0x%08x), want (0x11220000, 0x33440000)", gotL, gotR)
	}
}

func TestDFFNativeDSDAndDoP(t *testing.T) {
	makeDFF := func(payload []byte) *bufio.Reader {
		var prop bytes.Buffer
		prop.WriteString("SND ")
		prop.WriteString("FS  ")
		_ = binary.Write(&prop, binary.BigEndian, uint64(4))
		_ = binary.Write(&prop, binary.BigEndian, uint32(22579200))
		prop.WriteString("CHNL")
		_ = binary.Write(&prop, binary.BigEndian, uint64(2))
		_ = binary.Write(&prop, binary.BigEndian, uint16(2))

		var b bytes.Buffer
		b.WriteString("FRM8")
		_ = binary.Write(&b, binary.BigEndian, uint64(0))
		b.WriteString("DSD ")
		b.WriteString("PROP")
		_ = binary.Write(&b, binary.BigEndian, uint64(prop.Len()))
		b.Write(prop.Bytes())
		b.WriteString("DSD ")
		_ = binary.Write(&b, binary.BigEndian, uint64(len(payload)))
		b.Write(payload)
		return bufio.NewReader(&b)
	}

	raw := []byte{0xA0, 0xB0, 0xA1, 0xB1, 0xA2, 0xB2, 0xA3, 0xB3}

	r1 := makeDFF(raw)
	info, err := ProbeAndParseHeader(r1)
	if err != nil {
		t.Fatalf("ProbeAndParseHeader DFF: %v", err)
	}
	if !info.IsDSD || info.SampleRate != 22579200 || info.Channels != 2 {
		t.Fatalf("unexpected DFF info: %+v", info)
	}
	srcNative := NewDSDFrameSource(r1, info, FmtDSDU32BE, false)
	outNative := make([]byte, 8)
	n, err := srcNative.ReadFrames(outNative, 1)
	if err != nil || n != 1 {
		t.Fatalf("Native ReadFrames = (%d, %v)", n, err)
	}
	wantNative := []byte{0xA0, 0xA1, 0xA2, 0xA3, 0xB0, 0xB1, 0xB2, 0xB3}
	if !bytes.Equal(outNative, wantNative) {
		t.Fatalf("Native DSD_U32_BE = %x, want %x", outNative, wantNative)
	}

	r2 := makeDFF(raw)
	info2, err := ProbeAndParseHeader(r2)
	if err != nil {
		t.Fatal(err)
	}
	srcDoP := NewDSDFrameSource(r2, info2, FmtS32LE, true)
	outDoP := make([]byte, 16)
	n, err = srcDoP.ReadFrames(outDoP, 2)
	if err != nil || n != 2 {
		t.Fatalf("DoP ReadFrames = (%d, %v)", n, err)
	}
	wantDoP := []byte{
		0x00, 0xA1, 0xA0, 0x05, 0x00, 0xB1, 0xB0, 0x05,
		0x00, 0xA3, 0xA2, 0xFA, 0x00, 0xB3, 0xB2, 0xFA,
	}
	if !bytes.Equal(outDoP, wantDoP) {
		t.Fatalf("DoP S32_LE = %x, want %x", outDoP, wantDoP)
	}
}

func TestDoPInWAVUnpackToNativeDSD(t *testing.T) {
	// Build a 24-bit 352.8 kHz stereo WAV carrying 32 DoP frames (= 16 Native DSD128 frames).
	// Frame 0+1 should unpack to L=[A0,A1,A2,A3], R=[B0,B1,B2,B3].
	const pcmFrames = 32
	dataSize := pcmFrames * 2 * 3
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(352800)) // DSD128 DoP carrier
	_ = binary.Write(&buf, binary.LittleEndian, uint32(352800*6))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(6))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(24))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))

	for f := 0; f < pcmFrames; f++ {
		marker := byte(0x05)
		if f%2 == 1 {
			marker = 0xFA
		}
		if f == 0 {
			// L=(A0,A1), R=(B0,B1) in 24-bit LE: [b1, b0, marker]
			buf.Write([]byte{0xA1, 0xA0, marker, 0xB1, 0xB0, marker})
		} else if f == 1 {
			// L=(A2,A3), R=(B2,B3)
			buf.Write([]byte{0xA3, 0xA2, marker, 0xB3, 0xB2, marker})
		} else {
			buf.Write([]byte{0x69, 0x69, marker, 0x69, 0x69, marker})
		}
	}

	br := bufio.NewReader(&buf)
	info, err := ProbeAndParseHeader(br)
	if err != nil {
		t.Fatalf("ProbeAndParseHeader DoP WAV: %v", err)
	}
	if !info.IsDoPInput || info.DoPDSDRate != 352800*16 {
		t.Fatalf("expected IsDoPInput=true & DoPDSDRate=%d, got %+v", 352800*16, info)
	}

	src := NewDoPToNativeFrameSource(br, info, FmtDSDU32BE)
	out := make([]byte, 16*8)
	n, err := src.ReadFrames(out, 16)
	if err != nil || n != 16 {
		t.Fatalf("DoP->Native ReadFrames = (%d, %v), want (16, nil)", n, err)
	}
	wantFrame0 := []byte{0xA0, 0xA1, 0xA2, 0xA3, 0xB0, 0xB1, 0xB2, 0xB3}
	if !bytes.Equal(out[:8], wantFrame0) {
		t.Fatalf("Unpacked Native DSD frame 0 = %x, want %x", out[:8], wantFrame0)
	}
}
