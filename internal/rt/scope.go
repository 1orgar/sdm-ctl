package rt

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const latencyWindowSize = 128

// RTStatus describes the active real-time thread & IRQ isolation configuration.
type RTStatus struct {
	Enabled       bool   `json:"enabled"`
	Policy        string `json:"policy"` // "SCHED_FIFO", "NICE", "SCHED_OTHER"
	Priority      int    `json:"priority"`
	AudioCore     int    `json:"audio_core"`
	NumCPUs       int    `json:"num_cpus"`
	AudioTID      int    `json:"audio_tid"`
	PinnedEthIRQs int    `json:"pinned_eth_irqs"`
	PinnedUSBIRQs int    `json:"pinned_usb_irqs"`
	Governor      string `json:"governor"`
	MemLocked     bool   `json:"mem_locked"`
	Note          string `json:"note,omitempty"`
}

// ScopeSnapshot is the real-time determinism & USB/kernel health payload sent via SSE.
type ScopeSnapshot struct {
	RT               RTStatus `json:"rt"`
	Active           bool     `json:"active"`
	Samples          uint64   `json:"samples"`
	LastWriteUs      int64    `json:"last_write_us"`
	LastJitterUs     int64    `json:"last_jitter_us"`
	P50Us            int64    `json:"p50_us"`
	P95Us            int64    `json:"p95_us"`
	P99Us            int64    `json:"p99_us"`
	MaxUs            int64    `json:"max_us"`
	MaxReadWaitUs    int64    `json:"max_read_wait_us"`
	VolCtxSwPerSec   int64    `json:"vol_ctx_per_sec"`
	InvolCtxSwPerSec int64    `json:"invol_ctx_per_sec"`
	MinFltPerSec     int64    `json:"min_flt_per_sec"`
	MajFlt           uint64   `json:"maj_flt"`
	CPUTempC         float64  `json:"cpu_temp_c"`
	CPUFreqMHz         int      `json:"cpu_freq_mhz"`
	NetRxDropped       uint64   `json:"net_rx_dropped"`
	NetRxErrors        uint64   `json:"net_rx_errors"`
	XRUNBlame          string   `json:"xrun_blame"` // "none", "network_stall", "cpu_sched_spike", "usb_alsa_stall"
	LastXRUNBlameAt    string   `json:"last_xrun_blame_at,omitempty"`
	ExpectedPeriodUs   int64    `json:"expected_period_us"`
}

// DeterminismScope instruments the ALSA DMA write loop and collects Linux kernel/CPU/USB health metrics.
type DeterminismScope struct {
	mu sync.Mutex

	rtStatus         RTStatus
	active           bool
	samples          uint64
	ring             [latencyWindowSize]int64
	ringIdx          int
	ringCount        int
	lastWriteUs      int64
	lastJitterUs     int64
	maxJitterUs      int64
	maxReadWaitUs    int64
	expectedPeriodUs int64

	lastSampleTime time.Time
	lastVolCtx     int64
	lastInvolCtx   int64
	volPerSec      int64
	involPerSec    int64
	lastMinFlt     uint64
	minFltPerSec   int64
	lastMajFlt     uint64

	lastNetDrop uint64
	lastNetErr  uint64
	xrunBlame   string
	xrunBlameAt time.Time
}

// NewDeterminismScope constructs a new kernel/USB latency & determinism tracker.
func NewDeterminismScope() *DeterminismScope {
	return &DeterminismScope{
		rtStatus: RTStatus{
			Policy:    "SCHED_OTHER",
			AudioCore: AudioCoreIndex(),
			NumCPUs:   runtime.NumCPU(),
		},
		xrunBlame: "none",
	}
}

// AudioCoreIndex returns the dedicated CPU core chosen for ALSA DMA audio writes.
// On multi-core SBCs (e.g. 4-core NanoPi NEO3), core NumCPU()-1 is isolated for audio.
func AudioCoreIndex() int {
	n := runtime.NumCPU()
	if n <= 1 {
		return 0
	}
	return n - 1
}

// SetSystemIRQStatus updates IRQ affinity isolation metrics recorded at startup.
func (s *DeterminismScope) SetSystemIRQStatus(ethIRQs, usbIRQs int, governor string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rtStatus.PinnedEthIRQs = ethIRQs
	s.rtStatus.PinnedUSBIRQs = usbIRQs
	if governor != "" {
		s.rtStatus.Governor = governor
	}
}

// SetMemLocked records whether mlockall(MCL_CURRENT|MCL_FUTURE) succeeded at startup (H9).
func (s *DeterminismScope) SetMemLocked(locked bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rtStatus.MemLocked = locked
}

// SetThreadRTStatus records the active ALSA audio thread's RT scheduling parameters.
func (s *DeterminismScope) SetThreadRTStatus(st RTStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.PinnedEthIRQs = s.rtStatus.PinnedEthIRQs
	st.PinnedUSBIRQs = s.rtStatus.PinnedUSBIRQs
	st.MemLocked = s.rtStatus.MemLocked
	if st.Governor == "" {
		st.Governor = s.rtStatus.Governor
	}
	s.rtStatus = st
	s.active = true
}

// MarkIdle clears active streaming flag while preserving RT/IRQ summary and historical peak.
func (s *DeterminismScope) MarkIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = false
	s.rtStatus.AudioTID = 0
}

// ResetStats clears latency maxima, histogram ring, and XRUN blame state.
func (s *DeterminismScope) ResetStats() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samples = 0
	s.ringIdx = 0
	s.ringCount = 0
	s.lastWriteUs = 0
	s.lastJitterUs = 0
	s.maxJitterUs = 0
	s.maxReadWaitUs = 0
	s.xrunBlame = "none"
	s.xrunBlameAt = time.Time{}
}

// RecordPeriod records timing for a single ALSA audio period cycle.
//   - readWait: time spent waiting for decoder / HTTP / network source
//   - writeDur: time spent inside ALSA WriteFrames (ioctl/ppoll)
//   - expectedPeriod: nominal duration of one audio period (periodFrames / sampleRate)
func (s *DeterminismScope) RecordPeriod(readWait, writeDur, expectedPeriod time.Duration) {
	writeUs := writeDur.Microseconds()
	readUs := readWait.Microseconds()
	expUs := expectedPeriod.Microseconds()

	// Wakeup/write jitter relative to expected period timing (absolute deviation when write blocks,
	// or raw write duration when buffer is filling).
	jitterUs := writeUs
	if expUs > 0 && writeUs > expUs/2 {
		diff := writeUs - expUs
		if diff < 0 {
			diff = -diff
		}
		jitterUs = diff
	}

	s.mu.Lock()
	s.active = true
	s.samples++
	s.lastWriteUs = writeUs
	s.lastJitterUs = jitterUs
	s.expectedPeriodUs = expUs
	if jitterUs > s.maxJitterUs {
		s.maxJitterUs = jitterUs
	}
	if readUs > s.maxReadWaitUs {
		s.maxReadWaitUs = readUs
	}
	s.ring[s.ringIdx] = jitterUs
	s.ringIdx = (s.ringIdx + 1) % latencyWindowSize
	if s.ringCount < latencyWindowSize {
		s.ringCount++
	}
	s.mu.Unlock()
}

// AttributeXRUN determines the most likely root cause when an ALSA XRUN occurs.
func (s *DeterminismScope) AttributeXRUN() string {
	return s.AttributeXRUNWithUSB(USBHealthSnapshot{})
}

// AttributeXRUNWithUSB determines the most likely root cause of an ALSA XRUN,
// correlating physical USB URB / kmsg anomalies (H8) alongside network and CPU scheduling metrics.
func (s *DeterminismScope) AttributeXRUNWithUSB(usb USBHealthSnapshot) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	expUs := s.expectedPeriodUs
	if expUs <= 0 {
		expUs = 20000 // 20 ms default
	}

	switch {
	case usb.PowerDrops > 0:
		s.xrunBlame = "usb_power_droop"
	case usb.CableErrors > 0:
		s.xrunBlame = "usb_cable_emi"
	case usb.IsoDrops > 0:
		s.xrunBlame = "xhci_iso_drop"
	case s.maxReadWaitUs > expUs*2:
		s.xrunBlame = "network_stall"
	case s.involPerSec > 5 || s.lastJitterUs > expUs:
		s.xrunBlame = "cpu_sched_spike"
	default:
		s.xrunBlame = "usb_alsa_stall"
	}
	s.xrunBlameAt = time.Now()
	return s.xrunBlame
}

// Snapshot computes current percentiles and refreshes lightweight Linux sysfs/procfs telemetry.
func (s *DeterminismScope) Snapshot() ScopeSnapshot {
	var scratch [latencyWindowSize]int64

	s.mu.Lock()
	tid := s.rtStatus.AudioTID
	core := s.rtStatus.AudioCore
	count := s.ringCount
	copy(scratch[:count], s.ring[:count])
	vals := scratch[:count]

	snap := ScopeSnapshot{
		RT:               s.rtStatus,
		Active:           s.active,
		Samples:          s.samples,
		LastWriteUs:      s.lastWriteUs,
		LastJitterUs:     s.lastJitterUs,
		MaxUs:            s.maxJitterUs,
		MaxReadWaitUs:    s.maxReadWaitUs,
		ExpectedPeriodUs: s.expectedPeriodUs,
		XRUNBlame:        s.xrunBlame,
	}
	if !s.xrunBlameAt.IsZero() {
		snap.LastXRUNBlameAt = s.xrunBlameAt.Format("15:04:05")
	}
	prevTime := s.lastSampleTime
	prevVol := s.lastVolCtx
	prevInvol := s.lastInvolCtx
	prevMinFlt := s.lastMinFlt
	s.mu.Unlock()

	if count > 0 {
		sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
		snap.P50Us = percentile(vals, 0.50)
		snap.P95Us = percentile(vals, 0.95)
		snap.P99Us = percentile(vals, 0.99)
	}

	// Lightweight Linux procfs/sysfs reads (return 0 gracefully on macOS/non-Linux).
	snap.CPUTempC = readCPUTempC()
	snap.CPUFreqMHz = readCPUFreqMHz(core)
	snap.NetRxDropped, snap.NetRxErrors = readNetRxErrors()

	minFlt, majFlt, fltOK := readThreadPageFaults(tid)
	vol, invol, ok := readThreadCtxSwitches(tid)
	now := time.Now()
	if ok {
		s.mu.Lock()
		if !prevTime.IsZero() && vol >= prevVol && invol >= prevInvol {
			dt := now.Sub(prevTime).Seconds()
			if dt >= 0.1 {
				s.volPerSec = int64(float64(vol-prevVol) / dt)
				s.involPerSec = int64(float64(invol-prevInvol) / dt)
				if fltOK && minFlt >= prevMinFlt {
					s.minFltPerSec = int64(float64(minFlt-prevMinFlt) / dt)
				}
			}
		}
		s.lastSampleTime = now
		s.lastVolCtx = vol
		s.lastInvolCtx = invol
		if fltOK {
			s.lastMinFlt = minFlt
			s.lastMajFlt = majFlt
		}
		snap.VolCtxSwPerSec = s.volPerSec
		snap.InvolCtxSwPerSec = s.involPerSec
		snap.MinFltPerSec = s.minFltPerSec
		snap.MajFlt = s.lastMajFlt
		s.mu.Unlock()
	} else {
		s.mu.Lock()
		snap.VolCtxSwPerSec = s.volPerSec
		snap.InvolCtxSwPerSec = s.involPerSec
		snap.MinFltPerSec = s.minFltPerSec
		snap.MajFlt = s.lastMajFlt
		s.mu.Unlock()
	}

	return snap
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func readCPUTempC() float64 {
	paths := []string{
		"/sys/class/thermal/thermal_zone0/temp",
		"/sys/class/thermal/thermal_zone1/temp",
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		if err == nil && v > 0 {
			if v > 1000 {
				return v / 1000.0
			}
			return v
		}
	}
	return 0
}

func readCPUFreqMHz(core int) int {
	p := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/scaling_cur_freq", core)
	raw, err := os.ReadFile(p)
	if err != nil {
		raw, err = os.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq")
		if err != nil {
			return 0
		}
	}
	khz, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || khz <= 0 {
		return 0
	}
	return khz / 1000
}

func readThreadCtxSwitches(tid int) (vol, invol int64, ok bool) {
	path := "/proc/self/status"
	if tid > 0 {
		path = fmt.Sprintf("/proc/self/task/%d/status", tid)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	var found bool
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "voluntary_ctxt_switches:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				vol, _ = strconv.ParseInt(f[1], 10, 64)
				found = true
			}
		} else if strings.HasPrefix(line, "nonvoluntary_ctxt_switches:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				invol, _ = strconv.ParseInt(f[1], 10, 64)
				found = true
			}
		}
	}
	return vol, invol, found
}

func readThreadPageFaults(tid int) (minFlt, majFlt uint64, ok bool) {
	path := "/proc/self/stat"
	if tid > 0 {
		path = fmt.Sprintf("/proc/self/task/%d/stat", tid)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	// /proc/[pid]/stat field 2 is (comm) which may contain spaces; anchor right after final ')'.
	s := string(raw)
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 || rparen+2 >= len(s) {
		return 0, 0, false
	}
	// Fields after ") ": [0]=state(3), [1]=ppid(4), ..., [7]=minflt(10), [8]=cminflt(11), [9]=majflt(12)
	fields := strings.Fields(s[rparen+2:])
	if len(fields) < 10 {
		return 0, 0, false
	}
	minFlt, err1 := strconv.ParseUint(fields[7], 10, 64)
	majFlt, err2 := strconv.ParseUint(fields[9], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return minFlt, majFlt, true
}

func readNetRxErrors() (dropped, errs uint64) {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		name := e.Name()
		if name == "lo" {
			continue
		}
		if b, err := os.ReadFile(filepath.Join("/sys/class/net", name, "statistics/rx_dropped")); err == nil {
			v, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
			dropped += v
		}
		if b, err := os.ReadFile(filepath.Join("/sys/class/net", name, "statistics/rx_errors")); err == nil {
			v, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
			errs += v
		}
	}
	return dropped, errs
}
