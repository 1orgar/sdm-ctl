package slimproto

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

const (
	DefaultPort = 3483
	// DeviceID 12 = SqueezePlay / Squeezelite (recognized natively by Music Assistant aioslimproto & Lyrion LMS).
	DeviceIDSqueezelite = 12
)

// ServerFrame is a SlimProto message received from the server (uint16 length + 4-byte opcode + payload).
type ServerFrame struct {
	Opcode  string
	Payload []byte
}

// StrmCommand is the decoded payload of a server->client "strm" message (24-byte fixed header + HTTP request).
type StrmCommand struct {
	Command          byte // 's' start, 'p' pause, 'u' unpause, 'q' stop, 'f' flush, 't' status
	Autostart        byte
	Format           byte // 'f' FLAC, 'p' PCM/WAV/AIFF, 'd' DSD, 'm' MP3, 'a' AAC
	PCMSampleSize    byte // '0'=8, '1'=16, '2'=20, '3'=32, '?'=container
	PCMSampleRate    byte // '3'=44100, '4'=48000, '9'=96000, etc., '?'=container
	PCMChannels      byte // '1'=mono, '2'=stereo, '?'=container
	PCMEndianness    byte // '0'=big, '1'=little, '?'=container
	Threshold        byte
	SPDIFEnable      byte
	TransitionPeriod byte
	TransitionType   byte
	Flags            byte
	OutputThreshold  byte
	Slaves           byte
	ReplayGain       uint32 // also carries server timestamp on strm 't'
	ServerPort       uint16
	ServerIP         net.IP // 0.0.0.0 means use SlimProto TCP peer IP
	RequestString    string
}

// AudgCommand is the decoded payload of a server->client "audg" volume/gain message.
type AudgCommand struct {
	OldGainL uint32
	OldGainR uint32
	Adjust   byte
	Preamp   byte
	GainL    uint32 // 16.16 fixed point: 0x10000 = 100%
	GainR    uint32
	SeqNo    uint32
}

// StatPayload carries client->server "STAT" telemetry metrics.
type StatPayload struct {
	Event            [4]byte
	NumCRLF          byte
	MASInit          byte
	MASMode          byte
	StreamBufSize    uint32
	StreamBufFull    uint32
	BytesReceived    uint64
	SignalStrength   uint16
	Jiffies          uint32
	OutputBufSize    uint32
	OutputBufFull    uint32
	ElapsedSeconds   uint32
	Voltage          uint16
	ElapsedMillis    uint32
	ServerTimestamp  uint32
	ErrorCode        uint16
}

// ReadServerFrame reads a single big-endian uint16 length-prefixed SlimProto frame from the server.
func ReadServerFrame(r io.Reader) (ServerFrame, error) {
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return ServerFrame{}, err
	}
	n := int(binary.BigEndian.Uint16(lenBuf[:]))
	if n < 4 {
		return ServerFrame{}, fmt.Errorf("slimproto short frame len=%d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return ServerFrame{}, err
	}
	return ServerFrame{
		Opcode:  string(body[:4]),
		Payload: body[4:],
	}, nil
}

// WriteClientFrame writes a client->server SlimProto message (4-byte opcode + uint32 BE length + payload).
func WriteClientFrame(w io.Writer, opcode string, payload []byte) error {
	if len(opcode) != 4 {
		return fmt.Errorf("invalid slimproto opcode %q", opcode)
	}
	var hdr [8]byte
	copy(hdr[0:4], opcode)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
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

// BuildHELOPayload constructs the SlimProto HELO payload advertising sdm-ctl capabilities.
func BuildHELOPayload(mac [6]byte, uuid [16]byte, friendlyName string, maxSampleRate int, supportsDSD bool) []byte {
	if maxSampleRate <= 0 {
		maxSampleRate = 192000
	}
	// Advertise lossless formats our direct ALSA engine decodes natively in pure Go.
	codecs := []string{"flc", "wav", "aif", "pcm"}
	if supportsDSD {
		codecs = append(codecs, "dsf", "dff")
	}

	caps := []string{
		"Model=squeezelite",
		"ModelName=" + sanitizeCapValue(friendlyName),
		"AccuratePlayPoints=1",
		"HasDigitalOut=1",
		"HasPreAmp=0",
		"HasDisableDac=0",
		fmt.Sprintf("MaxSampleRate=%d", maxSampleRate),
	}
	if supportsDSD {
		caps = append(caps, "CanDSD=1")
	}
	caps = append(caps, codecs...)
	capStr := strings.Join(caps, ",")

	// Fixed HELO body before capabilities = 1+1+6+16+2+8+2 = 36 bytes.
	buf := make([]byte, 36+len(capStr))
	buf[0] = DeviceIDSqueezelite
	buf[1] = 0 // revision
	copy(buf[2:8], mac[:])
	copy(buf[8:24], uuid[:])
	binary.BigEndian.PutUint16(buf[24:26], 0) // wlan_channellist
	// bytes_received_H / L = 0 (bytes 26..34)
	buf[34] = 'E'
	buf[35] = 'N'
	copy(buf[36:], capStr)
	return buf
}

func sanitizeCapValue(s string) string {
	s = strings.ReplaceAll(s, ",", " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return "sdm-ctl"
	}
	return s
}

// BuildSTATPayload serializes a 53-byte SlimProto STAT payload.
func BuildSTATPayload(st StatPayload) []byte {
	buf := make([]byte, 53)
	copy(buf[0:4], st.Event[:])
	buf[4] = st.NumCRLF
	buf[5] = st.MASInit
	buf[6] = st.MASMode
	binary.BigEndian.PutUint32(buf[7:11], st.StreamBufSize)
	binary.BigEndian.PutUint32(buf[11:15], st.StreamBufFull)
	binary.BigEndian.PutUint32(buf[15:19], uint32(st.BytesReceived>>32))
	binary.BigEndian.PutUint32(buf[19:23], uint32(st.BytesReceived&0xFFFFFFFF))
	binary.BigEndian.PutUint16(buf[23:25], st.SignalStrength)
	binary.BigEndian.PutUint32(buf[25:29], st.Jiffies)
	binary.BigEndian.PutUint32(buf[29:33], st.OutputBufSize)
	binary.BigEndian.PutUint32(buf[33:37], st.OutputBufFull)
	binary.BigEndian.PutUint32(buf[37:41], st.ElapsedSeconds)
	binary.BigEndian.PutUint16(buf[41:43], st.Voltage)
	binary.BigEndian.PutUint32(buf[43:47], st.ElapsedMillis)
	binary.BigEndian.PutUint32(buf[47:51], st.ServerTimestamp)
	binary.BigEndian.PutUint16(buf[51:53], st.ErrorCode)
	return buf
}

// ParseStrmCommand decodes a server->client "strm" payload.
func ParseStrmCommand(p []byte) (StrmCommand, error) {
	if len(p) < 24 {
		return StrmCommand{}, fmt.Errorf("slimproto strm payload too short: %d", len(p))
	}
	cmd := StrmCommand{
		Command:          p[0],
		Autostart:        p[1],
		Format:           p[2],
		PCMSampleSize:    p[3],
		PCMSampleRate:    p[4],
		PCMChannels:      p[5],
		PCMEndianness:    p[6],
		Threshold:        p[7],
		SPDIFEnable:      p[8],
		TransitionPeriod: p[9],
		TransitionType:   p[10],
		Flags:            p[11],
		OutputThreshold:  p[12],
		Slaves:           p[13],
		ReplayGain:       binary.BigEndian.Uint32(p[14:18]),
		ServerPort:       binary.BigEndian.Uint16(p[18:20]),
		ServerIP:         net.IPv4(p[20], p[21], p[22], p[23]),
	}
	if len(p) > 24 {
		cmd.RequestString = string(p[24:])
	}
	return cmd, nil
}

// ParseAudgCommand decodes a server->client "audg" payload.
func ParseAudgCommand(p []byte) (AudgCommand, error) {
	if len(p) < 18 {
		return AudgCommand{}, fmt.Errorf("slimproto audg payload too short: %d", len(p))
	}
	cmd := AudgCommand{
		OldGainL: binary.BigEndian.Uint32(p[0:4]),
		OldGainR: binary.BigEndian.Uint32(p[4:8]),
		Adjust:   p[8],
		Preamp:   p[9],
		GainL:    binary.BigEndian.Uint32(p[10:14]),
		GainR:    binary.BigEndian.Uint32(p[14:18]),
	}
	if len(p) >= 22 {
		cmd.SeqNo = binary.BigEndian.Uint32(p[18:22])
	}
	return cmd, nil
}

// DecodePCMParams maps SlimProto single-byte PCM codes to concrete audio parameters.
// Returns isRaw=false when parameters are marked '?' (meaning a container header such as WAV/AIFF follows).
func DecodePCMParams(cmd StrmCommand) (bitDepth, sampleRate, channels int, bigEndian bool, isRaw bool) {
	if cmd.PCMSampleSize == '?' || cmd.PCMSampleRate == '?' || cmd.PCMChannels == '?' {
		return 0, 0, 0, false, false
	}
	switch cmd.PCMSampleSize {
	case '0':
		bitDepth = 8
	case '1':
		bitDepth = 16
	case '2':
		bitDepth = 24
	case '3':
		bitDepth = 32
	default:
		return 0, 0, 0, false, false
	}
	switch cmd.PCMSampleRate {
	case '0':
		sampleRate = 11025
	case '1':
		sampleRate = 22050
	case '2':
		sampleRate = 32000
	case '3':
		sampleRate = 44100
	case '4':
		sampleRate = 48000
	case '5':
		sampleRate = 8000
	case '6':
		sampleRate = 12000
	case '7':
		sampleRate = 16000
	case '8':
		sampleRate = 24000
	case '9':
		sampleRate = 96000
	case ':':
		sampleRate = 88200
	case ';':
		sampleRate = 176400
	case '<':
		sampleRate = 192000
	case '=':
		sampleRate = 352800
	case '>':
		sampleRate = 384000
	default:
		return 0, 0, 0, false, false
	}
	switch cmd.PCMChannels {
	case '1':
		channels = 1
	case '2':
		channels = 2
	default:
		return 0, 0, 0, false, false
	}
	bigEndian = cmd.PCMEndianness == '0'
	return bitDepth, sampleRate, channels, bigEndian, true
}

// DiscoveredServer describes a SlimProto server (Music Assistant / Lyrion LMS) found via UDP broadcast.
type DiscoveredServer struct {
	Host string
	Port int
	Name string
}

// DiscoverServer broadcasts a SlimProto UDP discovery probe on port 3483 and returns the first responding server.
func DiscoverServer(ctx context.Context, timeout time.Duration) (DiscoveredServer, bool) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return DiscoveredServer{}, false
	}
	defer conn.Close()

	// Standard Squeezelite/SlimProto TLV discovery request asking for NAME and JSON port.
	probe := []byte("eIPAD\x00NAME\x00JSON\x00")
	targets := broadcastTargets()
	for _, dst := range targets {
		_, _ = conn.WriteToUDP(probe, &net.UDPAddr{IP: dst, Port: DefaultPort})
	}

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)

	buf := make([]byte, 1024)
	n, src, err := conn.ReadFromUDP(buf)
	if err != nil || n < 1 || buf[0] != 'E' {
		return DiscoveredServer{}, false
	}

	name := parseDiscoveryName(buf[1:n])
	if name == "" {
		name = src.IP.String()
	}
	return DiscoveredServer{
		Host: src.IP.String(),
		Port: DefaultPort,
		Name: name,
	}, true
}

func parseDiscoveryName(tlv []byte) string {
	for len(tlv) >= 5 {
		tag := string(tlv[:4])
		l := int(tlv[4])
		tlv = tlv[5:]
		if l > len(tlv) {
			break
		}
		val := string(tlv[:l])
		tlv = tlv[l:]
		if tag == "NAME" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func broadcastTargets() []net.IP {
	ips := []net.IP{net.IPv4bcast}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || len(ipNet.Mask) != 4 {
				continue
			}
			bcast := net.IPv4(
				v4[0]|^ipNet.Mask[0],
				v4[1]|^ipNet.Mask[1],
				v4[2]|^ipNet.Mask[2],
				v4[3]|^ipNet.Mask[3],
			)
			ips = append(ips, bcast)
		}
	}
	return ips
}

// readHTTPResponseHead reads HTTP response status + headers up to \r\n\r\n, returning raw header bytes,
// parsed content-type, and content-length while leaving br positioned at the start of the audio body.
func readHTTPResponseHead(br *bufio.Reader) (rawHead []byte, contentType string, contentLen int64, err error) {
	contentLen = -1
	var buf bytes.Buffer
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return nil, "", -1, err
		}
		buf.Write(line)
		trimmed := strings.TrimRight(string(line), "\r\n")
		if trimmed == "" {
			break
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "content-type:") {
			contentType = strings.TrimSpace(trimmed[len("content-type:"):])
		} else if strings.HasPrefix(lower, "content-length:") {
			var cl int64
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(trimmed[len("content-length:"):]), "%d", &cl); scanErr == nil {
				contentLen = cl
			}
		}
		if buf.Len() > 32*1024 {
			return nil, "", -1, fmt.Errorf("HTTP response headers too large")
		}
	}
	return buf.Bytes(), contentType, contentLen, nil
}
