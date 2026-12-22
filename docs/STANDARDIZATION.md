# Публикация `SDM-Link v1` в IETF Datatracker, IANA и RFC Editor (ISE)

- **Официальная публикация в IETF Datatracker (`Posted`, Submission `#174381`):** https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/
- **Официальная регистрация в реестре IANA Service Name and Transport Protocol Port Number Registry (RFC 6335, тикет `[IANA #1499563]`, зарегистрировано `2026-12-17`):** https://www.iana.org/assignments/service-names-port-numbers
  ```text
  sdmlink  tcp  SDM-Link Isochronous PCM/DSD Audio  SDM Lab  Kirill Sholokhov  2026-12-17  draft-sholokhov-sdmlink-00  Defined TXT keys: proto, udp, mtu, features, dsd, pcm (draft-sholokhov-sdmlink-00, Section 3.1)
  sdmlink  udp  SDM-Link Isochronous PCM/DSD Audio  SDM Lab  Kirill Sholokhov  2026-12-17  draft-sholokhov-sdmlink-00  Defined TXT keys: proto, udp, mtu, features, dsd, pcm (draft-sholokhov-sdmlink-00, Section 3.1)
  ```
- **IETF HTML Reader:** https://datatracker.ietf.org/doc/html/draft-sholokhov-sdmlink-00
- **Скомпилированные артефакты (`0 errors, 0 flaws` в `idnits 2.17.1`):**
  - [`docs/draft-sholokhov-sdmlink-00.xml`](draft-sholokhov-sdmlink-00.xml) — RFCXML v3 (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.xml`)
  - [`docs/draft-sholokhov-sdmlink-00.txt`](draft-sholokhov-sdmlink-00.txt) — Plain-Text Internet-Draft (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.txt`)
  - [`docs/draft-sholokhov-sdmlink-00.html`](draft-sholokhov-sdmlink-00.html) — IETF RFC HTML (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00`)
  - [`docs/draft-sholokhov-sdmlink-00.pdf`](draft-sholokhov-sdmlink-00.pdf) — IETF RFC PDF (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.pdf`)
  - [`docs/SPEC-LICENSE-OWFa-1.0.md`](SPEC-LICENSE-OWFa-1.0.md) — патентная декларация **OWFa 1.0 + CC-BY 4.0** (`https://sdm-lab.org/ipr/`)

---

## Точное заполнение формы IANA: https://www.iana.org/form/ports-services

Ниже приведены значения **строго по реальным HTML-полям** страницы `https://www.iana.org/form/ports-services` (с учётом жёстких ограничений `maxlength="15"` на `Service Name` и `maxlength="40"` на `Description`, а также всех 11 вопросов `Usage Questions`).

### Блок 1 — `Assignee`
- **Assignee Name** *(Required)*: `SDM Lab`
- **Assignee E-mail** *(Required)*: `dev@sdm-lab.org` *(или `kirill@sdm-lab.org`)*

### Блок 2 — `Contact Person`
- **Contact Name** *(Required)*: `Kirill Sholokhov`
- **Contact E-mail** *(Required)*: `kirill@sdm-lab.org`

### Блок 3 — `Resource Request`
- **Resources required** *(Required, radio)*: выбрать **`Service name only`**
- **Transport Protocols** *(Required, checkboxes)*: отметить **`[x] TCP`** и **`[x] UDP`** *(SCTP и DCCP не отмечать)*
- **Service Code**: **оставить пустым** *(нужен только для DCCP)*
- **Service Name** *(Required, `maxlength="15"`)*: `sdmlink`
- **Desired Port Number**: **оставить пустым** *(порт не запрашивается — используется динамический порт из `49152–65535` через DNS-SD `SRV` и SSDP)*
- **Description** *(Required, **`maxlength="40"` — ровно 34 символа**)*: `SDM-Link Isochronous PCM/DSD Audio`
- **Reference** *(Required, textarea)*:
  ```text
  IETF Internet-Draft draft-sholokhov-sdmlink-00: https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/ (also at https://sdm-lab.org/spec/). SDM-Link v1 streams pre-decoded Linear PCM (16/24/32-bit up to 768 kHz+) and raw 1-bit Native DSD (DSD64-DSD1024) to asynchronous DAC endpoints. Wire sequence: (1) TCP control handshake with 32-octet SessionHeader ("SDML", version=1, flags, format, channels, rate, clock-hold); (2) Receiver 12-octet AckPacket ("SACK") assigning 16-bit SessionID and dynamic UDP port; (3) MTU-locked 1360-octet UDP audio datagrams (16-octet "SU" header + 1344-octet audio frames + CRC-32) paced by 20 Hz TCP SACK buffer-fill beacons (PI-PLL, 0 ASRC) with selective AckNACK ARQ and in-band TCP commands ("SDMR" gapless reconfig, "SDMH" zero-DC clock-hold, "SDMV" end-to-end DMA CRC-32 proof, and EOS).
  ```
- **Defined TXT keys** *(Required for service names only, input)*:
  ```text
  proto, udp, mtu, features, dsd, pcm (https://datatracker.ietf.org/doc/html/draft-sholokhov-sdmlink-00#section-3.1)
  ```

### Блок 4 — `Usage Questions (Required)` (`1` .. `11`)

**1) If broadcast/multicast is used, how and what for?**
```text
The sdmlink protocol itself uses exclusively unicast TCP and unicast UDP between a single sender and a single audio receiver; it sends zero broadcast or multicast traffic on its own service ports. Endpoint discovery uses standard existing DNS-SD over mDNS (RFC 6762 / RFC 6763) or optional UPnP SSDP.
```

**2) If UDP is requested, please explain how traffic is limited, and whether the protocol reacts to congestion.**
```text
Per RFC 8085 Section 3.1.10, UDP transmission is strictly coupled to an active 3-way-handshaked TCP control connection and implements a mandatory 3.0-second circuit breaker: if the TCP socket closes or 20 Hz TCP SACK beacons cease for 3.0 s, the sender MUST immediately halt all UDP transmission. Per RFC 8085 Section 3.2, UDP datagrams are MTU-locked to 1360 octets (max 1456 octets), preventing IPv4/IPv6 fragmentation. Per RFC 8085 Section 3.4, payloads carry an IEEE 802.3 CRC-32 in addition to UDP checksums. Traffic is restricted to local high-capacity Layer-2 audio LANs and smoothly paced via a PI-PLL locked to receiver hardware buffer occupancy (600 permille).
```

**3) If UDP is requested, please indicate whether the service is solely for the discovery of hosts supporting this protocol.**
```text
No. UDP is NOT used for discovery; discovery relies exclusively on standard DNS-SD/mDNS (RFC 6763) and SSDP. The _sdmlink._udp service carries the real-time isochronous audio data plane (pre-decoded Linear PCM and 1-bit Native DSD frames) negotiated over the companion TCP control channel.
```

**4) Please explain how your protocol supports versioning.**
```text
Every session and in-band reconfiguration begins with a 32-octet fixed SessionHeader on the TCP control stream whose byte offset 4 is an explicit 8-bit unsigned Version field (0x01 for v1), alongside an 8-bit capability Flags bitmask and 10 reserved zero octets. Receivers MUST validate Magic ("SDML") and Version before accepting a session and return AckRejected (0x0004) for unsupported versions. DNS-SD TXT records also advertise proto=sdmlink-v1.
```

**5) If your request is for more than one transport, please explain in detail how the protocol differs over each transport.**
```text
SDM-Link uses a coupled dual-transport architecture (Section 4 of draft-sholokhov-sdmlink-00): (a) TCP (_sdmlink._tcp) provides reliable, ordered session negotiation (32-octet SessionHeader "SDML"), in-band gapless stream reconfiguration ("SDMR"), zero-DC DAC clock retention ("SDMH"), end-to-end DMA CRC-32 verification ("SDMV"), 20 Hz receiver buffer-fill pacing beacons (12-octet "SACK"), selective ARQ retransmission requests (AckNACK), and an optional TCP-only audio fallback mode. (b) UDP (_sdmlink._udp) carries the low-jitter, head-of-line-blocking-free isochronous audio data plane (16-octet "SU" header + 1344-octet audio frame payload) on an ephemeral port dynamically assigned in the TCP handshake AckPacket.
```

**6) Please describe how your protocol supports security. Note that new services are expected to support security capabilities and to avoid insecure variants.**
```text
As specified in Section 7 of draft-sholokhov-sdmlink-00, SDM-Link is restricted to trusted local Layer-2 audio LANs and MUST be encapsulated inside an authenticated, encrypted transport tunnel (WireGuard or IPsec) whenever crossing untrusted networks; endpoints MUST NOT expose SDM-Link ports to the public Internet. Off-path UDP reflection/amplification is eliminated by design (the receiver emits zero UDP responses; all 12-octet SACK/NACK frames traverse the 3-way-handshaked TCP socket), UDP packets must match the TCP-negotiated 16-bit SessionID in O(1), and strict upper bounds are enforced on all length fields.
```

**7) Please explain why a unique port assignment is necessary as opposed to a port in range (49152-65535) or existing port.**
```text
Not requesting a port number assignment ("Service name only"). Implementations dynamically bind ports in the ephemeral range (49152-65535, reference default 49153) and advertise the active port via DNS-SD SRV (_sdmlink._tcp / _sdmlink._udp) and SSDP.
```

**8) Please explain the state of development of your protocol.**
```text
Production deployed and publicly documented in IETF Internet-Draft draft-sholokhov-sdmlink-00 (https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/), licensed royalty-free under OWFa 1.0 and CC-BY 4.0, with an open-source MIT reference receiver, sender, and 7-stage automated RFC compliance test suite (https://github.com/1orgar/sdm-ctl).
```

**9) If SCTP is requested, is there an existing TCP and/or UDP service name or port number assignment? If yes, provide the existing service name and port number.**
```text
N/A (SCTP is not requested).
```

**10) What specific SCTP capability is used by the application such that a user who has the choice of both TCP (and/or UDP) and SCTP ports for this application would choose SCTP?**
```text
N/A (SCTP is not requested).
```

**11) Please provide any other information that would be helpful in understanding how this protocol differs from existing assigned services.**
```text
Existing studio AoIP services (e.g., AES67/RTP) slave receivers to a network PTP master clock, forcing lossy software ASRC on asynchronous USB Audio Class 2 (UAC2) and I2S Hi-Fi DACs that lack external word-clock inputs, while HTTP/DLNA pull transports cannot carry raw 1-bit Native DSD frames without container overhead or TCP burst jitter. SDM-Link keeps the DAC's local crystal oscillator as the sole master clock via 20 Hz SACK PI-PLL buffer pacing over MTU-locked isochronous UDP.
```

---

## Запрос ревью на Informational RFC (Independent Submission Stream, RFC 8730)

- **Кому:** `rfc-ise@rfc-editor.org`
- **Тема:** `Independent Submission review request: draft-sholokhov-sdmlink-00 (SDM-Link Audio Transport)`

```text
Dear Independent Submissions Editor,

I would like to request consideration of draft-sholokhov-sdmlink-00
("SDM-Link: Isochronous Network Transport Protocol for Bit-Exact PCM
and 1-Bit Sigma-Delta Modulated (DSD) Audio") for publication as an
Informational RFC in the Independent Submission Stream.

Datatracker URL:
  https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/

IANA Service Name Registry (assigned 2026-12-17):
  "sdmlink" (tcp & udp) — https://www.iana.org/assignments/service-names-port-numbers

Canonical Specification & Compiled Artifacts:
  https://sdm-lab.org/spec/
  https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00

Open-Source Reference Implementation & 7-Stage Conformance Verifier:
  https://github.com/1orgar/sdm-ctl (MIT License, zero-CGO Go)

Patent Policy:
  Royalty-free under Open Web Foundation Final Specification Agreement
  (OWFa 1.0) and CC-BY 4.0 (https://sdm-lab.org/ipr/).

Motivation & Scope:
  SDM-Link documents an open, royalty-free wire protocol for streaming
  high-rate Linear PCM (up to 768 kHz+) and raw 1-bit Native DSD
  (DSD64-DSD1024) to asynchronous DAC endpoints without requiring
  network PTP slaving or lossy ASRC, while strictly enforcing RFC 8085
  UDP congestion-safety guidelines (3-second circuit breaker, zero IP
  fragmentation, and optional end-to-end DMA CRC-32 verification).

Best regards,
Kirill Sholokhov
SDM Lab
https://sdm-lab.org/
```
