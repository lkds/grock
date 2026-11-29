package permission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// DefaultTimeout is the approval lifetime when no override is configured.
const DefaultTimeout = 10 * time.Minute

// DefaultScanInterval is how often the hub checks for expired approvals.
const DefaultScanInterval = 15 * time.Second

// Config configures the approval-expiry hub.
type Config struct {
	Store    store.Store
	Registry *driver.Registry
	Timeout  time.Duration
	Interval time.Duration
	Logger   *log.Logger

	// ExpireFunc, when set, fully handles one expired approval (responding to
	// the agent, updating the DB, auditing and broadcasting). It allows the
	// server to serialize expiry with interactive decisions.
	ExpireFunc func(ctx context.Context, p store.Permission) (store.Permission, bool, error)

	// OnExpired is called after an approval has been marked expired, for
	// callers that do not supply ExpireFunc.
	OnExpired func(p store.Permission)
}

// Hub periodically expires overdue pending approvals.
type Hub struct {
	cfg Config

	mu      sync.Mutex
	started bool
	stop    chan struct{}
	done    chan struct{}
}

// NewHub constructs an expiry hub.
func NewHub(cfg Config) *Hub {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultScanInterval
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	return &Hub{cfg: cfg}
}

// Timeout returns the configured approval lifetime.
func (h *Hub) Timeout() time.Duration { return h.cfg.Timeout }

// Start launches the background scanner. It is idempotent.
func (h *Hub) Start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started {
		return
	}
	h.started = true
	h.stop = make(chan struct{})
	h.done = make(chan struct{})
	go h.loop(h.stop, h.done)
}

// Stop terminates the scanner and waits for it to finish.
func (h *Hub) Stop() {
	h.mu.Lock()
	if !h.started {
		h.mu.Unlock()
		return
	}
	stop, done := h.stop, h.done
	h.started = false
	h.mu.Unlock()
	close(stop)
	<-done
}

func (h *Hub) loop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(h.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := h.ScanOnce(context.Background()); err != nil {
				h.cfg.Logger.Printf("permission hub scan: %v", err)
			}
		}
	}
}

// ScanOnce scans and expires all overdue approvals. It is exported for tests.
func (h *Hub) ScanOnce(ctx context.Context) error {
	if h.cfg.Store == nil {
		return errors.New("permission: store is nil")
	}
	now := time.Now().UTC()
	if h.cfg.ExpireFunc == nil {
		expired, err := h.cfg.Store.ExpirePendingPermissions(ctx, now)
		if err != nil {
			return fmt.Errorf("permission: expire pending: %w", err)
		}
		var errs []error
		for _, p := range expired {
			if err := h.afterExpired(ctx, p); err != nil {
				errs = append(errs, fmt.Errorf("expire %s: %w", p.ReqID, err))
			}
		}
		return errors.Join(errs...)
	}
	pending, err := h.cfg.Store.ListPermissions(ctx, "", store.PermissionPending)
	if err != nil {
		return fmt.Errorf("permission: list pending: %w", err)
	}
	var errs []error
	for _, p := range pending {
		if p.ExpiresAt.IsZero() || p.ExpiresAt.After(now) {
			continue
		}
		if _, _, err := h.cfg.ExpireFunc(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("expire %s: %w", p.ReqID, err))
		}
	}
	return errors.Join(errs...)
}

// afterExpired answers ACP, audits and notifies for a row already marked
// expired by the store. It is used by the built-in expiry path.
func (h *Hub) afterExpired(ctx context.Context, p store.Permission) error {
	if h.cfg.Registry != nil {
		if sess, err := h.cfg.Store.GetSession(ctx, p.SessionID); err == nil {
			if drv, ok := h.cfg.Registry.Get(sess.DriverID); ok {
				if err := drv.RespondPermission(ctx, sess.NativeSessionID, p.RPCID, "", true); err != nil && !errors.Is(err, driver.ErrPermissionNotFound) {
					h.cfg.Logger.Printf("permission: auto-cancel %s: %v", p.ReqID, err)
				}
			}
		}
	}
	if _, err := h.cfg.Store.AppendAuditLog(ctx, store.AuditLog{
		SessionID: p.SessionID,
		Action:    "permission_expired",
		Detail:    auditDetail(p.ReqID, p.SessionID, "timeout"),
	}); err != nil {
		h.cfg.Logger.Printf("permission: audit expiry %s: %v", p.ReqID, err)
	}
	if h.cfg.OnExpired != nil {
		h.cfg.OnExpired(p)
	}
	return nil
}

func auditDetail(reqID, sessionID, decision string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{
		"reqId":     reqID,
		"sessionId": sessionID,
		"decision":  decision,
	})
	return raw
}
