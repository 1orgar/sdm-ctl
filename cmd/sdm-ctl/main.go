package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/airplay"
	"github.com/sdm-ctl/sdm-ctl/internal/alsa"
	"github.com/sdm-ctl/sdm-ctl/internal/api"
	"github.com/sdm-ctl/sdm-ctl/internal/config"
	"github.com/sdm-ctl/sdm-ctl/internal/control"
	"github.com/sdm-ctl/sdm-ctl/internal/mdns"
	"github.com/sdm-ctl/sdm-ctl/internal/player"
	"github.com/sdm-ctl/sdm-ctl/internal/rt"
	"github.com/sdm-ctl/sdm-ctl/internal/sdmlink"
	"github.com/sdm-ctl/sdm-ctl/internal/slimproto"
	"github.com/sdm-ctl/sdm-ctl/internal/upnp"
)

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	cfg, err := config.ParseFlags(os.Args[1:])
	if err != nil {
		logger.Error("failed to parse flags", "err", err)
		os.Exit(2)
	}

	// Optional CLI one-shot stop command against a running local sdm-ctl instance.
	if cfg.StopLocal {
		if err := sendLocalStop(cfg.ListenAddr); err != nil {
			logger.Warn("stop-local failed", "err", err)
		}
		os.Exit(0)
	}

	// Built-in SDM-Link v1 RFC Compliance Verifier CLI mode (silent 0x00 test vectors).
	if cfg.VerifySDMLink != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		checks, verifyErr := sdmlink.RunComplianceSuite(ctx, cfg.VerifySDMLink)
		failed := 0
		for _, c := range checks {
			mark := "PASS"
			if !c.Passed {
				mark = "FAIL"
				failed++
			}
			fmt.Printf("[%s] %-18s %-44s (%5.1f ms)  %s\n", mark, c.ID, c.Name, c.Duration, c.Detail)
		}
		if verifyErr != nil {
			logger.Error("SDM-Link compliance suite error", "err", verifyErr)
			os.Exit(1)
		}
		if failed > 0 {
			fmt.Printf("RESULT: FAILED (%d / %d checks failed)\n", failed, len(checks))
			os.Exit(1)
		}
		fmt.Printf("RESULT: ALL %d / %d SDM-LINK v1 RFC COMPLIANCE CHECKS PASSED\n", len(checks), len(checks))
		os.Exit(0)
	}

	// Built-in SDM-Link sender CLI mode: stream file/stdin symmetrically to a remote sdm-ctl endpoint.
	if cfg.SendSDMLink != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		logger.Info("starting SDM-Link sender",
			"target", cfg.SendSDMLink,
			"source", cfg.SDMSource,
			"udp_iso", cfg.SDMUDP,
			"crc32", cfg.SDMCRC,
		)
		if err := sdmlink.SendFileOrStdin(ctx, sdmlink.SendOptions{
			TargetAddr:      cfg.SendSDMLink,
			SourcePath:      cfg.SDMSource,
			RawFormat:       cfg.SDMFormat,
			RawRate:         cfg.SDMRate,
			EnableCRC32:     cfg.SDMCRC,
			UseUDPIso:       cfg.SDMUDP,
			EnableTxTime:    cfg.SDMTxTime,
			PrecisionPace:   cfg.SDMPrecision,
			EnableClockHold: cfg.SDMClockHold,
			ClockHoldMs:     uint16(cfg.SDMHoldMs),
		}); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("SDM-Link send failed", "err", err)
			os.Exit(1)
		}
		if cfg.SDMCRC {
			logger.Info("SDM-Link stream finished & Bit-Perfect E2E CRC32 verified")
		} else {
			logger.Info("SDM-Link stream finished cleanly")
		}
		os.Exit(0)
	}

	logger.Info("starting sdm-ctl",
		"version", version,
		"listen", cfg.ListenAddr,
		"upnp_listen", cfg.UPnPListenAddr,
		"airplay_listen", cfg.AirPlayListenAddr,
		"sdmlink_listen", cfg.SDMLinkListenAddr,
		"slimproto_enabled", !cfg.DisableSlimProto,
		"mdns_enabled", !cfg.DisableMDNS,
		"proc_asound", cfg.ProcAsoundPath,
		"dry_run", cfg.DryRun,
	)

	detector := alsa.NewDetector(cfg.ProcAsoundPath)
	telemetryReader := alsa.NewTelemetryReader(cfg.ProcAsoundPath)
	stateStore := config.NewStateStore(cfg.StatePath, cfg.DryRun)
	directPlayer := player.New(logger)

	svc := control.NewService(
		cfg,
		logger,
		detector,
		telemetryReader,
		stateStore,
		directPlayer,
	)
	svc.SetVersion(version)

	// Mandatory process-wide CPU housekeeping confinement + mlockall (H9) + Ethernet/USB IRQ core isolation.
	if !cfg.DryRun {
		procPinned, hkCPUs, gmp, pinnedTasks := rt.PinProcessHousekeeping(logger)
		svc.Scope().SetProcessPinStatus(procPinned, hkCPUs, gmp, pinnedTasks)
		memLocked := rt.LockProcessMemory(logger)
		svc.Scope().SetMemLocked(memLocked)
		ethIRQs, usbIRQs, gov := rt.OptimizeSystemIRQs(logger)
		svc.Scope().SetSystemIRQStatus(ethIRQs, usbIRQs, gov)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Initial USB DAC scan before announcing SlimProto capabilities so HELO reports exact MaxSampleRate & DSD!
	if !cfg.SkipInitialRescan {
		initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		card, err := svc.RescanHardware(initCtx)
		cancel()
		if err != nil {
			logger.Warn("initial USB DAC scan did not succeed", "err", err)
		} else {
			logger.Info("detected USB DAC",
				"index", card.Index,
				"id", card.ID,
				"name", card.Name,
				"supports_dsd", card.SupportsDSD,
				"max_rate", card.MaxSampleRate,
			)
		}
	}

	mac := airplay.PrimaryMAC()

	// 1. Built-in SDM-Link v1 ultra-low-noise raw PCM/DSD transport server (:49153 tcp+udp).
	// Started before UPnP DMR so SSDP headers (X-SDM-LINK) and description.xml advertise live bound ports & DAC limits.
	sdmLinkSrv := sdmlink.NewServer(cfg.SDMLinkListenAddr, svc, logger)
	sdmLinkPort := 0
	sdmLinkUDPPort := 0
	if err := sdmLinkSrv.Start(ctx); err != nil {
		logger.Error("failed to start built-in SDM-Link server", "err", err)
	} else {
		sdmLinkPort = sdmLinkSrv.Port()
		sdmLinkUDPPort = sdmLinkSrv.UDPPort()
		netCore, netTID := sdmLinkSrv.NetRTInfo()
		svc.Scope().SetNetThreadRTStatus(netCore, netTID)
	}
	svc.SetSDMLinkHooks(sdmLinkSrv.StatusString, sdmLinkSrv.SessionInfo, sdmLinkSrv.DisconnectActiveSession)

	_, maxPCM, supportsDSD := svc.SlimProtoCapabilities()
	maxDSD := 0
	if supportsDSD {
		maxDSD = 512
	}

	// 2. Built-in UPnP/DLNA MediaRenderer (SSDP + SOAP AVTransport/RenderingControl/ConnectionManager + SDM-Link announcement).
	dmr := upnp.NewRenderer(upnp.Config{
		FriendlyName: svc.FriendlyName(),
		ListenAddr:   cfg.UPnPListenAddr,
		WebUIAddr:    cfg.ListenAddr,
		Manufacturer: "AMR / SDM Lab",
		ModelName:    "sdm-ctl UPnP DMR",
		SDMLink: upnp.SDMLinkAnnouncement{
			Enabled: sdmLinkPort > 0,
			Port:    sdmLinkPort,
			UDPPort: sdmLinkUDPPort,
			MTU:     1360,
			MaxDSD:  maxDSD,
			MaxPCM:  maxPCM,
		},
	}, svc, logger)
	svc.SetUPnPStatusProvider(dmr.StatusString)
	if err := dmr.Start(ctx); err != nil {
		logger.Error("failed to start built-in UPnP DMR", "err", err)
	}

	// 3. Built-in AirPlay 1 (RAOP) RTSP/RTP server (ALAC/PCM -> Direct ALSA).
	airplaySrv := airplay.NewServer(cfg.AirPlayListenAddr, mac, svc, logger)
	airplayStarted := false
	if err := airplaySrv.Start(ctx); err != nil {
		logger.Error("failed to start built-in AirPlay 1 (RAOP) server — check if port 5000 is occupied by shairport-sync", "err", err)
	} else {
		airplayStarted = true
	}

	// 4. Built-in Music Assistant / Lyrion (LMS) SlimProto client.
	if !cfg.DisableSlimProto {
		slimClient := slimproto.NewClient(svc.LMSServer(), mac, svc, logger)
		svc.SetSlimProtoHooks(slimClient.StatusString, slimClient.DisconnectStream, slimClient.SetServer)
		slimClient.Start(ctx)
	}

	// 5. Built-in pure-Go mDNS publisher (_http._tcp + _raop._tcp + _sdmlink._tcp) without avahi-daemon.
	var mdnsPub *mdns.Publisher
	var mdnsToggle func(enabled bool)
	if !cfg.DisableMDNS {
		webPort := parseListenPort(cfg.ListenAddr, 8080)
		raopPort := 0
		if airplayStarted {
			raopPort = airplaySrv.Port()
		}
		mdnsPub = mdns.NewPublisher(logger, svc.FriendlyName(), webPort, raopPort, sdmLinkPort, mac)
		mdnsPub.UpdateSDMLinkCapabilities(maxPCM, maxDSD)
		inMode := svc.InputMode()
		advertiseAirPlay := airplayStarted && (inMode == control.InputModeAuto || inMode == control.InputModeAirPlay)
		if err := mdnsPub.Start(advertiseAirPlay); err != nil {
			logger.Warn("mDNS publisher start warning", "err", err)
		}
		mdnsToggle = func(enabled bool) {
			mdnsPub.SetAirPlayAdvertised(airplayStarted && enabled)
		}
	}

	svc.SetDACCapabilitiesHook(func(curMaxPCM, curMaxDSD int) {
		dmr.UpdateSDMLinkCapabilities(curMaxPCM, curMaxDSD)
		if mdnsPub != nil {
			mdnsPub.UpdateSDMLinkCapabilities(curMaxPCM, curMaxDSD)
		}
	})

	svc.SetAirPlayHooks(
		airplaySrv.StatusString,
		airplaySrv.Metadata,
		airplaySrv.DisconnectActiveSession,
		mdnsToggle,
	)

	// Watch Linux Netlink uevents for automatic USB DAC hot-plug / unplug handling.
	if !cfg.DryRun {
		go alsa.WatchHotplug(ctx, logger, func(ev alsa.HotplugEvent) {
			svc.HandleHotplug(ctx, ev)
		})
	}

	apiServer := api.NewServer(svc, logger)
	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           apiServer,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("HTTP server listening", "addr", cfg.ListenAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down sdm-ctl")
	if mdnsPub != nil {
		mdnsPub.Shutdown()
	}
	sdmLinkSrv.DisconnectActiveSession()
	airplaySrv.DisconnectActiveSession()
	directPlayer.Stop()
	svc.Shutdown()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown error", "err", err)
	}
}

func parseListenPort(addr string, fallback int) int {
	if _, portStr, err := net.SplitHostPort(addr); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			return p
		}
	}
	return fallback
}

func sendLocalStop(listenAddr string) error {
	addr := listenAddr
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(fmt.Sprintf("http://%s/api/v1/stop", addr), "application/json", nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
