//go:build linux

package rt

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	siocEthtool = 0x8946
	ethtoolGEEE = 0x00000044
	ethtoolSEEE = 0x00000045
)

// ethtoolEEE matches Linux UAPI `struct ethtool_eee` (36 bytes, include/uapi/linux/ethtool.h).
type ethtoolEEE struct {
	Cmd            uint32
	Supported      uint32
	Advertised     uint32
	LPAdvertised   uint32
	EEEActive      uint32
	EEEEnabled     uint32
	TxLPIMicrosecs uint32
	TxLPIEnabled   uint32
	Reserved       [2]uint32
}

// ifreqEthtool matches Linux `struct ifreq` (40 bytes on 64-bit, 32 bytes on 32-bit armv7).
type ifreqEthtool struct {
	Name [16]byte
	Data uintptr
	Pad  [24 - unsafe.Sizeof(uintptr(0))]byte
}

type savedNICEEE struct {
	iface string
	orig  ethtoolEEE
}

// QuietPHYStatus reports Energy-Efficient Ethernet (802.3az LPI) suppression and DSCP EF QoS status (H11).
type QuietPHYStatus struct {
	Enabled    bool     `json:"enabled"`
	Active     bool     `json:"active"`
	Interfaces []string `json:"interfaces,omitempty"`
	DSCP       string   `json:"dscp"`
}

// QuietPHYController disables 802.3az Energy-Efficient Ethernet Low-Power Idle (LPI) transitions
// via raw SIOCETHTOOL ioctls (zero ethtool binary dependency) and restores original settings on shutdown.
type QuietPHYController struct {
	dryRun bool
	logger *slog.Logger

	mu      sync.Mutex
	enabled bool
	active  bool
	ifaces  []string
	saved   []savedNICEEE
}

// NewQuietPHYController creates and (if enabled) immediately engages Quiet-PHY EEE suppression at startup
// so Gigabit PHYs never renegotiate link mid-stream.
func NewQuietPHYController(enabled, dryRun bool, logger *slog.Logger) *QuietPHYController {
	c := &QuietPHYController{
		dryRun:  dryRun,
		logger:  logger,
		enabled: enabled,
	}
	if enabled {
		c.mu.Lock()
		c.engageLocked()
		c.mu.Unlock()
	}
	return c
}

// SetEnabled toggles Quiet-PHY 802.3az EEE suppression and restores original PHY settings when disabled.
func (c *QuietPHYController) SetEnabled(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enabled == enabled {
		return
	}
	c.enabled = enabled
	if enabled && !c.active {
		c.engageLocked()
	} else if !enabled && c.active {
		c.restoreLocked()
	}
}

// Shutdown restores original 802.3az EEE registers on all modified interfaces.
func (c *QuietPHYController) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active {
		c.restoreLocked()
	}
}

// Status returns live Quiet-PHY & DSCP EF QoS state.
func (c *QuietPHYController) Status() QuietPHYStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := append([]string(nil), c.ifaces...)
	return QuietPHYStatus{
		Enabled:    c.enabled,
		Active:     c.active,
		Interfaces: cp,
		DSCP:       "EF (0xB8) · SO_PRIORITY 6",
	}
}

func (c *QuietPHYController) engageLocked() {
	if c.dryRun {
		c.active = true
		return
	}
	c.saved = nil
	c.ifaces = nil

	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return
	}
	sock, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer syscall.Close(sock)

	for _, e := range entries {
		name := e.Name()
		if name == "lo" || strings.HasPrefix(name, "wlan") || len(name) >= 16 {
			continue
		}
		// Only inspect physical NICs backed by a hardware device node.
		if _, err := os.Stat(filepath.Join("/sys/class/net", name, "device")); err != nil {
			continue
		}

		var cur ethtoolEEE
		cur.Cmd = ethtoolGEEE
		if err := ethtoolIoctl(sock, name, unsafe.Pointer(&cur)); err != nil {
			continue
		}
		c.ifaces = append(c.ifaces, name)

		if cur.EEEEnabled == 0 && cur.TxLPIEnabled == 0 {
			// Already LPI-free!
			continue
		}

		orig := cur
		next := cur
		next.Cmd = ethtoolSEEE
		next.EEEEnabled = 0
		next.TxLPIEnabled = 0
		if err := ethtoolIoctl(sock, name, unsafe.Pointer(&next)); err == nil {
			c.saved = append(c.saved, savedNICEEE{iface: name, orig: orig})
			if c.logger != nil {
				c.logger.Info("Quiet-PHY disabled 802.3az EEE LPI on NIC", "iface", name)
			}
		}
	}

	c.active = true
}

func (c *QuietPHYController) restoreLocked() {
	if c.dryRun {
		c.active = false
		return
	}
	if len(c.saved) > 0 {
		if sock, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0); err == nil {
			for _, s := range c.saved {
				restore := s.orig
				restore.Cmd = ethtoolSEEE
				_ = ethtoolIoctl(sock, s.iface, unsafe.Pointer(&restore))
			}
			_ = syscall.Close(sock)
		}
	}
	c.saved = nil
	c.ifaces = nil
	c.active = false
}

func ethtoolIoctl(sock int, iface string, dataPtr unsafe.Pointer) error {
	var ifr ifreqEthtool
	copy(ifr.Name[:], iface)
	ifr.Data = uintptr(dataPtr)
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		uintptr(sock),
		uintptr(siocEthtool),
		uintptr(unsafe.Pointer(&ifr)),
	)
	if errno != 0 {
		return errno
	}
	return nil
}
