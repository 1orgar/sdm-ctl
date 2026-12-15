package api

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/sdm-ctl/sdm-ctl/internal/control"
	"github.com/sdm-ctl/sdm-ctl/internal/web"
)

// Server wires REST API endpoints, SSE telemetry streaming, and the embedded Web UI.
type Server struct {
	svc    *control.Service
	logger *slog.Logger
	mux    *http.ServeMux
}

// NewServer constructs an HTTP handler implementing the sdm-ctl API and Web UI.
func NewServer(svc *control.Service, logger *slog.Logger) *Server {
	s := &Server{
		svc:    svc,
		logger: logger,
		mux:    http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/v1/ws/telemetry", s.handleTelemetrySSE)
	s.mux.HandleFunc("POST /api/v1/play", s.handlePlay)
	s.mux.HandleFunc("POST /api/v1/stop", s.handleStop)
	s.mux.HandleFunc("POST /api/v1/seek", s.handleSeek)
	s.mux.HandleFunc("POST /api/v1/mode", s.handleMode)
	s.mux.HandleFunc("POST /api/v1/input", s.handleInputMode)
	s.mux.HandleFunc("POST /api/v1/audio/config", s.handleAudioConfig)
	s.mux.HandleFunc("POST /api/v1/volume", s.handleVolume)
	s.mux.HandleFunc("POST /api/v1/release", s.handleRelease)
	s.mux.HandleFunc("POST /api/v1/hardware/rescan", s.handleHardwareRescan)
	s.mux.HandleFunc("POST /api/v1/hardware/select", s.handleHardwareSelect)
	s.mux.HandleFunc("POST /api/v1/telemetry/xrun/reset", s.handleResetXRun)
	s.mux.HandleFunc("POST /api/v1/scope/reset", s.handleResetScope)
	s.mux.HandleFunc("POST /api/v1/slimproto/server", s.handleSlimProtoServer)
	s.mux.HandleFunc("POST /api/v1/testbench/start", s.handleTestbenchStart)
	s.mux.HandleFunc("POST /api/v1/testbench/stop", s.handleTestbenchStop)
	s.mux.HandleFunc("POST /api/v1/testbench/sweep", s.handleTestbenchSweep)
	s.mux.HandleFunc("POST /api/v1/appliance/config", s.handleApplianceConfig)
	s.mux.HandleFunc("POST /api/v1/appliance/commit", s.handleApplianceCommit)
	s.mux.HandleFunc("POST /api/v1/appliance/rootfs", s.handleApplianceRootFS)

	staticFS, err := fs.Sub(web.StaticFiles, "static")
	if err != nil {
		panic("failed to mount embedded web static files: " + err.Error())
	}
	s.mux.Handle("/", http.FileServer(http.FS(staticFS)))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{
		"error": err.Error(),
	})
}
