package sdmlink

import (
	"math"
	"time"
)

const (
	// Target receiver ALSA buffer occupancy in permille (60.0% fullness).
	piTargetFillPermille = 600.0

	// Proportional & Integral gains in parts-per-million (ppm) per permille of buffer error:
	//   +error (fill < 600‰) => positive adjPPM => shorter packet interval (faster delivery)
	//   -error (fill > 600‰) => negative adjPPM => longer packet interval (slower delivery)
	piGainKpPPMPerPermille    = 10.0  // e.g. 50‰ deviation -> 500 ppm (0.05%) smooth proportional correction
	piGainKiPPMPerPermilleSec = 2.2   // integrates crystal clock skew (e.g. ±5..300 ppm) to zero steady-state error
	piMaxIntegralPPM          = 1800  // ±1800 ppm anti-windup clamp (covers all UAC2/SBC crystal tolerances)
	piMaxSteadyAdjPPM         = 15000 // ±1.5% max rate trim in steady locked tracking
	piColdFillBoostPPM        = 65000 // +6.5% smooth catch-up boost during initial prefill (<220‰) or XRUN recovery
)

// piPacer is a smooth Proportional-Integral Phase-Locked Loop (PI-PLL) packet pacer (H14)
// driven by 20 Hz SDM-Link SACK BufferFillPermille beacons, with sub-nanosecond fractional carry
// so int64 time.Duration truncation never introduces synthetic ppm quantization drift.
type piPacer struct {
	targetPermille float64
	integralPPM    float64
	currentAdjPPM  float64
	fracCarryNs    float64
	lastBeaconAt   time.Time
	hasBeacon      bool
}

func newPIPacer() *piPacer {
	return &piPacer{
		targetPermille: piTargetFillPermille,
	}
}

// ObserveBeacon ingests a 20 Hz SACK buffer-fill measurement (0..1000‰) and updates the PI-PLL rate trim in ppm.
func (p *piPacer) ObserveBeacon(fillPermille uint16, xrun bool, now time.Time) float64 {
	if xrun {
		// Fast recovery cushion without bang-bang oscillation.
		p.currentAdjPPM = piColdFillBoostPPM
		p.lastBeaconAt = now
		p.hasBeacon = true
		return p.currentAdjPPM
	}
	if fillPermille == 0 && !p.hasBeacon {
		return 0
	}

	dt := 0.050 // nominal 50 ms SACK beacon interval
	if p.hasBeacon && !p.lastBeaconAt.IsZero() {
		if actualDt := now.Sub(p.lastBeaconAt).Seconds(); actualDt > 0.005 && actualDt < 0.5 {
			dt = actualDt
		}
	}
	p.lastBeaconAt = now
	p.hasBeacon = true

	fill := float64(fillPermille)
	if fill > 1000 {
		fill = 1000
	}

	// Cold pre-fill regime: smoothly ramp buffer up into the locked 220..920‰ operating zone.
	if fill > 0 && fill < 220 {
		deficitFrac := (220.0 - fill) / 220.0
		p.currentAdjPPM = 15000.0 + deficitFrac*(piColdFillBoostPPM-15000.0)
		return p.currentAdjPPM
	}

	errPermille := p.targetPermille - fill
	p.integralPPM += errPermille * piGainKiPPMPerPermilleSec * dt
	if p.integralPPM > piMaxIntegralPPM {
		p.integralPPM = piMaxIntegralPPM
	} else if p.integralPPM < -piMaxIntegralPPM {
		p.integralPPM = -piMaxIntegralPPM
	}

	adj := errPermille*piGainKpPPMPerPermille + p.integralPPM
	if adj > piMaxSteadyAdjPPM {
		adj = piMaxSteadyAdjPPM
	} else if adj < -piMaxSteadyAdjPPM {
		adj = -piMaxSteadyAdjPPM
	}
	p.currentAdjPPM = adj
	return p.currentAdjPPM
}

// NextStepNs computes the exact nanosecond interval for the next packet using the current PI-PLL ppm trim
// and accumulates sub-nanosecond fractional carry so cumulative quantization drift is 0.000 ppm.
func (p *piPacer) NextStepNs(nominalNsPerPacket float64) int64 {
	if nominalNsPerPacket <= 0 {
		return 0
	}
	scaled := nominalNsPerPacket * (1.0 - p.currentAdjPPM*1e-6)
	if scaled < 1000 {
		scaled = 1000
	}
	total := scaled + p.fracCarryNs
	whole := int64(math.Floor(total + 0.5))
	p.fracCarryNs = total - float64(whole)
	return whole
}

// AdjustmentPPM returns the active PI-PLL rate adjustment in parts per million.
func (p *piPacer) AdjustmentPPM() float64 {
	return p.currentAdjPPM
}
