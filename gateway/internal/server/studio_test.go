package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

func newStudioTestEnv(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	tmpDir := t.TempDir()
	reg := driver.NewRegistry()
	srv := New(Config{
		Version:  "test",
		DataDir:  tmpDir,
		Registry: reg,
		Store:    store.NewMemory(),
	})
	srv.studio.bailian = newStudioBailianInspector(filepath.Join(tmpDir, "missing-bailian.json"), "bl")
	srv.studio.bailian.skipQuota = true
	srv.deploy.codexHome = filepath.Join(tmpDir, "codex")
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, tmpDir
}

func doStudioJSON(t *testing.T, method, url string, body any) (int, map[string]any, string) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal req: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func TestStudioBailianChannelsRedactionAndGuard(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	cfgPath := filepath.Join(tmpDir, "bailian.json")
	secretKey := "sk-super-secret-do-not-leak-9999"
	secretAK := "LTAI-SECRET-AK-DO-NOT-LEAK"
	cfgDoc := map[string]any{
		"active_config":     "swas",
		"api_key":           secretKey,
		"access_key_id":     secretAK,
		"access_key_secret": "super-secret-sk",
		"base_url":          "https://dashscope.aliyuncs.com",
		"workspace_id":      "llm-testws",
		"swas": map[string]any{
			"api_key":              "swas.secret-123",
			"base_url":             "http://" + ln.Addr().String(),
			"default_image_model":  "qwen-image-3.0-pro",
			"watermark":            false,
			"api_key_capabilities": []string{"image.generate", "image.edit"},
		},
		"token-plan": map[string]any{
			"api_key":              "sk-tp-secret-888",
			"base_url":             "https://token-plan.maas.qianwenaiapi.com",
			"default_image_model":  "wan2.7-image",
			"watermark":            false,
			"api_key_capabilities": []string{"image.generate"},
		},
	}
	rawCfg, _ := json.Marshal(cfgDoc)
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	srv.studio.bailian = newStudioBailianInspector(cfgPath, "bl")
	srv.studio.bailian.skipQuota = true

	var mu sync.Mutex
	var ranSpecs []string
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		mu.Lock()
		ranSpecs = append(ranSpecs, strings.Join(args, " "))
		mu.Unlock()
		if len(args) >= 3 && args[0] == "run" && args[1] == "--spec" {
			onLine(`{"event":"stage","status":"running","label":"running","pct":30}`)
			onLine(`{"event":"done","outputs_count":0}`)
		}
		return nil
	}

	code, _, bodyRaw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/channels", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /channels = %d: %s", code, bodyRaw)
	}
	for _, secret := range []string{secretKey, secretAK, "super-secret-sk", "swas.secret-123", "sk-tp-secret-888"} {
		if strings.Contains(bodyRaw, secret) {
			t.Fatalf("channel response leaked secret %q", secret)
		}
	}

	var chResp StudioBailianStatus
	if err := json.Unmarshal([]byte(bodyRaw), &chResp); err != nil {
		t.Fatal(err)
	}
	if !chResp.Available || len(chResp.Channels) != 3 {
		t.Fatalf("unexpected channels count: %+v", chResp)
	}
	if chResp.DefaultChannel != "swas" {
		t.Fatalf("expected defaultChannel=swas when loopback proxy online, got %q", chResp.DefaultChannel)
	}

	// Token Plan lacks image.edit capability -> must return 409 anti-silent-fallback guard
	code, respMap, rawErr := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId":  "bl_img_edit",
		"channelId": "token-plan",
		"params": map[string]any{
			"images": []string{"/tmp/a.png"},
			"prompt": "change background",
		},
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 for missing capability, got %d: %s", code, rawErr)
	}
	if respMap["requiresChannelSwitch"] != true || respMap["suggestedChannel"] != "default" {
		t.Fatalf("expected channel switch prompt, got %v", respMap)
	}

	// Token Plan allows image.generate -> 202 Accepted
	code, _, rawOK := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId":  "bl_t2i",
		"channelId": "token-plan",
		"params":    map[string]any{"prompt": "a lotus in moonlight"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 for allowed capability, got %d: %s", code, rawOK)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ranSpecs)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(ranSpecs) == 0 {
		t.Fatal("expected mock runner to execute submitted Bailian job")
	}
	mu.Unlock()
}

func TestStudioRecipesCRUDAndProtection(t *testing.T) {
	_, ts, _ := newStudioTestEnv(t)

	code, m, raw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/recipes", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /recipes = %d: %s", code, raw)
	}
	list, _ := m["recipes"].([]any)
	if len(list) != 7 {
		t.Fatalf("expected 7 seeded builtin recipes, got %d", len(list))
	}
	foundZIT := false
	for _, rawItem := range list {
		if item, ok := rawItem.(map[string]any); ok && item["id"] == "colab_zit_t2i" {
			foundZIT = true
			if item["family"] != "z_image" {
				t.Fatalf("expected colab_zit_t2i family z_image, got %v", item["family"])
			}
		}
	}
	if !foundZIT {
		t.Fatalf("expected builtin recipe colab_zit_t2i in seeded list")
	}

	// Verify z_image catalog grouping includes zit_bases/* model_other entries as diffusion models.
	hubTmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(hubTmp, "catalog"), 0o755)
	_ = os.WriteFile(filepath.Join(hubTmp, "catalog", "index.json"), []byte(`{
		"schema_version": 1,
		"families": {"z_image": {"display_name": "Z-Image", "architecture": "Z-Image DiT"}},
		"models": [
			{"id": "z1", "canonical_filename": "z_image_turbo_bf16.safetensors", "family": "z_image", "role": "diffusion_model", "preferred_source": "tier1_url", "sources": {"remote_url": "https://example.com/zit.safetensors"}},
			{"id": "z2", "canonical_filename": "zit_beyond_reality_v30.safetensors", "family": "z_image", "role": "model_other", "preferred_source": "tier2_gdrive", "sources": {"gdrive": ["zit_bases/zit_beyond_reality_v30.safetensors"]}}
		]
	}`), 0o644)
	catResp := newStudioCatalogCache(hubTmp).Get(true)
	zAssets := catResp.AssetsByFamily["z_image"]
	if len(zAssets.DiffusionModels) != 2 {
		t.Fatalf("expected 2 z_image diffusion models (including Beyond Reality V30), got %+v", zAssets.DiffusionModels)
	}

	// Overwriting builtin must fail
	code, _, _ = doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/recipes", map[string]any{
		"id":     "bl_t2i",
		"name":   "hacked",
		"engine": "bailian_bl",
		"inputs": []any{},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 overwriting builtin, got %d", code)
	}

	// Deleting builtin must fail
	code, _, _ = doStudioJSON(t, http.MethodDelete, ts.URL+"/api/studio/recipes/bl_t2i", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting builtin, got %d", code)
	}

	// Create custom recipe & delete it
	code, _, raw = doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/recipes", map[string]any{
		"id":     "custom_krea2_test",
		"name":   "我的 Krea2 收藏",
		"engine": "colab_comfy",
		"family": "krea2",
		"inputs": []map[string]any{{"key": "prompt", "type": "textarea", "label": "提示词", "required": true}},
	})
	if code != http.StatusCreated {
		t.Fatalf("POST custom recipe = %d: %s", code, raw)
	}
	code, _, _ = doStudioJSON(t, http.MethodDelete, ts.URL+"/api/studio/recipes/custom_krea2_test", nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE custom recipe = %d", code)
	}
}

func TestStudioColabGuardLeaseTimerAndWS(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	// Shorten lease TTL for timer verification
	_, err := srv.studio.store.SaveSettings(context.Background(), StudioSettings{
		DefaultGPU:      "L4",
		LeaseTTLSec:     60,
		LocalCacheMaxMB: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	stoppedSessions := []string{}
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) == 0 {
			return nil
		}
		switch args[0] {
		case "gpu-sessions":
			onLine(`{"sessions":[{"name":"user-external","endpoint":"m-1","hardware":"A100","shape":"Standard","variant":"GPU","studioManaged":false},{"name":"studio-l4-1001","endpoint":"m-2","hardware":"L4","shape":"Standard","variant":"GPU","studioManaged":true}],"usage":{"balance":500.5,"ratePerHour":1.97,"activeAssignments":2},"ok":true}`)
		case "gpu-stop":
			mu.Lock()
			stoppedSessions = append(stoppedSessions, strings.Join(args, " "))
			mu.Unlock()
			onLine(`{"stopped":"studio-l4-1001"}`)
		case "archive-quark":
			onLine(`{"ok":true,"stdout":"uploaded"}`)
		case "run":
			outFile := filepath.Join(tmpDir, "studio", "outputs", "sample_out.png")
			_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
			_ = os.WriteFile(outFile, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x08\x00\x00\x00\x08\x08\x02\x00\x00\x00"), 0o644)
			onLine(`{"event":"lease_update","session_name":"studio-l4-1001","gpu_type":"L4","loaded_family":"krea2","loaded_models":["krea2_turbo_int8_convrot.safetensors"],"status":"busy"}`)
			onLine(`{"event":"stage","status":"running","label":"出图中 1/1","pct":80}`)
			onLine(fmt.Sprintf(`{"event":"output_ready","seq":1,"kind":"image","local_path":%q,"filename":"sample_out.png","width":896,"height":1152,"size_bytes":32,"elapsed_sec":4.2,"seed":42,"meta":{"recipeId":"colab_krea2_t2i"}}`, outFile))
			onLine(`{"event":"done","outputs_count":1}`)
		}
		return nil
	}

	// A100 without confirmPaidGpu must return 409
	code, m, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "A100",
		"params":   map[string]any{"prompt": "ancient courtyard"},
	})
	if code != http.StatusConflict || m["requiresConfirm"] != true {
		t.Fatalf("expected A100 409 confirm guard, got %d: %s", code, raw)
	}

	// Connect Studio WebSocket to observe snapshot + live frames
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/studio/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial studio ws: %v", err)
	}
	defer conn.Close()

	var snap studioWSFrame
	if err := conn.ReadJSON(&snap); err != nil {
		t.Fatalf("read ws snapshot: %v", err)
	}
	if snap.Type != "studio_snapshot" {
		t.Fatalf("expected studio_snapshot, got %q", snap.Type)
	}

	// Submit L4 job
	code, jobResp, rawJob := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "ancient courtyard"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("POST L4 job = %d: %s", code, rawJob)
	}
	jobObj := jobResp["job"].(map[string]any)
	jobID := jobObj["id"].(string)

	// Expect output_ready and done job_update over WS
	gotOutput := false
	gotDone := false
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	for !(gotOutput && gotDone) {
		var f studioWSFrame
		if err := conn.ReadJSON(&f); err != nil {
			t.Fatalf("ws read waiting for output/done: %v", err)
		}
		if f.Type == "output_ready" {
			gotOutput = true
		}
		if f.Type == "job_update" {
			if p, ok := f.Payload.(map[string]any); ok && p["id"] == jobID && p["status"] == jobStatusDone {
				gotDone = true
			}
		}
	}

	// Verify activeLease & external session separation
	code, gpuMap, rawGPU := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/gpu?refresh=1", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /gpu = %d: %s", code, rawGPU)
	}
	ext, _ := gpuMap["externalSessions"].([]any)
	if len(ext) != 1 {
		t.Fatalf("expected 1 external session, got %v", gpuMap["externalSessions"])
	}
	lease, _ := gpuMap["activeLease"].(map[string]any)
	if lease == nil || lease["sessionName"] != "studio-l4-1001" || lease["expiresAt"] == "" {
		t.Fatalf("expected active studio lease with expiresAt, got %v", lease)
	}

	// Stopping non-studio session must be refused
	if err := srv.studio.stopStudioSession(context.Background(), "user-external", "test"); err == nil {
		t.Fatal("expected refusal stopping external Colab session")
	}

	// Extend lease & stop lease
	code, _, rawExt := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/gpu/extend", nil)
	if code != http.StatusOK {
		t.Fatalf("POST /gpu/extend = %d: %s", code, rawExt)
	}

	// Archive output & prune local cache
	_, outsMap, _ := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/outputs", nil)
	outs := outsMap["outputs"].([]any)
	outID := outs[0].(map[string]any)["id"].(string)
	code, _, rawArch := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/outputs/"+outID+"/archive", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("POST archive = %d: %s", code, rawArch)
	}
	code, pruneMap, rawPrune := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/cache/prune", map[string]any{})
	if code != http.StatusOK || pruneMap["prunedCount"].(float64) != 1 {
		t.Fatalf("POST prune = %d: %s", code, rawPrune)
	}

	// Stop active studio lease
	code, _, rawStop := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/gpu/stop", nil)
	if code != http.StatusOK {
		t.Fatalf("POST /gpu/stop = %d: %s", code, rawStop)
	}
	mu.Lock()
	if len(stoppedSessions) != 1 || !strings.Contains(stoppedSessions[0], "studio-l4-1001") {
		t.Fatalf("unexpected stopped sessions: %v", stoppedSessions)
	}
	mu.Unlock()
}

func TestStudioUploadAndBootstrap(t *testing.T) {
	_, ts, _ := newStudioTestEnv(t)

	// Upload multipart PNG
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "ref.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00"))
	_ = mw.Close()

	resp, err := http.Post(ts.URL+"/api/studio/uploads", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload status = %d: %s", resp.StatusCode, string(raw))
	}
	var up map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&up)
	if !strings.HasSuffix(up["path"].(string), ".png") || !strings.Contains(up["thumbUrl"].(string), "/api/files/thumb") {
		t.Fatalf("unexpected upload response: %v", up)
	}

	// Bootstrap check
	code, boot, rawBoot := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/bootstrap", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /bootstrap = %d: %s", code, rawBoot)
	}
	if len(boot["recipes"].([]any)) != 7 {
		t.Fatalf("expected 7 recipes in bootstrap, got %v", boot["recipes"])
	}
}

func TestStudioColabGPUSwitchClearsStaleSessionAndStopsOldLease(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)
	ctx := context.Background()

	// Seed an active L4 hot lease loaded with krea2.
	if err := srv.studio.store.UpsertLease(ctx, StudioGPULease{
		ID:           "lease_old_l4",
		SessionName:  "studio-l4-1001",
		GPUType:      "L4",
		Status:       leaseStatusReady,
		LoadedFamily: "krea2",
		LoadedModels: []string{"krea2_turbo_int8_convrot.safetensors"},
		StartedAt:    studioNowISO(),
		LastActiveAt: studioNowISO(),
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var capturedSpec map[string]any
	h100Created := false
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) == 0 {
			return nil
		}
		if args[0] == "gpu-sessions" {
			mu.Lock()
			created := h100Created
			mu.Unlock()
			if created {
				onLine(`{"sessions":[{"name":"studio-l4-1001","endpoint":"m-1","hardware":"L4","shape":"Standard","variant":"GPU","studioManaged":true},{"name":"studio-h100-2002","endpoint":"m-9","hardware":"H100","shape":"Standard","variant":"GPU","studioManaged":true}],"usage":{"balance":500.0},"ok":true}`)
			} else {
				onLine(`{"sessions":[{"name":"studio-l4-1001","endpoint":"m-1","hardware":"L4","shape":"Standard","variant":"GPU","studioManaged":true}],"usage":{"balance":500.0},"ok":true}`)
			}
			return nil
		}
		if args[0] == "run" {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--spec" {
					raw, err := os.ReadFile(args[i+1])
					if err == nil {
						mu.Lock()
						_ = json.Unmarshal(raw, &capturedSpec)
						mu.Unlock()
					}
				}
			}
			mu.Lock()
			h100Created = true
			mu.Unlock()
			outFile := filepath.Join(tmpDir, "studio", "outputs", "h100_out.png")
			_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
			_ = os.WriteFile(outFile, []byte("\x89PNG\r\n\x1a\n"), 0o644)
			onLine(`{"event":"lease_update","session_name":"studio-h100-2002","gpu_type":"H100","loaded_family":"krea2","loaded_models":["krea2_turbo_int8_convrot.safetensors"],"status":"busy"}`)
			onLine(fmt.Sprintf(`{"event":"output_ready","seq":1,"kind":"image","local_path":%q,"filename":"h100_out.png","width":896,"height":1152,"size_bytes":8,"elapsed_sec":1.5,"seed":7,"meta":{"recipeId":"colab_krea2_t2i"}}`, outFile))
			onLine(`{"event":"done","outputs_count":1}`)
		}
		return nil
	}

	// H100 without confirmPaidGpu must return 409 guard.
	code, m, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "H100",
		"params":   map[string]any{"prompt": "neon rain"},
	})
	if code != http.StatusConflict || m["requiresConfirm"] != true || m["gpuType"] != "H100" {
		t.Fatalf("expected H100 409 confirm guard, got %d: %s", code, raw)
	}

	// Confirm H100 switch and verify job runs without stale L4 session/prev_family.
	code, jobResp, rawJob := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId":       "colab_krea2_t2i",
		"gpuType":        "H100",
		"confirmPaidGpu": true,
		"params":         map[string]any{"prompt": "neon rain"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("POST H100 job = %d: %s", code, rawJob)
	}
	jobID := jobResp["job"].(map[string]any)["id"].(string)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, err := srv.studio.store.GetJob(ctx, jobID)
		if err == nil && j.Status == jobStatusDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	j, err := srv.studio.store.GetJob(ctx, jobID)
	if err != nil || j.Status != jobStatusDone {
		t.Fatalf("expected H100 job done, got err=%v status=%v", err, j.Status)
	}

	mu.Lock()
	spec := capturedSpec
	mu.Unlock()
	if spec["gpu_type"] != "H100" {
		t.Fatalf("expected spec gpu_type=H100, got %v", spec["gpu_type"])
	}
	if spec["session_name"] != "" || spec["prev_family"] != "" {
		t.Fatalf("expected stale session_name/prev_family cleared on GPU switch, got session=%q prev_family=%q", spec["session_name"], spec["prev_family"])
	}

	active, err := srv.studio.store.GetActiveLease(ctx)
	if err != nil || active == nil || active.SessionName != "studio-h100-2002" || active.GPUType != "H100" {
		t.Fatalf("expected active H100 lease, got err=%v lease=%+v", err, active)
	}
	activeLeases, err := srv.studio.store.ListActiveLeases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seenActive := map[string]bool{}
	for _, l := range activeLeases {
		seenActive[l.SessionName] = true
	}
	if !seenActive["studio-h100-2002"] || !seenActive["studio-l4-1001"] {
		t.Fatalf("expected both H100 and L4 leases active under multi-GPU mode, got %+v", activeLeases)
	}

	gCode, gResp, gRaw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/gpu?refresh=1", nil)
	if gCode != http.StatusOK {
		t.Fatalf("GET /api/studio/gpu failed: %d %s", gCode, gRaw)
	}
	apiLeases, _ := gResp["activeLeases"].([]any)
	if len(apiLeases) != 2 {
		t.Fatalf("expected 2 activeLeases from /api/studio/gpu, got %d: %s", len(apiLeases), gRaw)
	}
	apiNames := map[string]bool{}
	for _, item := range apiLeases {
		if m, ok := item.(map[string]any); ok {
			apiNames[fmt.Sprint(m["sessionName"])] = true
		}
	}
	if !apiNames["studio-h100-2002"] || !apiNames["studio-l4-1001"] {
		t.Fatalf("expected both studio-h100-2002 and studio-l4-1001 in activeLeases, got %v", apiNames)
	}
}

func TestStudioReverseAndEnhancePrompt(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	cfgPath := filepath.Join(tmpDir, "bailian.json")
	cfgDoc := map[string]any{
		"active_config":     "swas",
		"api_key":           "sk-default-secret",
		"base_url":          "https://dashscope.aliyuncs.com",
		"workspace_id":      "llm-testws",
		"swas": map[string]any{
			"api_key":              "swas.secret-123",
			"base_url":             "http://" + ln.Addr().String(),
			"default_text_model":   "qwen3.8-max",
			"api_key_capabilities": []string{"image.generate", "text.chat", "vision.describe"},
		},
		"token-plan": map[string]any{
			"api_key":              "sk-tp-secret",
			"base_url":             "https://token-plan.maas.qianwenaiapi.com",
			"default_text_model":   "qwen3.8-max",
			"api_key_capabilities": []string{"image.generate", "text.chat"},
		},
	}
	rawCfg, _ := json.Marshal(cfgDoc)
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	srv.studio.bailian = newStudioBailianInspector(cfgPath, "bl")
	srv.studio.bailian.skipQuota = true

	// 1. Inspect exposes defaultVisionModel, visionModels, defaultTextModel, textModels per channel.
	st := srv.studio.bailian.Inspect(context.Background(), "")
	byID := map[string]StudioBailianChannel{}
	for _, ch := range st.Channels {
		byID[ch.ID] = ch
	}
	if byID["swas"].DefaultVisionModel != "qwen3.8-max" || len(byID["swas"].VisionModels) == 0 {
		t.Fatalf("expected swas defaultVisionModel=qwen3.8-max and preset list, got %+v", byID["swas"])
	}
	if byID["default"].DefaultVisionModel != "qwen3-vl-plus" || len(byID["default"].TextModels) == 0 {
		t.Fatalf("expected default vision=qwen3-vl-plus and textModels, got %+v", byID["default"])
	}

	// Upload a valid Studio reference PNG.
	upPath := filepath.Join(srv.studio.studioSubdir("uploads"), "sample_ref.png")
	_ = os.MkdirAll(filepath.Dir(upPath), 0o755)
	_ = os.WriteFile(upPath, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x08\x00\x00\x00\x08\x08\x02\x00\x00\x00"), 0o644)

	var revChannel, revModel, revStyle, revExtra string
	var enhChannel, enhModel string
	srv.studio.blReverse = func(ctx context.Context, ch StudioBailianChannel, imagePath, model, style, extra, recipeHint string) (string, error) {
		revChannel, revModel, revStyle, revExtra = ch.ID, model, style, extra
		return "1girl, soft window light, vintage silk dress", nil
	}
	srv.studio.blEnhance = func(ctx context.Context, ch StudioBailianChannel, prompt, model, recipeHint string) (string, error) {
		enhChannel, enhModel = ch.ID, model
		return "enhanced: " + prompt, nil
	}

	// 2. Reject path outside Studio uploads/outputs with 400.
	code, _, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": "/etc/passwd.png",
		"channelId": "swas",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for external path, got %d: %s", code, raw)
	}

	// 3. Reject flag-like custom model string with 400.
	code, _, raw = doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "swas",
		"model":     "--help",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for flag injection model, got %d: %s", code, raw)
	}

	// 4. Restricted channel lacking vision.describe returns 409 anti-silent-fallback conflict.
	code, m, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "token-plan",
	})
	if code != http.StatusConflict || m["requiresChannelSwitch"] != true || m["capability"] != "vision.describe" {
		t.Fatalf("expected 409 vision.describe guard, got %d: %s", code, raw)
	}

	// 5. Valid reverse-prompt with custom provider & custom model.
	code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "default",
		"model":     "qwen4-max",
		"style":     "en_tags",
		"extra":     "focus on lighting",
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 reverse-prompt, got %d: %s", code, raw)
	}
	if resp["channelId"] != "default" || resp["model"] != "qwen4-max" || resp["style"] != "en_tags" {
		t.Fatalf("unexpected reverse response metadata: %v", resp)
	}
	if revChannel != "default" || revModel != "qwen4-max" || revStyle != "en_tags" || revExtra != "focus on lighting" {
		t.Fatalf("unexpected blReverse args: %q %q %q %q", revChannel, revModel, revStyle, revExtra)
	}

	// 6. Enhance prompt forwards custom channel & custom model.
	code, enhResp, rawEnh := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
		"prompt":    "a quiet courtyard in spring",
		"channelId": "token-plan",
		"model":     "qwen3.8-flash",
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 enhance-prompt, got %d: %s", code, rawEnh)
	}
	if enhResp["channelId"] != "token-plan" || enhResp["model"] != "qwen3.8-flash" || enhChannel != "token-plan" || enhModel != "qwen3.8-flash" {
		t.Fatalf("unexpected enhance response/args: resp=%v ch=%q model=%q", enhResp, enhChannel, enhModel)
	}

	// 7. Settings round-trip persists Copilot preferences.
	code, _, rawSet := doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"defaultGpu":          "L4",
		"leaseTtlSec":         600,
		"copilotProvider":     "default",
		"copilotVisionModel":  "qwen4-max",
		"copilotTextModel":    "qwen3.8-flash",
		"copilotReverseStyle": "en_natural",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT settings = %d: %s", code, rawSet)
	}
	_, getSet, _ := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/settings", nil)
	gotSettings := getSet["settings"].(map[string]any)
	if gotSettings["copilotProvider"] != "default" || gotSettings["copilotVisionModel"] != "qwen4-max" || gotSettings["copilotTextModel"] != "qwen3.8-flash" || gotSettings["copilotReverseStyle"] != "en_natural" {
		t.Fatalf("copilot settings did not persist: %v", gotSettings)
	}

	// 8. extractBailianChatText handles string, multimodal parts, output.choices, and fences.
	fencedRaw, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": "```text\nhello world\n```"}}},
	})
	if got := extractBailianChatText(fencedRaw); got != "hello world" {
		t.Fatalf("extract choices fence = %q", got)
	}
	if got := extractBailianChatText([]byte(`{"output":{"choices":[{"message":{"content":[{"type":"text","text":"\"vivid sunset\""}]}}]}}`)); got != "vivid sunset" {
		t.Fatalf("extract output.choices parts = %q", got)
	}
}

func TestStudioDualQueuesAndDynamicColabLeaseRefresh(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)
	ctx := context.Background()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfgPath := filepath.Join(tmpDir, "bailian.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"active_config": "swas",
		"swas": map[string]any{
			"api_key":              "swas.secret",
			"base_url":             "http://" + ln.Addr().String(),
			"api_key_capabilities": []string{"image.generate"},
		},
	})
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)
	srv.studio.bailian = newStudioBailianInspector(cfgPath, "bl")
	srv.studio.bailian.skipQuota = true

	colab1Started := make(chan struct{})
	releaseColab1 := make(chan struct{})
	var mu sync.Mutex
	var job2Session, job2PrevFamily string

	srv.studio.execRunner = func(rctx context.Context, args []string, onLine func(string)) error {
		if len(args) >= 3 && args[0] == "run" && args[1] == "--spec" {
			raw, _ := os.ReadFile(args[2])
			var spec map[string]any
			_ = json.Unmarshal(raw, &spec)
			jobID, _ := spec["job_id"].(string)
			eng, _ := spec["engine"].(string)
			recMap, _ := spec["recipe"].(map[string]any)
			recID, _ := recMap["id"].(string)

			if eng == engineBailianBL {
				onLine(`{"event":"done","outputs_count":0}`)
				return nil
			}
			if recID == "colab_krea2_t2i" {
				close(colab1Started)
				<-releaseColab1
				onLine(`{"event":"lease_update","session_name":"studio-l4-7777","gpu_type":"L4","loaded_family":"krea2","status":"busy"}`)
				onLine(`{"event":"done","outputs_count":0}`)
				return nil
			}
			if recID == "colab_zit_t2i" {
				mu.Lock()
				job2Session, _ = spec["session_name"].(string)
				job2PrevFamily, _ = spec["prev_family"].(string)
				mu.Unlock()
				onLine(`{"event":"lease_update","session_name":"studio-l4-7777","gpu_type":"L4","loaded_family":"z_image","status":"busy"}`)
				onLine(`{"event":"done","outputs_count":0}`)
				return nil
			}
			_ = jobID
		}
		return nil
	}

	// 1. Submit Colab job 1 (blocks on releaseColab1) and queue Colab job 2 (different family) behind it.
	c1, r1, raw1 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "krea portrait"},
	})
	if c1 != http.StatusAccepted {
		t.Fatalf("submit colab1 = %d: %s", c1, raw1)
	}
	<-colab1Started

	c2, r2, raw2 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "zit portrait"},
	})
	if c2 != http.StatusAccepted {
		t.Fatalf("submit colab2 = %d: %s", c2, raw2)
	}
	job2ID := r2["job"].(map[string]any)["id"].(string)
	_ = r1

	// 2. Submit Bailian job while Colab 1 is still running: Bailian must finish concurrently without waiting for Colab!
	cb, rb, rawb := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId":  "bl_t2i",
		"channelId": "swas",
		"params":    map[string]any{"prompt": "moonlight"},
	})
	if cb != http.StatusAccepted {
		t.Fatalf("submit bailian = %d: %s", cb, rawb)
	}
	blJobID := rb["job"].(map[string]any)["id"].(string)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, _ := srv.studio.store.GetJob(ctx, blJobID)
		if j.Status == jobStatusDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if j, _ := srv.studio.store.GetJob(ctx, blJobID); j.Status != jobStatusDone {
		t.Fatalf("expected Bailian job to finish concurrently while Colab busy, status=%q err=%q", j.Status, j.Error)
	}

	// 3. Unblock Colab 1 and verify Colab 2 sees dynamically refreshed lease session + prev_family="krea2".
	close(releaseColab1)
	deadline2 := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline2) {
		j, _ := srv.studio.store.GetJob(ctx, job2ID)
		if j.Status == jobStatusDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if j, _ := srv.studio.store.GetJob(ctx, job2ID); j.Status != jobStatusDone {
		t.Fatalf("expected Colab job 2 done, status=%q err=%q", j.Status, j.Error)
	}
	mu.Lock()
	sName, pFam := job2Session, job2PrevFamily
	mu.Unlock()
	if sName != "studio-l4-7777" || pFam != "krea2" {
		t.Fatalf("expected dynamic refresh on Colab job 2 (session=studio-l4-7777, prev_family=krea2), got session=%q prev_family=%q", sName, pFam)
	}
}

func TestStudioAssetMigrationJobsAndCatalogReload(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)
	ctx := context.Background()

	hubDir := filepath.Join(tmpDir, "hub")
	_ = os.MkdirAll(filepath.Join(hubDir, "catalog"), 0o755)
	idxPath := filepath.Join(hubDir, "catalog", "index.json")
	writeIdx := func(pref string, gdrive []string) {
		doc := map[string]any{
			"schema_version": 1,
			"generated_at":   "now",
			"families":       map[string]any{"z_image": map[string]any{"display_name": "Z-Image", "architecture": "Z-Image DiT"}},
			"models": []any{
				map[string]any{
					"id":                 "z_image__lora__zit_mystic_xxx_v5",
					"canonical_filename": "ZIT-Mystic-XXX-V5.safetensors",
					"family":             "z_image",
					"role":               "lora",
					"precision":          "unknown",
					"size_bytes":         222198192,
					"size_human":         "211.9 MB",
					"preferred_source":   pref,
					"sources": map[string]any{
						"remote_url": nil,
						"gdrive":     gdrive,
						"quark":      []string{"quark_ai_pool/01_Models/loras/z_image/ZIT-Mystic-XXX-V5.safetensors"},
					},
				},
				map[string]any{
					"id":                 "krea2__lora__age",
					"canonical_filename": "age年龄.safetensors",
					"family":             "krea2",
					"role":               "lora",
					"precision":          "unknown",
					"size_bytes":         7200000,
					"size_human":         "6.9 MB",
					"preferred_source":   "tier3_quark",
					"sources": map[string]any{
						"remote_url": nil,
						"gdrive":     []string{},
						"quark":      []string{"quark_ai_pool/01_Models/loras/krea2/age年龄.safetensors"},
					},
				},
			},
		}
		b, _ := json.Marshal(doc)
		_ = os.WriteFile(idxPath, b, 0o644)
	}
	writeIdx("tier3_quark", []string{})
	srv.studio.catalog = newStudioCatalogCache(hubDir)

	migStarted := make(chan struct{})
	releaseMig := make(chan struct{})
	cancelStarted := make(chan struct{})
	var mu sync.Mutex
	var migTargetRel string
	srv.studio.execRunner = func(rctx context.Context, args []string, onLine func(string)) error {
		if len(args) > 0 && args[0] == "migrate-gdrive" {
			var fn, targetRel string
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--filename" {
					fn = args[i+1]
				}
				if args[i] == "--target-rel" {
					targetRel = args[i+1]
				}
			}
			if fn == "age年龄.safetensors" {
				close(cancelStarted)
				<-rctx.Done()
				return rctx.Err()
			}
			mu.Lock()
			migTargetRel = targetRel
			mu.Unlock()
			close(migStarted)
			onLine(`{"event":"progress","pct":50,"speed":"12.5 MiB/s","label":"迁移中 50% (12.5 MiB/s)"}`)
			<-releaseMig
			writeIdx("tier2_gdrive", []string{"zit_loras/ZIT-Mystic-XXX-V5.safetensors"})
			onLine(`{"event":"done","target_gdrive_path":"zit_loras/ZIT-Mystic-XXX-V5.safetensors","size_bytes":222198192}`)
		}
		return nil
	}

	// 1. Submit migration for T3 ZIT LoRA.
	code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/asset-jobs/migrate", map[string]any{
		"assetIds": []string{"z_image__lora__zit_mystic_xxx_v5"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("POST migrate = %d: %s", code, raw)
	}
	created := resp["created"].([]any)
	if len(created) != 1 {
		t.Fatalf("expected 1 created asset job, got %v", resp)
	}
	ajID := created[0].(map[string]any)["id"].(string)
	<-migStarted

	// 2. Duplicate submit while active must skip instead of queuing a duplicate.
	code2, resp2, raw2 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/asset-jobs/migrate", map[string]any{
		"assetIds": []string{"z_image__lora__zit_mystic_xxx_v5"},
	})
	if code2 != http.StatusAccepted {
		t.Fatalf("POST duplicate migrate = %d: %s", code2, raw2)
	}
	if len(resp2["created"].([]any)) != 0 || len(resp2["skipped"].([]any)) != 1 {
		t.Fatalf("expected duplicate skipped, got %v", resp2)
	}

	// 3. Unblock migration and confirm job done + catalog upgraded to tier2_gdrive.
	close(releaseMig)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, err := srv.studio.store.GetAssetJob(ctx, ajID)
		if err == nil && j.Status == jobStatusDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	j, err := srv.studio.store.GetAssetJob(ctx, ajID)
	mu.Lock()
	gotTargetRel := migTargetRel
	mu.Unlock()
	if err != nil || j.Status != jobStatusDone || gotTargetRel != "zit_loras/ZIT-Mystic-XXX-V5.safetensors" {
		t.Fatalf("expected asset job done with zit_loras target, got err=%v job=%+v target=%q", err, j, gotTargetRel)
	}

	_, catResp, rawCat := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/catalog", nil)
	zLoras := catResp["assetsByFamily"].(map[string]any)["z_image"].(map[string]any)["loras"].([]any)
	if len(zLoras) != 1 || zLoras[0].(map[string]any)["preferred_source"] != "tier2_gdrive" {
		t.Fatalf("expected catalog refreshed to tier2_gdrive, got %s", rawCat)
	}

	// 4. Submit second LoRA migration and cancel it mid-flight.
	cCancel, rCancel, rawCancel := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/asset-jobs/migrate", map[string]any{
		"filenames": []string{"age年龄.safetensors"},
	})
	if cCancel != http.StatusAccepted {
		t.Fatalf("POST second migrate = %d: %s", cCancel, rawCancel)
	}
	cancelID := rCancel["created"].([]any)[0].(map[string]any)["id"].(string)
	<-cancelStarted
	codeC, _, rawC := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/asset-jobs/"+cancelID+"/cancel", map[string]any{})
	if codeC != http.StatusOK {
		t.Fatalf("POST cancel asset job = %d: %s", codeC, rawC)
	}
	deadlineC := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineC) {
		jc, _ := srv.studio.store.GetAssetJob(ctx, cancelID)
		if jc.Status == jobStatusCancelled {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if jc, _ := srv.studio.store.GetAssetJob(ctx, cancelID); jc.Status != jobStatusCancelled {
		t.Fatalf("expected cancelled asset job, got %+v", jc)
	}
}

func TestStudioColabReversePromptAndBusyConflict(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	// Configure a minimal catalog containing one VLM model + paired mmproj.
	hubDir := filepath.Join(tmpDir, "hub_vlm")
	_ = os.MkdirAll(filepath.Join(hubDir, "catalog"), 0o755)
	idxDoc := map[string]any{
		"schema_version": 1,
		"generated_at":   "2026-12-16T00:00:00Z",
		"families":       map[string]any{},
		"models": []any{
			map[string]any{
				"id":                    "utility_vlm_tagger__llm_vlm__qwen3_5_9b_uncensored_hauhaucs_aggressive_q4_k_m",
				"canonical_filename":    "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf",
				"family":                "utility_vlm_tagger",
				"role":                  "llm_vlm",
				"size_human":            "5.24 GB",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/q4.gguf",
				"sources":               map[string]any{"gdrive": []any{}, "quark": []any{}},
			},
			map[string]any{
				"id":                    "utility_vlm_tagger__llm_vlm__mmproj_qwen3_5_9b_uncensored_hauhaucs_aggressive_bf16",
				"canonical_filename":    "mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf",
				"family":                "utility_vlm_tagger",
				"role":                  "llm_vlm",
				"size_human":            "879.0 MB",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/mm.gguf",
				"sources":               map[string]any{"gdrive": []any{}, "quark": []any{}},
			},
		},
	}
	bIdx, _ := json.Marshal(idxDoc)
	_ = os.WriteFile(filepath.Join(hubDir, "catalog", "index.json"), bIdx, 0o644)
	srv.studio.catalog = newStudioCatalogCache(hubDir)

	vlms := srv.studio.catalog.ListColabVLMModels()
	if len(vlms) != 1 || vlms[0].Filename != "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf" || vlms[0].MmprojFilename == "" || !vlms[0].Recommended {
		t.Fatalf("unexpected ListColabVLMModels result: %+v", vlms)
	}

	// Setup valid Bailian channel + upload image + colab_gpu copilot preference.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	cfgPath := filepath.Join(tmpDir, "bailian.json")
	cfgDoc := map[string]any{
		"active_config": "swas",
		"swas": map[string]any{
			"api_key":              "swas.secret",
			"base_url":             "http://" + ln.Addr().String(),
			"default_text_model":   "qwen3.8-max",
			"api_key_capabilities": []string{"image.generate", "text.chat", "vision.describe"},
		},
	}
	rawCfg, _ := json.Marshal(cfgDoc)
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)
	srv.studio.bailian = newStudioBailianInspector(cfgPath, "bl")
	srv.studio.bailian.skipQuota = true

	var enhCh string
	srv.studio.blEnhance = func(ctx context.Context, ch StudioBailianChannel, prompt, model, recipeHint string) (string, error) {
		enhCh = ch.ID
		return "enhanced: " + prompt, nil
	}

	upPath := filepath.Join(srv.studio.studioSubdir("uploads"), "vlm_test.png")
	_ = os.MkdirAll(filepath.Dir(upPath), 0o755)
	_ = os.WriteFile(upPath, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x08\x00\x00\x00\x08\x08\x02\x00\x00\x00"), 0o644)

	var seenCmd string
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) > 0 && args[0] == "reverse-prompt-colab" {
			seenCmd = args[0]
			onLine(`{"event":"lease_update","session_name":"studio-l4-9001","gpu_type":"L4","loaded_family":"vlm_reverse","status":"busy"}`)
			onLine(`{"event":"stage","status":"running","label":"热驻留极速视觉反推中…","pct":82}`)
			onLine(`{"event":"reverse_result","prompt":"cinematic silk gown by lantern light","model":"Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf","gpu_type":"L4","session_name":"studio-l4-9001","hot_hit":true}`)
		}
		return nil
	}

	// 1. Reverse prompt via colab_gpu succeeds and updates lease to vlm_reverse / ready.
	code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
		"style":     "en_natural",
		"requestId": "req_123",
	})
	if code != http.StatusOK || seenCmd != "reverse-prompt-colab" {
		t.Fatalf("expected 200 colab reverse-prompt, got %d (%s), seenCmd=%q", code, raw, seenCmd)
	}
	if resp["prompt"] != "cinematic silk gown by lantern light" || resp["channelId"] != "colab_gpu" || resp["hotHit"] != true || resp["sessionName"] != "studio-l4-9001" {
		t.Fatalf("unexpected colab reverse response: %v", resp)
	}

	lease, err := srv.studio.store.GetActiveLease(context.Background())
	if err != nil || lease == nil || lease.LoadedFamily != "vlm_reverse" || lease.Status != leaseStatusReady {
		t.Fatalf("expected active lease vlm_reverse ready, got err=%v lease=%+v", err, lease)
	}

	// 2. While a Colab image generation job is active, colab_gpu reverse-prompt returns 409 conflict.
	srv.studio.mu.Lock()
	srv.studio.slotForGPULocked("L4").activeJobID = "sjob_generating"
	srv.studio.mu.Unlock()
	codeBusy, respBusy, rawBusy := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
	})
	srv.studio.mu.Lock()
	srv.studio.slotForGPULocked("L4").activeJobID = ""
	srv.studio.mu.Unlock()
	if codeBusy != http.StatusConflict || respBusy["gpuBusy"] != true {
		t.Fatalf("expected 409 gpuBusy when Colab job active, got %d: %s", codeBusy, rawBusy)
	}

	// 3. Even if CopilotProvider is saved as "colab_gpu", EnhancePrompt falls back cleanly to Bailian.
	codePut, _, rawPut := doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"defaultGpu":      "L4",
		"copilotProvider": "colab_gpu",
	})
	if codePut != http.StatusOK {
		t.Fatalf("PUT settings failed: %d %s", codePut, rawPut)
	}
	codeEnh, enhResp, rawEnh := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
		"prompt": "lantern alley in rain",
	})
	if codeEnh != http.StatusOK || enhCh != "swas" || enhResp["channelId"] != "swas" {
		t.Fatalf("expected EnhancePrompt Bailian fallback when copilotProvider=colab_gpu, got %d (%s) enhCh=%q", codeEnh, rawEnh, enhCh)
	}
}

func TestStudioGalleryPaginationAndBatchManage(t *testing.T) {
	srv, ts, _ := newStudioTestEnv(t)
	ctx := context.Background()

	if err := srv.studio.store.CreateJob(ctx, StudioJob{
		ID:         "job_pag_1",
		Engine:     "colab_comfy",
		RecipeID:   "qwen-2.1",
		RecipeName: "Qwen",
		Status:     jobStatusDone,
	}); err != nil {
		t.Fatalf("create job 1: %v", err)
	}
	if err := srv.studio.store.CreateJob(ctx, StudioJob{
		ID:         "job_pag_2",
		Engine:     "bailian_bl",
		RecipeID:   "wan-2.7",
		RecipeName: "Wan",
		Status:     jobStatusDone,
	}); err != nil {
		t.Fatalf("create job 2: %v", err)
	}

	outDir := srv.studio.studioSubdir("outputs")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir outputs: %v", err)
	}
	writeOut := func(id, jobID, filename, kind, createdAt, content string, pruned bool) string {
		t.Helper()
		var localPath string
		if !pruned {
			localPath = filepath.Join(outDir, id+"_"+filename)
			if err := os.WriteFile(localPath, []byte(content), 0o644); err != nil {
				t.Fatalf("write output %s: %v", id, err)
			}
		}
		if err := srv.studio.store.InsertOutput(ctx, StudioOutput{
			ID:          id,
			JobID:       jobID,
			Seq:         1,
			Kind:        kind,
			LocalPath:   localPath,
			Filename:    filename,
			SizeBytes:   int64(len(content)),
			LocalPruned: pruned,
			CreatedAt:   createdAt,
		}); err != nil {
			t.Fatalf("insert output %s: %v", id, err)
		}
		return localPath
	}

	p1 := writeOut("out_1", "job_pag_1", "img1.png", "image", "2026-12-16T00:01:00Z", "img1-bytes", false)
	p2 := writeOut("out_2", "job_pag_1", "contact_sheet.jpg", "contact_sheet", "2026-12-16T00:02:00Z", "sheetA-bytes", false)
	_ = writeOut("out_3", "job_pag_2", "img3.png", "image", "2026-12-16T00:03:00Z", "img3-bytes", false)
	_ = writeOut("out_4", "job_pag_2", "contact_sheet.jpg", "contact_sheet", "2026-12-16T00:04:00Z", "sheetB-bytes", false)
	_ = writeOut("out_5", "job_pag_2", "pruned.png", "image", "2026-12-16T00:05:00Z", "", true)

	// 1. Bootstrap reports total & VLM models.
	codeBoot, bootResp, rawBoot := doStudioJSON(t, "GET", ts.URL+"/api/studio/bootstrap", nil)
	if codeBoot != http.StatusOK {
		t.Fatalf("bootstrap failed %d: %s", codeBoot, rawBoot)
	}
	if int(bootResp["outputsTotal"].(float64)) != 5 {
		t.Fatalf("expected outputsTotal=5, got %v", bootResp["outputsTotal"])
	}
	if vlmModels, ok := bootResp["colabVlmModels"].([]any); !ok || len(vlmModels) == 0 {
		t.Fatalf("expected non-empty colabVlmModels in bootstrap, got %#v", bootResp["colabVlmModels"])
	}

	// 2. Paginated listing + engine filter.
	codeP1, p1Resp, rawP1 := doStudioJSON(t, "GET", ts.URL+"/api/studio/outputs?limit=2&offset=0", nil)
	if codeP1 != http.StatusOK {
		t.Fatalf("page 1 failed %d: %s", codeP1, rawP1)
	}
	if int(p1Resp["total"].(float64)) != 5 || p1Resp["hasMore"] != true || len(p1Resp["outputs"].([]any)) != 2 {
		t.Fatalf("unexpected page 1 response: %s", rawP1)
	}

	codeP3, p3Resp, rawP3 := doStudioJSON(t, "GET", ts.URL+"/api/studio/outputs?limit=2&offset=4", nil)
	if codeP3 != http.StatusOK {
		t.Fatalf("page 3 failed %d: %s", codeP3, rawP3)
	}
	if int(p3Resp["total"].(float64)) != 5 || p3Resp["hasMore"] != false || len(p3Resp["outputs"].([]any)) != 1 {
		t.Fatalf("unexpected page 3 response: %s", rawP3)
	}

	codeEng, engResp, rawEng := doStudioJSON(t, "GET", ts.URL+"/api/studio/outputs?limit=10&offset=0&engine=colab_comfy", nil)
	if codeEng != http.StatusOK || int(engResp["total"].(float64)) != 2 || len(engResp["outputs"].([]any)) != 2 {
		t.Fatalf("unexpected engine filtered response (%d): %s", codeEng, rawEng)
	}

	// 3. Batch download form POST streams ZIP and disambiguates duplicate filenames.
	form := url.Values{}
	form.Set("ids", "out_2,out_4,out_5,out_missing")
	zipResp, err := http.PostForm(ts.URL+"/api/studio/outputs/batch-download", form)
	if err != nil {
		t.Fatalf("batch-download post: %v", err)
	}
	zipBytes, err := io.ReadAll(zipResp.Body)
	_ = zipResp.Body.Close()
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	if zipResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 ZIP, got %d: %s", zipResp.StatusCode, string(zipBytes))
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("parse zip: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("expected 2 non-pruned files in zip, got %d", len(zr.File))
	}
	gotEntries := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		gotEntries[f.Name] = string(b)
	}
	if gotEntries["contact_sheet.jpg"] != "sheetA-bytes" || gotEntries["contact_sheet_2.jpg"] != "sheetB-bytes" {
		t.Fatalf("unexpected zip entries: %#v", gotEntries)
	}

	// 4. Batch download blocks paths outside Studio outputs root.
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	_ = os.WriteFile(outsideFile, []byte("secret"), 0o600)
	_ = srv.studio.store.InsertOutput(ctx, StudioOutput{
		ID:        "out_escape",
		JobID:     "job_pag_1",
		Seq:       2,
		LocalPath: outsideFile,
		Filename:  "outside.txt",
		CreatedAt: "2026-12-16T00:00:30Z",
	})
	escForm := url.Values{}
	escForm.Set("ids", "out_escape")
	escResp, err := http.PostForm(ts.URL+"/api/studio/outputs/batch-download", escForm)
	if err != nil {
		t.Fatalf("escape batch-download: %v", err)
	}
	_ = escResp.Body.Close()
	if escResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected outside path to be excluded (404), got %d", escResp.StatusCode)
	}
	_ = srv.studio.store.DeleteOutput(ctx, "out_escape")

	// 5. Batch delete deletes files & DB rows and notifies WS subscribers.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/studio/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.Close()
	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var snap studioWSFrame
	if err := wsConn.ReadJSON(&snap); err != nil {
		t.Fatalf("read ws snapshot: %v", err)
	}
	if snap.Type != "studio_snapshot" {
		t.Fatalf("expected studio_snapshot, got %q", snap.Type)
	}

	codeDel, delResp, rawDel := doStudioJSON(t, "POST", ts.URL+"/api/studio/outputs/batch-delete", map[string]any{
		"ids": []string{"out_1", "out_2", "out_5", "out_2"},
	})
	if codeDel != http.StatusOK {
		t.Fatalf("batch-delete failed %d: %s", codeDel, rawDel)
	}
	if int(delResp["deletedCount"].(float64)) != 3 || int(delResp["total"].(float64)) != 2 {
		t.Fatalf("unexpected batch-delete response: %s", rawDel)
	}
	if _, err := os.Stat(p1); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted on disk", p1)
	}
	if _, err := os.Stat(p2); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted on disk", p2)
	}
	remaining, err := srv.studio.store.CountOutputs(ctx, "", "")
	if err != nil || remaining != 2 {
		t.Fatalf("expected 2 remaining outputs in DB, got %d (err=%v)", remaining, err)
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var delFrame studioWSFrame
	if err := wsConn.ReadJSON(&delFrame); err != nil {
		t.Fatalf("read outputs_deleted ws frame: %v", err)
	}
	if delFrame.Type != "outputs_deleted" {
		t.Fatalf("expected outputs_deleted ws frame, got %q", delFrame.Type)
	}
}

func TestStudioColabReversePromptAsyncAndCancel(t *testing.T) {
	srv, ts, _ := newStudioTestEnv(t)

	upPath := filepath.Join(srv.studio.studioSubdir("uploads"), "vlm_async.png")
	_ = os.MkdirAll(filepath.Dir(upPath), 0o755)
	_ = os.WriteFile(upPath, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/studio/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.Close()
	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var snap studioWSFrame
	if err := wsConn.ReadJSON(&snap); err != nil || snap.Type != "studio_snapshot" {
		t.Fatalf("expected studio_snapshot, got %+v err=%v", snap, err)
	}

	// Part A: Async submission returns 202 immediately, completes in background, and pushes reverse_done.
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		time.Sleep(25 * time.Millisecond)
		onLine(`{"event":"stage","status":"running","label":"T4 推理中…","pct":75}`)
		onLine(`{"event":"reverse_result","prompt":"moonlit lakeside pavilion","model":"Qwen3.5-9B.gguf","gpu_type":"T4","session_name":"studio-t4-1234","hot_hit":true}`)
		return nil
	}

	code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
		"gpuType":   "T4",
		"style":     "en_natural",
		"requestId": "req_async_1",
		"async":     true,
	})
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for async colab reverse, got %d: %s", code, raw)
	}
	taskMap, _ := resp["task"].(map[string]any)
	taskID, _ := taskMap["id"].(string)
	if taskID == "" {
		t.Fatalf("missing task.id in 202 response: %s", raw)
	}

	deadline := time.Now().Add(3 * time.Second)
	var finalTask map[string]any
	for time.Now().Before(deadline) {
		gCode, gResp, gRaw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/copilot/reverse-prompt/"+taskID, nil)
		if gCode != http.StatusOK {
			t.Fatalf("get reverse task %d: %s", gCode, gRaw)
		}
		tm, _ := gResp["task"].(map[string]any)
		if tm["status"] == "done" {
			finalTask = tm
			break
		}
		if tm["status"] == "failed" || tm["status"] == "cancelled" {
			t.Fatalf("unexpected task failure: %s", gRaw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalTask == nil {
		t.Fatalf("timed out waiting for async reverse task %s to finish", taskID)
	}
	resObj, _ := finalTask["result"].(map[string]any)
	if resObj["prompt"] != "moonlit lakeside pavilion" || resObj["hotHit"] != true {
		t.Fatalf("unexpected async reverse result: %#v", finalTask)
	}

	gotDoneWS := false
	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !gotDoneWS {
		var frame studioWSFrame
		if err := wsConn.ReadJSON(&frame); err != nil {
			t.Fatalf("expected reverse_done ws frame: %v", err)
		}
		if frame.Type == "reverse_done" {
			gotDoneWS = true
		}
	}

	// Part B: Running async task returns 409 activeTaskId on concurrent submit and cleans up on cancel.
	started := make(chan struct{})
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}

	code2, resp2, raw2 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
		"gpuType":   "T4",
		"async":     true,
	})
	if code2 != http.StatusAccepted {
		t.Fatalf("expected 202 for second task, got %d: %s", code2, raw2)
	}
	task2ID := resp2["task"].(map[string]any)["id"].(string)
	<-started

	codeBusy, respBusy, rawBusy := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
		"gpuType":   "T4",
		"async":     true,
	})
	if codeBusy != http.StatusConflict || respBusy["gpuBusy"] != true || respBusy["activeTaskId"] != task2ID {
		t.Fatalf("expected 409 with activeTaskId=%q, got %d: %s", task2ID, codeBusy, rawBusy)
	}

	codeCan, respCan, rawCan := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt/"+task2ID+"/cancel", nil)
	if codeCan != http.StatusOK || respCan["task"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("expected cancelled task on cancel endpoint, got %d: %s", codeCan, rawCan)
	}

	clearDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(clearDeadline) {
		srv.studio.mu.Lock()
		busy := srv.studio.slotForGPULocked("T4").copilotBusy
		srv.studio.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	srv.studio.mu.Lock()
	stillBusy := srv.studio.slotForGPULocked("T4").copilotBusy
	srv.studio.mu.Unlock()
	if stillBusy {
		t.Fatalf("expected T4 copilotBusy to clear after cancellation")
	}
}

func TestStudioColabEnhancePromptAsyncAndCancel(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	hubDir := filepath.Join(tmpDir, "hub")
	_ = os.MkdirAll(filepath.Join(hubDir, "catalog"), 0o755)
	idxDoc := map[string]any{
		"schema_version": 1,
		"families": map[string]any{
			"utility_vlm_tagger": map[string]any{"display_name": "VLM"},
			"qwen_image_2.1":     map[string]any{"display_name": "Qwen 2.1"},
		},
		"models": []any{
			map[string]any{
				"id":                    "vlm_qwen35",
				"canonical_filename":    "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf",
				"family":                "utility_vlm_tagger",
				"role":                  "llm_vlm",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/vlm.gguf",
				"size_human":            "5.6 GB",
			},
			map[string]any{
				"id":                    "vlm_mmproj",
				"canonical_filename":    "mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf",
				"family":                "utility_vlm_tagger",
				"role":                  "llm_vlm",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/mmproj.gguf",
			},
			map[string]any{
				"id":                    "qwen21_pe_t2i",
				"canonical_filename":    "Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf",
				"family":                "qwen_image_2.1",
				"role":                  "model_other",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/pe-t2i.gguf",
				"size_human":            "6.3 GB",
			},
		},
	}
	bIdx, _ := json.Marshal(idxDoc)
	_ = os.WriteFile(filepath.Join(hubDir, "catalog", "index.json"), bIdx, 0o644)
	srv.studio.catalog = newStudioCatalogCache(hubDir)

	enhModels := srv.studio.catalog.ListColabEnhanceModels()
	if len(enhModels) != 2 {
		t.Fatalf("expected 2 colab enhance models (VLM + PE-T2I), got %+v", enhModels)
	}
	if enhModels[0].Filename != "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf" ||
		enhModels[1].Filename != "Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf" || enhModels[1].MmprojFilename != "" {
		t.Fatalf("unexpected colabEnhanceModels ordering/fields: %+v", enhModels)
	}

	codeBoot, bootResp, rawBoot := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/bootstrap", nil)
	if codeBoot != http.StatusOK {
		t.Fatalf("bootstrap %d: %s", codeBoot, rawBoot)
	}
	if em, ok := bootResp["colabEnhanceModels"].([]any); !ok || len(em) != 2 {
		t.Fatalf("expected colabEnhanceModels len 2 in bootstrap, got %#v", bootResp["colabEnhanceModels"])
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/studio/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.Close()
	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var snap studioWSFrame
	if err := wsConn.ReadJSON(&snap); err != nil || snap.Type != "studio_snapshot" {
		t.Fatalf("expected studio_snapshot, got %+v err=%v", snap, err)
	}

	// Part A: Async Colab enhance prompt completes and broadcasts enhance_done.
	var seenSubcmd string
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) > 0 {
			seenSubcmd = args[0]
		}
		time.Sleep(25 * time.Millisecond)
		onLine(`{"event":"stage","status":"running","label":"热驻留极速润色中…","pct":82}`)
		onLine(`{"event":"enhance_result","prompt":"青瓦雨巷中的少女，微暖灯笼逆光，柔和胶片质感","model":"Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf","gpu_type":"T4","session_name":"studio-t4-hot","hot_hit":true}`)
		return nil
	}

	code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
		"prompt":    "雨巷少女",
		"channelId": "colab_gpu",
		"model":     "Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf",
		"style":     "zh_rich",
		"gpuType":   "T4",
		"requestId": "req_enh_1",
		"async":     true,
	})
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for async enhance, got %d: %s", code, raw)
	}
	taskMap, _ := resp["task"].(map[string]any)
	taskID, _ := taskMap["id"].(string)
	if taskID == "" || taskMap["kind"] != "enhance" {
		t.Fatalf("unexpected 202 enhance task payload: %s", raw)
	}

	deadline := time.Now().Add(3 * time.Second)
	var finalTask map[string]any
	for time.Now().Before(deadline) {
		gCode, gResp, gRaw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/copilot/enhance-prompt/"+taskID, nil)
		if gCode != http.StatusOK {
			t.Fatalf("get enhance task %d: %s", gCode, gRaw)
		}
		tm, _ := gResp["task"].(map[string]any)
		if tm["status"] == "done" {
			finalTask = tm
			break
		}
		if tm["status"] == "failed" || tm["status"] == "cancelled" {
			t.Fatalf("unexpected enhance failure: %s", gRaw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalTask == nil || seenSubcmd != "enhance-prompt-colab" {
		t.Fatalf("expected done enhance task with subcmd enhance-prompt-colab, got final=%#v seen=%q", finalTask, seenSubcmd)
	}
	resObj, _ := finalTask["result"].(map[string]any)
	if resObj["prompt"] != "青瓦雨巷中的少女，微暖灯笼逆光，柔和胶片质感" || resObj["hotHit"] != true {
		t.Fatalf("unexpected enhance result: %#v", finalTask)
	}

	gotDoneWS := false
	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !gotDoneWS {
		var frame studioWSFrame
		if err := wsConn.ReadJSON(&frame); err != nil {
			t.Fatalf("expected enhance_done ws frame: %v", err)
		}
		if frame.Type == "enhance_done" {
			gotDoneWS = true
		}
	}

	// Part B: Running enhance task blocks concurrent request with 409 and clears on cancel.
	started := make(chan struct{})
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}

	code2, resp2, raw2 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
		"prompt":    "neon rain street",
		"channelId": "colab_gpu",
		"gpuType":   "T4",
		"async":     true,
	})
	if code2 != http.StatusAccepted {
		t.Fatalf("expected 202 for blocking enhance task, got %d: %s", code2, raw2)
	}
	task2ID := resp2["task"].(map[string]any)["id"].(string)
	<-started

	codeBusy, respBusy, rawBusy := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
		"prompt":    "concurrent",
		"channelId": "colab_gpu",
		"gpuType":   "T4",
		"async":     true,
	})
	if codeBusy != http.StatusConflict || respBusy["gpuBusy"] != true || respBusy["activeTaskId"] != task2ID || respBusy["activeTaskKind"] != "enhance" {
		t.Fatalf("expected 409 with activeTaskId=%q activeTaskKind=enhance, got %d: %s", task2ID, codeBusy, rawBusy)
	}

	codeCan, respCan, rawCan := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt/"+task2ID+"/cancel", nil)
	if codeCan != http.StatusOK || respCan["task"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("expected cancelled enhance task, got %d: %s", codeCan, rawCan)
	}

	clearDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(clearDeadline) {
		srv.studio.mu.Lock()
		busy := srv.studio.slotForGPULocked("T4").copilotBusy
		srv.studio.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	srv.studio.mu.Lock()
	stillBusy := srv.studio.slotForGPULocked("T4").copilotBusy
	srv.studio.mu.Unlock()
	if stillBusy {
		t.Fatalf("expected T4 copilotBusy to clear after enhance cancellation")
	}
}

func TestStudioMultiGPUConcurrentGenerationAndCopilot(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)
	ctx := context.Background()

	hubDir := filepath.Join(tmpDir, "hub")
	_ = os.MkdirAll(filepath.Join(hubDir, "catalog"), 0o755)
	idxDoc := map[string]any{
		"schema_version": 1,
		"families": map[string]any{
			"utility_vlm_tagger": map[string]any{"display_name": "VLM"},
		},
		"models": []any{
			map[string]any{
				"id":                    "vlm_qwen35",
				"canonical_filename":    "Qwen3.5-9B.gguf",
				"family":                "utility_vlm_tagger",
				"role":                  "llm_vlm",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/vlm.gguf",
				"size_human":            "5.6 GB",
			},
			map[string]any{
				"id":                    "vlm_mmproj",
				"canonical_filename":    "mmproj-Qwen3.5-9B-BF16.gguf",
				"family":                "utility_vlm_tagger",
				"role":                  "llm_vlm",
				"preferred_source":      "tier1_url",
				"verified_download_url": "https://example.com/mmproj.gguf",
			},
		},
	}
	bIdx, _ := json.Marshal(idxDoc)
	_ = os.WriteFile(filepath.Join(hubDir, "catalog", "index.json"), bIdx, 0o644)
	srv.studio.catalog = newStudioCatalogCache(hubDir)
	srv.studio.enableMockKernelRestart = true

	upPath := filepath.Join(srv.studio.studioSubdir("uploads"), "multi_gpu_ref.png")
	_ = os.MkdirAll(filepath.Dir(upPath), 0o755)
	_ = os.WriteFile(upPath, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x08\x00\x00\x00\x08\x08\x02\x00\x00\x00"), 0o644)

	var mu sync.Mutex
	activeSess := map[string]string{}
	var restarted []string
	l4Started := make(chan struct{})
	var l4Once sync.Once

	readSpecGPU := func(args []string) string {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--spec" {
				raw, err := os.ReadFile(args[i+1])
				if err == nil {
					var sp map[string]any
					if json.Unmarshal(raw, &sp) == nil {
						return strings.ToUpper(fmt.Sprint(sp["gpu_type"]))
					}
				}
			}
		}
		return ""
	}
	readSessionArg := func(args []string) string {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--session" {
				return args[i+1]
			}
		}
		return ""
	}

	srv.studio.execRunner = func(rCtx context.Context, args []string, onLine func(string)) error {
		if len(args) == 0 {
			return nil
		}
		switch args[0] {
		case "run":
			gt := readSpecGPU(args)
			if gt == "L4" {
				mu.Lock()
				activeSess["studio-l4-1111"] = "L4"
				mu.Unlock()
				onLine(`{"event":"lease_update","session_name":"studio-l4-1111","gpu_type":"L4","loaded_family":"krea2","status":"busy"}`)
				l4Once.Do(func() { close(l4Started) })
				<-rCtx.Done()
				return rCtx.Err()
			}
			if gt == "G4" {
				mu.Lock()
				activeSess["studio-g4-2222"] = "G4"
				mu.Unlock()
				onLine(`{"event":"lease_update","session_name":"studio-g4-2222","gpu_type":"G4","loaded_family":"krea2","status":"busy"}`)
				g4Out := filepath.Join(tmpDir, "studio", "outputs", "g4_out.png")
				_ = os.MkdirAll(filepath.Dir(g4Out), 0o755)
				_ = os.WriteFile(g4Out, []byte("\x89PNG\r\n\x1a\n"), 0o644)
				onLine(fmt.Sprintf(`{"event":"output_ready","seq":1,"kind":"image","local_path":%q,"filename":"g4_out.png","width":896,"height":1152,"size_bytes":8,"elapsed_sec":1.1,"seed":19,"meta":{"recipeId":"colab_krea2_t2i"}}`, g4Out))
				onLine(`{"event":"done","outputs_count":1}`)
				return nil
			}
		case "reverse-prompt-colab":
			mu.Lock()
			activeSess["studio-t4-3333"] = "T4"
			mu.Unlock()
			onLine(`{"event":"lease_update","session_name":"studio-t4-3333","gpu_type":"T4","loaded_family":"vlm_reverse","status":"busy"}`)
			onLine(`{"event":"reverse_result","prompt":"cyberpunk rooftop rain","model":"Qwen3.5-9B.gguf","gpu_type":"T4","session_name":"studio-t4-3333","hot_hit":true}`)
			return nil
		case "gpu-restart-kernel":
			if sess := readSessionArg(args); sess != "" {
				mu.Lock()
				restarted = append(restarted, sess)
				mu.Unlock()
			}
			return nil
		case "gpu-stop":
			if sess := readSessionArg(args); sess != "" {
				mu.Lock()
				delete(activeSess, sess)
				mu.Unlock()
			}
			return nil
		case "gpu-sessions":
			mu.Lock()
			sessList := make([]map[string]any, 0, len(activeSess))
			for name, hw := range activeSess {
				sessList = append(sessList, map[string]any{
					"name":          name,
					"hardware":      hw,
					"shape":         "Standard",
					"variant":       "GPU",
					"studioManaged": true,
				})
			}
			mu.Unlock()
			rawSess, _ := json.Marshal(map[string]any{
				"sessions": sessList,
				"usage":    map[string]any{"balance": 400.0},
				"ok":       true,
			})
			onLine(string(rawSess))
			return nil
		}
		return nil
	}

	// 1. Launch blocking L4 image generation job.
	codeL4, respL4, rawL4 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "blocking l4 scene"},
	})
	if codeL4 != http.StatusAccepted {
		t.Fatalf("POST L4 job = %d: %s", codeL4, rawL4)
	}
	l4JobID := respL4["job"].(map[string]any)["id"].(string)
	select {
	case <-l4Started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for L4 job to start")
	}

	// 2. While L4 is blocked, T4 async reverse-prompt succeeds independently.
	codeT4, respT4, rawT4 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
		"gpuType":   "T4",
		"async":     true,
	})
	if codeT4 != http.StatusAccepted {
		t.Fatalf("expected 202 for T4 reverse while L4 busy, got %d: %s", codeT4, rawT4)
	}
	t4TaskID := respT4["task"].(map[string]any)["id"].(string)
	deadline := time.Now().Add(3 * time.Second)
	t4Done := false
	for time.Now().Before(deadline) {
		gc, gr, _ := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/copilot/reverse-prompt/"+t4TaskID, nil)
		if gc == http.StatusOK && gr["task"].(map[string]any)["status"] == "done" {
			t4Done = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !t4Done {
		t.Fatalf("expected T4 reverse task %s to finish concurrently while L4 busy", t4TaskID)
	}

	// 3. While L4 is blocked, G4 image job runs concurrently and completes.
	codeG4, respG4, rawG4 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "G4",
		"params":   map[string]any{"prompt": "concurrent g4 scene"},
	})
	if codeG4 != http.StatusAccepted {
		t.Fatalf("expected 202 for G4 job while L4 busy, got %d: %s", codeG4, rawG4)
	}
	g4JobID := respG4["job"].(map[string]any)["id"].(string)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, jerr := srv.studio.store.GetJob(ctx, g4JobID)
		if jerr == nil && j.Status == jobStatusDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if g4Job, jerr := srv.studio.store.GetJob(ctx, g4JobID); jerr != nil || g4Job.Status != jobStatusDone {
		t.Fatalf("expected G4 job done while L4 blocked, got err=%v job=%+v", jerr, g4Job)
	}

	// 4. Targeting the busy L4 slot for reverse-prompt must still return 409 gpuBusy with gpuType=L4.
	codeBusyL4, respBusyL4, rawBusyL4 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upPath,
		"channelId": "colab_gpu",
		"gpuType":   "L4",
		"async":     true,
	})
	if codeBusyL4 != http.StatusConflict || respBusyL4["gpuBusy"] != true || respBusyL4["gpuType"] != "L4" {
		t.Fatalf("expected 409 gpuBusy for L4, got %d: %s", codeBusyL4, rawBusyL4)
	}

	// 5. Cancel blocked L4 job and verify gpu-restart-kernel ran for studio-l4-1111.
	codeCan, _, rawCan := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs/"+l4JobID+"/cancel", nil)
	if codeCan != http.StatusOK {
		t.Fatalf("cancel L4 job failed: %d: %s", codeCan, rawCan)
	}
	deadline = time.Now().Add(3 * time.Second)
	restartedL4 := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, s := range restarted {
			if s == "studio-l4-1111" {
				restartedL4 = true
				break
			}
		}
		mu.Unlock()
		if restartedL4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !restartedL4 {
		t.Fatalf("expected gpu-restart-kernel to be invoked for studio-l4-1111 after cancellation, got %v", restarted)
	}

	// 6. Stop T4 lease explicitly while leaving G4 (and L4) active.
	codeStopT4, _, rawStopT4 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/gpu/stop", map[string]any{
		"sessionName": "studio-t4-3333",
	})
	if codeStopT4 != http.StatusOK {
		t.Fatalf("targeted T4 stop failed: %d: %s", codeStopT4, rawStopT4)
	}
	t4Lease, err := srv.studio.store.GetLeaseBySession(ctx, "studio-t4-3333")
	if err != nil || t4Lease == nil || t4Lease.Status != leaseStatusStopped {
		t.Fatalf("expected studio-t4-3333 stopped, got err=%v lease=%+v", err, t4Lease)
	}
	activeAfter, err := srv.studio.store.ListActiveLeases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundG4, foundT4 := false, false
	for _, l := range activeAfter {
		if l.SessionName == "studio-g4-2222" {
			foundG4 = true
		}
		if l.SessionName == "studio-t4-3333" {
			foundT4 = true
		}
	}
	if !foundG4 || foundT4 {
		t.Fatalf("expected G4 active and T4 removed after targeted stop, got %+v", activeAfter)
	}

	gCode2, gResp2, gRaw2 := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/gpu?refresh=1", nil)
	if gCode2 != http.StatusOK {
		t.Fatalf("GET /api/studio/gpu after targeted stop = %d: %s", gCode2, gRaw2)
	}
	apiLeases2, _ := gResp2["activeLeases"].([]any)
	names2 := map[string]bool{}
	for _, item := range apiLeases2 {
		if m, ok := item.(map[string]any); ok {
			names2[fmt.Sprint(m["sessionName"])] = true
		}
	}
	if !names2["studio-g4-2222"] || names2["studio-t4-3333"] {
		t.Fatalf("expected GET /api/studio/gpu activeLeases to keep G4 and drop T4, got %v", names2)
	}
}
