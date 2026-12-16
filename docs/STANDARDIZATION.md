# Публикация `SDM-Link v1` в IETF Datatracker, RFC Editor (ISE) и IANA

Все официальные артефакты **`draft-sholokhov-sdmlink-00`** скомпилированы через официальный тулчейн **IETF Author Tools (`kramdown-rfc` → `xml2rfc` v3 → `idnits 2.17.1`)** с результатом **`0 errors, 0 flaws, 0 xml2rfc warnings`** и опубликованы на `https://sdm-lab.org/rfc/`:

- [`docs/draft-sholokhov-sdmlink-00.xml`](draft-sholokhov-sdmlink-00.xml) — **RFCXML v3 (RFC 7991)** для загрузки в IETF Datatracker (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.xml`)
- [`docs/draft-sholokhov-sdmlink-00.txt`](draft-sholokhov-sdmlink-00.txt) — **Plain-Text Internet-Draft** (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.txt`)
- [`docs/draft-sholokhov-sdmlink-00.html`](draft-sholokhov-sdmlink-00.html) — **IETF RFC HTML** (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.html`)
- [`docs/draft-sholokhov-sdmlink-00.pdf`](draft-sholokhov-sdmlink-00.pdf) — **IETF RFC PDF** (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.pdf`)
- [`docs/draft-sholokhov-sdmlink-00.md`](draft-sholokhov-sdmlink-00.md) — исходник `kramdown-rfc` v3 (`https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.md`)
- [`docs/SPEC-LICENSE-OWFa-1.0.md`](SPEC-LICENSE-OWFa-1.0.md) — патентная декларация **OWFa 1.0 + CC-BY 4.0** (`https://sdm-lab.org/ipr/`)

---

## Шаг 1. Подача Internet-Draft в IETF Datatracker (2 минуты)

1. Если аккаунта на IETF Datatracker ещё нет — создайте бесплатный аккаунт на `kirill@sdm-lab.org`:
   - https://datatracker.ietf.org/accounts/create/
2. Подать драфт можно **автоматически через REST API одной командой** (или веб-формой https://datatracker.ietf.org/submit/, загрузив `docs/draft-sholokhov-sdmlink-00.xml`):

```bash
curl -sS -X POST https://datatracker.ietf.org/api/submission \
  -F "user=kirill@sdm-lab.org" \
  -F "xml=@docs/draft-sholokhov-sdmlink-00.xml"
```

3. На `kirill@sdm-lab.org` придёт автоматическое письмо от `IETF Secretariat` — кликните ссылку подтверждения авторства. Сразу после клика драфт публикуется в глобальном реестре IETF по постоянному адресу:
   - `https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/`

---

## Шаг 2. Регистрация сервисного имени `sdmlink` в IANA (RFC 6335, бесплатно)

Форма подачи (процедура **First Come, First Served**, так как фиксированный дефицитный номер порта не запрашивается):
- https://www.iana.org/form/ports-services

Готовые значения полей для копирования в форму:

| Поле формы IANA | Значение |
| :--- | :--- |
| **Type of Assignment** | `New Service Name (no port number requested)` |
| **Service Name** | `sdmlink` |
| **Transport Protocol(s)** | `TCP` and `UDP` |
| **Assignee Name & Email** | `Kirill Sholokhov <kirill@sdm-lab.org>` |
| **Contact Name & Email** | `SDM Lab <dev@sdm-lab.org>` |
| **Description** | `SDM-Link Isochronous PCM and 1-Bit DSD Audio Transport` |
| **Reference** | `https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/ (also published at https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.txt)` |
| **Service Usage / Notes** | `DNS-SD (_sdmlink._tcp, _sdmlink._udp) and SSDP (X-SDM-LINK) dynamically advertise the endpoint's TCP control port (session negotiation, 20 Hz SACK PI-PLL buffer-fill beacons, selective ARQ NACK, in-band SDMR/SDMH/SDMV) and UDP data port (MTU-locked 1360-octet isochronous PCM and 1-bit Native DSD audio frames with RFC 8085 3-second circuit breaker). Royalty-free specification under OWFa 1.0 + CC-BY 4.0.` |
| **Security Considerations** | `See Section 7 of draft-sholokhov-sdmlink-00: zero UDP amplification (all SACK/NACK control frames traverse the established 3-way-handshaked TCP socket), O(1) SessionID validation prior to ring insertion, strict payload length ceilings, and mandatory encrypted tunneling (WireGuard/IPsec) outside trusted Layer-2 audio LANs.` |

---

## Шаг 3. Запрос ревью на Informational RFC (Independent Submission Stream, RFC 8730)

После появления ссылки на Datatracker отправьте письмо редактору независимого потока (**Independent Submissions Editor**):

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

Canonical Specification & Compiled Artifacts:
  https://sdm-lab.org/spec/
  https://sdm-lab.org/rfc/draft-sholokhov-sdmlink-00.html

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
