package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// handleGetCompanion returns the profile, full session view and recent pulse
// trace. It also seeds the brain dir + companion_main session on first use.
func (s *Server) handleGetCompanion(w http.ResponseWriter, r *http.Request) {
	sess, profile, err := s.ensureCompanionSession(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile":  profile,
		"session":  s.toSessionResponse(r.Context(), sess),
		"pulseLog": s.readCompanionPulseLog(20),
	})
}

type companionProfileUpdate struct {
	Name             *string `json:"name"`
	AvatarText       *string `json:"avatarText"`
	AvatarAccent     *string `json:"avatarAccent"`
	Preset           *string `json:"preset"`
	ApplyPreset      bool    `json:"applyPreset"`
	DriverID         *string `json:"driverId"`
	ProactiveEnabled *bool   `json:"proactiveEnabled"`
	ShowInternals    *bool   `json:"showInternals"`
	MaxDailyPulses   *int    `json:"maxDailyPulses"`
}

// handlePutCompanionProfile updates the editable profile fields and optionally
// rewrites SOUL.md when the caller asks to apply a preset.
func (s *Server) handlePutCompanionProfile(w http.ResponseWriter, r *http.Request) {
	var req companionProfileUpdate
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.AvatarAccent != nil && !validCompanionAccent(*req.AvatarAccent) {
		writeError(w, http.StatusBadRequest, "avatarAccent must be one of amber, emerald, violet, sky, rose")
		return
	}
	if req.Preset != nil && !validCompanionPreset(*req.Preset) {
		writeError(w, http.StatusBadRequest, "preset must be one of friend, butler, curious, custom")
		return
	}
	if req.DriverID != nil {
		id := strings.TrimSpace(*req.DriverID)
		if id == "" {
			writeError(w, http.StatusBadRequest, "driverId must not be empty")
			return
		}
		if _, ok := s.registry.Get(id); !ok {
			writeError(w, http.StatusBadRequest, "unknown driverId "+id)
			return
		}
	}

	prev, _ := s.loadCompanionProfile()
	profile, err := s.mutateCompanionProfile(func(p *CompanionProfile) error {
		if req.Name != nil {
			if strings.TrimSpace(*req.Name) == "" {
				return errors.New("name must not be empty")
			}
			p.Name = strings.TrimSpace(*req.Name)
		}
		if req.AvatarText != nil && strings.TrimSpace(*req.AvatarText) != "" {
			p.AvatarText = strings.TrimSpace(*req.AvatarText)
		}
		if req.AvatarAccent != nil {
			p.AvatarAccent = *req.AvatarAccent
		}
		if req.Preset != nil {
			p.Preset = *req.Preset
		}
		if req.DriverID != nil {
			p.DriverID = strings.TrimSpace(*req.DriverID)
		}
		if req.ProactiveEnabled != nil {
			p.ProactiveEnabled = *req.ProactiveEnabled
		}
		if req.ShowInternals != nil {
			p.ShowInternals = *req.ShowInternals
		}
		if req.MaxDailyPulses != nil {
			v := *req.MaxDailyPulses
			if v < 1 {
				v = 1
			}
			if v > 48 {
				v = 48
			}
			p.MaxDailyPulses = v
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.ApplyPreset && req.Preset != nil && profile.Preset != "custom" {
		if _, ok, werr := s.writeCompanionMind("soul", presetSoul(profile.Preset)); werr == nil && ok {
			// SOUL.md now reflects the chosen preset.
		}
	}

	// Any profile/preset change must be re-injected into the next native turn.
	s.invalidateCompanionContext()

	// Keep the companion session title and driver in sync with the profile.
	if _, gerr := s.store.GetSession(r.Context(), CompanionSessionID); gerr == nil {
		if _, uerr := s.store.UpdateSession(r.Context(), CompanionSessionID, func(ss *store.Session) error {
			if profile.Name != prev.Name {
				ss.Title = profile.Name
			}
			if profile.DriverID != prev.DriverID {
				ss.DriverID = profile.DriverID
				ss.NativeSessionID = ""
				ss.Status = store.StatusIdle
			}
			return nil
		}); uerr != nil {
			s.log.Printf("companion: sync session after profile update: %v", uerr)
		} else if profile.DriverID != prev.DriverID {
			s.appendEvent(CompanionSessionID, kindSessionStatus, mustJSON(map[string]string{"status": store.StatusIdle}))
		}
	}

	s.broadcastCompanionUpdate(profile)
	writeJSON(w, http.StatusOK, map[string]any{"profile": profile})
}

// handleGetCompanionMemory returns all six living mind files.
func (s *Server) handleGetCompanionMemory(w http.ResponseWriter, r *http.Request) {
	files := make([]CompanionMindFile, 0, len(companionMindMetaOrder))
	resp := map[string]any{}
	for _, meta := range companionMindMetaOrder {
		file, ok, err := s.readCompanionMind(meta.Key)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			continue
		}
		files = append(files, file)
		resp[meta.Key] = file
	}
	resp["files"] = files
	writeJSON(w, http.StatusOK, resp)
}

// handlePutCompanionMemory saves one edited mind file.
func (s *Server) handlePutCompanionMemory(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var req struct {
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	file, ok, err := s.writeCompanionMind(key, req.Content)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "unknown memory key")
		return
	}
	// The edited mind file must reach the model on the next turn.
	s.invalidateCompanionContext()
	writeJSON(w, http.StatusOK, map[string]any{"file": file})
}

// handleCompanionResetContext starts a fresh native conversation while keeping
// every chat event and mind file intact. This is the escape hatch when old
// in-context replies make the model imitate its own previous tone.
func (s *Server) handleCompanionResetContext(w http.ResponseWriter, r *http.Request) {
	if _, _, err := s.ensureCompanionSession(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := s.store.UpdateSession(r.Context(), CompanionSessionID, func(ss *store.Session) error {
		ss.NativeSessionID = ""
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.invalidateCompanionContext()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reset": true})
}

// handleCompanionRead clears the unread badge.
func (s *Server) handleCompanionRead(w http.ResponseWriter, r *http.Request) {
	_, err := s.mutateCompanionProfile(func(p *CompanionProfile) error {
		p.UnreadCount = 0
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unreadCount": 0})
}

// handleCompanionPulse triggers a manual autonomous pulse. Async by default;
// ?sync=1 (or ?wait=1) runs it inline and returns the outcome for tests.
func (s *Server) handleCompanionPulse(w http.ResponseWriter, r *http.Request) {
	if _, _, err := s.ensureCompanionSession(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if isTruthy(r.URL.Query().Get("sync")) || isTruthy(r.URL.Query().Get("wait")) {
		outcome, message, profile, err := s.runCompanionPulse(r.Context(), "manual")
		if err != nil && outcome == "error" {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"outcome": outcome,
			"message": message,
			"profile": profile,
		})
		return
	}
	s.launchTracked(func() {
		_, _, _, _ = s.runCompanionPulse(context.Background(), "manual")
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"triggered": true})
}

// handleCompanionChat is a convenience entry point equivalent to
// POST /api/sessions/companion_main/prompt.
func (s *Server) handleCompanionChat(w http.ResponseWriter, r *http.Request) {
	if _, _, err := s.ensureCompanionSession(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var input driver.PromptInput
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validatePrompt(input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	result, err := s.submitPrompt(r.Context(), CompanionSessionID, input)
	if err != nil {
		writePromptError(w, err)
		return
	}
	if result.Queued {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"accepted":  true,
			"queued":    true,
			"sessionId": CompanionSessionID,
			"item":      result.Item,
			"items":     result.Items,
			"paused":    result.Paused,
		})
		return
	}
	writeJSON(w, http.StatusAccepted, promptResponse{Accepted: true, SessionID: CompanionSessionID})
}
