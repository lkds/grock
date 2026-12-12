// Package store defines the gateway's persistence boundary. M1 shipped a
// concurrency-safe in-memory implementation; M2 adds a SQLite/WAL backed
// implementation of the same Store interface without touching handlers.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Common store errors.
var (
	ErrNotFound = errors.New("store: not found")
	ErrExists   = errors.New("store: already exists")
)

// Session status values.
const (
	StatusIdle              = "idle"
	StatusRunning           = "running"
	StatusWaitingPermission = "waiting_permission"
	StatusError             = "error"
)

// Permission status values.
const (
	PermissionPending   = "pending"
	PermissionApproved  = "approved"
	PermissionDenied    = "denied"
	PermissionCancelled = "cancelled"
	PermissionExpired   = "expired"
)

// Session mirrors the M2 SQLite sessions table.
type Session struct {
	ID              string          `json:"id"`
	DriverID        string          `json:"driverId"`
	NativeSessionID string          `json:"nativeSessionId"`
	Cwd             string          `json:"cwd"`
	Title           string          `json:"title"`
	Status          string          `json:"status"`
	Config          json.RawMessage `json:"config,omitempty"`
	LastSeq         uint64          `json:"lastSeq"`
	CreatedAt       time.Time       `json:"createdAt"`
	UpdatedAt       time.Time       `json:"updatedAt"`
}

// Event is one persisted normalized event.
type Event struct {
	SessionID string          `json:"sessionId"`
	Seq       uint64          `json:"seq"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"createdAt"`
}

// QueuedMessage is one message waiting for the session's active turn to
// finish. Queued messages are persisted so a gateway restart never loses the
// user's waiting area. Seq ordering is internal to the store and not exposed.
type QueuedMessage struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"sessionId"`
	Text        string          `json:"text"`
	Attachments json.RawMessage `json:"attachments,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

// newQueueID generates a stable-prefixed random identifier for queued items.
func newQueueID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("q_%d", time.Now().UnixNano())
	}
	return "q_" + hex.EncodeToString(buf[:])
}

// UsageEventRow is one persisted turn_done event joined with its session's
// driver and title. SessionCount is the total number of sessions for the
// same driver, which lets analytics surfaces show a stable denominator even
// when only a subset of turns falls in the requested time window.
type UsageEventRow struct {
	SessionID    string          `json:"sessionId"`
	DriverID     string          `json:"driverId"`
	Title        string          `json:"title"`
	Seq          uint64          `json:"seq"`
	Kind         string          `json:"kind"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	CreatedAt    time.Time       `json:"createdAt"`
	SessionCount int             `json:"sessionCount,omitempty"`
}

// Permission is a pending (or resolved) tool approval request.
type Permission struct {
	ReqID     string          `json:"reqId"`
	SessionID string          `json:"sessionId"`
	RPCID     json.RawMessage `json:"rpcId"`
	Title     string          `json:"title"`
	Tool      json.RawMessage `json:"tool,omitempty"`
	Options   json.RawMessage `json:"options,omitempty"`
	Status    string          `json:"status"`
	Decision  string          `json:"decision,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	ExpiresAt time.Time       `json:"expiresAt,omitempty"`
}

// AuditLog is one immutable approval/turn audit record.
type AuditLog struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"sessionId,omitempty"`
	Action    string          `json:"action"`
	Detail    json.RawMessage `json:"detail,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
}

// Store is the persistence interface consumed by internal/server.
type Store interface {
	CreateSession(ctx context.Context, s Session) error
	GetSession(ctx context.Context, id string) (Session, error)
	ListSessions(ctx context.Context) ([]Session, error)
	UpdateSession(ctx context.Context, id string, mutate func(*Session) error) (Session, error)
	UpdateNativeSessionID(ctx context.Context, id, nativeSessionID string) (Session, error)
	DeleteSession(ctx context.Context, id string) error

	AppendEvent(ctx context.Context, sessionID, kind string, payload json.RawMessage) (Event, error)
	ListEvents(ctx context.Context, sessionID string, afterSeq uint64, limit int) ([]Event, error)
	// ListEventsBefore returns up to limit events with seq < beforeSeq in
	// ascending order. beforeSeq == 0 means "the newest limit events".
	// hasMore reports whether older events remain before the returned window.
	ListEventsBefore(ctx context.Context, sessionID string, beforeSeq uint64, limit int) ([]Event, bool, error)
	// ListUsageEvents returns every persisted turn_done event joined with the
	// owning session's driver id/title, ordered oldest-first.
	ListUsageEvents(ctx context.Context) ([]UsageEventRow, error)

	CreatePermission(ctx context.Context, p Permission) error
	GetPermission(ctx context.Context, reqID string) (Permission, error)
	ListPermissions(ctx context.Context, sessionID, status string) ([]Permission, error)
	UpdatePermission(ctx context.Context, reqID, status, decision string) (Permission, error)
	ExpirePendingPermissions(ctx context.Context, now time.Time) ([]Permission, error)
	CountPending(ctx context.Context, sessionID string) (int, error)

	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error

	AppendAuditLog(ctx context.Context, entry AuditLog) (AuditLog, error)
	ListAuditLogs(ctx context.Context, sessionID string, limit int) ([]AuditLog, error)

	// Waiting-area message queue. Items are ordered FIFO per session.
	ListQueuedMessages(ctx context.Context, sessionID string) ([]QueuedMessage, error)
	EnqueueMessage(ctx context.Context, msg QueuedMessage) (QueuedMessage, error)
	UpdateQueuedMessage(ctx context.Context, sessionID, id, text string) (QueuedMessage, error)
	DeleteQueuedMessage(ctx context.Context, sessionID, id string) error
	PopNextQueuedMessage(ctx context.Context, sessionID string) (QueuedMessage, bool, error)
	PopQueuedMessageByID(ctx context.Context, sessionID, id string) (QueuedMessage, bool, error)

	Close() error
}
