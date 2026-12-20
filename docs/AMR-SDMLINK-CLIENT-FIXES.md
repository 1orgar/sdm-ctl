# ТЗ на доработку клиента `SDM-Link v1` в AMR (macOS, DSD128 / DSD256 / DSD512)

> Документ подготовлен по результатам снятия живой телеметрии с референсного эндпоинта **`sdm-ctl v0.8.1+` (NanoPi NEO3 · ARM64 Linux `6.18` · Topping E30 II Lite `UAC2 ASYNC 0x81`)** при стриминге `Native DSD512` (`DSD_U32_BE`, `705 600` фреймов/с = `22.5792 MHz`, `4 200` UDP-пакетов/с = `5.64 МБ/с`) из **AMR (`macOS`)**.

---

## 1. Диагноз по снятой телеметрии с NanoPi

Во время воспроизведения `DSD512` из AMR на ресивере `sdm-ctl` зафиксированы следующие метрики:

- `transport`: `udp-iso` (`1360 B` датаграммы = `16 B "SU"` + `1344 B` = `168` стерео-фреймов)
- `usb_health.feedback_hz`: `705 619.14 Hz` (`+27.1 ppm` — кварц ЦАПа фактически потребляет данные **быстрее** номинала `705 600 Hz`)
- **`determinism.max_read_wait_us`: `488 000 µs` (`488 мс` тишины между пачками пакетов от клиента!)**
- **Симптом в UI:** заполнение буфера ALSA (`280 мс`) при каждом залпе мгновенно взлетает **под `100%`**, а в паузе до следующего свёрточного блока просаживается вниз.

### Три корневые причины на стороне клиента AMR (macOS):
1. **Залповая отправка из DSP-блока (`Sinc-M 262k` + `7EC`):** крупный блок конвольвера/модулятора (`16 384 .. 22 050` входных PCM-фреймов $\times 16 = 262\,144 .. 352\,800$ фреймов DSD512 = **`371 .. 500 мс` = `1 560 .. 2 100` UDP-датаграмм = `2.1 .. 2.8 МБ`**) выстреливается в UDP-сокет пачкой сразу по готовности FFT/SDM, вместо равномерной раздачи по времени.
2. **Коалесценция таймеров ядра macOS (XNU) на суб-миллисекундных интервалах:** на `DSD512` интервал одного пакета равен **`238.095238 мкс`**. Стандартные `usleep()` / `nanosleep()` / `DispatchSourceTimer` / `Task.sleep` на macOS без `THREAD_TIME_CONSTRAINT_POLICY` округляются ядром до `1.0–1.5 мс`, после чего клиент пытается «догнать» расписание залпом пакетов.
3. **Усечение интервала до целых микросекунд + жёсткая реакция на `SACK`:**
   - При расчёте шага в целых микросекундах (`168 * 1_000_000 / 705_600 = 238 µs` вместо `238.095238 µs`) теряются **`95.238 нс` на каждом пакете**, что создаёт постоянный перегон **`+400.16 ppm`** и гарантированно упирает буфер ресивера в `100%`.
   - При ступенчатой (bang-bang) реакции на `SACK.BufferFillPermille` возникают качели `100% → пауза → просадка`.

---

## 2. Целевая архитектура `SDM-Link` Sender в AMR

```text
[CoreAudio Capture / File Decoder]
              │
              ▼
   [Sinc-M 262k + 7EC DSD512]   (считает крупными блоками по 100–400 мс)
              │
              ▼  push(block) — без сетевых вызовов!
  ┌───────────────────────────┐
  │  Lock-Free SPSC AudioRing │  (8 MiB = ~1.48 с DSD512 запаса на Mac)
  └───────────────────────────┘
              │
              ▼  pop(1..4 × 1344 B каждые ~952.38 мкс)
  ┌───────────────────────────┐
  │  Mach RT UDP Pacer Thread │◀── PI-PLL (adjPPM) ◀── 20 Hz TCP "SACK"
  │  (mach_wait_until + Carry)│─── 256-slot History ◀── TCP "AckNACK" ARQ
  └───────────────────────────┘
              │
              ▼  sendto() DSCP EF (0xB8), 1..4 пакета за тик (~1 мс)
       [UDP :49153 → sdm-ctl]
```

---

## 3. Что конкретно внедрить в код AMR (5 пунктов)

### Пункт 1. Развязывающий SPSC Ring Buffer (`8 MiB`) между `7EC` и сетью
- Поток DSP (`Sinc-M` / `7EC`) **никогда не вызывает `sendto()` напрямую**. Он пишет готовые интерливнутые фреймы (`DSD_U32_BE` или `S32_LE`) в кольцевой буфер размером **`8 MiB`** (`8 * 1024 * 1024`, выровненный кратно `1344` байтам: например `6240 * 1344 = 8 386 560 B` = `~1.48 с` DSD512).
- Если вход в AMR — **локальный файл / трек**, декодер/DSP подкачивает `AudioRing`, когда в нём свободно `>= 1` DSP-блока (backpressure по свободному месту в `AudioRing`, который сам дренируется со скоростью кварца ЦАПа!).
- Если вход в AMR — **живой захват CoreAudio (Apple Music Live)**, см. **Пункт 4.2** ниже.
- Перед стартом отправки первой датаграммы нового трека дождитесь накопления в `AudioRing` минимум **`80–120 мс`** готовых данных (или `EOS` для коротких файлов), чтобы исключить стартовую голодовку сразу после рукопожатия.

---

### Пункт 2. Микро-батчинг `~1 мс` (`1..4` пакета за тик) + Mach Real-Time Thread на macOS
Чтобы планировщик macOS XNU работал с идеальным шагом **`~0.95–1.9 мс`** на любой частоте вплоть до `DSD1024`, отправляйте по `batchPkts` датаграмм за один тик таймера:

| Режим (`SampleRate` фреймов/с) | Длительность 1 пакета (`168` фреймов) | `batchPkts` за 1 тик | Период тика `mach_wait_until` | Байтов за тик в LAN |
| :--- | :---: | :---: | :---: | :---: |
| `PCM 44.1–96k` / `DSD64 (88.2k)` | `1.75 – 3.81 мс` | **`1` пакет** | `1.75 – 3.81 мс` | `1 360 B` |
| `PCM 176.4–192k` / `DSD128 (176.4k)` | `875 – 952.38 мкс` | **`1` пакет** | `875 – 952.38 мкс` | `1 360 B` |
| `PCM 352.8–384k` / `DSD256 (352.8k)` | `437.5 – 476.19 мкс` | **`2` пакета** | **`875 – 952.38 мкс`** | `2 720 B` |
| `PCM 705.6–768k` / **`DSD512 (705.6k)`** | `218.75 – 238.095 мкс` | **`4` пакета** | **`875 – 952.38 мкс`** | `5 440 B` |
| `DSD1024 (1411.2k)` | `119.048 мкс` | **`8` пакетов** | **`952.38 мкс`** | `10 880 B` |

Правило выбора `batchPkts` в коде:
```cpp
int chooseBatchPackets(uint32_t sampleRate, uint32_t framesPerPkt /* 168 */) {
    // Целевой шаг просыпания потока на macOS >= 850 мкс:
    double singleNs = (double(framesPerPkt) * 1e9) / double(sampleRate);
    int batch = int(std::ceil(850000.0 / singleNs));
    return std::clamp(batch, 1, 8);
}
```

#### Включение `THREAD_TIME_CONSTRAINT_POLICY` + точное ожидание на Apple Silicon / Intel:
```cpp
#include <mach/mach.h>
#include <mach/mach_time.h>
#include <pthread.h>

static mach_timebase_info_data_t g_tb = {0, 0};

static inline uint64_t nsToAbs(uint64_t ns) {
    if (g_tb.denom == 0) mach_timebase_info(&g_tb);
    return (ns * g_tb.denom) / g_tb.numer;
}

static inline uint64_t absToNs(uint64_t absTicks) {
    if (g_tb.denom == 0) mach_timebase_info(&g_tb);
    return (absTicks * g_tb.numer) / g_tb.denom;
}

void promoteSenderThreadToMachRT() {
    thread_time_constraint_policy_data_t pol;
    pol.period      = uint32_t(nsToAbs(1000000)); // 1.0 ms
    pol.computation = uint32_t(nsToAbs(150000));  // 150 µs
    pol.constraint  = uint32_t(nsToAbs(500000));  // 500 µs max lateness
    pol.preemptible = TRUE;
    thread_policy_set(
        mach_thread_self(),
        THREAD_TIME_CONSTRAINT_POLICY,
        reinterpret_cast<thread_policy_t>(&pol),
        THREAD_TIME_CONSTRAINT_POLICY_COUNT
    );
}

// Гибридное ожидание до targetAbsTicks с джиттером < 10 мкс:
void waitUntilPrecision(uint64_t targetAbsTicks) {
    uint64_t margin = nsToAbs(120000); // последние 120 мкс докручиваем yield-спином
    uint64_t now = mach_continuous_time();
    if (targetAbsTicks <= now) return;
    if (targetAbsTicks - now > margin) {
        mach_wait_until(targetAbsTicks - margin);
    }
    while (mach_continuous_time() < targetAbsTicks) {
        sched_yield();
    }
}
```

---

### Пункт 3. Суб-наносекундный аккумулятор `fracCarryNs` (`0.000 ppm` ошибки округления)
Никогда не округляйте длительность пакета к целым микросекундам или целым наносекундам без переноса дробного остатка:

```cpp
struct SubNsClock {
    double   fracCarryNs = 0.0;
    uint64_t nextAbs     = 0;

    uint64_t advance(uint32_t framesSent, uint32_t sampleRate, double adjPPM) {
        // +adjPPM => ускориться (интервал короче); -adjPPM => замедлиться (интервал длиннее)
        double exactNs  = (double(framesSent) * 1e9) / double(sampleRate);
        double scaledNs = exactNs * (1.0 - adjPPM * 1e-6) + fracCarryNs;
        if (scaledNs < 1000.0) scaledNs = 1000.0;

        int64_t stepNs = llround(scaledNs);
        fracCarryNs    = scaledNs - double(stepNs);

        uint64_t now = mach_continuous_time();
        uint64_t stepAbs = nsToAbs(uint64_t(stepNs));
        if (nextAbs == 0) {
            nextAbs = now + stepAbs;
        } else {
            nextAbs += stepAbs;
            // Если поток отставал более чем на 15 мс, не копим лавину долга (не стреляем залпом!):
            uint64_t maxLag = nsToAbs(15000000);
            if (now > nextAbs && (now - nextAbs) > maxLag) {
                nextAbs = now;
            }
        }
        return nextAbs;
    }
};
```
> **Обратите внимание на анти-залповый предохранитель `maxLag = 15 ms`:** если macOS задержала поток, сброс `nextAbs = now` при отставании `> 15 мс` запрещает пейсеру выстреливать гигантскую очередь «просроченных» пакетов одним залпом со скоростью 1 Гбит/с!

---

### Пункт 4. Гладкий PI-PLL регулятор по `20 Hz SACK` (`BufferFillPermille`)

#### 4.1. Режим воспроизведения файлов / буферизируемых потоков (ЦАП — единственный Master Clock)
Целевая точка удержания буфера ресивера — **`600‰` (`60.0%`)**:

```cpp
struct SDMLinkPIPacer {
    double targetPermille = 600.0;
    double integralPPM    = 0.0;
    double currentAdjPPM  = 0.0;
    double lastBeaconSec  = 0.0;
    bool   hasBeacon      = false;

    double onSackBeacon(uint16_t fillPermille, uint16_t statusFlags, double nowSec) {
        // Игнорируем кадры NACK и SDMV-верификации (в них BufferFillPermille несёт служебный смысл!)
        if (statusFlags & (0x0010 /* AckNACK */ | 0x0080 /* AckVerified */)) {
            return currentAdjPPM;
        }
        if (statusFlags & 0x0002 /* AckXRUN */) {
            currentAdjPPM = 55000.0; // +5.5% плавный разгон после XRUN
            lastBeaconSec = nowSec;
            hasBeacon = true;
            return currentAdjPPM;
        }
        if (fillPermille == 0 && !hasBeacon) {
            return 0.0;
        }

        double dt = (hasBeacon && (nowSec - lastBeaconSec) > 0.005 && (nowSec - lastBeaconSec) < 0.5)
                        ? (nowSec - lastBeaconSec)
                        : 0.050;
        lastBeaconSec = nowSec;
        hasBeacon = true;

        double fill = std::min<double>(1000.0, double(fillPermille));

        // Холодный старт (< 220‰): мягко наполняем подушку до рабочей зоны
        if (fill > 0.0 && fill < 220.0) {
            double deficit = (220.0 - fill) / 220.0;
            currentAdjPPM = 15000.0 + deficit * 40000.0;
            return currentAdjPPM;
        }
        // Верхний предохранитель (>= 880‰): плавно стравливаем лишний буфер к 600‰ без жёстких пауз
        if (fill >= 880.0) {
            currentAdjPPM = -35000.0; // -3.5% темпа
            return currentAdjPPM;
        }

        double err = targetPermille - fill; // >0 когда буфер ниже 600‰, <0 когда выше 600‰
        integralPPM = std::clamp(integralPPM + err * 2.2 * dt, -1800.0, 1800.0);
        currentAdjPPM = std::clamp(err * 10.0 + integralPPM, -15000.0, 15000.0);
        return currentAdjPPM;
    }
};
```
> **Критическая деталь парсинга `SACK`:** обязательно проверяйте, что `(statusFlags & (AckNACK | AckVerified)) == 0` перед подачей `BufferFillPermille` в PI-регулятор! В кадрах `AckNACK (0x0010)` поле `BufferFillPermille` означает **число пропущенных пакетов (`1..16`)**, а не заполнение буфера — если скормить `1` в регулятор как `0.1%` буфера, клиент ошибочно включит аварийный разгон и забьёт буфер до `100%`!

#### 4.2. Особенность Live-захвата CoreAudio (Apple Music Live → DSD512)
В режиме живого захвата с виртуального аудиоустройства macOS входной поток уже тактируется системными часами Mac (`1.000x` CoreAudio), а выход на NanoPi — кварцем ЦАПа (`1.000x ± 30..100 ppm`):
1. **Пока `AudioRing` на Mac не пуст**, UDP-пейсер выдаёт пакеты строго по PI-PLL от `SACK` (`600‰` на ресивере) — на NanoPi буфер всегда стоит ровно на **`60%`** без пилы и без залпов по `488 мс`.
2. Если часы Mac чуть медленнее ЦАПа (как с Topping E30 II Lite `+27.1 ppm`), `AudioRing` на Mac будет стремиться к минимальной задержке — поэтому:
   - либо слегка подстраивайте шаг ресемплера `Sinc-M` на величину `-integralPPM` (`±50 ppm` — это `0.00005` сдвига фазы полифазного Sinc-интерполятора, абсолютно прозрачно и математически устраняет расхождение двух несинхронных кварцев навсегда!),
   - либо держите стартовый запас `~150 мс` в `AudioRing` (на 4-минутном треке `27 ppm` составят всего `6.5 мс` дрейфа, которые целиком поглощаются этим запасом без единого срыва!).

---

### Пункт 5. Сетевой QoS (`DSCP EF 0xB8`), история `NACK` (512 слотов) и `"SDMV"` Bit-Exact Proof

1. **Маркировка сокетов на macOS (`DSCP EF = 0xB8` + крупный `SO_SNDBUF`):**
   ```cpp
   int tos = 0xB8; // DSCP EF (46 << 2), RFC 3246 Expedited Forwarding
   setsockopt(udpFd, IPPROTO_IP, IP_TOS, &tos, sizeof(tos));
   setsockopt(tcpFd, IPPROTO_IP, IP_TOS, &tos, sizeof(tos));

   int sndBuf = 2 * 1024 * 1024; // 2 MiB
   setsockopt(udpFd, SOL_SOCKET, SO_SNDBUF, &sndBuf, sizeof(sndBuf));
   ```
2. **Кольцо истории для `AckNACK` (`>= 512` пакетов на DSD512):**
   На `DSD512` `256` пакетов — это `60.9 мс`. Увеличьте буфер истории отправленных UDP-датаграмм на клиенте до **`1024` слотов (`~244 мс` при `~1.4 МБ` памяти)**, чтобы любой `AckNACK` по Wi-Fi/LAN гарантированно находил пакет в истории и пересылал его с флагом `UDPFlagRetransmit (0x0001)`.
3. **Опциональная сквозная математическая сверка бит-перфектности (`H16` в `sdm-ctl v0.8.0+`):**
   - Выставьте в `SessionHeader.Flags` бит `FlagStreamCRC = 0x20` (ресивер ответит `AckStreamCRC = 0x0040`).
   - Считайте кумулятивный `CRC32-IEEE` по всем отправленным аудиофреймам сегмента.
   - В конце трека (перед `"SDMR"` или `EOS`) отправьте в TCP 12-байтный `PacketHeader { Seq = lastSeq + 1, PayloadLen = 0, CRC32 = 0x53444D56 /* "SDMV" */ }` + **4 байта Big-Endian `StreamCRC32`**.
   - Ресивер ответит `SACK` с `StatusFlags & 0x0080` (`AckVerified`), `AckSeq = ALSA_DMA_CRC32`, `BufferFillPermille = 1`, и зажжёт в OLED UI зелёный статус **`BIT-EXACT: VERIFIED`**.

---

### Пункт 6. Бесшовное переключение треков (`Next` / `Prev` / автопереход без щелчков ЦАПа)

В `sdm-ctl v0.8.3` на стороне ресивера включён **Zero-Drop Warm Clock-Hold** и плавный **`AltsetGuard`** (`0x69` zero-DC DSD тишина без `SNDRV_PCM_IOCTL_DROP`), поэтому даже переподключение TCP между треками одинакового DSD-рейта теперь сохраняет лок PLL XMOS в `0 мс`. Чтобы сделать переходы со стороны AMR эталонно бесшовными:

1. **Держите одно постоянное TCP-соединение `:49153` между треками и шлите In-Band `"SDMR"` (`0x53444D52`):**
   - При переходе на следующий трек (включая ручной `Next`/`Prev`, после очистки локального `AudioRing` на Mac) **не закрывайте TCP-сокет**: отправьте в TCP управляющий заголовок `PacketHeader { Seq = lastSeq + 1, PayloadLen = 0, CRC32 = 0x53444D52 /* "SDMR" */ }` и сразу за ним новый `SessionHeader` следующего трека, после чего дождитесь нового Handshake `SACK` (`SessionID` + `UDPPort`, `AckGapless = 0x0008` при совпадении частоты).
2. **Мягкий сброс SDM-модулятора при смене трека или частоты (UPnP `.dff` и SDM-Link):**
   - Перед сбросом интеграторов дельта-сигма модулятора вставляйте `10–15 мс` паттерна `0x69` (`01101001b`, строго `50%` плотность единиц = `0.000 В DC`), чтобы на стыке двух треков не возникал скачок постоянной составляющей в аналоговом ФНЧ ЦАПа.

---

## 4. Чек-лист проверки после правки в AMR

При запуске `DSD512` из AMR откройте `http://sdm-ctl.local:8080` (или `GET /api/v1/status`):
- [ ] `determinism.max_read_wait_us` упал с `488 000 µs` до **`< 25 000 µs`** (равномерный поток без полусекундных пауз между блоками конвольвера).
- [ ] `alsa.buffer_fill_pct` плавно выходит на **`55% .. 65%`** и стоит ровно без упора в `100%` и без провалов к `0%`.
- [ ] `sdmlink_info.substituted == 0` и `alsa.xrun_count == 0` на протяжении всего альбома `DSD512`.
