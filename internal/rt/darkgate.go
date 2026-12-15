package rt

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DarkGateStatus reports the live state of Dark-Hardware Gate (H2):
// peripheral LED timer suppression, USB DAC/hub runtime PM lock, and MMC writeback deferral.
type DarkGateStatus struct {
	Enabled           bool `json:"enabled"`
	Active            bool `json:"active"`
	LEDsBlanked       int  `json:"leds_blanked"`
	USBPortsLocked    int  `json:"usb_ports_locked"`
	WritebackDeferred bool `json:"writeback_deferred"`
}

type savedLEDState struct {
	dir            string
	origTrigger    string
	origBrightness string
}

type savedUSBPowerState struct {
	controlPath string
	origControl string
}

// DarkGate silences non-essential SBC board peripherals while ALSA is streaming
// and cleanly restores them on idle or daemon shutdown.
type DarkGate struct {
	sysRoot  string
	procRoot string
	dryRun   bool
	logger   *slog.Logger

	mu                sync.Mutex
	enabled           bool
	active            bool
	wantStreaming     bool
	activeCardIdx     int
	savedLEDs         []savedLEDState
	savedUSB          []savedUSBPowerState
	usbLockedCount    int
	savedWriteback    string
	writebackModified bool
}

// NewDarkGate creates a Dark-Hardware Gate controller rooted at /sys and /proc.
func NewDarkGate(enabled, dryRun bool, logger *slog.Logger) *DarkGate {
	return newDarkGateWithRoots("/sys", "/proc", enabled, dryRun, logger)
}

func newDarkGateWithRoots(sysRoot, procRoot string, enabled, dryRun bool, logger *slog.Logger) *DarkGate {
	return &DarkGate{
		sysRoot:       sysRoot,
		procRoot:      procRoot,
		dryRun:        dryRun,
		logger:        logger,
		enabled:       enabled,
		activeCardIdx: -1,
	}
}

// SetEnabled enables or disables Dark-Hardware Gate live, engaging or restoring immediately as needed.
func (g *DarkGate) SetEnabled(enabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.enabled == enabled {
		return
	}
	g.enabled = enabled
	if !enabled && g.active {
		g.disengageLocked()
	} else if enabled && g.wantStreaming && !g.active {
		g.engageLocked(g.activeCardIdx)
	}
}

// SetStreaming notifies DarkGate whether ALSA is actively clocked (playback or Clock-Hold).
func (g *DarkGate) SetStreaming(streaming bool, cardIndex int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wantStreaming = streaming
	if cardIndex >= 0 {
		g.activeCardIdx = cardIndex
	}
	if streaming && g.enabled && !g.active {
		g.engageLocked(g.activeCardIdx)
	} else if !streaming && g.active {
		g.disengageLocked()
	}
}

// Shutdown unconditionally restores any gated LEDs, USB power policies, and VM writeback timers.
func (g *DarkGate) Shutdown() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wantStreaming = false
	if g.active {
		g.disengageLocked()
	}
}

// Status returns the current Dark-Hardware Gate snapshot.
func (g *DarkGate) Status() DarkGateStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	return DarkGateStatus{
		Enabled:           g.enabled,
		Active:            g.active,
		LEDsBlanked:       len(g.savedLEDs),
		USBPortsLocked:    g.usbLockedCount,
		WritebackDeferred: g.writebackModified,
	}
}

func (g *DarkGate) engageLocked(cardIndex int) {
	if g.dryRun {
		g.active = true
		return
	}

	g.savedLEDs = nil
	g.savedUSB = nil
	g.usbLockedCount = 0
	g.savedWriteback = ""
	g.writebackModified = false

	// 1. Blank board GPIO LEDs & disable kernel ledtrig-* heartbeat/mmc0 softirq timers.
	ledsDir := filepath.Join(g.sysRoot, "class", "leds")
	if entries, err := os.ReadDir(ledsDir); err == nil {
		for _, e := range entries {
			dir := filepath.Join(ledsDir, e.Name())
			trigPath := filepath.Join(dir, "trigger")
			brightPath := filepath.Join(dir, "brightness")

			var origTrig, origBright string
			if raw, err := os.ReadFile(trigPath); err == nil {
				origTrig = extractActiveLEDTrigger(string(raw))
			}
			if raw, err := os.ReadFile(brightPath); err == nil {
				origBright = strings.TrimSpace(string(raw))
			}

			wrote := false
			if err := os.WriteFile(trigPath, []byte("none"), 0o644); err == nil {
				wrote = true
			}
			if err := os.WriteFile(brightPath, []byte("0"), 0o644); err == nil {
				wrote = true
			}
			if wrote {
				g.savedLEDs = append(g.savedLEDs, savedLEDState{
					dir:            dir,
					origTrigger:    origTrig,
					origBrightness: origBright,
				})
			}
		}
	}

	// 2. Lock USB DAC & parent root hub / xHCI controller runtime PM to "on" (disable autosuspend).
	seenCtrl := make(map[string]bool)
	lockUSBPath := func(devDir string) {
		cur := devDir
		for depth := 0; depth < 5 && cur != "" && cur != "/" && cur != "."; depth++ {
			ctrlPath := filepath.Join(cur, "power", "control")
			if !seenCtrl[ctrlPath] {
				if raw, err := os.ReadFile(ctrlPath); err == nil {
					seenCtrl[ctrlPath] = true
					orig := strings.TrimSpace(string(raw))
					if orig == "on" {
						g.usbLockedCount++
					} else if err := os.WriteFile(ctrlPath, []byte("on"), 0o644); err == nil {
						g.savedUSB = append(g.savedUSB, savedUSBPowerState{
							controlPath: ctrlPath,
							origControl: orig,
						})
						g.usbLockedCount++
					}
				}
			}
			cur = filepath.Dir(cur)
		}
	}

	if cardIndex >= 0 {
		cardLink := filepath.Join(g.sysRoot, "class", "sound", fmt.Sprintf("card%d", cardIndex), "device")
		if resolved, err := filepath.EvalSymlinks(cardLink); err == nil {
			lockUSBPath(resolved)
		}
	}
	usbDevsDir := filepath.Join(g.sysRoot, "bus", "usb", "devices")
	if entries, err := os.ReadDir(usbDevsDir); err == nil {
		for _, e := range entries {
			p := filepath.Join(usbDevsDir, e.Name())
			if raw, err := os.ReadFile(filepath.Join(p, "bInterfaceClass")); err == nil {
				if strings.TrimSpace(string(raw)) == "01" {
					if resolved, err := filepath.EvalSymlinks(p); err == nil {
						lockUSBPath(resolved)
					} else {
						lockUSBPath(p)
					}
				}
			}
		}
	}

	// 3. Defer kernel dirty page writeback (vm.dirty_writeback_centisecs -> 60000 = 10 min)
	// so kworker/flush never wakes MMC/SD DMA mid-track.
	wbPath := filepath.Join(g.procRoot, "sys", "vm", "dirty_writeback_centisecs")
	if raw, err := os.ReadFile(wbPath); err == nil {
		orig := strings.TrimSpace(string(raw))
		if orig != "" && orig != "60000" {
			if err := os.WriteFile(wbPath, []byte("60000"), 0o644); err == nil {
				g.savedWriteback = orig
				g.writebackModified = true
			}
		}
	}

	g.active = true
	if g.logger != nil && (len(g.savedLEDs) > 0 || g.usbLockedCount > 0 || g.writebackModified) {
		g.logger.Info("Dark-Hardware Gate engaged",
			"leds_blanked", len(g.savedLEDs),
			"usb_pm_locked", g.usbLockedCount,
			"writeback_deferred", g.writebackModified,
		)
	}
}

func (g *DarkGate) disengageLocked() {
	if g.dryRun {
		g.active = false
		return
	}

	if g.writebackModified && g.savedWriteback != "" {
		wbPath := filepath.Join(g.procRoot, "sys", "vm", "dirty_writeback_centisecs")
		_ = os.WriteFile(wbPath, []byte(g.savedWriteback), 0o644)
	}

	for _, u := range g.savedUSB {
		if u.origControl != "" {
			_ = os.WriteFile(u.controlPath, []byte(u.origControl), 0o644)
		}
	}

	for _, led := range g.savedLEDs {
		if led.origTrigger != "" && led.origTrigger != "none" {
			_ = os.WriteFile(filepath.Join(led.dir, "trigger"), []byte(led.origTrigger), 0o644)
		} else if led.origBrightness != "" {
			_ = os.WriteFile(filepath.Join(led.dir, "brightness"), []byte(led.origBrightness), 0o644)
		}
	}

	g.active = false
	g.savedLEDs = nil
	g.savedUSB = nil
	g.usbLockedCount = 0
	g.savedWriteback = ""
	g.writebackModified = false
}

func extractActiveLEDTrigger(raw string) string {
	open := strings.IndexByte(raw, '[')
	closeIdx := strings.IndexByte(raw, ']')
	if open >= 0 && closeIdx > open+1 {
		return strings.TrimSpace(raw[open+1 : closeIdx])
	}
	return strings.TrimSpace(raw)
}
