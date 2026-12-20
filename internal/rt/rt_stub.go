//go:build !linux

package rt

import (
	"log/slog"
	"runtime"
)

// PinProcessHousekeeping is a no-op stub on non-Linux hosts.
func PinProcessHousekeeping(_ *slog.Logger) (pinned bool, hkCPUs string, gomaxprocs, pinnedTasks int) {
	layout := ComputeCoreLayout(runtime.NumCPU())
	return false, layout.HousekeepingCPUs, runtime.GOMAXPROCS(0), 0
}

// PinDedicatedRTThread is a no-op stub on non-Linux hosts.
func PinDedicatedRTThread(core, _, _ int, _ string, _ *slog.Logger) RTStatus {
	layout := ComputeCoreLayout(runtime.NumCPU())
	return RTStatus{
		Enabled:          false,
		Policy:           "SCHED_OTHER",
		Priority:         0,
		HousekeepingCPUs: layout.HousekeepingCPUs,
		AudioCore:        core,
		USBIRQCore:       layout.USBIRQCore,
		NetCore:          layout.NetThreadCore,
		NumCPUs:          layout.NumCPUs,
		Note:             "non-linux host",
	}
}

// ApplyAudioThreadRT is a no-op stub on non-Linux hosts (macOS dry-run mode).
func ApplyAudioThreadRT(logger *slog.Logger) RTStatus {
	return PinDedicatedRTThread(AudioCoreIndex(), 85, -18, "alsa-dma", logger)
}

// OptimizeSystemIRQs is a no-op stub on non-Linux hosts.
func OptimizeSystemIRQs(_ *slog.Logger) (ethPinned, usbPinned int, governor string) {
	return 0, 0, "n/a"
}

// LockProcessMemory is a no-op stub on non-Linux hosts.
func LockProcessMemory(_ *slog.Logger) bool {
	return false
}
