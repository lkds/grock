package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

const (
	wsWriteTimeout    = 10 * time.Second
	wsReadTimeout     = 90 * time.Second
	wsPingInterval    = 25 * time.Second
	wsReadLimit       = 4 << 20
	wsBackfillPage    = 1000
	wsBackfillTimeout = 15 * time.Second
)

// wsFrame is the single downlink envelope. Types:
// session_state, delta, seq_sync, event, permission_request, turn_done, pong.
type wsFrame struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionId,omitempty"`
	Seq       uint64          `json:"seq,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	RequestID string          `json:"requestId,omitempty"`
	Error     string          `json:"error,omitempty"`
	Time      int64           `json:"time,omitempty"`
}

type wsInbound struct {
	Type        string              `json:"type"`
	RequestID   string              `json:"requestId,omitempty"`
	SessionID   string              `json:"sessionId,omitempty"`
	Prompt      *driver.PromptInput `json:"prompt,omitempty"`
	Text        string              `json:"text,omitempty"`
	Attachments []driver.Attachment `json:"attachments,omitempty"`
	ReqID       string              `json:"reqId,omitempty"`
	OptionID    string              `json:"optionId,omitempty"`
	Cancelled   bool                `json:"cancelled,omitempty"`
	Cancel      bool                `json:"cancel,omitempty"`
}

// sessionStream serializes persistence, broadcast and backfill per session.
type sessionStream struct {
	mu      sync.Mutex
	clients map[*wsConn]struct{}
	delta   *deltaBuffer
}

func newSessionStream() *sessionStream {
	return &sessionStream{clients: make(map[*wsConn]struct{})}
}

// Hub tracks WebSocket subscribers per session.
type Hub struct {
	mu           sync.RWMutex
	streams      map[string]*sessionStream
	closed       bool
	closedAtomic atomic.Bool
}

// NewHub returns an empty hub.
func NewHub() *Hub {
	return &Hub{streams: make(map[string]*sessionStream)}
}

// Stream returns (creating if needed) the per-session stream.
func (h *Hub) Stream(sessionID string) *sessionStream {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.streams[sessionID]
	if s == nil {
		s = newSessionStream()
		h.streams[sessionID] = s
	}
	return s
}

func (h *Hub) isClosed() bool {
	return h.closedAtomic.Load()
}

func (h *Hub) Remove(c *wsConn) {
	h.mu.RLock()
	stream := h.streams[c.sessionID]
	h.mu.RUnlock()
	if stream == nil {
		return
	}
	stream.mu.Lock()
	delete(stream.clients, c)
	stream.mu.Unlock()
	c.close()
}

// DeleteSession closes all clients for a deleted session and drops its stream.
func (h *Hub) DeleteSession(sessionID string) {
	h.mu.Lock()
	stream := h.streams[sessionID]
	delete(h.streams, sessionID)
	h.mu.Unlock()
	if stream == nil {
		return
	}
	stream.mu.Lock()
	for c := range stream.clients {
		c.close()
	}
	stream.clients = make(map[*wsConn]struct{})
	stream.mu.Unlock()
}

// CloseAll disconnects every WebSocket subscriber.
func (h *Hub) CloseAll() {
	h.closedAtomic.Store(true)
	h.mu.Lock()
	h.closed = true
	streams := make([]*sessionStream, 0, len(h.streams))
	for _, s := range h.streams {
		streams = append(streams, s)
	}
	h.streams = make(map[string]*sessionStream)
	h.mu.Unlock()
	for _, stream := range streams {
		stream.mu.Lock()
		if stream.delta != nil && stream.delta.timer != nil {
			stream.delta.timer.Stop()
		}
		stream.delta = nil
		for c := range stream.clients {
			c.close()
		}
		stream.clients = make(map[*wsConn]struct{})
		stream.mu.Unlock()
	}
}

// Count returns the number of subscribers (diagnostics/push decisions).
func (h *Hub) Count(sessionID string) int {
	h.mu.RLock()
	stream := h.streams[sessionID]
	h.mu.RUnlock()
	if stream == nil {
		return 0
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return len(stream.clients)
}

type wsConn struct {
	conn      *websocket.Conn
	sessionID string
	send      chan []byte
	closed    chan struct{}
	closeOnce sync.Once

	// backfilling and pendingLive are guarded by the owning sessionStream.mu.
	// While a connection replays history outside the lock, live broadcasts are
	// buffered here instead of being written directly to send.
	backfilling bool
	pendingLive []wsFrame
}

func newWSConn(conn *websocket.Conn, sessionID string) *wsConn {
	return &wsConn{
		conn:      conn,
		sessionID: sessionID,
		send:      make(chan []byte, 2048),
		closed:    make(chan struct{}),
	}
}

func (c *wsConn) enqueue(data []byte) {
	select {
	case <-c.closed:
		return
	default:
	}
	select {
	case c.send <- data:
	case <-c.closed:
	default:
		c.close()
	}
}

func (c *wsConn) sendFrame(f wsFrame) {
	data, err := json.Marshal(f)
	if err != nil {
		return
	}
	c.enqueue(data)
}

// enqueueBlocking waits for room in the send buffer instead of dropping the
// connection. It is used for history replay, where the client may legitimately
// be thousands of frames behind.
func (c *wsConn) enqueueBlocking(ctx context.Context, data []byte, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = wsBackfillTimeout
	}
	select {
	case <-c.closed:
		return false
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case c.send <- data:
		return true
	case <-c.closed:
		return false
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

func (c *wsConn) sendFrameBlocking(ctx context.Context, f wsFrame, timeout time.Duration) bool {
	data, err := json.Marshal(f)
	if err != nil {
		return false
	}
	return c.enqueueBlocking(ctx, data, timeout)
}

func (c *wsConn) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.conn.Close()
	})
}

func (c *wsConn) writePump() {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	defer c.close()
	for {
		select {
		case data := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.closed:
			return
		}
	}
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  32 * 1024,
	WriteBufferSize: 32 * 1024,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "sessionId query parameter is required")
		return
	}
	if sessionID == CompanionSessionID {
		if _, _, err := s.ensureCompanionSession(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if _, err := s.store.GetSession(r.Context(), sessionID); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	lastSeq := parseUint(r.URL.Query().Get("lastSeq"))
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.log.Printf("ws upgrade: %v", err)
		return
	}
	c := newWSConn(conn, sessionID)
	go c.writePump()

	stream := s.hub.Stream(sessionID)
	// 1. Snapshot the persisted tail under the per-session lock, then mark the
	// connection as backfilling and register it. Live broadcasts that arrive
	// while history is replayed are appended to pendingLive instead of c.send.
	stream.mu.Lock()
	s.flushLocked(sessionID, stream)
	sess, err := s.store.GetSession(r.Context(), sessionID)
	if err != nil {
		stream.mu.Unlock()
		c.close()
		return
	}
	pending, err := s.store.ListPermissions(r.Context(), sessionID, store.PermissionPending)
	if err != nil {
		s.log.Printf("ws pending permissions for %s: %v", sessionID, err)
	}
	snapshotSeq := sess.LastSeq
	if s.hub.isClosed() {
		stream.mu.Unlock()
		c.close()
		return
	}
	c.backfilling = true
	stream.clients[c] = struct{}{}
	stream.mu.Unlock()

	defer s.hub.Remove(c)

	// 2. Replay outside the lock using blocking sends (never drop / close).
	sessionResp := s.toSessionResponse(r.Context(), sess)
	state := map[string]any{
		"session":            sessionResp,
		"pendingPermissions": pending,
		"lastSeq":            snapshotSeq,
		"queuedMessages":     sessionResp.QueuedMessages,
		"queuePaused":        sessionResp.QueuePaused,
	}
	stateRaw, _ := json.Marshal(state)
	bgctx := context.Background()
	if !c.sendFrameBlocking(bgctx, wsFrame{Type: "session_state", SessionID: sessionID, Payload: stateRaw, Time: time.Now().UnixMilli()}, wsBackfillTimeout) {
		c.close()
		return
	}

	after := lastSeq
	for {
		events, err := s.store.ListEvents(r.Context(), sessionID, after, wsBackfillPage)
		if err != nil {
			s.log.Printf("ws backfill %s: %v", sessionID, err)
			break
		}
		if len(events) == 0 {
			break
		}
		stop := false
		for _, ev := range events {
			if ev.Seq > snapshotSeq {
				stop = true
				break
			}
			if !c.sendFrameBlocking(bgctx, frameForEvent(sessionID, ev), wsBackfillTimeout) {
				c.close()
				return
			}
			after = ev.Seq
		}
		if stop || len(events) < wsBackfillPage {
			break
		}
	}

	// 3. Drain buffered live frames in order. Frames already covered by the
	// snapshot are dropped; everything else is delivered exactly once.
	stream.mu.Lock()
	pendingFrames := c.pendingLive
	c.pendingLive = nil
	for _, frame := range pendingFrames {
		if frame.Seq > 0 && frame.Seq <= snapshotSeq {
			continue
		}
		data, merr := json.Marshal(frame)
		if merr != nil {
			continue
		}
		if !c.enqueueBlocking(bgctx, data, wsBackfillTimeout) {
			stream.mu.Unlock()
			c.close()
			return
		}
	}
	c.backfilling = false
	stream.mu.Unlock()

	conn.SetReadLimit(wsReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	})

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		var in wsInbound
		if err := json.Unmarshal(data, &in); err != nil {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, Error: "invalid JSON frame: " + err.Error()})
			continue
		}
		s.handleWSMessage(c, sessionID, in)
	}
}

func parseUint(v string) uint64 {
	n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func frameForEvent(sessionID string, ev store.Event) wsFrame {
	typ := "event"
	switch ev.Kind {
	case "permission_request":
		typ = "permission_request"
	case "turn_done":
		typ = "turn_done"
	}
	return wsFrame{
		Type:      typ,
		SessionID: sessionID,
		Seq:       ev.Seq,
		Kind:      ev.Kind,
		Payload:   ev.Payload,
		Time:      ev.CreatedAt.UnixMilli(),
	}
}

func (s *Server) handleWSMessage(c *wsConn, sessionID string, in wsInbound) {
	switch in.Type {
	case "ping":
		c.sendFrame(wsFrame{Type: "pong", RequestID: in.RequestID, Time: time.Now().UnixMilli()})
	case "prompt":
		input := driver.PromptInput{Text: in.Text, Attachments: in.Attachments}
		if in.Prompt != nil {
			input = *in.Prompt
		}
		if err := validatePrompt(input); err != nil {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: err.Error()})
			return
		}
		result, err := s.submitPrompt(context.Background(), sessionID, input)
		if err != nil {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: err.Error()})
			return
		}
		if result.Queued {
			// Do not error: the prompt joined the waiting area. queue_updated
			// was already broadcast; acknowledge the enqueue to the sender too.
			c.sendFrame(wsFrame{
				Type:      "queue_ack",
				SessionID: sessionID,
				RequestID: in.RequestID,
				Payload:   mustJSON(map[string]any{"item": result.Item, "items": result.Items, "paused": result.Paused}),
			})
		}
	case "cancel":
		sess, err := s.store.GetSession(context.Background(), sessionID)
		if err != nil {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: "session not found"})
			return
		}
		drv, ok := s.registry.Get(sess.DriverID)
		if !ok {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: "driver no longer registered"})
			return
		}
		s.noteUserCancel(sessionID)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := drv.Cancel(ctx, sess.NativeSessionID); err != nil {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: "cancel: " + err.Error()})
			return
		}
		s.pauseQueueIfNotEmpty(sessionID)
		s.appendEvent(sessionID, kindSessionStatus, mustJSON(map[string]string{"status": "cancelling"}))
	case "permission_decision":
		reqID := strings.TrimSpace(in.ReqID)
		if reqID == "" {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: "reqId is required"})
			return
		}
		_, _, err := s.decidePermission(context.Background(), reqID, in.OptionID, in.Cancelled || in.Cancel)
		if err != nil {
			c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: err.Error()})
		}
	default:
		c.sendFrame(wsFrame{Type: "error", SessionID: sessionID, RequestID: in.RequestID, Error: "unknown frame type " + in.Type})
	}
}
