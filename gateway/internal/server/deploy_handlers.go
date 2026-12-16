package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func (s *Server) handleDeploymentsList(w http.ResponseWriter, r *http.Request) {
	deps := s.deploy.List(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"deployments": deps,
		"presets":     listDeployPresets(),
		"gpus":        deployGPUOptions,
	})
}

func (s *Server) handleDeploymentCreate(w http.ResponseWriter, r *http.Request) {
	var req deployCreateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(req.PresetID) == "" {
		writeError(w, http.StatusBadRequest, "presetId is required")
		return
	}
	if strings.TrimSpace(req.GPUType) == "" {
		writeError(w, http.StatusBadRequest, "gpuType is required")
		return
	}
	dep, err := s.deploy.Create(r.Context(), req)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"deployment": dep})
}

func (s *Server) handleDeploymentGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	dep, err := s.deploy.Get(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": dep})
}

func (s *Server) handleDeploymentLogs(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	logs, err := s.deploy.ReadLogs(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) handleDeploymentStop(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "deployment id is required")
		return
	}
	dep, err := s.deploy.Stop(r.Context(), id)
	if err != nil {
		if errors.Is(err, errStudioNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": dep})
}

// ---- direct chat (Chatbox) ------------------------------------------------

type deployChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type deployChatRequest struct {
	Messages    []deployChatMessage `json:"messages"`
	System      string              `json:"system,omitempty"`
	Temperature *float64            `json:"temperature,omitempty"`
	MaxTokens   int                 `json:"maxTokens,omitempty"`
	Stream      *bool               `json:"stream,omitempty"`
}

// handleDeploymentChat proxies a simple chat completion to the deployed model
// (OpenAI-compatible /v1/chat/completions), streaming SSE back to the PWA.
func (s *Server) handleDeploymentChat(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	dep, err := s.deploy.Get(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	if dep.Status != deployStatusReady && dep.Status != deployStatusDegraded {
		writeError(w, http.StatusConflict, fmt.Sprintf("模型尚未就绪（当前状态：%s）", dep.Status))
		return
	}

	var req deployChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(req.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "messages is required")
		return
	}
	if len(req.Messages) > 200 {
		writeError(w, http.StatusBadRequest, "too many messages")
		return
	}
	msgs := make([]deployChatMessage, 0, len(req.Messages)+1)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, deployChatMessage{Role: "system", Content: strings.TrimSpace(req.System)})
	}
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" && role != "system" {
			writeError(w, http.StatusBadRequest, "invalid message role: "+m.Role)
			return
		}
		if len(m.Content) > 200_000 {
			writeError(w, http.StatusBadRequest, "message too long")
			return
		}
		msgs = append(msgs, deployChatMessage{Role: role, Content: m.Content})
	}

	stream := true
	if req.Stream != nil {
		stream = *req.Stream
	}
	payload := map[string]any{
		"model":    dep.ModelID,
		"messages": msgs,
		"stream":   stream,
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	body, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encode request: "+err.Error())
		return
	}

	upstreamURL := dep.LocalBaseURL() + "/chat/completions"
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "build upstream request: "+err.Error())
		return
	}
	upReq.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	if !stream {
		client.Timeout = 5 * time.Minute
	}
	resp, err := client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "上游模型不可达: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = fmt.Sprintf("上游模型返回 HTTP %d", resp.StatusCode)
		}
		writeError(w, http.StatusBadGateway, "上游模型错误: "+msg)
		return
	}

	if !stream {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported by this connection")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if rerr != nil {
			return
		}
	}
}
