---
title: "SDM-Link: Isochronous Network Transport Protocol for Bit-Exact PCM and 1-Bit Sigma-Delta Modulated (DSD) Audio"
abbrev: "SDM-Link Audio Transport"
docname: draft-sholokhov-sdmlink-00
category: info
submissiontype: independent
ipr: trust200902
consensus: false
v: 3
area: Applications and Real-Time
keyword:
  - audio
  - DSD
  - PCM
  - sigma-delta
  - ALSA
  - isochronous
  - UDP

author:
  - ins: K. Sholokhov
    name: Kirill Sholokhov
    org: SDM Lab
    email: kirill@sdm-lab.org
    uri: https://sdm-lab.org/

normative:
  RFC2119:
  RFC6335:
  RFC8085:
  RFC8174:

informative:
  RFC3246:
  RFC6762:
  RFC6763:
  RFC8792:

--- abstract

This document specifies SDM-Link (version 1), a lightweight application-layer
network transport protocol for streaming pre-decoded Linear Pulse-Code
Modulation (PCM) and raw 1-bit Sigma-Delta Modulated / Direct Stream Digital
(DSD) audio frames from a compute host to a dedicated network-attached digital
audio endpoint.

Unlike network-clocked studio audio protocols that require Precision Time
Protocol (PTP) synchronization or Asynchronous Sample Rate Conversion (ASRC),
SDM-Link treats the asynchronous local oscillator of the receiving Digital-to-
Analog Converter (DAC) as the sole master clock. SDM-Link combines a persistent
TCP control channel -- used for session negotiation, 20 Hz buffer-fill telemetry
beacons (SACK) driving a smooth Proportional-Integral PLL pacer, selective
Automatic Repeat Request (NACK), in-band gapless stream reconfiguration
("SDMR"), zero-DC DAC clock retention ("SDMH"), and optional end-to-end bit-
exact DMA stream verification ("SDMV") -- with an unfragmented, MTU-locked
Isochronous UDP data plane (1360 octets per datagram) tagged with DSCP EF
(0xB8) and compatible with hardware NIC launch-time scheduling (IEEE 802.1Qbv /
Linux SO_TXTIME).

--- middle

# Introduction {#intro}

High-resolution digital audio playback chains frequently separate computationally
intensive digital signal processing -- such as high-order oversampling, room
convolution, and multibit or 1-bit Sigma-Delta Modulation (SDM) -- from the
low-power, electrically quiet network endpoint directly attached to an external
Digital-to-Analog Converter (DAC).

Existing network audio protocols present practical trade-offs for asynchronous
USB Audio Class 2 (UAC2) and I2S DAC endpoints:

* Studio AoIP protocols (such as AES67) slave the receiver to a network PTP
  clock. Because consumer and reference Hi-Fi USB DACs clock data asynchronously
  from an internal low-phase-noise crystal oscillator without an external word-
  clock input, slaving to a network clock forces lossy software ASRC or periodic
  buffer slips.
* Pure HTTP/TCP pull protocols require the low-power endpoint to parse media
  containers and execute bursty TCP window transfers, generating irregular CPU
  and NIC interrupt spikes adjacent to the DAC.
* Proprietary audiophile transport protocols lack public specifications, cross-
  subnet discovery, or selective packet-loss recovery.

SDM-Link addresses these limitations through four architectural principles:

1. **DAC-Asynchronous Master Clocking:** The DAC's hardware oscillator governs
   frame consumption. The endpoint reports hardware ring-buffer occupancy in
   permille (`0..1000`) via a low-rate `20 Hz` control beacon (`SACK`), allowing
   the sender to steer its nanosecond packet pacer smoothly around a `650`
   permille (`65%`) target without resampling.
2. **MTU-Locked Isochronous UDP Data Plane:** Audio frames travel in `1360`-octet
   UDP datagrams (`16`-octet header plus `1344`-octet frame-aligned payload),
   preventing IPv4/IPv6 fragmentation while dividing evenly across standard
   multi-channel 16-, 24-, and 32-bit PCM and Native DSD frame widths.
3. **Out-of-Band Selective ARQ & Circuit Breaking:** A persistent `TCP_NODELAY`
   control connection carries instant selective retransmit requests (`AckNACK`)
   and enforces a <bcp14>REQUIRED</bcp14> UDP circuit breaker per {{RFC8085}}.
4. **Seamless In-Band Lifecycle:** Format transitions, true gapless track
   boundaries (`"SDMR"`), and clickless zero-DC DAC PLL retention (`"SDMH"`)
   execute in-band without tearing down transport sockets.

# Conventions and Definitions {#conventions}

{::boilerplate bcp14-tagged}

All multi-octet integer fields in SDM-Link protocol headers (`SessionHeader`,
`UDPPacketHeader`, `PacketHeader`, and `AckPacket`) <bcp14>MUST</bcp14> be
encoded in network byte order (Big-Endian). Audio sample payloads within data
packets follow the explicit endianness defined by the negotiated `Format` code.

# Endpoint Discovery {#discovery}

An SDM-Link receiver listens on a TCP control port (default `49153`) and a UDP
data port (default `49153`, or dynamically assigned during the TCP handshake).
Endpoints <bcp14>SHOULD</bcp14> advertise availability via DNS-Based Service
Discovery {{RFC6763}} over Multicast DNS {{RFC6762}} and/or Simple Service
Discovery Protocol (SSDP).

## DNS-SD / mDNS Advertisement

When mDNS/DNS-SD is enabled, the receiver <bcp14>SHOULD</bcp14> register the
service type `_sdmlink._tcp` in the Multicast DNS `local` domain {{RFC6762}}
pointing to its TCP control port with the following TXT record keys:

* `proto=sdmlink-v1`: Protocol identifier and major version.
* `udp=iso`: Indicates support for the Isochronous UDP data plane.
* `mtu=1360`: Recommended UDP datagram size in octets.
* `features=reconfig,clock-hold,txtime,stream-crc`: Comma-separated optional capabilities.
* `dsd=<N>`: Maximum supported Native DSD multiplier (e.g., `512`, or `0` if PCM-only).
* `pcm=<Hz>`: Maximum supported PCM sample rate in Hz (e.g., `768000`).

## SSDP Cross-Subnet Discovery

To support discovery across routed VLANs equipped with SSDP multicast relays
and on hosts without mDNS responders, an endpoint running a UPnP MediaRenderer <bcp14>MAY</bcp14>
advertise the search target `ST` / `NT` (e.g.,
`urn:sdm-lab-org:service:SDMLink:1` or `urn:sdm-lab:service:SDMLink:1`) and
attach the `X-SDM-LINK` extension header to SSDP `200 OK` and `NOTIFY ssdp:alive`
messages (folded below for display per {{RFC8792}}):

~~~
============== NOTE: '\' line wrapping per RFC 8792 ==============

X-SDM-LINK: v1;port=49153;udp_port=49153;transport=udp-iso,tcp;\
  mtu=1360;dsd=512;pcm=768000;\
  features=reconfig,clock-hold,txtime,stream-crc;\
  formats=s16_le,s24_3le,s32_le,dsd_u32_be,dsd_u32_le
X-SDM-LINK-NAME: SDM Audio Transport
~~~

Discovering clients <bcp14>SHOULD</bcp14> extract the endpoint IP address from
the `LOCATION` URI host component (falling back to the UDP source address) so
discovery remains accurate behind Layer-3 SSDP proxies.

# Wire Protocol Specification {#wire}

## SessionHeader (TCP Control, Sender to Receiver)

Upon establishing a TCP control connection (or immediately following an in-band
`"SDMR"` reconfigure marker), the sender <bcp14>MUST</bcp14> transmit a `32`-octet
fixed `SessionHeader` followed by `NameLen` UTF-8 octets:

~~~
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                        Magic ("SDML")                         |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|    Version    |     Flags     |            Format             |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|           Channels            |          SampleRate           |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+                               +
|                               |         PeriodFrames          |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|         PeriodFrames          |          ClockHoldMs          |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                                                               |
+                       Reserved (10 octets)                    +
|                               |            NameLen            |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                     StreamName (0..256 octets)              ...
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
~~~

Fields:

* `Magic` (32 bits): ASCII `"SDML"` (`0x53444D4C`). Receivers <bcp14>MUST</bcp14>
  close the connection immediately if `Magic` does not match.
* `Version` (8 bits): Protocol version, <bcp14>MUST</bcp14> be `1` (`0x01`).
* `Flags` (8 bits): Bitmask of session options:
  * `0x01` (`FlagDSD`): Stream carries 1-bit Native DSD frames.
  * `0x02` (`FlagDoP`): Stream carries DSD-over-PCM (`0x05`/`0xFA` markers) in `S32_LE`.
  * `0x04` (`FlagCRC32`): Data packets carry an IEEE 802.3 CRC-32 checksum.
  * `0x08` (`FlagUDPIso`): Requests the Isochronous UDP data plane (Mode A).
  * `0x10` (`FlagClockHold`): Requests zero-DC DAC clock retention during pauses.
  * `0x20` (`FlagStreamCRC`): Negotiates optional end-to-end `StreamCRC32`
    verification against the receiver's hardware DMA audio sink via `"SDMV"`.
  * Bits `6..7`: Reserved, <bcp14>MUST</bcp14> be zero.
* `Format` (16 bits): Wire sample encoding:
  * `0` (`WireFmtS16LE`): Signed 16-bit Little-Endian PCM (`2` octets/sample).
  * `1` (`WireFmtS24_3LE`): Packed signed 24-bit Little-Endian PCM (`3` octets/sample).
  * `2` (`WireFmtS32LE`): Signed 32-bit Little-Endian PCM (`4` octets/sample; 24-bit audio left-shifted by 8 bits).
  * `3` (`WireFmtDSDU32BE`): 32-bit Big-Endian Native DSD container (`4` octets = 32 1-bit samples/channel).
  * `4` (`WireFmtDSDU32LE`): 32-bit Little-Endian Native DSD container (`4` octets = 32 1-bit samples/channel).
* `Channels` (16 bits): Channel count (`1..8`).
* `SampleRate` (32 bits): Hardware frame rate in Hz. For PCM, this equals the
  audio sampling rate (e.g., `44100`..`768000`). For Native DSD (`Format` 3 or 4),
  this <bcp14>MUST</bcp14> equal `DSD_Bit_Rate / 32` (e.g., `88200` for DSD64,
  `705600` for DSD512).
* `PeriodFrames` (32 bits): Nominal frames per packet (e.g., `168` for 2-channel
  32-bit Isochronous UDP).
* `ClockHoldMs` (16 bits): Maximum duration in milliseconds to hold the DAC
  clock with zero-DC silence when `FlagClockHold` is set (`0` selects the
  receiver default of `5000` ms).
* `Reserved` (80 bits): <bcp14>MUST</bcp14> be set to zero by senders and
  ignored by receivers.
* `NameLen` (16 bits): Length of `StreamName` in octets (`0..256`; receivers
  <bcp14>MUST</bcp14> reject values exceeding `512`).
* `StreamName` (`NameLen` octets): UTF-8 display label (not NUL-terminated).

## Audio Frame Interleaving and Native DSD Bit Ordering

Audio payloads <bcp14>MUST</bcp14> contain an integer number of channel-
interleaved frames (`PayloadLen % (BytesPerSample * Channels) == 0`).

For `WireFmtDSDU32BE` (`3`), each channel slot within a frame consists of four
consecutive octets `(B0, B1, B2, B3)` in temporal playback order (`B0` earliest,
`B3` latest). Within each octet, the Most Significant Bit (`MSB`, bit 7) <bcp14>MUST</bcp14>
be rendered first in time, matching the SACD / DSDIFF bit
convention. For `WireFmtDSDU32LE` (`4`), the four octets per channel are ordered
`(B3, B2, B1, B0)` while retaining `MSB`-first bit order within each octet.

When synthesizing Native DSD silence (such as during `Clock-Hold` or packet-loss
concealment), implementations <bcp14>MUST</bcp14> emit the balanced zero-DC bit
pattern `0x69` (`01101001b`) and <bcp14>MUST NOT</bcp14> emit `0x00` or `0xFF`,
which induce DC offset transients in analog output stages.

## UDPPacketHeader (Mode A Data Plane, Sender to Receiver)

In Isochronous UDP mode, each audio datagram begins with a `16`-octet header:

~~~
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|          Magic ("SU")         |           SessionID           |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                              Seq                              |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|          PayloadLen           |             Flags             |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                             CRC32                             |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                    Audio Payload (0..1440 octets)           ...
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
~~~

* `Magic` (16 bits): ASCII `"SU"` (`0x5355`).
* `SessionID` (16 bits): Non-zero session token assigned by the receiver in the
  handshake `AckPacket`. Receivers <bcp14>MUST</bcp14> silently discard UDP
  datagrams whose `SessionID` does not match the active segment.
* `Seq` (32 bits): Monotonically increasing sequence number starting at `1` for
  each segment.
* `PayloadLen` (16 bits): Octet length of the audio payload (`0..1440`). The
  recommended default is `1344` octets (`1360`-octet UDP payload), which divides
  evenly by `4, 6, 8, 12, 16, 24, 32, and 48`-octet frame sizes while remaining
  below standard IPv4 (`1472`), IPv6 (`1452`), PPPoE (`1464`), and WireGuard
  (`1420`) unfragmented UDP payload limits.
* `Flags` (16 bits):
  * `0x0001` (`UDPFlagRetransmit`): Datagram is a selective ARQ retransmission.
  * `0x0002` (`UDPFlagEOS`): End-of-segment marker (`PayloadLen == 0`).
* `CRC32` (32 bits): IEEE 802.3 CRC-32 (`0xEDB88320`) computed over the audio
  payload when `FlagCRC32` was negotiated, otherwise `0`.

## PacketHeader and In-Band Control Markers (TCP, Sender to Receiver)

On the TCP socket, `12`-octet `PacketHeader` frames carry either TCP audio chunks
(in Mode B, `PayloadLen > 0`) or zero-length in-band lifecycle commands
(`PayloadLen == 0`, valid in both Mode A and Mode B):

~~~
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                              Seq                              |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                          PayloadLen                           |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                     CRC32 / ControlOpcode                     |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
~~~

When `PayloadLen == 0`, the `32`-bit `CRC32` field encodes the `ControlOpcode`:

* `0x00000000` (`CtrlMagicEOS`): Graceful end of session. The receiver drains
  any buffered UDP packets up to `Seq - 1`, closes the audio sink, and closes
  the TCP connection.
* `0x53444D52` (`CtrlMagicReconfig`, ASCII `"SDMR"`): In-band stream
  reconfiguration. Immediately followed on the TCP stream by a new
  `SessionHeader`. If `Format`, `Channels`, and `SampleRate` match the currently
  open hardware sink, the receiver <bcp14>SHOULD</bcp14> retain the open hardware
  stream without interruption (true gapless) and set `AckGapless` (`0x0020`) in
  the resulting handshake `AckPacket`.
* `0x53444D48` (`CtrlMagicHold`, ASCII `"SDMH"`): Enter `Clock-Hold` pause. The
  receiver drains queued audio and feeds zero-DC silence (`0x69` for DSD, `0x00`
  for PCM) to keep the DAC PLL locked until `ClockHoldMs` elapses or subsequent
  audio / `"SDMR"` / `EOS` arrives.
* `0x53444D56` (`CtrlMagicVerify`, ASCII `"SDMV"`): End-to-end bit-exact stream
  verification barrier. Immediately followed on the TCP control stream by `4`
  octets carrying the Big-Endian IEEE 802.3 `StreamCRC32` computed by the sender
  across all pre-network audio frames of the segment (`1..Seq - 1`). Upon
  draining all segment frames into the hardware audio DMA buffer, a receiver
  that advertised `AckStreamCRC` (`0x0040`) compares `StreamCRC32` against its
  cumulative hardware DMA CRC-32 (requiring zero packet-loss substitutions) and
  replies with an `AckPacket` setting `AckVerified` (`0x0080`), `AckSeq =
  ReceiverDMACRC32`, and `BufferFillPermille = 1` on a bit-exact match (`0` on
  mismatch).

## AckPacket (TCP Control, Receiver to Sender)

The receiver sends `12`-octet `AckPacket` frames over the TCP control connection:

~~~
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                        Magic ("SACK")                         |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                            AckSeq                             |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|      BufferFillPermille       |          StatusFlags          |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
~~~

* `Magic` (32 bits): ASCII `"SACK"` (`0x5341434B`).
* `StatusFlags` (16 bits):
  * `0x0001` (`AckOK`): Session accepted / stream healthy.
  * `0x0002` (`AckXRUN`): Hardware buffer underrun detected.
  * `0x0004` (`AckRejected`): Session rejected; receiver closes connection.
  * `0x0008` (`AckUDPIso`): Isochronous UDP mode active. On handshake,
    `AckSeq = (uint32(SessionID) << 16) | uint32(ServerUDPPort)`.
  * `0x0010` (`AckNACK`): Selective retransmit request for missing UDP sequence
    range `AckSeq .. (AckSeq + BufferFillPermille - 1)`.
  * `0x0020` (`AckGapless`): Confirms `"SDMR"` reused the open hardware sink
    without clock interruption.
  * `0x0040` (`AckStreamCRC`): Handshake confirmation that the receiver tracks
    hardware DMA CRC-32 and supports `"SDMV"` verification.
  * `0x0080` (`AckVerified`): Response to `"SDMV"`, reporting `AckSeq =
    ReceiverDMACRC32` and `BufferFillPermille = 1` when `StreamCRC32` matches
    the exact frames delivered to hardware DMA with zero substitutions.

# Pacing, Network QoS, and Selective ARQ {#pacing}

In Mode A, the receiver emits a periodic `SACK` beacon every `50` ms (`20 Hz`)
reporting `BufferFillPermille` (`0..1000`). Senders compute the nominal packet
interval `T_nom = PacketFrames / SampleRate` and <bcp14>SHOULD</bcp14> steer the
inter-packet interval continuously via a Proportional-Integral Phase-Locked Loop
(PI-PLL) centered at `600` permille (`60%` fullness), clamping steady-state
crystal-skew integration (e.g., `+/-1800` ppm) and accumulating sub-nanosecond
fractional residuals across packets so `64`-bit integer timestamp truncation
introduces zero synthetic ppm drift.

Senders and receivers <bcp14>SHOULD</bcp14> mark SDM-Link UDP and TCP sockets
with Differentiated Services Code Point (DSCP) Expedited Forwarding (`EF`, TOS
`0xB8`, {{RFC3246}}) and high local NIC queue priority (e.g., Linux
`SO_PRIORITY = 6`) to minimize queuing jitter across managed switches and
routed VLANs.

To eliminate operating-system timer burstiness at high DSD rates (e.g.,
`238.1` microseconds per datagram at DSD512), Linux senders on NICs supporting
`sch_etf` <bcp14>MAY</bcp14> schedule per-datagram hardware launch timestamps via
`SO_TXTIME` / `SCM_TXTIME`, or employ a hybrid sleep-plus-yield pacer.

Senders <bcp14>SHOULD</bcp14> retain a circular history of at least `256`
transmitted UDP payloads to service `AckNACK` requests. If a missing datagram is
not recovered within `45` ms, the receiver <bcp14>SHOULD</bcp14> substitute one
packet of zero-DC silence (`0x69` for DSD, `0x00` for PCM) to preserve DAC clock
continuity.

# UDP Usage Guidelines and Congestion Control {#udp-guidelines}

SDM-Link is designed for high-capacity local area networks and complies with the
applicable requirements of {{RFC8085}}:

1. **Mandatory Circuit Breaker ({{RFC8085}}, Section 3.1.10):** The UDP data
   stream is strictly coupled to the TCP control connection. If the TCP control
   socket closes or if no `SACK` beacon is received within `3.0` seconds during
   active UDP transmission, the sender <bcp14>MUST</bcp14> immediately cease UDP
   transmission.
2. **Zero IP Fragmentation ({{RFC8085}}, Section 3.2):** Senders
   <bcp14>MUST NOT</bcp14> emit UDP payloads exceeding `1456` octets (`1360`
   octets default), avoiding IP fragmentation on standard `1500`-octet Ethernet.
3. **Payload Integrity ({{RFC8085}}, Section 3.4):** Senders <bcp14>SHOULD</bcp14>
   enable `FlagCRC32` (`0x04`) in addition to standard UDP checksums; receivers
   <bcp14>MUST</bcp14> drop datagrams failing CRC-32 verification.

# Security Considerations {#security}

SDM-Link provides unauthenticated, unencrypted low-latency audio transport
intended solely for trusted Layer-2 LANs or isolated audio VLANs. Endpoints <bcp14>MUST NOT</bcp14>
expose SDM-Link ports directly to the public Internet;
deployments crossing untrusted networks <bcp14>MUST</bcp14> encapsulate traffic
within an authenticated encrypted tunnel such as WireGuard or IPsec.

To prevent off-path UDP injection and reflection/amplification attacks:

* The receiver never transmits UDP packets in response to incoming UDP traffic;
  all `12`-octet `SACK`/`NACK` frames traverse the established 3-way-handshaked
  TCP control socket (zero UDP amplification factor).
* UDP datagrams carrying an unnegotiated `SessionID` are dropped in O(1) prior
  to ring insertion.
* Implementations <bcp14>MUST</bcp14> enforce strict upper bounds on `NameLen`
  (`<= 512` octets), `UDPPacketHeader.PayloadLen` (`<= 1440` octets), and TCP
  `PacketHeader.PayloadLen` (`<= 1048576` octets) to prevent memory-exhaustion
  denial of service.

# IANA Considerations {#iana}

Pursuant to {{RFC6335}}, Section 8.1.1, IANA is requested to register the
following service name in the "Service Name and Transport Protocol Port Number
Registry" without an assigned fixed port number (dynamic port discovery via
DNS-SD SRV and SSDP):

* **Service Name:** `sdmlink`
* **Transport Protocol(s):** `tcp`, `udp`
* **Assignee:** Kirill Sholokhov <kirill@sdm-lab.org>
* **Contact:** SDM Lab <dev@sdm-lab.org>
* **Description:** SDM-Link Isochronous PCM and 1-Bit DSD Audio Transport
* **Reference:** This document
* **Assignment Notes:** TCP provides session control, 20 Hz SACK buffer-fill
  beacons, and selective ARQ NACK signaling; UDP carries MTU-locked isochronous
  audio frames negotiated over the TCP control channel.

--- back

# Reference Implementation and Conformance Suite {#ref-impl}

An open-source, zero-CGO reference receiver, sender, and 7-stage automated
protocol conformance verifier (`sdm-ctl --verify-sdm-link`) are maintained by
SDM Lab at `https://github.com/1orgar/sdm-ctl`.
