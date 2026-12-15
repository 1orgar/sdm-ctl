package upnp

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeBackend struct {
	loadedURI string
	playing   bool
	paused    bool
	seekedTo  float64
}

func (f *fakeBackend) LoadURI(_ context.Context, uri, _ string) error {
	f.loadedURI = uri
	return nil
}

func (f *fakeBackend) QueueNextURI(_ context.Context, _, _ string) error { return nil }

func (f *fakeBackend) PlayLoaded(_ context.Context) error {
	f.playing = true
	f.paused = false
	return nil
}

func (f *fakeBackend) Stop() error {
	f.playing = false
	f.paused = false
	return nil
}

func (f *fakeBackend) Pause(paused bool) error {
	f.paused = paused
	return nil
}

func (f *fakeBackend) Seek(sec float64) error {
	f.seekedTo = sec
	return nil
}

func (f *fakeBackend) VolumeState() (int, bool) { return 100, false }
func (f *fakeBackend) SetVolume(int) error      { return nil }
func (f *fakeBackend) SetMute(bool) error       { return nil }

func (f *fakeBackend) TransportSnapshot() TransportSnapshot {
	st := "STOPPED"
	if f.playing {
		st = "PLAYING"
	} else if f.paused {
		st = "PAUSED_PLAYBACK"
	}
	return TransportSnapshot{
		State:    st,
		URI:      f.loadedURI,
		Elapsed:  42,
		Duration: 300,
	}
}

func TestRendererDescriptionAndSOAPFlow(t *testing.T) {
	backend := &fakeBackend{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	renderer := NewRenderer(Config{
		FriendlyName: "SDM Lab DMR",
		UDN:          "uuid:11111111-2222-5333-8444-555555555555",
	}, backend, logger)
	ts := httptest.NewServer(renderer.Handler())
	defer ts.Close()

	// 1. Device description XML
	resp, err := http.Get(ts.URL + "/upnp/description.xml")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "SDM Lab DMR") || !strings.Contains(string(body), ServiceAVTransport) || !strings.Contains(string(body), "DMR-1.50") {
		t.Fatalf("unexpected description.xml: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 1b. RenderingControl SCPD includes Volume allowedValueRange (0..100)
	rcResp, err := http.Get(ts.URL + "/upnp/scpd/RenderingControl.xml")
	if err != nil {
		t.Fatal(err)
	}
	rcBody, _ := io.ReadAll(rcResp.Body)
	rcResp.Body.Close()
	if !strings.Contains(string(rcBody), "<allowedValueRange>") || !strings.Contains(string(rcBody), "<maximum>100</maximum>") {
		t.Fatalf("expected allowedValueRange in RenderingControl.xml, got: %s", string(rcBody))
	}

	// 2. GetProtocolInfo advertises DSD (audio/x-dff)
	protoResp := soapCall(t, ts.URL+"/upnp/ctl/ConnectionManager", ServiceConnectionManager, "GetProtocolInfo", "")
	if !strings.Contains(protoResp, "http-get:*:audio/x-dff:*") {
		t.Fatalf("expected DSD protocolInfo in GetProtocolInfo, got: %s", protoResp)
	}

	// 3. SetAVTransportURI + Play
	streamURL := "http://192.168.1.10:8000/test.dff"
	soapCall(t, ts.URL+"/upnp/ctl/AVTransport", ServiceAVTransport, "SetAVTransportURI",
		"<InstanceID>0</InstanceID><CurrentURI>"+streamURL+"</CurrentURI><CurrentURIMetaData></CurrentURIMetaData>")
	if backend.loadedURI != streamURL {
		t.Fatalf("expected backend.loadedURI=%q, got %q", streamURL, backend.loadedURI)
	}

	soapCall(t, ts.URL+"/upnp/ctl/AVTransport", ServiceAVTransport, "Play",
		"<InstanceID>0</InstanceID><Speed>1</Speed>")
	if !backend.playing {
		t.Fatal("expected backend.playing=true after SOAP Play")
	}

	// 4. GetTransportInfo reports PLAYING
	infoResp := soapCall(t, ts.URL+"/upnp/ctl/AVTransport", ServiceAVTransport, "GetTransportInfo", "<InstanceID>0</InstanceID>")
	if !strings.Contains(infoResp, "<CurrentTransportState>PLAYING</CurrentTransportState>") {
		t.Fatalf("expected PLAYING in GetTransportInfo, got: %s", infoResp)
	}

	// 5. GetPositionInfo reports 00:00:42 / 00:05:00
	posResp := soapCall(t, ts.URL+"/upnp/ctl/AVTransport", ServiceAVTransport, "GetPositionInfo", "<InstanceID>0</InstanceID>")
	if !strings.Contains(posResp, "<RelTime>00:00:42</RelTime>") || !strings.Contains(posResp, "<TrackDuration>00:05:00</TrackDuration>") {
		t.Fatalf("unexpected GetPositionInfo: %s", posResp)
	}

	// 6. GetVolume returns fixed 100
	volResp := soapCall(t, ts.URL+"/upnp/ctl/RenderingControl", ServiceRenderingControl, "GetVolume", "<InstanceID>0</InstanceID><Channel>Master</Channel>")
	if !strings.Contains(volResp, "<CurrentVolume>100</CurrentVolume>") {
		t.Fatalf("expected CurrentVolume 100, got: %s", volResp)
	}
}

func soapCall(t *testing.T, url, service, action, inner string) string {
	t.Helper()
	payload := `<?xml version="1.0" encoding="utf-8"?>` +
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
		`<s:Body><u:` + action + ` xmlns:u="` + service + `">` + inner + `</u:` + action + `></s:Body></s:Envelope>`
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", `"`+service+`#`+action+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("SOAP %s failed (%d): %s", action, resp.StatusCode, string(b))
	}
	return string(b)
}
