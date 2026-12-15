//go:build !linux

package alsa

import (
	"context"
	"log/slog"
)

// HotplugEvent describes a debounced USB/ALSA sound subsystem hot-plug event.
type HotplugEvent struct {
	Removed bool
	Added   bool
}

// WatchHotplug is a no-op stub on non-Linux systems (macOS local development).
func WatchHotplug(ctx context.Context, _ *slog.Logger, _ func(HotplugEvent)) {
	<-ctx.Done()
}
