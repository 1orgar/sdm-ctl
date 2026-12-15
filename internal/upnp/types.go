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

// SDMLinkAnnouncement describes the built-in SDM-Link v1 binary streaming endpoint
// advertised inside UPnP SSDP headers (X-SDM-LINK) and description.xml (<sdm:X_SDMLINK>).
type SDMLinkAnnouncement struct {
	Enabled   bool
	Port      int // TCP control / fallback port (default 49153)
	UDPPort   int // Isochronous UDP audio port (default 49153)
	MTU       int // default 1360 (16B header + 1344B payload)
	MaxDSD    int // e.g. 512 (0 if DAC is PCM-only)
	MaxPCM    int // e.g. 768000
}

// HeaderValue formats the canonical semicolon-delimited X-SDM-LINK parameter string.
func (a SDMLinkAnnouncement) HeaderValue() string {
	if !a.Enabled || a.Port <= 0 {
		return ""
	}
	udpPort := a.UDPPort
	if udpPort <= 0 {
		udpPort = a.Port
	}
	mtu := a.MTU
	if mtu <= 0 {
		mtu = 1360
	}
	maxPCM := a.MaxPCM
	if maxPCM <= 0 {
		maxPCM = 768000
	}
	return fmt.Sprintf(
		"v1;port=%d;udp_port=%d;transport=udp-iso,tcp;mtu=%d;dsd=%d;pcm=%d;features=reconfig,clock-hold,txtime;formats=s16_le,s24_3le,s32_le,dsd_u32_be,dsd_u32_le",
		a.Port, udpPort, mtu, a.MaxDSD, maxPCM,
	)
}

// Config configures the built-in UPnP/DLNA MediaRenderer.
type Config struct {
	FriendlyName string
	ListenAddr   string // e.g. ":49152"
	WebUIAddr    string // e.g. ":8080" (used for presentationURL)
	UDN          string // optional; deterministic UUID generated if empty
	ModelName    string
	Manufacturer string
	SDMLink      SDMLinkAnnouncement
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
