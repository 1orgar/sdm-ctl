package sdmlink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// ComplianceCheck reports the pass/fail result of a single RFC conformance check.
type ComplianceCheck struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Passed   bool    `json:"passed"`
	Duration float64 `json:"duration_ms"`
	Detail   string  `json:"detail"`
}

// RunComplianceSuite executes an automated 7-stage protocol conformance audit against an SDM-Link v1 receiver.
// All test audio frames contain pure digital silence (0x00 S32_LE) so running against a live DAC produces zero speaker noise.
func RunComplianceSuite(ctx context.Context, targetAddr string) ([]ComplianceCheck, error) {
	if strings.TrimSpace(targetAddr) == "" || strings.EqualFold(targetAddr, "auto") {
		eps, err := DiscoverSSDP(ctx, 1500*time.Millisecond)
		if err != nil {
			return nil, fmt.Errorf("SSDP discovery failed: %w", err)
		}
		if len(eps) == 0 {
			return nil, errors.New("no SDM-Link endpoints discovered via UPnP SSDP")
		}
		targetAddr = eps[0].Addr()
	}

	host, _, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid target address %q: %w", targetAddr, err)
	}

	var results []ComplianceCheck
	record := func(id, name string, start time.Time, passed bool, detail string) {
		results = append(results, ComplianceCheck{
			ID:       id,
			Name:     name,
			Passed:   passed,
			Duration: float64(time.Since(start).Microseconds()) / 1000.0,
			Detail:   detail,
		})
	}

	// [1/7] Reject unknown wire format gracefully with AckRejected (0x0004)
	t1 := time.Now()
	{
		c1, dialErr := net.DialTimeout("tcp", targetAddr, 5*time.Second)
		if dialErr != nil {
			record("1-reject", "Invalid Format Rejection (AckRejected)", t1, false, dialErr.Error())
			return results, dialErr
		}
		_ = c1.SetDeadline(time.Now().Add(3 * time.Second))
		_ = WriteSessionHeader(c1, SessionHeader{
			Version:      ProtoVersion,
			Flags:        FlagUDPIso,
			Format:       0x00FF, // reserved/invalid format
			Channels:     2,
			SampleRate:   48000,
			PeriodFrames: 168,
			StreamName:   "rfc-compliance-invalid",
		})
		ack, ackErr := ReadAck(c1)
		_ = c1.Close()
		if ackErr != nil || (ack.StatusFlags&AckRejected) == 0 {
			record("1-reject", "Invalid Format Rejection (AckRejected)", t1, false, fmt.Sprintf("expected AckRejected, got %+v err=%v", ack, ackErr))
		} else {
			record("1-reject", "Invalid Format Rejection (AckRejected)", t1, true, "receiver returned SACK with AckRejected (0x0004)")
		}
	}

	// Open persistent control connection for checks [2..7].
	ctrlConn, err := net.DialTimeout("tcp", targetAddr, 5*time.Second)
	if err != nil {
		return results, err
	}
	defer ctrlConn.Close()
	if tc, ok := ctrlConn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	// [2/7] Isochronous UDP Handshake Negotiation
	t2 := time.Now()
	_ = ctrlConn.SetDeadline(time.Now().Add(4 * time.Second))
	if err := WriteSessionHeader(ctrlConn, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagCRC32 | FlagUDPIso | FlagClockHold,
		Format:       WireFmtS32LE,
		Channels:     2,
		SampleRate:   48000,
		PeriodFrames: 168,
		ClockHoldMs:  2000,
		StreamName:   "rfc-compliance-48k",
	}); err != nil {
		record("2-handshake", "Isochronous UDP Handshake (AckUDPIso)", t2, false, err.Error())
		return results, err
	}
	hsAck, err := ReadAck(ctrlConn)
	if err != nil || (hsAck.StatusFlags&(AckOK|AckUDPIso)) != (AckOK|AckUDPIso) {
		record("2-handshake", "Isochronous UDP Handshake (AckUDPIso)", t2, false, fmt.Sprintf("ack=%+v err=%v", hsAck, err))
		return results, errors.New("UDP-ISO handshake failed")
	}
	sessID, udpPort := DecodeHandshakeUDP(hsAck.AckSeq)
	if sessID == 0 || udpPort == 0 {
		record("2-handshake", "Isochronous UDP Handshake (AckUDPIso)", t2, false, "zero SessionID or ServerUDPPort")
		return results, errors.New("invalid SessionID/UDPPort")
	}
	record("2-handshake", "Isochronous UDP Handshake (AckUDPIso)", t2, true, fmt.Sprintf("SessionID=%d UDPPort=%d", sessID, udpPort))

	raddr, _ := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(int(udpPort))))
	udpConn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return results, err
	}
	defer udpConn.Close()

	silentFrame := make([]byte, DefaultUDPPayload) // 1344 bytes of silent S32_LE

	// [3/7] MTU-Locked Streaming & 20 Hz SACK Beacon Reception
	t3 := time.Now()
	for seq := uint32(1); seq <= 12; seq++ {
		wire := EncodeUDPPacket(nil, UDPPacketHeader{SessionID: sessID, Seq: seq}, silentFrame, true)
		_, _ = udpConn.Write(wire)
	}
	_ = ctrlConn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	gotBeacon := false
	for !gotBeacon {
		a, rErr := ReadAck(ctrlConn)
		if rErr != nil {
			break
		}
		if (a.StatusFlags&AckNACK) == 0 && (a.StatusFlags&AckOK) != 0 {
			gotBeacon = true
			record("3-beacon", "MTU-Locked Stream & 20 Hz SACK Beacon", t3, true, fmt.Sprintf("AckSeq=%d Fill=%d‰", a.AckSeq, a.BufferFillPermille))
		}
	}
	if !gotBeacon {
		record("3-beacon", "MTU-Locked Stream & 20 Hz SACK Beacon", t3, false, "no periodic SACK beacon within 300ms")
	}

	// [4/7] Selective NACK ARQ on Simulated Packet Loss (omit Seq=13, send 14..17)
	t4 := time.Now()
	for _, seq := range []uint32{15, 14, 16, 17} {
		wire := EncodeUDPPacket(nil, UDPPacketHeader{SessionID: sessID, Seq: seq}, silentFrame, true)
		_, _ = udpConn.Write(wire)
	}
	_ = ctrlConn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	gotNack := false
	for !gotNack {
		a, rErr := ReadAck(ctrlConn)
		if rErr != nil {
			break
		}
		if (a.StatusFlags&AckNACK) != 0 && a.AckSeq == 13 {
			gotNack = true
			// Retransmit missing Seq=13
			wire := EncodeUDPPacket(nil, UDPPacketHeader{SessionID: sessID, Seq: 13, Flags: UDPFlagRetransmit}, silentFrame, true)
			_, _ = udpConn.Write(wire)
			record("4-arq-nack", "Out-of-Order Reorder & Selective NACK ARQ", t4, true, fmt.Sprintf("NACK requested Seq=%d Count=%d", a.AckSeq, a.BufferFillPermille))
		}
	}
	if !gotNack {
		record("4-arq-nack", "Out-of-Order Reorder & Selective NACK ARQ", t4, false, "did not receive AckNACK for omitted Seq=13")
	}

	// Helper to drain any queued SACK/NACK frames before synchronous SDMR handshake response.
	readNextHandshake := func() (AckPacket, error) {
		_ = ctrlConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		for {
			a, rErr := ReadAck(ctrlConn)
			if rErr != nil {
				return AckPacket{}, rErr
			}
			// Handshake SACK in UDP-ISO mode has BufferFillPermille == 0 and StatusFlags & AckNACK == 0
			// with high 16 bits carrying a newly rotated SessionID != old sessID.
			newID, newPort := DecodeHandshakeUDP(a.AckSeq)
			if (a.StatusFlags&AckNACK) == 0 && (a.StatusFlags&AckUDPIso) != 0 && newID != 0 && newID != sessID && newPort != 0 {
				return a, nil
			}
		}
	}

	// [5/7] In-Band Same-Rate Reconfiguration ("SDMR") -> Expect AckGapless (0x0020)
	t5 := time.Now()
	_ = ctrlConn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = WriteControlPacket(ctrlConn, 18, CtrlMagicReconfig)
	_ = WriteSessionHeader(ctrlConn, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagCRC32 | FlagUDPIso | FlagClockHold,
		Format:       WireFmtS32LE,
		Channels:     2,
		SampleRate:   48000,
		PeriodFrames: 168,
		ClockHoldMs:  2000,
		StreamName:   "rfc-compliance-48k-gapless",
	})
	reAck, err := readNextHandshake()
	if err != nil || (reAck.StatusFlags&AckGapless) == 0 {
		record("5-gapless-sdmr", "In-Band Reconfig (SDMR) & AckGapless", t5, false, fmt.Sprintf("ack=%+v err=%v", reAck, err))
	} else {
		sessID, _ = DecodeHandshakeUDP(reAck.AckSeq)
		record("5-gapless-sdmr", "In-Band Reconfig (SDMR) & AckGapless", t5, true, fmt.Sprintf("AckGapless=true NewSessionID=%d", sessID))
	}

	// [6/7] Clock-Hold ("SDMH") + Multi-Rate Hot-Switch (48 kHz -> 96 kHz)
	t6 := time.Now()
	_ = WriteControlPacket(ctrlConn, 1, CtrlMagicHold)
	time.Sleep(30 * time.Millisecond)
	_ = WriteControlPacket(ctrlConn, 1, CtrlMagicReconfig)
	_ = WriteSessionHeader(ctrlConn, SessionHeader{
		Version:      ProtoVersion,
		Flags:        FlagCRC32 | FlagUDPIso,
		Format:       WireFmtS32LE,
		Channels:     2,
		SampleRate:   96000,
		PeriodFrames: 168,
		StreamName:   "rfc-compliance-96k",
	})
	rateAck, err := readNextHandshake()
	if err != nil {
		record("6-hold-rateswitch", "Clock-Hold (SDMH) & Multi-Rate Hot-Switch", t6, false, err.Error())
	} else {
		sessID, _ = DecodeHandshakeUDP(rateAck.AckSeq)
		for seq := uint32(1); seq <= 8; seq++ {
			wire := EncodeUDPPacket(nil, UDPPacketHeader{SessionID: sessID, Seq: seq}, silentFrame, true)
			_, _ = udpConn.Write(wire)
		}
		record("6-hold-rateswitch", "Clock-Hold (SDMH) & Multi-Rate Hot-Switch", t6, true, fmt.Sprintf("48k->Hold->96k NewSessionID=%d", sessID))
	}

	// [7/7] Graceful Dual EOS & Clean Session Teardown
	t7 := time.Now()
	_, _ = udpConn.Write(EncodeUDPPacket(nil, UDPPacketHeader{SessionID: sessID, Seq: 9, Flags: UDPFlagEOS}, nil, false))
	_ = WriteControlPacket(ctrlConn, 9, CtrlMagicEOS)
	_ = ctrlConn.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
	var drainBuf [32]byte
	closedClean := false
	for {
		_, rErr := ctrlConn.Read(drainBuf[:])
		if rErr != nil {
			var ne net.Error
			if !errors.As(rErr, &ne) || !ne.Timeout() {
				closedClean = true
			}
			break
		}
	}
	if closedClean {
		record("7-dual-eos", "Graceful Dual EOS Teardown", t7, true, "receiver drained ring and closed control socket cleanly")
	} else {
		record("7-dual-eos", "Graceful Dual EOS Teardown", t7, false, "control socket did not close within 600ms after EOS")
	}

	return results, nil
}
