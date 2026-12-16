package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/driver"
)

type recordedRequest struct {
	Model    string    `json:"model"`
	Stream   bool      `json:"stream"`
	Messages []message `json:"messages"`
}

func newFakeUpstream(t *testing.T, content string) (*httptest.Server, *[]recordedRequest, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req recordedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"reasoning_content":"think "}}]}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"` + content + `"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs, &mu
}

func targetFromServer(srv *httptest.Server, modelID string) Target {
	return Target{ID: "dep_1", Name: "Test Model", ModelID: modelID, BaseURL: srv.URL + "/v1", GPUType: "T4", Status: "ready"}
}

func TestChatDriverSessionConfigAndModelSwitch(t *testing.T) {
	d := New(Config{})
	d.SetTargetsFunc(func() []Target {
		return []Target{
			{ID: "dep_a", Name: "Model A", ModelID: "a", BaseURL: "http://127.0.0.1:1/v1", GPUType: "T4"},
			{ID: "dep_b", Name: "Model B", ModelID: "b", BaseURL: "http://127.0.0.1:2/v1", GPUType: "L4"},
		}
	})
	ctx := context.Background()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if !strings.HasPrefix(res.NativeSessionID, "chat_") {
		t.Fatalf("native id = %q", res.NativeSessionID)
	}
	var opts []struct {
		ID           string `json:"id"`
		CurrentValue string `json:"currentValue"`
		Options      []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	}
	if err := json.Unmarshal(res.ConfigOptions, &opts); err != nil {
		t.Fatalf("decode options: %v", err)
	}
	if len(opts) != 1 || opts[0].ID != "model" || opts[0].CurrentValue != "dep_a" || len(opts[0].Options) != 2 {
		t.Fatalf("config options = %+v", opts)
	}
	if opts[0].Options[1].Name != "Model B · L4" {
		t.Fatalf("option name = %q", opts[0].Options[1].Name)
	}

	updated, err := d.SetConfigOption(ctx, res.NativeSessionID, "model", "dep_b")
	if err != nil {
		t.Fatalf("SetConfigOption: %v", err)
	}
	if !strings.Contains(string(updated), `"currentValue":"dep_b"`) {
		t.Fatalf("updated options = %s", updated)
	}
	if _, err := d.SetConfigOption(ctx, res.NativeSessionID, "model", "missing"); err == nil {
		t.Fatal("unknown deployment must be rejected")
	}
	if _, err := d.SetConfigOption(ctx, res.NativeSessionID, "mode", "yolo"); err == nil {
		t.Fatal("unsupported option must be rejected")
	}
}

func TestChatDriverPromptStreamsAndKeepsHistory(t *testing.T) {
	srv, reqs, mu := newFakeUpstream(t, "你好")
	statePath := filepath.Join(t.TempDir(), "chat-sessions.json")
	d := New(Config{StatePath: statePath})
	target := targetFromServer(srv, "qwen-test")
	d.SetTargetsFunc(func() []Target { return []Target{target} })

	ctx := context.Background()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	var text, thought string
	emit := func(ev driver.UnifiedEvent) {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == driver.KindTextDelta {
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			text += p.Text
		}
		if ev.Kind == driver.KindThoughtDelta {
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			thought += p.Text
		}
	}
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "hi"}, emit); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if text != "你好" || thought != "think " {
		t.Fatalf("text=%q thought=%q", text, thought)
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != driver.KindTurnDone {
		t.Fatalf("event kinds = %v", kinds)
	}

	// Second turn must include persisted history and reuse the selected model.
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "again"}, emit); err != nil {
		t.Fatalf("second Prompt: %v", err)
	}
	mu.Lock()
	got := append([]recordedRequest(nil), (*reqs)...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("upstream requests = %d", len(got))
	}
	if got[0].Model != "qwen-test" || !got[0].Stream {
		t.Fatalf("req0 = %+v", got[0])
	}
	if len(got[1].Messages) != 3 || got[1].Messages[0].Content != "hi" || got[1].Messages[1].Role != "assistant" || got[1].Messages[2].Content != "again" {
		t.Fatalf("req1 messages = %+v", got[1].Messages)
	}

	// A fresh driver instance loads history from disk.
	d2 := New(Config{StatePath: statePath})
	d2.SetTargetsFunc(func() []Target { return []Target{target} })
	if _, err := d2.LoadSession(ctx, res.NativeSessionID, "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := d2.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "third"}, emit); err != nil {
		t.Fatalf("d2 Prompt: %v", err)
	}
	mu.Lock()
	got = append([]recordedRequest(nil), (*reqs)...)
	mu.Unlock()
	if len(got) != 3 || len(got[2].Messages) != 5 {
		t.Fatalf("after reload messages len=%d (want 5)", len(got[2].Messages))
	}
}

func TestChatDriverCancelAndNoTargets(t *testing.T) {
	// Upstream that blocks until the request context is cancelled.
	blocked := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
		close(blocked)
	}))
	defer srv.Close()

	d := New(Config{})
	d.SetTargetsFunc(func() []Target { return []Target{targetFromServer(srv, "m")} })
	ctx := context.Background()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var kinds []string
	go func() {
		defer close(done)
		_ = d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "hi"}, func(ev driver.UnifiedEvent) {
			kinds = append(kinds, ev.Kind)
		})
	}()
	time.Sleep(100 * time.Millisecond)
	if err := d.Cancel(ctx, res.NativeSessionID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Prompt did not return after Cancel")
	}
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request was not cancelled")
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != driver.KindTurnDone {
		t.Fatalf("cancel kinds = %v", kinds)
	}

	// No deployments -> clear error.
	empty := New(Config{})
	res2, err := empty.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Prompt(ctx, res2.NativeSessionID, "/tmp", driver.PromptInput{Text: "hi"}, nil); err == nil {
		t.Fatal("expected error when no deployment is ready")
	}
}

// TestChatDriverLive exercises a real local deployment when
// GROCK_CHAT_LIVE_URL is set (e.g. http://127.0.0.1:18000/v1).
func TestChatDriverLive(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("GROCK_CHAT_LIVE_URL"))
	if baseURL == "" {
		t.Skip("GROCK_CHAT_LIVE_URL not set")
	}
	modelID := strings.TrimSpace(os.Getenv("GROCK_CHAT_LIVE_MODEL"))
	if modelID == "" {
		modelID = "qwen3.5-9b-abliterated"
	}
	d := New(Config{})
	d.SetTargetsFunc(func() []Target {
		return []Target{{ID: "dep_live", Name: "Live Model", ModelID: modelID, BaseURL: baseURL, GPUType: "T4", Status: "ready"}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	var sawThought bool
	var stop string
	emit := func(ev driver.UnifiedEvent) {
		if ev.Kind == driver.KindThoughtDelta {
			sawThought = true
		}
		if ev.Kind == driver.KindTextDelta {
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			text.WriteString(p.Text)
		}
		if ev.Kind == driver.KindTurnDone {
			var p struct {
				StopReason string `json:"stopReason"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			stop = p.StopReason
		}
	}
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "Reply with exactly: OK"}, emit); err != nil {
		t.Fatalf("live prompt: %v", err)
	}
	if stop != "end_turn" {
		t.Fatalf("stopReason = %q", stop)
	}
	if strings.TrimSpace(text.String()) == "" {
		t.Fatalf("empty reply (thought=%v)", sawThought)
	}
	fmt.Printf("live reply: %q (thought=%v)\n", strings.TrimSpace(text.String()), sawThought)
}
