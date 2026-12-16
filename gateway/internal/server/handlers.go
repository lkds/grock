package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

const kindSessionStatus = "session_status"

var (
	errSessionBusy        = errors.New("session is already running a turn")
	errPermissionNotFound = errors.New("permission request not found")
	errInvalidDecision    = errors.New("optionId is required unless cancelled")
)

type driverSummary struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	Available bool   `json:"available"`
}

type healthResponse struct {
	Status        string          `json:"status"`
	Version       string          `json:"version"`
	Time          time.Time       `json:"time"`
	StartedAt     time.Time       `json:"startedAt"`
	UptimeSeconds int64           `json:"uptimeSeconds"`
	Drivers       []driverSummary `json:"drivers"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	infos := s.registry.List()
	summaries := make([]driverSummary, 0, len(infos))
	for _, d := range infos {
		summaries = append(summaries, driverSummary{ID: d.ID, Name: d.Name, Protocol: d.Protocol, Available: d.Available})
	}
	now := time.Now().UTC()
	writeJSON(w, http.StatusOK, healthResponse{
		Status:        "ok",
		Version:       s.cfg.Version,
		Time:          now,
		StartedAt:     s.startedAt,
		UptimeSeconds: int64(now.Sub(s.startedAt).Seconds()),
		Drivers:       summaries,
	})
}

// handleAuthVerify is a public, side-effect-free probe used by the browser
// token unlock screen. It always answers 200 so checking a wrong token never
// produces a scary 401 in the console; the body carries the verdict.
func (s *Server) handleAuthVerify(w http.ResponseWriter, r *http.Request) {
	required := s.cfg.Token != ""
	ok := true
	if required {
		got := bearerToken(r)
		ok = subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) == 1
	}
	writeJSON(w, http.StatusOK, map[string]bool{"required": required, "ok": ok})
}

func (s *Server) handleDrivers(w http.ResponseWriter, r *http.Request) {
	infos := s.registry.List()
	if infos == nil {
		infos = []driver.DriverInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"drivers": infos})
}

func (s *Server) handleAPK(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.cfg.APKPath) == "" {
		writeError(w, http.StatusNotFound, "APK not configured")
		return
	}
	st, err := os.Stat(s.cfg.APKPath)
	if err != nil || st.IsDir() {
		writeError(w, http.StatusNotFound, "APK not found")
		return
	}
	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("Content-Disposition", `attachment; filename="grock-android.apk"`)
	http.ServeFile(w, r, s.cfg.APKPath)
}

type sessionConfig struct {
	Models            json.RawMessage `json:"models,omitempty"`
	Modes             json.RawMessage `json:"modes,omitempty"`
	ConfigOptions     json.RawMessage `json:"configOptions,omitempty"`
	AvailableCommands json.RawMessage `json:"availableCommands,omitempty"`
}

type sessionResponse struct {
	ID                     string                `json:"id"`
	DriverID               string                `json:"driverId"`
	NativeSessionID        string                `json:"nativeSessionId"`
	Cwd                    string                `json:"cwd"`
	Title                  string                `json:"title"`
	Status                 string                `json:"status"`
	Models                 json.RawMessage       `json:"models,omitempty"`
	Modes                  json.RawMessage       `json:"modes,omitempty"`
	ConfigOptions          json.RawMessage       `json:"configOptions,omitempty"`
	AvailableCommands      json.RawMessage       `json:"availableCommands,omitempty"`
	PendingPermissionCount int                   `json:"pendingPermissionCount"`
	PendingPermissions     []store.Permission    `json:"pendingPermissions"`
	QueuedMessages         []store.QueuedMessage `json:"queuedMessages"`
	QueuePaused            bool                  `json:"queuePaused"`
	LastSeq                uint64                `json:"lastSeq"`
	CreatedAt              time.Time             `json:"createdAt"`
	UpdatedAt              time.Time             `json:"updatedAt"`
}

func (s *Server) toSessionResponse(ctx context.Context, sess store.Session) sessionResponse {
	var cfg sessionConfig
	if len(sess.Config) > 0 {
		_ = json.Unmarshal(sess.Config, &cfg)
	}
	pending, err := s.store.CountPending(ctx, sess.ID)
	if err != nil {
		s.log.Printf("count pending for %s: %v", sess.ID, err)
	}
	commands := cfg.AvailableCommands
	if len(commands) == 0 {
		if drv, ok := s.registry.Get(sess.DriverID); ok {
			if provider, ok := drv.(driver.SessionCommandsProvider); ok {
				commands = provider.AvailableCommands(sess.NativeSessionID)
			}
		}
	}
	if len(commands) == 0 {
		commands = nil
	}
	configOptions := s.decorateConfigOptions(sess.DriverID, cfg.ConfigOptions)
	queued, qerr := s.store.ListQueuedMessages(ctx, sess.ID)
	if qerr != nil {
		s.log.Printf("list queued messages for %s: %v", sess.ID, qerr)
		queued = nil
	}
	if queued == nil {
		queued = []store.QueuedMessage{}
	}
	return sessionResponse{
		ID:                     sess.ID,
		DriverID:               sess.DriverID,
		NativeSessionID:        sess.NativeSessionID,
		Cwd:                    sess.Cwd,
		Title:                  sess.Title,
		Status:                 sess.Status,
		Models:                 cfg.Models,
		Modes:                  cfg.Modes,
		ConfigOptions:          configOptions,
		AvailableCommands:      commands,
		PendingPermissionCount: pending,
		PendingPermissions:     []store.Permission{},
		QueuedMessages:         queued,
		QueuePaused:            s.isQueuePaused(sess.ID),
		LastSeq:                sess.LastSeq,
		CreatedAt:              sess.CreatedAt,
		UpdatedAt:              sess.UpdatedAt,
	}
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListSessions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]sessionResponse, 0, len(sessions))
	for _, sess := range sessions {
		// The Companion lives in the same tables but must stay invisible to the
		// developer workbench, whose session list stays 100% untouched.
		if sess.ID == CompanionSessionID {
			continue
		}
		out = append(out, s.toSessionResponse(r.Context(), sess))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

type createSessionRequest struct {
	DriverID     string `json:"driverId"`
	Cwd          string `json:"cwd"`
	Title        string `json:"title"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	ThoughtLevel string `json:"thoughtLevel,omitempty"`
	Mode         string `json:"mode,omitempty"`
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.DriverID = strings.TrimSpace(req.DriverID)
	if req.DriverID == "" {
		writeError(w, http.StatusBadRequest, "driverId is required")
		return
	}
	drv, ok := s.registry.Get(req.DriverID)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown driverId %q", req.DriverID))
		return
	}
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = s.cfg.AllowedRoot
		if strings.TrimSpace(cwd) == "" {
			cwd = "/"
		}
	}
	resolved, err := filepath.Abs(filepath.Clean(cwd))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := driver.EnsureDir(resolved); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = defaultTitle(resolved)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	init, err := drv.NewSession(ctx, resolved, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "create session: "+err.Error())
		return
	}
	if init == nil || init.NativeSessionID == "" {
		writeError(w, http.StatusBadGateway, "driver returned an empty native session id")
		return
	}
	configOptions, err := applyConfigPresets(ctx, drv, init.NativeSessionID, init.ConfigOptions, req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "apply preset config: "+err.Error())
		return
	}
	cfgBytes, err := json.Marshal(sessionConfig{
		Models:        init.Models,
		Modes:         init.Modes,
		ConfigOptions: configOptions,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	sess := store.Session{
		ID:              newSessionID(),
		DriverID:        req.DriverID,
		NativeSessionID: init.NativeSessionID,
		Cwd:             resolved,
		Title:           title,
		Status:          store.StatusIdle,
		Config:          cfgBytes,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.CreateSession(r.Context(), sess); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.markNativeLoaded(sess.DriverID, sess.NativeSessionID)
	s.cacheNativeSessionID(sess.DriverID, sess.NativeSessionID, sess.ID)
	s.cacheDriverConfig(context.Background(), sess.DriverID, init.Models, init.Modes, configOptions)
	writeJSON(w, http.StatusCreated, s.toSessionResponse(r.Context(), sess))
}

// applyConfigPresets applies the optional model/thoughtLevel/mode fields from
// POST /api/sessions, returning the refreshed configOptions.
func applyConfigPresets(ctx context.Context, drv driver.AgentDriver, nativeSessionID string, current json.RawMessage, req createSessionRequest) (json.RawMessage, error) {
	options := current
	presets := []struct {
		id    string
		value string
	}{
		{"provider", strings.TrimSpace(req.Provider)},
		{"model", strings.TrimSpace(req.Model)},
		{"thought_level", strings.TrimSpace(req.ThoughtLevel)},
		{"mode", strings.TrimSpace(req.Mode)},
	}
	for _, preset := range presets {
		if preset.value == "" {
			continue
		}
		updated, err := drv.SetConfigOption(ctx, nativeSessionID, preset.id, preset.value)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", preset.id, preset.value, err)
		}
		if len(updated) > 0 {
			options = updated
		}
	}
	if len(options) == 0 {
		options = json.RawMessage(`[]`)
	}
	return options, nil
}

// handleUpdateSession renames a session (PATCH /api/sessions/{id}).
func (s *Server) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	var req struct {
		Title *string `json:"title"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Title == nil {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	title := strings.TrimSpace(*req.Title)
	if title == "" {
		writeError(w, http.StatusBadRequest, "title must not be empty")
		return
	}
	if utf8.RuneCountInString(title) > 200 {
		runes := []rune(title)
		title = string(runes[:200])
	}
	sess, err := s.store.UpdateSession(r.Context(), id, func(ss *store.Session) error {
		ss.Title = title
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Broadcast a lightweight event so other connected clients refresh their
	// drawer/title immediately.
	s.appendEvent(id, kindSessionStatus, mustJSON(map[string]string{"status": sess.Status, "title": title}))
	writeJSON(w, http.StatusOK, s.toSessionResponse(r.Context(), sess))
}

func defaultTitle(cwd string) string {
	base := filepath.Base(cwd)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "session"
	}
	return base
}

func newSessionID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("s_%d", time.Now().UnixNano())
	}
	return "s_" + hex.EncodeToString(buf[:])
}

type promptResponse struct {
	Accepted  bool   `json:"accepted"`
	SessionID string `json:"sessionId"`
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == CompanionSessionID {
		// The companion is created lazily so a direct prompt (deep link or
		// first-run client) works even before GET /api/companion.
		if _, _, err := s.ensureCompanionSession(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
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
	result, err := s.submitPrompt(r.Context(), id, input)
	if err != nil {
		writePromptError(w, err)
		return
	}
	if result.Queued {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"accepted":  true,
			"queued":    true,
			"sessionId": id,
			"item":      result.Item,
			"items":     result.Items,
			"paused":    result.Paused,
		})
		return
	}
	writeJSON(w, http.StatusAccepted, promptResponse{Accepted: true, SessionID: id})
}

func writePromptError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "session not found")
	case errors.Is(err, errSessionBusy):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func validatePrompt(input driver.PromptInput) error {
	if strings.TrimSpace(input.Text) == "" && len(input.Attachments) == 0 {
		return errors.New("prompt text or at least one attachment is required")
	}
	return nil
}

// startPrompt atomically flips the session to running and launches the turn.
// A user_msg event is persisted and broadcast before the driver turn starts so
// reconnecting/refreshed clients can render the complete user history.
func (s *Server) startPrompt(ctx context.Context, sessionID string, input driver.PromptInput) error {
	s.promptMu.Lock()
	if s.closing.Load() {
		s.promptMu.Unlock()
		return errors.New("server is shutting down")
	}
	s.promptWG.Add(1)
	s.promptMu.Unlock()

	if sessionID == CompanionSessionID {
		// A real message always wins: cancel any in-flight silent pulse and
		// stamp user activity/counters before the turn starts.
		s.companionUserPromptStarted()
	}

	sess, err := s.store.UpdateSession(ctx, sessionID, func(ss *store.Session) error {
		if ss.Status == store.StatusRunning || ss.Status == store.StatusWaitingPermission {
			return errSessionBusy
		}
		ss.Status = store.StatusRunning
		return nil
	})
	if err != nil {
		s.promptWG.Done()
		return err
	}
	attachments := input.Attachments
	if attachments == nil {
		attachments = []driver.Attachment{}
	}
	if _, err := s.appendEventValue(sessionID, kindUserMessage, mustJSON(map[string]any{
		"text":        input.Text,
		"attachments": attachments,
	})); err != nil {
		s.markSessionStatus(sessionID, store.StatusIdle, false)
		s.promptWG.Done()
		return fmt.Errorf("persist user message: %w", err)
	}
	s.appendEvent(sessionID, kindSessionStatus, mustJSON(map[string]string{"status": store.StatusRunning}))

	// The user_msg event above keeps the RAW text. The companion envelope
	// (time, brain snapshot, output rules) is built inside runDriverTurn once
	// the native session is final, so a rebuilt session still gets the full
	// context on its very first turn.
	go func() {
		defer s.promptWG.Done()
		s.runPrompt(context.Background(), sess, input)
	}()
	return nil
}

func (s *Server) runPrompt(ctx context.Context, sess store.Session, input driver.PromptInput) {
	s.runDriverTurn(ctx, sess, input, false)
}

// runSteer executes a native mid-turn steering prompt (AGY). The turn that was
// handed off returns driver.ErrTurnSteered and must not emit turn_done.
func (s *Server) runSteer(ctx context.Context, sess store.Session, input driver.PromptInput) {
	if sess.ID == CompanionSessionID {
		s.companionUserPromptStarted()
	}
	s.runDriverTurn(ctx, sess, input, true)
}

// runDriverTurn owns one driver turn plus the auto-drain completion hook.
// rawInput is the caller's original prompt; for the companion it is wrapped
// here, after the native session is final, so a freshly created/rebuilt
// session sees the full SOUL/USER/MEMORY/MOOD snapshot on its first turn.
func (s *Server) runDriverTurn(ctx context.Context, sess store.Session, rawInput driver.PromptInput, nativeSteer bool) {
	isCompanion := sess.ID == CompanionSessionID
	if isCompanion {
		updated, err := s.ensureCompanionDriverSession(ctx, sess)
		if err != nil {
			s.emitUnified(sess.ID, driver.Event(driver.KindError, map[string]string{"message": "companion session: " + err.Error()}))
			s.emitUnified(sess.ID, driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "error", "error": err.Error()}))
			return
		}
		sess = updated
	}
	drv, ok := s.registry.Get(sess.DriverID)
	if !ok {
		s.emitUnified(sess.ID, driver.Event(driver.KindError, map[string]string{"message": "driver no longer registered: " + sess.DriverID}))
		s.emitUnified(sess.ID, driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "error"}))
		return
	}
	// Gateway restart: the ACP process no longer has this native session in
	// memory, so explicitly reload it before the first prompt.
	if !s.isNativeLoaded(sess.DriverID, sess.NativeSessionID) {
		if _, lerr := s.reloadAndRestoreSession(ctx, drv, sess, ""); lerr != nil {
			if !isCompanion {
				s.emitUnified(sess.ID, driver.Event(driver.KindError, map[string]string{"message": "load session: " + lerr.Error()}))
				s.emitUnified(sess.ID, driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "error", "error": lerr.Error()}))
				return
			}
			// Interactive companion chat must never get stuck when the native
			// session is gone from disk. Rebuild it transparently and continue.
			rebuilt, rerr := s.resetCompanionNativeSession(ctx, sess)
			if rerr != nil {
				msg := "load session: " + lerr.Error() + "; rebuild companion session: " + rerr.Error()
				s.emitUnified(sess.ID, driver.Event(driver.KindError, map[string]string{"message": msg}))
				s.emitUnified(sess.ID, driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "error", "error": msg}))
				return
			}
			sess = rebuilt
		}
	}

	input := rawInput
	if isCompanion {
		input = s.wrapCompanionUserInput(sess, rawInput)
		s.markCompanionContextSeeded(sess.NativeSessionID)
	}

	var done, emitted, errorSent atomic.Bool
	innerEmit := func(ev driver.UnifiedEvent) {
		emitted.Store(true)
		if ev.Kind == driver.KindTurnDone {
			done.Store(true)
		}
		if ev.Kind == driver.KindError {
			errorSent.Store(true)
		}
		s.emitUnified(sess.ID, ev)
	}

	// Interactive companion turns strip the hidden control tag from streamed
	// deltas, and keep tool/thought chatter out of the UI unless the user
	// explicitly enabled showInternals.
	var filter *companionStreamFilter
	hideInternals := false
	if isCompanion {
		filter = newCompanionStreamFilter()
		if profile, err := s.loadCompanionProfile(); err == nil {
			hideInternals = !profile.ShowInternals
		}
	}
	emit := func(ev driver.UnifiedEvent) {
		if isCompanion {
			if hideInternals {
				switch ev.Kind {
				case driver.KindThoughtDelta, driver.KindToolCall, driver.KindToolUpdate, driver.KindPlan:
					return
				}
			}
			switch ev.Kind {
			case driver.KindTextDelta:
				var payload struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &payload) != nil || payload.Text == "" {
					return
				}
				safe := filter.Feed(payload.Text)
				if safe == "" {
					return
				}
				ev = driver.Event(driver.KindTextDelta, map[string]string{"text": safe})
			case driver.KindTurnDone:
				if tail := filter.Flush(); tail != "" {
					innerEmit(driver.Event(driver.KindTextDelta, map[string]string{"text": tail}))
				}
				s.applyCompanionTurnResult(filter.Raw())
			}
		}
		innerEmit(ev)
	}

	var err error
	if nativeSteer {
		steerer, ok := drv.(driver.SteerableDriver)
		if ok && steerer.SupportsSteer() {
			err = steerer.Steer(ctx, sess.NativeSessionID, sess.Cwd, input, emit)
		} else {
			err = driver.ErrSteerUnsupported
		}
		if errors.Is(err, driver.ErrNoActiveTurn) {
			// Race: the active turn finished in the microseconds before Steer
			// took the lock. user_msg was already persisted (steered:true), so
			// run the input as a normal prompt without duplicating it.
			err = drv.Prompt(ctx, sess.NativeSessionID, sess.Cwd, input, emit)
		}
	} else {
		err = drv.Prompt(ctx, sess.NativeSessionID, sess.Cwd, input, emit)
	}

	if err != nil && !done.Load() && !emitted.Load() && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, driver.ErrTurnSteered) && !errors.Is(err, driver.ErrSteerUnsupported) {
		// A lazy driver (e.g. after an agent process restart) may have dropped
		// the in-memory session; reload once and retry the turn. We only retry
		// when no events were emitted, so nothing is duplicated.
		if _, lerr := s.reloadAndRestoreSession(ctx, drv, sess, ""); lerr == nil {
			err = drv.Prompt(ctx, sess.NativeSessionID, sess.Cwd, input, emit)
		} else if isCompanion {
			// The native session is unrecoverable (gone on disk). Rebuild a
			// fresh companion session so interactive chat self-heals too, and
			// re-wrap from the raw input so the new session still seeds the
			// full companion context on this very first turn.
			if rebuilt, rerr := s.resetCompanionNativeSession(ctx, sess); rerr == nil {
				sess = rebuilt
				input = s.wrapCompanionUserInput(sess, rawInput)
				s.markCompanionContextSeeded(sess.NativeSessionID)
				err = drv.Prompt(ctx, sess.NativeSessionID, sess.Cwd, input, emit)
			}
		}
	}

	if errors.Is(err, driver.ErrTurnSteered) {
		// Turn ownership was handed to the steering goroutine. Do NOT emit
		// turn_done, mark idle, or consume the next queued item.
		return
	}

	if err != nil && !done.Load() {
		// Exactly one KindError reaches clients even if the driver already
		// emitted its own error before returning.
		if !errorSent.Load() {
			s.emitUnified(sess.ID, driver.Event(driver.KindError, map[string]string{"message": err.Error()}))
		}
		s.emitUnified(sess.ID, driver.Event(driver.KindTurnDone, map[string]any{
			"stopReason": "error",
			"error":      err.Error(),
		}))
	}

	s.onTurnFinished(sess)
}

type permissionRequestPayload struct {
	ReqID     string          `json:"reqId"`
	RPCID     json.RawMessage `json:"rpcId"`
	SessionID string          `json:"sessionId"`
	ToolCall  json.RawMessage `json:"toolCall,omitempty"`
	Options   json.RawMessage `json:"options,omitempty"`
}

type cancelResponse struct {
	Cancelled bool   `json:"cancelled"`
	SessionID string `json:"sessionId"`
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	drv, ok := s.registry.Get(sess.DriverID)
	if !ok {
		writeError(w, http.StatusBadGateway, "driver no longer registered")
		return
	}
	s.noteUserCancel(id)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := drv.Cancel(ctx, sess.NativeSessionID); err != nil {
		writeError(w, http.StatusBadGateway, "cancel: "+err.Error())
		return
	}
	s.pauseQueueIfNotEmpty(id)
	writeJSON(w, http.StatusAccepted, cancelResponse{Cancelled: true, SessionID: id})
}

type configRequest struct {
	ConfigID string `json:"configId"`
	Value    string `json:"value"`
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	var req configRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.ConfigID) == "" {
		writeError(w, http.StatusBadRequest, "configId is required")
		return
	}
	drv, ok := s.registry.Get(sess.DriverID)
	if !ok {
		writeError(w, http.StatusBadGateway, "driver no longer registered")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	// Gateway restart: the driver process no longer has this native session.
	// Reload it first, exactly like runPrompt, otherwise agy/codex answer
	// "driver: session not found" after a restart.
	if !s.isNativeLoaded(sess.DriverID, sess.NativeSessionID) {
		if _, err := s.reloadAndRestoreSession(ctx, drv, sess, req.ConfigID); err != nil {
			writeError(w, http.StatusBadGateway, "load session: "+err.Error())
			return
		}
	}
	options, err := drv.SetConfigOption(ctx, sess.NativeSessionID, req.ConfigID, req.Value)
	if err != nil && isSessionNotFoundError(err) {
		// The agent process may have restarted between sessions; reload once
		// and retry the same option change.
		if _, lerr := s.reloadAndRestoreSession(ctx, drv, sess, req.ConfigID); lerr != nil {
			writeError(w, http.StatusBadGateway, "load session: "+lerr.Error())
			return
		}
		options, err = drv.SetConfigOption(ctx, sess.NativeSessionID, req.ConfigID, req.Value)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "set config: "+err.Error())
		return
	}
	if len(options) == 0 {
		options = json.RawMessage(`[]`)
	}
	if _, err := s.store.UpdateSession(r.Context(), id, func(ss *store.Session) error {
		var cfg sessionConfig
		if len(ss.Config) > 0 {
			_ = json.Unmarshal(ss.Config, &cfg)
		}
		cfg.ConfigOptions = options
		raw, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		ss.Config = raw
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.cacheDriverConfig(context.Background(), sess.DriverID, nil, nil, options)
	writeJSON(w, http.StatusOK, map[string]any{
		"configId":      req.ConfigID,
		"value":         req.Value,
		"configOptions": options,
	})
}

type decideRequest struct {
	OptionID  string `json:"optionId"`
	Cancelled bool   `json:"cancelled"`
	Cancel    bool   `json:"cancel,omitempty"`
}

func (s *Server) handlePermissionDecide(w http.ResponseWriter, r *http.Request) {
	reqID := r.PathValue("reqId")
	var req decideRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cancelled := req.Cancelled || req.Cancel
	perm, idempotent, err := s.decidePermission(r.Context(), reqID, req.OptionID, cancelled)
	if err != nil {
		writeDecisionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reqId":      perm.ReqID,
		"status":     perm.Status,
		"decision":   perm.Decision,
		"idempotent": idempotent,
	})
}

func writeDecisionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errPermissionNotFound), errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errInvalidDecision):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, driver.ErrPermissionNotFound):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusBadGateway, err.Error())
	}
}
