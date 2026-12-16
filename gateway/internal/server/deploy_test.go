package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitDeploymentStatus(t *testing.T, srv *Server, id, want string, timeout time.Duration) ModelDeployment {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		dep, err := srv.deploy.Get(context.Background(), id)
		if err == nil && dep.Status == want {
			return dep
		}
		time.Sleep(15 * time.Millisecond)
	}
	dep, _ := srv.deploy.Get(context.Background(), id)
	t.Fatalf("deployment %s did not reach %q, last=%+v", id, want, dep)
	return dep
}

func TestDeployStoreCRUD(t *testing.T) {
	st, err := openStudioStore(":memory:")
	if err != nil {
		t.Fatalf("open studio store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	dep := ModelDeployment{
		ID:          "dep_test1",
		Name:        "Qwen Test",
		PresetID:    "qwen3-4b",
		ModelID:     "qwen3-4b",
		HFRepo:      "Qwen/Qwen3-4B",
		GPUType:     "T4",
		SessionName: "studio-llm-test1",
		LocalPort:   18000,
		ProviderID:  "colab_dep_test1",
		Status:      deployStatusQueued,
	}
	if err := st.CreateDeployment(ctx, dep); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := st.GetDeployment(ctx, dep.ID)
	if err != nil || got.Name != dep.Name || got.LocalPort != 18000 {
		t.Fatalf("get = %+v err=%v", got, err)
	}
	updated, err := st.UpdateDeployment(ctx, dep.ID, func(d *ModelDeployment) error {
		d.Status = deployStatusReady
		d.ReadyAt = studioNowISO()
		return nil
	})
	if err != nil || updated.Status != deployStatusReady || updated.ReadyAt == "" {
		t.Fatalf("update = %+v err=%v", updated, err)
	}
	list, err := st.ListDeployments(ctx, 10)
	if err != nil || len(list) != 1 || list[0].ID != dep.ID {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if _, err := st.GetDeployment(ctx, "missing"); err != errStudioNotFound {
		t.Fatalf("missing err = %v, want errStudioNotFound", err)
	}

	// Second deployment stuck mid-launch should be flipped by the restart helper.
	stuck := dep
	stuck.ID = "dep_test2"
	stuck.SessionName = "studio-llm-test2"
	stuck.Status = deployStatusInstalling
	if err := st.CreateDeployment(ctx, stuck); err != nil {
		t.Fatalf("create stuck: %v", err)
	}
	n, err := st.MarkInterruptedDeploymentsFailed(ctx, "gateway restarted")
	if err != nil || n != 1 {
		t.Fatalf("mark interrupted n=%d err=%v", n, err)
	}
	got2, _ := st.GetDeployment(ctx, "dep_test2")
	if got2.Status != deployStatusFailed || !strings.Contains(got2.Error, "gateway restarted") {
		t.Fatalf("stuck after mark = %+v", got2)
	}
}

func TestDeployPresetValidation(t *testing.T) {
	if _, _, err := validateDeployRequest("qwen3-8b", "L4"); err != nil {
		t.Fatalf("qwen3-8b on L4 should be valid: %v", err)
	}
	if _, _, err := validateDeployRequest("qwen3-32b-awq", "A100"); err != nil {
		t.Fatalf("qwen3-32b-awq on A100 should be valid: %v", err)
	}
	if _, _, err := validateDeployRequest("nope", "L4"); err == nil {
		t.Fatal("unknown preset must be rejected")
	}
	if _, _, err := validateDeployRequest("qwen3-32b-awq", "T4"); err == nil {
		t.Fatal("32B on T4 must be rejected")
	}
	if _, _, err := validateDeployRequest("qwen3-8b", "NOPE"); err == nil {
		t.Fatal("unknown GPU must be rejected")
	}
	if got := presetContextLen(deployPresets[0], "T4"); got != 16384 {
		t.Fatalf("T4 ctx len = %d, want 16384", got)
	}
	if got := dtypeForDeployGPU("T4"); got != "float16" {
		t.Fatalf("T4 dtype = %q, want float16", got)
	}
	if got := dtypeForDeployGPU("L4"); got != "bfloat16" {
		t.Fatalf("L4 dtype = %q, want bfloat16", got)
	}
}

func TestDeployLifecycleHTTP(t *testing.T) {
	srv, ts, tmp := newStudioTestEnv(t)
	srv.deploy.codexHome = filepath.Join(tmp, "codex")

	var mu sync.Mutex
	var runnerCalls []string
	srv.deploy.runRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		mu.Lock()
		runnerCalls = append(runnerCalls, strings.Join(args, " "))
		mu.Unlock()
		if len(args) > 0 && args[0] == "bootstrap" {
			for _, line := range []string{
				`{"event":"stage","status":"starting_gpu","label":"分配 Colab T4 显卡…","pct":10}`,
				`{"event":"stage","status":"installing","label":"安装 vLLM…","pct":40}`,
				`{"event":"stage","status":"starting_server","label":"加载模型…","pct":70}`,
				`{"event":"ready","model":"qwen3-4b"}`,
			} {
				if onLine != nil {
					onLine(line)
				}
			}
		}
		return nil
	}
	srv.deploy.runTunnel = func(ctx context.Context, dep ModelDeployment, logPath string) error {
		<-ctx.Done()
		return nil
	}
	srv.deploy.probe = func(ctx context.Context, baseURL string) error { return nil }
	srv.deploy.sessionExists = func(ctx context.Context, sessionName string) (bool, error) {
		return true, nil
	}

	code, body, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/deployments", map[string]any{
		"presetId": "qwen3-4b",
		"gpuType":  "T4",
		"name":     "本地 Qwen",
	})
	if code != http.StatusAccepted {
		t.Fatalf("POST /api/deployments status=%d body=%s", code, raw)
	}
	depMap, _ := body["deployment"].(map[string]any)
	id, _ := depMap["id"].(string)
	if id == "" {
		t.Fatalf("missing deployment id: %s", raw)
	}

	dep := waitDeploymentStatus(t, srv, id, deployStatusReady, 3*time.Second)
	if dep.LocalPort < deployPortBase || dep.LocalPort >= deployPortBase+deployPortRange {
		t.Fatalf("local port = %d out of range", dep.LocalPort)
	}
	if !strings.HasPrefix(dep.SessionName, "studio-llm-") {
		t.Fatalf("session name = %q", dep.SessionName)
	}
	if dep.ProviderID == "" || dep.ModelID != "qwen3-4b" {
		t.Fatalf("unexpected deployment = %+v", dep)
	}

	// Codex provider feed + catalog should now advertise the ready deployment.
	providersRaw, err := os.ReadFile(filepath.Join(srv.deploy.codexHome, grockCodexProvidersFile))
	if err != nil {
		t.Fatalf("read providers feed: %v", err)
	}
	var providers []grockCodexProvider
	if err := json.Unmarshal(providersRaw, &providers); err != nil {
		t.Fatalf("parse providers feed: %v", err)
	}
	if len(providers) != 1 || providers[0].ID != dep.ProviderID || providers[0].BaseURL != dep.LocalBaseURL() || providers[0].WireAPI != "responses" {
		t.Fatalf("providers feed = %+v", providers)
	}
	catalogRaw, err := os.ReadFile(filepath.Join(srv.deploy.codexHome, grockCodexCatalogFile))
	if err != nil || !strings.Contains(string(catalogRaw), `"slug": "qwen3-4b"`) {
		t.Fatalf("catalog feed = %s err=%v", string(catalogRaw), err)
	}

	// List endpoint returns presets, gpus and the deployment.
	code, body, raw = doStudioJSON(t, http.MethodGet, ts.URL+"/api/deployments", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/deployments status=%d", code)
	}
	if deps, _ := body["deployments"].([]any); len(deps) != 1 {
		t.Fatalf("deployments len = %d raw=%s", len(deps), raw)
	}
	if presets, _ := body["presets"].([]any); len(presets) < 4 {
		t.Fatalf("presets len = %d", len(presets))
	}

	// Logs endpoint returns the runner stage output.
	code, _, raw = doStudioJSON(t, http.MethodGet, ts.URL+"/api/deployments/"+id+"/logs", nil)
	if code != http.StatusOK || !strings.Contains(raw, "安装 vLLM") {
		t.Fatalf("logs status=%d body=%s", code, raw)
	}

	// Stop releases the session and clears the provider feed.
	code, _, raw = doStudioJSON(t, http.MethodDelete, ts.URL+"/api/deployments/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE status=%d body=%s", code, raw)
	}
	waitDeploymentStatus(t, srv, id, deployStatusStopped, 3*time.Second)
	providersRaw, _ = os.ReadFile(filepath.Join(srv.deploy.codexHome, grockCodexProvidersFile))
	if err := json.Unmarshal(providersRaw, &providers); err != nil || len(providers) != 0 {
		t.Fatalf("providers after stop = %s err=%v", string(providersRaw), err)
	}
	mu.Lock()
	joined := strings.Join(runnerCalls, " | ")
	mu.Unlock()
	if !strings.Contains(joined, "bootstrap --spec") || !strings.Contains(joined, "stop --session "+dep.SessionName) {
		t.Fatalf("runner calls = %s", joined)
	}
}

func TestDeployCreateValidationHTTP(t *testing.T) {
	_, ts, _ := newStudioTestEnv(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"unknown preset", map[string]any{"presetId": "nope", "gpuType": "L4"}},
		{"unsupported gpu", map[string]any{"presetId": "qwen3-32b-awq", "gpuType": "T4"}},
		{"missing gpu", map[string]any{"presetId": "qwen3-8b"}},
		{"missing preset", map[string]any{"gpuType": "L4"}},
	}
	for _, tc := range cases {
		code, _, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/deployments", tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", tc.name, code, raw)
		}
	}
	if code, _, _ := doStudioJSON(t, http.MethodDelete, ts.URL+"/api/deployments/missing", nil); code != http.StatusNotFound {
		t.Fatalf("delete missing status = %d, want 404", code)
	}
}

func TestDeployHealthDegradeAndRecover(t *testing.T) {
	srv, _, tmp := newStudioTestEnv(t)
	srv.deploy.codexHome = filepath.Join(tmp, "codex")

	var healthy atomic.Bool
	healthy.Store(true)
	srv.deploy.runRunner = func(ctx context.Context, args []string, onLine func(string)) error { return nil }
	srv.deploy.runTunnel = func(ctx context.Context, dep ModelDeployment, logPath string) error {
		<-ctx.Done()
		return nil
	}
	srv.deploy.probe = func(ctx context.Context, baseURL string) error {
		if healthy.Load() {
			return nil
		}
		return fmt.Errorf("connection refused")
	}
	srv.deploy.sessionExists = func(ctx context.Context, sessionName string) (bool, error) { return true, nil }

	dep, err := srv.deploy.Create(context.Background(), deployCreateRequest{PresetID: "qwen3-8b", GPUType: "L4"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	waitDeploymentStatus(t, srv, dep.ID, deployStatusReady, 3*time.Second)

	healthy.Store(false)
	srv.deploy.checkHealth(context.Background())
	srv.deploy.checkHealth(context.Background())
	got := waitDeploymentStatus(t, srv, dep.ID, deployStatusDegraded, time.Second)
	if !strings.Contains(got.StageLabel, "健康检查") {
		t.Fatalf("degraded label = %q", got.StageLabel)
	}

	healthy.Store(true)
	srv.deploy.checkHealth(context.Background())
	waitDeploymentStatus(t, srv, dep.ID, deployStatusReady, time.Second)

	if _, err := srv.deploy.Stop(context.Background(), dep.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestDeployReconcileAfterRestart(t *testing.T) {
	srv, _, tmp := newStudioTestEnv(t)
	srv.deploy.codexHome = filepath.Join(tmp, "codex")
	ctx := context.Background()

	// A ready deployment whose Colab session vanished must be marked failed.
	gone := ModelDeployment{
		ID: "dep_gone", Name: "gone", PresetID: "qwen3-8b", ModelID: "qwen3-8b",
		GPUType: "L4", SessionName: "studio-llm-gone", LocalPort: 18001,
		ProviderID: "colab_dep_gone", Status: deployStatusReady,
	}
	if err := srv.deploy.store.CreateDeployment(ctx, gone); err != nil {
		t.Fatal(err)
	}
	// Another one mid-install must be failed by the interrupted marker.
	mid := gone
	mid.ID = "dep_mid"
	mid.SessionName = "studio-llm-mid"
	mid.LocalPort = 18002
	mid.Status = deployStatusInstalling
	if err := srv.deploy.store.CreateDeployment(ctx, mid); err != nil {
		t.Fatal(err)
	}
	srv.deploy.sessionExists = func(ctx context.Context, sessionName string) (bool, error) {
		return false, nil
	}
	srv.deploy.reconcile(ctx)

	gotGone, _ := srv.deploy.Get(ctx, "dep_gone")
	if gotGone.Status != deployStatusFailed || !strings.Contains(gotGone.Error, "Colab") {
		t.Fatalf("gone after reconcile = %+v", gotGone)
	}
	gotMid, _ := srv.deploy.Get(ctx, "dep_mid")
	if gotMid.Status != deployStatusFailed || !strings.Contains(gotMid.Error, "gateway") {
		t.Fatalf("mid after reconcile = %+v", gotMid)
	}
}

func TestDeploySpecBuildingForEngines(t *testing.T) {
	// vLLM preset (Qwen3-8B on L4)
	dep := ModelDeployment{
		ID: "dep_x", Name: "q38", PresetID: "qwen3-8b", ModelID: "qwen3-8b",
		HFRepo: "Qwen/Qwen3-8B", GPUType: "L4",
		SessionName: "studio-llm-x", LocalPort: 18000, Status: deployStatusQueued,
	}
	preset, ok := findDeployPreset(dep.PresetID)
	if !ok {
		t.Fatalf("preset missing")
	}
	spec, err := buildDeploySpec(dep, preset)
	if err != nil {
		t.Fatalf("vllm spec: %v", err)
	}
	if spec["engine"] != "vllm" {
		t.Fatalf("vllm spec = %+v", spec)
	}
	if spec["max_model_len"] != 32768 || spec["dtype"] != "bfloat16" {
		t.Fatalf("vllm L4 spec dtype/ctx = %+v", spec)
	}
	if _, _, err := validateDeployRequest("qwen3.5-9b-abliterated-gguf", "T4"); err != nil {
		t.Fatalf("Qwen3.5 9B GGUF on T4 should be valid: %v", err)
	}
	if _, _, err := validateDeployRequest("qwen3.5-4b-abliterated-gguf", "T4"); err != nil {
		t.Fatalf("Qwen3.5 4B GGUF on T4 should be valid: %v", err)
	}
	if spec["tool_call_parser"] != "hermes" || spec["reasoning_parser"] != "qwen3" {
		t.Fatalf("vllm parsers = %+v", spec)
	}

	// llama.cpp preset (Qwen4 abliterated on L4)
	q4, ok := findDeployPreset("qwen4-35b-a3b-abliterated")
	if !ok {
		t.Fatalf("qwen4 preset missing")
	}
	q4dep := ModelDeployment{
		ID: "dep_q4", Name: "q4", PresetID: q4.ID, ModelID: q4.ModelID, GPUType: "L4",
		SessionName: "studio-llm-q4", LocalPort: 18001, Status: deployStatusQueued,
	}
	lspec, err := buildDeploySpec(q4dep, q4)
	if err != nil {
		t.Fatalf("llama spec: %v", err)
	}
	if lspec["engine"] != "llama_cpp" {
		t.Fatalf("llama spec engine = %v", lspec["engine"])
	}
	files, _ := lspec["gguf_files"].([]string)
	if len(files) != 2 {
		t.Fatalf("gguf files = %v", lspec["gguf_files"])
	}
	if lspec["model_id"] != "qwen4-35b-a3b-abliterated" {
		t.Fatalf("model id = %v", lspec["model_id"])
	}
	if _, _, err := validateDeployRequest("qwen4-35b-a3b-abliterated", "T4"); err == nil {
		t.Fatalf("qwen4 on T4 must be rejected")
	}
	if _, _, err := validateDeployRequest("qwen3.5-9b-abliterated-gguf", "T4"); err != nil {
		t.Fatalf("qwen3.5-9b gguf on T4 should be valid: %v", err)
	}
}

func TestDeploymentChatProxy(t *testing.T) {
	var gotPath, gotModel, gotSystem string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		if len(body.Messages) > 0 {
			gotSystem = body.Messages[0].Role + ":" + body.Messages[0].Content
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Hello"}}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	srv, ts, _ := newStudioTestEnv(t)
	ctx := context.Background()
	dep := ModelDeployment{
		ID: "dep_chat", Name: "chat", PresetID: "qwen3-8b", ModelID: "qwen3-8b",
		GPUType: "L4", SessionName: "studio-llm-chat", LocalPort: port,
		ProviderID: "colab_dep_chat", Status: deployStatusReady,
	}
	if err := srv.deploy.store.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}

	// Streaming mode.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/deployments/dep_chat/chat",
		strings.NewReader(`{"system":"be nice","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat request: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type = %q", resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(raw), "Hel") || !strings.Contains(string(raw), "lo") {
		t.Fatalf("stream body = %s", raw)
	}
	if gotPath != "/v1/chat/completions" || gotModel != "qwen3-8b" || gotSystem != "system:be nice" {
		t.Fatalf("upstream saw path=%q model=%q system=%q", gotPath, gotModel, gotSystem)
	}

	// Non-streaming mode.
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/deployments/dep_chat/chat",
		strings.NewReader(`{"stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("chat non-stream: %v", err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(raw2), "Hello") {
		t.Fatalf("non-stream status=%d body=%s", resp2.StatusCode, raw2)
	}

	// Not-ready deployment must be rejected cleanly.
	notReady := dep
	notReady.ID = "dep_wait"
	notReady.SessionName = "studio-llm-wait"
	notReady.Status = deployStatusStartingServer
	if err := srv.deploy.store.CreateDeployment(ctx, notReady); err != nil {
		t.Fatal(err)
	}
	code, _, raw3 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/deployments/dep_wait/chat",
		map[string]any{"messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if code != http.StatusConflict {
		t.Fatalf("not-ready status=%d body=%s", code, raw3)
	}
}
