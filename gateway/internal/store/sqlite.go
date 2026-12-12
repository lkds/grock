package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SQLite is the durable WAL-backed Store implementation. It uses the pure Go
// modernc.org/sqlite driver, so CGO_ENABLED=0 builds remain fully static.
type SQLite struct {
	db *sql.DB
}

// DefaultPath returns the default database path for a gateway data directory.
func DefaultPath(dataDir string) string {
	return filepath.Join(dataDir, "grock.db")
}

// Open opens (and migrates) the SQLite database at path. An empty path opens a
// private in-memory database (primarily for tests).
func Open(path string) (*SQLite, error) {
	if strings.TrimSpace(path) == "" {
		path = ":memory:"
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("store: create db directory: %w", err)
		}
	}
	dsn := path
	if path != ":memory:" {
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	// A single connection keeps sequencing and read-modify-write operations
	// deterministic while WAL still provides crash safety.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &SQLite{db: db}
	if err := s.configure(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *SQLite) configure(ctx context.Context) error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
		"PRAGMA synchronous=NORMAL",
	}
	for _, p := range pragmas {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("store: %s: %w", p, err)
		}
	}
	return nil
}

func (s *SQLite) migrate(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			driver_id TEXT NOT NULL,
			native_session_id TEXT NOT NULL DEFAULT '',
			cwd TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'idle',
			config_json TEXT NOT NULL DEFAULT '',
			last_seq INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS session_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			kind TEXT NOT NULL,
			payload_json TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			PRIMARY KEY (session_id, seq),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS pending_permissions (
			req_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			rpc_id_json TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			tool_json TEXT NOT NULL DEFAULT '',
			options_json TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			decision TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL DEFAULT '',
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS kv_settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS audit_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			detail_json TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS queued_messages (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			text TEXT NOT NULL,
			attachments TEXT NOT NULL DEFAULT '[]',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_queued_messages_session_seq ON queued_messages(session_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_updated_at ON sessions(updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_permissions_status ON pending_permissions(status, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_permissions_session ON pending_permissions(session_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_session ON audit_logs(session_id, id DESC)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	return nil
}

// DB exposes the underlying handle for diagnostics (read-only use).
func (s *SQLite) DB() *sql.DB { return s.db }

func (s *SQLite) Close() error { return s.db.Close() }

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func parseJSON(v string) json.RawMessage {
	if v == "" {
		return nil
	}
	return json.RawMessage(v)
}

func rawString(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	return string(raw)
}

func (s *SQLite) CreateSession(ctx context.Context, sess Session) error {
	if sess.ID == "" {
		return fmt.Errorf("store: session id required")
	}
	now := time.Now().UTC()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
	if sess.Status == "" {
		sess.Status = StatusIdle
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions
		(id, driver_id, native_session_id, cwd, title, status, config_json, last_seq, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.DriverID, sess.NativeSessionID, sess.Cwd, sess.Title, sess.Status,
		rawString(sess.Config), int64(sess.LastSeq), formatTime(sess.CreatedAt), formatTime(sess.UpdatedAt))
	if err != nil {
		if isUniqueViolation(err) {
			return ErrExists
		}
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

func (s *SQLite) scanSession(scanner interface{ Scan(...any) error }) (Session, error) {
	var (
		sess                 Session
		config, created, upd string
		lastSeq              int64
	)
	err := scanner.Scan(&sess.ID, &sess.DriverID, &sess.NativeSessionID, &sess.Cwd, &sess.Title,
		&sess.Status, &config, &lastSeq, &created, &upd)
	if err != nil {
		return Session{}, err
	}
	sess.Config = parseJSON(config)
	sess.LastSeq = uint64(lastSeq)
	sess.CreatedAt = parseTime(created)
	sess.UpdatedAt = parseTime(upd)
	return sess, nil
}

const sessionColumns = `id, driver_id, native_session_id, cwd, title, status, config_json, last_seq, created_at, updated_at`

func (s *SQLite) GetSession(ctx context.Context, id string) (Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id)
	sess, err := s.scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("store: get session: %w", err)
	}
	return sess, nil
}

func (s *SQLite) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionColumns+` FROM sessions ORDER BY updated_at DESC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list sessions: %w", err)
	}
	defer rows.Close()
	out := make([]Session, 0)
	for rows.Next() {
		sess, err := s.scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan session: %w", err)
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *SQLite) UpdateSession(ctx context.Context, id string, mutate func(*Session) error) (Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("store: begin update session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id)
	sess, err := s.scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("store: get session for update: %w", err)
	}
	if mutate != nil {
		if err := mutate(&sess); err != nil {
			return Session{}, err
		}
	}
	sess.ID = id
	sess.UpdatedAt = time.Now().UTC()
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET driver_id=?, native_session_id=?, cwd=?, title=?, status=?,
		config_json=?, last_seq=?, created_at=?, updated_at=? WHERE id=?`,
		sess.DriverID, sess.NativeSessionID, sess.Cwd, sess.Title, sess.Status,
		rawString(sess.Config), int64(sess.LastSeq), formatTime(sess.CreatedAt), formatTime(sess.UpdatedAt), id)
	if err != nil {
		return Session{}, fmt.Errorf("store: update session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("store: commit session: %w", err)
	}
	return sess, nil
}

func (s *SQLite) UpdateNativeSessionID(ctx context.Context, id, nativeSessionID string) (Session, error) {
	return s.UpdateSession(ctx, id, func(sess *Session) error {
		sess.NativeSessionID = nativeSessionID
		return nil
	})
}

func (s *SQLite) DeleteSession(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin delete session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_events WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete session events: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_permissions WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete session permissions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM queued_messages WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete session queued messages: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit delete session: %w", err)
	}
	return nil
}

func (s *SQLite) AppendEvent(ctx context.Context, sessionID, kind string, payload json.RawMessage) (Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, fmt.Errorf("store: begin append event: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var lastSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT last_seq FROM sessions WHERE id = ?`, sessionID).Scan(&lastSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Event{}, ErrNotFound
		}
		return Event{}, fmt.Errorf("store: load last seq: %w", err)
	}
	seq := uint64(lastSeq) + 1
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_events (session_id, seq, kind, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?)`, sessionID, int64(seq), kind, rawString(payload), formatTime(now)); err != nil {
		return Event{}, fmt.Errorf("store: insert event: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET last_seq = ?, updated_at = ? WHERE id = ?`,
		int64(seq), formatTime(now), sessionID); err != nil {
		return Event{}, fmt.Errorf("store: bump last seq: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Event{}, fmt.Errorf("store: commit event: %w", err)
	}
	return Event{SessionID: sessionID, Seq: seq, Kind: kind, Payload: cloneRaw(payload), CreatedAt: now}, nil
}

func (s *SQLite) ListEvents(ctx context.Context, sessionID string, afterSeq uint64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 500
	}
	if _, err := s.GetSession(ctx, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id, seq, kind, payload_json, created_at
		FROM session_events WHERE session_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
		sessionID, int64(afterSeq), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer rows.Close()
	out := make([]Event, 0)
	for rows.Next() {
		var (
			ev            Event
			seq           int64
			payload, when string
		)
		if err := rows.Scan(&ev.SessionID, &seq, &ev.Kind, &payload, &when); err != nil {
			return nil, fmt.Errorf("store: scan event: %w", err)
		}
		ev.Seq = uint64(seq)
		ev.Payload = parseJSON(payload)
		ev.CreatedAt = parseTime(when)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ListEventsBefore returns up to limit events with seq < beforeSeq (newest
// events when beforeSeq == 0), ascending, plus whether more remain.
func (s *SQLite) ListEventsBefore(ctx context.Context, sessionID string, beforeSeq uint64, limit int) ([]Event, bool, error) {
	if limit <= 0 {
		limit = 500
	}
	if _, err := s.GetSession(ctx, sessionID); err != nil {
		return nil, false, err
	}
	var rows *sql.Rows
	var err error
	if beforeSeq > 0 {
		rows, err = s.db.QueryContext(ctx, `SELECT session_id, seq, kind, payload_json, created_at
			FROM session_events WHERE session_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?`,
			sessionID, int64(beforeSeq), limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT session_id, seq, kind, payload_json, created_at
			FROM session_events WHERE session_id = ? ORDER BY seq DESC LIMIT ?`,
			sessionID, limit+1)
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: list events before: %w", err)
	}
	defer rows.Close()
	desc := make([]Event, 0, limit+1)
	for rows.Next() {
		var (
			ev            Event
			seq           int64
			payload, when string
		)
		if err := rows.Scan(&ev.SessionID, &seq, &ev.Kind, &payload, &when); err != nil {
			return nil, false, fmt.Errorf("store: scan event: %w", err)
		}
		ev.Seq = uint64(seq)
		ev.Payload = parseJSON(payload)
		ev.CreatedAt = parseTime(when)
		desc = append(desc, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	out := make([]Event, len(desc))
	for i := range desc {
		out[len(desc)-1-i] = desc[i]
	}
	return out, hasMore, nil
}

// ListUsageEvents returns every turn_done event joined with its session's
// driver id and title (plus the per-driver distinct session count).
func (s *SQLite) ListUsageEvents(ctx context.Context) ([]UsageEventRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.session_id, e.seq, e.kind, e.payload_json, e.created_at,
			s.driver_id, s.title,
			(SELECT COUNT(*)
			 FROM sessions s2
			 WHERE s2.driver_id = s.driver_id)
		FROM session_events e
		JOIN sessions s ON s.id = e.session_id
		WHERE e.kind = 'turn_done'
		ORDER BY e.created_at ASC, e.session_id ASC, e.seq ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list usage events: %w", err)
	}
	defer rows.Close()
	out := make([]UsageEventRow, 0)
	for rows.Next() {
		var (
			row           UsageEventRow
			seq           int64
			payload, when string
		)
		if err := rows.Scan(&row.SessionID, &seq, &row.Kind, &payload, &when, &row.DriverID, &row.Title, &row.SessionCount); err != nil {
			return nil, fmt.Errorf("store: scan usage event: %w", err)
		}
		row.Seq = uint64(seq)
		row.Payload = parseJSON(payload)
		row.CreatedAt = parseTime(when)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *SQLite) CreatePermission(ctx context.Context, p Permission) error {
	if p.ReqID == "" {
		return fmt.Errorf("store: permission req id required")
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.Status == "" {
		p.Status = PermissionPending
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pending_permissions
		(req_id, session_id, rpc_id_json, title, tool_json, options_json, status, decision, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ReqID, p.SessionID, rawString(p.RPCID), p.Title, rawString(p.Tool), rawString(p.Options),
		p.Status, p.Decision, formatTime(p.CreatedAt), formatTime(p.ExpiresAt))
	if err != nil {
		if isUniqueViolation(err) {
			return ErrExists
		}
		return fmt.Errorf("store: create permission: %w", err)
	}
	return nil
}

func scanPermission(scanner interface{ Scan(...any) error }) (Permission, error) {
	var (
		p                                  Permission
		rpcID, tool, options, created, exp string
	)
	err := scanner.Scan(&p.ReqID, &p.SessionID, &rpcID, &p.Title, &tool, &options, &p.Status, &p.Decision, &created, &exp)
	if err != nil {
		return Permission{}, err
	}
	p.RPCID = parseJSON(rpcID)
	p.Tool = parseJSON(tool)
	p.Options = parseJSON(options)
	p.CreatedAt = parseTime(created)
	p.ExpiresAt = parseTime(exp)
	return p, nil
}

const permissionColumns = `req_id, session_id, rpc_id_json, title, tool_json, options_json, status, decision, created_at, expires_at`

func (s *SQLite) GetPermission(ctx context.Context, reqID string) (Permission, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+permissionColumns+` FROM pending_permissions WHERE req_id = ?`, reqID)
	p, err := scanPermission(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Permission{}, ErrNotFound
	}
	if err != nil {
		return Permission{}, fmt.Errorf("store: get permission: %w", err)
	}
	return p, nil
}

func (s *SQLite) ListPermissions(ctx context.Context, sessionID, status string) ([]Permission, error) {
	query := `SELECT ` + permissionColumns + ` FROM pending_permissions WHERE 1=1`
	var args []any
	if sessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY created_at ASC, req_id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list permissions: %w", err)
	}
	defer rows.Close()
	out := make([]Permission, 0)
	for rows.Next() {
		p, err := scanPermission(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan permission: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLite) UpdatePermission(ctx context.Context, reqID, status, decision string) (Permission, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pending_permissions SET status = ?, decision = ? WHERE req_id = ?`,
		status, decision, reqID)
	if err != nil {
		return Permission{}, fmt.Errorf("store: update permission: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Permission{}, ErrNotFound
	}
	return s.GetPermission(ctx, reqID)
}

func (s *SQLite) ExpirePendingPermissions(ctx context.Context, now time.Time) ([]Permission, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin expire permissions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT `+permissionColumns+` FROM pending_permissions
		WHERE status = ? AND expires_at <> '' AND expires_at <= ? ORDER BY created_at ASC`,
		PermissionPending, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("store: select expiring permissions: %w", err)
	}
	var out []Permission
	for rows.Next() {
		p, err := scanPermission(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan expiring permission: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range out {
		if _, err := tx.ExecContext(ctx, `UPDATE pending_permissions SET status = ?, decision = ? WHERE req_id = ? AND status = ?`,
			PermissionExpired, "timeout", out[i].ReqID, PermissionPending); err != nil {
			return nil, fmt.Errorf("store: expire permission: %w", err)
		}
		out[i].Status = PermissionExpired
		out[i].Decision = "timeout"
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit expire permissions: %w", err)
	}
	return out, nil
}

func (s *SQLite) CountPending(ctx context.Context, sessionID string) (int, error) {
	query := `SELECT COUNT(*) FROM pending_permissions WHERE status = ?`
	args := []any{PermissionPending}
	if sessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count pending: %w", err)
	}
	return n, nil
}

func (s *SQLite) GetSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv_settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: get setting: %w", err)
	}
	return value, nil
}

func (s *SQLite) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv_settings (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, formatTime(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("store: set setting: %w", err)
	}
	return nil
}

func (s *SQLite) AppendAuditLog(ctx context.Context, entry AuditLog) (AuditLog, error) {
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO audit_logs (session_id, action, detail_json, created_at) VALUES (?, ?, ?, ?)`,
		entry.SessionID, entry.Action, rawString(entry.Detail), formatTime(entry.CreatedAt))
	if err != nil {
		return AuditLog{}, fmt.Errorf("store: append audit log: %w", err)
	}
	entry.ID, _ = res.LastInsertId()
	entry.Detail = cloneRaw(entry.Detail)
	return entry, nil
}

func (s *SQLite) ListAuditLogs(ctx context.Context, sessionID string, limit int) ([]AuditLog, error) {
	if limit <= 0 {
		limit = 200
	}
	query := `SELECT id, session_id, action, detail_json, created_at FROM audit_logs WHERE 1=1`
	var args []any
	if sessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list audit logs: %w", err)
	}
	defer rows.Close()
	out := make([]AuditLog, 0)
	for rows.Next() {
		var (
			a            AuditLog
			detail, when string
		)
		if err := rows.Scan(&a.ID, &a.SessionID, &a.Action, &detail, &when); err != nil {
			return nil, fmt.Errorf("store: scan audit log: %w", err)
		}
		a.Detail = parseJSON(detail)
		a.CreatedAt = parseTime(when)
		out = append(out, a)
	}
	return out, rows.Err()
}

const queuedColumns = `id, session_id, text, attachments, created_at, updated_at`

func scanQueuedMessage(scanner interface{ Scan(...any) error }) (QueuedMessage, error) {
	var (
		q              QueuedMessage
		attachments    string
		created, updat string
	)
	if err := scanner.Scan(&q.ID, &q.SessionID, &q.Text, &attachments, &created, &updat); err != nil {
		return QueuedMessage{}, err
	}
	if attachments == "" {
		attachments = "[]"
	}
	q.Attachments = json.RawMessage(attachments)
	q.CreatedAt = parseTime(created)
	q.UpdatedAt = parseTime(updat)
	return q, nil
}

func (s *SQLite) ListQueuedMessages(ctx context.Context, sessionID string) ([]QueuedMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+queuedColumns+` FROM queued_messages
		WHERE session_id = ? ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list queued messages: %w", err)
	}
	defer rows.Close()
	out := make([]QueuedMessage, 0)
	for rows.Next() {
		q, err := scanQueuedMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan queued message: %w", err)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func (s *SQLite) EnqueueMessage(ctx context.Context, msg QueuedMessage) (QueuedMessage, error) {
	now := time.Now().UTC()
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = now
	}
	msg.UpdatedAt = msg.CreatedAt
	if msg.ID == "" {
		msg.ID = newQueueID()
	}
	attachments := rawString(msg.Attachments)
	if strings.TrimSpace(attachments) == "" {
		attachments = "[]"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QueuedMessage{}, fmt.Errorf("store: begin enqueue message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var seq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM queued_messages WHERE session_id = ?`, msg.SessionID).Scan(&seq); err != nil {
		return QueuedMessage{}, fmt.Errorf("store: next queue seq: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO queued_messages
		(id, session_id, seq, text, attachments, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.SessionID, seq, msg.Text, attachments, formatTime(msg.CreatedAt), formatTime(msg.UpdatedAt)); err != nil {
		return QueuedMessage{}, fmt.Errorf("store: insert queued message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, fmt.Errorf("store: commit queued message: %w", err)
	}
	msg.Attachments = json.RawMessage(attachments)
	return msg, nil
}

func (s *SQLite) getQueuedMessage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, sessionID, id string) (QueuedMessage, error) {
	row := q.QueryRowContext(ctx, `SELECT `+queuedColumns+` FROM queued_messages WHERE session_id = ? AND id = ?`, sessionID, id)
	msg, err := scanQueuedMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return QueuedMessage{}, ErrNotFound
	}
	if err != nil {
		return QueuedMessage{}, fmt.Errorf("store: get queued message: %w", err)
	}
	return msg, nil
}

func (s *SQLite) UpdateQueuedMessage(ctx context.Context, sessionID, id, text string) (QueuedMessage, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE queued_messages SET text = ?, updated_at = ? WHERE session_id = ? AND id = ?`,
		text, formatTime(time.Now().UTC()), sessionID, id)
	if err != nil {
		return QueuedMessage{}, fmt.Errorf("store: update queued message: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return QueuedMessage{}, ErrNotFound
	}
	return s.getQueuedMessage(ctx, s.db, sessionID, id)
}

func (s *SQLite) DeleteQueuedMessage(ctx context.Context, sessionID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM queued_messages WHERE session_id = ? AND id = ?`, sessionID, id)
	if err != nil {
		return fmt.Errorf("store: delete queued message: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLite) PopNextQueuedMessage(ctx context.Context, sessionID string) (QueuedMessage, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: begin pop queued message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `SELECT `+queuedColumns+` FROM queued_messages
		WHERE session_id = ? ORDER BY seq ASC LIMIT 1`, sessionID)
	msg, err := scanQueuedMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return QueuedMessage{}, false, nil
	}
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: select queued message: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM queued_messages WHERE id = ?`, msg.ID); err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: pop queued message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: commit pop queued message: %w", err)
	}
	return msg, true, nil
}

func (s *SQLite) PopQueuedMessageByID(ctx context.Context, sessionID, id string) (QueuedMessage, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: begin pop queued message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `SELECT `+queuedColumns+` FROM queued_messages WHERE session_id = ? AND id = ?`, sessionID, id)
	msg, err := scanQueuedMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return QueuedMessage{}, false, nil
	}
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: select queued message: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM queued_messages WHERE id = ?`, msg.ID); err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: pop queued message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, false, fmt.Errorf("store: commit pop queued message: %w", err)
	}
	return msg, true, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint")
}
