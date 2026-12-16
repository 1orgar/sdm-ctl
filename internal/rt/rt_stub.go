//go:build !linux

package rt

import (
	"log/slog"
	"runtime"
)

// ApplyAudioThreadRT is a no-op stub on non-Linux hosts (macOS dry-run mode).
func ApplyAudioThreadRT(_ *slog.Logger) RTStatus {
	return RTStatus{
		Enabled:   false,
		Policy:    "SCHED_OTHER",
		Priority:  0,
		AudioCore: AudioCoreIndex(),
		NumCPUs:   runtime.NumCPU(),
		Note:      "non-linux host",
	}
}

// OptimizeSystemIRQs is a no-op stub on non-Linux hosts.
func OptimizeSystemIRQs(_ *slog.Logger) (ethPinned, usbPinned int, governor string) {
	return 0, 0, "n/a"
}

// LockProcessMemory is a no-op stub on non-Linux hosts.
func LockProcessMemory(_ *slog.Logger) bool {
	return false
}
