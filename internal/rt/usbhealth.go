package rt

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// USBHealthSnapshot reports hardware USB Audio Class 2 URB throughput, link speed,
// async feedback mode, DAC crystal clock drift in ppm (H13), and physical cable/EMI/power anomalies (H8).
type USBHealthSnapshot struct {
	Attached       bool    `json:"attached"`
	USBPath        string  `json:"usb_path,omitempty"`        // e.g. "2-1"
	VIDPID         string  `json:"vid_pid,omitempty"`         // e.g. "152a:85dd"
	SpeedMbps      int     `json:"speed_mbps,omitempty"`      // e.g. 480, 12, 5000
	SpeedLabel     string  `json:"speed_label,omitempty"`     // "480M HIGH-SPEED", "12M FULL-SPEED"
	PacketInterval string  `json:"packet_interval,omitempty"` // e.g. "125 us"
	SyncMode       string  `json:"sync_mode,omitempty"`       // e.g. "ASYNC (0x81)"
	DevicePower    string  `json:"device_power,omitempty"`    // "on" / "auto"
	HubPower       string  `json:"hub_power,omitempty"`       // "on" / "auto"
	URBTotal       uint64  `json:"urb_total"`
	URBsPerSec     int64   `json:"urbs_per_sec"`
	FeedbackHz     float64 `json:"feedback_hz,omitempty"`
	ClockDriftPPM  float64 `json:"clock_drift_ppm"`
	ClockStable    bool    `json:"clock_stable"`
	ClockSource    string  `json:"clock_source,omitempty"` // "UAC2-0x81" or "DMA-PLL"
	CableErrors    uint64  `json:"cable_errors"`
	IsoDrops       uint64  `json:"iso_drops"`
	PowerDrops     uint64  `json:"power_drops"`
	LastError      string  `json:"last_error,omitempty"`
	LastErrorAt    string  `json:"last_error_at,omitempty"`
	Status         string  `json:"status"` // "healthy", "warn_fullspeed", "err_cable_emi", "err_xhci_iso", "err_power_vbus", "no_dac"
}

// USBHealthMonitor watches USB sysfs URB counters, UAC2 Q16.16 async clock feedback, and Linux /dev/kmsg events.
type USBHealthMonitor struct {
	sysRoot    string
	procAsound string
	kmsgReader kmsgDrainer

	mu             sync.Mutex
	lastCardIdx    int
	lastURB        uint64
	lastSampleAt   time.Time
	wasALSARunning bool
	urbsPerSec     int64
	hasClockEMA    bool
	lastNominalHz  int
	clockEMAPPM    float64
	clockStable    bool
	cableErrors    uint64
	isoDrops       uint64
	powerDrops     uint64
	lastError      string
	lastErrorAt    time.Time
}

type kmsgDrainer interface {
	Drain(fn func(msg string))
	Close()
}

// NewUSBHealthMonitor constructs a hardware USB URB & kernel kmsg watchdog.
func NewUSBHealthMonitor(procAsoundPath string, dryRun bool) *USBHealthMonitor {
	if procAsoundPath == "" {
		procAsoundPath = "/proc/asound"
	}
	var kr kmsgDrainer
	if !dryRun {
		kr = openKernelLogDrainer()
	}
	return &USBHealthMonitor{
		sysRoot:     "/sys",
		procAsound:  procAsoundPath,
		kmsgReader:  kr,
		lastCardIdx: -1,
	}
}

func newUSBHealthMonitorWithRoots(sysRoot, procAsound string) *USBHealthMonitor {
	return &USBHealthMonitor{
		sysRoot:     sysRoot,
		procAsound:  procAsound,
		lastCardIdx: -1,
	}
}

// Close releases any open /dev/kmsg file descriptor.
func (m *USBHealthMonitor) Close() {
	if m.kmsgReader != nil {
		m.kmsgReader.Close()
	}
}

// Reset clears accumulated cable/EMI, xHCI iso, and VBUS error counters.
func (m *USBHealthMonitor) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cableErrors = 0
	m.isoDrops = 0
	m.powerDrops = 0
	m.lastError = ""
	m.lastErrorAt = time.Time{}
}

// IngestKernelLine classifies a kernel log message and updates error counters if it indicates a USB/xHCI fault.
func (m *USBHealthMonitor) IngestKernelLine(line string, alsaRunning bool) {
	kind, summary := ClassifyKernelUSBLine(line, alsaRunning)
	if kind == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch kind {
	case "cable":
		m.cableErrors++
	case "iso":
		m.isoDrops++
	case "power":
		m.powerDrops++
	}
	m.lastError = summary
	m.lastErrorAt = time.Now()
}

// Sample refreshes sysfs URB throughput, link speed, UAC2 stream0 sync metadata, and drains /dev/kmsg.
func (m *USBHealthMonitor) Sample(cardIndex int, alsaRunning bool) USBHealthSnapshot {
	return m.SampleWithClock(cardIndex, alsaRunning, 0, 0)
}

// SampleWithClock refreshes USB health and computes live DAC crystal oscillator drift in ppm (H13)
// from UAC2 0x81 Q16.16 Momentary freq feedback (or monotonic DMA throughput fallback).
func (m *USBHealthMonitor) SampleWithClock(cardIndex int, alsaRunning bool, nominalRate int, dmaMeasuredHz float64) USBHealthSnapshot {
	if m.kmsgReader != nil {
		m.kmsgReader.Drain(func(msg string) {
			m.IngestKernelLine(msg, alsaRunning)
		})
	}

	if cardIndex < 0 {
		m.mu.Lock()
		m.urbsPerSec = 0
		m.wasALSARunning = false
		m.hasClockEMA = false
		snap := m.baseSnapshotLocked(false, 0)
		snap.Status = "no_dac"
		m.mu.Unlock()
		return snap
	}

	usbDir := m.resolveUSBDeviceDir(cardIndex)
	if usbDir == "" {
		m.mu.Lock()
		snap := m.baseSnapshotLocked(false, 0)
		snap.Status = "no_dac"
		m.mu.Unlock()
		return snap
	}

	urbNum := readUintFile(filepath.Join(usbDir, "urbnum"))
	speed := int(readUintFile(filepath.Join(usbDir, "speed")))
	vid := readTrimFile(filepath.Join(usbDir, "idVendor"))
	pid := readTrimFile(filepath.Join(usbDir, "idProduct"))
	devPower := readTrimFile(filepath.Join(usbDir, "power", "control"))
	hubPower := readTrimFile(filepath.Join(filepath.Dir(usbDir), "power", "control"))
	stream0Path := filepath.Join(m.procAsound, fmt.Sprintf("card%d", cardIndex), "stream0")
	pktInterval, syncMode, uacFeedbackHz := parseStream0USBInfo(stream0Path, nominalRate)

	if vid == "" || pid == "" {
		if usbid := readTrimFile(filepath.Join(m.procAsound, fmt.Sprintf("card%d", cardIndex), "usbid")); strings.Contains(usbid, ":") {
			parts := strings.SplitN(usbid, ":", 2)
			vid, pid = parts[0], parts[1]
		}
	}

	now := time.Now()
	m.mu.Lock()
	if cardIndex != m.lastCardIdx {
		m.lastCardIdx = cardIndex
		m.lastURB = urbNum
		m.lastSampleAt = now
		m.urbsPerSec = 0
		m.wasALSARunning = alsaRunning
	} else if !m.lastSampleAt.IsZero() {
		dt := now.Sub(m.lastSampleAt).Seconds()
		if dt >= 0.2 {
			if urbNum >= m.lastURB {
				delta := urbNum - m.lastURB
				m.urbsPerSec = int64(float64(delta) / dt)
				// Detect frozen xHCI URB ring while ALSA claims RUNNING across >= 0.75s window.
				if alsaRunning && m.wasALSARunning && dt >= 0.75 && urbNum > 0 && delta == 0 {
					m.isoDrops++
					m.lastError = "USB URB counter stalled while ALSA RUNNING"
					m.lastErrorAt = now
				}
			}
			m.lastURB = urbNum
			m.lastSampleAt = now
			m.wasALSARunning = alsaRunning
		}
	} else {
		m.lastURB = urbNum
		m.lastSampleAt = now
		m.wasALSARunning = alsaRunning
	}

	if !alsaRunning {
		m.urbsPerSec = 0
		m.hasClockEMA = false
		m.clockStable = false
	}

	var (
		fbHz        float64
		driftPPM    float64
		clockSource string
		clockStable bool
	)
	if alsaRunning && nominalRate > 0 {
		if uacFeedbackHz > 0 {
			fbHz = uacFeedbackHz
			clockSource = "UAC2-0x81"
		} else if dmaMeasuredHz > 0 {
			fbHz = dmaMeasuredHz
			clockSource = "DMA-PLL"
		}
		if fbHz > 0 {
			rawPPM := ((fbHz - float64(nominalRate)) / float64(nominalRate)) * 1e6
			if math.Abs(rawPPM) < 25000 {
				if !m.hasClockEMA || m.lastNominalHz != nominalRate {
					m.clockEMAPPM = rawPPM
					m.lastNominalHz = nominalRate
					m.hasClockEMA = true
					m.clockStable = true
				} else {
					m.clockStable = math.Abs(rawPPM-m.clockEMAPPM) < 8.0
					m.clockEMAPPM = 0.35*rawPPM + 0.65*m.clockEMAPPM
				}
				driftPPM = math.Round(m.clockEMAPPM*10) / 10
				clockStable = m.clockStable
			}
		}
	}

	snap := m.baseSnapshotLocked(true, speed)
	snap.USBPath = filepath.Base(usbDir)
	if vid != "" && pid != "" {
		snap.VIDPID = vid + ":" + pid
	}
	snap.SpeedMbps = speed
	snap.SpeedLabel = formatUSBSpeed(speed)
	snap.PacketInterval = pktInterval
	snap.SyncMode = syncMode
	snap.DevicePower = devPower
	snap.HubPower = hubPower
	snap.URBTotal = urbNum
	snap.URBsPerSec = m.urbsPerSec
	snap.FeedbackHz = math.Round(fbHz*100) / 100
	snap.ClockDriftPPM = driftPPM
	snap.ClockStable = clockStable
	snap.ClockSource = clockSource
	m.mu.Unlock()

	return snap
}

func (m *USBHealthMonitor) baseSnapshotLocked(attached bool, speedMbps int) USBHealthSnapshot {
	status := "healthy"
	switch {
	case !attached:
		status = "no_dac"
	case m.powerDrops > 0:
		status = "err_power_vbus"
	case m.cableErrors > 0:
		status = "err_cable_emi"
	case m.isoDrops > 0:
		status = "err_xhci_iso"
	case speedMbps > 0 && speedMbps <= 12:
		status = "warn_fullspeed"
	}

	snap := USBHealthSnapshot{
		Attached:    attached,
		CableErrors: m.cableErrors,
		IsoDrops:    m.isoDrops,
		PowerDrops:  m.powerDrops,
		LastError:   m.lastError,
		Status:      status,
	}
	if !m.lastErrorAt.IsZero() {
		snap.LastErrorAt = m.lastErrorAt.Format("15:04:05")
	}
	return snap
}

func (m *USBHealthMonitor) resolveUSBDeviceDir(cardIndex int) string {
	link := filepath.Join(m.sysRoot, "class", "sound", fmt.Sprintf("card%d", cardIndex), "device")
	resolved, err := filepath.EvalSymlinks(link)
	if err != nil {
		resolved = link
	}
	cur := resolved
	for depth := 0; depth < 4 && cur != "" && cur != "/" && cur != "."; depth++ {
		if _, err := os.Stat(filepath.Join(cur, "urbnum")); err == nil {
			return cur
		}
		cur = filepath.Dir(cur)
	}
	return ""
}

// ClassifyKernelUSBLine inspects a single Linux dmesg / /dev/kmsg message for physical USB cable/EMI,
// xHCI isochronous scheduling, or 5V VBUS power faults.
func ClassifyKernelUSBLine(line string, alsaRunning bool) (kind, summary string) {
	msg := strings.TrimSpace(line)
	if semi := strings.IndexByte(msg, ';'); semi >= 0 && semi+1 < len(msg) {
		msg = strings.TrimSpace(msg[semi+1:])
	}
	lower := strings.ToLower(msg)
	if !strings.Contains(lower, "usb") &&
		!strings.Contains(lower, "xhci") &&
		!strings.Contains(lower, "ehci") &&
		!strings.Contains(lower, "dwc") &&
		!strings.Contains(lower, "urb") {
		return "", ""
	}

	// 1. 5V VBUS / Over-current / Under-voltage / Mid-stream disconnect
	switch {
	case strings.Contains(lower, "over-current") || strings.Contains(lower, "overcurrent"):
		return "power", truncateLog(msg, 88)
	case strings.Contains(lower, "under-voltage") || strings.Contains(lower, "undervoltage"):
		return "power", truncateLog(msg, 88)
	case alsaRunning && strings.Contains(lower, "usb disconnect"):
		return "power", truncateLog(msg, 88)
	}

	// 2. Physical USB cable / EMI / CRC / Bitstuff / -EPROTO (-71) / -EILSEQ (-84) / Bus Reset
	cableMarkers := []string{
		"protocol error", "transaction error", "babble", "bitstuff",
		"error -71", "errno -71", "status -71", "err -71",
		"error -84", "errno -84", "status -84", "err -84",
		"cannot submit urb", "maybe the usb cable is bad",
		"reset high-speed usb device", "reset super-speed usb device", "reset full-speed usb device",
		"device not accepting address", "device descriptor read",
	}
	for _, mk := range cableMarkers {
		if strings.Contains(lower, mk) {
			return "cable", truncateLog(msg, 88)
		}
	}

	// 3. xHCI Isochronous ring underrun / missed service interval / -EXDEV (-18)
	isoMarkers := []string{
		"missed service interval", "underrun", "event ring full",
		"iso frame", "error -18", "status -18", "retire_playback_urb",
	}
	for _, mk := range isoMarkers {
		if strings.Contains(lower, mk) {
			return "iso", truncateLog(msg, 88)
		}
	}

	return "", ""
}

func parseStream0USBInfo(stream0Path string, nominalRate int) (pktInterval, syncMode string, momentaryHz float64) {
	raw, err := os.ReadFile(stream0Path)
	if err != nil {
		return "", "", 0
	}
	var syncEP string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if pktInterval == "" && strings.HasPrefix(trimmed, "Data packet interval:") {
			pktInterval = strings.TrimSpace(strings.TrimPrefix(trimmed, "Data packet interval:"))
		}
		if syncMode == "" && strings.HasPrefix(trimmed, "Endpoint:") {
			switch {
			case strings.Contains(trimmed, "(ASYNC)"):
				syncMode = "ASYNC"
			case strings.Contains(trimmed, "(ADAPTIVE)"):
				syncMode = "ADAPTIVE"
			case strings.Contains(trimmed, "(SYNC)"):
				syncMode = "SYNC"
			}
		}
		if syncEP == "" && strings.HasPrefix(trimmed, "Sync Endpoint:") {
			fields := strings.Fields(strings.TrimPrefix(trimmed, "Sync Endpoint:"))
			if len(fields) > 0 && fields[0] != "None" {
				syncEP = fields[0]
			}
		}
		if momentaryHz == 0 && strings.HasPrefix(trimmed, "Momentary freq =") {
			momentaryHz = parseMomentaryFreqLine(trimmed, nominalRate)
		}
	}
	if syncMode == "ASYNC" && syncEP != "" {
		syncMode = fmt.Sprintf("ASYNC (%s)", syncEP)
	}
	return pktInterval, syncMode, momentaryHz
}

// parseMomentaryFreqLine extracts sub-Hz crystal frequency from snd-usb-audio's Q16.16 feedback line:
// e.g. "Momentary freq = 48000 Hz (0x6.0002)" or "Momentary freq = 44100 Hz (0x2c.199a)".
func parseMomentaryFreqLine(trimmed string, nominalRate int) float64 {
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "Momentary freq ="))
	fields := strings.Fields(rest)
	var intHz int
	if len(fields) > 0 {
		intHz, _ = strconv.Atoi(fields[0])
	}
	ref := float64(nominalRate)
	if ref <= 0 {
		ref = float64(intHz)
	}

	lp := strings.Index(rest, "(0x")
	rp := strings.IndexByte(rest, ')')
	if lp >= 0 && rp > lp+3 {
		hexPart := rest[lp+3 : rp]
		if dot := strings.IndexByte(hexPart, '.'); dot > 0 {
			hi, err1 := strconv.ParseUint(hexPart[:dot], 16, 32)
			lo, err2 := strconv.ParseUint(hexPart[dot+1:], 16, 32)
			if err1 == nil && err2 == nil {
				q16 := float64(hi) + float64(lo)/65536.0
				// USB 2.0 High-Speed (8000 microframes/sec, 125 us interval)
				if hs := q16 * 8000.0; ref > 0 && math.Abs(hs-ref)/ref < 0.05 {
					return hs
				}
				// USB Full-Speed or 1 ms normalized Q16.16 (1000 frames/sec)
				if fs := q16 * 1000.0; ref > 0 && math.Abs(fs-ref)/ref < 0.05 {
					return fs
				}
			}
		}
	}
	return float64(intHz)
}

func formatUSBSpeed(mbps int) string {
	switch {
	case mbps >= 5000:
		return fmt.Sprintf("%dM SUPERSPEED", mbps)
	case mbps == 480:
		return "480M HIGH-SPEED"
	case mbps == 12:
		return "12M FULL-SPEED (WARN)"
	case mbps > 0:
		return fmt.Sprintf("%d Mbps", mbps)
	default:
		return "—"
	}
}

func readTrimFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readUintFile(path string) uint64 {
	s := readTrimFile(path)
	if s == "" {
		return 0
	}
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}

func truncateLog(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "…"
}
