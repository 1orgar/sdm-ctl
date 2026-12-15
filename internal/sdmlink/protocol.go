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
	ProtoVersion = 1

	DefaultListenAddr = ":49153"
	DefaultPort       = 49153

	// Session flags
	FlagDSD   uint8 = 1 << 0
	FlagDoP   uint8 = 1 << 1
	FlagCRC32 uint8 = 1 << 2

	// Wire audio formats
	WireFmtS16LE    uint16 = 0
	WireFmtS24_3LE  uint16 = 1
	WireFmtS32LE    uint16 = 2
	WireFmtDSDU32BE uint16 = 3
	WireFmtDSDU32LE uint16 = 4

	// ACK status flags
	AckOK       uint16 = 1 << 0
	AckXRUN     uint16 = 1 << 1
	AckRejected uint16 = 1 << 2

	maxPacketBytes = 1024 * 1024 // 1 MiB safety limit per frame packet
)

// SessionHeader initializes an SDM-Link v1 raw PCM/DSD transport session.
type SessionHeader struct {
	Version      uint8
	Flags        uint8
	Format       uint16
	Channels     uint16
	SampleRate   uint32 // ALSA frame rate (e.g. 44100, 384000, or 705600 for DSD512)
	PeriodFrames uint32 // preferred symmetric pacing chunk in ALSA frames
	StreamName   string
}

// PacketHeader precedes each raw audio payload chunk (PayloadLen == 0 marks graceful EOS).
type PacketHeader struct {
	Seq        uint32
	PayloadLen uint32
	CRC32      uint32
}

// AckPacket is sent by the NanoPi endpoint back to the host sender for symmetric pacing & XRUN feedback.
type AckPacket struct {
	AckSeq             uint32
	BufferFillPermille uint16 // 0..1000 (650 = 65.0% ALSA buffer fill)
	StatusFlags        uint16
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
	// bytes 18..30 reserved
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
		StreamName:   name,
	}
	if h.Channels == 0 || h.Channels > 8 || h.SampleRate == 0 {
		return SessionHeader{}, fmt.Errorf("invalid SDM-Link stream parameters: ch=%d rate=%d", h.Channels, h.SampleRate)
	}
	return h, nil
}

// WritePacket writes a 12-byte PacketHeader followed by payload bytes.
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

// ReadPacketHeader reads a 12-byte SDM-Link data packet header.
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

// WriteAck writes a 12-byte symmetric pacing ACK back to the sender.
func WriteAck(w io.Writer, ack AckPacket) error {
	var raw [12]byte
	copy(raw[0:4], MagicAck)
	binary.BigEndian.PutUint32(raw[4:8], ack.AckSeq)
	binary.BigEndian.PutUint16(raw[8:10], ack.BufferFillPermille)
	binary.BigEndian.PutUint16(raw[10:12], ack.StatusFlags)
	_, err := w.Write(raw[:])
	return err
}

// ReadAck reads a 12-byte symmetric pacing ACK from the endpoint.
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
