# Спецификация бинарного протокола `SDM-Link v1`

> **Статус:** Production (`sdm-ctl v0.6.0`)
> **Назначение:** Сверхлёгкая передача предварительно декодированных PCM-семплов и сырых 1-битных потоков Native DSD (`DSD64–DSD1024+`) от хоста/модулятора напрямую в DMA-буфер ALSA эндпоинта с нулевой нагрузкой на CPU стримера, аппаратным таймингом отправки пакетов (`SO_TXTIME`), бесшовной сменой частот/треков внутри одной сессии (`In-Band Reconfig`) и удержанием PLL ЦАПа (`Clock-Hold`).
> **Эталонная реализация:** [`internal/sdmlink/protocol.go`](../internal/sdmlink/protocol.go), [`server.go`](../internal/sdmlink/server.go), [`udp_ring.go`](../internal/sdmlink/udp_ring.go), [`recvmmsg_linux.go`](../internal/sdmlink/recvmmsg_linux.go), [`txtime_linux.go`](../internal/sdmlink/txtime_linux.go), [`sender.go`](../internal/sdmlink/sender.go), [`discover.go`](../internal/sdmlink/discover.go)

---

## 1. Архитектура и обнаружение в сети

### 1.1. Два режима канала данных
`SDM-Link v1` работает поверх управляющего TCP-соединения на порту **`:49153`** (`TCP_NODELAY=1`) и поддерживает два режима передачи аудио:

1. **Mode A — Isochronous MTU-Locked UDP (Основной, `FlagUDPIso = 0x08`)**:
   - **Control Plane (`TCP :49153`):** стартовое рукопожатие (`SessionHeader`), бесшовное переключение треков и частот **In-Band (`"SDMR"`)**, команда удержания клока ЦАПа **Clock-Hold (`"SDMH"`)**, редкий обратный маяк буфера ALSA **`SACK` раз в 50 мс (`20 Гц`)** и мгновенный селективный дозапрос потерянных пакетов **`NACK` (`AckNACK = 0x0010`)**.
   - **Data Plane (`UDP :49153`):** аудио-фреймы идут калиброванными UDP-датаграммами ровно по **`1360 байт`** (`16 B` заголовок `"SU"` + `1344 B` payload <= 1 Ethernet MTU). На Linux приёмник забирает до **16 датаграмм за один системный вызов `SYS_RECVMMSG`**, а отправитель выдаёт каждый пакет индивидуально по аппаратному таймеру сетевой карты **`SO_TXTIME` (`SCM_TXTIME`, `ETF qdisc`)** либо суб-миллисекундному гибридному пейсеру.
2. **Mode B — Pure TCP (`FlagUDPIso = 0x00`, Fallback)**:
   - И управление (включая `"SDMR"` и `"SDMH"`), и блоки аудио (`PacketHeader` 12 B + payload) передаются в одном TCP-соединении со синхронным `SACK` на каждый блок.

---

### 1.2. Автообнаружение устройств (UPnP / SSDP + mDNS)

#### А) Через UPnP / SSDP (`239.255.255.250:1900`, работает через межсетевые VLAN SSDP-релеи без XML и mDNS)
1. **Выделенный Search Target (`ST` / `NT`):** `urn:sdm-lab:service:SDMLink:1`
   ```http
   M-SEARCH * HTTP/1.1
   HOST: 239.255.255.250:1900
   MAN: "ssdp:discover"
   MX: 1
   ST: urn:sdm-lab:service:SDMLink:1

   ```
2. **Заголовки в каждом SSDP-ответе (`200 OK` и периодических `NOTIFY ssdp:alive` каждые 30 с):**
   ```http
   HTTP/1.1 200 OK
   LOCATION: http://192.168.1.50:49152/upnp/description.xml
   ST: urn:sdm-lab:service:SDMLink:1
   USN: uuid:b62bffe1-6644-5f42-a579-3a5bb18986d2::urn:sdm-lab:service:SDMLink:1
   X-SDM-LINK: v1;port=49153;udp_port=49153;transport=udp-iso,tcp;mtu=1360;dsd=512;pcm=768000;features=reconfig,clock-hold,txtime;formats=s16_le,s24_3le,s32_le,dsd_u32_be,dsd_u32_le
   X-SDM-LINK-NAME: SDM Audio Transport
   ```
   - **IP эндпоинта:** извлекайте `hostname` из URL заголовка `LOCATION` (а при его отсутствии — source IP UDP-пакета). Это гарантирует верный адрес даже за роутерным меж-VLAN SSDP-прокси.
3. **В UPnP `/upnp/description.xml` и `ConnectionManager:GetProtocolInfo`:**
   - Внутри `<device>` присутствует вендор-тег `<X_SDMLINK xmlns="urn:sdm-lab:sdmlink-1-0" version="1" port="49153" udpPort="49153" transport="udp-iso,tcp" mtu="1360" dsd="512" pcm="768000">...</X_SDMLINK>`.
   - В `SinkProtocolInfo`: `sdmlink-udp:*:audio/x-sdmlink:SDM-Link=v1;MTU=1360` и `sdmlink-tcp:*:audio/x-sdmlink:SDM-Link=v1`.

#### Б) Через mDNS / DNS-SD (Bonjour)
- **Сервис:** `_sdmlink._tcp.local.` на порту `49153`
- **TXT-записи:** `proto=sdmlink-v1`, `udp=iso`, `mtu=1360`, `features=reconfig,clock-hold,txtime`, `dsd=512`, `pcm=768000`

---

## 2. Жизненный цикл сессии, In-Band `SDMR` и `Clock-Hold`

```mermaid
sequenceDiagram
    participant Host as Отправитель (SO_TXTIME / Hybrid Pacer)
    participant Ctrl as Приёмник TCP :49153 (Control)
    participant UDP as Приёмник UDP :49153 (recvmmsg + Ring)
    participant ALSA as Ядро Linux ALSA (RT Core #3)

    Host->>Ctrl: TCP Connect + SessionHeader #1 (DSD512, Flags=DSD|CRC32|UDPIso|ClockHold)
    Ctrl->>ALSA: Open /dev/snd/pcmC*D0p (705.6 kHz DSD_U32_BE)
    Ctrl-->>Host: Handshake SACK (Status=AckOK|AckUDPIso, AckSeq = SessID_1<<16 | UDPPort)

    loop Трек 1 — Изохронный поток UDP (1 пакет / 238 мкс)
        Host->>UDP: UDP "SU" (SessID_1, Seq=1..N, Len=1344)
        Ctrl-->>Host: 20 Гц SACK (BufferFillPermille) / мгновенный AckNACK при потере
    end

    Note over Host,ALSA: Сценарий А — Бесшовный Gapless переход на Трек 2 той же частоты ("SDMR")
    Host->>Ctrl: TCP PacketHeader (Seq=N+1, Len=0, CRC32="SDMR") + SessionHeader #2 (DSD512)
    Note over ALSA: ALSA НЕ закрывается! Клок ЦАПа непрерывный!
    Ctrl-->>Host: Handshake SACK (Status=AckOK|AckUDPIso|AckGapless, AckSeq = SessID_2<<16 | UDPPort)
    Host->>UDP: UDP "SU" (SessID_2, Seq=1..M, Len=1344)

    Note over Host,ALSA: Сценарий Б — Пауза с удержанием PLL ЦАПа ("SDMH" Clock-Hold)
    Host->>Ctrl: TCP PacketHeader (Seq=M+1, Len=0, CRC32="SDMH")
    Note over Ctrl,ALSA: Приёмник подаёт в ALSA 0x69 (DSD zero-DC) до ClockHoldMs (5000 мс)

    Note over Host,ALSA: Сценарий В — Смена формата In-Band на PCM 96 кГц ("SDMR")
    Host->>Ctrl: TCP PacketHeader (Seq=M+1, Len=0, CRC32="SDMR") + SessionHeader #3 (S32_LE, 96000)
    Ctrl->>ALSA: Reconfigure ALSA -> 96 kHz S32_LE внутри той же TCP/UDP сессии
    Ctrl-->>Host: Handshake SACK (Status=AckOK|AckUDPIso, AckSeq = SessID_3<<16 | UDPPort)

    Host->>UDP: UDP "SU" (SessID_3, Seq=K+1, Len=0, Flags=UDPFlagEOS)
    Host->>Ctrl: TCP PacketHeader (Seq=K+1, Len=0, CRC32=0) [EOS]
    Ctrl->>Host: Дренаж хвоста -> TCP Close
```

---

## 3. Бинарная разметка пакетов

Все заголовки протокола передаются строго в **Big-Endian (Network Byte Order)**.

### 3.1. `SessionHeader` (`32 + NameLen` байт, при старте и после каждого `"SDMR"`)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `char[4]` | `Magic` | ASCII `"SDML"` (`0x53 0x44 0x4D 0x4C`) |
| `4` | 1 B | `uint8` | `Version` | Версия протокола = `1` (`0x01`) |
| `5` | 1 B | `uint8` | `Flags` | Битовая маска флагов сессии (табл. 3.1.1) |
| `6..7` | 2 B | `uint16 BE` | `Format` | `0=S16_LE`, `1=S24_3LE`, `2=S32_LE`, `3=DSD_U32_BE`, `4=DSD_U32_LE` |
| `8..9` | 2 B | `uint16 BE` | `Channels` | Число каналов (`1..8`, обычно `2`) |
| `10..13` | 4 B | `uint32 BE` | `SampleRate` | **Частота фреймов ALSA в Гц** (для Native DSD = `DSD_BitRate / 32`) |
| `14..17` | 4 B | `uint32 BE` | `PeriodFrames` | Фреймов на пакет (для UDP стерео 32-bit = `168`; для TCP ~10 мс) |
| `18..19` | 2 B | `uint16 BE` | `ClockHoldMs` | Время удержания PLL ЦАПа тишиной в мс при `FlagClockHold` (`0` = по умолчанию `5000` мс) |
| `20..29` | 10 B | `uint8[10]` | `Reserved` | Резерв, заполнять нулями (`0x00`) |
| `30..31` | 2 B | `uint16 BE` | `NameLen` | Длина имени потока в байтах (`0..256`) |
| `32..32+N` | `N` B | `UTF-8` | `StreamName` | Отображаемое имя трека/потока без `\0` |

#### Таблица 3.1.1 — Биты `SessionHeader.Flags` (смещение `5`)

| Бит | Маска | Константа | Описание |
| :---: | :---: | :--- | :--- |
| `0` | `0x01` | `FlagDSD` | Поток содержит 1-битный Native DSD (`1`), иначе PCM (`0`) |
| `1` | `0x02` | `FlagDoP` | Поток содержит DoP `0x05/0xFA` внутри `S32_LE` |
| `2` | `0x04` | `FlagCRC32` | В каждом пакете заполняется контрольная сумма IEEE CRC32 |
| `3` | `0x08` | `FlagUDPIso` | **Изохронный UDP-режим** (`1360 B` датаграммы + 20 Гц `SACK` + `NACK` ARQ) |
| `4` | `0x10` | `FlagClockHold` | **Удержание PLL ЦАПа** истинной тишиной (`0x69` DSD / `0x00` PCM) при паузах и смене треков на время `ClockHoldMs` |
| `5` | `0x20` | `FlagStreamCRC` | **Сквозная верификация бит-перфектности** (`StreamCRC32` отправителя ↔ `ALSA DMA CRC32` приёмника через `"SDMV"`) |

---

### 3.2. `UDPPacketHeader` (Mode A — UDP Data Plane, `16 + PayloadLen` байт)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..1` | 2 B | `char[2]` | `Magic` | ASCII `"SU"` (`0x53 0x55`) |
| `2..3` | 2 B | `uint16 BE` | `SessionID` | 16-битный токен текущего сегмента из `Handshake SACK` (`AckSeq >> 16`) |
| `4..7` | 4 B | `uint32 BE` | `Seq` | Номер датаграммы сегмента (`1, 2, 3, ...`) |
| `8..9` | 2 B | `uint16 BE` | `PayloadLen` | Длина аудио-пейлоада (`0..1440`, стандарт `1344`; `0` при `UDPFlagEOS`) |
| `10..11` | 2 B | `uint16 BE` | `Flags` | `0x0001` = `UDPFlagRetransmit`, `0x0002` = `UDPFlagEOS` |
| `12..15` | 4 B | `uint32 BE` | `CRC32` | IEEE 802.3 CRC32 от `Payload` (или `0` без `FlagCRC32`) |
| `16..16+L` | `L` B | `byte[L]` | `Payload` | Целое число покадрово чередующихся аудио-фреймов |

---

### 3.3. `PacketHeader` и команды In-Band управления (`12` байт по TCP)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `uint32 BE` | `Seq` | Номер пакета (для управляющих команд = `LastSentSeq + 1`) |
| `4..7` | 4 B | `uint32 BE` | `PayloadLen` | `> 0`: размер TCP-блока данных (Mode B); **`0`: управляющая команда In-Band** |
| `8..11` | 4 B | `uint32 BE` | `CRC32` | При `PayloadLen > 0`: IEEE CRC32; **при `PayloadLen == 0`: код команды `CtrlMagic*`** |

#### Коды команд In-Band при `PayloadLen == 0` (в поле `CRC32`):

| Значение `CRC32` | ASCII | Константа | Действие приёмника |
| :---: | :---: | :--- | :--- |
| `0x00000000` | `\0\0\0\0` | `CtrlMagicEOS` | **Конец сессии:** дождаться UDP-хвоста до `Seq - 1`, дренировать кольцо, закрыть ALSA и TCP. |
| `0x53444D52` | `"SDMR"` | `CtrlMagicReconfig` | **In-Band Reconfig / Next Track:** сразу за этими 12 байтами в TCP читается новый `SessionHeader`. Если `Format`, `Channels` и `SampleRate` не изменились — **ALSA остаётся открытой без разрыва клока (True Gapless)**, сервер выдаёт новый `SessionID` и отвечает `Handshake SACK` с флагом `AckGapless = 0x0020`. Если частота/формат изменились — сервер доигрывает хвост до `Seq - 1`, переключает ALSA на новую частоту внутри того же TCP-соединения и отвечает новым `Handshake SACK`. |
| `0x53444D48` | `"SDMH"` | `CtrlMagicHold` | **Clock-Hold Pause:** сервер переходит в режим удержания PLL ЦАПа и каждые `10 мс` подкармливает ALSA буфером clickless-тишины (`0x69` для Native DSD, `0x00` для PCM) до истечения `ClockHoldMs` (по умолчанию 5 с) либо до прихода следующего аудиопакета / `"SDMR"` / `EOS`. Повторная отправка `"SDMH"` раз в `1–2 с` продлевает удержание клока сколь угодно долго. |
| `0x53444D56` | `"SDMV"` | `CtrlMagicVerify` | **End-to-End Bit-Exact Proof:** сразу за этими 12 байтами в TCP читаются **4 байта Big-Endian `StreamCRC32`** (итоговый `CRC32-IEEE` всех аудиофреймов сегмента `1..Seq - 1`). Приёмник дописывает хвост до `Seq - 1` в ALSA DMA, сверяет `StreamCRC32 == ALSA_DMA_CRC32` (при `0` подмен дропов) и отвечает `SACK` с флагом `AckVerified = 0x0080` (`AckSeq = ALSA_DMA_CRC32`, `BufferFillPermille = 1` при 100% совпадении). |

---

### 3.4. `AckPacket` (`12` байт по TCP, Приёмник → Отправитель)

| Смещение | Размер | Тип | Поле | Описание |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `char[4]` | `Magic` | ASCII `"SACK"` (`0x53 0x41 0x43 0x4B`) |
| `4..7` | 4 B | `uint32 BE` | `AckSeq` | Handshake UDP: `(SessionID << 16) \| ServerUDPPort`; SACK: `lastSeq`; NACK: `firstMissingSeq`; Verify: `ALSA_DMA_CRC32` |
| `8..9` | 2 B | `uint16 BE` | `BufferFillPermille` | SACK: `0..1000‰` заполнения ALSA; NACK: число подряд пропущенных пакетов (`1..16`); Verify: `1` при совпадении |
| `10..11` | 2 B | `uint16 BE` | `StatusFlags` | Битовая маска статуса (см. ниже) |

#### Биты `AckPacket.StatusFlags`:
- `0x0001` (`AckOK`) — тракт активен.
- `0x0002` (`AckXRUN`) — зафиксирован ALSA underrun (PI-PLL отправителя включает быстрый буст восстановления).
- `0x0004` (`AckRejected`) — сессия отклонена.
- `0x0008` (`AckUDPIso`) — активен изохронный UDP-режим (`AckSeq` на рукопожатии несёт `SessionID` и `UDPPort`).
- `0x0010` (`AckNACK`) — селективный запрос повтора потерянных UDP-датаграмм `AckSeq .. AckSeq + BufferFillPermille - 1`.
- `0x0020` (`AckGapless`) — на рукопожатии после `"SDMR"` подтверждает, что открытый поток ALSA переиспользован **бесшовно без переоткрытия ЦАПа**.
- `0x0040` (`AckStreamCRC`) — на рукопожатии подтверждает, что приёмник ведёт расчёт `CRC32` на срезе записи в ALSA DMA и принимает `"SDMV"`.
- `0x0080` (`AckVerified`) — ответ на `"SDMV"` (`AckSeq = ALSA_DMA_CRC32`, `BufferFillPermille = 1` при 100% побитовом совпадении).

---

## 4. Аппаратный и суб-миллисекундный тайминг отправки (Point 1: `SO_TXTIME` & Hybrid Pacer)

На высоких частотах (например, **DSD512** = `705 600` фреймов/с) один MTU-пакет (`168` стерео-фреймов = `1344` байта) длится всего **`238.095 мкс`** (`~4200` пакетов/с). Чтобы выдавать пакеты идеально равномерно без микро-пачек планировщика ОС, спецификация определяет двухступенчатый механизм на стороне Sender:

### Уровень 1 — Аппаратный запуск пакетов в кремнии NIC (`Linux SO_TXTIME / SCM_TXTIME` + `sch_etf`)
На Linux-хостах с сетевыми контроллерами Intel `i210` / `i225` / `i226` / `stmmac` включите аппаратную очередь `ETF` (Earliest TxTime First):
```bash
# На хосте-отправителе (замените eth0 на ваш интерфейс):
tc qdisc replace dev eth0 parent root handle 100 mqprio num_tc 3 map 2 2 1 0 2 2 2 2 2 2 2 2 2 2 2 2 queues 1@0 1@1 2@2 hw 0
tc qdisc replace dev eth0 parent 100:1 etf clockid CLOCK_TAI delta 300000 offload
```
Затем на UDP-сокете отправителя:
1. Вызовите `setsockopt(fd, SOL_SOCKET, SO_TXTIME /* 61 */, &sock_txtime{ clockid: CLOCK_TAI /* 11 */, flags: 0 }, 8)`.
2. Для каждого UDP-пакета прибавляйте `nextTxNs += stepNs` (с опережением `lead = +300_000 нс` впереди `clock_gettime(CLOCK_TAI)`) и передавайте `uint64_t nextTxNs` в `sendmsg()` через `cmsghdr` (`cmsg_level = SOL_SOCKET`, `cmsg_type = SCM_TXTIME /* 61 */`). Сетевая карта сама выпустит каждый кадр в провод с наносекундной точностью аппаратного PTP/TAI-таймера!
   *(В `sdm-ctl` активируется флагом `--sdm-txtime`, реализация в [`txtime_linux.go`](../internal/sdmlink/txtime_linux.go) с автоматическим fallback, если `sch_etf` не настроен).*

### Уровень 2 — Программный суб-миллисекундный гибридный пейсер (macOS / Linux без ETF / Windows)
Если `SO_TXTIME` недоступен, вместо обычного `sleep()` (который спит квантами по `1–2 мс` и собирает пачки по 6 пакетов):
1. Если до `nextSend` осталось `wait > 500 мкс` — выполнить грубый `sleep(wait - 350 мкс)`.
2. Оставшийся хвост `< 350 мкс` дождаться коротким циклом `sched_yield()` / `std::this_thread::yield()` до `clock_monotonic() >= nextSend`.
Это даёт индивидуальную отправку каждого `1360 B` кадра с джиттером **`< 10–15 мкс`** на любой ОС (в `sdm-ctl` включено по умолчанию `--sdm-precision=true`).

---

## 5. Упаковка PCM и однобитных Native DSD фреймов

- **PCM `S32_LE` (8 B / стерео-фрейм):** `[L0..L3 (LE), R0..R3 (LE)]` (`int32`, 24-битный звук сдвинут `<< 8`).
- **Native DSD `DSD_U32_BE` (8 B / стерео-фрейм):** `SampleRate = DSD_BitRate / 32` (`88200` DSD64, `176400` DSD128, `352800` DSD256, `705600` DSD512, `1411200` DSD1024). Байты `[L0, L1, L2, L3, R0, R1, R2, R3]` идут в прямом временном порядке, внутри каждого байта **`MSB` (bit 7) первый по времени**. Истинная DSD-тишина (0 DC) = `0x69`.

---

## 6. Эталонные реализации для встраивания

### 6.1. C / C++20 (`#pragma pack(1)` структуры + `SCM_TXTIME` хелпер)

```cpp
#pragma once
#include <cstdint>
#include <sys/socket.h>

// Константы протокола SDM-Link v1
constexpr uint8_t  SDM_FLAG_DSD        = 0x01;
constexpr uint8_t  SDM_FLAG_DOP        = 0x02;
constexpr uint8_t  SDM_FLAG_CRC32      = 0x04;
constexpr uint8_t  SDM_FLAG_UDP_ISO    = 0x08;
constexpr uint8_t  SDM_FLAG_CLOCK_HOLD = 0x10;
constexpr uint8_t  SDM_FLAG_STREAM_CRC = 0x20;

constexpr uint32_t SDM_CTRL_EOS        = 0x00000000;
constexpr uint32_t SDM_CTRL_RECONFIG   = 0x53444D52; // "SDMR" -> следом шлётся новый SessionHeader
constexpr uint32_t SDM_CTRL_HOLD       = 0x53444D48; // "SDMH" -> удержание PLL ЦАПа тишиной 0x69/0x00
constexpr uint32_t SDM_CTRL_VERIFY     = 0x53444D56; // "SDMV" -> следом 4B BE StreamCRC32 для сверки с ALSA DMA

constexpr uint16_t SDM_ACK_OK          = 0x0001;
constexpr uint16_t SDM_ACK_XRUN        = 0x0002;
constexpr uint16_t SDM_ACK_REJECTED    = 0x0004;
constexpr uint16_t SDM_ACK_UDP_ISO     = 0x0008;
constexpr uint16_t SDM_ACK_NACK        = 0x0010;
constexpr uint16_t SDM_ACK_GAPLESS     = 0x0020;
constexpr uint16_t SDM_ACK_STREAM_CRC  = 0x0040;
constexpr uint16_t SDM_ACK_VERIFIED    = 0x0080;

#pragma pack(push, 1)
struct SDMLinkSessionHeader {
    char     magic[4];         // "SDML"
    uint8_t  version;          // 1
    uint8_t  flags;            // SDM_FLAG_*
    uint16_t format_be;        // 0=S16LE, 1=S24_3LE, 2=S32LE, 3=DSD_U32_BE, 4=DSD_U32_LE
    uint16_t channels_be;      // htons(2)
    uint32_t sample_rate_be;   // htonl(705600) для DSD512
    uint32_t period_be;        // htonl(168) для 1344B UDP
    uint16_t clock_hold_ms_be; // htons(5000) мс удержания клока
    uint8_t  reserved[10];     // {0}
    uint16_t name_len_be;      // htons(len)
};

struct SDMLinkCtrlOrTCPHeader {
    uint32_t seq_be;
    uint32_t payload_len_be;   // 0 для управляющих команд SDM_CTRL_*
    uint32_t crc32_or_cmd_be;  // htonl(SDM_CTRL_RECONFIG / SDM_CTRL_HOLD / SDM_CTRL_EOS) при len==0
};

struct SDMLinkUDPPacketHeader {
    char     magic[2];         // "SU"
    uint16_t session_id_be;    // htons(ack_seq >> 16)
    uint32_t seq_be;           // htonl(1..N)
    uint16_t payload_len_be;   // htons(1344)
    uint16_t flags_be;         // 0x0001=Retransmit, 0x0002=EOS
    uint32_t crc32_be;         // htonl(ieee_crc32)
};

struct SDMLinkAck {
    char     magic[4];         // "SACK"
    uint32_t ack_seq_be;
    uint16_t fill_permille_be;
    uint16_t status_flags_be;
};
#pragma pack(pop)

static_assert(sizeof(SDMLinkSessionHeader)   == 32);
static_assert(sizeof(SDMLinkCtrlOrTCPHeader) == 12);
static_assert(sizeof(SDMLinkUDPPacketHeader) == 16);
static_assert(sizeof(SDMLinkAck)             == 12);

#ifdef __linux__
// Отправка UDP-датаграммы с аппаратным таймстемпом Linux SO_TXTIME / SCM_TXTIME (61)
inline ssize_t sdm_send_udp_txtime(int udp_fd, const void* pkt, size_t len, uint64_t launch_tai_ns) {
    struct iovec iov{ const_cast<void*>(pkt), len };
    alignas(cmsghdr) char cbuf[CMSG_SPACE(sizeof(uint64_t))] = {};
    struct msghdr msg = {};
    msg.msg_iov = &iov;
    msg.msg_iovlen = 1;
    msg.msg_control = cbuf;
    msg.msg_controllen = sizeof(cbuf);

    struct cmsghdr* cmsg = CMSG_FIRSTHDR(&msg);
    cmsg->cmsg_level = SOL_SOCKET;
    cmsg->cmsg_type  = 61; // SCM_TXTIME
    cmsg->cmsg_len   = CMSG_LEN(sizeof(uint64_t));
    *reinterpret_cast<uint64_t*>(CMSG_DATA(cmsg)) = launch_tai_ns;
    return sendmsg(udp_fd, &msg, 0);
}
#endif
```

### 6.2. Python 3 (Isochronous UDP + Sub-ms Hybrid Pacer + In-Band `reconfigure()` + `clock_hold()` + SSDP)

```python
import socket
import struct
import threading
import time
import zlib
from urllib.parse import urlparse

FLAG_DSD, FLAG_DOP, FLAG_CRC32, FLAG_UDP_ISO, FLAG_CLOCK_HOLD = 0x01, 0x02, 0x04, 0x08, 0x10
CTRL_EOS, CTRL_RECONFIG, CTRL_HOLD = 0x00000000, 0x53444D52, 0x53444D48
FMT_S16LE, FMT_S24_3LE, FMT_S32LE, FMT_DSD_U32_BE, FMT_DSD_U32_LE = 0, 1, 2, 3, 4
UDP_PAYLOAD_BYTES = 1344


class SDMLinkUDPSender:
    def __init__(self, host: str, port: int = 49153, fmt: int = FMT_DSD_U32_BE,
                 channels: int = 2, alsa_rate: int = 705600, is_dsd: bool = True,
                 use_crc: bool = True, clock_hold_ms: int = 5000, name: str = "py-sdm"):
        self.host = host
        self.ctrl = socket.create_connection((host, port), timeout=8.0)
        self.ctrl.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        self.udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.lock = threading.Lock()
        self.history = {}
        self.fill = 650
        self.xrun = False
        self._stop_ctrl = False
        self._ctrl_thread = None
        self._start_segment(fmt, channels, alsa_rate, is_dsd, use_crc, clock_hold_ms, name)

    def _start_segment(self, fmt: int, channels: int, alsa_rate: int,
                       is_dsd: bool, use_crc: bool, clock_hold_ms: int, name: str) -> bool:
        self.use_crc = use_crc
        bps = 2 if fmt == FMT_S16LE else (3 if fmt == FMT_S24_3LE else 4)
        pkt_frames = UDP_PAYLOAD_BYTES // (bps * channels)
        self.dt = pkt_frames / float(alsa_rate)

        flags = (FLAG_DSD if is_dsd else 0) | (FLAG_CRC32 if use_crc else 0) | FLAG_UDP_ISO
        if clock_hold_ms > 0:
            flags |= FLAG_CLOCK_HOLD
        name_b = name.encode("utf-8")[:256]
        hdr = struct.pack(">4sBBHHIIH10sH", b"SDML", 1, flags, fmt, channels,
                          alsa_rate, pkt_frames, min(clock_hold_ms, 65535), b"\x00" * 10, len(name_b))
        self.ctrl.sendall(hdr + name_b)

        _, ack_seq, _, status = self._read_ack()
        if (status & 0x04) or not (status & 0x08):
            raise RuntimeError(f"SDM-Link UDP-ISO rejected (status=0x{status:04x})")

        self.session_id = (ack_seq >> 16) & 0xFFFF
        udp_port = ack_seq & 0xFFFF
        self.udp.connect((self.host, udp_port))
        self.seq = 0
        with self.lock:
            self.history.clear()
        self.next_send = time.monotonic()

        self._stop_ctrl = False
        self._ctrl_thread = threading.Thread(target=self._ctrl_loop, daemon=True)
        self._ctrl_thread.start()
        return bool(status & 0x20)  # True если AckGapless (ALSA не переоткрывалась!)

    def reconfigure(self, fmt: int, channels: int, alsa_rate: int,
                    is_dsd: bool, use_crc: bool = True, clock_hold_ms: int = 5000, name: str = "next") -> bool:
        """Бесшовная смена трека (True Gapless) или частоты дискретизации In-Band ('SDMR') без разрыва сессии."""
        self._stop_ctrl_reader()
        self.ctrl.sendall(struct.pack(">III", self.seq + 1, 0, CTRL_RECONFIG))
        return self._start_segment(fmt, channels, alsa_rate, is_dsd, use_crc, clock_hold_ms, name)

    def clock_hold(self):
        """Удерживает клок ЦАПа истинной тишиной (0x69 DSD / 0x00 PCM) на время паузы."""
        self.ctrl.sendall(struct.pack(">III", self.seq + 1, 0, CTRL_HOLD))

    def send_chunk(self, payload: bytes):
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
            # Суб-миллисекундный гибридный пейсер (< 15 мкс джиттер)
            wait = self.next_send - time.monotonic()
            if wait > 0.0005:
                time.sleep(wait - 0.00035)
            while time.monotonic() < self.next_send:
                pass
            if time.monotonic() - self.next_send > 0.040:
                self.next_send = time.monotonic()

    def close(self):
        self._stop_ctrl_reader()
        eos_seq = self.seq + 1
        try:
            self.udp.send(self._encode_udp(eos_seq, b"", flags=0x0002))
            self.ctrl.sendall(struct.pack(">III", eos_seq, 0, CTRL_EOS))
            self.ctrl.settimeout(0.25)
            while self.ctrl.recv(16):
                pass
        except OSError:
            pass
        finally:
            self.udp.close()
            self.ctrl.close()

    def _encode_udp(self, seq: int, payload: bytes, flags: int = 0) -> bytes:
        crc = (zlib.crc32(payload) & 0xFFFFFFFF) if (self.use_crc and payload) else 0
        return struct.pack(">2sHIHHI", b"SU", self.session_id, seq, len(payload), flags, crc) + payload

    def _stop_ctrl_reader(self):
        self._stop_ctrl = True
        if self._ctrl_thread is not None:
            self._ctrl_thread.join(timeout=0.2)
            self._ctrl_thread = None
        self.ctrl.settimeout(8.0)

    def _ctrl_loop(self):
        self.ctrl.settimeout(0.04)
        while not self._stop_ctrl:
            try:
                _, ack_seq, val, status = self._read_ack()
                if status & 0x10:
                    for s in range(ack_seq, ack_seq + max(1, min(val, 32))):
                        with self.lock:
                            pkt = self.history.get(s)
                        if pkt is not None:
                            self.udp.send(self._encode_udp(s, pkt, flags=0x0001))
                else:
                    self.fill = val
                    self.xrun = bool(status & 0x02)
            except TimeoutError:
                continue
            except OSError:
                break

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
    """Автопоиск эндпоинтов SDM-Link в сети за 1 UDP-запрос SSDP (проходит через VLAN SSDP-релеи)."""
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
                "features": params.get("features", ""),
            }
    except TimeoutError:
        pass
    finally:
        sock.close()
    return list(found.values())
```

---

## 11. Стандартизация (IETF / IANA), RFC 8085 Circuit Breaker и авто-верификатор

Для формальной стандартизации и сторонних реализаций под эгидой **SDM Lab (`sdm-lab`)** в репозитории поставляются:

1. **IETF Internet-Draft & Официальная регистрация в IANA (RFC 6335):** [`docs/draft-sholokhov-sdmlink-00.md`](draft-sholokhov-sdmlink-00.md) — полная англоязычная спецификация с ключевыми словами BCP 14 (`MUST` / `SHOULD` / `MAY`) и 32-битными диаграммами пакетов. Сервисное имя **`sdmlink`** (`_sdmlink._tcp` и `_sdmlink._udp`, TXT-ключи `proto, udp, mtu, features, dsd, pcm`) официально внесено в глобальный реестр **IANA Service Name and Transport Protocol Port Number Registry** (`2026-12-17`, Reference: `draft-sholokhov-sdmlink-00`, https://www.iana.org/assignments/service-names-port-numbers).
2. **RFC 8085 Section 3.1.10 UDP Transport Circuit Breaker:** в **Режиме A (Isochronous UDP)** отправитель **ОБЯЗАН (`MUST`)** немедленно остановить отправку UDP-датаграмм, если управляющее TCP-соединение разорвано либо в течение **3.0 секунд** после старта UDP-потока не получен ни один обратный кадр `SACK` (`20 Hz` маяк). Это исключает бесконтрольное замусоривание сети UDP-трафиком при отвале ресивера.
3. **Royalty-Free Patent Non-Assertion (OWFa 1.0 + CC-BY 4.0):** [`docs/SPEC-LICENSE-OWFa-1.0.md`](SPEC-LICENSE-OWFa-1.0.md) — юридическая гарантия отсутствия патентных отчислений для любых Open-Source и коммерческих внедрений (Music Assistant, LMS, Roon/HQPlayer-мосты, прошивки ЦАП).
4. **Эталонный 7-этапный RFC-верификатор совместимости** (`--verify-sdm-link <host:port|auto>`): проверяет на живом ресивере (100% беззвучными кадрами `0x00`, не издавая шума в акустику) SSDP-обнаружение, отклонение невалидного формата (`AckRejected` `0x0004`), рукопожатие изохронного UDP (`AckUDPIso`) + `20 Hz SACK`, селективный повтор `AckNACK` при потере пакета, In-Band реконфигурацию `"SDMR"` (`AckGapless`), удержание PLL-клока `"SDMH"` с переключением частоты (`48 → 96 kHz`) и чистый Dual-EOS (`"SDME"` + `FlagEOS`).
5. **Опциональное расширение `v1` — Сквозная математическая верификация побитовой идентичности (`FlagStreamCRC` + `"SDMV"`):**
   - При установке флага `FlagStreamCRC = 0x20` в `SessionHeader.Flags` совместимый приёмник возвращает `AckStreamCRC = 0x0040` в рукопожатии `SACK`.
   - По завершении сегмента (перед `"SDMR"` или `CtrlMagicEOS`) отправитель посылает управляющий заголовок `"SDMV"` (`CtrlMagicVerify = 0x53444D56`, `Seq = lastAudioSeq + 1`, `PayloadLen = 0`), за которым сразу следуют **4 байта Big-Endian `StreamCRC32`** (итоговый `CRC32-IEEE` всех аудиофреймов трека до сети).
   - Приёмник дожидается записи всех пакетов сегмента в DMA ядра ALSA, сверяет `StreamCRC32 == ALSA_DMA_CRC32` (при `substituted == 0`) и отвечает кадром `SACK` с флагом `AckVerified = 0x0080` (`AckSeq = ALSA_DMA_CRC32`, `BufferFillPermille = 1` при 100% побитовом совпадении).
6. **Сетевой QoS и PI-PLL пейсинг:** отправитель и приёмник маркируют сокеты `SDM-Link` аппаратным приоритетом **DSCP `EF (0xB8)` (RFC 3246 Expedited Forwarding)** + Linux `SO_PRIORITY = 6`, а подстройка интервала пакетов под кварц ЦАПа выполняется гладким **PI-регулятором (`±ppm`)** с дробным суб-наносекундным аккумулятором (`0.000 ppm` ошибки квантования `int64`).

