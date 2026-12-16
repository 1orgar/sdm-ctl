package config

import (
	"flag"
	"os"
	"time"
)

// Config holds runtime settings for the self-contained sdm-ctl service.
type Config struct {
	ListenAddr        string
	UPnPListenAddr    string
	AirPlayListenAddr string
	SDMLinkListenAddr string
	LMSServer         string // optional Music Assistant / LMS address (empty = auto UDP :3483 discovery)
	FriendlyName      string
	ProcAsoundPath    string
	StatePath         string
	TelemetryInterval time.Duration
	DefaultDSDMode    string
	DryRun            bool
	SkipInitialRescan bool
	DisableMDNS       bool
	DisableSlimProto  bool
	StopLocal         bool

	// Purist Hardware & Appliance defaults (H2, H3, H4, H6, H11, H15).
	ZeroDiskWrite      bool // H3: hold runtime config mutations in RAM with 0 flash writes
	DisableDarkGate    bool // H2/H9/H10: disable Dark-Hardware Gate, C-State Lock & Core Shield
	DisableGCFreeze    bool // H6: disable headless Go GC Freeze during playback
	DisableQuietPHY    bool // H11: disable 802.3az EEE LPI suppression on physical Ethernet NICs
	DisableAltsetGuard bool // H15: disable DSD/PCM UAC2 Altset transition guard
	DefaultClockHold   int  // H4: universal ALSA DAC Clock-Hold duration in seconds (default 5)

	// Built-in SDM-Link CLI sender & RFC compliance verifier flags.
	SendSDMLink   string // target host:port or "auto" (e.g. "192.168.1.50:49153")
	VerifySDMLink string // run 7-stage RFC protocol compliance suite against host:port or "auto" and exit
	SDMSource   string // file path or "-" for raw stdin
	SDMFormat   string // raw stdin format: "s32_le", "s16_le", "dsd_u32_be", "dsd_u32_le"
	SDMRate      int    // raw stdin ALSA frame rate (e.g. 705600 for DSD512)
	SDMCRC       bool   // enable per-packet CRC32 verification
	SDMUDP       bool   // use Isochronous MTU-locked UDP audio transport (default true)
	SDMTxTime    bool   // Linux only: enable SO_TXTIME / SCM_TXTIME hardware NIC ETF pacing
	SDMPrecision bool   // sub-millisecond per-packet hybrid sleep+spin pacer (default true)
	SDMClockHold bool   // request DAC PLL Clock-Hold (0x69 DSD / 0x00 PCM) during transitions (default true)
	SDMHoldMs    int    // DAC Clock-Hold timeout in ms (default 5000)
}

// DefaultConfig returns production defaults targeting ARM64 Linux (DietPi / Debian).
func DefaultConfig() Config {
	return Config{
		ListenAddr:        envOrDefault("SDM_CTL_LISTEN", ":8080"),
		UPnPListenAddr:    envOrDefault("SDM_CTL_UPNP_LISTEN", ":49152"),
		AirPlayListenAddr: envOrDefault("SDM_CTL_AIRPLAY_LISTEN", ":5000"),
		SDMLinkListenAddr: envOrDefault("SDM_CTL_SDMLINK_LISTEN", ":49153"),
		LMSServer:         envOrDefault("SDM_CTL_LMS_SERVER", ""),
		FriendlyName:      envOrDefault("SDM_CTL_NAME", "SDM Audio Transport"),
		ProcAsoundPath:    envOrDefault("SDM_CTL_PROC_ASOUND", "/proc/asound"),
		StatePath:         envOrDefault("SDM_CTL_STATE_PATH", "/etc/sdm-ctl/state.json"),
		TelemetryInterval: 250 * time.Millisecond,
		DefaultDSDMode:    envOrDefault("SDM_CTL_DSD_MODE", "native"),
		DryRun:            os.Getenv("SDM_CTL_DRY_RUN") == "1" || os.Getenv("SDM_CTL_DRY_RUN") == "true",
		ZeroDiskWrite:     os.Getenv("SDM_CTL_ZERO_DISK_WRITE") == "1" || os.Getenv("SDM_CTL_ZERO_DISK_WRITE") == "true",
		DefaultClockHold:  5,
		SDMCRC:            true,
		SDMUDP:            true,
		SDMPrecision:      true,
		SDMClockHold:      true,
		SDMHoldMs:         5000,
	}
}

// ParseFlags parses CLI flags over default/env configuration.
func ParseFlags(args []string) (Config, error) {
	cfg := DefaultConfig()
	fs := flag.NewFlagSet("sdm-ctl", flag.ContinueOnError)

	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address for REST API and Web UI")
	fs.StringVar(&cfg.UPnPListenAddr, "upnp-listen", cfg.UPnPListenAddr, "HTTP listen address for built-in UPnP DMR")
	fs.StringVar(&cfg.AirPlayListenAddr, "airplay-listen", cfg.AirPlayListenAddr, "TCP RTSP listen address for built-in AirPlay 1 (RAOP)")
	fs.StringVar(&cfg.SDMLinkListenAddr, "sdmlink-listen", cfg.SDMLinkListenAddr, "TCP listen address for built-in SDM-Link raw PCM/DSD sink")
	fs.StringVar(&cfg.LMSServer, "lms-server", cfg.LMSServer, "Optional Music Assistant / LMS SlimProto server host[:3483] (empty = UDP auto-discovery)")
	fs.StringVar(&cfg.FriendlyName, "name", cfg.FriendlyName, "Friendly name advertised over UPnP/DLNA, SlimProto, AirPlay, SDM-Link, and mDNS")
	fs.StringVar(&cfg.ProcAsoundPath, "proc-asound", cfg.ProcAsoundPath, "Path to /proc/asound")
	fs.StringVar(&cfg.StatePath, "state-path", cfg.StatePath, "Path to persisted JSON state file")
	fs.DurationVar(&cfg.TelemetryInterval, "telemetry-interval", cfg.TelemetryInterval, "ALSA telemetry polling interval")
	fs.StringVar(&cfg.DefaultDSDMode, "dsd-mode", cfg.DefaultDSDMode, "Initial DSD output mode (native|dop)")
	fs.BoolVar(&cfg.DryRun, "dry-run", cfg.DryRun, "Do not persist system state or open Linux Netlink hot-plug")
	fs.BoolVar(&cfg.SkipInitialRescan, "skip-initial-rescan", cfg.SkipInitialRescan, "Skip hardware rescan on startup")
	fs.BoolVar(&cfg.DisableMDNS, "no-mdns", false, "Disable built-in mDNS/Bonjour responder")
	fs.BoolVar(&cfg.DisableSlimProto, "no-slimproto", false, "Disable built-in Music Assistant / SlimProto client")
	fs.BoolVar(&cfg.StopLocal, "stop-local", false, "Send stop signal to local sdm-ctl daemon and exit")
	fs.BoolVar(&cfg.ZeroDiskWrite, "zero-disk-write", cfg.ZeroDiskWrite, "RAM-only runtime mode: perform 0 flash writes unless explicitly committed")
	fs.BoolVar(&cfg.DisableDarkGate, "no-dark-gate", false, "Disable Dark-Hardware Gate (board LED blanking, USB PM lock, C-state & Core Shield)")
	fs.BoolVar(&cfg.DisableGCFreeze, "no-gc-freeze", false, "Disable headless Go GC Freeze during active audio streaming")
	fs.BoolVar(&cfg.DisableQuietPHY, "no-quiet-phy", false, "Disable Quiet-PHY 802.3az Energy-Efficient Ethernet LPI suppression")
	fs.BoolVar(&cfg.DisableAltsetGuard, "no-altset-guard", false, "Disable clickless DSD/PCM UAC2 Altset transition guard")
	fs.IntVar(&cfg.DefaultClockHold, "clock-hold-sec", cfg.DefaultClockHold, "Universal ALSA DAC PLL Clock-Hold window in seconds (0=off)")

	fs.StringVar(&cfg.SendSDMLink, "send-sdm-link", "", "Sender mode: stream file/stdin over SDM-Link to host:port (or 'auto') and exit")
	fs.StringVar(&cfg.VerifySDMLink, "verify-sdm-link", "", "Compliance mode: run 7-stage SDM-Link v1 RFC conformance audit against host:port (or 'auto') and exit")
	fs.StringVar(&cfg.SDMSource, "sdm-source", "-", "Source file path (DFF/DSF/FLAC/WAV/AIFF) or '-' for raw stdin in --send-sdm-link mode")
	fs.StringVar(&cfg.SDMFormat, "sdm-format", "s32_le", "Raw stdin format in --send-sdm-link mode (s16_le|s24_3le|s32_le|dsd_u32_be|dsd_u32_le)")
	fs.IntVar(&cfg.SDMRate, "sdm-rate", 0, "Raw stdin ALSA frame rate in --send-sdm-link mode (e.g. 705600 for DSD512)")
	fs.BoolVar(&cfg.SDMCRC, "sdm-crc", cfg.SDMCRC, "Enable CRC32 integrity check on SDM-Link packets")
	fs.BoolVar(&cfg.SDMUDP, "sdm-udp", cfg.SDMUDP, "Use Isochronous MTU-locked UDP audio plane (--sdm-udp=false for TCP fallback)")
	fs.BoolVar(&cfg.SDMTxTime, "sdm-txtime", false, "Enable Linux SO_TXTIME / SCM_TXTIME hardware NIC ETF launch-time scheduling")
	fs.BoolVar(&cfg.SDMPrecision, "sdm-precision", cfg.SDMPrecision, "Sub-millisecond per-packet hybrid precision pacer")
	fs.BoolVar(&cfg.SDMClockHold, "sdm-clock-hold", cfg.SDMClockHold, "Hold DAC PLL locked with clickless silence (0x69/0x00) during track gaps")
	fs.IntVar(&cfg.SDMHoldMs, "sdm-hold-ms", cfg.SDMHoldMs, "DAC Clock-Hold timeout in milliseconds")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
