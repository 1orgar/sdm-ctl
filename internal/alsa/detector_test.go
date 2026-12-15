package alsa

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectUSBDAC(t *testing.T) {
	tmp := t.TempDir()

	cardsContent := ` 0 [Out            ]: I2S-Out - I2S Out
                      I2S Out
 1 [Loopback       ]: Loopback - Loopback
                      Loopback 1
 2 [Lite           ]: USB-Audio - E30 II Lite
                      Topping E30 II Lite at usb-xhci-hcd.0.auto-1, high speed
`
	if err := os.WriteFile(filepath.Join(tmp, "cards"), []byte(cardsContent), 0o644); err != nil {
		t.Fatal(err)
	}

	stream0Dir := filepath.Join(tmp, "card2")
	if err := os.MkdirAll(stream0Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	stream0Content := `Topping E30 II Lite at usb-xhci-hcd.0.auto-1, high speed : USB Audio

Playback:
  Status: Stop
  Interface 1
    Altset 1
    Format: S32_LE
    Channels: 2
    Endpoint: 0x01 (1 OUT) (ASYNC)
    Rates: 44100, 48000, 88200, 96000, 176400, 192000, 352800, 384000, 705600, 768000
  Interface 1
    Altset 3
    Format: SPECIAL DSD_U32_BE
    Channels: 2
    Endpoint: 0x01 (1 OUT) (ASYNC)
    Rates: 44100, 48000, 88200, 96000, 176400, 192000, 352800, 384000, 705600, 768000
`
	if err := os.WriteFile(filepath.Join(stream0Dir, "stream0"), []byte(stream0Content), 0o644); err != nil {
		t.Fatal(err)
	}

	detector := NewDetector(tmp)
	card, err := detector.DetectUSBDAC()
	if err != nil {
		t.Fatalf("DetectUSBDAC failed: %v", err)
	}

	if card.Index != 2 {
		t.Errorf("expected card index 2, got %d", card.Index)
	}
	if card.ID != "Lite" {
		t.Errorf("expected card ID Lite, got %q", card.ID)
	}
	if !card.SupportsDSD {
		t.Errorf("expected SupportsDSD=true")
	}
	if card.MaxSampleRate != 768000 {
		t.Errorf("expected MaxSampleRate=768000, got %d", card.MaxSampleRate)
	}
}
