package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

const maxUploadBytes = 15 << 20

type workspaceEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// handleWorkspaces lists child directories under an allowed path so mobile
// clients can pick a project cwd with taps instead of typing paths.
func (s *Server) handleWorkspaces(w http.ResponseWriter, r *http.Request) {
	dir := strings.TrimSpace(r.URL.Query().Get("dir"))
	if dir == "" {
		dir = s.cfg.AllowedRoot
	}
	resolved, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if isSensitivePath(resolved) {
		writeError(w, http.StatusForbidden, errFileForbidden.Error())
		return
	}
	st, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "directory not found")
			return
		}
		writeError(w, http.StatusBadRequest, "not a directory")
		return
	}
	if !st.IsDir() {
		writeError(w, http.StatusBadRequest, "not a directory")
		return
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dirs := make([]workspaceEntry, 0)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		full := filepath.Join(resolved, ent.Name())
		if !driver.IsWithinRoot(s.cfg.AllowedRoot, full) || isSensitivePath(full) {
			continue
		}
		dirs = append(dirs, workspaceEntry{Name: ent.Name(), Path: full})
	}
	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name) })

	parent := filepath.Dir(resolved)
	if parent == resolved || !driver.IsWithinRoot(s.cfg.AllowedRoot, parent) {
		parent = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dir":    resolved,
		"parent": parent,
		"dirs":   dirs,
	})
}

// handleCreateWorkspace creates a new directory inside the allowed root. It
// accepts either an explicit path or a parent+name pair and refuses to follow
// symlinks that would escape the configured workspace root.
func (s *Server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
		Path   string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	target := strings.TrimSpace(req.Path)
	if target == "" {
		name := strings.TrimSpace(req.Name)
		if err := validateWorkspaceName(name); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		parent := strings.TrimSpace(req.Parent)
		if parent == "" {
			parent = s.cfg.AllowedRoot
		}
		target = filepath.Join(parent, name)
	}

	absTarget, err := filepath.Abs(target)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Walk upward until we find an existing ancestor. Everything below it is
	// re-joined onto the symlink-resolved ancestor so a symlink inside the
	// root cannot be used to create directories outside it.
	existingAncestor := absTarget
	missing := make([]string, 0, 4)
	for {
		st, statErr := os.Stat(existingAncestor)
		if statErr == nil {
			if !st.IsDir() {
				writeError(w, http.StatusBadRequest, "parent path is not a directory")
				return
			}
			break
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			writeError(w, http.StatusBadRequest, statErr.Error())
			return
		}
		parentDir := filepath.Dir(existingAncestor)
		if parentDir == existingAncestor {
			writeError(w, http.StatusBadRequest, "parent path does not exist")
			return
		}
		missing = append([]string{filepath.Base(existingAncestor)}, missing...)
		existingAncestor = parentDir
	}

	resolvedAncestor, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, existingAncestor)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if isSensitivePath(resolvedAncestor) {
		writeError(w, http.StatusForbidden, errFileForbidden.Error())
		return
	}
	finalTarget := resolvedAncestor
	for _, seg := range missing {
		finalTarget = filepath.Join(finalTarget, seg)
	}
	if isSensitivePath(finalTarget) {
		writeError(w, http.StatusForbidden, errFileForbidden.Error())
		return
	}
	if _, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, finalTarget); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if st, err := os.Stat(finalTarget); err == nil {
		if st.IsDir() {
			writeError(w, http.StatusConflict, "directory already exists")
			return
		}
		writeError(w, http.StatusBadRequest, "path already exists and is not a directory")
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := os.MkdirAll(finalTarget, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, finalTarget); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	parent := filepath.Dir(finalTarget)
	if parent == finalTarget || !driver.IsWithinRoot(s.cfg.AllowedRoot, parent) {
		parent = ""
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"dir":    finalTarget,
		"name":   filepath.Base(finalTarget),
		"parent": parent,
	})
}

// validateWorkspaceName accepts relative, slash-separated names such as
// "projects/my-app" while rejecting traversal and absolute paths.
func validateWorkspaceName(name string) error {
	if name == "" {
		return errors.New("name is required")
	}
	if strings.ContainsRune(name, 0) {
		return errors.New("name contains invalid characters")
	}
	if strings.HasPrefix(name, "/") {
		return errors.New("name must be a relative path")
	}
	if strings.ContainsRune(name, '\\') {
		return errors.New("name contains invalid characters")
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("name contains an invalid path segment")
		}
	}
	return nil
}

// handleGetSession returns a session plus its pending approvals and lastSeq.
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	resp := s.toSessionResponse(r.Context(), sess)
	pending, err := s.store.ListPermissions(r.Context(), id, store.PermissionPending)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if pending == nil {
		pending = []store.Permission{}
	}
	resp.PendingPermissions = pending
	resp.PendingPermissionCount = len(pending)
	resp.LastSeq = sess.LastSeq
	writeJSON(w, http.StatusOK, resp)
}

// handleDeleteSession best-effort cancels an in-flight turn, then cascades the
// session and all of its events/approvals.
func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	cancelled := false
	if sess.Status == store.StatusRunning || sess.Status == store.StatusWaitingPermission {
		if drv, ok := s.registry.Get(sess.DriverID); ok {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			if err := drv.Cancel(ctx, sess.NativeSessionID); err == nil {
				cancelled = true
			}
			cancel()
		}
	}
	if err := s.store.DeleteSession(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.DeleteSession(id)
	s.forgetNativeSessionID(sess.DriverID, sess.NativeSessionID)
	if s.cfg.DataDir != "" {
		_ = os.RemoveAll(filepath.Join(s.cfg.DataDir, "uploads", sanitizePathSegment(id)))
	}
	_, _ = s.store.AppendAuditLog(r.Context(), store.AuditLog{
		SessionID: id,
		Action:    "session_deleted",
		Detail:    mustJSON(map[string]any{"cancelled": cancelled, "driverId": sess.DriverID}),
	})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "sessionId": id, "cancelled": cancelled})
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	q := r.URL.Query()
	afterSeq := parseUint(q.Get("afterSeq"))
	beforeSeq := parseUint(q.Get("beforeSeq"))
	tail := isTruthy(q.Get("tail"))
	limit := parsePositiveInt(q.Get("limit"), 500)
	if limit > 5000 {
		limit = 5000
	}
	if tail || beforeSeq > 0 {
		events, hasMore, err := s.store.ListEventsBefore(r.Context(), id, beforeSeq, limit)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "session not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if events == nil {
			events = []store.Event{}
		}
		lastSeq := beforeSeq
		oldestSeq := uint64(0)
		if len(events) > 0 {
			lastSeq = events[len(events)-1].Seq
			oldestSeq = events[0].Seq
		}
		// lastSeq is the session tail, not merely the newest row of this
		// page, so clients can keep advancing incrementally after loading
		// older messages.
		if sess, err := s.store.GetSession(r.Context(), id); err == nil {
			lastSeq = sess.LastSeq
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"sessionId": id,
			"events":    events,
			"lastSeq":   lastSeq,
			"oldestSeq": oldestSeq,
			"hasMore":   hasMore,
		})
		return
	}

	events, err := s.store.ListEvents(r.Context(), id, afterSeq, limit)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []store.Event{}
	}
	lastSeq := afterSeq
	if len(events) > 0 {
		lastSeq = events[len(events)-1].Seq
	} else if sess, err := s.store.GetSession(r.Context(), id); err == nil {
		lastSeq = sess.LastSeq
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": id,
		"events":    events,
		"lastSeq":   lastSeq,
	})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds 15MB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		for _, field := range []string{"files", "image", "upload"} {
			file, header, err = r.FormFile(field)
			if err == nil {
				break
			}
		}
	}
	if err != nil && r.MultipartForm != nil {
		for _, fhs := range r.MultipartForm.File {
			if len(fhs) == 0 {
				continue
			}
			header = fhs[0]
			file, err = header.Open()
			if err == nil {
				break
			}
		}
	}
	if err != nil || file == nil || header == nil {
		writeError(w, http.StatusBadRequest, `multipart field "file" is required`)
		return
	}
	defer file.Close()
	if header.Size > maxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file exceeds 15MB limit")
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(data) > maxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file exceeds 15MB limit")
		return
	}
	name := sanitizeFileName(header.Filename)
	if name == "" {
		name = "upload.bin"
	}
	dir := filepath.Join(s.cfg.DataDir, "uploads", sanitizePathSegment(id))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored := fmt.Sprintf("%d_%s", time.Now().UnixNano(), name)
	path := filepath.Join(dir, stored)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	mimeType := strings.TrimSpace(header.Header.Get("Content-Type"))
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = http.DetectContentType(data)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"path":     path,
		"name":     header.Filename,
		"mimeType": mimeType,
		"size":     len(data),
	})
}

func sanitizeFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, string(filepath.Separator), "_")
	if name == "." || name == ".." {
		return ""
	}
	return name
}

func sanitizePathSegment(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	if s == "" || s == "." || s == ".." {
		return "unknown"
	}
	return s
}

func parsePositiveInt(v string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// handleListPermissions is the Android background-polling endpoint.
func (s *Server) handleListPermissions(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = store.PermissionPending
	}
	if status == "all" {
		status = ""
	}
	list, err := s.store.ListPermissions(r.Context(), sessionID, status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []store.Permission{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"permissions": list})
}

func (s *Server) handleGetPushSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.notifier.LoadPushConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

type pushConfigRequest struct {
	Enabled            *bool   `json:"enabled"`
	BarkURL            *string `json:"barkUrl"`
	NtfyURL            *string `json:"ntfyUrl"`
	WebhookURL         *string `json:"webhookUrl"`
	NotifyOnPermission *bool   `json:"notifyOnPermission"`
	NotifyOnTurnDone   *bool   `json:"notifyOnTurnDone"`
	DelaySeconds       *int    `json:"delaySeconds"`
}

func (s *Server) handlePutPushSettings(w http.ResponseWriter, r *http.Request) {
	var req pushConfigRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := s.notifier.LoadPushConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.BarkURL != nil {
		cfg.BarkURL = *req.BarkURL
	}
	if req.NtfyURL != nil {
		cfg.NtfyURL = *req.NtfyURL
	}
	if req.WebhookURL != nil {
		cfg.WebhookURL = *req.WebhookURL
	}
	if req.NotifyOnPermission != nil {
		cfg.NotifyOnPermission = *req.NotifyOnPermission
	}
	if req.NotifyOnTurnDone != nil {
		cfg.NotifyOnTurnDone = *req.NotifyOnTurnDone
	}
	if req.DelaySeconds != nil {
		cfg.DelaySeconds = *req.DelaySeconds
	}
	saved, err := s.notifier.SavePushConfig(r.Context(), cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleTestPush(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.notifier.LoadPushConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !cfg.Enabled {
		writeError(w, http.StatusBadRequest, "push notifications are disabled")
		return
	}
	if strings.TrimSpace(cfg.BarkURL)+strings.TrimSpace(cfg.NtfyURL)+strings.TrimSpace(cfg.WebhookURL) == "" {
		writeError(w, http.StatusBadRequest, "no push channel configured")
		return
	}
	sent, err := s.notifier.Test(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"sent": sent, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": sent})
}

// isTruthy accepts the common boolean-ish query values used by clients.
func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
