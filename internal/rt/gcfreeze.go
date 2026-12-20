package rt

import (
	"log/slog"
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
)

const gcFreezeSafetyLimitBytes int64 = 96 << 20 // 96 MiB soft ceiling while GC is frozen

// GCFreezeStatus reports Go runtime GC Freeze & zero-STW heap metrics (H6).
type GCFreezeStatus struct {
	Enabled        bool    `json:"enabled"`
	Frozen         bool    `json:"frozen"`
	Streaming      bool    `json:"streaming"`
	UISubscribers  int     `json:"ui_subscribers"`
	StreamGCCycles uint64  `json:"stream_gc_cycles"`
	TotalGCCycles  uint64  `json:"total_gc_cycles"`
	HeapObjectsMB  float64 `json:"heap_objects_mb"`
	SafetyLimitMB  int     `json:"safety_limit_mb"`
}

// GCFreezeController suspends periodic Go garbage collection during headless audio playback
// (when ALSA is active and 0 Web UI SSE clients are connected) using SetGCPercent(-1) + SetMemoryLimit(64 MiB),
// reading GC & heap counters lock-free via runtime/metrics (zero Stop-The-World overhead).
type GCFreezeController struct {
	logger        *slog.Logger
	origGCPercent int
	origMemLimit  int64

	mu                 sync.Mutex
	enabled            bool
	frozen             bool
	streaming          bool
	uiSubscribers      int
	streamStartGC      uint64
	lastStreamGCCycles uint64
}

// NewGCFreezeController constructs a GC Freeze manager.
func NewGCFreezeController(enabled bool, logger *slog.Logger) *GCFreezeController {
	origGC := debug.SetGCPercent(100)
	debug.SetGCPercent(origGC)
	if origGC <= 0 {
		origGC = 100
	}
	origLimit := debug.SetMemoryLimit(-1)
	if origLimit <= 0 {
		origLimit = math.MaxInt64
	}

	return &GCFreezeController{
		logger:        logger,
		origGCPercent: origGC,
		origMemLimit:  origLimit,
		enabled:       enabled,
	}
}

// SetEnabled toggles GC Freeze policy live.
func (c *GCFreezeController) SetEnabled(enabled bool) {
	c.mu.Lock()
	c.enabled = enabled
	c.reconcileLocked()
	c.mu.Unlock()
}

// Update reconciles active ALSA streaming state and connected Web UI SSE subscriber count.
func (c *GCFreezeController) Update(streaming bool, uiSubscribers int) {
	var runIdleGC bool

	c.mu.Lock()
	curTotalGC, _ := readLockFreeGCMetrics()
	if streaming && !c.streaming {
		c.streamStartGC = curTotalGC
		c.lastStreamGCCycles = 0
	} else if streaming {
		if curTotalGC >= c.streamStartGC {
			c.lastStreamGCCycles = curTotalGC - c.streamStartGC
		}
	} else if !streaming && c.streaming {
		if curTotalGC >= c.streamStartGC {
			c.lastStreamGCCycles = curTotalGC - c.streamStartGC
		}
		runIdleGC = true
	}

	c.streaming = streaming
	c.uiSubscribers = uiSubscribers
	c.reconcileLocked()
	c.mu.Unlock()

	if runIdleGC {
		go runtime.GC()
	}
}

// Shutdown restores default Go GC parameters cleanly.
func (c *GCFreezeController) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streaming = false
	c.reconcileLocked()
}

// Status returns a zero-STW snapshot of GC Freeze state and live heap occupancy.
func (c *GCFreezeController) Status() GCFreezeStatus {
	totalGC, heapBytes := readLockFreeGCMetrics()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.streaming && totalGC >= c.streamStartGC {
		c.lastStreamGCCycles = totalGC - c.streamStartGC
	}
	heapMB := math.Round((float64(heapBytes)/(1024.0*1024.0))*100) / 100
	return GCFreezeStatus{
		Enabled:        c.enabled,
		Frozen:         c.frozen,
		Streaming:      c.streaming,
		UISubscribers:  c.uiSubscribers,
		StreamGCCycles: c.lastStreamGCCycles,
		TotalGCCycles:  totalGC,
		HeapObjectsMB:  heapMB,
		SafetyLimitMB:  int(gcFreezeSafetyLimitBytes >> 20),
	}
}

func (c *GCFreezeController) reconcileLocked() {
	// Engage GC Freeze whenever ALSA is actively streaming (even with Web UI SSE open;
	// the 96 MiB soft memory ceiling protects RAM while preventing mid-track % heap GC pauses!).
	wantFreeze := c.enabled && c.streaming
	if wantFreeze && !c.frozen {
		debug.SetMemoryLimit(gcFreezeSafetyLimitBytes)
		debug.SetGCPercent(-1)
		c.frozen = true
		if c.logger != nil {
			c.logger.Info("GC Freeze engaged for active audio stream", "safety_limit_mb", gcFreezeSafetyLimitBytes>>20, "ui_subscribers", c.uiSubscribers)
		}
	} else if !wantFreeze && c.frozen {
		debug.SetGCPercent(c.origGCPercent)
		debug.SetMemoryLimit(c.origMemLimit)
		c.frozen = false
		if c.logger != nil {
			c.logger.Info("GC Freeze released", "streaming", c.streaming, "ui_subscribers", c.uiSubscribers)
		}
	}
}

func readLockFreeGCMetrics() (gcCycles uint64, heapBytes uint64) {
	samples := [2]metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/memory/classes/heap/objects:bytes"},
	}
	metrics.Read(samples[:])
	if samples[0].Value.Kind() == metrics.KindUint64 {
		gcCycles = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		heapBytes = samples[1].Value.Uint64()
	}
	return gcCycles, heapBytes
}
