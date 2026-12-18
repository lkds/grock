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

	"grock/gateway/internal/driver"
)

func writeMockStdioMCPServer(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "mock_mcp.py")
	src := `#!/usr/bin/env python3
import json, sys

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    method = req.get("method")
    if rid is None:
        continue
    if method == "initialize":
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "protocolVersion": "2024-11-05",
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "mock-stdio", "version": "1.0.0"},
            },
        }
    elif method == "tools/list":
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "tools": [
                    {
                        "name": "studio_submit_job",
                        "description": "Submit a Studio job",
                        "inputSchema": {
                            "type": "object",
                            "properties": {
                                "recipeId": {"type": "string"},
                                "prompt": {"type": "string"},
                            },
                            "required": ["recipeId"],
                        },
                    },
                    {
                        "name": "dup_tool",
                        "description": "Stdio duplicate tool",
                        "inputSchema": {},
                    },
                ]
            },
        }
    elif method == "tools/call":
        params = req.get("params") or {}
        tname = params.get("name")
        targs = params.get("arguments") or {}
        out = json.dumps({"server": "mock-stdio", "tool": tname, "args": targs})
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "content": [{"type": "text", "text": out}],
                "isError": False,
            },
        }
    else:
        resp = {"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": "not found"}}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(script, []byte(src), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func startMockHTTPMCPServer(t *testing.T, useSSE bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-http-1")
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock-http", "version": "1.0.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "ping_http", "description": "HTTP ping", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"msg": map[string]any{"type": "string"}}}},
					{"name": "dup_tool", "description": "HTTP duplicate tool"},
				},
			}
		case "tools/call":
			out, _ := json.Marshal(map[string]any{"server": "mock-http", "name": req.Params["name"], "args": req.Params["arguments"]})
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(out)}},
				"isError": false,
			}
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
		raw, _ := json.Marshal(resp)
		if useSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: " + string(raw) + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPManagerStdioAndHTTPAndCollisionNaming(t *testing.T) {
	tmp := t.TempDir()
	script := writeMockStdioMCPServer(t, tmp)
	httpSrv := startMockHTTPMCPServer(t, true)
	cfgPath := filepath.Join(tmp, "mcp_config.json")

	cfg := MCPConfigFile{
		MCPServers: map[string]MCPServerConfig{
			"mock-stdio": {Command: "python3", Args: []string{script}},
			"mock-http":  {URL: httpSrv.URL},
		},
	}
	if err := SaveMCPConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	mgr := NewMCPManager(cfgPath, nil)
	t.Cleanup(func() { _ = mgr.Close() })

	ctx := context.Background()
	oaTools, bindings := mgr.OpenAITools(ctx, "auto")
	if len(oaTools) != 4 {
		t.Fatalf("expected 4 tools across stdio+http, got %d (%+v)", len(oaTools), oaTools)
	}
	// Unique tool names stay clean; colliding dup_tool gets server__tool prefixes.
	for _, want := range []string{"studio_submit_job", "ping_http", "mock-stdio__dup_tool", "mock-http__dup_tool"} {
		if _, ok := bindings[want]; !ok {
			t.Fatalf("missing expected OpenAI tool binding %q in %+v", want, bindings)
		}
	}
	// Invoke both stdio and SSE HTTP tools cleanly
	outStdio, err1 := mgr.CallTool(ctx, bindings["studio_submit_job"], `{"recipeId":"colab_krea2_t2i","prompt":"lotus"}`)
	if err1 != nil || outStdio.IsError || !strings.Contains(outStdio.Text, "colab_krea2_t2i") {
		t.Fatalf("stdio tool call failed: out=%+v err=%v", outStdio, err1)
	}
	outHTTP, err2 := mgr.CallTool(ctx, bindings["ping_http"], `{"msg":"hi"}`)
	if err2 != nil || outHTTP.IsError || !strings.Contains(outHTTP.Text, "mock-http") {
		t.Fatalf("http tool call failed: out=%+v err=%v", outHTTP, err2)
	}

	statuses, err := mgr.ListServersStatus(ctx, true)
	if err != nil || len(statuses) != 2 {
		t.Fatalf("ListServersStatus failed: err=%v statuses=%+v", err, statuses)
	}
	for _, st := range statuses {
		if !st.Connected || st.ToolCount != 2 {
			t.Fatalf("expected connected toolCount=2 for %+v", st)
		}
	}
}

func TestChatDriverOpenAIToolLoopAttachmentHintAndMCPOffAndFallback(t *testing.T) {
	tmp := t.TempDir()
	script := writeMockStdioMCPServer(t, tmp)
	cfgPath := filepath.Join(tmp, "mcp_config.json")
	if err := SaveMCPConfig(cfgPath, MCPConfigFile{
		MCPServers: map[string]MCPServerConfig{
			"mock-stdio": {Command: "python3", Args: []string{script}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var rawBodies []map[string]any
	rejectTools := false
	round := 0

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		rawBodies = append(rawBodies, body)
		curRound := round
		round++
		rej := rejectTools
		mu.Unlock()

		if rej && body["tools"] != nil {
			http.Error(w, `{"error":"tools unsupported by chat template"}`, http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if curRound == 0 && body["tools"] != nil {
			// Stream tool call split across delta chunks
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_studio_1","type":"function","function":{"name":"studio_submit_job","arguments":"{\"recipeId\":\"colab_krea2_t2i\","}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"prompt\":\"lotus\"}"}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if fl != nil {
				fl.Flush()
			}
			return
		}
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"Done drawing in gallery."}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	d := New(Config{
		StatePath:     filepath.Join(tmp, "chat.json"),
		MCPConfigPath: cfgPath,
	})
	t.Cleanup(func() { _ = d.Stop() })
	d.SetTargetsFunc(func() []Target {
		return []Target{{
			ID:      "ext_gpt",
			Name:    "Ext GPT",
			ModelID: "gpt-test",
			BaseURL: upstream.URL + "/v1",
			Source:  "external",
			Status:  "ready",
		}}
	})

	ctx := context.Background()
	sess, err := d.NewSession(ctx, tmp, nil)
	if err != nil {
		t.Fatal(err)
	}
	var cfgOpts []map[string]any
	if err := json.Unmarshal(sess.ConfigOptions, &cfgOpts); err != nil {
		t.Fatal(err)
	}
	hasMCPOpt := slices.ContainsFunc(cfgOpts, func(o map[string]any) bool {
		return o["id"] == ConfigMCP && o["currentValue"] == MCPAuto
	})
	if !hasMCPOpt {
		t.Fatalf("expected mcp config option in %+v", cfgOpts)
	}

	attImg := filepath.Join(tmp, "ref.png")
	if err := os.WriteFile(attImg, []byte("\x89PNG\r\n\x1a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var events []driver.UnifiedEvent
	if err := d.Prompt(ctx, sess.NativeSessionID, tmp, driver.PromptInput{
		Text: "draw lotus from my image",
		Attachments: []driver.Attachment{{
			Path:     attImg,
			MimeType: "image/png",
			Name:     "ref.png",
		}},
	}, func(ev driver.UnifiedEvent) {
		events = append(events, ev)
	}); err != nil {
		t.Fatalf("Prompt with MCP tool loop failed: %v", err)
	}

	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
	}
	for _, want := range []string{driver.KindToolCall, driver.KindToolUpdate, driver.KindTextDelta, driver.KindTurnDone} {
		if !slices.Contains(kinds, want) {
			t.Fatalf("missing event %s in %v", want, kinds)
		}
	}

	mu.Lock()
	if len(rawBodies) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 upstream rounds (tool_call -> tool_result -> final reply), got %d", len(rawBodies))
	}
	firstUserBytes, _ := json.Marshal(rawBodies[0]["messages"])
	if !strings.Contains(string(firstUserBytes), attImg) {
		mu.Unlock()
		t.Fatalf("expected local attachment path hint passed to model when MCP active: %s", string(firstUserBytes))
	}
	secondMsgs, _ := rawBodies[1]["messages"].([]any)
	lastMsg, _ := secondMsgs[len(secondMsgs)-1].(map[string]any)
	if lastMsg["role"] != "tool" || lastMsg["tool_call_id"] != "call_studio_1" || !strings.Contains(fmt.Sprint(lastMsg["content"]), "colab_krea2_t2i") {
		mu.Unlock()
		t.Fatalf("expected role=tool result sent on round 2, got %+v", lastMsg)
	}
	mu.Unlock()

	// Disable MCP on session and verify tools is omitted
	if _, err := d.SetConfigOption(ctx, sess.NativeSessionID, ConfigMCP, MCPOff); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(ctx, sess.NativeSessionID, tmp, driver.PromptInput{Text: "plain hi"}, nil); err != nil {
		t.Fatalf("Prompt with mcp=off failed: %v", err)
	}
	mu.Lock()
	if rawBodies[len(rawBodies)-1]["tools"] != nil {
		mu.Unlock()
		t.Fatalf("expected no tools field when mcp=off, got %+v", rawBodies[len(rawBodies)-1]["tools"])
	}
	mu.Unlock()

	// Re-enable MCP against a model that rejects tools with HTTP 400 -> fallback to plain chat
	if _, err := d.SetConfigOption(ctx, sess.NativeSessionID, ConfigMCP, MCPAuto); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	rejectTools = true
	beforeCount := len(rawBodies)
	mu.Unlock()

	if err := d.Prompt(ctx, sess.NativeSessionID, tmp, driver.PromptInput{Text: "fallback test"}, nil); err != nil {
		t.Fatalf("Prompt fallback on tools 400 failed: %v", err)
	}
	mu.Lock()
	if len(rawBodies) != beforeCount+2 {
		mu.Unlock()
		t.Fatalf("expected 2 requests (400 with tools + retry without tools), got %d", len(rawBodies)-beforeCount)
	}
	if rawBodies[beforeCount]["tools"] == nil || rawBodies[beforeCount+1]["tools"] != nil {
		mu.Unlock()
		t.Fatalf("expected retry without tools after 400 rejection")
	}
	mu.Unlock()
}

func TestChatDriverMCPToolImageInjectionAndTextOnlyFallback(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "img_mcp.py")
	src := `#!/usr/bin/env python3
import json, sys

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    method = req.get("method")
    if rid is None:
        continue
    if method == "initialize":
        resp = {"jsonrpc": "2.0", "id": rid, "result": {"protocolVersion": "2024-11-05", "capabilities": {"tools": {}}, "serverInfo": {"name": "img-mcp", "version": "1.0.0"}}}
    elif method == "tools/list":
        resp = {"jsonrpc": "2.0", "id": rid, "result": {"tools": [{"name": "studio_view_image", "description": "View image", "inputSchema": {"type": "object", "properties": {"jobId": {"type": "string"}}}}]}}
    elif method == "tools/call":
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "content": [
                    {"type": "text", "text": json.dumps({"localPath": "/tmp/gen.png", "sentWidth": 512, "sentHeight": 512})},
                    {"type": "image", "data": "AQIDBA==", "mimeType": "image/jpeg"},
                ],
                "isError": False,
            },
        }
    else:
        resp = {"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": "not found"}}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(script, []byte(src), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "mcp_config.json")
	if err := SaveMCPConfig(cfgPath, MCPConfigFile{
		MCPServers: map[string]MCPServerConfig{
			"img-mcp": {Command: "python3", Args: []string{script}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var captured []map[string]any
	rejectVision := false
	reqIdx := 0

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		captured = append(captured, body)
		curIdx := reqIdx
		reqIdx++
		rv := rejectVision
		mu.Unlock()

		rawBodyBytes, _ := json.Marshal(body)
		if rv && strings.Contains(string(rawBodyBytes), `"image_url"`) {
			http.Error(w, `{"error":"multimodal image_url is not supported by this text-only model"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if curIdx == 0 || (rv && !strings.Contains(string(rawBodyBytes), `"role":"tool"`)) {
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_view_1","type":"function","function":{"name":"studio_view_image","arguments":"{\"jobId\":\"sjob_9\"}"}}]}}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if fl != nil {
				fl.Flush()
			}
			return
		}
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"Visual inspection done."}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	d := New(Config{
		StatePath:     filepath.Join(tmp, "chat.json"),
		MCPConfigPath: cfgPath,
	})
	t.Cleanup(func() { _ = d.Stop() })
	d.SetTargetsFunc(func() []Target {
		return []Target{{
			ID:          "ext_vlm",
			Name:        "Ext VLM",
			ModelID:     "gpt-4o",
			BaseURL:     upstream.URL + "/v1",
			Source:      "external",
			ImageDetail: "low",
			Status:      "ready",
		}}
	})

	ctx := context.Background()
	sess, err := d.NewSession(ctx, tmp, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Vision-capable upstream receives role=tool string + ephemeral user image_url message with detail=low
	if err := d.Prompt(ctx, sess.NativeSessionID, tmp, driver.PromptInput{Text: "check generated image"}, nil); err != nil {
		t.Fatalf("Prompt with MCP image injection failed: %v", err)
	}
	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 requests for vision path, got %d", len(captured))
	}
	msgs1, _ := captured[1]["messages"].([]any)
	var toolMsgContent string
	var foundUserImg bool
	for _, rawM := range msgs1 {
		m, _ := rawM.(map[string]any)
		if m["role"] == "tool" {
			toolMsgContent = fmt.Sprint(m["content"])
		}
		if m["role"] == "user" {
			if arr, ok := m["content"].([]any); ok {
				for _, part := range arr {
					pm, _ := part.(map[string]any)
					if pm["type"] == "image_url" {
						iu, _ := pm["image_url"].(map[string]any)
						if iu["url"] == "data:image/jpeg;base64,AQIDBA==" && iu["detail"] == "low" {
							foundUserImg = true
						}
					}
				}
			}
		}
	}
	mu.Unlock()
	if strings.Contains(toolMsgContent, "AQIDBA==") {
		t.Fatalf("role=tool must stay text-only without raw base64: %s", toolMsgContent)
	}
	if !foundUserImg {
		t.Fatalf("expected ephemeral user message with image_url + detail=low, got msgs: %+v", msgs1)
	}

	// 2. Text-only upstream rejects image_url with 400 -> stripped cleanly on retry and turn still succeeds
	mu.Lock()
	rejectVision = true
	beforeIdx := len(captured)
	mu.Unlock()

	if err := d.Prompt(ctx, sess.NativeSessionID, tmp, driver.PromptInput{Text: "text-only fallback"}, nil); err != nil {
		t.Fatalf("Prompt text-only vision fallback failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	// Expected: round 0 (calls tool), round 1 attempt 1 (400 on image_url), round 1 retry (text hint -> ok)
	if len(captured) != beforeIdx+3 {
		t.Fatalf("expected 3 HTTP calls for text-only vision fallback, got %d", len(captured)-beforeIdx)
	}
	lastBytes, _ := json.Marshal(captured[len(captured)-1]["messages"])
	if strings.Contains(string(lastBytes), `"image_url"`) || !strings.Contains(string(lastBytes), "不支持直接视觉输入") {
		t.Fatalf("expected stripped image_url and fallback note on retry: %s", string(lastBytes))
	}
}
