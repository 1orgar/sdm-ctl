package upnp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Renderer is a self-contained UPnP/DLNA MediaRenderer (DMR) serving SSDP discovery,
// device/SCPD XML descriptions, SOAP control endpoints, and GENA eventing.
type Renderer struct {
	cfg     Config
	backend Backend
	logger  *slog.Logger

	descXML   []byte
	avtSCPD   []byte
	rcSCPD    []byte
	cmSCPD    []byte

	mux        *http.ServeMux
	httpServer *http.Server

	mu              sync.RWMutex
	currentURI      string
	currentMetadata string
	nextURI         string
	nextMetadata    string
	running         bool
	listenPort      int
	ssdp            *ssdpResponder

	subMu      sync.Mutex
	subs       map[string]*genaSub
	httpClient *http.Client
}

type genaSub struct {
	sid         string
	service     string // "AVTransport", "RenderingControl", "ConnectionManager"
	callbackURL string
	seq         uint32
	expiresAt   time.Time
}

// NewRenderer creates a built-in UPnP/DLNA MediaRenderer.
func NewRenderer(cfg Config, backend Backend, logger *slog.Logger) *Renderer {
	if cfg.FriendlyName == "" {
		cfg.FriendlyName = "SDM Audio Transport"
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":49152"
	}
	if cfg.Manufacturer == "" {
		cfg.Manufacturer = "AMR / SDM Lab"
	}
	if cfg.ModelName == "" {
		cfg.ModelName = "sdm-ctl UPnP DMR"
	}
	if cfg.UDN == "" {
		cfg.UDN = DeterministicUDN(cfg.FriendlyName)
	}

	r := &Renderer{
		cfg:        cfg,
		backend:    backend,
		logger:     logger,
		descXML:    buildDeviceDescription(cfg, ""),
		avtSCPD:    buildAVTransportSCPD(),
		rcSCPD:     buildRenderingControlSCPD(),
		cmSCPD:     buildConnectionManagerSCPD(),
		mux:        http.NewServeMux(),
		subs:       make(map[string]*genaSub),
		httpClient: &http.Client{Timeout: 3 * time.Second},
	}
	r.registerRoutes()
	return r
}

// Handler returns the HTTP handler (useful for unit testing with httptest).
func (r *Renderer) Handler() http.Handler {
	return r.mux
}

// StatusString returns a compact status string for API/UI telemetry.
func (r *Renderer) StatusString() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.running {
		return "stopped"
	}
	return fmt.Sprintf("built-in :%d", r.listenPort)
}

// Start launches the UPnP HTTP server and SSDP multicast responder until ctx is cancelled.
func (r *Renderer) Start(ctx context.Context) error {
	r.mu.RLock()
	listenAddr := r.cfg.ListenAddr
	r.mu.RUnlock()

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("upnp listen %s: %w", listenAddr, err)
	}
	tcpAddr, _ := ln.Addr().(*net.TCPAddr)
	port := 49152
	if tcpAddr != nil && tcpAddr.Port > 0 {
		port = tcpAddr.Port
	}

	r.mu.Lock()
	r.running = true
	r.listenPort = port
	r.httpServer = &http.Server{
		Handler:           r.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ssdp := newSSDPResponder(r.cfg, port, r.logger)
	ssdp.notifyOnUpdate = true
	r.ssdp = ssdp
	cfgSnap := r.cfg
	r.mu.Unlock()

	r.logger.Info("built-in UPnP DMR listening",
		"addr", ln.Addr().String(),
		"udn", cfgSnap.UDN,
		"friendly_name", cfgSnap.FriendlyName,
	)

	go ssdp.Run(ctx)

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.httpServer.Shutdown(shutdownCtx)
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()

	go func() {
		if err := r.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.logger.Error("UPnP HTTP server error", "err", err)
		}
	}()

	return nil
}

// UpdateSDMLinkCapabilities refreshes <X_SDMLINK> in /upnp/description.xml and X-SDM-LINK in SSDP
// whenever a USB DAC is hot-plugged, unplugged, or switched via SelectDAC.
func (r *Renderer) UpdateSDMLinkCapabilities(maxPCM, maxDSD int) {
	r.mu.Lock()
	if !r.cfg.SDMLink.Enabled {
		r.mu.Unlock()
		return
	}
	if r.cfg.SDMLink.MaxPCM == maxPCM && r.cfg.SDMLink.MaxDSD == maxDSD {
		r.mu.Unlock()
		return
	}
	r.cfg.SDMLink.MaxPCM = maxPCM
	r.cfg.SDMLink.MaxDSD = maxDSD
	r.descXML = buildDeviceDescription(r.cfg, "")
	hdr := r.cfg.SDMLink.HeaderValue()
	ssdp := r.ssdp
	r.mu.Unlock()

	if r.logger != nil {
		r.logger.Info("updated UPnP/SSDP SDM-Link DAC capabilities", "max_pcm", maxPCM, "max_dsd", maxDSD)
	}
	if ssdp != nil {
		ssdp.UpdateSDMLinkHeader(hdr)
	}
}

func (r *Renderer) registerRoutes() {
	r.mux.HandleFunc("/upnp/description.xml", func(w http.ResponseWriter, req *http.Request) {
		r.mu.RLock()
		cfgSnap := r.cfg
		descSnap := r.descXML
		r.mu.RUnlock()

		presURL := ""
		if host, _, err := net.SplitHostPort(req.Host); err == nil && host != "" {
			webPort := "8080"
			if _, p, err := net.SplitHostPort(cfgSnap.WebUIAddr); err == nil && p != "" {
				webPort = p
			}
			presURL = fmt.Sprintf("http://%s:%s/", host, webPort)
		}
		if presURL != "" {
			writeXML(w, http.StatusOK, buildDeviceDescription(cfgSnap, presURL))
			return
		}
		writeXML(w, http.StatusOK, descSnap)
	})
	r.mux.HandleFunc("/upnp/scpd/AVTransport.xml", func(w http.ResponseWriter, _ *http.Request) {
		writeXML(w, http.StatusOK, r.avtSCPD)
	})
	r.mux.HandleFunc("/upnp/scpd/RenderingControl.xml", func(w http.ResponseWriter, _ *http.Request) {
		writeXML(w, http.StatusOK, r.rcSCPD)
	})
	r.mux.HandleFunc("/upnp/scpd/ConnectionManager.xml", func(w http.ResponseWriter, _ *http.Request) {
		writeXML(w, http.StatusOK, r.cmSCPD)
	})

	r.mux.HandleFunc("/upnp/ctl/AVTransport", r.handleAVTransport)
	r.mux.HandleFunc("/upnp/ctl/RenderingControl", r.handleRenderingControl)
	r.mux.HandleFunc("/upnp/ctl/ConnectionManager", r.handleConnectionManager)

	r.mux.HandleFunc("/upnp/evt/AVTransport", r.handleEventSub("AVTransport"))
	r.mux.HandleFunc("/upnp/evt/RenderingControl", r.handleEventSub("RenderingControl"))
	r.mux.HandleFunc("/upnp/evt/ConnectionManager", r.handleEventSub("ConnectionManager"))
}

func (r *Renderer) handleAVTransport(w http.ResponseWriter, req *http.Request) {
	action, args, err := readSOAPRequest(req)
	if err != nil {
		writeXML(w, http.StatusInternalServerError, buildSOAPFault(401, err.Error()))
		return
	}

	switch action {
	case "SetAVTransportURI":
		uri := strings.TrimSpace(args["CurrentURI"])
		meta := args["CurrentURIMetaData"]
		r.mu.Lock()
		r.currentURI = uri
		r.currentMetadata = meta
		r.nextURI = ""
		r.nextMetadata = ""
		r.mu.Unlock()

		if uri != "" {
			if err := r.backend.LoadURI(req.Context(), uri, meta); err != nil {
				r.logger.Error("UPnP SetAVTransportURI failed", "uri", uri, "err", err)
				writeXML(w, http.StatusInternalServerError, buildSOAPFault(716, err.Error()))
				return
			}
		}
		go r.notifyAVTransportChange()
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action))

	case "SetNextAVTransportURI":
		nextURI := strings.TrimSpace(args["NextURI"])
		nextMeta := args["NextURIMetaData"]
		r.mu.Lock()
		r.nextURI = nextURI
		r.nextMetadata = nextMeta
		r.mu.Unlock()

		if nextURI != "" {
			if err := r.backend.QueueNextURI(req.Context(), nextURI, nextMeta); err != nil {
				r.logger.Warn("UPnP SetNextAVTransportURI failed", "uri", nextURI, "err", err)
			}
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action))

	case "Play":
		if err := r.backend.PlayLoaded(req.Context()); err != nil {
			r.logger.Error("UPnP Play failed", "err", err)
			writeXML(w, http.StatusInternalServerError, buildSOAPFault(701, err.Error()))
			return
		}
		go r.notifyAVTransportChange()
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action))

	case "Stop":
		if err := r.backend.Stop(); err != nil {
			r.logger.Warn("UPnP Stop failed", "err", err)
		}
		go r.notifyAVTransportChange()
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action))

	case "Pause":
		if err := r.backend.Pause(true); err != nil {
			r.logger.Warn("UPnP Pause failed", "err", err)
		}
		go r.notifyAVTransportChange()
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action))

	case "Seek":
		target := args["Target"]
		if sec, err := ParseUPnPTime(target); err == nil {
			if err := r.backend.Seek(sec); err != nil {
				writeXML(w, http.StatusInternalServerError, buildSOAPFault(711, err.Error()))
				return
			}
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action))

	case "GetTransportInfo":
		snap := r.backend.TransportSnapshot()
		state := snap.State
		if state == "" {
			state = "STOPPED"
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action,
			soapParam{"CurrentTransportState", state},
			soapParam{"CurrentTransportStatus", "OK"},
			soapParam{"CurrentSpeed", "1"},
		))

	case "GetPositionInfo":
		snap := r.backend.TransportSnapshot()
		r.mu.RLock()
		uri := snap.URI
		if uri == "" {
			uri = r.currentURI
		}
		meta := r.currentMetadata
		r.mu.RUnlock()

		track := "0"
		if uri != "" {
			track = "1"
		}
		relTime := FormatUPnPTime(snap.Elapsed)
		dur := FormatUPnPTime(snap.Duration)
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action,
			soapParam{"Track", track},
			soapParam{"TrackDuration", dur},
			soapParam{"TrackMetaData", meta},
			soapParam{"TrackURI", uri},
			soapParam{"RelTime", relTime},
			soapParam{"AbsTime", relTime},
			soapParam{"RelCount", "2147483647"},
			soapParam{"AbsCount", "2147483647"},
		))

	case "GetMediaInfo":
		snap := r.backend.TransportSnapshot()
		r.mu.RLock()
		curURI := r.currentURI
		if curURI == "" {
			curURI = snap.URI
		}
		curMeta := r.currentMetadata
		nxtURI := r.nextURI
		nxtMeta := r.nextMetadata
		r.mu.RUnlock()

		nrTracks := "0"
		if curURI != "" {
			nrTracks = "1"
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action,
			soapParam{"NrTracks", nrTracks},
			soapParam{"MediaDuration", FormatUPnPTime(snap.Duration)},
			soapParam{"CurrentURI", curURI},
			soapParam{"CurrentURIMetaData", curMeta},
			soapParam{"NextURI", nxtURI},
			soapParam{"NextURIMetaData", nxtMeta},
			soapParam{"PlayMedium", "NETWORK"},
			soapParam{"RecordMedium", "NOT_IMPLEMENTED"},
			soapParam{"WriteStatus", "NOT_IMPLEMENTED"},
		))

	case "GetDeviceCapabilities":
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action,
			soapParam{"PlayMedia", "NETWORK"},
			soapParam{"RecMedia", "NOT_IMPLEMENTED"},
			soapParam{"RecQualityModes", "NOT_IMPLEMENTED"},
		))

	case "GetTransportSettings":
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action,
			soapParam{"PlayMode", "NORMAL"},
			soapParam{"RecQualityMode", "NOT_IMPLEMENTED"},
		))

	case "GetCurrentTransportActions":
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceAVTransport, action,
			soapParam{"Actions", "Play,Stop,Pause,Seek"},
		))

	default:
		writeXML(w, http.StatusInternalServerError, buildSOAPFault(401, "Unsupported action: "+action))
	}
}

func (r *Renderer) handleRenderingControl(w http.ResponseWriter, req *http.Request) {
	action, args, err := readSOAPRequest(req)
	if err != nil {
		writeXML(w, http.StatusInternalServerError, buildSOAPFault(401, err.Error()))
		return
	}

	switch action {
	case "GetVolume":
		vol, _ := r.backend.VolumeState()
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceRenderingControl, action,
			soapParam{"CurrentVolume", fmt.Sprintf("%d", vol)},
		))
	case "SetVolume":
		var desired int
		if _, err := fmt.Sscanf(strings.TrimSpace(args["DesiredVolume"]), "%d", &desired); err == nil {
			if err := r.backend.SetVolume(desired); err != nil {
				r.logger.Debug("UPnP SetVolume ignored/failed", "vol", desired, "err", err)
			}
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceRenderingControl, action))
	case "GetMute":
		_, muted := r.backend.VolumeState()
		m := "0"
		if muted {
			m = "1"
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceRenderingControl, action,
			soapParam{"CurrentMute", m},
		))
	case "SetMute":
		raw := strings.ToLower(strings.TrimSpace(args["DesiredMute"]))
		muted := raw == "1" || raw == "true"
		if err := r.backend.SetMute(muted); err != nil {
			r.logger.Debug("UPnP SetMute ignored/failed", "muted", muted, "err", err)
		}
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceRenderingControl, action))
	default:
		writeXML(w, http.StatusInternalServerError, buildSOAPFault(401, "Unsupported action: "+action))
	}
}

func (r *Renderer) handleConnectionManager(w http.ResponseWriter, req *http.Request) {
	action, _, err := readSOAPRequest(req)
	if err != nil {
		writeXML(w, http.StatusInternalServerError, buildSOAPFault(401, err.Error()))
		return
	}

	switch action {
	case "GetProtocolInfo":
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceConnectionManager, action,
			soapParam{"Source", ""},
			soapParam{"Sink", SupportedSinkProtocols},
		))
	case "GetCurrentConnectionIDs":
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceConnectionManager, action,
			soapParam{"ConnectionIDs", "0"},
		))
	case "GetCurrentConnectionInfo":
		writeXML(w, http.StatusOK, buildSOAPResponse(ServiceConnectionManager, action,
			soapParam{"RcsID", "0"},
			soapParam{"AVTransportID", "0"},
			soapParam{"ProtocolInfo", ""},
			soapParam{"PeerConnectionManager", ""},
			soapParam{"PeerConnectionID", "-1"},
			soapParam{"Direction", "Input"},
			soapParam{"Status", "OK"},
		))
	default:
		writeXML(w, http.StatusInternalServerError, buildSOAPFault(401, "Unsupported action: "+action))
	}
}

func (r *Renderer) handleEventSub(service string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case "SUBSCRIBE":
			sid := req.Header.Get("SID")
			if sid != "" {
				// Renewal
				r.subMu.Lock()
				if sub, ok := r.subs[sid]; ok {
					sub.expiresAt = time.Now().Add(30 * time.Minute)
				}
				r.subMu.Unlock()
				w.Header().Set("SID", sid)
				w.Header().Set("TIMEOUT", "Second-1800")
				w.WriteHeader(http.StatusOK)
				return
			}

			cb := extractCallbackURL(req.Header.Get("CALLBACK"))
			newSID := randomUUID()
			sub := &genaSub{
				sid:         newSID,
				service:     service,
				callbackURL: cb,
				seq:         0,
				expiresAt:   time.Now().Add(30 * time.Minute),
			}
			r.subMu.Lock()
			r.subs[newSID] = sub
			r.subMu.Unlock()

			w.Header().Set("SID", newSID)
			w.Header().Set("TIMEOUT", "Second-1800")
			w.WriteHeader(http.StatusOK)

			if cb != "" {
				go r.sendEventNotify(sub)
			}

		case "UNSUBSCRIBE":
			sid := req.Header.Get("SID")
			r.subMu.Lock()
			delete(r.subs, sid)
			r.subMu.Unlock()
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func (r *Renderer) notifyAVTransportChange() {
	r.subMu.Lock()
	var targets []*genaSub
	now := time.Now()
	for sid, sub := range r.subs {
		if now.After(sub.expiresAt) {
			delete(r.subs, sid)
			continue
		}
		if sub.service == "AVTransport" && sub.callbackURL != "" {
			targets = append(targets, sub)
		}
	}
	r.subMu.Unlock()

	for _, sub := range targets {
		r.sendEventNotify(sub)
	}
}

func (r *Renderer) sendEventNotify(sub *genaSub) {
	body := r.buildEventBody(sub.service)
	req, err := http.NewRequest("NOTIFY", sub.callbackURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	r.subMu.Lock()
	seq := sub.seq
	sub.seq++
	r.subMu.Unlock()

	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("NTS", "upnp:propchange")
	req.Header.Set("SID", sub.sid)
	req.Header.Set("SEQ", fmt.Sprintf("%d", seq))

	resp, err := r.httpClient.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func (r *Renderer) buildEventBody(service string) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">`)
	switch service {
	case "AVTransport":
		snap := r.backend.TransportSnapshot()
		st := snap.State
		if st == "" {
			st = "STOPPED"
		}
		lastChange := fmt.Sprintf(`<Event xmlns="urn:schemas-upnp-org:metadata-1-0/AVT/"><InstanceID val="0"><TransportState val="%s"/><TransportStatus val="OK"/><CurrentPlayMode val="NORMAL"/></InstanceID></Event>`, st)
		b.WriteString(`<e:property><LastChange>`)
		_ = xml.EscapeText(&b, []byte(lastChange))
		b.WriteString(`</LastChange></e:property>`)
	case "RenderingControl":
		vol, muted := r.backend.VolumeState()
		m := 0
		if muted {
			m = 1
		}
		lastChange := fmt.Sprintf(`<Event xmlns="urn:schemas-upnp-org:metadata-1-0/RCS/"><InstanceID val="0"><Mute channel="Master" val="%d"/><Volume channel="Master" val="%d"/></InstanceID></Event>`, m, vol)
		b.WriteString(`<e:property><LastChange>`)
		_ = xml.EscapeText(&b, []byte(lastChange))
		b.WriteString(`</LastChange></e:property>`)
	case "ConnectionManager":
		b.WriteString(`<e:property><SourceProtocolInfo></SourceProtocolInfo></e:property><e:property><SinkProtocolInfo>`)
		_ = xml.EscapeText(&b, []byte(SupportedSinkProtocols))
		b.WriteString(`</SinkProtocolInfo></e:property><e:property><CurrentConnectionIDs>0</CurrentConnectionIDs></e:property>`)
	}
	b.WriteString(`</e:propertyset>`)
	return b.Bytes()
}

func readSOAPRequest(req *http.Request) (string, map[string]string, error) {
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		return "", nil, err
	}
	action, args, err := parseSOAPArgs(body)
	if err != nil {
		return "", nil, err
	}
	if action == "" {
		// Fallback to SOAPACTION header: "urn:...#ActionName"
		hdr := strings.Trim(req.Header.Get("SOAPACTION"), `" `)
		if idx := strings.LastIndexByte(hdr, '#'); idx >= 0 {
			action = hdr[idx+1:]
		}
	}
	if action == "" {
		return "", nil, errors.New("missing SOAP action")
	}
	return action, args, nil
}

func extractCallbackURL(hdr string) string {
	start := strings.IndexByte(hdr, '<')
	end := strings.IndexByte(hdr, '>')
	if start >= 0 && end > start+1 {
		return strings.TrimSpace(hdr[start+1 : end])
	}
	return ""
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("uuid:%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func writeXML(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header().Set("EXT", "")
	w.Header().Set("SERVER", "Linux/arm64 UPnP/1.1 sdm-ctl/1.0")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
