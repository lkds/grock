package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/permission"
	"grock/gateway/internal/store"
)

const (
	kindUserMessage        = "user_msg"
	kindPermissionResolved = "permission_resolved"
	deltaFlushInterval     = 200 * time.Millisecond
	deltaFlushBytes        = 512
)

type deltaBuffer struct {
	kind  string
	text  strings.Builder
	bytes int
	timer *time.Timer
}

// emitUnified feeds one driver event into the session stream. Deltas are
// broadcast immediately and coalesced for durable storage; every other event
// flushes pending deltas first so persisted order matches wire order.
func (s *Server) emitUnified(sessionID string, ev driver.UnifiedEvent) {
	stream := s.hub.Stream(sessionID)
	stream.mu.Lock()
	defer stream.mu.Unlock()

	switch ev.Kind {
	case driver.KindTextDelta, driver.KindThoughtDelta:
		s.broadcastLocked(stream, wsFrame{
			Type:      "delta",
			SessionID: sessionID,
			Kind:      ev.Kind,
			Payload:   ev.Payload,
			Time:      time.Now().UnixMilli(),
		})
		s.bufferDeltaLocked(sessionID, stream, ev)
	default:
		s.flushLocked(sessionID, stream)
		s.persistUnifiedLocked(sessionID, stream, ev)
	}
}

func (s *Server) bufferDeltaLocked(sessionID string, stream *sessionStream, ev driver.UnifiedEvent) {
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil || payload.Text == "" {
		return
	}
	if stream.delta != nil && stream.delta.kind != ev.Kind {
		s.flushLocked(sessionID, stream)
	}
	if stream.delta == nil {
		stream.delta = &deltaBuffer{kind: ev.Kind}
	}
	stream.delta.text.WriteString(payload.Text)
	stream.delta.bytes += len(payload.Text)
	if stream.delta.bytes >= deltaFlushBytes {
		s.flushLocked(sessionID, stream)
		return
	}
	if stream.delta.timer == nil {
		stream.delta.timer = time.AfterFunc(deltaFlushInterval, func() { s.flushSession(sessionID) })
	}
}

func (s *Server) flushSession(sessionID string) {
	s.hub.mu.RLock()
	stream := s.hub.streams[sessionID]
	s.hub.mu.RUnlock()
	if stream == nil {
		return
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	s.flushLocked(sessionID, stream)
}

func (s *Server) flushLocked(sessionID string, stream *sessionStream) {
	buf := stream.delta
	if buf == nil {
		return
	}
	stream.delta = nil
	if buf.timer != nil {
		buf.timer.Stop()
	}
	text := buf.text.String()
	if text == "" {
		return
	}
	kind := "text"
	if buf.kind == driver.KindThoughtDelta {
		kind = "thought"
	}
	payload, _ := json.Marshal(map[string]string{"text": text})
	event, err := s.store.AppendEvent(context.Background(), sessionID, kind, payload)
	if err != nil {
		s.log.Printf("append coalesced %s for %s: %v", kind, sessionID, err)
		return
	}
	// Tell online clients which persisted seq the already-rendered deltas map
	// to, so their lastSeq advances without re-rendering the text.
	s.broadcastLocked(stream, wsFrame{
		Type:      "seq_sync",
		SessionID: sessionID,
		Seq:       event.Seq,
		Kind:      buf.kind,
		Time:      time.Now().UnixMilli(),
	})
}

func (s *Server) persistUnifiedLocked(sessionID string, stream *sessionStream, ev driver.UnifiedEvent) {
	payload := ev.Payload
	switch ev.Kind {
	case driver.KindPermissionRequest:
		payload = s.preparePermissionLocked(sessionID, payload)
	case driver.KindSessionInfo:
		s.syncSessionTitle(sessionID, payload)
	case driver.KindNativeSessionBound:
		s.bindNativeSession(sessionID, payload)
	}
	event, err := s.store.AppendEvent(context.Background(), sessionID, ev.Kind, payload)
	if err != nil {
		s.log.Printf("append %s for %s: %v", ev.Kind, sessionID, err)
		return
	}

	// Update the visible status before broadcasting so a client that reacts
	// to the frame and re-fetches the session never sees a stale status.
	switch ev.Kind {
	case driver.KindPermissionRequest:
		s.markSessionStatus(sessionID, store.StatusWaitingPermission, false)
	case driver.KindTurnDone:
		s.markSessionStatus(sessionID, store.StatusIdle, false)
	}

	frameType := "event"
	switch ev.Kind {
	case driver.KindPermissionRequest:
		frameType = "permission_request"
	case driver.KindTurnDone:
		frameType = "turn_done"
	}
	s.broadcastLocked(stream, wsFrame{
		Type:      frameType,
		SessionID: sessionID,
		Seq:       event.Seq,
		Kind:      ev.Kind,
		Payload:   payload,
		Time:      time.Now().UnixMilli(),
	})

	switch ev.Kind {
	case driver.KindPermissionRequest:
		if perm, err := s.permissionFromPayload(payload); err == nil {
			s.notifyPermission(perm)
		}
	case driver.KindTurnDone:
		// Only ping when the session truly settles into idle; intermediate
		// queued/steered turns keep the client busy in-place.
		if s.shouldNotifyTurnDone(sessionID) {
			s.notifyTurnDone(sessionID)
		}
	}
}

// appendEvent persists a non-delta event and broadcasts it.
func (s *Server) appendEvent(sessionID, kind string, payload json.RawMessage) {
	_, _ = s.appendEventValue(sessionID, kind, payload)
}

// appendEventValue is appendEvent with an error return.
func (s *Server) appendEventValue(sessionID, kind string, payload json.RawMessage) (store.Event, error) {
	stream := s.hub.Stream(sessionID)
	stream.mu.Lock()
	defer stream.mu.Unlock()
	s.flushLocked(sessionID, stream)
	event, err := s.store.AppendEvent(context.Background(), sessionID, kind, payload)
	if err != nil {
		return store.Event{}, err
	}
	frameType := "event"
	if kind == driver.KindTurnDone {
		frameType = "turn_done"
	}
	s.broadcastLocked(stream, wsFrame{
		Type:      frameType,
		SessionID: sessionID,
		Seq:       event.Seq,
		Kind:      kind,
		Payload:   payload,
		Time:      time.Now().UnixMilli(),
	})
	return event, nil
}

func (s *Server) broadcastLocked(stream *sessionStream, frame wsFrame) {
	data, err := json.Marshal(frame)
	if err != nil {
		return
	}
	for c := range stream.clients {
		if c.backfilling {
			// The connection is replaying history outside stream.mu. Buffer
			// live frames so they can be appended in order afterwards.
			c.pendingLive = append(c.pendingLive, frame)
			continue
		}
		c.enqueue(data)
	}
}

func (s *Server) markSessionStatus(sessionID, status string, broadcast bool) store.Session {
	sess, err := s.store.UpdateSession(context.Background(), sessionID, func(ss *store.Session) error {
		ss.Status = status
		return nil
	})
	if err != nil {
		s.log.Printf("mark session %s %s: %v", sessionID, status, err)
		return store.Session{}
	}
	if broadcast {
		s.appendEvent(sessionID, kindSessionStatus, mustJSON(map[string]string{"status": status}))
	}
	return sess
}

func (s *Server) syncSessionTitle(sessionID string, payload json.RawMessage) {
	var info struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(payload, &info); err != nil || strings.TrimSpace(info.Title) == "" {
		return
	}
	if _, err := s.store.UpdateSession(context.Background(), sessionID, func(ss *store.Session) error {
		ss.Title = strings.TrimSpace(info.Title)
		return nil
	}); err != nil {
		s.log.Printf("sync title for %s: %v", sessionID, err)
	}
}

func (s *Server) bindNativeSession(sessionID string, payload json.RawMessage) {
	var bound struct {
		NativeSessionID string `json:"nativeSessionId"`
	}
	if err := json.Unmarshal(payload, &bound); err != nil || strings.TrimSpace(bound.NativeSessionID) == "" {
		return
	}
	sess, err := s.store.UpdateNativeSessionID(context.Background(), sessionID, bound.NativeSessionID)
	if err != nil {
		s.log.Printf("bind native session %s: %v", sessionID, err)
		return
	}
	// Mark the *driver* native id as loaded, keyed by the driver that owns the
	// session (not by the gateway session id), so restart recovery can tell
	// which native sessions are already live in a driver process.
	s.markNativeLoaded(sess.DriverID, bound.NativeSessionID)
	s.cacheNativeSessionID(sess.DriverID, bound.NativeSessionID, sess.ID)
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

// ---- permissions -------------------------------------------------------

func (s *Server) preparePermissionLocked(sessionID string, payload json.RawMessage) json.RawMessage {
	var p permissionRequestPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		s.log.Printf("bad permission payload for %s: %v", sessionID, err)
		return payload
	}
	p.SessionID = sessionID
	title := permissionTitle(p.ToolCall)
	if p.Options == nil {
		p.Options = json.RawMessage(`[]`)
	}
	for attempt := 0; attempt < 5; attempt++ {
		if strings.TrimSpace(p.ReqID) == "" || attempt > 0 {
			p.ReqID = newPermissionReqID()
		}
		perm := store.Permission{
			ReqID:     p.ReqID,
			SessionID: sessionID,
			RPCID:     p.RPCID,
			Title:     title,
			Tool:      p.ToolCall,
			Options:   p.Options,
			Status:    store.PermissionPending,
			CreatedAt: time.Now().UTC(),
			ExpiresAt: time.Now().UTC().Add(s.permHub.Timeout()),
		}
		err := s.store.CreatePermission(context.Background(), perm)
		if err == nil {
			out, _ := json.Marshal(p)
			_, _ = s.store.AppendAuditLog(context.Background(), store.AuditLog{
				SessionID: sessionID,
				Action:    "permission_created",
				Detail:    mustJSON(map[string]string{"reqId": perm.ReqID, "title": perm.Title, "sessionId": sessionID}),
			})
			return out
		}
		if !errors.Is(err, store.ErrExists) {
			s.log.Printf("create permission %s: %v", p.ReqID, err)
			return payload
		}
		if strings.TrimSpace(p.ReqID) == "" {
			continue
		}
		// Collision with an old reqId after a restart: force a fresh one.
		p.ReqID = ""
	}
	return payload
}

func (s *Server) permissionFromPayload(payload json.RawMessage) (store.Permission, error) {
	var p permissionRequestPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return store.Permission{}, err
	}
	return s.store.GetPermission(context.Background(), p.ReqID)
}

func permissionTitle(tool json.RawMessage) string {
	if len(tool) == 0 {
		return "permission request"
	}
	var tc struct {
		Title      string `json:"title"`
		Name       string `json:"name"`
		ToolCallID string `json:"toolCallId"`
	}
	if err := json.Unmarshal(tool, &tc); err != nil {
		return "permission request"
	}
	switch {
	case tc.Title != "":
		return tc.Title
	case tc.Name != "":
		return tc.Name
	case tc.ToolCallID != "":
		return tc.ToolCallID
	default:
		return "permission request"
	}
}

func newPermissionReqID() string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("perm_%d", time.Now().UnixNano())
	}
	return "perm_" + hex.EncodeToString(b[:])
}

// decidePermission is shared by REST and WebSocket clients. It returns the
// resolved permission and whether the call was an idempotent replay.
func (s *Server) decidePermission(ctx context.Context, reqID, optionID string, cancelled bool) (store.Permission, bool, error) {
	s.permMu.Lock()
	defer s.permMu.Unlock()

	perm, err := s.store.GetPermission(ctx, reqID)
	if err != nil {
		return store.Permission{}, false, fmt.Errorf("%w: %s", errPermissionNotFound, reqID)
	}
	if perm.Status != store.PermissionPending {
		return perm, true, nil
	}
	optionID = strings.TrimSpace(optionID)
	if !cancelled && optionID == "" {
		return store.Permission{}, false, errInvalidDecision
	}
	sess, err := s.store.GetSession(ctx, perm.SessionID)
	if err != nil {
		return store.Permission{}, false, fmt.Errorf("session for permission: %w", err)
	}
	drv, ok := s.registry.Get(sess.DriverID)
	if !ok {
		return store.Permission{}, false, errors.New("driver no longer registered")
	}
	if err := drv.RespondPermission(ctx, sess.NativeSessionID, perm.RPCID, optionID, cancelled); err != nil {
		return store.Permission{}, false, fmt.Errorf("respond permission: %w", err)
	}
	status, decision := permissionOutcome(perm.Options, optionID, cancelled)
	updated, err := s.store.UpdatePermission(ctx, reqID, status, decision)
	if err != nil {
		return store.Permission{}, false, err
	}
	_, _ = s.store.AppendAuditLog(ctx, store.AuditLog{
		SessionID: perm.SessionID,
		Action:    "permission_decided",
		Detail:    mustJSON(map[string]string{"reqId": reqID, "optionId": optionID, "status": status, "decision": decision}),
	})
	// Re-read: a fast turn_done may have already moved the session to idle
	// while we were waiting for the ACP response.
	if fresh, ferr := s.store.GetSession(ctx, perm.SessionID); ferr == nil && fresh.Status == store.StatusWaitingPermission {
		s.markSessionStatus(perm.SessionID, store.StatusRunning, true)
	}
	s.appendEvent(perm.SessionID, kindPermissionResolved, mustJSON(map[string]any{
		"reqId":    updated.ReqID,
		"status":   updated.Status,
		"decision": updated.Decision,
	}))
	return updated, false, nil
}

// permissionOutcome maps a selected ACP option to a store status. Reject
// options (reject_once / reject_always, or ids containing deny/reject) are
// recorded as denied, not approved.
func permissionOutcome(options json.RawMessage, optionID string, cancelled bool) (string, string) {
	if cancelled {
		return store.PermissionCancelled, "cancelled"
	}
	kind := ""
	var opts []struct {
		OptionID string `json:"optionId"`
		Kind     string `json:"kind"`
	}
	if len(options) > 0 && json.Unmarshal(options, &opts) == nil {
		for _, o := range opts {
			if o.OptionID == optionID {
				kind = strings.ToLower(o.Kind)
				break
			}
		}
	}
	lowerID := strings.ToLower(optionID)
	if strings.Contains(kind, "reject") || strings.Contains(kind, "deny") ||
		strings.Contains(lowerID, "deny") || strings.Contains(lowerID, "reject") {
		return store.PermissionDenied, optionID
	}
	return store.PermissionApproved, optionID
}

// expirePermissionFromHub serializes timeout expiry with interactive decisions.
func (s *Server) expirePermissionFromHub(ctx context.Context, p store.Permission) (store.Permission, bool, error) {
	s.permMu.Lock()
	defer s.permMu.Unlock()

	perm, err := s.store.GetPermission(ctx, p.ReqID)
	if err != nil {
		return store.Permission{}, false, err
	}
	if perm.Status != store.PermissionPending {
		return perm, false, nil
	}
	sess, err := s.store.GetSession(ctx, perm.SessionID)
	if err == nil {
		if drv, ok := s.registry.Get(sess.DriverID); ok {
			if err := drv.RespondPermission(ctx, sess.NativeSessionID, perm.RPCID, "", true); err != nil &&
				!errors.Is(err, driver.ErrPermissionNotFound) {
				s.log.Printf("auto-cancel permission %s: %v", perm.ReqID, err)
			}
		}
	}
	updated, err := s.store.UpdatePermission(ctx, perm.ReqID, store.PermissionExpired, "timeout")
	if err != nil {
		return store.Permission{}, false, err
	}
	_, _ = s.store.AppendAuditLog(ctx, store.AuditLog{
		SessionID: perm.SessionID,
		Action:    "permission_expired",
		Detail:    mustJSON(map[string]string{"reqId": perm.ReqID, "status": updated.Status, "decision": updated.Decision}),
	})
	if fresh, ferr := s.store.GetSession(ctx, perm.SessionID); ferr == nil && fresh.Status == store.StatusWaitingPermission {
		s.markSessionStatus(perm.SessionID, store.StatusRunning, true)
	}
	s.appendEvent(perm.SessionID, kindPermissionResolved, mustJSON(map[string]any{
		"reqId": updated.ReqID, "status": updated.Status, "decision": updated.Decision,
	}))
	return updated, true, nil
}

// ---- push notifications ------------------------------------------------

func (s *Server) notifyPermission(perm store.Permission) {
	s.notifyWG.Add(1)
	go func() {
		defer s.notifyWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cfg, err := s.notifier.LoadPushConfig(ctx)
		if err != nil || !cfg.Enabled || !cfg.NotifyOnPermission {
			return
		}
		if s.hub.Count(perm.SessionID) > 0 {
			timer := time.NewTimer(time.Duration(cfg.DelaySeconds) * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-s.shutdownCh:
				return
			}
			current, err := s.store.GetPermission(ctx, perm.ReqID)
			if err != nil || current.Status != store.PermissionPending {
				return
			}
		}
		online := s.hub.Count(perm.SessionID) > 0
		body := perm.Title
		if online {
			body += "（在线审批等待超时，已补发推送）"
		}
		if _, err := s.notifier.Send(ctx, permission.Notification{
			Event:     "permission_request",
			SessionID: perm.SessionID,
			ReqID:     perm.ReqID,
			Title:     "Grock 待审批: " + perm.Title,
			Body:      body,
			Timestamp: time.Now().UTC(),
		}); err != nil {
			s.log.Printf("push permission %s: %v", perm.ReqID, err)
			return
		}
		_, _ = s.store.AppendAuditLog(ctx, store.AuditLog{
			SessionID: perm.SessionID,
			Action:    "permission_notified",
			Detail:    mustJSON(map[string]string{"reqId": perm.ReqID}),
		})
	}()
}

func (s *Server) notifyTurnDone(sessionID string) {
	s.notifyWG.Add(1)
	go func() {
		defer s.notifyWG.Done()
		// A user actively watching this session already gets the live
		// turn_done frame in the chat; only push out-of-band when offline.
		if s.hub.Count(sessionID) > 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cfg, err := s.notifier.LoadPushConfig(ctx)
		if err != nil || !cfg.Enabled || !cfg.NotifyOnTurnDone {
			return
		}
		sess, err := s.store.GetSession(ctx, sessionID)
		if err != nil {
			return
		}
		_, _ = s.notifier.Send(ctx, permission.Notification{
			Event:     "turn_done",
			SessionID: sessionID,
			Title:     "Grock 回合完成",
			Body:      sess.Title,
			Timestamp: time.Now().UTC(),
		})
	}()
}

// ---- loaded native session tracking (restart recovery) -----------------

func nativeKey(driverID, nativeID string) string { return driverID + "\x00" + nativeID }

func (s *Server) markNativeLoaded(driverID, nativeID string) {
	if driverID == "" || nativeID == "" {
		return
	}
	s.loadedMu.Lock()
	s.loadedNative[nativeKey(driverID, nativeID)] = true
	s.loadedMu.Unlock()
}

func (s *Server) isNativeLoaded(driverID, nativeID string) bool {
	s.loadedMu.RLock()
	ok := s.loadedNative[nativeKey(driverID, nativeID)]
	s.loadedMu.RUnlock()
	return ok
}
