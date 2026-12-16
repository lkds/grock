package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

const driverConfigCachePrefix = "driver_config_cache:"

type driverConfigCacheEntry struct {
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
	Models        json.RawMessage `json:"models,omitempty"`
	Modes         json.RawMessage `json:"modes,omitempty"`
}

// hasConfigContent treats null and empty []/{} as absent.
func hasConfigContent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" || trimmed == "{}" {
		return false
	}
	if trimmed[0] == '[' {
		var arr []json.RawMessage
		return json.Unmarshal(raw, &arr) == nil && len(arr) > 0
	}
	if trimmed[0] == '{' {
		var obj map[string]json.RawMessage
		return json.Unmarshal(raw, &obj) == nil && len(obj) > 0
	}
	return true
}

func mergeConfigEntry(dst *driverConfigCacheEntry, models, modes, options json.RawMessage) bool {
	changed := false
	if hasConfigContent(models) {
		dst.Models = append(json.RawMessage(nil), models...)
		changed = true
	}
	if hasConfigContent(modes) {
		dst.Modes = append(json.RawMessage(nil), modes...)
		changed = true
	}
	if hasConfigContent(options) {
		dst.ConfigOptions = append(json.RawMessage(nil), options...)
		changed = true
	}
	return changed
}

// cacheDriverConfig merges freshly observed driver config into kv_settings so
// a later cold start can offer models before any session exists.
func (s *Server) cacheDriverConfig(ctx context.Context, driverID string, models, modes, options json.RawMessage) {
	driverID = strings.TrimSpace(driverID)
	if driverID == "" {
		return
	}
	key := driverConfigCachePrefix + driverID
	var entry driverConfigCacheEntry
	if raw, err := s.store.GetSetting(ctx, key); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &entry)
	}
	if !mergeConfigEntry(&entry, models, modes, options) {
		return
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if err := s.store.SetSetting(ctx, key, string(data)); err != nil {
		s.log.Printf("cache driver config %s: %v", driverID, err)
	}
}

func (s *Server) loadDriverConfigCache(ctx context.Context, driverID string) (driverConfigCacheEntry, bool) {
	raw, err := s.store.GetSetting(ctx, driverConfigCachePrefix+driverID)
	if err != nil || strings.TrimSpace(raw) == "" {
		return driverConfigCacheEntry{}, false
	}
	var entry driverConfigCacheEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil || (!hasConfigContent(entry.ConfigOptions) && !hasConfigContent(entry.Models) && !hasConfigContent(entry.Modes)) {
		// Accept a bare configOptions array too, which makes manual kv
		// seeding and older cache writers forward-compatible.
		var arr []json.RawMessage
		if json.Unmarshal([]byte(raw), &arr) == nil && len(arr) > 0 {
			entry = driverConfigCacheEntry{ConfigOptions: json.RawMessage(raw)}
		}
	}
	if !hasConfigContent(entry.ConfigOptions) && !hasConfigContent(entry.Models) && !hasConfigContent(entry.Modes) {
		return driverConfigCacheEntry{}, false
	}
	return entry, true
}

// latestSessionConfig scans sessions newest-first for the first stored,
// non-empty config from the requested driver.
func (s *Server) latestSessionConfig(ctx context.Context, driverID string) (driverConfigCacheEntry, bool) {
	sessions, err := s.store.ListSessions(ctx)
	if err != nil {
		return driverConfigCacheEntry{}, false
	}
	for _, sess := range sessions {
		if sess.DriverID != driverID || len(sess.Config) == 0 {
			continue
		}
		var cfg sessionConfig
		if err := json.Unmarshal(sess.Config, &cfg); err != nil {
			continue
		}
		var entry driverConfigCacheEntry
		if mergeConfigEntry(&entry, cfg.Models, cfg.Modes, cfg.ConfigOptions) {
			return entry, true
		}
	}
	return driverConfigCacheEntry{}, false
}

func configResponse(driverID, source string, entry driverConfigCacheEntry) map[string]any {
	resp := map[string]any{
		"driverId":      driverID,
		"configOptions": json.RawMessage(`[]`),
		"source":        source,
	}
	if hasConfigContent(entry.ConfigOptions) {
		resp["configOptions"] = entry.ConfigOptions
	}
	if hasConfigContent(entry.Models) {
		resp["models"] = entry.Models
	}
	if hasConfigContent(entry.Modes) {
		resp["modes"] = entry.Modes
	}
	return resp
}

// handleDriverConfigOptions implements GET /api/drivers/{id}/config-options.
func (s *Server) handleDriverConfigOptions(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	drv, ok := s.registry.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "driver not found")
		return
	}
	probe := isTruthy(r.URL.Query().Get("probe"))
	refresh := isTruthy(r.URL.Query().Get("refresh")) || probe
	providerParam := strings.TrimSpace(r.URL.Query().Get("provider"))
	ctx := r.Context()

	if dyn, ok := drv.(driver.DynamicConfigProvider); ok {
		options, err := dyn.ConfigOptionsFor(ctx, driver.ConfigOptionsQuery{
			Provider: providerParam,
			Refresh:  refresh,
		})
		if err != nil {
			writeError(w, http.StatusBadGateway, "default config: "+err.Error())
			return
		}
		if !hasConfigContent(options) {
			options = json.RawMessage(`[]`)
		}
		options = s.decorateConfigOptions(id, options)
		if providerParam == "" {
			s.cacheDriverConfig(context.Background(), id, nil, nil, options)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"driverId":      id,
			"configOptions": options,
			"source":        "live",
		})
		return
	}

	if provider, ok := drv.(driver.DefaultConfigProvider); ok {
		options, err := provider.DefaultConfigOptions(ctx)
		if err != nil {
			writeError(w, http.StatusBadGateway, "default config: "+err.Error())
			return
		}
		if !hasConfigContent(options) {
			options = json.RawMessage(`[]`)
		}
		options = s.decorateConfigOptions(id, options)
		s.cacheDriverConfig(context.Background(), id, nil, nil, options)
		writeJSON(w, http.StatusOK, map[string]any{
			"driverId":      id,
			"configOptions": options,
			"source":        "live",
		})
		return
	}

	if entry, ok := s.loadDriverConfigCache(ctx, id); ok {
		writeJSON(w, http.StatusOK, configResponse(id, "cache", s.decorateDriverConfigEntry(id, entry)))
		return
	}
	if entry, ok := s.latestSessionConfig(ctx, id); ok {
		entry = s.decorateDriverConfigEntry(id, entry)
		s.cacheDriverConfig(context.Background(), id, entry.Models, entry.Modes, entry.ConfigOptions)
		writeJSON(w, http.StatusOK, configResponse(id, "cache", entry))
		return
	}
	if probe {
		entry, ok := s.probeDriverConfig(ctx, id, drv)
		if ok {
			entry = s.decorateDriverConfigEntry(id, entry)
			s.cacheDriverConfig(context.Background(), id, entry.Models, entry.Modes, entry.ConfigOptions)
			writeJSON(w, http.StatusOK, configResponse(id, "probe", entry))
			return
		}
	}
	writeJSON(w, http.StatusOK, configResponse(id, "none", driverConfigCacheEntry{}))
}

// decorateConfigOptions lets drivers inject gateway-only virtual choices
// (such as AGY's YOLO mode) into cached or historical payloads.
func (s *Server) decorateConfigOptions(driverID string, raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return raw
	}
	out := raw
	if drv, ok := s.registry.Get(driverID); ok {
		if decorator, ok := drv.(driver.ConfigDecorator); ok {
			if decorated := decorator.DecorateConfigOptions(raw); len(decorated) > 0 {
				out = decorated
			}
		}
	}
	// Mode switching is intentionally not part of the user-facing config
	// surface: every driver now defaults to YOLO/full-auto. Strip the group
	// here so cached, historical and live payloads all agree.
	return stripModeConfigOption(out)
}

// stripModeConfigOption removes any config option whose id or category is
// "mode" (case-insensitive). Driver SetConfigOption remains callable for
// compatibility/tests; only the advertised UI/API surface is filtered.
func stripModeConfigOption(raw json.RawMessage) json.RawMessage {
	items, ok := decodeConfigOptionObjects(raw)
	if !ok {
		return raw
	}
	filtered := make([]map[string]any, 0, len(items))
	changed := false
	for _, item := range items {
		id, _ := item["id"].(string)
		category, _ := item["category"].(string)
		if strings.EqualFold(strings.TrimSpace(id), "mode") || strings.EqualFold(strings.TrimSpace(category), "mode") {
			changed = true
			continue
		}
		filtered = append(filtered, item)
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return raw
	}
	return out
}

func decodeConfigOptionObjects(raw json.RawMessage) ([]map[string]any, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false
	}
	return items, true
}

func (s *Server) decorateDriverConfigEntry(driverID string, entry driverConfigCacheEntry) driverConfigCacheEntry {
	if out := s.decorateConfigOptions(driverID, entry.ConfigOptions); len(out) > 0 {
		entry.ConfigOptions = out
	}
	return entry
}

// probeDriverConfig asks the agent for config options without creating a Grock
// session. It prefers loading the most recent native session read-only.
func (s *Server) probeDriverConfig(ctx context.Context, driverID string, drv driver.AgentDriver) (driverConfigCacheEntry, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if lister, ok := drv.(driver.NativeSessionLister); ok {
		list, err := lister.ListNativeSessions(probeCtx)
		if err != nil {
			s.log.Printf("probe driver %s native sessions: %v", driverID, err)
		}
		if len(list) > 0 {
			latest := list[0]
			cwd := strings.TrimSpace(latest.Cwd)
			if cwd == "" {
				cwd = s.cfg.AllowedRoot
				if strings.TrimSpace(cwd) == "" {
					cwd = "/"
				}
			}
			if resolved, err := filepath.Abs(filepath.Clean(cwd)); err == nil {
				if init, lerr := drv.LoadSession(probeCtx, latest.NativeSessionID, resolved); lerr == nil && init != nil {
					var entry driverConfigCacheEntry
					if mergeConfigEntry(&entry, init.Models, init.Modes, init.ConfigOptions) {
						s.markNativeLoaded(driverID, init.NativeSessionID)
						return entry, true
					}
				} else if lerr != nil {
					s.log.Printf("probe driver %s load native session: %v", driverID, lerr)
				}
			}
		}
	}
	// Last resort: create a throwaway native session purely to read its
	// configOptions. No Grock session row is written for it.
	probeCwd := strings.TrimSpace(s.cfg.AllowedRoot)
	if probeCwd == "" {
		probeCwd = "/"
	}
	init, err := drv.NewSession(probeCtx, probeCwd, nil)
	if err != nil || init == nil {
		if err != nil {
			s.log.Printf("probe driver %s new session: %v", driverID, err)
		}
		return driverConfigCacheEntry{}, false
	}
	var entry driverConfigCacheEntry
	ok := mergeConfigEntry(&entry, init.Models, init.Modes, init.ConfigOptions)
	// The probe session was created only to read configOptions. Drivers with
	// native session storage (Qoder) would otherwise accumulate empty
	// conversations, so clean it up best-effort.
	if deleter, okDelete := drv.(driver.NativeSessionDeleter); okDelete && init.NativeSessionID != "" {
		if derr := deleter.DeleteNativeSession(probeCtx, init.NativeSessionID); derr != nil {
			s.log.Printf("probe driver %s delete temp session: %v", driverID, derr)
		}
	}
	if !ok {
		return driverConfigCacheEntry{}, false
	}
	return entry, true
}

// refreshSessionConfig persists the latest driver config after a LoadSession.
func (s *Server) refreshSessionConfig(ctx context.Context, sessionID string, init *driver.SessionInitResult) {
	if init == nil {
		return
	}
	if !hasConfigContent(init.ConfigOptions) && !hasConfigContent(init.Models) && !hasConfigContent(init.Modes) {
		return
	}
	sess, err := s.store.UpdateSession(ctx, sessionID, func(ss *store.Session) error {
		var cfg sessionConfig
		if len(ss.Config) > 0 {
			_ = json.Unmarshal(ss.Config, &cfg)
		}
		if hasConfigContent(init.Models) {
			cfg.Models = init.Models
		}
		if hasConfigContent(init.Modes) {
			cfg.Modes = init.Modes
		}
		if hasConfigContent(init.ConfigOptions) {
			cfg.ConfigOptions = init.ConfigOptions
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		ss.Config = raw
		return nil
	})
	if err != nil {
		s.log.Printf("refresh session config %s: %v", sessionID, err)
		return
	}
	s.cacheDriverConfig(ctx, sess.DriverID, init.Models, init.Modes, init.ConfigOptions)
}

// configOptionEntry is one element of an ACP configOptions array as persisted
// in a session's Config JSON or returned by LoadSession.
type configOptionEntry struct {
	ID           string `json:"id"`
	CurrentValue string `json:"currentValue"`
}

// parseConfigOptionEntries decodes a configOptions payload into ordered
// (id, value) pairs. Null/empty payloads and non-array JSON yield nil.
func parseConfigOptionEntries(raw json.RawMessage) []configOptionEntry {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil
	}
	var arr []configOptionEntry
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil
	}
	return arr
}

// configOptionValueMap indexes configOptions by lower-cased id for
// case-insensitive presence/equality checks.
func configOptionValueMap(raw json.RawMessage) map[string]string {
	out := make(map[string]string)
	for _, entry := range parseConfigOptionEntries(raw) {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		out[strings.ToLower(id)] = entry.CurrentValue
	}
	return out
}

// orderedConfigOptionIDs sorts saved options into the deterministic replay
// order: provider -> model -> thought/reason -> mode -> remaining ids alphabetically.
func orderedConfigOptionIDs(entries []configOptionEntry) []configOptionEntry {
	seen := make(map[string]bool, len(entries))
	var provider, model, thought, mode, rest []configOptionEntry
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if seen[key] {
			continue
		}
		seen[key] = true
		entry.ID = id
		switch {
		case key == "provider" || key == "model_provider":
			provider = append(provider, entry)
		case key == "model":
			model = append(model, entry)
		case strings.Contains(key, "thought") || strings.Contains(key, "reason"):
			thought = append(thought, entry)
		case key == "mode":
			mode = append(mode, entry)
		default:
			rest = append(rest, entry)
		}
	}
	sort.Slice(rest, func(i, j int) bool {
		return strings.ToLower(rest[i].ID) < strings.ToLower(rest[j].ID)
	})
	out := make([]configOptionEntry, 0, len(entries))
	out = append(out, provider...)
	out = append(out, model...)
	out = append(out, thought...)
	out = append(out, mode...)
	out = append(out, rest...)
	return out
}

// savedSessionConfigOptions returns the persisted configOptions for a session
// record, tolerating an empty/invalid Config blob.
func savedSessionConfigOptions(sess store.Session) json.RawMessage {
	if len(sess.Config) == 0 {
		return nil
	}
	var cfg sessionConfig
	if err := json.Unmarshal(sess.Config, &cfg); err != nil {
		return nil
	}
	return cfg.ConfigOptions
}

// reloadAndRestoreSession reloads the native session and then replays the
// user's persisted configOptions so a driver's LoadSession defaults can never
// silently overwrite saved choices. skipConfigID lets handleConfig restore
// every other option before applying the user's newly requested one.
func (s *Server) reloadAndRestoreSession(ctx context.Context, drv driver.AgentDriver, sess store.Session, skipConfigID string) (*driver.SessionInitResult, error) {
	latest, err := s.store.GetSession(ctx, sess.ID)
	if err != nil {
		latest = sess
	}
	desired := parseConfigOptionEntries(savedSessionConfigOptions(latest))

	init, err := drv.LoadSession(ctx, sess.NativeSessionID, sess.Cwd)
	if err != nil {
		return nil, err
	}
	if init == nil {
		init = &driver.SessionInitResult{NativeSessionID: sess.NativeSessionID}
	}
	s.markNativeLoaded(sess.DriverID, sess.NativeSessionID)

	s.restoreSessionConfigOptions(ctx, drv, sess.NativeSessionID, init, desired, skipConfigID)
	s.refreshSessionConfig(ctx, sess.ID, init)
	return init, nil
}

// restoreSessionConfigOptions replays mismatched options onto a freshly loaded
// native session, updating init.ConfigOptions as the driver reports changes.
func (s *Server) restoreSessionConfigOptions(ctx context.Context, drv driver.AgentDriver, nativeSessionID string, init *driver.SessionInitResult, desired []configOptionEntry, skipConfigID string) {
	if init == nil || len(desired) == 0 {
		return
	}
	// When the loaded configOptions payload is present but empty, treat it as
	// "unknown" and attempt every desired option. A non-empty payload acts as
	// the allow-list of options this driver still exposes.
	loaded := configOptionValueMap(init.ConfigOptions)
	restrictToLoaded := hasConfigContent(init.ConfigOptions)
	skip := strings.ToLower(strings.TrimSpace(skipConfigID))

	for _, entry := range orderedConfigOptionIDs(desired) {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if skip != "" && strings.EqualFold(id, skip) {
			continue
		}
		want := strings.TrimSpace(entry.CurrentValue)
		if want == "" {
			continue
		}
		// Never replay a saved 'mode' value: legacy DB rows may still carry
		// mode=default/ask from before YOLO became the default and must not be
		// allowed to downgrade a freshly loaded session.
		if strings.EqualFold(strings.TrimSpace(id), "mode") {
			continue
		}
		key := strings.ToLower(id)
		if restrictToLoaded {
			if _, ok := loaded[key]; !ok {
				continue
			}
		}
		if cur, ok := loaded[key]; ok && strings.EqualFold(strings.TrimSpace(cur), want) {
			continue
		}
		updated, serr := drv.SetConfigOption(ctx, nativeSessionID, id, want)
		if serr != nil {
			s.log.Printf("restore config %s=%q for %s: %v", id, want, nativeSessionID, serr)
			continue
		}
		if hasConfigContent(updated) {
			init.ConfigOptions = updated
			loaded = configOptionValueMap(updated)
		}
	}
}

func isSessionNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrSessionNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session not found") || strings.Contains(msg, "unknown session")
}

type nativeSessionItem struct {
	NativeSessionID   string `json:"nativeSessionId"`
	Cwd               string `json:"cwd"`
	Title             string `json:"title"`
	UpdatedAt         string `json:"updatedAt,omitempty"`
	ImportedSessionID string `json:"importedSessionId,omitempty"`
}

// handleDriverNativeSessions implements GET /api/drivers/{id}/native-sessions.
func (s *Server) handleDriverNativeSessions(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	drv, ok := s.registry.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "driver not found")
		return
	}
	lister, supported := drv.(driver.NativeSessionLister)
	if !supported {
		writeJSON(w, http.StatusOK, map[string]any{"driverId": id, "supported": false, "sessions": []nativeSessionItem{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	list, err := lister.ListNativeSessions(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "list native sessions: "+err.Error())
		return
	}
	imported, err := s.importedNativeSessions(r.Context(), id)
	if err != nil {
		s.log.Printf("index imported sessions: %v", err)
	}
	out := make([]nativeSessionItem, 0, len(list))
	for _, item := range list {
		cwd := strings.TrimSpace(item.Cwd)
		if cwd == "" {
			cwd = s.cfg.AllowedRoot
			if strings.TrimSpace(cwd) == "" {
				cwd = "/"
			}
		}
		resolved, err := filepath.Abs(filepath.Clean(cwd))
		if err != nil {
			continue
		}
		out = append(out, nativeSessionItem{
			NativeSessionID:   item.NativeSessionID,
			Cwd:               resolved,
			Title:             item.Title,
			UpdatedAt:         item.UpdatedAt,
			ImportedSessionID: imported[item.NativeSessionID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"driverId": id, "supported": true, "sessions": out})
}

func (s *Server) importedNativeSessions(ctx context.Context, driverID string) (map[string]string, error) {
	sessions, err := s.store.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for _, sess := range sessions {
		if sess.DriverID == driverID && sess.NativeSessionID != "" {
			out[sess.NativeSessionID] = sess.ID
		}
	}
	return out, nil
}

type importSessionRequest struct {
	DriverID        string `json:"driverId"`
	NativeSessionID string `json:"nativeSessionId"`
	Cwd             string `json:"cwd"`
	Title           string `json:"title"`
}

// handleImportSession implements POST /api/sessions/import.
func (s *Server) handleImportSession(w http.ResponseWriter, r *http.Request) {
	var req importSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.DriverID = strings.TrimSpace(req.DriverID)
	req.NativeSessionID = strings.TrimSpace(req.NativeSessionID)
	if req.DriverID == "" || req.NativeSessionID == "" {
		writeError(w, http.StatusBadRequest, "driverId and nativeSessionId are required")
		return
	}
	drv, ok := s.registry.Get(req.DriverID)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown driverId")
		return
	}
	// Idempotent: importing the same native session returns the existing one.
	if existing, ok := s.findImportedSession(r.Context(), req.DriverID, req.NativeSessionID); ok {
		writeJSON(w, http.StatusOK, s.toSessionResponse(r.Context(), existing))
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

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	collector := newImportCollector()
	var init *driver.SessionInitResult
	if importer, ok := drv.(driver.SessionImporter); ok {
		init, err = importer.ImportSession(ctx, req.NativeSessionID, resolved, collector.add)
	} else {
		init, err = drv.LoadSession(ctx, req.NativeSessionID, resolved)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "import session: "+err.Error())
		return
	}
	if init == nil {
		init = &driver.SessionInitResult{NativeSessionID: req.NativeSessionID}
	}
	if init.NativeSessionID == "" {
		init.NativeSessionID = req.NativeSessionID
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = defaultTitle(resolved)
	}
	cfgBytes, err := json.Marshal(sessionConfig{
		Models:        init.Models,
		Modes:         init.Modes,
		ConfigOptions: init.ConfigOptions,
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
	failed := false
	for _, ev := range collector.snapshot() {
		if _, err := s.store.AppendEvent(r.Context(), sess.ID, ev.Kind, ev.Payload); err != nil {
			s.log.Printf("import replay event for %s: %v", sess.ID, err)
			failed = true
			break
		}
	}
	if failed {
		_ = s.store.DeleteSession(r.Context(), sess.ID)
		writeError(w, http.StatusInternalServerError, "persist imported history")
		return
	}
	s.markNativeLoaded(sess.DriverID, sess.NativeSessionID)
	s.cacheNativeSessionID(sess.DriverID, sess.NativeSessionID, sess.ID)
	s.cacheDriverConfig(context.Background(), sess.DriverID, init.Models, init.Modes, init.ConfigOptions)
	if fresh, err := s.store.GetSession(r.Context(), sess.ID); err == nil {
		sess = fresh
	}
	writeJSON(w, http.StatusCreated, s.toSessionResponse(r.Context(), sess))
}

func (s *Server) findImportedSession(ctx context.Context, driverID, nativeID string) (store.Session, bool) {
	sessions, err := s.store.ListSessions(ctx)
	if err != nil {
		return store.Session{}, false
	}
	for _, sess := range sessions {
		if sess.DriverID == driverID && sess.NativeSessionID == nativeID {
			return sess, true
		}
	}
	return store.Session{}, false
}

// importCollector coalesces replayed deltas into durable history rows and
// keeps only the most recent maxImportEvents events.
type importCollector struct {
	mu     sync.Mutex
	events []store.Event
}

const maxImportEvents = 300

func newImportCollector() *importCollector { return &importCollector{} }

func (c *importCollector) add(ev driver.UnifiedEvent) {
	kind, payload, ok := importEvent(ev)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.events) > 0 {
		last := &c.events[len(c.events)-1]
		if last.Kind == kind && isTextHistoryKind(kind) {
			var prev, cur struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(last.Payload, &prev) == nil && json.Unmarshal(payload, &cur) == nil {
				prev.Text += cur.Text
				last.Payload = mustJSON(map[string]string{"text": prev.Text})
				return
			}
		}
	}
	c.events = append(c.events, store.Event{Kind: kind, Payload: payload})
	if len(c.events) > maxImportEvents {
		c.events = c.events[len(c.events)-maxImportEvents:]
	}
}

func (c *importCollector) snapshot() []store.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.Event, len(c.events))
	copy(out, c.events)
	return out
}

func isTextHistoryKind(kind string) bool {
	return kind == kindUserMessage || kind == "text" || kind == "thought"
}

func importEvent(ev driver.UnifiedEvent) (string, json.RawMessage, bool) {
	switch ev.Kind {
	case driver.KindUserMessageDelta:
		return kindUserMessage, ev.Payload, true
	case driver.KindTextDelta:
		return "text", ev.Payload, true
	case driver.KindThoughtDelta:
		return "thought", ev.Payload, true
	case driver.KindToolCall:
		return driver.KindToolCall, ev.Payload, true
	case driver.KindToolUpdate:
		return driver.KindToolUpdate, ev.Payload, true
	default:
		return "", nil, false
	}
}
