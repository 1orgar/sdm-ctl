package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/sdm-ctl/sdm-ctl/internal/control"
	"github.com/sdm-ctl/sdm-ctl/internal/player"
	"github.com/sdm-ctl/sdm-ctl/internal/upnp"
)

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	status := s.svc.Status(r.Context())
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleTelemetrySSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("streaming unsupported by server"))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsubscribe := s.svc.Subscribe()
	defer unsubscribe()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case snap, ok := <-ch:
			if !ok {
				return
			}
			data, err := json.Marshal(snap)
			if err != nil {
				s.logger.Error("marshal telemetry snapshot", "err", err)
				continue
			}
			if _, err := fmt.Fprintf(w, "event: telemetry\ndata: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handlePlay(w http.ResponseWriter, r *http.Request) {
	var req upnp.StreamMetadata
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if req.URL == "" {
		writeError(w, http.StatusBadRequest, errors.New("url is required"))
		return
	}

	if err := s.svc.Play(r.Context(), req); err != nil {
		s.logger.Error("play request failed", "url", req.URL, "err", err)
		writeError(w, http.StatusBadGateway, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "playing",
		"url":    req.URL,
	})
}

func (s *Server) handleStop(w http.ResponseWriter, _ *http.Request) {
	if err := s.svc.Stop(); err != nil {
		s.logger.Error("stop request failed", "err", err)
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

type seekRequest struct {
	Seconds float64 `json:"seconds"`
}

func (s *Server) handleSeek(w http.ResponseWriter, r *http.Request) {
	var req seekRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.Seek(req.Seconds); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"seconds": req.Seconds,
	})
}

type modeRequest struct {
	DSDMode string `json:"dsd_mode"`
}

func (s *Server) handleMode(w http.ResponseWriter, r *http.Request) {
	var req modeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}

	if err := s.svc.SetDSDMode(r.Context(), req.DSDMode); err != nil {
		s.logger.Error("mode switch failed", "dsd_mode", req.DSDMode, "err", err)
		writeError(w, http.StatusBadRequest, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status":   "ok",
		"dsd_mode": req.DSDMode,
	})
}

type inputModeRequest struct {
	InputMode string `json:"input_mode"`
}

func (s *Server) handleInputMode(w http.ResponseWriter, r *http.Request) {
	var req inputModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.SetInputMode(r.Context(), req.InputMode); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":     "ok",
		"input_mode": req.InputMode,
	})
}

type audioConfigRequest struct {
	BufferPreset string `json:"buffer_preset"`
	IOMode       string `json:"io_mode"`
}

func (s *Server) handleAudioConfig(w http.ResponseWriter, r *http.Request) {
	var req audioConfigRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.SetAudioConfig(r.Context(), req.BufferPreset, req.IOMode); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type volumeRequest struct {
	BitPerfectLock *bool `json:"bit_perfect_lock,omitempty"`
	Volume         *int  `json:"volume,omitempty"`
	Mute           *bool `json:"mute,omitempty"`
}

func (s *Server) handleVolume(w http.ResponseWriter, r *http.Request) {
	var req volumeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.SetVolumeControl(req.BitPerfectLock, req.Volume, req.Mute); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	vol, muted := s.svc.VolumeState()
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"volume": vol,
		"muted":  muted,
	})
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Release(r.Context()); err != nil {
		s.logger.Error("release failed", "err", err)
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "released"})
}

func (s *Server) handleHardwareRescan(w http.ResponseWriter, r *http.Request) {
	card, err := s.svc.RescanHardware(r.Context())
	if err != nil {
		s.logger.Warn("hardware rescan failed", "err", err)
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"dac":    card,
	})
}

type selectDACRequest struct {
	CardID string `json:"card_id"`
}

func (s *Server) handleHardwareSelect(w http.ResponseWriter, r *http.Request) {
	var req selectDACRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if req.CardID == "" {
		writeError(w, http.StatusBadRequest, errors.New("card_id is required"))
		return
	}

	card, err := s.svc.SelectDAC(r.Context(), req.CardID)
	if err != nil {
		s.logger.Warn("hardware select failed", "card_id", req.CardID, "err", err)
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"dac":    card,
	})
}

func (s *Server) handleResetXRun(w http.ResponseWriter, _ *http.Request) {
	s.svc.ResetXRun()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleResetScope(w http.ResponseWriter, _ *http.Request) {
	s.svc.ResetScopeStats()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type slimProtoServerRequest struct {
	Server string `json:"server"`
}

func (s *Server) handleSlimProtoServer(w http.ResponseWriter, r *http.Request) {
	var req slimProtoServerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	s.svc.SetSlimProtoServer(req.Server)
	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ok",
		"server": req.Server,
	})
}

func (s *Server) handleTestbenchStart(w http.ResponseWriter, r *http.Request) {
	var cfg player.TestbenchConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.StartTestbench(r.Context(), cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "running",
		"config": cfg,
	})
}

func (s *Server) handleTestbenchStop(w http.ResponseWriter, _ *http.Request) {
	s.svc.StopTestbench()
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

func (s *Server) handleTestbenchSweep(w http.ResponseWriter, r *http.Request) {
	results, err := s.svc.RunDACSweep(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"results": results,
	})
}

func (s *Server) handleApplianceConfig(w http.ResponseWriter, r *http.Request) {
	var patch control.ApplianceConfigPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.SetApplianceConfig(patch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleApplianceCommit(w http.ResponseWriter, _ *http.Request) {
	if err := s.svc.CommitStateToFlash(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "committed"})
}

type rootFSRequest struct {
	ReadOnly bool `json:"read_only"`
}

func (s *Server) handleApplianceRootFS(w http.ResponseWriter, r *http.Request) {
	var req rootFSRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	if err := s.svc.SetRootReadOnly(req.ReadOnly); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	mode := "rw"
	if req.ReadOnly {
		mode = "ro"
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ok",
		"mode":   mode,
	})
}
