package alsa

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Telemetry represents a point-in-time snapshot of ALSA playback state from /proc/asound.
type Telemetry struct {
	State         string  `json:"state"`
	Format        string  `json:"format"`
	Rate          int     `json:"rate"`
	EffectiveRate string  `json:"effective_rate"`
	Channels      int     `json:"channels"`
	PeriodSize    int     `json:"period_size"`
	BufferSize    int     `json:"buffer_size"`
	Avail         int     `json:"avail"`
	Delay         int     `json:"delay"`
	BufferFillPct float64 `json:"buffer_fill_pct"`
	XRunCount     uint64  `json:"xrun_count"`
}

// TelemetryReader reads /proc/asound/card<N>/pcm0p/sub0/{hw_params,status}
// and tracks cumulative XRUN counts across playback sessions.
type TelemetryReader struct {
	procAsoundPath string

	mu        sync.Mutex
	lastState string
	xrunCount uint64
}

// NewTelemetryReader creates a TelemetryReader rooted at procAsoundPath.
func NewTelemetryReader(procAsoundPath string) *TelemetryReader {
	return &TelemetryReader{
		procAsoundPath: procAsoundPath,
	}
}

// ResetXRun resets the cumulative XRUN counter to zero.
func (r *TelemetryReader) ResetXRun() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.xrunCount = 0
}

// Read returns current ALSA telemetry for cardIndex.
// When the PCM substream is closed or unreadable, it returns State="CLOSED".
func (r *TelemetryReader) Read(cardIndex int) Telemetry {
	base := filepath.Join(r.procAsoundPath, fmt.Sprintf("card%d", cardIndex), "pcm0p", "sub0")
	hwRaw, hwErr := os.ReadFile(filepath.Join(base, "hw_params"))
	stRaw, stErr := os.ReadFile(filepath.Join(base, "status"))

	t := Telemetry{
		State: "CLOSED",
	}

	if hwErr == nil {
		parseHWParams(string(hwRaw), &t)
	}
	if stErr == nil {
		parseStatus(string(stRaw), &t)
	}

	r.mu.Lock()
	// Reset XRUN counter automatically when a new stream transitions from CLOSED to an active state.
	if r.lastState == "CLOSED" && t.State != "CLOSED" && t.State != "" {
		r.xrunCount = 0
	}
	if t.State == "XRUN" && r.lastState != "XRUN" {
		r.xrunCount++
	}
	r.lastState = t.State
	t.XRunCount = r.xrunCount
	r.mu.Unlock()

	if t.BufferSize > 0 && t.Delay >= 0 {
		pct := (float64(t.Delay) / float64(t.BufferSize)) * 100.0
		if pct > 100 {
			pct = 100
		}
		if pct < 0 {
			pct = 0
		}
		t.BufferFillPct = pct
	}

	t.EffectiveRate = formatEffectiveRate(t.Format, t.Rate)
	return t
}

func parseHWParams(raw string, t *Telemetry) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "closed") {
		return
	}

	for _, line := range strings.Split(trimmed, "\n") {
		k, v, ok := splitKV(line)
		if !ok {
			continue
		}
		switch k {
		case "format":
			t.Format = v
		case "channels":
			t.Channels = parseFirstInt(v)
		case "rate":
			t.Rate = parseFirstInt(v)
		case "period_size":
			t.PeriodSize = parseFirstInt(v)
		case "buffer_size":
			t.BufferSize = parseFirstInt(v)
		}
	}
}

func parseStatus(raw string, t *Telemetry) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "closed") {
		t.State = "CLOSED"
		return
	}

	for _, line := range strings.Split(trimmed, "\n") {
		k, v, ok := splitKV(line)
		if !ok {
			continue
		}
		switch k {
		case "state":
			t.State = strings.ToUpper(strings.TrimSpace(v))
		case "avail":
			t.Avail = parseFirstInt(v)
		case "delay":
			t.Delay = parseFirstInt(v)
		}
	}
}

func splitKV(line string) (string, string, bool) {
	idx := strings.IndexByte(line, ':')
	if idx < 0 {
		return "", "", false
	}
	k := strings.TrimSpace(strings.ToLower(line[:idx]))
	v := strings.TrimSpace(line[idx+1:])
	return k, v, true
}

func parseFirstInt(v string) int {
	fields := strings.Fields(v)
	if len(fields) == 0 {
		return 0
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0
	}
	return n
}

// formatEffectiveRate translates raw ALSA format+rate into a human-friendly label
// (e.g., DSD_U32_BE @ 705600 -> "22.5792 MHz (DSD512)").
func formatEffectiveRate(format string, rate int) string {
	if rate <= 0 {
		return "—"
	}

	if strings.HasPrefix(format, "DSD_U32") {
		bitRate := float64(rate) * 32.0
		mhz := bitRate / 1_000_000.0
		label := dsdRateLabel(bitRate)
		if label != "" {
			return fmt.Sprintf("%.4f MHz (%s)", mhz, label)
		}
		return fmt.Sprintf("%.4f MHz (DSD)", mhz)
	}
	if strings.HasPrefix(format, "DSD_U16") {
		bitRate := float64(rate) * 16.0
		mhz := bitRate / 1_000_000.0
		label := dsdRateLabel(bitRate)
		if label != "" {
			return fmt.Sprintf("%.4f MHz (%s)", mhz, label)
		}
		return fmt.Sprintf("%.4f MHz (DSD)", mhz)
	}
	if strings.HasPrefix(format, "DSD_U8") {
		bitRate := float64(rate) * 8.0
		mhz := bitRate / 1_000_000.0
		label := dsdRateLabel(bitRate)
		if label != "" {
			return fmt.Sprintf("%.4f MHz (%s)", mhz, label)
		}
		return fmt.Sprintf("%.4f MHz (DSD)", mhz)
	}

	khz := float64(rate) / 1000.0
	if rate%1000 == 0 {
		return fmt.Sprintf("%.0f kHz (PCM)", khz)
	}
	return fmt.Sprintf("%.1f kHz (PCM)", khz)
}

func dsdRateLabel(bitRate float64) string {
	switch {
	case approx(bitRate, 2822400) || approx(bitRate, 3072000):
		return "DSD64"
	case approx(bitRate, 5644800) || approx(bitRate, 6144000):
		return "DSD128"
	case approx(bitRate, 11289600) || approx(bitRate, 12288000):
		return "DSD256"
	case approx(bitRate, 22579200) || approx(bitRate, 24576000):
		return "DSD512"
	case approx(bitRate, 45158400) || approx(bitRate, 49152000):
		return "DSD1024"
	default:
		return ""
	}
}

func approx(val, target float64) bool {
	diff := val - target
	if diff < 0 {
		diff = -diff
	}
	return diff < 1000
}
