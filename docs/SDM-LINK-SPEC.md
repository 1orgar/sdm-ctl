# Спецификация бинарного протокола `SDM-Link v1` (Isochronous UDP & TCP)

> **Статус:** Production (`sdm-ctl v0.6.0`)
> **Назначение:** Сверхлёгкая передача предварительно декодированных PCM-семплов и сырых 1-битных потоков Native DSD (`DSD64–DSD1024+`) от хоста/модулятора напрямую в DMA-буфер ALSA эндпоинта с нулевой нагрузкой на CPU стримера, отсутствием IP-фрагментации и симметричным сглаживанием сетевого трафика.
> **Эталонная реализация:** [`internal/sdmlink/protocol.go`](../internal/sdmlink/protocol.go), [`server.go`](../internal/sdmlink/server.go), [`udp_ring.go`](../internal/sdmlink/udp_ring.go), [`recvmmsg_linux.go`](../internal/sdmlink/recvmmsg_linux.go), [`sender.go`](../internal/sdmlink/sender.go)

---

## 1. Архитектура: два режима передачи данных

`SDM-Link v1` поддерживает два режима канала данных поверх единого TCP-рукопожатия на порту **`:49153`**:

1. **Mode A — Isochronous MTU-Locked UDP (Рекомендуемый, по умолчанию `FlagUDPIso = 0x08`)**:
   - **Control Plane (`TCP :49153`, `TCP_NODELAY=1`):** используется только для стартового рукопожатия (`SessionHeader`), редкого обратного маяка заполненности буфера ALSA **`SACK` раз в 50 мс (`20 Гц`)**, мгновенного селективного дозапроса потерянных датаграмм **`NACK` (`AckNACK = 0x0010`)** и детекта завершения/обрыва сессии.
   - **Data Plane (`UDP :49153`):** аудио-фреймы идут строго калиброванными UDP-датаграммами по **`1360 байт`** (`16 B` заголовок `"SU"` + `1344 B` payload). На Linux приёмник вычитывает до **16 датаграмм за один системный вызов `SYS_RECVMMSG`** в lock-free кольцо переупорядочивания (64 слота). Никаких TCP ACK на каждый пакет и нулевая IP-фрагментация.
2. **Mode B — Pure TCP (`FlagUDPIso = 0x00`, Fallback)**:
   - И управление, и блоки данных (`PacketHeader` 12 B + payload) передаются в одном TCP-соединении со синхронным ответом `SACK` на каждый блок. Удобен при пробросе через строгие TCP-only прокси/туннели.

### Автообнаружение устройств в сети (UPnP / SSDP + mDNS)

Для обнаружения эндпоинтов `SDM-Link` другими устройствами и программами предусмотрены два независимых механизма (особенно удобен **SSDP**, так как не требует библиотек Bonjour/Avahi, работает на любой ОС через 1 UDP-сокет и прозрачно проходит между VLAN через стандартные роутерные SSDP-релеи).

#### А) Обнаружение через UPnP / SSDP (`239.255.255.250:1900`, основной кроссплатформенный способ)

1. **Выделенный Search Target (`ST` / `NT`):** `urn:sdm-lab:service:SDMLink:1`
   Достаточно отправить один стандартный UDP-запрос `M-SEARCH` на `239.255.255.250:1900`:
   ```http
   M-SEARCH * HTTP/1.1
   HOST: 239.255.255.250:1900
   MAN: "ssdp:discover"
   MX: 1
   ST: urn:sdm-lab:service:SDMLink:1

   ```
2. **Параметры в заголовках ответа SSDP (`200 OK` и периодических `NOTIFY ssdp:alive` каждые 30 с):**
   Приёмник включает заголовки `X-SDM-LINK` и `X-SDM-LINK-NAME` во **все** свои SSDP-ответы (как на `urn:sdm-lab:service:SDMLink:1`, так и на `ssdp:all`, `upnp:rootdevice` и `MediaRenderer:1`):
   ```http
   HTTP/1.1 200 OK
   LOCATION: http://192.168.1.50:49152/upnp/description.xml
   ST: urn:sdm-lab:service:SDMLink:1
   USN: uuid:b62bffe1-6644-5f42-a579-3a5bb18986d2::urn:sdm-lab:service:SDMLink:1
   X-SDM-LINK: v1;port=49153;udp_port=49153;transport=udp-iso,tcp;mtu=1360;dsd=512;pcm=768000;formats=s16_le,s24_3le,s32_le,dsd_u32_be,dsd_u32_le
   X-SDM-LINK-NAME: SDM Audio Transport
   ```
   - **Как извлечь IP эндпоинта:** берите `hostname` из URL заголовка `LOCATION` (а при его отсутствии — IP отправителя UDP-пакета). Извлечение IP из `LOCATION` гарантирует корректный адрес даже когда SSDP-ответ переслан межсетевым прокси/релеем роутера между разными VLAN!
   - **Формат `X-SDM-LINK`:** `<version>;key=value;...`:
     - `v1` — версия протокола `SDM-Link`
     - `port=49153` — TCP-порт рукопожатия/управления (и TCP fallback)
     - `udp_port=49153` — UDP-порт изохронного аудиопотока
     - `transport=udp-iso,tcp` — поддерживаемые режимы канала данных
     - `mtu=1360` — целевой размер UDP-датаграммы (`16 B` заголовок + `1344 B` payload)
     - `dsd=512` — максимальный множитель Native DSD подключённого USB-ЦАП (`0`, если ЦАП только PCM)
     - `pcm=768000` — максимальная частота PCM подключённого USB-ЦАП в Гц
     - `formats=...` — список поддерживаемых wire-форматов

3. **Расширение в UPnP `description.xml` и `ConnectionManager:GetProtocolInfo`:**
   Если контроллер уже скачал XML-описание рендерера по `LOCATION`, внутри `<device>` присутствует вендор-тег в собственном XML-неймспейсе `urn:sdm-lab:sdmlink-1-0` (полностью валидный по UPnP DA 1.1 и прозрачный для Home Assistant / DLNA):
   ```xml
   <X_SDMLINK xmlns="urn:sdm-lab:sdmlink-1-0" version="1" port="49153" udpPort="49153" transport="udp-iso,tcp" mtu="1360" dsd="512" pcm="768000">v1;port=49153;udp_port=49153;transport=udp-iso,tcp;mtu=1360;dsd=512;pcm=768000;formats=s16_le,s24_3le,s32_le,dsd_u32_be,dsd_u32_le</X_SDMLINK>
   ```
   А SOAP-метод `ConnectionManager:GetProtocolInfo` дополнительно перечисляет в `Sink`:
   - `sdmlink-udp:*:audio/x-sdmlink:SDM-Link=v1;MTU=1360`
   - `sdmlink-tcp:*:audio/x-sdmlink:SDM-Link=v1`

#### Б) Обнаружение через mDNS / DNS-SD (Bonjour)
- **Сервис:** `_sdmlink._tcp.local.` на порту `49153`
- **TXT-записи:** `proto=sdmlink-v1`, `udp=iso`, `mtu=1360`, `dsd=512`, `pcm=768000`

---

## 2. Диаграмма сессии (Mode A: Isochronous UDP + NACK ARQ)

```mermaid
sequenceDiagram
    participant Host as Отправитель (Modulator / Host)
    participant Ctrl as Приёмник TCP :49153 (Control)
    participant UDP as Приёмник UDP :49153 (recvmmsg + Ring)
    participant ALSA as Ядро Linux ALSA (SCHED_FIFO Core)

    Host->>Ctrl: TCP Connect (TCP_NODELAY=1)
    Host->>Ctrl: SessionHeader ("SDML", Flags = FlagDSD | FlagCRC32 | FlagUDPIso)
    Ctrl->>ALSA: Open /dev/snd/pcmC*D0p
    Ctrl-->>Host: Handshake SACK (Status = AckOK | AckUDPIso, AckSeq = SessionID<<16 | UDPPort)

    par Изохронный поток UDP (1360 B <= 1 MTU, без ожидания RTT)
        Host->>UDP: UDP "SU" (SessionID, Seq=1..K, Len=1344, CRC32) + Audio Frames
        UDP->>ALSA: Reorder Ring (64 слота) -> Direct DMA Write
    and Редкий маяк буфера (каждые 50 мс = 20 Гц)
        Ctrl-->>Host: SACK (AckSeq=lastSeq, BufferFillPermille=650‰, Status=AckOK|AckUDPIso)
        Note over Host: Плавная подстройка шага наносекундного таймера ±4%..10%
    and Селективный ARQ при потере UDP пакета в сети
        Ctrl-->>Host: SACK (AckSeq=missingSeq, BufferFillPermille=count, Status=AckNACK|AckUDPIso)
        Host->>UDP: UDP "SU" (Seq=missingSeq, Flags=UDPFlagRetransmit) + Audio Frames
    end

    Host->>UDP: UDP "SU" (Seq=Last+1, Len=0, Flags=UDPFlagEOS)
    Host->>Ctrl: TCP PacketHeader (Seq=Last+1, PayloadLen=0) [EOS]
    Ctrl->>Host: Дренаж хвоста кольца -> TCP Close
```

---

## 3. Бинарная разметка пакетов

Все числовые поля заголовков (`SessionHeader`, `UDPPacketHeader`, `PacketHeader`, `AckPacket`) передаются строго в **Big-Endian (Network Byte Order)**.

### 3.1. `SessionHeader` (TCP Control, Отправитель → Приёмник, `32 + NameLen` байт)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `char[4]` | `Magic` | ASCII `"SDML"` (`0x53 0x44 0x4D 0x4C`) |
| `4` | 1 B | `uint8` | `Version` | Версия протокола = `1` (`0x01`) |
| `5` | 1 B | `uint8` | `Flags` | Битовая маска флагов сессии (табл. 3.1.1) |
| `6..7` | 2 B | `uint16 BE` | `Format` | Код аудиоформата фреймов (табл. 3.1.2) |
| `8..9` | 2 B | `uint16 BE` | `Channels` | Число каналов (`1..8`, обычно `2`) |
| `10..13` | 4 B | `uint32 BE` | `SampleRate` | **Частота фреймов ALSA в Гц** (для Native DSD = `DSD_BitRate / 32`) |
| `14..17` | 4 B | `uint32 BE` | `PeriodFrames` | Фреймов на пакет (для UDP стерео 32-bit = `168`; для TCP ~10 мс) |
| `18..29` | 12 B | `uint8[12]` | `Reserved` | Резерв, заполнять нулями (`0x00`) |
| `30..31` | 2 B | `uint16 BE` | `NameLen` | Длина имени потока в байтах (`0..256`) |
| `32..32+N` | `N` B | `UTF-8` | `StreamName` | Имя потока/трека без `\0` |

#### Таблица 3.1.1 — Биты `SessionHeader.Flags` (смещение `5`)

| Бит | Маска | Константа | Описание |
| :---: | :---: | :--- | :--- |
| `0` | `0x01` | `FlagDSD` | Поток содержит 1-битный Native DSD (`1`), иначе PCM (`0`) |
| `1` | `0x02` | `FlagDoP` | Поток содержит DoP `0x05/0xFA` внутри `S32_LE` |
| `2` | `0x04` | `FlagCRC32` | В каждом пакете заполняется контрольная сумма IEEE CRC32 |
| `3` | `0x08` | `FlagUDPIso` | **Запрос изохронного UDP-режима** (сервер подтвердит флагом `AckUDPIso`) |

#### Таблица 3.1.2 — Коды форматов `SessionHeader.Format` (смещение `6..7`)

| Код | Константа | ALSA формат | Байт/канал | Стерео-фрейм | Фреймов в `1344 B` UDP пакете |
| :---: | :--- | :--- | :---: | :---: | :---: |
| `0` | `WireFmtS16LE` | `S16_LE` | 2 | 4 B | `336` фреймов |
| `1` | `WireFmtS24_3LE` | `S24_3LE` | 3 | 6 B | `224` фрейма |
| `2` | `WireFmtS32LE` | `S32_LE` | 4 | 8 B | `168` фреймов |
| `3` | `WireFmtDSDU32BE` | `DSD_U32_BE` | 4 (32 DSD бита) | 8 B | `168` фреймов |
| `4` | `WireFmtDSDU32LE` | `DSD_U32_LE` | 4 (32 DSD бита) | 8 B | `168` фреймов |

> [!TIP]
> **Почему именно `1344` байта (`DefaultUDPPayload`)?**
> `1344 = 14 × 96` делится **нацело без остатка** на размер фрейма практически любой канальности и разрядности (`4, 6, 8, 12, 16, 24, 32, 48` байт). При этом полная UDP-датаграмма `16 + 1344 = 1360 байт` гарантированно проходит без IP-фрагментации через Ethernet IPv4 (`1472`), IPv6 (`1452`), 802.1Q VLAN, PPPoE (`1464`) и даже WireGuard (`1420`). Приёмник принимает любые фрейм-выровненные датаграммы до `MaxUDPPayload = 1440` байт (`MaxUDPDatagram = 1456` байт).

---

### 3.2. `UDPPacketHeader` (Mode A — UDP Data Plane, Отправитель → Приёмник, `16 + PayloadLen` байт)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..1` | 2 B | `char[2]` | `Magic` | ASCII `"SU"` (`0x53 0x55` — SDM-Link UDP) |
| `2..3` | 2 B | `uint16 BE` | `SessionID` | 16-битный идентификатор сессии, выданный сервером в рукопожатии `SACK` |
| `4..7` | 4 B | `uint32 BE` | `Seq` | Монотонный номер датаграммы (`1, 2, 3, ...`) |
| `8..9` | 2 B | `uint16 BE` | `PayloadLen` | Длина аудиоданных в этой датаграмме (`0..1440`; `0` при `UDPFlagEOS`) |
| `10..11` | 2 B | `uint16 BE` | `Flags` | `0x0001` = `UDPFlagRetransmit`, `0x0002` = `UDPFlagEOS` |
| `12..15` | 4 B | `uint32 BE` | `CRC32` | IEEE 802.3 CRC32 от `Payload` (если активен `FlagCRC32`, иначе `0`) |
| `16..16+L` | `L` B | `byte[L]` | `Payload` | Целое число покадрово чередующихся аудио-фреймов |

---

### 3.3. `AckPacket` (TCP Control, Приёмник → Отправитель, всегда `12` байт)

Используется в трёх ролях в зависимости от момента и битов `StatusFlags`:

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `char[4]` | `Magic` | ASCII `"SACK"` (`0x53 0x41 0x43 0x4B`) |
| `4..7` | 4 B | `uint32 BE` | `AckSeq` | Зависит от типа ответа (см. ниже) |
| `8..9` | 2 B | `uint16 BE` | `BufferFillPermille` | Заполненность буфера ALSA `0..1000` (или число пропущенных пакетов при `AckNACK`!) |
| `10..11` | 2 B | `uint16 BE` | `StatusFlags` | Битовая маска: `0x0001 AckOK`, `0x0002 AckXRUN`, `0x0004 AckRejected`, `0x0008 AckUDPIso`, `0x0010 AckNACK` |

#### Три варианта интерпретации `AckPacket`:
1. **Рукопожатие (первый `SACK` сразу после `SessionHeader`)**:
   - Если `StatusFlags & 0x0004 (AckRejected) != 0` — отказ, закрыть соединение.
   - Если `StatusFlags & 0x0008 (AckUDPIso) != 0` — согласован **Mode A (Isochronous UDP)**! Распакуйте `AckSeq`:
     - `SessionID = uint16(AckSeq >> 16)` (ненулевой токен сессии для поля `UDPPacketHeader.SessionID`)
     - `ServerUDPPort = uint16(AckSeq & 0xFFFF)` (UDP-порт приёмника, обычно `49153`)
   - Если `AckUDPIso == 0` — приёмник работает в **Mode B (TCP)** (`AckSeq == 0`).
2. **Периодический маяк буфера (`StatusFlags & AckNACK == 0`, раз в 50 мс в UDP-режиме или на каждый пакет в TCP-режиме)**:
   - `AckSeq` = последний непрерывный номер пакета в кольце приёмника.
   - `BufferFillPermille` = заполненность буфера ALSA `0..1000` (цель ~`650`).
   - `StatusFlags & 0x0002 (AckXRUN)` = сигнал опустошения буфера.
3. **Селективный запрос повтора `NACK` (`StatusFlags & 0x0010 (AckNACK) != 0`, только в UDP-режиме)**:
   - `AckSeq` = номер **первого потерянного** UDP-пакета (`firstMissingSeq`).
   - `BufferFillPermille` = количество подряд пропущенных пакетов (`count`, `1..16`).
   - Отправитель немедленно достаёт пакеты `firstMissingSeq .. firstMissingSeq + count - 1` из своего кольцевого буфера истории (256 слотов) и повторно шлёт их по UDP с флагом `UDPFlagRetransmit = 0x0001`.
   - Если потерянный пакет не пришёл в течение `45 мс`, приёмник бесшовно подставляет `0x69` (для DSD) или `0x00` (для PCM), не останавливая клок ЦАПа.

---

### 3.4. `PacketHeader` (TCP Control EOS + Mode B TCP Data Plane, `12` байт)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `uint32 BE` | `Seq` | Номер пакета (`LastSeq + 1` для маркера EOS) |
| `4..7` | 4 B | `uint32 BE` | `PayloadLen` | `0` = штатный конец потока (**EOS**); в Mode B `> 0` = байты фреймов |
| `8..11` | 4 B | `uint32 BE` | `CRC32` | IEEE CRC32 от `Payload` (или `0` при EOS / без `FlagCRC32`) |

> [!NOTE]
> **Штатное закрытие UDP-потока без обрезки хвоста:** отправьте UDP-пакет с `Seq = lastSeq + 1, PayloadLen = 0, Flags = UDPFlagEOS`, затем сразу отправьте в TCP 12-байтный `PacketHeader` с `Seq = lastSeq + 1, PayloadLen = 0, CRC32 = 0` и дождитесь закрытия TCP сервером (до ~250 мс). Сервер гарантированно дождётся прихода всех UDP-пакетов до `lastSeq` включительно перед закрытием ALSA.

---

## 4. Упаковка PCM и однобитных Native DSD фреймов

Каналы всегда чередуются покадрово (`L, R`):

- **PCM `S32_LE` (стерео = 8 байт/фрейм):** `[L0..L3 (LE), R0..R3 (LE)]`, диапазон `int32` (`24-bit` аудио сдвинуто влево `<< 8`).
- **Native DSD `DSD_U32_BE` (стерео = 8 байт/фрейм, основной для XMOS / AKM / ESS):**
  - В `SessionHeader.SampleRate` передаётся **частота 32-битных контейнеров** = $f_{\text{DSD}} / 32$:
    - `DSD64` → `88200` (`168` фреймов = `1344 B` ≈ `1.905 мс` на UDP-пакет)
    - `DSD128` → `176400` (`168` фреймов = `1344 B` ≈ `0.952 мс` на UDP-пакет)
    - `DSD256` → `352800` (`168` фреймов = `1344 B` ≈ `0.476 мс` на UDP-пакет)
    - `DSD512` → `705600` (`168` фреймов = `1344 B` ≈ `0.238 мс` на UDP-пакет)
    - `DSD1024` → `1411200` (`168` фреймов = `1344 B` ≈ `0.119 мс` на UDP-пакет)
  - Внутри фрейма `[L0, L1, L2, L3, R0, R1, R2, R3]`: байты идут в прямом временном порядке (`L0` самый ранний → `L3` самый поздний), внутри каждого байта **старший бит (`MSB`, bit 7) играется первым** (стандарт DSDIFF / SACD). Истинная тишина без DC-щелчка = `0x69`.

> [!IMPORTANT]
> **Тайминг отправки на высоких частотах (DSD256 / DSD512):** так как на DSD512 один MTU-пакет длится `0.238 мс`, а системный `sleep()` в ОС имеет квант ~`1 мс`, ведите наносекундный аккумулятор `nextSendNs += stepNs` и вызывайте `sleep(wait)` только когда накопленное опережение `wait >= 1.5 мс` (отправляя по 6–7 UDP-датаграмм за один тик планировщика ОС).

---

## 5. Эталонные реализации для встраивания (Isochronous UDP + NACK ARQ)

### 5.1. C / C++20 (`#pragma pack(1)` заголовки)

```cpp
#pragma once
#include <cstdint>

#pragma pack(push, 1)
struct SDMLinkSessionHeader {
    char     magic[4];       // "SDML"
    uint8_t  version;        // 1
    uint8_t  flags;          // 0x01=DSD, 0x02=DoP, 0x04=CRC32, 0x08=UDPIso
    uint16_t format_be;      // 0=S16LE, 1=S24_3LE, 2=S32LE, 3=DSD_U32_BE, 4=DSD_U32_LE
    uint16_t channels_be;    // htons(2)
    uint32_t sample_rate_be; // htonl(705600) for DSD512
    uint32_t period_be;      // htonl(168) for 1344B stereo 32-bit UDP
    uint8_t  reserved[12];   // {0}
    uint16_t name_len_be;    // htons(len)
};

struct SDMLinkUDPPacketHeader {
    char     magic[2];       // "SU"
    uint16_t session_id_be;  // htons(ack_seq >> 16)
    uint32_t seq_be;         // htonl(1..N)
    uint16_t payload_len_be; // htons(1344)
    uint16_t flags_be;       // 0x0001=Retransmit, 0x0002=EOS
    uint32_t crc32_be;       // htonl(ieee_crc32)
};

struct SDMLinkAck {
    char     magic[4];         // "SACK"
    uint32_t ack_seq_be;       // Handshake UDP: (session_id << 16) | udp_port; NACK: first_missing_seq
    uint16_t fill_permille_be; // SACK: 0..1000‰; NACK: missing_count
    uint16_t status_flags_be;  // 0x01=OK, 0x02=XRUN, 0x04=Rejected, 0x08=UDPIso, 0x10=NACK
};
#pragma pack(pop)

static_assert(sizeof(SDMLinkSessionHeader)   == 32);
static_assert(sizeof(SDMLinkUDPPacketHeader) == 16);
static_assert(sizeof(SDMLinkAck)             == 12);
```

### 5.2. Rust (Isochronous UDP + фоновый обработчик SACK / NACK ARQ)

```rust
use std::io::{Read, Write};
use std::net::{TcpStream, UdpSocket};
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

pub const FLAG_DSD: u8     = 0x01;
pub const FLAG_CRC32: u8   = 0x04;
pub const FLAG_UDP_ISO: u8 = 0x08;

pub const FMT_S32_LE: u16     = 2;
pub const FMT_DSD_U32_BE: u16 = 3;
pub const UDP_PAYLOAD: usize  = 1344; // 168 stereo frames * 8 bytes

pub struct SdmLinkUdpSender {
    ctrl: TcpStream,
    udp: UdpSocket,
    session_id: u16,
    seq: u32,
    ns_per_pkt: f64,
    next_send: Instant,
    fill_permille: Arc<AtomicU32>,
    xrun: Arc<AtomicBool>,
    history: Arc<Mutex<Vec<(u32, Vec<u8>)>>>,
}

impl SdmLinkUdpSender {
    pub fn connect(host: &str, tcp_port: u16, fmt: u16, channels: u16, alsa_rate: u32, is_dsd: bool, name: &str) -> std::io::Result<Self> {
        let mut ctrl = TcpStream::connect((host, tcp_port))?;
        ctrl.set_nodelay(true)?;

        let frame_bytes = 4 * (channels as usize);
        let pkt_frames = (UDP_PAYLOAD / frame_bytes) as u32;
        let flags = (if is_dsd { FLAG_DSD } else { 0 }) | FLAG_UDP_ISO;
        let name_b = &name.as_bytes()[..name.len().min(256)];

        let mut hdr = [0u8; 32];
        hdr[0..4].copy_from_slice(b"SDML");
        hdr[4] = 1;
        hdr[5] = flags;
        hdr[6..8].copy_from_slice(&fmt.to_be_bytes());
        hdr[8..10].copy_from_slice(&channels.to_be_bytes());
        hdr[10..14].copy_from_slice(&alsa_rate.to_be_bytes());
        hdr[14..18].copy_from_slice(&pkt_frames.to_be_bytes());
        hdr[30..32].copy_from_slice(&(name_b.len() as u16).to_be_bytes());
        ctrl.write_all(&hdr)?;
        ctrl.write_all(name_b)?;

        let mut ack = [0u8; 12];
        ctrl.read_exact(&mut ack)?;
        let ack_seq = u32::from_be_bytes([ack[4], ack[5], ack[6], ack[7]]);
        let status = u16::from_be_bytes([ack[10], ack[11]]);
        if status & 0x04 != 0 || status & 0x08 == 0 {
            return Err(std::io::Error::new(std::io::ErrorKind::Other, "UDP-ISO rejected"));
        }
        let session_id = (ack_seq >> 16) as u16;
        let udp_port = (ack_seq & 0xFFFF) as u16;

        let udp = UdpSocket::bind("0.0.0.0:0")?;
        udp.connect((host, udp_port))?;

        let fill_permille = Arc::new(AtomicU32::new(650));
        let xrun = Arc::new(AtomicBool::new(false));
        let history = Arc::new(Mutex::new(vec![(0u32, Vec::new()); 256]));

        // Фоновый поток SACK (20 Гц) + мгновенный повтор по NACK
        let mut ctrl_rx = ctrl.try_clone()?;
        let udp_tx = udp.try_clone()?;
        let fill_c = Arc::clone(&fill_permille);
        let xrun_c = Arc::clone(&xrun);
        let hist_c = Arc::clone(&history);
        thread::spawn(move || {
            let mut raw = [0u8; 12];
            while ctrl_rx.read_exact(&mut raw).is_ok() {
                if &raw[0..4] != b"SACK" { break; }
                let seq = u32::from_be_bytes([raw[4], raw[5], raw[6], raw[7]]);
                let val = u16::from_be_bytes([raw[8], raw[9]]);
                let st  = u16::from_be_bytes([raw[10], raw[11]]);
                if st & 0x10 != 0 {
                    let cnt = (val as u32).clamp(1, 32);
                    for s in seq..seq + cnt {
                        let pkt_opt = {
                            let guard = hist_c.lock().unwrap();
                            let slot = &guard[(s as usize) % 256];
                            (slot.0 == s).then(|| slot.1.clone())
                        };
                        if let Some(payload) = pkt_opt {
                            let wire = Self::encode_udp(session_id, s, 0x0001, &payload);
                            let _ = udp_tx.send(&wire);
                        }
                    }
                } else {
                    fill_c.store(val as u32, Ordering::Relaxed);
                    xrun_c.store(st & 0x02 != 0, Ordering::Relaxed);
                }
            }
        });

        Ok(Self {
            ctrl,
            udp,
            session_id,
            seq: 0,
            ns_per_pkt: (pkt_frames as f64) * 1e9 / (alsa_rate as f64),
            next_send: Instant::now(),
            fill_permille,
            xrun,
            history,
        })
    }

    pub fn send_mtu_chunk(&mut self, payload: &[u8]) -> std::io::Result<()> {
        self.seq = self.seq.wrapping_add(1);
        {
            let mut guard = self.history.lock().unwrap();
            guard[(self.seq as usize) % 256] = (self.seq, payload.to_vec());
        }
        let wire = Self::encode_udp(self.session_id, self.seq, 0, payload);
        self.udp.send(&wire)?;

        if self.seq > 10 {
            let mut step = self.ns_per_pkt;
            let fill = self.fill_permille.load(Ordering::Relaxed);
            if self.xrun.swap(false, Ordering::Relaxed) || (fill > 0 && fill < 450) {
                step *= 0.90;
            } else if fill > 780 {
                step *= 1.04;
            }
            self.next_send += Duration::from_nanos(step as u64);
            let now = Instant::now();
            if self.next_send > now {
                let wait = self.next_send - now;
                if wait >= Duration::from_micros(1500) {
                    thread::sleep(wait);
                }
            } else if now - self.next_send > Duration::from_millis(40) {
                self.next_send = now;
            }
        }
        Ok(())
    }

    pub fn close(mut self) -> std::io::Result<()> {
        let eos_seq = self.seq.wrapping_add(1);
        let _ = self.udp.send(&Self::encode_udp(self.session_id, eos_seq, 0x0002, &[]));
        let mut tcp_eos = [0u8; 12];
        tcp_eos[0..4].copy_from_slice(&eos_seq.to_be_bytes());
        self.ctrl.write_all(&tcp_eos)
    }

    fn encode_udp(session_id: u16, seq: u32, flags: u16, payload: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(16 + payload.len());
        out.extend_from_slice(b"SU");
        out.extend_from_slice(&session_id.to_be_bytes());
        out.extend_from_slice(&seq.to_be_bytes());
        out.extend_from_slice(&(payload.len() as u16).to_be_bytes());
        out.extend_from_slice(&flags.to_be_bytes());
        out.extend_from_slice(&0u32.to_be_bytes()); // CRC32=0 when FLAG_CRC32 omitted
        out.extend_from_slice(payload);
        out
    }
}
```

### 5.3. Python 3 (Zero-Dependency Isochronous UDP + NACK ARQ клиент)

```python
import socket
import struct
import threading
import time
import zlib

FLAG_DSD, FLAG_DOP, FLAG_CRC32, FLAG_UDP_ISO = 0x01, 0x02, 0x04, 0x08
FMT_S16LE, FMT_S24_3LE, FMT_S32LE, FMT_DSD_U32_BE, FMT_DSD_U32_LE = 0, 1, 2, 3, 4
UDP_PAYLOAD_BYTES = 1344  # 168 stereo 32-bit frames (1360B total UDP datagram <= 1 MTU)

class SDMLinkUDPSender:
    def __init__(self, host: str, port: int = 49153, fmt: int = FMT_DSD_U32_BE,
                 channels: int = 2, alsa_rate: int = 705600, is_dsd: bool = True,
                 use_crc: bool = True, name: str = "py-sdm-udp"):
        self.ctrl = socket.create_connection((host, port), timeout=8.0)
        self.ctrl.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        self.use_crc = use_crc
        frame_bytes = (2 if fmt == FMT_S16LE else (3 if fmt == FMT_S24_3LE else 4)) * channels
        pkt_frames = UDP_PAYLOAD_BYTES // frame_bytes
        self.dt = pkt_frames / float(alsa_rate)

        flags = (FLAG_DSD if is_dsd else 0) | (FLAG_CRC32 if use_crc else 0) | FLAG_UDP_ISO
        name_b = name.encode("utf-8")[:256]
        hdr = struct.pack(">4sBBHHII12sH", b"SDML", 1, flags, fmt, channels,
                          alsa_rate, pkt_frames, b"\x00" * 12, len(name_b))
        self.ctrl.sendall(hdr + name_b)

        magic, ack_seq, _, status = self._read_ack()
        if (status & 0x04) or not (status & 0x08):
            raise RuntimeError(f"SDM-Link UDP-ISO rejected (status=0x{status:04x})")

        self.session_id = (ack_seq >> 16) & 0xFFFF
        udp_port = ack_seq & 0xFFFF
        self.udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.udp.connect((host, udp_port))

        self.seq = 0
        self.fill = 650
        self.xrun = False
        self.history = {}
        self.lock = threading.Lock()
        self.next_send = time.monotonic()
        self._running = True
        threading.Thread(target=self._ctrl_loop, daemon=True).start()

    def _encode_udp(self, seq: int, payload: bytes, flags: int = 0) -> bytes:
        crc = (zlib.crc32(payload) & 0xFFFFFFFF) if (self.use_crc and payload) else 0
        return struct.pack(">2sHIHHI", b"SU", self.session_id, seq, len(payload), flags, crc) + payload

    def _ctrl_loop(self):
        try:
            while self._running:
                _, ack_seq, val, status = self._read_ack()
                if status & 0x10:  # AckNACK selective retransmit
                    for s in range(ack_seq, ack_seq + max(1, min(val, 32))):
                        with self.lock:
                            pkt = self.history.get(s)
                        if pkt is not None:
                            self.udp.send(self._encode_udp(s, pkt, flags=0x0001))
                else:
                    self.fill = val
                    self.xrun = bool(status & 0x02)
        except OSError:
            pass

    def send_chunk(self, payload: bytes):
        """Отправляет фрейм-выровненный блок <= 1344 байт (рекомендуется ровно 1344 байт)."""
        self.seq += 1
        with self.lock:
            self.history[self.seq] = payload
            self.history.pop(self.seq - 256, None)
        self.udp.send(self._encode_udp(self.seq, payload))

        if self.seq > 10:
            step = self.dt
            if self.xrun or (0 < self.fill < 450):
                self.xrun = False
                step *= 0.90
            elif self.fill > 780:
                step *= 1.04
            self.next_send += step
            wait = self.next_send - time.monotonic()
            if wait >= 0.0015:
                time.sleep(wait)
            elif -wait > 0.040:
                self.next_send = time.monotonic()

    def close(self):
        self._running = False
        eos_seq = self.seq + 1
        try:
            self.udp.send(self._encode_udp(eos_seq, b"", flags=0x0002))
            self.ctrl.sendall(struct.pack(">III", eos_seq, 0, 0))
            self.ctrl.settimeout(0.25)
            while self.ctrl.recv(16):
                pass
        except OSError:
            pass
        finally:
            self.udp.close()
            self.ctrl.close()

    def _read_ack(self):
        buf = b""
        while len(buf) < 12:
            c = self.ctrl.recv(12 - len(buf))
            if not c:
                raise EOFError
            buf += c
        magic, seq, fill, st = struct.unpack(">4sIHH", buf)
        if magic != b"SACK":
            raise ValueError(magic)
        return magic, seq, fill, st


def discover_sdmlink_ssdp(timeout: float = 1.2) -> list[dict]:
    """Автопоиск эндпоинтов SDM-Link в сети за 1 UDP-запрос SSDP (без XML и без mDNS-библиотек)."""
    from urllib.parse import urlparse

    msg = (
        "M-SEARCH * HTTP/1.1\r\n"
        "HOST: 239.255.255.250:1900\r\n"
        'MAN: "ssdp:discover"\r\n'
        "MX: 1\r\n"
        "ST: urn:sdm-lab:service:SDMLink:1\r\n\r\n"
    ).encode("ascii")

    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM, socket.IPPROTO_UDP)
    sock.settimeout(timeout)
    found = {}
    try:
        sock.sendto(msg, ("239.255.255.250", 1900))
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            raw, (src_ip, _) = sock.recvfrom(4096)
            headers = {}
            for line in raw.decode("utf-8", "replace").splitlines()[1:]:
                if ":" in line:
                    k, v = line.split(":", 1)
                    headers[k.strip().upper()] = v.strip()
            xlink = headers.get("X-SDM-LINK", "")
            if not xlink:
                continue
            params = dict(p.split("=", 1) for p in xlink.split(";")[1:] if "=" in p)
            host = urlparse(headers.get("LOCATION", "")).hostname or src_ip
            port = int(params.get("port", 49153))
            found[f"{host}:{port}"] = {
                "host": host,
                "port": port,
                "udp_port": int(params.get("udp_port", port)),
                "name": headers.get("X-SDM-LINK-NAME", host),
                "dsd": int(params.get("dsd", 0)),
                "pcm": int(params.get("pcm", 0)),
                "udp_iso": "udp-iso" in params.get("transport", ""),
            }
    except TimeoutError:
        pass
    finally:
        sock.close()
    return list(found.values())
```
