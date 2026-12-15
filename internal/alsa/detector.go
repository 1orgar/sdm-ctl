package alsa

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ErrNoUSBDACFound is returned when no suitable USB audio card is discovered.
var ErrNoUSBDACFound = errors.New("no USB DAC found in /proc/asound/cards")

// CardInfo describes a detected ALSA USB DAC and its reported UAC2 capabilities.
type CardInfo struct {
	Index         int      `json:"index"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	SupportsDSD   bool     `json:"supports_dsd"`
	DSDFormats    []string `json:"dsd_formats,omitempty"`
	Formats       []string `json:"formats,omitempty"`
	MaxSampleRate int      `json:"max_sample_rate"`
}

// Detector discovers connected USB DACs from procfs (/proc/asound).
type Detector struct {
	procAsoundPath string
	excludedTokens []string
}

// NewDetector creates an ALSA hardware detector rooted at procAsoundPath (typically "/proc/asound").
func NewDetector(procAsoundPath string) *Detector {
	return &Detector{
		procAsoundPath: procAsoundPath,
		excludedTokens: []string{"rockchip", "hdmi", "loopback", "i2s"},
	}
}

// cardHeaderRe matches lines like:
//   0 [Lite           ]: USB-Audio - E30 II Lite
var cardHeaderRe = regexp.MustCompile(`^\s*(\d+)\s+\[([^\]]+)\]:\s*(\S+)\s*-\s*(.+)$`)

// DetectUSBDAC scans /proc/asound/cards and returns the first non-excluded USB DAC.
func (d *Detector) DetectUSBDAC() (*CardInfo, error) {
	cards, err := d.ListUSBDACs()
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		return nil, ErrNoUSBDACFound
	}
	return &cards[0], nil
}

// ListUSBDACs returns all candidate USB DAC cards from /proc/asound/cards.
func (d *Detector) ListUSBDACs() ([]CardInfo, error) {
	cardsPath := filepath.Join(d.procAsoundPath, "cards")
	f, err := os.Open(cardsPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", cardsPath, err)
	}
	defer f.Close()

	var cards []CardInfo
	scanner := bufio.NewScanner(f)
	var current *CardInfo

	for scanner.Scan() {
		line := scanner.Text()
		if m := cardHeaderRe.FindStringSubmatch(line); m != nil {
			idx, _ := strconv.Atoi(m[1])
			cardID := strings.TrimSpace(m[2])
			driver := strings.TrimSpace(m[3])
			shortName := strings.TrimSpace(m[4])

			c := CardInfo{
				Index:       idx,
				ID:          cardID,
				Name:        shortName,
				Description: driver + " - " + shortName,
			}
			cards = append(cards, c)
			current = &cards[len(cards)-1]
			continue
		}
		if current != nil {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				current.Description = trimmed
			}
			current = nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", cardsPath, err)
	}

	var filtered []CardInfo
	for _, c := range cards {
		if d.isExcluded(c) {
			continue
		}
		stream0Path := filepath.Join(d.procAsoundPath, fmt.Sprintf("card%d", c.Index), "stream0")
		if caps, err := parseStream0(stream0Path); err == nil {
			c.Formats = caps.formats
			c.DSDFormats = caps.dsdFormats
			c.SupportsDSD = len(caps.dsdFormats) > 0
			c.MaxSampleRate = caps.maxRate
		}
		filtered = append(filtered, c)
	}

	// Prioritize true USB DACs (stream0 / USB-Audio / Native DSD / higher max rate) over any other card.
	sort.SliceStable(filtered, func(i, j int) bool {
		return cardPriority(filtered[i]) > cardPriority(filtered[j])
	})

	return filtered, nil
}

func cardPriority(c CardInfo) int {
	score := 0
	if len(c.Formats) > 0 || c.MaxSampleRate > 0 {
		score += 100 // has USB Audio stream0 descriptor
	}
	if strings.Contains(strings.ToLower(c.Description+" "+c.Name), "usb") {
		score += 50
	}
	if c.SupportsDSD {
		score += 20
	}
	return score
}

func (d *Detector) isExcluded(c CardInfo) bool {
	haystack := strings.ToLower(c.ID + " " + c.Name + " " + c.Description)
	for _, tok := range d.excludedTokens {
		if strings.Contains(haystack, tok) {
			return true
		}
	}
	return false
}

type stream0Caps struct {
	formats    []string
	dsdFormats []string
	maxRate    int
}

var (
	formatRe = regexp.MustCompile(`Format:\s*(?:SPECIAL\s+)?([A-Za-z0-9_]+)`)
	rateRe   = regexp.MustCompile(`\b(\d{4,7})\b`)
)

func parseStream0(path string) (stream0Caps, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return stream0Caps{}, err
	}

	var caps stream0Caps
	fmtSet := make(map[string]struct{})
	dsdSet := make(map[string]struct{})
	inPlayback := false

	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Playback:") {
			inPlayback = true
			continue
		}
		if strings.HasPrefix(trimmed, "Capture:") {
			inPlayback = false
			continue
		}
		if !inPlayback {
			continue
		}

		if m := formatRe.FindStringSubmatch(trimmed); m != nil {
			f := strings.TrimSpace(m[1])
			fmtSet[f] = struct{}{}
			if strings.HasPrefix(f, "DSD_") {
				dsdSet[f] = struct{}{}
			}
		}

		if strings.HasPrefix(trimmed, "Rates:") {
			for _, m := range rateRe.FindAllStringSubmatch(trimmed, -1) {
				if r, err := strconv.Atoi(m[1]); err == nil && r > caps.maxRate {
					caps.maxRate = r
				}
			}
		}
	}

	for f := range fmtSet {
		caps.formats = append(caps.formats, f)
	}
	sort.Strings(caps.formats)

	for f := range dsdSet {
		caps.dsdFormats = append(caps.dsdFormats, f)
	}
	sort.Strings(caps.dsdFormats)

	return caps, nil
}
