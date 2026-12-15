# Changelog

## v0.6.0
- **Music Assistant / Lyrion (LMS) Native SlimProto Client** (`internal/slimproto`): pure-Go Squeezelite client with UDP `:3483` auto-discovery, optional persisted server IP for routed VLANs, `CanDSD=1`, lossless FLAC/WAV/AIFF/DSF/DFF/PCM streaming directly to ALSA.
- **Purist RT Auto-Pinning & Kernel/USB Determinism Microscope** (`internal/rt`): automatic `runtime.LockOSThread` + `SCHED_FIFO 80` + dedicated CPU core pinning, automatic Ethernet/USB IRQ isolation via `/proc/irq`, live `µs` DMA Latency Scope chart (`p50/p95/p99/max`), context switches, SoC temp/freq, and automatic XRUN root-cause attribution.
- **SDM-Link v1 Raw PCM/DSD Transport** (`internal/sdmlink`): NAA/Diretta-style binary TCP receiver (`:49153`, `_sdmlink._tcp` mDNS) + built-in symmetric-paced CLI sender (`--send-sdm-link`) supporting file decode-on-host and raw stdin pipes up to DSD512+.
- **64-Bit DAC Testbench** (`internal/player/testbench.go`): pure-Go Sine, 24-bit J-Test, 32-Tone Multitone, Pink/White Noise, Phase Check, Native DSD Silence (`0x69`), Native DSD PDM Tone, and automated DAC Rate Sweep (`44.1 kHz → DSD512`).
- Upgraded Soft Studio OLED Web UI with 4-source arbitration graph, Latency Scope, and DAC Testbench controls.

## v0.5.0
- **Built-in Pure-Go AirPlay 1 (RAOP)** (`internal/airplay`) with RSA-2048 / AES-128-CBC / ALAC / L16 decoding & DMAP metadata.
- **Built-in Pure-Go mDNS/Bonjour** (`internal/mdns`) — eliminated `shairport-sync`, `nqptp`, and `avahi-daemon` completely (0 runtime dependencies).

## v0.4.1
- Hardened UPnP/DLNA SSDP for Home Assistant (`dlna_dmr`) and routed VLAN relays (`IP_MULTICAST_TTL=4`, 30s `ssdp:alive`, `DMR-1.50`, `Volume` range, clean graceful SSE shutdown).

## v0.4.0
- Automatic real-time **`DoP → Native DSD`** unpacking inside the direct ALSA engine.
- Explicit Input/Output selector and `INPUT ──▶ OUTPUT` signal path strip in Soft Studio OLED palette.

## v0.3.0
- Zero-copy `MMAP_INTERLEAVED` ALSA DMA ring (`SNDRV_PCM_IOCTL_SYNC_PTR` + `SYS_PPOLL`), 3 buffer presets, UAC2 hardware mixer ioctls + Bit-Perfect Lock, Linux Netlink USB hot-plug watcher, persistent state store.

## v0.2.0
- Direct Linux ALSA kernel ioctl player (`CGO_ENABLED=0`, zero MPD/libasound), pure-Go FLAC/WAV/AIFF/DFF/DSF decoders, true gapless playback, built-in UPnP/DLNA MediaRenderer.

## v0.1.0
- Initial ARM64 control plane, USB DAC detector, 250ms ALSA telemetry, OLED Web UI, and `.deb` packaging.
