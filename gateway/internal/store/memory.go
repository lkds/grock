package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Memory is an in-memory Store implementation for M1.
type Memory struct {
	mu        sync.RWMutex
	sessions  map[string]*Session
	events    map[string][]Event
	perms     map[string]*Permission
	settings  map[string]string
	audits    []AuditLog
	nextAudit int64
	queued    map[string][]QueuedMessage
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{
		sessions: make(map[string]*Session),
		events:   make(map[string][]Event),
		perms:    make(map[string]*Permission),
		settings: make(map[string]string),
		queued:   make(map[string][]QueuedMessage),
	}
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func (m *Memory) CreateSession(ctx context.Context, s Session) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if s.ID == "" {
		return fmt.Errorf("store: session id required")
	}
	now := time.Now().UTC()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = s.CreatedAt
	}
	if s.Status == "" {
		s.Status = StatusIdle
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[s.ID]; exists {
		return ErrExists
	}
	m.sessions[s.ID] = cloneSession(&s)
	m.events[s.ID] = nil
	return nil
}

func (m *Memory) GetSession(ctx context.Context, id string) (Session, error) {
	if err := ctxErr(ctx); err != nil {
		return Session{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return *cloneSession(s), nil
}

func (m *Memory) ListSessions(ctx context.Context) ([]Session, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	out := make([]Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, *cloneSession(s))
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func (m *Memory) UpdateSession(ctx context.Context, id string, mutate func(*Session) error) (Session, error) {
	if err := ctxErr(ctx); err != nil {
		return Session{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	work := cloneSession(s)
	if mutate != nil {
		if err := mutate(work); err != nil {
			return Session{}, err
		}
	}
	work.ID = id
	work.UpdatedAt = time.Now().UTC()
	m.sessions[id] = work
	return *cloneSession(work), nil
}

func (m *Memory) UpdateNativeSessionID(ctx context.Context, id, nativeSessionID string) (Session, error) {
	return m.UpdateSession(ctx, id, func(s *Session) error {
		s.NativeSessionID = nativeSessionID
		return nil
	})
}

func (m *Memory) DeleteSession(ctx context.Context, id string) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[id]; !ok {
		return ErrNotFound
	}
	delete(m.sessions, id)
	delete(m.events, id)
	delete(m.queued, id)
	for reqID, p := range m.perms {
		if p.SessionID == id {
			delete(m.perms, reqID)
		}
	}
	return nil
}

func (m *Memory) AppendEvent(ctx context.Context, sessionID, kind string, payload json.RawMessage) (Event, error) {
	if err := ctxErr(ctx); err != nil {
		return Event{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return Event{}, ErrNotFound
	}
	s.LastSeq++
	now := time.Now().UTC()
	s.UpdatedAt = now
	ev := Event{
		SessionID: sessionID,
		Seq:       s.LastSeq,
		Kind:      kind,
		Payload:   cloneRaw(payload),
		CreatedAt: now,
	}
	m.events[sessionID] = append(m.events[sessionID], ev)
	return ev, nil
}

func (m *Memory) ListEvents(ctx context.Context, sessionID string, afterSeq uint64, limit int) ([]Event, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 500
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return nil, ErrNotFound
	}
	all := m.events[sessionID]
	out := make([]Event, 0, min(limit, len(all)))
	for _, ev := range all {
		if ev.Seq <= afterSeq {
			continue
		}
		out = append(out, Event{
			SessionID: ev.SessionID,
			Seq:       ev.Seq,
			Kind:      ev.Kind,
			Payload:   cloneRaw(ev.Payload),
			CreatedAt: ev.CreatedAt,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListEventsBefore returns the window ending just before beforeSeq (or the
// newest events when beforeSeq is 0) in ascending seq order.
func (m *Memory) ListEventsBefore(ctx context.Context, sessionID string, beforeSeq uint64, limit int) ([]Event, bool, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, false, err
	}
	if limit <= 0 {
		limit = 500
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return nil, false, ErrNotFound
	}
	all := m.events[sessionID]
	end := len(all)
	if beforeSeq > 0 {
		end = sort.Search(len(all), func(i int) bool { return all[i].Seq >= beforeSeq })
	}
	start := end - limit
	if start < 0 {
		start = 0
	}
	out := make([]Event, 0, end-start)
	for _, ev := range all[start:end] {
		out = append(out, Event{
			SessionID: ev.SessionID,
			Seq:       ev.Seq,
			Kind:      ev.Kind,
			Payload:   cloneRaw(ev.Payload),
			CreatedAt: ev.CreatedAt,
		})
	}
	return out, start > 0, nil
}

// ListUsageEvents returns every turn_done event joined with its session's
// driver id and title (plus the per-driver distinct session count).
func (m *Memory) ListUsageEvents(ctx context.Context) ([]UsageEventRow, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	// Count all sessions per driver first; every returned row repeats its
	// driver's denominator.
	driverSessions := make(map[string]int)
	for _, sess := range m.sessions {
		driverSessions[sess.DriverID]++
	}

	out := make([]UsageEventRow, 0)
	for id, events := range m.events {
		sess, ok := m.sessions[id]
		if !ok {
			continue
		}
		for _, ev := range events {
			if ev.Kind != "turn_done" {
				continue
			}
			out = append(out, UsageEventRow{
				SessionID:    ev.SessionID,
				DriverID:     sess.DriverID,
				Title:        sess.Title,
				Seq:          ev.Seq,
				Kind:         ev.Kind,
				Payload:      cloneRaw(ev.Payload),
				CreatedAt:    ev.CreatedAt,
				SessionCount: driverSessions[sess.DriverID],
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

func (m *Memory) CreatePermission(ctx context.Context, p Permission) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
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
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.perms[p.ReqID]; exists {
		return ErrExists
	}
	m.perms[p.ReqID] = clonePermission(&p)
	return nil
}

func (m *Memory) GetPermission(ctx context.Context, reqID string) (Permission, error) {
	if err := ctxErr(ctx); err != nil {
		return Permission{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.perms[reqID]
	if !ok {
		return Permission{}, ErrNotFound
	}
	return *clonePermission(p), nil
}

func (m *Memory) ListPermissions(ctx context.Context, sessionID, status string) ([]Permission, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	out := make([]Permission, 0)
	for _, p := range m.perms {
		if sessionID != "" && p.SessionID != sessionID {
			continue
		}
		if status != "" && p.Status != status {
			continue
		}
		out = append(out, *clonePermission(p))
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ReqID < out[j].ReqID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (m *Memory) UpdatePermission(ctx context.Context, reqID, status, decision string) (Permission, error) {
	if err := ctxErr(ctx); err != nil {
		return Permission{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.perms[reqID]
	if !ok {
		return Permission{}, ErrNotFound
	}
	p.Status = status
	p.Decision = decision
	return *clonePermission(p), nil
}

func (m *Memory) ExpirePendingPermissions(ctx context.Context, now time.Time) ([]Permission, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Permission
	for _, p := range m.perms {
		if p.Status != PermissionPending || p.ExpiresAt.IsZero() || p.ExpiresAt.After(now) {
			continue
		}
		p.Status = PermissionExpired
		p.Decision = "timeout"
		out = append(out, *clonePermission(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *Memory) CountPending(ctx context.Context, sessionID string) (int, error) {
	if err := ctxErr(ctx); err != nil {
		return 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, p := range m.perms {
		if p.Status == PermissionPending && (sessionID == "" || p.SessionID == sessionID) {
			n++
		}
	}
	return n, nil
}

func (m *Memory) GetSetting(ctx context.Context, key string) (string, error) {
	if err := ctxErr(ctx); err != nil {
		return "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.settings[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (m *Memory) SetSetting(ctx context.Context, key, value string) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings[key] = value
	return nil
}

func (m *Memory) AppendAuditLog(ctx context.Context, entry AuditLog) (AuditLog, error) {
	if err := ctxErr(ctx); err != nil {
		return AuditLog{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextAudit++
	entry.ID = m.nextAudit
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	entry.Detail = cloneRaw(entry.Detail)
	m.audits = append(m.audits, entry)
	return entry, nil
}

func (m *Memory) ListAuditLogs(ctx context.Context, sessionID string, limit int) ([]AuditLog, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AuditLog, 0, min(limit, len(m.audits)))
	for i := len(m.audits) - 1; i >= 0 && len(out) < limit; i-- {
		a := m.audits[i]
		if sessionID != "" && a.SessionID != sessionID {
			continue
		}
		a.Detail = cloneRaw(a.Detail)
		out = append(out, a)
	}
	// newest first
	return out, nil
}

// Close implements Store.
func (m *Memory) ListQueuedMessages(ctx context.Context, sessionID string) ([]QueuedMessage, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	items := m.queued[sessionID]
	out := make([]QueuedMessage, 0, len(items))
	for _, it := range items {
		out = append(out, *cloneQueuedMessage(&it))
	}
	return out, nil
}

func (m *Memory) EnqueueMessage(ctx context.Context, msg QueuedMessage) (QueuedMessage, error) {
	if err := ctxErr(ctx); err != nil {
		return QueuedMessage{}, err
	}
	now := time.Now().UTC()
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = now
	}
	msg.UpdatedAt = msg.CreatedAt
	if msg.ID == "" {
		msg.ID = newQueueID()
	}
	if len(msg.Attachments) == 0 {
		msg.Attachments = json.RawMessage("[]")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queued[msg.SessionID] = append(m.queued[msg.SessionID], *cloneQueuedMessage(&msg))
	return *cloneQueuedMessage(&msg), nil
}

func (m *Memory) UpdateQueuedMessage(ctx context.Context, sessionID, id, text string) (QueuedMessage, error) {
	if err := ctxErr(ctx); err != nil {
		return QueuedMessage{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.queued[sessionID]
	for i := range items {
		if items[i].ID == id {
			items[i].Text = text
			items[i].UpdatedAt = time.Now().UTC()
			m.queued[sessionID] = items
			return *cloneQueuedMessage(&items[i]), nil
		}
	}
	return QueuedMessage{}, ErrNotFound
}

func (m *Memory) DeleteQueuedMessage(ctx context.Context, sessionID, id string) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.queued[sessionID]
	for i := range items {
		if items[i].ID == id {
			m.queued[sessionID] = append(items[:i:i], items[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *Memory) PopNextQueuedMessage(ctx context.Context, sessionID string) (QueuedMessage, bool, error) {
	if err := ctxErr(ctx); err != nil {
		return QueuedMessage{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.queued[sessionID]
	if len(items) == 0 {
		return QueuedMessage{}, false, nil
	}
	item := items[0]
	m.queued[sessionID] = append([]QueuedMessage(nil), items[1:]...)
	return *cloneQueuedMessage(&item), true, nil
}

func (m *Memory) PopQueuedMessageByID(ctx context.Context, sessionID, id string) (QueuedMessage, bool, error) {
	if err := ctxErr(ctx); err != nil {
		return QueuedMessage{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.queued[sessionID]
	for i := range items {
		if items[i].ID == id {
			item := items[i]
			m.queued[sessionID] = append(items[:i:i], items[i+1:]...)
			return *cloneQueuedMessage(&item), true, nil
		}
	}
	return QueuedMessage{}, false, nil
}

func (m *Memory) Close() error { return nil }

func cloneSession(s *Session) *Session {
	if s == nil {
		return nil
	}
	c := *s
	c.Config = cloneRaw(s.Config)
	return &c
}

func clonePermission(p *Permission) *Permission {
	if p == nil {
		return nil
	}
	c := *p
	c.RPCID = cloneRaw(p.RPCID)
	c.Tool = cloneRaw(p.Tool)
	c.Options = cloneRaw(p.Options)
	return &c
}

func cloneQueuedMessage(q *QueuedMessage) *QueuedMessage {
	if q == nil {
		return nil
	}
	c := *q
	c.Attachments = cloneRaw(q.Attachments)
	return &c
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}
