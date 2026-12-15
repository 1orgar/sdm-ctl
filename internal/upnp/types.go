package upnp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// StreamMetadata holds parameters for direct playback requests (REST API / Web UI).
type StreamMetadata struct {
	URL        string `json:"url"`
	MIME       string `json:"mime"`
	Type       string `json:"type,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	BitDepth   int    `json:"bit_depth,omitempty"`
	Title      string `json:"title,omitempty"`
}

// TransportSnapshot represents live playback state reported by the audio backend (MPD).
type TransportSnapshot struct {
	State    string // "PLAYING", "PAUSED_PLAYBACK", "STOPPED"
	URI      string
	Title    string
	Elapsed  float64
	Duration float64
}

// Backend bridges built-in UPnP MediaRenderer actions to the control plane.
type Backend interface {
	LoadURI(ctx context.Context, uri, metadata string) error
	QueueNextURI(ctx context.Context, uri, metadata string) error
	PlayLoaded(ctx context.Context) error
	Stop() error
	Pause(paused bool) error
	Seek(seconds float64) error
	TransportSnapshot() TransportSnapshot
	VolumeState() (volume int, muted bool)
	SetVolume(volume int) error
	SetMute(muted bool) error
}

// Config configures the built-in UPnP/DLNA MediaRenderer.
type Config struct {
	FriendlyName string
	ListenAddr   string // e.g. ":49152"
	WebUIAddr    string // e.g. ":8080" (used for presentationURL)
	UDN          string // optional; deterministic UUID generated if empty
	ModelName    string
	Manufacturer string
}

// DeterministicUDN derives a stable UPnP device UUID from host/MAC identity.
func DeterministicUDN(seed string) string {
	h := sha256.New()
	h.Write([]byte("sdm-ctl-dmr:"))
	h.Write([]byte(seed))
	if host, err := os.Hostname(); err == nil {
		h.Write([]byte(host))
	}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 || len(iface.HardwareAddr) == 0 {
				continue
			}
			h.Write(iface.HardwareAddr)
			break
		}
	}
	sum := h.Sum(nil)
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("uuid:%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// FormatUPnPTime formats seconds as HH:MM:SS.
func FormatUPnPTime(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	total := int(sec + 0.5)
	return fmt.Sprintf("%02d:%02d:%02d", total/3600, (total%3600)/60, total%60)
}

// ParseUPnPTime parses "HH:MM:SS" or "HH:MM:SS.mmm" into seconds.
func ParseUPnPTime(raw string) (float64, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("invalid UPnP time %q", raw)
	}
	h, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, err
	}
	m, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, err
	}
	s, err := strconv.ParseFloat(parts[2], 64)
	if err != nil {
		return 0, err
	}
	return float64(h*3600+m*60) + s, nil
}
