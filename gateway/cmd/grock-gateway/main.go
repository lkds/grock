// Command grock-gateway runs the Grock multi-agent HTTP/WebSocket gateway.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"grock/gateway/internal/config"
	"grock/gateway/internal/driver"
	"grock/gateway/internal/driver/agy"
	"grock/gateway/internal/driver/chat"
	"grock/gateway/internal/driver/codex"
	"grock/gateway/internal/driver/qoder"
	"grock/gateway/internal/server"
	"grock/gateway/internal/store"
)

func main() {
	if err := run(); err != nil {
		log.Printf("grock-gateway: fatal: %v", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", cfg.DataDir, err)
	}

	logger := log.New(os.Stderr, "grock-gateway ", log.LstdFlags|log.Lmicroseconds)

	dbPath := store.DefaultPath(cfg.DataDir)
	st, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open database %s: %w", dbPath, err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Printf("close database: %v", err)
		}
	}()
	if err := recoverInterrupted(context.Background(), st, logger); err != nil {
		return err
	}

	registry := driver.NewRegistry()
	agyDriver := agy.New(agy.Config{
		Bin:       cfg.AgyBin,
		Sandbox:   cfg.AgySandbox,
		LogFile:   cfg.AgyLogPath(),
		StatePath: filepath.Join(cfg.DataDir, "agy-session-mode.json"),
		// Sessions may be created in any existing host directory. The server
		// still uses cfg.AllowedRoot as the default starting directory.
		AllowedRoot:   "",
		Logger:        logger,
		ClientName:    "grock-gateway",
		ClientVersion: server.Version,
		IdleTimeout:   cfg.AgyIdleTimeout,
	})
	if err := registry.Register(agyDriver); err != nil {
		return err
	}
	codexDriver := codex.New(codex.Config{
		Bin: cfg.CodexBin,
		// Unrestricted cwd; see the agy driver above.
		AllowedRoot: "",
		Logger:      logger,
		// Keep per-session model/thinking/mode choices with the rest of the
		// gateway state so a restart restores them.
		StatePath: filepath.Join(cfg.DataDir, "codex-session-config.json"),
	})
	if err := registry.Register(codexDriver); err != nil {
		return err
	}
	qoderDriver := qoder.New(qoder.Config{
		Bin: cfg.QoderBin,
		// Unrestricted cwd; see the agy driver above.
		AllowedRoot:   "",
		Logger:        logger,
		ClientName:    "grock-gateway",
		ClientVersion: server.Version,
		IdleTimeout:   cfg.AgyIdleTimeout,
	})
	if err := registry.Register(qoderDriver); err != nil {
		return err
	}

	mcpConfigPath := strings.TrimSpace(os.Getenv("GROCK_MCP_CONFIG"))
	if mcpConfigPath == "" {
		if homeDir, hErr := os.UserHomeDir(); hErr == nil && strings.TrimSpace(homeDir) != "" {
			mcpConfigPath = filepath.Join(homeDir, ".gemini", "config", "mcp_config.json")
		}
	}

	chatDriver := chat.New(chat.Config{
		StatePath:     filepath.Join(cfg.DataDir, "chat-sessions.json"),
		MCPConfigPath: mcpConfigPath,
		Logger:        logger,
	})
	if err := registry.Register(chatDriver); err != nil {
		return err
	}

	srv := server.New(server.Config{
		Addr:                   cfg.Addr,
		Version:                server.Version,
		Token:                  cfg.Token,
		AllowedRoot:            cfg.AllowedRoot,
		APKPath:                cfg.APKPath,
		WebDir:                 cfg.WebDir,
		DataDir:                cfg.DataDir,
		Registry:               registry,
		Store:                  st,
		Logger:                 logger,
		PermissionTimeout:      cfg.PermissionTimeout,
		PermissionScanInterval: cfg.PermissionScanInterval,
		MCPManager:             chatDriver.MCPManager(),
	})

	// The chat driver lists ready local deployments dynamically.
	chatDriver.SetTargetsFunc(func() []chat.Target {
		deps := srv.ChatDeploymentTargets()
		out := make([]chat.Target, 0, len(deps))
		for _, d := range deps {
			out = append(out, chat.Target{
				ID:          d.ID,
				Name:        d.Name,
				ModelID:     d.ModelID,
				BaseURL:     d.BaseURL,
				GPUType:     d.GPUType,
				Status:      d.Status,
				APIKey:      d.APIKey,
				Source:      d.Source,
				ImageDetail: d.ImageDetail,
			})
		}
		return out
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Printf("starting version=%s addr=%s dataDir=%s db=%s allowedRoot=%s sandbox=%t auth=%t drivers=%v",
		server.Version, cfg.Addr, cfg.DataDir, dbPath, cfg.AllowedRoot, cfg.AgySandbox, cfg.Token != "", registry.IDs())

	// Start permission expiry + the Companion autonomous pulse scheduler
	// before accepting traffic. (ListenAndServe also calls this idempotently.)
	srv.StartBackground()

	serveErr := srv.ListenAndServe(ctx)
	logger.Printf("http server stopped; stopping agent processes")
	stopErr := registry.StopAll()
	return errors.Join(serveErr, stopErr)
}

// recoverInterrupted makes a restart seamless: sessions that were running or
// waiting for approval when the gateway died are reset to idle, and stale
// pending approvals are marked expired so clients never see ghost cards.
func recoverInterrupted(ctx context.Context, st store.Store, logger *log.Logger) error {
	sessions, err := st.ListSessions(ctx)
	if err != nil {
		return fmt.Errorf("recover sessions: %w", err)
	}
	now := time.Now().UTC()
	for _, sess := range sessions {
		if sess.Status != store.StatusRunning && sess.Status != store.StatusWaitingPermission {
			continue
		}
		updated, err := st.UpdateSession(ctx, sess.ID, func(ss *store.Session) error {
			ss.Status = store.StatusIdle
			return nil
		})
		if err != nil {
			logger.Printf("reset interrupted session %s: %v", sess.ID, err)
			continue
		}
		payload, _ := json.Marshal(map[string]string{"status": store.StatusIdle, "reason": "gateway_restart"})
		if _, err := st.AppendEvent(ctx, updated.ID, "session_status", payload); err != nil {
			logger.Printf("append restart event for %s: %v", sess.ID, err)
		}
		logger.Printf("recovered session %s (%s) -> idle", sess.ID, sess.Status)
	}
	pending, err := st.ListPermissions(ctx, "", store.PermissionPending)
	if err != nil {
		return fmt.Errorf("recover permissions: %w", err)
	}
	for _, p := range pending {
		if _, err := st.UpdatePermission(ctx, p.ReqID, store.PermissionExpired, "gateway_restart"); err != nil {
			logger.Printf("expire stale permission %s: %v", p.ReqID, err)
			continue
		}
		detail, _ := json.Marshal(map[string]string{
			"reqId": p.ReqID, "sessionId": p.SessionID, "decision": "gateway_restart", "at": now.Format(time.RFC3339),
		})
		_, _ = st.AppendAuditLog(ctx, store.AuditLog{
			SessionID: p.SessionID,
			Action:    "permission_expired",
			Detail:    detail,
		})
		logger.Printf("expired stale permission %s for session %s", p.ReqID, p.SessionID)
	}
	return nil
}
