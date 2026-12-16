package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"grock/gateway/internal/driver/chat"
)

func TestChatDriverModeSessionFlow(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"Hello "}}]}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"from chat"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	port, _ := strconv.Atoi(u.Port())

	srv, ts, tmp := newStudioTestEnv(t)
	ctx := context.Background()

	// A ready deployment pointing at the fake upstream.
	dep := ModelDeployment{
		ID: "dep_chat", Name: "Test Chat Model", PresetID: "qwen3-8b", ModelID: "qwen3-8b",
		GPUType: "L4", SessionName: "studio-llm-chat", LocalPort: port,
		ProviderID: "colab_dep_chat", Status: deployStatusReady,
	}
	if err := srv.deploy.store.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}

	// Register the chat driver and wire its targets to the deployment table.
	chatDrv := chat.New(chat.Config{StatePath: filepath.Join(tmp, "chat-sessions.json")})
	if err := srv.registry.Register(chatDrv); err != nil {
		t.Fatalf("register chat driver: %v", err)
	}
	chatDrv.SetTargetsFunc(func() []chat.Target {
		deps := srv.ChatDeploymentTargets()
		out := make([]chat.Target, 0, len(deps))
		for _, d := range deps {
			out = append(out, chat.Target{ID: d.ID, Name: d.Name, ModelID: d.ModelID, BaseURL: d.BaseURL, GPUType: d.GPUType, Status: d.Status})
		}
		return out
	})

	// /api/drivers lists the chat peer mode.
	code, body, _ := doStudioJSON(t, http.MethodGet, ts.URL+"/api/drivers", nil)
	if code != http.StatusOK {
		t.Fatalf("drivers status = %d", code)
	}
	foundChat := false
	for _, d := range body["drivers"].([]any) {
		if m, _ := d.(map[string]any); m["id"] == "chat" {
			foundChat = true
		}
	}
	if !foundChat {
		t.Fatalf("drivers missing chat: %v", body)
	}

	// Creating a chat session exposes the ready deployment as the model choice.
	code, body, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/sessions", map[string]any{
		"driverId": "chat", "cwd": "/tmp",
	})
	if code != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", code, raw)
	}
	sessionID, _ := body["id"].(string)
	if sessionID == "" {
		t.Fatalf("missing session id: %s", raw)
	}
	if cfgStr, _ := json.Marshal(body["configOptions"]); !strings.Contains(string(cfgStr), "Test Chat Model") {
		t.Fatalf("configOptions missing deployment model: %s", cfgStr)
	}

	// Prompt runs through the generic session pipeline and streams deltas.
	code, _, raw = doStudioJSON(t, http.MethodPost, ts.URL+"/api/sessions/"+sessionID+"/prompt", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("prompt status=%d body=%s", code, raw)
	}

	deadline := time.Now().Add(5 * time.Second)
	var combined strings.Builder
	for time.Now().Before(deadline) {
		resp, err := http.Get(ts.URL + "/api/sessions/" + sessionID + "/events")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		combined.Reset()
		combined.Write(data)
		if strings.Contains(string(data), `"kind":"turn_done"`) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !strings.Contains(combined.String(), "Hello ") || !strings.Contains(combined.String(), "from chat") {
		t.Fatalf("events missing streamed text: %s", combined.String())
	}
	if !strings.Contains(combined.String(), `"kind":"turn_done"`) {
		t.Fatalf("events missing turn_done: %s", combined.String())
	}
	// Persisted streamed text is stored as a "text" event for replay.
	if !strings.Contains(combined.String(), `"kind":"text"`) {
		t.Fatalf("events missing text event: %s", combined.String())
	}
}
