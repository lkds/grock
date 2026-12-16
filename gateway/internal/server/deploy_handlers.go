package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

func (s *Server) handleDeploymentsList(w http.ResponseWriter, r *http.Request) {
	deps := s.deploy.List(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"deployments": deps,
		"presets":     listDeployPresets(),
		"gpus":        deployGPUOptions,
	})
}

func (s *Server) handleDeploymentCreate(w http.ResponseWriter, r *http.Request) {
	var req deployCreateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(req.PresetID) == "" {
		writeError(w, http.StatusBadRequest, "presetId is required")
		return
	}
	if strings.TrimSpace(req.GPUType) == "" {
		writeError(w, http.StatusBadRequest, "gpuType is required")
		return
	}
	dep, err := s.deploy.Create(r.Context(), req)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"deployment": dep})
}

func (s *Server) handleDeploymentGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	dep, err := s.deploy.Get(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": dep})
}

func (s *Server) handleDeploymentLogs(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	logs, err := s.deploy.ReadLogs(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) handleDeploymentStop(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "deployment id is required")
		return
	}
	dep, err := s.deploy.Stop(r.Context(), id)
	if err != nil {
		if errors.Is(err, errStudioNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": dep})
}
