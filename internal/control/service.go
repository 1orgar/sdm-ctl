package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/sdm-ctl/sdm-ctl/internal/airplay"
	"github.com/sdm-ctl/sdm-ctl/internal/alsa"
	"github.com/sdm-ctl/sdm-ctl/internal/config"
	"github.com/sdm-ctl/sdm-ctl/internal/player"
	"github.com/sdm-ctl/sdm-ctl/internal/rt"
	"github.com/sdm-ctl/sdm-ctl/internal/sdmlink"
	"github.com/sdm-ctl/sdm-ctl/internal/upnp"
)

const (
	DSDModeNative = "native"
	DSDModeDoP    = "dop"

	InputModeAuto      = "auto"
	InputModeUPnP      = "upnp"
	InputModeSlimProto = "slimproto"
	InputModeAirPlay   = "airplay"
	InputModeSDMLink   = "sdmlink"

	SourceIdle      = "idle"
	SourceUPnP      = "upnp"
	SourceSlimProto = "slimproto"
	SourceAirPlay   = "airplay"
	SourceSDMLink   = "sdmlink"
	SourceTestbench = "testbench"
)

// SystemStatus is the consolidated JSON payload returned by GET /api/v1/status
// and streamed via GET /api/v1/ws/telemetry.
type SystemStatus struct {
	Timestamp       time.Time               `json:"timestamp"`
	DAC             *alsa.CardInfo          `json:"dac"`
	AvailableDACs   []alsa.CardInfo         `json:"available_dacs"`
	InputMode       string                  `json:"input_mode"` // "auto", "upnp", "slimproto", "airplay", "sdmlink"
	InputPath       string                  `json:"input_path"`
	OutputPath      string                  `json:"output_path"`
	DSDMode         string                  `json:"dsd_mode"`
	BufferPreset    string                  `json:"buffer_preset"` // "low", "balanced", "safe"
	IOMode          string                  `json:"io_mode"`       // "rw", "mmap"
	BitPerfectLock  bool                    `json:"bit_perfect_lock"`
	Mixer           alsa.MixerInfo          `json:"mixer"`
	ActiveSource    string                  `json:"active_source"` // "upnp", "slimproto", "airplay", "sdmlink", "testbench", "idle"
	Player          player.Status           `json:"player"`
	AirPlayStatus   string                  `json:"airplay_status"`
	AirPlayMeta     airplay.SessionMetadata `json:"airplay_meta"`
	SlimProtoStatus string                  `json:"slimproto_status"`
	SlimProtoServer string                  `json:"slimproto_server"`
	SDMLinkStatus   string                  `json:"sdmlink_status"`
	SDMLinkInfo     sdmlink.SessionInfo     `json:"sdmlink_info"`
	UPnPRenderer    string                  `json:"upnp_renderer"`
	ALSA            alsa.Telemetry          `json:"alsa"`
	Determinism     rt.ScopeSnapshot        `json:"determinism"`
}

// Service coordinates hardware detection, direct ALSA playback, hot-plug handling,
// UAC2 hardware mixer control, built-in UPnP DMR, Music Assistant SlimProto,
// built-in AirPlay 1 (RAOP), SDM-Link, DAC Testbench, and RT determinism telemetry.
type Service struct {
	cfg        config.Config
	logger     *slog.Logger
	detector   *alsa.Detector
	alsaRead   *alsa.TelemetryReader
	stateStore *config.StateStore
	player     *player.Player
	scope      *rt.DeterminismScope

	upnpStatusFn      func() string
	airplayStatusFn   func() string
	airplayMetaFn     func() airplay.SessionMetadata
	airplayDisconnFn  func()
	mdnsAirPlayToggle func(enabled bool)

	slimStatusFn    func() string
	slimDisconnFn   func()
	slimSetServerFn func(addr string)

	sdmLinkStatusFn  func() string
	sdmLinkInfoFn    func() sdmlink.SessionInfo
	sdmLinkDisconnFn func()

	mu             sync.RWMutex
	dac            *alsa.CardInfo
	preferredDACID string
	availableDACs  []alsa.CardInfo
	inputMode      string
	dsdMode        string
	bufferPreset   string
	ioMode         string
	bitPerfectLock bool
	friendlyName   string
	lmsServer      string
	lastSeenXRuns  uint64

	subMu       sync.Mutex
	subscribers map[chan SystemStatus]struct{}
	pollCancel  context.CancelFunc
}

// NewService constructs the core control-plane service, loading persisted state if available.
func NewService(
	cfg config.Config,
	logger *slog.Logger,
	detector *alsa.Detector,
	alsaRead *alsa.TelemetryReader,
	stateStore *config.StateStore,
	pl *player.Player,
) *Service {
	initialMode := cfg.DefaultDSDMode
	inputMode := InputModeAuto
	bufferPreset := player.BufferPresetBalanced
	ioMode := player.IOModeRW
	bitPerfectLock := true
	friendlyName := cfg.FriendlyName
	lmsServer := cfg.LMSServer
	var preferredDAC string

	if stateStore != nil {
		if saved, err := stateStore.Load(); err != nil {
			logger.Warn("failed to load persisted state", "err", err)
		} else {
			if saved.DSDMode == DSDModeNative || saved.DSDMode == DSDModeDoP {
				initialMode = saved.DSDMode
			}
			if isValidInputMode(saved.InputMode) {
				inputMode = saved.InputMode
			}
			if isValidBufferPreset(saved.BufferPreset) {
				bufferPreset = saved.BufferPreset
			}
			if isValidIOMode(saved.IOMode) {
				ioMode = saved.IOMode
			}
			if saved.BitPerfectLock != nil {
				bitPerfectLock = *saved.BitPerfectLock
			}
			if saved.DACID != "" {
				preferredDAC = saved.DACID
			}
			if saved.FriendlyName != "" {
				friendlyName = saved.FriendlyName
			}
			if lmsServer == "" && saved.LMSServer != "" {
				lmsServer = saved.LMSServer
			}
		}
	}

	if initialMode != DSDModeNative && initialMode != DSDModeDoP {
		initialMode = DSDModeNative
	}

	scope := rt.NewDeterminismScope()
	if pl != nil {
		pl.SetScope(scope)
	}

	return &Service{
		cfg:            cfg,
		logger:         logger,
		detector:       detector,
		alsaRead:       alsaRead,
		stateStore:     stateStore,
		player:         pl,
		scope:          scope,
		inputMode:      inputMode,
		dsdMode:        initialMode,
		bufferPreset:   bufferPreset,
		ioMode:         ioMode,
		bitPerfectLock: bitPerfectLock,
		preferredDACID: preferredDAC,
		friendlyName:   friendlyName,
		lmsServer:      lmsServer,
		subscribers:    make(map[chan SystemStatus]struct{}),
	}
}

// Scope returns the kernel/USB determinism microscope tracker.
func (s *Service) Scope() *rt.DeterminismScope {
	return s.scope
}

// LMSServer returns the effective configured Music Assistant / LMS server address (empty = auto UDP discovery).
func (s *Service) LMSServer() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lmsServer
}

// FriendlyName returns the effective UPnP / AirPlay / mDNS display name.
func (s *Service) FriendlyName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.friendlyName
}

// InputMode returns the active input policy ("auto", "upnp", "airplay").
func (s *Service) InputMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.inputMode
}

// SetUPnPStatusProvider hooks the built-in UPnP renderer's live status into SystemStatus.
func (s *Service) SetUPnPStatusProvider(fn func() string) {
	s.upnpStatusFn = fn
}

// SetAirPlayHooks connects the built-in AirPlay 1 (RAOP) server and mDNS advertisement toggle.
func (s *Service) SetAirPlayHooks(
	statusFn func() string,
	metaFn func() airplay.SessionMetadata,
	disconnectFn func(),
	mdnsToggleFn func(enabled bool),
) {
	s.airplayStatusFn = statusFn
	s.airplayMetaFn = metaFn
	s.airplayDisconnFn = disconnectFn
	s.mdnsAirPlayToggle = mdnsToggleFn
}

// SetSlimProtoHooks connects the built-in Music Assistant / SlimProto client.
func (s *Service) SetSlimProtoHooks(statusFn func() string, disconnectFn func(), setServerFn func(string)) {
	s.slimStatusFn = statusFn
	s.slimDisconnFn = disconnectFn
	s.slimSetServerFn = setServerFn
}

// SetSDMLinkHooks connects the built-in SDM-Link raw PCM/DSD receiver.
func (s *Service) SetSDMLinkHooks(statusFn func() string, infoFn func() sdmlink.SessionInfo, disconnectFn func()) {
	s.sdmLinkStatusFn = statusFn
	s.sdmLinkInfoFn = infoFn
	s.sdmLinkDisconnFn = disconnectFn
}

// SetSlimProtoServer updates and persists the Music Assistant / LMS server address (empty = auto discovery).
func (s *Service) SetSlimProtoServer(addr string) {
	s.mu.Lock()
	s.lmsServer = addr
	s.mu.Unlock()
	s.persistState()
	if s.slimSetServerFn != nil {
		s.slimSetServerFn(addr)
	}
}

// HandleHotplug responds to Linux Netlink USB/ALSA sound hot-plug events.
func (s *Service) HandleHotplug(ctx context.Context, ev alsa.HotplugEvent) {
	s.logger.Info("processing ALSA hot-plug event", "added", ev.Added, "removed", ev.Removed)

	if ev.Removed {
		s.mu.RLock()
		activeDAC := s.dac
		s.mu.RUnlock()

		cards, err := s.detector.ListUSBDACs()
		stillPresent := false
		if err == nil && activeDAC != nil {
			for _, c := range cards {
				if c.ID == activeDAC.ID && c.Index == activeDAC.Index {
					stillPresent = true
					break
				}
			}
		}
		if activeDAC != nil && !stillPresent {
			s.logger.Warn("active USB DAC disconnected; stopping playback cleanly", "dac", activeDAC.Name, "id", activeDAC.ID)
			if s.airplayDisconnFn != nil {
				s.airplayDisconnFn()
			}
			s.player.Stop()
		}
	}

	rescanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	card, err := s.RescanHardware(rescanCtx)
	if err != nil {
		s.logger.Info("hot-plug rescan: no USB DAC currently attached", "err", err)
	} else {
		s.logger.Info("hot-plug rescan: active USB DAC", "index", card.Index, "id", card.ID, "name", card.Name)
	}
	s.broadcast(ctx)
}

// RescanHardware detects all connected USB DACs and selects the preferred or top-priority DAC.
func (s *Service) RescanHardware(_ context.Context) (*alsa.CardInfo, error) {
	cards, err := s.detector.ListUSBDACs()
	if err != nil {
		s.mu.Lock()
		s.dac = nil
		s.availableDACs = nil
		s.mu.Unlock()
		return nil, err
	}
	if len(cards) == 0 {
		s.mu.Lock()
		s.dac = nil
		s.availableDACs = nil
		s.mu.Unlock()
		return nil, alsa.ErrNoUSBDACFound
	}

	s.mu.Lock()
	s.availableDACs = cards
	wantID := s.preferredDACID
	if s.dac != nil {
		wantID = s.dac.ID
	}
	var selected *alsa.CardInfo
	if wantID != "" {
		for i := range cards {
			if cards[i].ID == wantID {
				c := cards[i]
				selected = &c
				break
			}
		}
	}
	if selected == nil {
		c := cards[0]
		selected = &c
	}
	s.dac = selected
	bitPerfect := s.bitPerfectLock
	s.mu.Unlock()

	if bitPerfect {
		_ = alsa.SetHardwareMute(selected.Index, false)
		_ = alsa.SetHardwareVolume(selected.Index, 100)
	}

	return selected, nil
}

// SelectDAC switches the active USB DAC by ALSA card ID and stops any active stream.
func (s *Service) SelectDAC(_ context.Context, cardID string) (*alsa.CardInfo, error) {
	cards, err := s.detector.ListUSBDACs()
	if err != nil {
		return nil, err
	}
	var chosen *alsa.CardInfo
	for i := range cards {
		if cards[i].ID == cardID {
			c := cards[i]
			chosen = &c
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("USB DAC with card_id %q not found", cardID)
	}

	if s.airplayDisconnFn != nil {
		s.airplayDisconnFn()
	}
	s.player.Stop()

	s.mu.Lock()
	s.availableDACs = cards
	s.dac = chosen
	s.preferredDACID = chosen.ID
	bitPerfect := s.bitPerfectLock
	s.mu.Unlock()

	if bitPerfect {
		_ = alsa.SetHardwareMute(chosen.Index, false)
		_ = alsa.SetHardwareVolume(chosen.Index, 100)
	}

	s.persistState()
	s.alsaRead.ResetXRun()
	return chosen, nil
}

// SetDSDMode switches between "native" (DSD_U32_BE/LE) and "dop" (DSD over PCM S32_LE).
// If a DSD or DoP stream is actively playing, hot-reloads it seamlessly in the new mode.
func (s *Service) SetDSDMode(ctx context.Context, mode string) error {
	if mode != DSDModeNative && mode != DSDModeDoP {
		return fmt.Errorf("invalid dsd_mode %q: must be %q or %q", mode, DSDModeNative, DSDModeDoP)
	}

	s.mu.Lock()
	changed := s.dsdMode != mode
	s.dsdMode = mode
	s.mu.Unlock()

	s.persistState()
	s.logger.Info("switched DSD output mode", "dsd_mode", mode)

	if changed {
		st := s.player.Status()
		if st.State == "play" && st.Source == SourceUPnP && (st.StreamKind == string(player.KindDFF) || st.StreamKind == string(player.KindDSF) || st.IsDoPInput) {
			s.logger.Info("hot-reloading active DSD/DoP stream in new mode", "mode", mode, "elapsed", st.Elapsed)
			return s.hotReloadActiveStream(ctx, st.Elapsed)
		}
	}
	return nil
}

// SetInputMode selects the active input policy: "auto", "upnp", "slimproto", "airplay", or "sdmlink".
func (s *Service) SetInputMode(_ context.Context, mode string) error {
	if !isValidInputMode(mode) {
		return fmt.Errorf("invalid input_mode %q (want: auto, upnp, slimproto, airplay, sdmlink)", mode)
	}

	s.mu.Lock()
	s.inputMode = mode
	s.mu.Unlock()
	s.persistState()
	s.logger.Info("switched input mode", "input_mode", mode)

	airplayEnabled := mode == InputModeAuto || mode == InputModeAirPlay
	if s.mdnsAirPlayToggle != nil {
		s.mdnsAirPlayToggle(airplayEnabled)
	}

	if mode != InputModeAuto {
		active := s.player.Status().Source
		if active != "" && active != mode && active != SourceTestbench {
			s.releaseOtherSources(mode)
		}
	}
	return nil
}

// SetAudioConfig updates ALSA buffer preset ("low"|"balanced"|"safe") and/or IO mode ("rw"|"mmap"),
// persists them, and hot-reloads any active UPnP stream.
func (s *Service) SetAudioConfig(ctx context.Context, bufferPreset, ioMode string) error {
	if bufferPreset != "" && !isValidBufferPreset(bufferPreset) {
		return fmt.Errorf("invalid buffer_preset %q (want: low, balanced, safe)", bufferPreset)
	}
	if ioMode != "" && !isValidIOMode(ioMode) {
		return fmt.Errorf("invalid io_mode %q (want: rw, mmap)", ioMode)
	}

	s.mu.Lock()
	changed := false
	if bufferPreset != "" && s.bufferPreset != bufferPreset {
		s.bufferPreset = bufferPreset
		changed = true
	}
	if ioMode != "" && s.ioMode != ioMode {
		s.ioMode = ioMode
		changed = true
	}
	curPreset := s.bufferPreset
	curIO := s.ioMode
	s.mu.Unlock()

	s.persistState()
	s.logger.Info("updated ALSA audio config", "buffer_preset", curPreset, "io_mode", curIO)

	if changed {
		st := s.player.Status()
		if st.State == "play" && st.Source == SourceUPnP {
			s.logger.Info("hot-reloading active stream with new ALSA config", "buffer_preset", curPreset, "io_mode", curIO)
			return s.hotReloadActiveStream(ctx, st.Elapsed)
		}
	}
	return nil
}

func (s *Service) hotReloadActiveStream(_ context.Context, startSec float64) error {
	s.mu.RLock()
	dac := s.dac
	opts := player.PlayOptions{
		DSDMode:      s.dsdMode,
		BufferPreset: s.bufferPreset,
		IOMode:       s.ioMode,
		StartSec:     startSec,
	}
	s.mu.RUnlock()

	if dac == nil {
		return nil
	}
	opts.CardIndex = dac.Index
	opts.DACFormats = dac.Formats
	s.alsaRead.ResetXRun()
	return s.player.Play(opts)
}

// --- Source Arbitration & Unified DAC Acquisition ---

func (s *Service) sourceAllowed(src string) error {
	s.mu.RLock()
	mode := s.inputMode
	s.mu.RUnlock()
	if mode == InputModeAuto || mode == src {
		return nil
	}
	return fmt.Errorf("input is locked to %s; switch Input to Auto or %s", mode, src)
}

func (s *Service) releaseOtherSources(incoming string) {
	if incoming != SourceAirPlay && s.airplayDisconnFn != nil {
		if s.player.Status().Source == SourceAirPlay || (s.airplayMetaFn != nil && s.airplayMetaFn().Active) {
			s.airplayDisconnFn()
		}
	}
	if incoming != SourceSlimProto && s.slimDisconnFn != nil {
		if s.player.Status().Source == SourceSlimProto {
			s.slimDisconnFn()
		}
	}
	if incoming != SourceSDMLink && s.sdmLinkDisconnFn != nil {
		if s.player.Status().Source == SourceSDMLink || (s.sdmLinkInfoFn != nil && s.sdmLinkInfoFn().Active) {
			s.sdmLinkDisconnFn()
		}
	}
	if s.player.Status().Source != "" && s.player.Status().Source != incoming {
		s.player.Stop()
	}
}

func (s *Service) preparePlayOptions(ctx context.Context) (player.PlayOptions, *alsa.CardInfo, error) {
	s.mu.RLock()
	dac := s.dac
	opts := player.PlayOptions{
		DSDMode:      s.dsdMode,
		BufferPreset: s.bufferPreset,
		IOMode:       s.ioMode,
	}
	s.mu.RUnlock()

	if dac == nil {
		detected, err := s.RescanHardware(ctx)
		if err != nil {
			return opts, nil, fmt.Errorf("no USB DAC available: %w", err)
		}
		dac = detected
	}
	opts.CardIndex = dac.Index
	opts.DACFormats = dac.Formats
	s.alsaRead.ResetXRun()
	s.mu.Lock()
	s.lastSeenXRuns = 0
	s.mu.Unlock()
	return opts, dac, nil
}

// --- airplay.Backend implementation (in-process arbitration & direct ALSA streaming) ---

// AirPlayAllowed returns nil unless InputMode excludes AirPlay.
func (s *Service) AirPlayAllowed() error {
	return s.sourceAllowed(SourceAirPlay)
}

// StartAirPlayPCM stops any competing source and streams AirPlay S16_LE 44.1 kHz directly to ALSA.
func (s *Service) StartAirPlayPCM(ctx context.Context, codec string, pcmReader io.Reader) error {
	if err := s.AirPlayAllowed(); err != nil {
		return err
	}
	s.releaseOtherSources(SourceAirPlay)

	opts, _, err := s.preparePlayOptions(ctx)
	if err != nil {
		return err
	}
	inLabel := fmt.Sprintf("AirPlay (RAOP) · %s 44.1 kHz / 16-bit", codec)
	return s.player.PlayRawPCMStream(opts, SourceAirPlay, inLabel, pcmReader, 2, 44100, 16)
}

// StopAirPlayPCM stops ALSA playback if it belongs to AirPlay.
func (s *Service) StopAirPlayPCM() {
	if s.player.Status().Source == SourceAirPlay {
		s.player.Stop()
	}
}

// FlushAirPlayALSA drops ALSA buffer immediately on RTSP FLUSH/PAUSE.
func (s *Service) FlushAirPlayALSA() {
	if s.player.Status().Source == SourceAirPlay {
		s.player.FlushActiveSink()
	}
}

// SetAirPlayVolume forwards AirPlay volume changes to UAC2 hardware mixer (no-op when Bit-Perfect Lock is ON).
func (s *Service) SetAirPlayVolume(pct int, muted bool) {
	_ = s.SetVolumeControl(nil, &pct, &muted)
}

// --- slimproto.Backend implementation (Music Assistant / Lyrion LMS native client) ---

// SlimProtoAllowed returns nil unless InputMode excludes SlimProto.
func (s *Service) SlimProtoAllowed() error {
	return s.sourceAllowed(SourceSlimProto)
}

// SlimProtoCapabilities reports friendly name, DAC max rate, and Native DSD capability for HELO.
func (s *Service) SlimProtoCapabilities() (string, int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	maxRate := 192000
	supportsDSD := false
	if s.dac != nil {
		if s.dac.MaxSampleRate > 0 {
			maxRate = s.dac.MaxSampleRate
		}
		supportsDSD = s.dac.SupportsDSD
	}
	return s.friendlyName, maxRate, supportsDSD
}

// StartSlimProtoContainer streams FLAC/WAV/AIFF/DSF/DFF from Music Assistant directly to ALSA.
func (s *Service) StartSlimProtoContainer(title string, rc io.ReadCloser, contentType string, contentLen int64, onEnd func(error)) error {
	if err := s.SlimProtoAllowed(); err != nil {
		_ = rc.Close()
		return err
	}
	s.releaseOtherSources(SourceSlimProto)

	opts, _, err := s.preparePlayOptions(context.Background())
	if err != nil {
		_ = rc.Close()
		return err
	}
	return s.player.PlayContainerStream(opts, SourceSlimProto, title, rc, contentType, contentLen, onEnd)
}

// StartSlimProtoRawPCM streams headerless raw PCM from SlimProto directly to ALSA.
func (s *Service) StartSlimProtoRawPCM(title string, r io.Reader, channels, sampleRate, bitDepth int, bigEndian bool, onEnd func(error)) error {
	if err := s.SlimProtoAllowed(); err != nil {
		return err
	}
	s.releaseOtherSources(SourceSlimProto)

	opts, _, err := s.preparePlayOptions(context.Background())
	if err != nil {
		return err
	}
	var reqFmt uint32 = player.FmtS32LE
	if bitDepth == 16 && !bigEndian {
		reqFmt = player.FmtS16LE
	} else if bitDepth == 24 && !bigEndian {
		reqFmt = player.FmtS24_3LE
	}
	inLabel := fmt.Sprintf("Music Assistant · Raw PCM %d Hz / %d-bit", sampleRate, bitDepth)
	return s.player.PlayRawFrameStream(opts, SourceSlimProto, title, inLabel, r, reqFmt, channels, sampleRate, false, onEnd)
}

// StopSlimProto stops playback if currently owned by SlimProto.
func (s *Service) StopSlimProto() {
	if s.player.Status().Source == SourceSlimProto {
		s.player.Stop()
	}
}

// PauseSlimProto pauses/resumes SlimProto playback.
func (s *Service) PauseSlimProto(paused bool) {
	if s.player.Status().Source == SourceSlimProto {
		s.player.Pause(paused)
	}
}

// SetSlimProtoVolume maps Music Assistant volume to UAC2 hardware mixer (ignored when Bit-Perfect Lock is ON).
func (s *Service) SetSlimProtoVolume(pct int, muted bool) {
	_ = s.SetVolumeControl(nil, &pct, &muted)
}

// SlimProtoElapsedMs returns elapsed track playback milliseconds for STAT heartbeats.
func (s *Service) SlimProtoElapsedMs() uint32 {
	st := s.player.Status()
	if st.Source != SourceSlimProto {
		return 0
	}
	return uint32(st.Elapsed * 1000.0)
}

// --- sdmlink.Backend implementation (NAA / Diretta-style ultra-low-noise raw PCM/DSD sink) ---

// SDMLinkAllowed returns nil unless InputMode excludes SDM-Link.
func (s *Service) SDMLinkAllowed() error {
	return s.sourceAllowed(SourceSDMLink)
}

// StartSDMLinkStream streams raw pre-formatted PCM or Native DSD directly into ALSA with zero decode.
func (s *Service) StartSDMLinkStream(title, inputPath string, r io.Reader, alsaFmt uint32, channels, alsaRate int, isDSD bool) error {
	if err := s.SDMLinkAllowed(); err != nil {
		return err
	}
	s.releaseOtherSources(SourceSDMLink)

	opts, _, err := s.preparePlayOptions(context.Background())
	if err != nil {
		return err
	}
	return s.player.PlayRawFrameStream(opts, SourceSDMLink, title, inputPath, r, alsaFmt, channels, alsaRate, isDSD, nil)
}

// StopSDMLinkStream stops ALSA playback if currently owned by SDM-Link.
func (s *Service) StopSDMLinkStream() {
	if s.player.Status().Source == SourceSDMLink {
		s.player.Stop()
	}
}

// SDMLinkBufferFillPermille reports current ALSA buffer fullness (0..1000) and XRUN status for symmetric sender pacing.
func (s *Service) SDMLinkBufferFillPermille() (uint16, bool) {
	s.mu.RLock()
	dac := s.dac
	s.mu.RUnlock()
	if dac == nil {
		return 650, false
	}
	tel := s.alsaRead.Read(dac.Index)
	fill := uint16(tel.BufferFillPct * 10.0)
	if fill > 1000 {
		fill = 1000
	}
	return fill, tel.State == "XRUN"
}

// --- Built-in DAC Testbench & Automated Rate Sweep ---

// StartTestbench launches the built-in 64-bit signal generator directly on the selected USB DAC.
func (s *Service) StartTestbench(ctx context.Context, cfg player.TestbenchConfig) error {
	s.releaseOtherSources(SourceTestbench)
	opts, _, err := s.preparePlayOptions(ctx)
	if err != nil {
		return err
	}
	return s.player.PlayTestbench(opts, cfg)
}

// StopTestbench stops the signal generator if active.
func (s *Service) StopTestbench() {
	if s.player.Status().Source == SourceTestbench {
		s.player.Stop()
	}
}

// RunDACSweep probes and measures ALSA clock lock across all supported PCM and Native DSD rates.
func (s *Service) RunDACSweep(ctx context.Context) ([]player.SweepResult, error) {
	s.releaseOtherSources(SourceTestbench)
	opts, dac, err := s.preparePlayOptions(ctx)
	if err != nil {
		return nil, err
	}
	results := s.player.RunDACRateSweep(ctx, opts, dac.MaxSampleRate, dac.SupportsDSD)
	return results, nil
}

// ResetScopeStats clears latency histogram and XRUN blame telemetry.
func (s *Service) ResetScopeStats() {
	s.scope.ResetStats()
}

// --- UAC2 Hardware Volume & Bit-Perfect Lock ---

// SetVolumeControl updates BitPerfectLock, hardware volume (0..100), and/or mute state.
func (s *Service) SetVolumeControl(bitPerfectLock *bool, volume *int, mute *bool) error {
	s.mu.Lock()
	if bitPerfectLock != nil {
		s.bitPerfectLock = *bitPerfectLock
	}
	locked := s.bitPerfectLock
	dac := s.dac
	s.mu.Unlock()

	if bitPerfectLock != nil {
		s.persistState()
	}

	if dac == nil {
		return nil
	}

	if locked {
		_ = alsa.SetHardwareMute(dac.Index, false)
		_ = alsa.SetHardwareVolume(dac.Index, 100)
		return nil
	}

	var errs []error
	if mute != nil {
		if err := alsa.SetHardwareMute(dac.Index, *mute); err != nil {
			errs = append(errs, err)
		}
	}
	if volume != nil {
		if err := alsa.SetHardwareVolume(dac.Index, *volume); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// VolumeState implements upnp.Backend for RenderingControl GetVolume/GetMute.
func (s *Service) VolumeState() (int, bool) {
	s.mu.RLock()
	locked := s.bitPerfectLock
	dac := s.dac
	s.mu.RUnlock()

	if locked || dac == nil {
		return 100, false
	}
	m := alsa.ProbeMixer(dac.Index)
	if !m.Available {
		return 100, false
	}
	return m.Volume, m.Muted
}

// SetVolume implements upnp.Backend for RenderingControl SetVolume.
func (s *Service) SetVolume(volume int) error {
	return s.SetVolumeControl(nil, &volume, nil)
}

// SetMute implements upnp.Backend for RenderingControl SetMute.
func (s *Service) SetMute(muted bool) error {
	return s.SetVolumeControl(nil, nil, &muted)
}

func (s *Service) persistState() {
	if s.stateStore == nil {
		return
	}
	s.mu.RLock()
	bp := s.bitPerfectLock
	st := config.PersistedState{
		DACID:          s.preferredDACID,
		InputMode:      s.inputMode,
		DSDMode:        s.dsdMode,
		BufferPreset:   s.bufferPreset,
		IOMode:         s.ioMode,
		BitPerfectLock: &bp,
		FriendlyName:   s.friendlyName,
		LMSServer:      s.lmsServer,
	}
	s.mu.RUnlock()

	if err := s.stateStore.Save(st); err != nil {
		s.logger.Warn("failed to persist state", "err", err)
	}
}

// --- upnp.Backend playback implementation + direct REST Play ---

// LoadURI sets the next stream URI on the built-in direct ALSA player.
func (s *Service) LoadURI(_ context.Context, uri, metadata string) error {
	if err := s.sourceAllowed(SourceUPnP); err != nil {
		return err
	}
	s.releaseOtherSources(SourceUPnP)
	s.player.Load(uri, metadata)
	return nil
}

// QueueNextURI queues a follow-up track URI for gapless playback.
func (s *Service) QueueNextURI(_ context.Context, uri, metadata string) error {
	s.player.QueueNext(uri, metadata)
	return nil
}

// PlayLoaded opens the USB DAC directly and starts streaming the loaded URI.
func (s *Service) PlayLoaded(ctx context.Context) error {
	if err := s.sourceAllowed(SourceUPnP); err != nil {
		return err
	}
	s.releaseOtherSources(SourceUPnP)

	opts, _, err := s.preparePlayOptions(ctx)
	if err != nil {
		return err
	}
	return s.player.Play(opts)
}

// Play directly loads and plays an HTTP audio stream (used by POST /api/v1/play).
func (s *Service) Play(ctx context.Context, meta upnp.StreamMetadata) error {
	if err := s.LoadURI(ctx, meta.URL, meta.Title); err != nil {
		return err
	}
	return s.PlayLoaded(ctx)
}

// Stop stops all active playback across UPnP, SlimProto, AirPlay, SDM-Link, and Testbench.
func (s *Service) Stop() error {
	s.releaseOtherSources("")
	s.player.Stop()
	return nil
}

// Pause pauses or resumes active playback.
func (s *Service) Pause(paused bool) error {
	s.player.Pause(paused)
	return nil
}

// Seek repositions playback to seconds via HTTP Range / native FLAC seek.
func (s *Service) Seek(seconds float64) error {
	return s.player.Seek(seconds)
}

// TransportSnapshot returns live player state for the built-in UPnP DMR.
func (s *Service) TransportSnapshot() upnp.TransportSnapshot {
	st := s.player.Status()
	if st.Source != SourceUPnP {
		return upnp.TransportSnapshot{State: "STOPPED"}
	}
	upnpState := "STOPPED"
	switch st.State {
	case "play":
		upnpState = "PLAYING"
	case "pause":
		upnpState = "PAUSED_PLAYBACK"
	}
	return upnp.TransportSnapshot{
		State:    upnpState,
		URI:      st.URI,
		Title:    st.Title,
		Elapsed:  st.Elapsed,
		Duration: st.Duration,
	}
}

// Release forcibly frees the ALSA hardware device across all transports.
func (s *Service) Release(_ context.Context) error {
	s.releaseOtherSources("")
	s.player.Stop()
	return nil
}

// ResetXRun resets the ALSA XRUN counter and XRUN blame indicator.
func (s *Service) ResetXRun() {
	s.alsaRead.ResetXRun()
	s.mu.Lock()
	s.lastSeenXRuns = 0
	s.mu.Unlock()
	s.scope.ResetStats()
}

// Status returns a complete snapshot of DAC, DSD mode, ALSA engine config, mixer, all transports, RT scope, and telemetry.
func (s *Service) Status(_ context.Context) SystemStatus {
	s.mu.RLock()
	dac := s.dac
	available := append([]alsa.CardInfo(nil), s.availableDACs...)
	inputMode := s.inputMode
	dsdMode := s.dsdMode
	bufferPreset := s.bufferPreset
	ioMode := s.ioMode
	bitPerfectLock := s.bitPerfectLock
	lmsServer := s.lmsServer
	prevXRuns := s.lastSeenXRuns
	s.mu.RUnlock()

	plStatus := s.player.Status()

	var (
		alsaTelemetry alsa.Telemetry
		mixerInfo     alsa.MixerInfo
	)
	if dac != nil {
		alsaTelemetry = s.alsaRead.Read(dac.Index)
		mixerInfo = alsa.ProbeMixer(dac.Index)
	} else {
		alsaTelemetry = alsa.Telemetry{State: "CLOSED", EffectiveRate: "—"}
		mixerInfo = alsa.MixerInfo{Volume: 100}
	}

	if alsaTelemetry.XRunCount > prevXRuns {
		s.mu.Lock()
		s.lastSeenXRuns = alsaTelemetry.XRunCount
		s.mu.Unlock()
		s.scope.AttributeXRUN()
	}

	airplayStatus := "stopped"
	if s.airplayStatusFn != nil {
		airplayStatus = s.airplayStatusFn()
	}
	var airplayMeta airplay.SessionMetadata
	if s.airplayMetaFn != nil {
		airplayMeta = s.airplayMetaFn()
	}

	slimStatus := "disabled"
	if s.slimStatusFn != nil {
		slimStatus = s.slimStatusFn()
	}

	sdmStatus := "stopped"
	if s.sdmLinkStatusFn != nil {
		sdmStatus = s.sdmLinkStatusFn()
	}
	var sdmInfo sdmlink.SessionInfo
	if s.sdmLinkInfoFn != nil {
		sdmInfo = s.sdmLinkInfoFn()
	}

	upnpStatus := "stopped"
	if s.upnpStatusFn != nil {
		upnpStatus = s.upnpStatusFn()
	}

	activeSource := inferActiveSource(plStatus, alsaTelemetry)
	inputPath, outputPath := buildUnifiedSignalPaths(activeSource, inputMode, plStatus, airplayMeta, sdmInfo, alsaTelemetry)

	return SystemStatus{
		Timestamp:       time.Now().UTC(),
		DAC:             dac,
		AvailableDACs:   available,
		InputMode:       inputMode,
		InputPath:       inputPath,
		OutputPath:      outputPath,
		DSDMode:         dsdMode,
		BufferPreset:    bufferPreset,
		IOMode:          ioMode,
		BitPerfectLock:  bitPerfectLock,
		Mixer:           mixerInfo,
		ActiveSource:    activeSource,
		Player:          plStatus,
		AirPlayStatus:   airplayStatus,
		AirPlayMeta:     airplayMeta,
		SlimProtoStatus: slimStatus,
		SlimProtoServer: lmsServer,
		SDMLinkStatus:   sdmStatus,
		SDMLinkInfo:     sdmInfo,
		UPnPRenderer:    upnpStatus,
		ALSA:            alsaTelemetry,
		Determinism:     s.scope.Snapshot(),
	}
}

// Subscribe registers a telemetry stream subscriber.
// Background 250ms polling runs only while at least one subscriber is connected.
func (s *Service) Subscribe() (<-chan SystemStatus, func()) {
	ch := make(chan SystemStatus, 4)

	s.subMu.Lock()
	s.subscribers[ch] = struct{}{}
	if len(s.subscribers) == 1 {
		pollCtx, cancel := context.WithCancel(context.Background())
		s.pollCancel = cancel
		go s.runTelemetryLoop(pollCtx)
	}
	s.subMu.Unlock()

	unsubscribe := func() {
		s.subMu.Lock()
		if _, ok := s.subscribers[ch]; ok {
			delete(s.subscribers, ch)
			close(ch)
		}
		if len(s.subscribers) == 0 && s.pollCancel != nil {
			s.pollCancel()
			s.pollCancel = nil
		}
		s.subMu.Unlock()
	}

	return ch, unsubscribe
}

// Shutdown closes all active SSE telemetry subscribers and stops the polling loop for instant HTTP shutdown.
func (s *Service) Shutdown() {
	s.subMu.Lock()
	if s.pollCancel != nil {
		s.pollCancel()
		s.pollCancel = nil
	}
	for ch := range s.subscribers {
		delete(s.subscribers, ch)
		close(ch)
	}
	s.subMu.Unlock()
}

func (s *Service) runTelemetryLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.TelemetryInterval)
	defer ticker.Stop()

	s.broadcast(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.broadcast(ctx)
		}
	}
}

func (s *Service) broadcast(ctx context.Context) {
	snap := s.Status(ctx)

	s.subMu.Lock()
	defer s.subMu.Unlock()
	for ch := range s.subscribers {
		select {
		case ch <- snap:
		default:
		}
	}
}

func inferActiveSource(plStatus player.Status, alsaTel alsa.Telemetry) string {
	if plStatus.State == "play" || plStatus.State == "pause" {
		switch plStatus.Source {
		case SourceAirPlay, SourceSlimProto, SourceSDMLink, SourceTestbench, SourceUPnP:
			return plStatus.Source
		default:
			return SourceUPnP
		}
	}
	if alsaTel.State != "" && alsaTel.State != "CLOSED" {
		return SourceUPnP
	}
	return SourceIdle
}

func isValidBufferPreset(v string) bool {
	return v == player.BufferPresetLow || v == player.BufferPresetBalanced || v == player.BufferPresetSafe
}

func isValidIOMode(v string) bool {
	return v == player.IOModeRW || v == player.IOModeMMAP
}

func isValidInputMode(v string) bool {
	switch v {
	case InputModeAuto, InputModeUPnP, InputModeSlimProto, InputModeAirPlay, InputModeSDMLink:
		return true
	default:
		return false
	}
}

func buildUnifiedSignalPaths(
	activeSource, inputMode string,
	pl player.Status,
	apMeta airplay.SessionMetadata,
	sdmInfo sdmlink.SessionInfo,
	alsaTel alsa.Telemetry,
) (inPath, outPath string) {
	fallbackOut := func() string {
		if pl.OutputPath != "" {
			return pl.OutputPath
		}
		if alsaTel.Format != "" && alsaTel.EffectiveRate != "" {
			return fmt.Sprintf("%s · %s", alsaTel.Format, alsaTel.EffectiveRate)
		}
		return "Direct ALSA"
	}

	switch activeSource {
	case SourceUPnP:
		inPath = pl.InputPath
		if inPath == "" {
			inPath = "UPnP / Direct HTTP"
		}
		return inPath, fallbackOut()
	case SourceSlimProto:
		inPath = pl.InputPath
		if inPath == "" {
			inPath = "Music Assistant · SlimProto"
		} else {
			inPath = "Music Assistant · " + inPath
		}
		return inPath, fallbackOut()
	case SourceAirPlay:
		inPath = pl.InputPath
		if inPath == "" {
			codec := apMeta.Codec
			if codec == "" {
				codec = "ALAC"
			}
			inPath = fmt.Sprintf("AirPlay (RAOP) · %s 44.1 kHz / 16-bit", codec)
		}
		return inPath, fallbackOut()
	case SourceSDMLink:
		inPath = pl.InputPath
		if inPath == "" {
			inPath = fmt.Sprintf("SDM-Link · %s (%d Hz)", sdmInfo.Format, sdmInfo.SampleRate)
		}
		return inPath, fallbackOut()
	case SourceTestbench:
		inPath = pl.InputPath
		if inPath == "" {
			inPath = "DAC Testbench · 64-bit Generator"
		}
		return inPath, fallbackOut()
	default:
		switch inputMode {
		case InputModeUPnP:
			inPath = "UPnP / Direct (эксклюзивно)"
		case InputModeSlimProto:
			inPath = "Music Assistant / SlimProto (эксклюзивно)"
		case InputModeAirPlay:
			inPath = "AirPlay RAOP (эксклюзивно)"
		case InputModeSDMLink:
			inPath = "SDM-Link Raw Transport (эксклюзивно)"
		default:
			inPath = "Авто · UPnP + Music Assistant + AirPlay + SDM-Link"
		}
		return inPath, "ALSA IDLE · нет сигнала"
	}
}
