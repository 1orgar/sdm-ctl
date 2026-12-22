package control

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdm-ctl/sdm-ctl/internal/alsa"
	"github.com/sdm-ctl/sdm-ctl/internal/config"
	"github.com/sdm-ctl/sdm-ctl/internal/player"
	"github.com/sdm-ctl/sdm-ctl/internal/upnp"
)

func TestHotplugAndSelectDACRefreshSDMLinkCapabilities(t *testing.T) {
	tmp := t.TempDir()
	// Start booted without any USB DAC connected:
	if err := os.WriteFile(filepath.Join(tmp, "cards"), []byte(" 0 [Out            ]: I2S-Out - I2S Out\n                      I2S Out\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{
		ProcAsoundPath: tmp,
		DryRun:         true,
		DefaultDSDMode: DSDModeNative,
		FriendlyName:   "SDM Lab Transport",
	}
	svc := NewService(
		cfg,
		logger,
		alsa.NewDetector(tmp),
		alsa.NewTelemetryReader(tmp),
		nil,
		player.New(logger),
	)
	defer svc.Shutdown()

	dmr := upnp.NewRenderer(upnp.Config{
		FriendlyName: svc.FriendlyName(),
		SDMLink: upnp.SDMLinkAnnouncement{
			Enabled: true,
			Port:    49153,
			UDPPort: 49153,
			MTU:     1360,
			MaxDSD:  0,
			MaxPCM:  192000,
		},
	}, svc, logger)

	var gotPCM, gotDSD int
	svc.SetDACCapabilitiesHook(func(maxPCM, maxDSD int) {
		gotPCM, gotDSD = maxPCM, maxDSD
		dmr.UpdateSDMLinkCapabilities(maxPCM, maxDSD)
	})

	if gotPCM != 192000 || gotDSD != 0 {
		t.Fatalf("expected initial no-DAC caps (192000, 0), got (%d, %d)", gotPCM, gotDSD)
	}

	ts := httptest.NewServer(dmr.Handler())
	defer ts.Close()

	// Hot-plug Topping E30 II Lite (768k PCM + DSD512) + a PCM-only 96k USB dongle:
	cardsHotplug := ` 0 [Out            ]: I2S-Out - I2S Out
                      I2S Out
 1 [Lite           ]: USB-Audio - E30 II Lite
                      Topping E30 II Lite at usb-xhci-hcd.0.auto-1, high speed
 2 [Dongle         ]: USB-Audio - USB Dongle
                      Generic USB Audio at usb-xhci-hcd.0.auto-2, full speed
`
	if err := os.WriteFile(filepath.Join(tmp, "cards"), []byte(cardsHotplug), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "card1"), 0o755); err != nil {
		t.Fatal(err)
	}
	e30Stream0 := `Topping E30 II Lite at usb-xhci-hcd.0.auto-1, high speed : USB Audio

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
	if err := os.WriteFile(filepath.Join(tmp, "card1", "stream0"), []byte(e30Stream0), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "card2"), 0o755); err != nil {
		t.Fatal(err)
	}
	dongleStream0 := `Generic USB Audio at usb-xhci-hcd.0.auto-2, full speed : USB Audio

Playback:
  Status: Stop
  Interface 1
    Altset 1
    Format: S24_3LE
    Channels: 2
    Endpoint: 0x01 (1 OUT) (ASYNC)
    Rates: 44100, 48000, 96000
`
	if err := os.WriteFile(filepath.Join(tmp, "card2", "stream0"), []byte(dongleStream0), 0o644); err != nil {
		t.Fatal(err)
	}

	svc.HandleHotplug(context.Background(), alsa.HotplugEvent{Added: true})
	if gotPCM != 768000 || gotDSD != 512 {
		t.Fatalf("expected E30 II Lite hot-plug caps (768000, 512), got (%d, %d)", gotPCM, gotDSD)
	}

	resp, err := http.Get(ts.URL + "/upnp/description.xml")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `dsd="512"`) || !strings.Contains(string(body), `pcm="768000"`) {
		t.Fatalf("expected description.xml dsd=512 pcm=768000 after hot-plug, got: %s", string(body))
	}

	// Switch active DAC via SelectDAC("Dongle") -> must immediately downgrade advertised limits to (96000, 0):
	if _, err := svc.SelectDAC(context.Background(), "Dongle"); err != nil {
		t.Fatal(err)
	}
	if gotPCM != 96000 || gotDSD != 0 {
		t.Fatalf("expected SelectDAC(Dongle) caps (96000, 0), got (%d, %d)", gotPCM, gotDSD)
	}

	resp2, err := http.Get(ts.URL + "/upnp/description.xml")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(string(body2), `dsd="0"`) || !strings.Contains(string(body2), `pcm="96000"`) {
		t.Fatalf("expected description.xml dsd=0 pcm=96000 after SelectDAC, got: %s", string(body2))
	}
}
