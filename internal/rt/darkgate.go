package rt

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// DarkGateStatus reports the live state of Dark-Hardware Gate (H2),
// PM QoS C-State Lock (H9), and Tickless-Grade Core Shield (H10).
type DarkGateStatus struct {
	Enabled           bool `json:"enabled"`
	Active            bool `json:"active"`
	LEDsBlanked       int  `json:"leds_blanked"`
	USBPortsLocked    int  `json:"usb_ports_locked"`
	WritebackDeferred bool `json:"writeback_deferred"`
	CStateLocked      bool `json:"cstate_locked"`
	CoreShielded      bool `json:"core_shielded"`
	ShieldedQueues    int  `json:"shielded_queues"`
}

type savedLEDState struct {
	dir            string
	origTrigger    string
	origBrightness string
}

type savedSysFile struct {
	path    string
	origVal string
}

// DarkGate silences non-essential SBC board peripherals, locks CPU C-states via /dev/cpu_dma_latency (0 us),
// and shields the isolated RT audio core from network RPS softirqs, unbound kworkers, and 1 Hz vmstat timers
// while ALSA is streaming — cleanly restoring everything on idle or daemon shutdown.
type DarkGate struct {
	sysRoot        string
	procRoot       string
	dmaLatencyPath string
	numCPUs        int
	audioCore      int
	dryRun         bool
	logger         *slog.Logger

	mu                sync.Mutex
	enabled           bool
	active            bool
	wantStreaming     bool
	activeCardIdx     int
	savedLEDs         []savedLEDState
	savedUSB          []savedSysFile
	usbLockedCount    int
	savedWriteback    string
	writebackModified bool

	// H9: PM QoS /dev/cpu_dma_latency + cpuidle deeper C-states
	dmaLatencyFile *os.File
	savedCPUIdle   []savedSysFile
	cstateLocked   bool

	// H10: Tickless-Grade Core Shield (RPS softirqs, workqueue/cpumask, vm.stat_interval)
	savedShieldFiles []savedSysFile
	coreShielded     bool
	shieldedQueues   int
}

// NewDarkGate creates a Dark-Hardware Gate + C-State + Core-Shield controller.
func NewDarkGate(enabled, dryRun bool, logger *slog.Logger) *DarkGate {
	return newDarkGateWithRoots("/sys", "/proc", "/dev/cpu_dma_latency", runtime.NumCPU(), AudioCoreIndex(), enabled, dryRun, logger)
}

func newDarkGateWithRoots(
	sysRoot, procRoot, dmaLatencyPath string,
	numCPUs, audioCore int,
	enabled, dryRun bool,
	logger *slog.Logger,
) *DarkGate {
	return &DarkGate{
		sysRoot:        sysRoot,
		procRoot:       procRoot,
		dmaLatencyPath: dmaLatencyPath,
		numCPUs:        numCPUs,
		audioCore:      audioCore,
		dryRun:         dryRun,
		logger:         logger,
		enabled:        enabled,
		activeCardIdx:  -1,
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

// Shutdown unconditionally restores any gated LEDs, USB PM, C-states, RPS/workqueue masks, and VM timers.
func (g *DarkGate) Shutdown() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wantStreaming = false
	if g.active {
		g.disengageLocked()
	}
}

// Status returns the current Dark-Hardware Gate, C-State Lock, and Core-Shield snapshot.
func (g *DarkGate) Status() DarkGateStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	return DarkGateStatus{
		Enabled:           g.enabled,
		Active:            g.active,
		LEDsBlanked:       len(g.savedLEDs),
		USBPortsLocked:    g.usbLockedCount,
		WritebackDeferred: g.writebackModified,
		CStateLocked:      g.cstateLocked,
		CoreShielded:      g.coreShielded,
		ShieldedQueues:    g.shieldedQueues,
	}
}

func (g *DarkGate) engageLocked(cardIndex int) {
	if g.dryRun {
		g.active = true
		g.cstateLocked = true
		g.coreShielded = g.numCPUs >= 2
		return
	}

	g.savedLEDs = nil
	g.savedUSB = nil
	g.usbLockedCount = 0
	g.savedWriteback = ""
	g.writebackModified = false
	g.savedCPUIdle = nil
	g.cstateLocked = false
	g.savedShieldFiles = nil
	g.coreShielded = false
	g.shieldedQueues = 0

	// 1. H2: Blank board GPIO LEDs & disable kernel ledtrig-* heartbeat/mmc0 softirq timers.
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

	// 2. H2: Lock USB DAC & parent root hub / xHCI controller runtime PM to "on".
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
						g.savedUSB = append(g.savedUSB, savedSysFile{
							path:    ctrlPath,
							origVal: orig,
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

	// 3. H2: Defer kernel dirty page writeback (vm.dirty_writeback_centisecs -> 60000 = 10 min).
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

	// 4. H9: PM QoS C-State Lock (/dev/cpu_dma_latency = int32(0) us) + disable deeper cpuidle states on AudioCore.
	if g.dmaLatencyPath != "" {
		if f, err := os.OpenFile(g.dmaLatencyPath, os.O_WRONLY, 0); err == nil {
			var zero [4]byte
			binary.LittleEndian.PutUint32(zero[:], 0)
			if _, wErr := f.Write(zero[:]); wErr == nil {
				g.dmaLatencyFile = f
				g.cstateLocked = true
			} else {
				_ = f.Close()
			}
		}
	}
	shieldCores := []int{g.audioCore}
	if g.numCPUs >= 4 && g.numCPUs-2 >= 0 && g.numCPUs-2 != g.audioCore {
		// Also lock C-states and evict kworkers/RPS off the dedicated USB 2.0 xHCI 125us IRQ core!
		shieldCores = append(shieldCores, g.numCPUs-2)
	}
	for _, coreIdx := range shieldCores {
		cpuIdleDir := filepath.Join(g.sysRoot, "devices", "system", "cpu", fmt.Sprintf("cpu%d", coreIdx), "cpuidle")
		if entries, err := os.ReadDir(cpuIdleDir); err == nil {
			// Disable deep sleep states state1..stateN (leaving state0 light WFI if multiple states exist).
			for _, e := range entries {
				name := e.Name()
				if !strings.HasPrefix(name, "state") || (len(entries) > 1 && name == "state0") {
					continue
				}
				disPath := filepath.Join(cpuIdleDir, name, "disable")
				if raw, err := os.ReadFile(disPath); err == nil {
					orig := strings.TrimSpace(string(raw))
					if orig == "0" {
						if err := os.WriteFile(disPath, []byte("1"), 0o644); err == nil {
							g.savedCPUIdle = append(g.savedCPUIdle, savedSysFile{path: disPath, origVal: orig})
							g.cstateLocked = true
						}
					}
				}
			}
		}
	}

	// 5. H10: Tickless-Grade Core Shield — evict AudioCore (and USBIRQCore on 4+ core SBCs) from RPS softirqs, unbound kworkers, and 1 Hz vmstat IPIs.
	if g.numCPUs >= 2 && g.audioCore > 0 && g.audioCore < 63 {
		shieldBits := uint64(0)
		for _, c := range shieldCores {
			if c > 0 && c < 63 {
				shieldBits |= uint64(1) << uint(c)
			}
		}
		allMask := (uint64(1) << uint(g.numCPUs)) - 1
		houseMask := allMask &^ shieldBits
		if houseMask == 0 {
			houseMask = 0x1
		}
		houseHex := fmt.Sprintf("%x", houseMask)

		// 5a. Unbound kernel workqueues -> housekeeping cores only (e.g. "3" = CPU 0-1 on 4-core NanoPi).
		wqPath := filepath.Join(g.sysRoot, "devices", "virtual", "workqueue", "cpumask")
		if raw, err := os.ReadFile(wqPath); err == nil {
			orig := strings.TrimSpace(string(raw))
			if maskVal, pErr := strconv.ParseUint(orig, 16, 64); pErr == nil && (maskVal&shieldBits) != 0 {
				cleared := maskVal &^ shieldBits
				nextHex := houseHex
				if cleared != 0 {
					nextHex = fmt.Sprintf("%x", cleared)
				}
				if err := os.WriteFile(wqPath, []byte(nextHex), 0o644); err == nil {
					g.savedShieldFiles = append(g.savedShieldFiles, savedSysFile{path: wqPath, origVal: orig})
					g.coreShielded = true
				}
			}
		}

		// 5b. Network Receive Packet Steering (RPS) -> clear shielded RT cores from /sys/class/net/*/queues/rx-*/rps_cpus.
		netDir := filepath.Join(g.sysRoot, "class", "net")
		if nics, err := os.ReadDir(netDir); err == nil {
			for _, nic := range nics {
				if nic.Name() == "lo" {
					continue
				}
				qDir := filepath.Join(netDir, nic.Name(), "queues")
				qEntries, qErr := os.ReadDir(qDir)
				if qErr != nil {
					continue
				}
				for _, qe := range qEntries {
					if !strings.HasPrefix(qe.Name(), "rx-") {
						continue
					}
					rpsPath := filepath.Join(qDir, qe.Name(), "rps_cpus")
					raw, rErr := os.ReadFile(rpsPath)
					if rErr != nil {
						continue
					}
					orig := strings.TrimSpace(string(raw))
					maskVal, pErr := strconv.ParseUint(strings.ReplaceAll(orig, ",", ""), 16, 64)
					if pErr != nil || maskVal == 0 || (maskVal&shieldBits) == 0 {
						continue
					}
					cleared := maskVal &^ shieldBits
					nextHex := houseHex
					if cleared != 0 {
						nextHex = fmt.Sprintf("%x", cleared)
					}
					if err := os.WriteFile(rpsPath, []byte(nextHex), 0o644); err == nil {
						g.savedShieldFiles = append(g.savedShieldFiles, savedSysFile{path: rpsPath, origVal: orig})
						g.shieldedQueues++
						g.coreShielded = true
					}
				}
			}
		}
	}

	// 5c. Defer 1 Hz vmstat_shepherd per-CPU IPI timer (/proc/sys/vm/stat_interval: 1s -> 120s).
	vmStatPath := filepath.Join(g.procRoot, "sys", "vm", "stat_interval")
	if raw, err := os.ReadFile(vmStatPath); err == nil {
		orig := strings.TrimSpace(string(raw))
		if orig != "" && orig != "120" {
			if err := os.WriteFile(vmStatPath, []byte("120"), 0o644); err == nil {
				g.savedShieldFiles = append(g.savedShieldFiles, savedSysFile{path: vmStatPath, origVal: orig})
				g.coreShielded = true
			}
		}
	}

	g.active = true
	if g.logger != nil && (len(g.savedLEDs) > 0 || g.usbLockedCount > 0 || g.writebackModified || g.cstateLocked || g.coreShielded) {
		g.logger.Info("Dark-Hardware Gate & Core Shield engaged",
			"leds_blanked", len(g.savedLEDs),
			"usb_pm_locked", g.usbLockedCount,
			"writeback_deferred", g.writebackModified,
			"cstate_locked", g.cstateLocked,
			"core_shielded", g.coreShielded,
			"rps_queues_shielded", g.shieldedQueues,
		)
	}
}

func (g *DarkGate) disengageLocked() {
	if g.dryRun {
		g.active = false
		g.cstateLocked = false
		g.coreShielded = false
		return
	}

	if g.dmaLatencyFile != nil {
		_ = g.dmaLatencyFile.Close()
		g.dmaLatencyFile = nil
	}
	for _, s := range g.savedCPUIdle {
		_ = os.WriteFile(s.path, []byte(s.origVal), 0o644)
	}
	for _, s := range g.savedShieldFiles {
		_ = os.WriteFile(s.path, []byte(s.origVal), 0o644)
	}

	if g.writebackModified && g.savedWriteback != "" {
		wbPath := filepath.Join(g.procRoot, "sys", "vm", "dirty_writeback_centisecs")
		_ = os.WriteFile(wbPath, []byte(g.savedWriteback), 0o644)
	}

	for _, u := range g.savedUSB {
		if u.origVal != "" {
			_ = os.WriteFile(u.path, []byte(u.origVal), 0o644)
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
	g.savedCPUIdle = nil
	g.cstateLocked = false
	g.savedShieldFiles = nil
	g.coreShielded = false
	g.shieldedQueues = 0
}

func extractActiveLEDTrigger(raw string) string {
	open := strings.IndexByte(raw, '[')
	closeIdx := strings.IndexByte(raw, ']')
	if open >= 0 && closeIdx > open+1 {
		return strings.TrimSpace(raw[open+1 : closeIdx])
	}
	return strings.TrimSpace(raw)
}
