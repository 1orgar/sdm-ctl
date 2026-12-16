package sdmlink

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/sdm-ctl/sdm-ctl/internal/player"
)

const (
	MagicSession = "SDML"
	MagicAck     = "SACK"
	MagicUDP     = "SU"
	ProtoVersion = 1

	DefaultListenAddr  = ":49153"
	DefaultPort        = 49153
	DefaultClockHoldMs = 5000 // 5s default DAC PLL clock-hold when FlagClockHold is set

	// Session flags (SessionHeader.Flags, offset 5)
	FlagDSD       uint8 = 1 << 0 // 0x01: stream carries 1-bit Native DSD
	FlagDoP       uint8 = 1 << 1 // 0x02: stream carries DoP inside S32_LE
	FlagCRC32     uint8 = 1 << 2 // 0x04: packets carry IEEE CRC32 checksum
	FlagUDPIso    uint8 = 1 << 3 // 0x08: use Isochronous MTU-locked UDP data plane + 50ms SACK / NACK ARQ
	FlagClockHold uint8 = 1 << 4 // 0x10: keep ALSA DAC clock locked with clickless silence (0x69 DSD / 0x00 PCM) during pauses/transitions
	FlagStreamCRC uint8 = 1 << 5 // 0x20: negotiate end-to-end StreamCRC32 bit-perfect verification against ALSA DMA (H16)

	// In-Band Control Opcodes carried in PacketHeader.CRC32 when PacketHeader.PayloadLen == 0
	CtrlMagicEOS      uint32 = 0x00000000 // Graceful End-of-Stream (close session)
	CtrlMagicReconfig uint32 = 0x53444D52 // "SDMR": In-Band Reconfigure / Next Track (followed immediately by a new SessionHeader on TCP)
	CtrlMagicHold     uint32 = 0x53444D48 // "SDMH": Enter Clock-Hold pause (feed 0x69/0x00 silence up to ClockHoldMs without dropping DAC PLL)
	CtrlMagicVerify   uint32 = 0x53444D56 // "SDMV": End-to-End StreamCRC32 check (followed immediately by 4-byte BigEndian StreamCRC32 on TCP)

	// Wire audio formats (SessionHeader.Format, offset 6..7)
	WireFmtS16LE    uint16 = 0
	WireFmtS24_3LE  uint16 = 1
	WireFmtS32LE    uint16 = 2
	WireFmtDSDU32BE uint16 = 3
	WireFmtDSDU32LE uint16 = 4

	// ACK status flags (AckPacket.StatusFlags, offset 10..11)
	AckOK        uint16 = 1 << 0 // 0x0001: session/stream healthy
	AckXRUN      uint16 = 1 << 1 // 0x0002: ALSA buffer underrun occurred
	AckRejected  uint16 = 1 << 2 // 0x0004: session rejected by endpoint
	AckUDPIso    uint16 = 1 << 3 // 0x0008: confirms Isochronous UDP mode (handshake AckSeq packs SessionID<<16 | UDPPort)
	AckNACK      uint16 = 1 << 4 // 0x0010: selective ARQ retransmit request (AckSeq=firstMissingSeq, BufferFillPermille=count)
	AckGapless   uint16 = 1 << 5 // 0x0020: confirms In-Band SDMR reused open ALSA sink without DAC clock unlock
	AckStreamCRC uint16 = 1 << 6 // 0x0040: confirms endpoint supports CtrlMagicVerify ("SDMV") end-to-end ALSA DMA CRC32 proof
	AckVerified  uint16 = 1 << 7 // 0x0080: response to "SDMV" (AckSeq=endpointDMACRC32, BufferFillPermille=1 if bit-exact match)

	// UDP datagram flags (UDPPacketHeader.Flags, offset 10..11)
	UDPFlagRetransmit uint16 = 1 << 0 // 0x0001: retransmitted datagram in response to AckNACK
	UDPFlagEOS        uint16 = 1 << 1 // 0x0002: graceful end-of-stream / end-of-segment marker

	// MTU-locked Isochronous UDP sizing:
	// 16B header + 1344B payload = 1360B total UDP payload -> zero IP fragmentation across IPv4 (1472),
	// IPv6 (1452), VLAN, PPPoE (1464), and WireGuard (1420).
	// 1344 = 14 * 96, dividing evenly by 4, 6, 8, 12, 16, 24, 32, and 48 byte audio frames!
	UDPHeaderBytes    = 16
	DefaultUDPPayload = 1344
	MaxUDPPayload     = 1440
	MaxUDPDatagram    = UDPHeaderBytes + MaxUDPPayload // 1456 bytes

	maxPacketBytes = 1024 * 1024 // 1 MiB safety limit per TCP frame packet
)

// SessionHeader initializes or reconfigures (after CtrlMagicReconfig "SDMR") an SDM-Link v1 session.
type SessionHeader struct {
	Version      uint8
	Flags        uint8
	Format       uint16
	Channels     uint16
	SampleRate   uint32 // ALSA frame rate (e.g. 44100, 384000, or 705600 for DSD512)
	PeriodFrames uint32 // preferred pacing chunk in ALSA frames
	ClockHoldMs  uint16 // offset 18..19: DAC clock-hold duration in ms when FlagClockHold is set (0 => DefaultClockHoldMs 5000ms)
	StreamName   string
}

// EffectiveClockHoldMs returns the configured clock-hold duration in milliseconds (0 if FlagClockHold is not set).
func (h SessionHeader) EffectiveClockHoldMs() int {
	if (h.Flags & FlagClockHold) == 0 {
		return 0
	}
	if h.ClockHoldMs == 0 {
		return DefaultClockHoldMs
	}
	return int(h.ClockHoldMs)
}

// PacketHeader precedes TCP audio chunks or carries In-Band Control commands when PayloadLen == 0
// (CRC32 == 0 for EOS, "SDMR" for In-Band Reconfig, "SDMH" for Clock-Hold pause).
type PacketHeader struct {
	Seq        uint32
	PayloadLen uint32
	CRC32      uint32
}

// UDPPacketHeader is the 16-byte header of an Isochronous MTU-locked UDP audio datagram.
type UDPPacketHeader struct {
	SessionID  uint16
	Seq        uint32
	PayloadLen uint16
	Flags      uint16
	CRC32      uint32
}

// AckPacket is sent over the TCP control socket by the endpoint for handshake,
// periodic 50ms buffer-fill beacons (SACK), or instant selective retransmit requests (NACK).
type AckPacket struct {
	AckSeq             uint32
	BufferFillPermille uint16 // 0..1000 (or missing packet count when StatusFlags & AckNACK != 0)
	StatusFlags        uint16
}

// EncodeHandshakeUDP packs a 16-bit SessionID and 16-bit ServerUDPPort into AckPacket.AckSeq.
func EncodeHandshakeUDP(sessionID, udpPort uint16) uint32 {
	return (uint32(sessionID) << 16) | uint32(udpPort)
}

// DecodeHandshakeUDP unpacks SessionID and ServerUDPPort from the handshake AckPacket.AckSeq.
func DecodeHandshakeUDP(ackSeq uint32) (sessionID, udpPort uint16) {
	return uint16(ackSeq >> 16), uint16(ackSeq & 0xFFFF)
}

// OptimalUDPPayloadBytes computes the largest multiple of frameBytes <= DefaultUDPPayload (1344 B).
func OptimalUDPPayloadBytes(frameBytes int) int {
	if frameBytes <= 0 {
		return DefaultUDPPayload
	}
	n := (DefaultUDPPayload / frameBytes) * frameBytes
	if n <= 0 {
		return frameBytes
	}
	return n
}

// WireFormatToALSA converts an SDM-Link wire format ID to a Linux ALSA SNDRV_PCM_FORMAT_* constant.
func WireFormatToALSA(wireFmt uint16) (uint32, error) {
	switch wireFmt {
	case WireFmtS16LE:
		return player.FmtS16LE, nil
	case WireFmtS24_3LE:
		return player.FmtS24_3LE, nil
	case WireFmtS32LE:
		return player.FmtS32LE, nil
	case WireFmtDSDU32BE:
		return player.FmtDSDU32BE, nil
	case WireFmtDSDU32LE:
		return player.FmtDSDU32LE, nil
	default:
		return 0, fmt.Errorf("unsupported SDM-Link format %d", wireFmt)
	}
}

// ALSAFormatToWire converts an ALSA format constant to an SDM-Link wire format ID.
func ALSAFormatToWire(alsaFmt uint32) (uint16, error) {
	switch alsaFmt {
	case player.FmtS16LE:
		return WireFmtS16LE, nil
	case player.FmtS24_3LE:
		return WireFmtS24_3LE, nil
	case player.FmtS32LE:
		return WireFmtS32LE, nil
	case player.FmtDSDU32BE:
		return WireFmtDSDU32BE, nil
	case player.FmtDSDU32LE:
		return WireFmtDSDU32LE, nil
	default:
		return 0, fmt.Errorf("unsupported ALSA format %d", alsaFmt)
	}
}

// ParseFormatName parses CLI format names like "s32_le", "s16_le", "dsd_u32_be", "dsd_u32_le".
func ParseFormatName(name string) (wireFmt uint16, isDSD bool, err error) {
	switch name {
	case "s16_le", "S16_LE":
		return WireFmtS16LE, false, nil
	case "s24_3le", "S24_3LE":
		return WireFmtS24_3LE, false, nil
	case "s32_le", "S32_LE":
		return WireFmtS32LE, false, nil
	case "dsd_u32_be", "DSD_U32_BE":
		return WireFmtDSDU32BE, true, nil
	case "dsd_u32_le", "DSD_U32_LE":
		return WireFmtDSDU32LE, true, nil
	default:
		return 0, false, fmt.Errorf("unknown SDM-Link format %q", name)
	}
}

// WriteSessionHeader writes the 32-byte fixed header + UTF-8 StreamName.
func WriteSessionHeader(w io.Writer, h SessionHeader) error {
	nameBytes := []byte(h.StreamName)
	if len(nameBytes) > 256 {
		nameBytes = nameBytes[:256]
	}
	var raw [32]byte
	copy(raw[0:4], MagicSession)
	if h.Version == 0 {
		raw[4] = ProtoVersion
	} else {
		raw[4] = h.Version
	}
	raw[5] = h.Flags
	binary.BigEndian.PutUint16(raw[6:8], h.Format)
	binary.BigEndian.PutUint16(raw[8:10], h.Channels)
	binary.BigEndian.PutUint32(raw[10:14], h.SampleRate)
	binary.BigEndian.PutUint32(raw[14:18], h.PeriodFrames)
	binary.BigEndian.PutUint16(raw[18:20], h.ClockHoldMs)
	// bytes 20..30 reserved
	binary.BigEndian.PutUint16(raw[30:32], uint16(len(nameBytes)))

	if _, err := w.Write(raw[:]); err != nil {
		return err
	}
	if len(nameBytes) > 0 {
		if _, err := w.Write(nameBytes); err != nil {
			return err
		}
	}
	return nil
}

// ReadSessionHeader parses an SDM-Link v1 session header.
func ReadSessionHeader(r io.Reader) (SessionHeader, error) {
	var raw [32]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return SessionHeader{}, err
	}
	if string(raw[0:4]) != MagicSession {
		return SessionHeader{}, fmt.Errorf("invalid SDM-Link magic %q", string(raw[0:4]))
	}
	if raw[4] != ProtoVersion {
		return SessionHeader{}, fmt.Errorf("unsupported SDM-Link version %d", raw[4])
	}
	nameLen := int(binary.BigEndian.Uint16(raw[30:32]))
	if nameLen > 512 {
		return SessionHeader{}, fmt.Errorf("SDM-Link stream name too long: %d", nameLen)
	}
	var name string
	if nameLen > 0 {
		nb := make([]byte, nameLen)
		if _, err := io.ReadFull(r, nb); err != nil {
			return SessionHeader{}, err
		}
		name = string(nb)
	}

	h := SessionHeader{
		Version:      raw[4],
		Flags:        raw[5],
		Format:       binary.BigEndian.Uint16(raw[6:8]),
		Channels:     binary.BigEndian.Uint16(raw[8:10]),
		SampleRate:   binary.BigEndian.Uint32(raw[10:14]),
		PeriodFrames: binary.BigEndian.Uint32(raw[14:18]),
		ClockHoldMs:  binary.BigEndian.Uint16(raw[18:20]),
		StreamName:   name,
	}
	if h.Channels == 0 || h.Channels > 8 || h.SampleRate == 0 {
		return SessionHeader{}, fmt.Errorf("invalid SDM-Link stream parameters: ch=%d rate=%d", h.Channels, h.SampleRate)
	}
	return h, nil
}

// EncodeUDPPacket formats a single MTU-locked UDP audio datagram into dst (len >= 16 + len(payload)),
// returning the encoded slice.
func EncodeUDPPacket(dst []byte, hdr UDPPacketHeader, payload []byte, withCRC bool) []byte {
	total := UDPHeaderBytes + len(payload)
	if cap(dst) < total {
		dst = make([]byte, total)
	} else {
		dst = dst[:total]
	}
	dst[0] = MagicUDP[0]
	dst[1] = MagicUDP[1]
	binary.BigEndian.PutUint16(dst[2:4], hdr.SessionID)
	binary.BigEndian.PutUint32(dst[4:8], hdr.Seq)
	binary.BigEndian.PutUint16(dst[8:10], uint16(len(payload)))
	binary.BigEndian.PutUint16(dst[10:12], hdr.Flags)
	var crc uint32
	if withCRC && len(payload) > 0 {
		crc = crc32.ChecksumIEEE(payload)
	}
	binary.BigEndian.PutUint32(dst[12:16], crc)
	if len(payload) > 0 {
		copy(dst[UDPHeaderBytes:], payload)
	}
	return dst
}

// ParseUDPPacket validates and decodes an incoming UDP audio datagram, returning header and payload subslice.
func ParseUDPPacket(pkt []byte) (UDPPacketHeader, []byte, error) {
	if len(pkt) < UDPHeaderBytes {
		return UDPPacketHeader{}, nil, fmt.Errorf("short UDP packet: %d", len(pkt))
	}
	if pkt[0] != MagicUDP[0] || pkt[1] != MagicUDP[1] {
		return UDPPacketHeader{}, nil, fmt.Errorf("invalid UDP magic %q", string(pkt[0:2]))
	}
	hdr := UDPPacketHeader{
		SessionID:  binary.BigEndian.Uint16(pkt[2:4]),
		Seq:        binary.BigEndian.Uint32(pkt[4:8]),
		PayloadLen: binary.BigEndian.Uint16(pkt[8:10]),
		Flags:      binary.BigEndian.Uint16(pkt[10:12]),
		CRC32:      binary.BigEndian.Uint32(pkt[12:16]),
	}
	if int(hdr.PayloadLen) > MaxUDPPayload || UDPHeaderBytes+int(hdr.PayloadLen) > len(pkt) {
		return UDPPacketHeader{}, nil, fmt.Errorf("invalid UDP payload length %d (datagram=%d)", hdr.PayloadLen, len(pkt))
	}
	return hdr, pkt[UDPHeaderBytes : UDPHeaderBytes+int(hdr.PayloadLen)], nil
}

// WriteControlPacket writes a 12-byte In-Band Control marker (PayloadLen == 0, ctrlMagic = CtrlMagicEOS / CtrlMagicReconfig / CtrlMagicHold).
func WriteControlPacket(w io.Writer, seq uint32, ctrlMagic uint32) error {
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], seq)
	binary.BigEndian.PutUint32(hdr[4:8], 0)
	binary.BigEndian.PutUint32(hdr[8:12], ctrlMagic)
	_, err := w.Write(hdr[:])
	return err
}

// WriteVerifyPacket writes a 12-byte "SDMV" control header followed atomically by the 4-byte BigEndian StreamCRC32 (H16).
func WriteVerifyPacket(w io.Writer, seq uint32, streamCRC32 uint32) error {
	var pkt [16]byte
	binary.BigEndian.PutUint32(pkt[0:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], 0)
	binary.BigEndian.PutUint32(pkt[8:12], CtrlMagicVerify)
	binary.BigEndian.PutUint32(pkt[12:16], streamCRC32)
	_, err := w.Write(pkt[:])
	return err
}

// WritePacket writes a 12-byte TCP PacketHeader followed by payload bytes.
func WritePacket(w io.Writer, seq uint32, payload []byte, withCRC bool) error {
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], seq)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	if withCRC && len(payload) > 0 {
		binary.BigEndian.PutUint32(hdr[8:12], crc32.ChecksumIEEE(payload))
	}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadPacketHeader reads a 12-byte SDM-Link TCP data or control packet header.
func ReadPacketHeader(r io.Reader) (PacketHeader, error) {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return PacketHeader{}, err
	}
	ph := PacketHeader{
		Seq:        binary.BigEndian.Uint32(hdr[0:4]),
		PayloadLen: binary.BigEndian.Uint32(hdr[4:8]),
		CRC32:      binary.BigEndian.Uint32(hdr[8:12]),
	}
	if ph.PayloadLen > maxPacketBytes {
		return PacketHeader{}, fmt.Errorf("SDM-Link packet too large: %d", ph.PayloadLen)
	}
	return ph, nil
}

// WriteAck writes a 12-byte SACK/NACK control frame to the sender.
func WriteAck(w io.Writer, ack AckPacket) error {
	var raw [12]byte
	copy(raw[0:4], MagicAck)
	binary.BigEndian.PutUint32(raw[4:8], ack.AckSeq)
	binary.BigEndian.PutUint16(raw[8:10], ack.BufferFillPermille)
	binary.BigEndian.PutUint16(raw[10:12], ack.StatusFlags)
	_, err := w.Write(raw[:])
	return err
}

// ReadAck reads a 12-byte SACK/NACK control frame from the endpoint.
func ReadAck(r io.Reader) (AckPacket, error) {
	var raw [12]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return AckPacket{}, err
	}
	if string(raw[0:4]) != MagicAck {
		return AckPacket{}, fmt.Errorf("invalid SDM-Link ACK magic %q", string(raw[0:4]))
	}
	return AckPacket{
		AckSeq:             binary.BigEndian.Uint32(raw[4:8]),
		BufferFillPermille: binary.BigEndian.Uint16(raw[8:10]),
		StatusFlags:        binary.BigEndian.Uint16(raw[10:12]),
	}, nil
}
