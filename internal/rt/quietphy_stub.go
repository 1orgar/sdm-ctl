//go:build !linux

package rt

import (
	"log/slog"
	"sync"
)

// QuietPHYStatus reports Energy-Efficient Ethernet (802.3az LPI) suppression and DSCP EF QoS status (H11).
type QuietPHYStatus struct {
	Enabled    bool     `json:"enabled"`
	Active     bool     `json:"active"`
	Interfaces []string `json:"interfaces,omitempty"`
	DSCP       string   `json:"dscp"`
}

// QuietPHYController is a cross-platform stub on non-Linux hosts (still reporting DSCP EF socket marking).
type QuietPHYController struct {
	mu      sync.Mutex
	enabled bool
}

func NewQuietPHYController(enabled, _ bool, _ *slog.Logger) *QuietPHYController {
	return &QuietPHYController{enabled: enabled}
}

func (c *QuietPHYController) SetEnabled(enabled bool) {
	c.mu.Lock()
	c.enabled = enabled
	c.mu.Unlock()
}

func (c *QuietPHYController) Shutdown() {}

func (c *QuietPHYController) Status() QuietPHYStatus {
	c.mu.Lock()
	en := c.enabled
	c.mu.Unlock()
	return QuietPHYStatus{
		Enabled: en,
		Active:  en,
		DSCP:    "EF (0xB8)",
	}
}
