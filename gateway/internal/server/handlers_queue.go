package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// queuedSteer is a waiting-area item captured for a non-native-steer driver
// (Codex/Qoder). When the current turn is cancelled, the completion hook
// launches this input immediately instead of draining the FIFO head.
type queuedSteer struct {
	input driver.PromptInput
}

// sessionQueueState is the in-memory runtime state of one session's waiting
// area. Persisted items live in the store; only the control flags are here.
type sessionQueueState struct {
	paused       bool
	pendingSteer *queuedSteer
	cancelByUser bool
}

// ensureQueueStateLocked returns (creating if needed) the runtime state for a
// session. Callers must hold s.queueMu.
func (s *Server) ensureQueueStateLocked(sessionID string) *sessionQueueState {
	if s.queueStates == nil {
		s.queueStates = make(map[string]*sessionQueueState)
	}
	st, ok := s.queueStates[sessionID]
	if !ok {
		st = &sessionQueueState{}
		s.queueStates[sessionID] = st
	}
	return st
}

func (s *Server) dropQueueState(sessionID string) {
	s.queueMu.Lock()
	delete(s.queueStates, sessionID)
	s.queueMu.Unlock()
}

func (s *Server) isQueuePaused(sessionID string) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	st := s.queueStates[sessionID]
	return st != nil && st.paused
}

func (s *Server) setQueuePaused(sessionID string, paused bool) {
	s.queueMu.Lock()
	s.ensureQueueStateLocked(sessionID).paused = paused
	s.queueMu.Unlock()
}

func (s *Server) noteUserCancel(sessionID string) {
	s.queueMu.Lock()
	s.ensureQueueStateLocked(sessionID).cancelByUser = true
	s.queueMu.Unlock()
}

// pauseQueueIfNotEmpty pauses the queue and broadcasts when the user's Stop
// leaves waiting items behind.
func (s *Server) pauseQueueIfNotEmpty(sessionID string) {
	items, err := s.store.ListQueuedMessages(context.Background(), sessionID)
	if err != nil {
		s.log.Printf("list queue for %s: %v", sessionID, err)
		return
	}
	if len(items) == 0 {
		return
	}
	s.setQueuePaused(sessionID, true)
	s.broadcastQueue(sessionID)
}

// broadcastQueue pushes the current waiting area to every connected client.
func (s *Server) broadcastQueue(sessionID string) {
	items, err := s.store.ListQueuedMessages(context.Background(), sessionID)
	if err != nil {
		s.log.Printf("broadcast queue %s: %v", sessionID, err)
		items = []store.QueuedMessage{}
	}
	if items == nil {
		items = []store.QueuedMessage{}
	}
	payload := mustJSON(map[string]any{"items": items, "paused": s.isQueuePaused(sessionID)})
	stream := s.hub.Stream(sessionID)
	stream.mu.Lock()
	s.broadcastLocked(stream, wsFrame{
		Type:      "queue_updated",
		SessionID: sessionID,
		Payload:   payload,
		Time:      time.Now().UnixMilli(),
	})
	stream.mu.Unlock()
}

// shouldNotifyTurnDone suppresses push notifications for intermediate queued
// turns so only a session that truly settles into idle pings the user.
func (s *Server) shouldNotifyTurnDone(sessionID string) bool {
	s.queueMu.Lock()
	st := s.queueStates[sessionID]
	var pending, paused, cancelled bool
	if st != nil {
		pending = st.pendingSteer != nil
		paused = st.paused
		cancelled = st.cancelByUser
	}
	s.queueMu.Unlock()

	if pending {
		return false
	}
	if paused || cancelled {
		return true
	}
	items, err := s.store.ListQueuedMessages(context.Background(), sessionID)
	if err != nil {
		return true
	}
	return len(items) == 0
}

func queuedAttachments(input driver.PromptInput) json.RawMessage {
	if len(input.Attachments) == 0 {
		return json.RawMessage("[]")
	}
	raw, err := json.Marshal(input.Attachments)
	if err != nil {
		return json.RawMessage("[]")
	}
	return raw
}

func queuedPromptInput(item store.QueuedMessage) driver.PromptInput {
	input := driver.PromptInput{Text: item.Text}
	if len(item.Attachments) > 0 {
		var atts []driver.Attachment
		if err := json.Unmarshal(item.Attachments, &atts); err == nil {
			input.Attachments = atts
		}
	}
	return input
}

func queuedHasAttachments(item store.QueuedMessage) bool {
	if len(item.Attachments) == 0 {
		return false
	}
	var atts []driver.Attachment
	if err := json.Unmarshal(item.Attachments, &atts); err != nil {
		return false
	}
	return len(atts) > 0
}

type queueSubmitResult struct {
	Queued bool
	Item   store.QueuedMessage
	Items  []store.QueuedMessage
	Paused bool
}

// submitPrompt runs an idle session immediately or enqueues into the waiting
// area when a turn is already in flight.
func (s *Server) submitPrompt(ctx context.Context, sessionID string, input driver.PromptInput) (queueSubmitResult, error) {
	err := s.startPrompt(ctx, sessionID, input)
	if err == nil {
		s.setQueuePaused(sessionID, false)
		return queueSubmitResult{}, nil
	}
	if !errors.Is(err, errSessionBusy) {
		return queueSubmitResult{}, err
	}
	item, eerr := s.store.EnqueueMessage(ctx, store.QueuedMessage{
		SessionID:   sessionID,
		Text:        input.Text,
		Attachments: queuedAttachments(input),
	})
	if eerr != nil {
		return queueSubmitResult{}, eerr
	}
	s.broadcastQueue(sessionID)
	items, _ := s.store.ListQueuedMessages(ctx, sessionID)
	if items == nil {
		items = []store.QueuedMessage{}
	}
	return queueSubmitResult{Queued: true, Item: item, Items: items, Paused: s.isQueuePaused(sessionID)}, nil
}

func (s *Server) persistUserMessage(sessionID string, input driver.PromptInput, steered bool) {
	attachments := input.Attachments
	if attachments == nil {
		attachments = []driver.Attachment{}
	}
	payload := map[string]any{"text": input.Text, "attachments": attachments}
	if steered {
		payload["steered"] = true
	}
	_, _ = s.appendEventValue(sessionID, kindUserMessage, mustJSON(payload))
}

// launchTracked runs fn on a goroutine tracked by promptWG so Shutdown waits
// for it. It refuses new work once the server is closing.
func (s *Server) launchTracked(fn func()) {
	s.promptMu.Lock()
	if s.closing.Load() {
		s.promptMu.Unlock()
		return
	}
	s.promptWG.Add(1)
	s.promptMu.Unlock()
	go func() {
		defer s.promptWG.Done()
		fn()
	}()
}

// startNativeSteer persists the interjection and hands the active turn over.
func (s *Server) startNativeSteer(sess store.Session, input driver.PromptInput) {
	s.persistUserMessage(sess.ID, input, true)
	s.launchTracked(func() {
		s.runSteer(context.Background(), sess, input)
	})
}

// launchPendingSteer runs a cancelled-then-immediate interjection on drivers
// without native steering (Codex/Qoder).
func (s *Server) launchPendingSteer(sess store.Session, input driver.PromptInput) {
	s.persistUserMessage(sess.ID, input, true)
	sess.Status = store.StatusRunning
	s.markSessionStatus(sess.ID, store.StatusRunning, true)
	s.launchTracked(func() {
		s.runPrompt(context.Background(), sess, input)
	})
}

// onTurnFinished owns the auto-drain state machine after a turn genuinely
// finished (never after ErrTurnSteered).
func (s *Server) onTurnFinished(sess store.Session) {
	s.queueMu.Lock()
	st := s.ensureQueueStateLocked(sess.ID)
	pending := st.pendingSteer
	st.pendingSteer = nil
	cancelByUser := st.cancelByUser
	st.cancelByUser = false
	s.queueMu.Unlock()

	if pending != nil {
		s.launchPendingSteer(sess, pending.input)
		return
	}

	if cancelByUser {
		items, err := s.store.ListQueuedMessages(context.Background(), sess.ID)
		if err != nil {
			s.log.Printf("list queue for %s: %v", sess.ID, err)
			return
		}
		if len(items) > 0 {
			s.setQueuePaused(sess.ID, true)
			s.broadcastQueue(sess.ID)
		}
		return
	}

	if s.isQueuePaused(sess.ID) {
		return
	}

	item, ok, err := s.store.PopNextQueuedMessage(context.Background(), sess.ID)
	if err != nil {
		s.log.Printf("pop queued message for %s: %v", sess.ID, err)
		return
	}
	if !ok {
		return
	}
	s.broadcastQueue(sess.ID)
	next := queuedPromptInput(item)
	if err := s.startPrompt(context.Background(), sess.ID, next); err != nil {
		s.log.Printf("start queued message for %s: %v", sess.ID, err)
	}
}

// ---- HTTP handlers -----------------------------------------------------

func (s *Server) handleGetQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	items, err := s.store.ListQueuedMessages(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []store.QueuedMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "paused": s.isQueuePaused(id)})
}

func (s *Server) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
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
	item, err := s.store.EnqueueMessage(r.Context(), store.QueuedMessage{
		SessionID:   id,
		Text:        input.Text,
		Attachments: queuedAttachments(input),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastQueue(id)
	items, _ := s.store.ListQueuedMessages(r.Context(), id)
	if items == nil {
		items = []store.QueuedMessage{}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"item":   item,
		"items":  items,
		"paused": s.isQueuePaused(id),
	})
}

func (s *Server) handleUpdateQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	itemID := r.PathValue("itemId")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := s.store.ListQueuedMessages(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var existing *store.QueuedMessage
	for i := range items {
		if items[i].ID == itemID {
			existing = &items[i]
			break
		}
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "queued message not found")
		return
	}
	if strings.TrimSpace(req.Text) == "" && !queuedHasAttachments(*existing) {
		writeError(w, http.StatusBadRequest, "text is required when the message has no attachments")
		return
	}
	updated, err := s.store.UpdateQueuedMessage(r.Context(), id, itemID, req.Text)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "queued message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastQueue(id)
	items, _ = s.store.ListQueuedMessages(r.Context(), id)
	if items == nil {
		items = []store.QueuedMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item":   updated,
		"items":  items,
		"paused": s.isQueuePaused(id),
	})
}

func (s *Server) handleDeleteQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	itemID := r.PathValue("itemId")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if err := s.store.DeleteQueuedMessage(r.Context(), id, itemID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "queued message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastQueue(id)
	items, _ := s.store.ListQueuedMessages(r.Context(), id)
	if items == nil {
		items = []store.QueuedMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"items":   items,
		"paused":  s.isQueuePaused(id),
	})
}

func (s *Server) handleSteerQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	itemID := r.PathValue("itemId")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	item, ok, err := s.store.PopQueuedMessageByID(r.Context(), id, itemID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "queued message not found")
		return
	}
	s.broadcastQueue(id)
	input := queuedPromptInput(item)

	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if sess.Status != store.StatusRunning && sess.Status != store.StatusWaitingPermission {
		// The turn just finished: run the popped item immediately.
		s.setQueuePaused(id, false)
		if err := s.startPrompt(r.Context(), id, input); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"mode": "started", "sessionId": id})
		return
	}

	drv, _ := s.registry.Get(sess.DriverID)
	if steerer, ok := drv.(driver.SteerableDriver); ok && steerer.SupportsSteer() {
		s.startNativeSteer(sess, input)
		writeJSON(w, http.StatusAccepted, map[string]any{"mode": "steered", "sessionId": id})
		return
	}

	// No native steering: cancel the active turn and let the completion hook
	// run this message immediately ahead of the FIFO.
	s.queueMu.Lock()
	st := s.ensureQueueStateLocked(id)
	st.pendingSteer = &queuedSteer{input: input}
	st.cancelByUser = false
	st.paused = false
	s.queueMu.Unlock()
	if drv != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		if cerr := drv.Cancel(ctx, sess.NativeSessionID); cerr != nil {
			s.log.Printf("steer cancel %s: %v", id, cerr)
		}
		cancel()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"mode": "interrupt_and_run", "sessionId": id})
}

func (s *Server) handleResumeQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	s.setQueuePaused(id, false)

	sess, err := s.store.GetSession(r.Context(), id)
	if err == nil && sess.Status != store.StatusRunning && sess.Status != store.StatusWaitingPermission {
		if item, ok, perr := s.store.PopNextQueuedMessage(r.Context(), id); perr == nil && ok {
			if serr := s.startPrompt(r.Context(), id, queuedPromptInput(item)); serr != nil {
				s.log.Printf("resume start %s: %v", id, serr)
			}
		}
	}
	s.broadcastQueue(id)
	items, _ := s.store.ListQueuedMessages(r.Context(), id)
	if items == nil {
		items = []store.QueuedMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resumed": true,
		"items":   items,
		"paused":  false,
	})
}
