// Package server implements the Grock gateway HTTP API and WebSocket hub.
//
// M1 keeps session/event/permission state behind the store.Store interface so
// M2 can swap in SQLite without changing handlers.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/driver/chat"
	"grock/gateway/internal/permission"
	"grock/gateway/internal/store"
	"grock/gateway/web"
)

// Version is reported by /api/health.
const Version = "2.2.0"

// Config configures the HTTP/WebSocket server.
type Config struct {
	Addr        string
	Version     string
	Token       string
	AllowedRoot string
	APKPath     string
	WebDir      string
	DataDir     string
	Registry    *driver.Registry
	Store       store.Store
	Logger      *log.Logger

	// PermissionTimeout is the approval lifetime (default 10 minutes).
	PermissionTimeout time.Duration
	// PermissionScanInterval is how often expired approvals are swept.
	PermissionScanInterval time.Duration
	// MCPManager optionally exposes live MCP server config & tool status for Chat/API.
	MCPManager *chat.MCPManager
}

// Server is the gateway HTTP/WebSocket front end.
type Server struct {
	cfg      Config
	registry *driver.Registry
	store    store.Store
	hub      *Hub
	mux      *http.ServeMux
	log      *log.Logger

	permHub  *permission.Hub
	notifier *permission.Notifier

	permMu   sync.Mutex // serializes permission decisions and expiry
	promptMu sync.Mutex // guards closing + promptWG Add
	promptWG sync.WaitGroup
	notifyWG sync.WaitGroup

	// queueMu guards per-session waiting-area control state.
	queueMu     sync.Mutex
	queueStates map[string]*sessionQueueState

	loadedMu        sync.RWMutex
	loadedNative    map[string]bool
	nativeToSession map[string]string

	// usage caches the last live quota snapshot shared by every client.
	usage usageState

	// thumbSem bounds concurrent thumbnail generation (ffmpeg/decode) so
	// opening a folder with many media files cannot spawn a process storm.
	thumbSem      chan struct{}
	thumbMu       sync.Mutex
	thumbInflight map[string]*thumbFlight

	// Companion brain/state. companionMu serializes profile.json
	// read-modify-write; companionPulseMu guards the in-flight silent pulse so
	// a real user message can pre-empt it instantly.
	companionMu           sync.Mutex
	companionPulseMu      sync.Mutex
	companionPulse        *companionPulseState
	companionLoopOnce     sync.Once
	companionTickInterval time.Duration
	// companionSeededNativeID records the live native session that already
	// received the full SOUL/USER/MEMORY/MOOD snapshot. Guarded by companionMu.
	companionSeededNativeID string

	// quotaProvidersOverride replaces external-provider auto-discovery when
	// non-nil. Tests use an empty slice to keep quota queries hermetic.
	quotaProvidersOverride []quotaProviderSource

	studio *studioManager
	deploy *deployManager
	mcpMgr *chat.MCPManager

	startedAt  time.Time
	closing    atomic.Bool
	closeOnce  sync.Once
	shutdownCh chan struct{}
}

// New creates a server. Registry/Store/Logger default to empty implementations.
func New(cfg Config) *Server {
	if cfg.Registry == nil {
		cfg.Registry = driver.NewRegistry()
	}
	if cfg.Store == nil {
		cfg.Store = store.NewMemory()
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	if cfg.Version == "" {
		cfg.Version = Version
	}
	if cfg.Addr == "" {
		cfg.Addr = "0.0.0.0:8787"
	}
	s := &Server{
		cfg:             cfg,
		registry:        cfg.Registry,
		store:           cfg.Store,
		hub:             NewHub(),
		mux:             http.NewServeMux(),
		log:             cfg.Logger,
		startedAt:       time.Now().UTC(),
		loadedNative:    make(map[string]bool),
		nativeToSession: make(map[string]string),
		shutdownCh:      make(chan struct{}),
		thumbSem:        make(chan struct{}, 4),
		thumbInflight:   make(map[string]*thumbFlight),
		queueStates:     make(map[string]*sessionQueueState),
	}
	s.notifier = permission.NewNotifier(cfg.Store, nil, cfg.Logger)
	s.permHub = permission.NewHub(permission.Config{
		Store:      cfg.Store,
		Registry:   cfg.Registry,
		Timeout:    cfg.PermissionTimeout,
		Interval:   cfg.PermissionScanInterval,
		Logger:     cfg.Logger,
		ExpireFunc: s.expirePermissionFromHub,
	})
	s.studio = newStudioManager(s)
	s.deploy = newDeployManager(s)
	s.mcpMgr = cfg.MCPManager
	s.routes()
	s.bindUnsolicitedEventSinks()
	return s
}

func (s *Server) bindUnsolicitedEventSinks() {
	for _, driverID := range s.registry.IDs() {
		drv, ok := s.registry.Get(driverID)
		if !ok {
			continue
		}
		sink, ok := drv.(driver.UnsolicitedEventSink)
		if !ok {
			continue
		}
		id := driverID
		sink.SetUnsolicitedEventHandler(func(nativeSessionID string, ev driver.UnifiedEvent) {
			if s.closing.Load() || nativeSessionID == "" {
				return
			}
			sessionID := s.resolveGatewaySessionID(id, nativeSessionID)
			if sessionID == "" {
				return
			}
			s.emitUnified(sessionID, ev)
		})
	}
}

func (s *Server) cacheNativeSessionID(driverID, nativeSessionID, sessionID string) {
	if driverID == "" || nativeSessionID == "" || sessionID == "" {
		return
	}
	s.loadedMu.Lock()
	s.nativeToSession[driverID+"\x00"+nativeSessionID] = sessionID
	s.loadedMu.Unlock()
}

func (s *Server) forgetNativeSessionID(driverID, nativeSessionID string) {
	if driverID == "" || nativeSessionID == "" {
		return
	}
	s.loadedMu.Lock()
	delete(s.nativeToSession, driverID+"\x00"+nativeSessionID)
	s.loadedMu.Unlock()
}

func (s *Server) resolveGatewaySessionID(driverID, nativeSessionID string) string {
	key := driverID + "\x00" + nativeSessionID
	s.loadedMu.RLock()
	if sid, ok := s.nativeToSession[key]; ok {
		s.loadedMu.RUnlock()
		return sid
	}
	s.loadedMu.RUnlock()

	sessions, err := s.store.ListSessions(context.Background())
	if err != nil {
		return ""
	}
	var matched string
	s.loadedMu.Lock()
	for _, sess := range sessions {
		if sess.DriverID != "" && sess.NativeSessionID != "" {
			s.nativeToSession[sess.DriverID+"\x00"+sess.NativeSessionID] = sess.ID
		}
		if sess.DriverID == driverID && sess.NativeSessionID == nativeSessionID {
			matched = sess.ID
		}
	}
	s.loadedMu.Unlock()
	return matched
}

// Registry exposes the driver registry (used by main for shutdown).
func (s *Server) Registry() *driver.Registry { return s.registry }

// Store exposes the backing store (used by tests and M2 wiring).
func (s *Server) Store() store.Store { return s.store }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/auth/verify", s.handleAuthVerify)
	s.mux.HandleFunc("GET /api/drivers", s.handleDrivers)
	s.mux.HandleFunc("GET /api/drivers/{id}/config-options", s.handleDriverConfigOptions)
	s.mux.HandleFunc("GET /api/drivers/{id}/native-sessions", s.handleDriverNativeSessions)
	s.mux.HandleFunc("POST /api/sessions/import", s.handleImportSession)
	s.mux.HandleFunc("GET /api/workspaces", s.handleWorkspaces)
	s.mux.HandleFunc("POST /api/workspaces", s.handleCreateWorkspace)
	s.mux.HandleFunc("GET /api/sessions", s.handleListSessions)
	s.mux.HandleFunc("POST /api/sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /api/sessions/{id}", s.handleGetSession)
	s.mux.HandleFunc("PATCH /api/sessions/{id}", s.handleUpdateSession)
	s.mux.HandleFunc("DELETE /api/sessions/{id}", s.handleDeleteSession)
	s.mux.HandleFunc("GET /api/sessions/{id}/events", s.handleListEvents)
	s.mux.HandleFunc("POST /api/sessions/{id}/uploads", s.handleUpload)
	s.mux.HandleFunc("POST /api/sessions/{id}/prompt", s.handlePrompt)
	s.mux.HandleFunc("POST /api/sessions/{id}/cancel", s.handleCancel)
	s.mux.HandleFunc("GET /api/sessions/{id}/queue", s.handleGetQueue)
	s.mux.HandleFunc("POST /api/sessions/{id}/queue", s.handleEnqueue)
	s.mux.HandleFunc("POST /api/sessions/{id}/queue/resume", s.handleResumeQueue)
	s.mux.HandleFunc("PATCH /api/sessions/{id}/queue/{itemId}", s.handleUpdateQueueItem)
	s.mux.HandleFunc("DELETE /api/sessions/{id}/queue/{itemId}", s.handleDeleteQueueItem)
	s.mux.HandleFunc("POST /api/sessions/{id}/queue/{itemId}/steer", s.handleSteerQueueItem)
	s.mux.HandleFunc("POST /api/sessions/{id}/config", s.handleConfig)
	s.mux.HandleFunc("GET /api/permissions", s.handleListPermissions)
	s.mux.HandleFunc("POST /api/permissions/{reqId}/decide", s.handlePermissionDecide)
	s.mux.HandleFunc("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("GET /api/settings/push", s.handleGetPushSettings)
	s.mux.HandleFunc("PUT /api/settings/push", s.handlePutPushSettings)
	s.mux.HandleFunc("POST /api/settings/push/test", s.handleTestPush)
	s.mux.HandleFunc("GET /api/companion", s.handleGetCompanion)
	s.mux.HandleFunc("PUT /api/companion/profile", s.handlePutCompanionProfile)
	s.mux.HandleFunc("GET /api/companion/memory", s.handleGetCompanionMemory)
	s.mux.HandleFunc("PUT /api/companion/memory/{key}", s.handlePutCompanionMemory)
	s.mux.HandleFunc("POST /api/companion/read", s.handleCompanionRead)
	s.mux.HandleFunc("POST /api/companion/pulse", s.handleCompanionPulse)
	s.mux.HandleFunc("POST /api/companion/chat", s.handleCompanionChat)
	s.mux.HandleFunc("POST /api/companion/reset-context", s.handleCompanionResetContext)
	s.mux.HandleFunc("GET /ws", s.handleWS)
	s.mux.HandleFunc("GET /download/grock.apk", s.handleAPK)
	s.mux.HandleFunc("GET /api/files/raw", s.handleFileRaw)
	s.mux.HandleFunc("GET /api/files/thumb", s.handleFileThumb)
	s.mux.HandleFunc("GET /api/files/git", s.handleFileGit)
	s.mux.HandleFunc("GET /api/files/preview", s.handleFilePreview)
	s.mux.HandleFunc("GET /api/files/tree", s.handleFileTree)
	// AI 创作 (Studio) endpoints
	s.mux.HandleFunc("GET /api/studio/bootstrap", s.handleStudioBootstrap)
	s.mux.HandleFunc("GET /api/studio/catalog", s.handleStudioCatalog)
	s.mux.HandleFunc("GET /api/studio/recipes", s.handleStudioListRecipes)
	s.mux.HandleFunc("POST /api/studio/recipes", s.handleStudioSaveRecipe)
	s.mux.HandleFunc("PUT /api/studio/recipes/{id}", s.handleStudioUpdateRecipe)
	s.mux.HandleFunc("POST /api/studio/recipes/{id}/reset", s.handleStudioResetRecipe)
	s.mux.HandleFunc("POST /api/studio/recipes/{id}/presets", s.handleStudioUpsertRecipePreset)
	s.mux.HandleFunc("DELETE /api/studio/recipes/{id}/presets/{presetId}", s.handleStudioDeleteRecipePreset)
	s.mux.HandleFunc("DELETE /api/studio/recipes/{id}", s.handleStudioDeleteRecipe)
	s.mux.HandleFunc("POST /api/studio/workflows/inspect", s.handleStudioInspectWorkflow)
	s.mux.HandleFunc("GET /api/studio/channels", s.handleStudioChannels)
	s.mux.HandleFunc("GET /api/studio/gpu", s.handleStudioGPUStatus)
	s.mux.HandleFunc("POST /api/studio/gpu/extend", s.handleStudioGPUExtend)
	s.mux.HandleFunc("POST /api/studio/gpu/free", s.handleStudioGPUFree)
	s.mux.HandleFunc("POST /api/studio/gpu/stop", s.handleStudioGPUStop)
	s.mux.HandleFunc("POST /api/studio/uploads", s.handleStudioUpload)
	s.mux.HandleFunc("GET /api/studio/jobs", s.handleStudioListJobs)
	s.mux.HandleFunc("POST /api/studio/jobs", s.handleStudioCreateJob)
	s.mux.HandleFunc("GET /api/studio/jobs/{id}", s.handleStudioGetJob)
	s.mux.HandleFunc("POST /api/studio/jobs/{id}/cancel", s.handleStudioCancelJob)
	s.mux.HandleFunc("GET /api/studio/outputs", s.handleStudioListOutputs)
	s.mux.HandleFunc("POST /api/studio/outputs/batch-delete", s.handleStudioBatchDeleteOutputs)
	s.mux.HandleFunc("POST /api/studio/outputs/batch-download", s.handleStudioBatchDownloadOutputs)
	s.mux.HandleFunc("GET /api/studio/outputs/batch-download", s.handleStudioBatchDownloadOutputs)
	s.mux.HandleFunc("DELETE /api/studio/outputs/{id}", s.handleStudioDeleteOutput)
	s.mux.HandleFunc("POST /api/studio/outputs/{id}/archive", s.handleStudioArchiveOutput)
	s.mux.HandleFunc("GET /api/studio/settings", s.handleStudioGetSettings)
	s.mux.HandleFunc("PUT /api/studio/settings", s.handleStudioPutSettings)
	s.mux.HandleFunc("POST /api/studio/cache/prune", s.handleStudioCachePrune)
	s.mux.HandleFunc("POST /api/studio/copilot/enhance-prompt", s.handleStudioEnhancePrompt)
	s.mux.HandleFunc("GET /api/studio/copilot/enhance-prompt/{id}", s.handleStudioGetReverseTask)
	s.mux.HandleFunc("POST /api/studio/copilot/enhance-prompt/{id}/cancel", s.handleStudioCancelReverseTask)
	s.mux.HandleFunc("POST /api/studio/copilot/reverse-prompt", s.handleStudioReversePrompt)
	s.mux.HandleFunc("GET /api/studio/copilot/reverse-prompt/{id}", s.handleStudioGetReverseTask)
	s.mux.HandleFunc("POST /api/studio/copilot/reverse-prompt/{id}/cancel", s.handleStudioCancelReverseTask)
	s.mux.HandleFunc("GET /api/studio/copilot/styles", s.handleStudioListCopilotStyles)
	s.mux.HandleFunc("POST /api/studio/copilot/styles", s.handleStudioSaveCopilotStyle)
	s.mux.HandleFunc("DELETE /api/studio/copilot/styles/{id}", s.handleStudioDeleteCopilotStyle)
	s.mux.HandleFunc("POST /api/studio/copilot/styles/{id}/reset", s.handleStudioResetCopilotStyle)
	s.mux.HandleFunc("GET /api/studio/config", s.handleStudioGetRuntimeConfig)
	s.mux.HandleFunc("PUT /api/studio/config", s.handleStudioPutRuntimeConfig)
	s.mux.HandleFunc("POST /api/studio/config/reset", s.handleStudioResetRuntimeConfig)
	s.mux.HandleFunc("GET /api/studio/asset-jobs", s.handleStudioListAssetJobs)
	s.mux.HandleFunc("POST /api/studio/asset-jobs/migrate", s.handleStudioMigrateAssets)
	s.mux.HandleFunc("POST /api/studio/asset-jobs/{id}/cancel", s.handleStudioCancelAssetJob)
	s.mux.HandleFunc("GET /api/studio/ws", s.handleStudioWS)
	// Local model deployment endpoints (Colab GPU + OpenSSH local forward)
	s.mux.HandleFunc("GET /api/deployments", s.handleDeploymentsList)
	s.mux.HandleFunc("POST /api/deployments", s.handleDeploymentCreate)
	s.mux.HandleFunc("GET /api/deployments/{id}", s.handleDeploymentGet)
	s.mux.HandleFunc("GET /api/deployments/{id}/logs", s.handleDeploymentLogs)
	s.mux.HandleFunc("DELETE /api/deployments/{id}", s.handleDeploymentStop)
	// Third-party OpenAI-compatible API providers
	s.mux.HandleFunc("GET /api/llm-providers", s.handleExternalProvidersList)
	s.mux.HandleFunc("POST /api/llm-providers", s.handleExternalProviderCreate)
	s.mux.HandleFunc("PUT /api/llm-providers/{id}", s.handleExternalProviderUpdate)
	s.mux.HandleFunc("DELETE /api/llm-providers/{id}", s.handleExternalProviderDelete)
	s.mux.HandleFunc("POST /api/llm-providers/{id}/models", s.handleExternalProviderModels)
	// MCP tool servers (shared with Chat OpenAI tool-calling & AGY)
	s.mux.HandleFunc("GET /api/mcp/servers", s.handleMCPListServers)
	s.mux.HandleFunc("POST /api/mcp/servers", s.handleMCPSaveServer)
	s.mux.HandleFunc("DELETE /api/mcp/servers/{name}", s.handleMCPDeleteServer)
	// The embedded (or live-dir overridden) mobile-first PWA. ServeMux prefers the more
	// specific /api, /ws and /download patterns above, so this only sees static paths.
	s.mux.Handle("/", web.HandlerWithDir(s.cfg.WebDir))
}

// Handler returns the fully wrapped HTTP handler (CORS + optional auth).
func (s *Server) Handler() http.Handler {
	return s.withCORS(s.withAuth(s.mux))
}

// StartBackground starts the permission expiry sweeper and the Companion
// autonomous pulse scheduler. It is idempotent and safe to call from tests
// that do not use ListenAndServe.
func (s *Server) StartBackground() {
	s.permHub.Start()
	s.startCompanionScheduler()
	s.studio.StartBackground()
	s.deploy.StartBackground()
}

// PermissionHub exposes the approval expiry hub for diagnostics/tests.
func (s *Server) PermissionHub() *permission.Hub { return s.permHub }

// Notifier exposes the push notifier for diagnostics/tests.
func (s *Server) Notifier() *permission.Notifier { return s.notifier }

// ListenAndServe starts the HTTP server and shuts it down when ctx is done.
func (s *Server) ListenAndServe(ctx context.Context) error {
	s.StartBackground()
	httpSrv := &http.Server{
		Addr:              s.cfg.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		s.log.Printf("grock-gateway listening on %s", s.cfg.Addr)
		errCh <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			s.log.Printf("http shutdown: %v", err)
		}
		_ = s.Shutdown(shutdownCtx)
		err := <-errCh
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// Shutdown closes WebSockets and waits for in-flight prompt goroutines.
func (s *Server) Shutdown(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.promptMu.Lock()
		s.closing.Store(true)
		s.promptMu.Unlock()
		close(s.shutdownCh)
		s.permHub.Stop()
		s.hub.CloseAll()
		s.deploy.Close()
		s.studio.Close()
	})
	done := make(chan struct{})
	go func() {
		s.promptWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	notifyDone := make(chan struct{})
	go func() {
		s.notifyWG.Wait()
		close(notifyDone)
	}()
	select {
	case <-notifyDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Requested-With")
		h.Set("Access-Control-Max-Age", "86400")
		h.Set("Vary", "Origin")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withAuth(next http.Handler) http.Handler {
	if s.cfg.Token == "" {
		return next
	}
	token := []byte(s.cfg.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/verify" {
			next.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/ws" && !strings.HasPrefix(r.URL.Path, "/download/") {
			next.ServeHTTP(w, r)
			return
		}
		got := bearerToken(r)
		if subtle.ConstantTimeCompare([]byte(got), token) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if auth != "" {
		const prefix = "bearer "
		if len(auth) >= len(prefix) && strings.EqualFold(auth[:len(prefix)], prefix) {
			return strings.TrimSpace(auth[len(prefix):])
		}
		return strings.TrimSpace(auth)
	}
	return strings.TrimSpace(r.URL.Query().Get("token"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	limited := io.LimitReader(r.Body, 4<<20)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}
