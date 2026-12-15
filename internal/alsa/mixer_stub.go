//go:build !linux

package alsa

import "sync"

var (
	stubMixerMu   sync.Mutex
	stubMixerVol  = 100
	stubMixerMute = false
)

// ProbeMixer returns a simulated UAC2 hardware mixer on non-Linux hosts (macOS dev mode).
func ProbeMixer(_ int) MixerInfo {
	stubMixerMu.Lock()
	defer stubMixerMu.Unlock()
	return MixerInfo{
		Available:     true,
		VolumeControl: "PCM Playback Volume (stub)",
		MuteControl:   "PCM Playback Switch (stub)",
		Volume:        stubMixerVol,
		Muted:         stubMixerMute,
	}
}

// SetHardwareVolume updates the simulated mixer volume.
func SetHardwareVolume(_ int, pct int) error {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	stubMixerMu.Lock()
	stubMixerVol = pct
	stubMixerMu.Unlock()
	return nil
}

// SetHardwareMute updates the simulated mixer mute state.
func SetHardwareMute(_ int, muted bool) error {
	stubMixerMu.Lock()
	stubMixerMute = muted
	stubMixerMu.Unlock()
	return nil
}
