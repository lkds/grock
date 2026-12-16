package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/driver"
)

type recordedRequest struct {
	Model              string         `json:"model"`
	Stream             bool           `json:"stream"`
	Messages           []message      `json:"messages"`
	ReasoningEffort    string         `json:"reasoning_effort,omitempty"`
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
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
	if len(opts) != 2 || opts[0].ID != "model" || opts[0].CurrentValue != "dep_a" || len(opts[0].Options) != 2 {
		t.Fatalf("config options = %+v", opts)
	}
	if opts[0].Options[1].Name != "Model B · L4" {
		t.Fatalf("option name = %q", opts[0].Options[1].Name)
	}
	if opts[1].ID != "thought_level" || opts[1].CurrentValue != "auto" {
		t.Fatalf("thought option = %+v", opts[1])
	}
	var thoughtVals []string
	for _, c := range opts[1].Options {
		thoughtVals = append(thoughtVals, c.Value)
	}
	if !slices.Contains(thoughtVals, "auto") || !slices.Contains(thoughtVals, "off") {
		t.Fatalf("thought choices = %v", thoughtVals)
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
	var closeOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
		closeOnce.Do(func() { close(blocked) })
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

	// Turning thinking off must skip the thought stream.
	if _, err := d.SetConfigOption(ctx, res.NativeSessionID, "thought_level", "off"); err != nil {
		t.Fatalf("set thought off: %v", err)
	}
	text.Reset()
	sawThought = false
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "Reply with exactly: OK"}, emit); err != nil {
		t.Fatalf("live prompt (off): %v", err)
	}
	if sawThought {
		t.Fatalf("thinking=off still produced thought deltas")
	}
	if strings.TrimSpace(text.String()) == "" {
		t.Fatalf("empty reply with thinking off")
	}
	fmt.Printf("live reply (thinking off): %q\n", strings.TrimSpace(text.String()))
}

func TestChatDriverThoughtLevels(t *testing.T) {
	// Upstream advertises reasoning-effort levels (like Qwen4's template).
	var mu sync.Mutex
	var got []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			_, _ = w.Write([]byte(`{"chat_template_caps":{"supports_reasoning_effort":true,"reasoning_effort_levels":["low","high","xhigh"]}}`))
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req recordedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	d := New(Config{})
	target := targetFromServer(srv, "qwen4-test")
	d.SetTargetsFunc(func() []Target { return []Target{target} })
	ctx := context.Background()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	var opts []struct {
		ID           string `json:"id"`
		CurrentValue string `json:"currentValue"`
		Options      []struct {
			Value string `json:"value"`
		} `json:"options"`
	}
	if err := json.Unmarshal(res.ConfigOptions, &opts); err != nil {
		t.Fatal(err)
	}
	var vals []string
	for _, c := range opts[1].Options {
		vals = append(vals, c.Value)
	}
	if !slices.Contains(vals, "low") || !slices.Contains(vals, "high") || !slices.Contains(vals, "xhigh") || slices.Contains(vals, "medium") {
		t.Fatalf("thought choices = %v, want low/high/xhigh (+auto/off)", vals)
	}

	// "off" -> chat_template_kwargs.enable_thinking=false
	if _, err := d.SetConfigOption(ctx, res.NativeSessionID, "thought_level", "off"); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "hi"}, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	last := got[len(got)-1]
	mu.Unlock()
	if last.ReasoningEffort != "" {
		t.Fatalf("off sent reasoning_effort=%q", last.ReasoningEffort)
	}
	if v, _ := last.ChatTemplateKwargs["enable_thinking"].(bool); v != false {
		t.Fatalf("off chat_template_kwargs = %+v", last.ChatTemplateKwargs)
	}

	// "high" -> reasoning_effort=high
	if _, err := d.SetConfigOption(ctx, res.NativeSessionID, "thought_level", "high"); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "hi again"}, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	last = got[len(got)-1]
	mu.Unlock()
	if last.ReasoningEffort != "high" {
		t.Fatalf("reasoning_effort = %q, want high", last.ReasoningEffort)
	}

	// Unsupported level ("medium") clamps to auto.
	updated, err := d.SetConfigOption(ctx, res.NativeSessionID, "thought_level", "medium")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), `"currentValue":"auto"`) {
		t.Fatalf("clamped options = %s", updated)
	}
}

func TestChatDriverThoughtChoicesFallbackWithoutProps(t *testing.T) {
	srv, _, _ := newFakeUpstream(t, "hi")
	d := New(Config{})
	target := targetFromServer(srv, "qwen3.5-test")
	d.SetTargetsFunc(func() []Target { return []Target{target} })
	raw, err := d.DefaultConfigOptions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var opts []struct {
		ID      string `json:"id"`
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &opts); err != nil {
		t.Fatal(err)
	}
	var vals []string
	for _, c := range opts[1].Options {
		vals = append(vals, c.Value)
	}
	if len(vals) != 2 || !slices.Contains(vals, "auto") || !slices.Contains(vals, "off") {
		t.Fatalf("fallback thought choices = %v, want auto/off only", vals)
	}
}

func TestChatDriverExternalTargetAuthAndNoThoughtOption(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"external ok"}}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	d := New(Config{})
	d.SetTargetsFunc(func() []Target {
		return []Target{{
			ID: "ext_1", Name: "API · DeepSeek", ModelID: "deepseek-chat",
			BaseURL: srv.URL + "/v1", APIKey: "sk-external-test", Source: "external", Status: "ready",
		}}
	})
	ctx := context.Background()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	var opts []struct {
		ID           string `json:"id"`
		CurrentValue string `json:"currentValue"`
	}
	if err := json.Unmarshal(res.ConfigOptions, &opts); err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 || opts[0].ID != "model" || opts[0].CurrentValue != "ext_1" {
		t.Fatalf("external config options = %+v (should be model only)", opts)
	}
	var text strings.Builder
	emit := func(ev driver.UnifiedEvent) {
		if ev.Kind == driver.KindTextDelta {
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			text.WriteString(p.Text)
		}
	}
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{Text: "hi"}, emit); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if gotAuth != "Bearer sk-external-test" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if text.String() != "external ok" {
		t.Fatalf("reply = %q", text.String())
	}
}

func TestChatDriverMultimodalImageAttachment(t *testing.T) {
	var mu sync.Mutex
	var gotChat recordedRequest
	var gotRawMessages []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if msgs, ok := body["messages"].([]any); ok {
			gotRawMessages = msgs
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"seen"}}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	// Tiny valid PNG (1x1)
	imgPath := filepath.Join(t.TempDir(), "pic.png")
	pngBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	d := New(Config{})
	d.SetTargetsFunc(func() []Target {
		return []Target{{ID: "dep_v", Name: "Vision", ModelID: "vision-model", BaseURL: srv.URL + "/v1", Source: "deploy"}}
	})
	ctx := context.Background()
	res, err := d.NewSession(ctx, "/tmp", nil)
	if err != nil {
		t.Fatal(err)
	}
	// No thought level needed for the payload shape assertion.
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{
		Text: "这是什么？",
		Attachments: []driver.Attachment{{
			Path: imgPath, Name: "pic.png", MimeType: "image/png",
		}},
	}, func(driver.UnifiedEvent) {}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	mu.Lock()
	msgs := gotRawMessages
	mu.Unlock()
	if len(msgs) != 1 {
		t.Fatalf("messages = %+v", msgs)
	}
	msg, _ := msgs[0].(map[string]any)
	if msg["role"] != "user" {
		t.Fatalf("role = %v", msg["role"])
	}
	parts, ok := msg["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content parts = %#v (want text + image_url)", msg["content"])
	}
	first, _ := parts[0].(map[string]any)
	if first["type"] != "text" || first["text"] != "这是什么？" {
		t.Fatalf("text part = %#v", first)
	}
	second, _ := parts[1].(map[string]any)
	if second["type"] != "image_url" {
		t.Fatalf("image part = %#v", second)
	}
	imgObj, _ := second["image_url"].(map[string]any)
	url, _ := imgObj["url"].(string)
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("image url = %q", url)
	}
	gotChat = recordedRequest{}
	_ = gotChat
}

func TestChatDriverNonImageAttachmentInline(t *testing.T) {
	srv, reqs, mu := newFakeUpstream(t, "ok")
	d := New(Config{})
	d.SetTargetsFunc(func() []Target { return []Target{targetFromServer(srv, "m")} })
	ctx := context.Background()
	res, _ := d.NewSession(ctx, "/tmp", nil)
	docPath := filepath.Join(t.TempDir(), "notes.txt")
	_ = os.WriteFile(docPath, []byte("hi"), 0o644)
	if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{
		Text:        "看看这个文件",
		Attachments: []driver.Attachment{{Path: docPath, Name: "notes.txt", MimeType: "text/plain"}},
	}, func(driver.UnifiedEvent) {}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	req := (*reqs)[0]
	mu.Unlock()
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Content, "[附件: notes.txt]") {
		t.Fatalf("inline attachment message = %+v", req.Messages)
	}
}

func TestChatDriverExternalImageDetail(t *testing.T) {
	var mu sync.Mutex
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		captured = append(captured, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	imgPath := filepath.Join(t.TempDir(), "pic.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{"low", ""} {
		d := New(Config{})
		d.SetTargetsFunc(func() []Target {
			return []Target{{
				ID: "ext_1", Name: "API · X", ModelID: "m", BaseURL: srv.URL + "/v1",
				APIKey: "sk-x", Source: "external", ImageDetail: detail,
			}}
		})
		ctx := context.Background()
		res, err := d.NewSession(ctx, "/tmp", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Prompt(ctx, res.NativeSessionID, "/tmp", driver.PromptInput{
			Text: "看图", Attachments: []driver.Attachment{{Path: imgPath, Name: "pic.png", MimeType: "image/png"}},
		}, func(driver.UnifiedEvent) {}); err != nil {
			t.Fatalf("detail=%q prompt: %v", detail, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("captured %d requests", len(captured))
	}
	imgURL := func(body map[string]any) map[string]any {
		msgs, _ := body["messages"].([]any)
		msg, _ := msgs[0].(map[string]any)
		parts, _ := msg["content"].([]any)
		part, _ := parts[1].(map[string]any)
		iu, _ := part["image_url"].(map[string]any)
		return iu
	}
	first := imgURL(captured[0])
	if first["detail"] != "low" {
		t.Fatalf("detail(low) image_url = %#v", first)
	}
	second := imgURL(captured[1])
	if _, has := second["detail"]; has {
		t.Fatalf("empty detail should be omitted, got %#v", second)
	}
}
