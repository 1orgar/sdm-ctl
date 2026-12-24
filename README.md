# sdm-ctl

> **Zero-daemon, zero-dependency, single-binary (`CGO_ENABLED=0`) bit-perfect audio transport & SDM testbench for ARM64, ARMv7 (32-bit `armhf`), and x86_64 Linux SBCs.**
> *Powered by AMR · Canonical reference implementation of [IETF `draft-sholokhov-sdmlink-00`](https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/) · Official IANA registered service [`sdmlink` (`tcp`/`udp`)](https://www.iana.org/assignments/service-names-port-numbers) · [sdm-lab.org](https://sdm-lab.org/)*

`sdm-ctl` replaces an entire stack of heavy Linux audio daemons (`mpd`, `upmpdcli`, `shairport-sync`, `nqptp`, `avahi-daemon`, `squeezelite`) with a **single ~8 MB static Go binary (~3.7 MB RSS at runtime)** talking directly to Linux ALSA hardware via raw kernel ioctls and zero-copy `MMAP_INTERLEAVED` DMA rings.

---

## Key Features

- **Direct Linux ALSA Hardware Engine (`CGO_ENABLED=0`, zero `libasound`)**
  - Direct `/dev/snd/pcmC<N>D0p` kernel ioctls (`RW_INTERLEAVED` & zero-copy `MMAP_INTERLEAVED` with automatic fallback).
  - **Native DSD up to DSD512** (`DSD_U32_BE` / `DSD_U32_LE`), **DoP up to DSD256** (`S32_LE` `0x05`/`0xFA`), and **automatic real-time `DoP → Native DSD` unpacking** when a Native-DSD DAC is connected.
  - Pure-Go lossless decoders: **FLAC**, **WAV**, **AIFF / AIFC**, **RAW LPCM (`audio/L16`, `audio/L24`)**, **DSDIFF (`.dff`)**, **DSF (`.dsf`)**, true **gapless** playback, HTTP Range & FLAC seek, and hot-reload on DSD mode / buffer preset changes.
  - 3 ALSA buffer presets: `SDM` (~40 ms), `Balanced` (~200 ms), `Wi-Fi Safe` (~500 ms).
  - Direct `/dev/snd/controlC<N>` **UAC2 hardware mixer** + **Bit-Perfect Lock (100%)**.
  - Automatic USB DAC detection, prioritization, and Linux `NETLINK_KOBJECT_UEVENT` **USB hot-plug** recovery.

- **4 Built-In Network Transports with Instant In-Process Arbitration**
  1. **UPnP / DLNA MediaRenderer (`DMR-1.50`)** — SSDP (`IP_MULTICAST_TTL=4`, VLAN-relay friendly), SOAP `AVTransport` / `RenderingControl` / `ConnectionManager`, GENA events; verified with Home Assistant `dlna_dmr`, Audirvana, BubbleUPnP, mconnect.
  2. **Music Assistant / Lyrion (LMS) Native SlimProto Client** — full pure-Go Squeezelite (`HELO` with `MaxSampleRate` & `CanDSD=1`, `strm`, `RESP`, `STAT`, `audg`), automatic UDP `:3483` discovery + persistent manual server IP override in Web UI for routed VLANs.
  3. **AirPlay 1 (RAOP)** — pure-Go RTSP/1.0 + 3-socket UDP RTP (reorder jitter buffer, retransmit, NTP timing), RSA-2048 challenge/key decryption, AES-128-CBC, pure-Go ALAC & L16 decoding, DMAP (`Artist — Title`) metadata.
  4. **`SDM-Link v1` (Isochronous UDP + `SO_TXTIME` + In-Band Gapless/Clock-Hold)** — lightweight binary protocol (`:49153/tcp+udp`) for streaming pre-decoded raw PCM (`S16_LE`/`S24_3LE`/`S32_LE`) or raw Native DSD (`DSD_U32_BE`/`LE` up to DSD512+) via **MTU-locked 1360 B Isochronous UDP datagrams** (`SYS_RECVMMSG` batch read, Linux `SO_TXTIME` / `SCM_TXTIME` hardware ETF NIC launch-time + sub-ms hybrid pacer, In-Band `"SDMR"` gapless/multi-rate switching, `"SDMH"` zero-DC `0x69` DAC PLL Clock-Hold, selective `NACK` ARQ, 20 Hz `SACK` buffer beacon, and UPnP/SSDP `X-SDM-LINK` auto-discovery). Includes built-in CLI sender (`--send-sdm-link`) and full [wire protocol specification](docs/SDM-LINK-SPEC.md).

- **Built-In Pure-Go mDNS / Bonjour**
  - Publishes `_http._tcp` (`sdm-ctl.local:8080`), `_raop._tcp` (`<MAC>@<FriendlyName>:5000`), and `_sdmlink._tcp` (`:49153`) with zero `avahi-daemon` / `dbus`.

- **Purist RT Auto-Pinning & Kernel/USB Determinism Microscope**
  - Dedicated ALSA DMA writer thread automatically pinned (`runtime.LockOSThread` + `sched_setaffinity`) to the isolated last CPU core (`Core #3` on 4-core NanoPi NEO3) at **`SCHED_FIFO` priority 80**.
  - Automatic startup IRQ isolation (`/proc/irq/*/smp_affinity`): Ethernet IRQs → Core 0, USB controller IRQs → Core `N-2`, audio core governor → `performance`.
  - Real-time **Latency Scope** measuring period wakeup/write jitter (`p50 / p95 / p99 / max µs`), voluntary/involuntary context switches, SoC temperature & CPU frequency, NIC RX errors, and automatic **XRUN root-cause attribution** (`network_stall` / `cpu_sched_spike` / `usb_cable_emi` / `usb_power_droop` / `xhci_iso_drop` / `usb_alsa_stall`).

- **Purist Zero-Bloat Hardware Guard & Read-Only Appliance Suite**
  - **Dark-Hardware Gate, PM QoS C-State Lock & Tickless Core Shield (`H2 + H9 + H10`):** On `ALSA RUNNING`, automatically blanks onboard GPIO LEDs (`/sys/class/leds/*`), locks USB DAC and root-hub runtime PM (`power/control → on`), opens `/dev/cpu_dma_latency` (`0 µs` C-state lock) + disables deep `cpuidle` states on `AudioCore`, evicts `AudioCore` from network `RPS` softirq queues (`rps_cpus`) and unbound kernel `workqueue/cpumask`, defers 1 Hz `vm.stat_interval` (`1s → 120s`) and `vm.dirty_writeback_centisecs` (`→ 60000`), and locks all process pages in physical DRAM via `mlockall(MCL_CURRENT|MCL_FUTURE)` (`0` page faults).
  - **Quiet-PHY Ethernet & Hardware DSCP EF QoS (`H11`):** Disables `802.3az` Energy-Efficient Ethernet Low-Power Idle (LPI) micro-bursts on physical Gigabit NICs via raw `SIOCETHTOOL` (`ETHTOOL_SEEE`, zero `ethtool` binary needed) and marks all real-time audio sockets with **DSCP `EF (0xB8)`** + Linux `SO_PRIORITY = 6`.
  - **Diretta-Style 1 ms Micro-Slice MMAP Pacing (`H12`):** Selectable `MICRO-SLICE` (`mmap_slice`) ALSA I/O mode feeding the mapped DMA ring in uniform `1.0 ms` (`8 × 125 µs` USB High-Speed microframes) slices rather than `20–100 Hz` bursts, pushing SBC DRAM/CPU power ripple above `1 kHz`.
  - **Zero-Disk-Write & Read-Only RootFS Appliance (`H3`):** Byte-deduplicated state store, optional strict `RAM-Only` lock (`0` runtime flash writes), automatic sub-10 ms `MS_REMOUNT rw → fsync → sync → MS_REMOUNT ro` commits on Read-Only RootFS, plus bundled `/usr/local/sbin/sdm-ro-appliance` helper (`status | enable-ro | disable-ro`).
  - **Universal DAC PLL Clock-Hold & DSD/PCM Altset Guard (`H4 + H15`):** Configurable warm ALSA sink keeper (`Off / 3s / 5s / 10s`, default `5s`) feeding zero-DC digital silence (`0x69` Native DSD, alternating `0x05696900`/`0xFA696900` DoP, `0x00` PCM) across track boundaries and pauses, paired with automatic `15 ms` zero-DC guard + `25 ms` XMOS multiplexer settle window on `PCM ↔ DSD` UAC2 Altset switches.
  - **Headless Go GC Freeze & Pre-Pinned Arenas (`H6`):** Pre-allocated `2 × 256 KB` ALSA DMA transfer buffers and reusable 64-slot UDP reorder ring (`0` hot-path heap allocations), combined with automatic `SetGCPercent(-1)` + `64 MiB` soft memory ceiling during headless playback (`0` Stop-The-World GC pauses, monitored lock-free via `runtime/metrics`).
  - **Hardware USB URB Watchdog & UAC2 Async Crystal Drift Meter (`H8 + H13`):** Live sysfs `urbnum` (`URBs/s` & xHCI URB stall detector), link speed guard (`480M High-Speed` vs degraded `12M Full-Speed`), sub-ppm UAC2 `0x81` Q16.16 `Momentary freq` crystal oscillator drift telemetry (`±ppm`), and non-blocking `/dev/kmsg` fault classifier (`-EPROTO`/`-EILSEQ` cable EMI, xHCI iso drops, 5V VBUS drops).
  - **Smooth PI-PLL `SDM-Link` Pacer & End-to-End Bit-Exact Proof (`H14 + H16`):** Proportional-Integral PLL packet pacer (`±ppm` with sub-nanosecond fractional carry, `0.000 ppm` truncation drift) and mathematical end-to-end **Bit-Perfect Verification** comparing remote `SDM-Link` pre-network `StreamCRC32` (`"SDMV"`) and mastering **FLAC STREAMINFO 128-bit `MD5`** directly against the ALSA DMA write slice.

- **64-Bit DAC Testbench & Automated Rate Sweep**
  - Built-in pure-Go 64-bit signal generator feeding ALSA directly: **Sine** (`20–96000 Hz`), **24-bit AES/Dunn J-Test**, **32-Tone Multitone**, **Pink / White Noise**, channel/phase checks (`Stereo / Left / Right / Invert`), **Native DSD Silence (`0x69`)** and **Native DSD PDM Tone** (DSD64–DSD512).
  - **Auto Rate Sweep**: automatically probes every DAC-supported PCM (`44.1 → 768 kHz`) and Native DSD (`DSD64 → DSD512`) rate and reports ALSA lock latency in ms.

- **Embedded Soft Studio OLED Web UI (Zero-CDN)**
  - Embedded via `//go:embed`, live 250 ms SSE telemetry, real-time Canvas2D charts (ALSA Buffer %, Buffer Jitter `Δ Frames`, DMA Latency Scope `µs`), explicit `INPUT ──▶ OUTPUT` path strip, DAC selector, Input lock, and Testbench controls.

---

## Network Ports

| Port | Proto | Service |
| :--- | :---: | :--- |
| `8080` | TCP | Embedded OLED Web UI, REST API (`/api/v1/*`), SSE Telemetry |
| `49152` | TCP | Built-in UPnP / DLNA MediaRenderer (`description.xml`, SOAP, GENA) |
| `1900` | UDP | UPnP SSDP multicast discovery (`239.255.255.250`) |
| `5000` | TCP | Built-in AirPlay 1 (RAOP) RTSP control (+ dynamic UDP audio/control/timing) |
| `49153` | TCP/UDP | Built-in `SDM-Link v1` control/fallback (TCP) & Isochronous MTU-locked audio (UDP) |
| `3483` | UDP/TCP | Outbound Music Assistant / LMS SlimProto discovery & session |
| `5353` | UDP | Built-in pure-Go mDNS responder (`_http._tcp`, `_raop._tcp`, `_sdmlink._tcp`) |

---

## Architecture

```text
cmd/sdm-ctl/               # Entrypoint, CLI flags, SDM-Link sender mode, graceful shutdown
internal/
  airplay/                 # Pure-Go AirPlay 1 (RAOP): RSA/AES crypto, RTP reorder/ALAC, RTSP server
  alsa/                    # USB DAC scanner (/proc/asound), telemetry reader, Netlink hot-plug, UAC2 mixer ioctls
  api/                     # REST API (/api/v1/*) & 250ms SSE telemetry stream
  config/                  # CLI/env config and atomic JSON state persistence (/etc/sdm-ctl/state.json)
  control/                 # Central control plane, 5-source arbitration, hot-reload, pub/sub
  mdns/                    # Pure-Go mDNS/Bonjour publisher (zero avahi-daemon)
  player/                  # Direct Linux ALSA ioctl/MMAP engine, pure-Go decoders, gapless, 64-bit DAC Testbench
  rt/                      # Automatic SCHED_FIFO + CPU/IRQ affinity pinning & Determinism Latency Scope
  sdmlink/                 # SDM-Link v1 binary raw PCM/DSD transport server & symmetric-paced CLI sender
  slimproto/               # Native Music Assistant / Lyrion (LMS) SlimProto client
  upnp/                    # Built-in UPnP/DLNA DMR-1.50 (SSDP, XML descriptors, SOAP, GENA)
  web/                     # Embedded zero-CDN Soft Studio OLED SPA (//go:embed static/*)
packaging/
  scripts/postinst.sh      # Debian post-install systemd enable/restart script
  systemd/sdm-ctl.service  # systemd service unit (LimitRTPRIO=95, LimitMEMLOCK=infinity)
nfpm.yaml                  # Zero-dependency ARM64 .deb package definition
Makefile                   # Build, test, cross-compile, and package targets
```

---

## Quick Start & Build

### Local Development (macOS / Linux)

```bash
# Run full unit test suite
make test

# Run static vet (host + Linux ARM64)
go vet ./... && GOOS=linux GOARCH=arm64 go vet ./...

# Launch Web UI & API locally in dry-run mode (no /proc/asound required)
make run-dev
# Open http://localhost:8080
```

### Build `.deb` Packages (ARM64, 32-Bit ARMv7 `armhf`, x86_64 — Zero Dependencies)

```bash
# Cross-compile static ARM64 binary & build .deb (NanoPi NEO3, Pi 4/5 64-bit)
make deb VERSION=0.8.7
# Output: dist/sdm-ctl_0.8.7_arm64.deb

# Cross-compile static 32-bit ARMv7 binary & build armhf .deb (BeagleBone Black AM335x, Pi 2/3 32-bit, Allo Sparky)
make deb-armv7 VERSION=0.8.7
# Output: dist/sdm-ctl_0.8.7_armhf.deb

# Cross-compile static x86_64 binary & build amd64 .deb (Intel NUC / mini-PC NAA)
make deb-amd64 VERSION=0.8.7
# Output: dist/sdm-ctl_0.8.7_amd64.deb
```

Install on DietPi / Debian (`arm64`, `armhf`, or `amd64`):

```bash
apt install ./sdm-ctl_0.8.7_arm64.deb   # or ./sdm-ctl_0.8.7_armhf.deb on 32-bit ARMv7
```

> **Note:** If you previously installed `shairport-sync`, `nqptp`, or `avahi-daemon`, you can safely purge them so ports `5000` and `5353` are exclusively handled by `sdm-ctl`:
> ```bash
> apt purge -y shairport-sync shairport-sync-airplay2 avahi-daemon && apt autoremove --purge -y
> ```

---

## Using `SDM-Link v1` Sender

Build the native binary for your Mac/PC (`make build`) and stream pre-decoded lossless audio or raw DSD modulator output symmetrically to your `sdm-ctl` endpoint:

```bash
# Run 7-stage SDM-Link v1 RFC conformance audit against an endpoint (uses silent 0x00 test frames):
./dist/sdm-ctl --verify-sdm-link auto

# Stream multiple tracks seamlessly in a single session (In-Band "SDMR" true gapless + multi-rate switching):
./dist/sdm-ctl --send-sdm-link auto --sdm-source "track1.dff,track2.dff,track3.flac"

# Or specify explicit host:port:
./dist/sdm-ctl --send-sdm-link 192.168.1.50:49153 --sdm-source /path/to/album/track.dff

# Pipe raw DSD512 directly from a custom SDM modulator via stdin:
./my-sdm-modulator | ./dist/sdm-ctl \
  --send-sdm-link 192.168.1.50:49153 \
  --sdm-source - \
  --sdm-format dsd_u32_be \
  --sdm-rate 705600
```

---

## Configuration (Flags & Environment Variables)

| Flag | Environment Variable | Default | Description |
| :--- | :--- | :--- | :--- |
| `--listen` | `SDM_CTL_LISTEN` | `:8080` | Web UI & REST API listen address |
| `--upnp-listen` | `SDM_CTL_UPNP_LISTEN` | `:49152` | Built-in UPnP DMR HTTP address |
| `--airplay-listen` | `SDM_CTL_AIRPLAY_LISTEN` | `:5000` | Built-in AirPlay 1 (RAOP) RTSP port |
| `--sdmlink-listen` | `SDM_CTL_SDMLINK_LISTEN` | `:49153` | Built-in SDM-Link v1 TCP sink port |
| `--lms-server` | `SDM_CTL_LMS_SERVER` | `""` (auto) | Optional Music Assistant / LMS `host[:3483]` |
| `--name` | `SDM_CTL_NAME` | `SDM Audio Transport` | Advertised friendly name |
| `--dsd-mode` | `SDM_CTL_DSD_MODE` | `native` | Initial DSD output mode (`native` \| `dop`) |
| `--state-path` | `SDM_CTL_STATE_PATH` | `/etc/sdm-ctl/state.json` | Persisted user configuration file |
| `--no-mdns` | — | `false` | Disable built-in mDNS responder |
| `--no-slimproto` | — | `false` | Disable built-in SlimProto client |
| `--zero-disk-write` | `SDM_CTL_ZERO_DISK_WRITE` | `false` | Hold runtime settings in RAM (`0` flash writes until `/appliance/commit`) |
| `--clock-hold-sec` | — | `5` | Universal ALSA DAC PLL Clock-Hold duration in seconds (`0` = off) |
| `--no-dark-gate` | — | `false` | Disable Dark-Hardware Gate peripheral suppression |
| `--no-gc-freeze` | — | `false` | Disable headless Go GC Freeze during playback |

---

## REST API Summary

- `GET  /api/v1/status` — full system, DAC, transport, ALSA, and RT determinism snapshot
- `GET  /api/v1/ws/telemetry` — live 250 ms Server-Sent Events (SSE) stream
- `POST /api/v1/play` / `/stop` / `/seek` / `/release` — direct HTTP playback & device lock control
- `POST /api/v1/input` — input policy (`auto` \| `upnp` \| `slimproto` \| `airplay` \| `sdmlink`)
- `POST /api/v1/mode` — hot-reload DSD mode (`native` \| `dop`)
- `POST /api/v1/audio/config` — hot-reload ALSA buffer preset (`low` \| `balanced` \| `safe`) & I/O (`rw` \| `mmap`)
- `POST /api/v1/volume` — UAC2 hardware volume, mute, and `bit_perfect_lock`
- `POST /api/v1/hardware/rescan` / `/hardware/select` — USB DAC rescan & selection
- `POST /api/v1/slimproto/server` — set & persist Music Assistant / LMS server address
- `POST /api/v1/testbench/start` / `/stop` / `/sweep` — 64-bit signal generator & automated DAC rate sweep
- `POST /api/v1/appliance/config` / `/commit` / `/rootfs` — live Dark-Hardware Gate, GC Freeze, Clock-Hold, Zero-Disk-Write & RO-RootFS controls
- `POST /api/v1/telemetry/xrun/reset` / `/scope/reset` — reset XRUN counter, RT Latency Scope & USB fault stats

---

## Specification & Standardization (`SDM Lab`)

- **Published IETF Datatracker Internet-Draft (`draft-sholokhov-sdmlink-00`):** https://datatracker.ietf.org/doc/draft-sholokhov-sdmlink/
- **Interactive Portal & Compiled RFC Artifacts (`sdm-lab.org`):** https://sdm-lab.org/spec/
- **Developer Wire Spec & Reference Clients (C/C++20, Rust, Python 3):** [docs/SDM-LINK-SPEC.md](docs/SDM-LINK-SPEC.md)
- **IETF Internet-Draft Source (`kramdown-rfc` v3 / RFC 7991):** [docs/draft-sholokhov-sdmlink-00.md](docs/draft-sholokhov-sdmlink-00.md)
- **IANA RFC 6335 & Independent RFC Stream Guide:** [docs/STANDARDIZATION.md](docs/STANDARDIZATION.md)
- **Royalty-Free Patent Non-Assertion Pledge (OWFa 1.0):** [docs/SPEC-LICENSE-OWFa-1.0.md](docs/SPEC-LICENSE-OWFa-1.0.md)

---

## License

[MIT](LICENSE)
