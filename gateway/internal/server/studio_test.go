package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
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
	wantCount := len(builtinStudioRecipes())
	if len(list) != wantCount {
		t.Fatalf("expected %d seeded builtin recipes, got %d", wantCount, len(list))
	}
	foundZIT := false
	seenIDs := map[string]bool{}
	itemByID := map[string]map[string]any{}
	for _, rawItem := range list {
		if item, ok := rawItem.(map[string]any); ok {
			id := fmt.Sprint(item["id"])
			seenIDs[id] = true
			itemByID[id] = item
			if sv, _ := item["schemaVersion"].(float64); sv < 2 {
				t.Fatalf("expected schemaVersion>=2 for %s, got %v", id, item["schemaVersion"])
			}
			if strings.TrimSpace(fmt.Sprint(item["category"])) == "" {
				t.Fatalf("expected non-empty category for %s", id)
			}
			if id == "colab_zit_t2i" {
				foundZIT = true
				if item["family"] != "z_image" {
					t.Fatalf("expected colab_zit_t2i family z_image, got %v", item["family"])
				}
			}
		}
	}
	if !foundZIT {
		t.Fatalf("expected builtin recipe colab_zit_t2i in seeded list")
	}
	for _, reqID := range []string{
		"colab_krea2_edit", "colab_flux3_klein", "colab_f2k_klein",
		"colab_minimax_h3", "colab_ideogram46", "colab_seedvr2_upscale",
		"colab_inpaint_outpaint", "colab_segment_cutout",
		"bl_video_gen", "colab_scail2_video", "colab_minimax_h3_video",
		"colab_minimax_h3_r2v", "colab_relayvsr_upscale", "colab_minimax_h3_upscale",
	} {
		if !seenIDs[reqID] {
			t.Fatalf("missing new builtin recipe %s", reqID)
		}
	}
	if up := itemByID["colab_minimax_h3_upscale"]; up["category"] != "tools" || up["family"] != "minimax_h3" {
		t.Fatalf("unexpected colab_minimax_h3_upscale metadata: %v", up)
	}
	if sv, _ := itemByID["colab_minimax_h3"]["schemaVersion"].(float64); sv != 5 {
		t.Fatalf("expected schemaVersion=5 for colab_minimax_h3, got %v", itemByID["colab_minimax_h3"]["schemaVersion"])
	}
	for _, v6ID := range []string{"colab_minimax_h3_video", "colab_minimax_h3_r2v"} {
		if sv, _ := itemByID[v6ID]["schemaVersion"].(float64); sv != 6 {
			t.Fatalf("expected schemaVersion=6 for %s, got %v", v6ID, itemByID[v6ID]["schemaVersion"])
		}
	}
	for _, v4ID := range []string{"colab_ideogram46", "colab_seedvr2_upscale", "colab_relayvsr_upscale"} {
		if sv, _ := itemByID[v4ID]["schemaVersion"].(float64); sv != 4 {
			t.Fatalf("expected schemaVersion=4 for %s, got %v", v4ID, itemByID[v4ID]["schemaVersion"])
		}
	}
	for _, telaID := range []string{
		"colab_minimax_h3", "colab_minimax_h3_video", "colab_minimax_h3_r2v",
		"colab_minimax_h3_dub", "colab_viggle_remake",
		"colab_ideogram46", "colab_seedvr2_upscale", "colab_relayvsr_upscale",
	} {
		inps, _ := itemByID[telaID]["inputs"].([]any)
		foundRB := false
		for _, rawInp := range inps {
			if im, ok := rawInp.(map[string]any); ok && fmt.Sprint(im["key"]) == "runtime_backend" {
				if fmt.Sprint(im["default"]) != "auto" {
					t.Fatalf("expected runtime_backend default auto for %s, got %v", telaID, im["default"])
				}
				foundRB = true
				break
			}
		}
		if !foundRB {
			t.Fatalf("expected runtime_backend input on %s", telaID)
		}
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
	wantCount := len(builtinStudioRecipes())
	if len(boot["recipes"].([]any)) != wantCount {
		t.Fatalf("expected %d recipes in bootstrap, got %d", wantCount, len(boot["recipes"].([]any)))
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
		"active_config": "swas",
		"api_key":       "sk-default-secret",
		"base_url":      "https://dashscope.aliyuncs.com",
		"workspace_id":  "llm-testws",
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

func makeTestPNGWithTextChunk(t *testing.T, key, value string) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(typ string, data []byte) {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(data)))
		buf.WriteString(typ)
		buf.Write(data)
		h := crc32.NewIEEE()
		_, _ = h.Write([]byte(typ))
		_, _ = h.Write(data)
		_ = binary.Write(&buf, binary.BigEndian, h.Sum32())
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], 1)
	binary.BigEndian.PutUint32(ihdr[4:8], 1)
	ihdr[8] = 8
	ihdr[9] = 2
	writeChunk("IHDR", ihdr)
	var text bytes.Buffer
	text.WriteString(key)
	text.WriteByte(0)
	text.WriteString(value)
	writeChunk("tEXt", text.Bytes())
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestStudioRecipeSchemaUpgradePreservesCustomAndUpdatesBuiltin(t *testing.T) {
	tmpDir := t.TempDir()
	rDir := studioRecipesDir(tmpDir)
	if err := os.MkdirAll(rDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldBuiltin, _ := json.MarshalIndent(StudioRecipe{
		ID:            "colab_krea2_t2i",
		Name:          "Outdated Krea2",
		Engine:        engineColabComfy,
		MediaType:     "image",
		SchemaVersion: 1,
		Builtin:       true,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(rDir, "colab_krea2_t2i.json"), oldBuiltin, 0o644); err != nil {
		t.Fatal(err)
	}
	customRaw, _ := json.MarshalIndent(StudioRecipe{
		ID:            "custom_keep_me",
		Name:          "My Custom Recipe",
		Engine:        engineColabComfy,
		MediaType:     "image",
		SchemaVersion: 1,
		Builtin:       false,
		Order:         500,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(rDir, "custom_keep_me.json"), customRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ensureSeededStudioRecipes(tmpDir); err != nil {
		t.Fatal(err)
	}
	upgraded, err := findStudioRecipe(tmpDir, "colab_krea2_t2i")
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.SchemaVersion != 2 || upgraded.Name == "Outdated Krea2" {
		t.Fatalf("expected colab_krea2_t2i upgraded to schemaVersion=2, got %+v", upgraded)
	}
	custom, err := findStudioRecipe(tmpDir, "custom_keep_me")
	if err != nil {
		t.Fatal(err)
	}
	if custom.Name != "My Custom Recipe" || custom.SchemaVersion != 1 {
		t.Fatalf("expected custom recipe untouched, got %+v", custom)
	}
}

func TestStudioCatalogMetadataAndUpscalersGrouping(t *testing.T) {
	hubDir := t.TempDir()
	catDir := filepath.Join(hubDir, "catalog")
	wfMetaDir := filepath.Join(hubDir, "workflows", "raw", "quark_ai_pool", "02_Workflows", "Krea2")
	if err := os.MkdirAll(catDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wfMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	idxJSON := `{
		"version": "1",
		"families": {"krea2": {"display_name": "Krea2", "base_resolution": "1024", "loras": ["krea_style.safetensors"]}},
		"models": [
			{"id": "l1", "canonical_filename": "krea_style.safetensors", "family": "krea2", "role": "lora", "preferred_source": "tier1_url"},
			{"id": "u1", "canonical_filename": "4x-UltraSharp.pth", "family": "utility_vlm_tagger", "role": "upscaler", "preferred_source": "tier1_url"}
		]
	}`
	if err := os.WriteFile(filepath.Join(catDir, "index.json"), []byte(idxJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	metaJSON := `{"civitai": {"trainedWords": ["cinematic lighting", "silk gown"]}}`
	if err := os.WriteFile(filepath.Join(wfMetaDir, "krea_style.metadata.json"), []byte(metaJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cat := newStudioCatalogCache(hubDir)
	snap := cat.Get(true)
	kreaGrp, ok := snap.AssetsByFamily["krea2"]
	if !ok || len(kreaGrp.Loras) != 1 {
		t.Fatalf("expected krea2 lora grouped, got %+v", snap.AssetsByFamily["krea2"])
	}
	if len(kreaGrp.Loras[0].TriggerWords) != 2 || kreaGrp.Loras[0].TriggerWords[0] != "cinematic lighting" {
		t.Fatalf("expected hydrated TriggerWords from .metadata.json, got %+v", kreaGrp.Loras[0].TriggerWords)
	}
	utilGrp, ok := snap.AssetsByFamily["utility_vlm_tagger"]
	if !ok || len(utilGrp.Upscalers) != 1 || utilGrp.Upscalers[0].CanonicalFilename != "4x-UltraSharp.pth" {
		t.Fatalf("expected 4x-UltraSharp.pth in Upscalers group, got %+v", snap.AssetsByFamily["utility_vlm_tagger"])
	}
}

func TestStudioWorkflowInspectJSONPNGAndUI(t *testing.T) {
	srv, ts, _ := newStudioTestEnv(t)

	// 1. Inspect ComfyUI API JSON
	apiWF := `{
		"1": {"class_type": "UNETLoader", "inputs": {"unet_name": "z_image_turbo_bf16.safetensors"}},
		"2": {"class_type": "LoraLoaderModelOnly", "inputs": {"model": ["1", 0], "lora_name": "moody.safetensors", "strength_model": 0.8}},
		"3": {"class_type": "CLIPTextEncode", "inputs": {"text": "golden hour lotus pond"}},
		"4": {"class_type": "EmptyLatentImage", "inputs": {"width": 896, "height": 1152}},
		"5": {"class_type": "SpectrumMOSSImageAdaptive", "inputs": {"model": ["2", 0]}},
		"6": {"class_type": "KSampler", "inputs": {"model": ["5", 0], "positive": ["3", 0], "seed": 777, "steps": 9, "cfg": 1.5, "sampler_name": "euler", "scheduler": "simple", "denoise": 0.9}},
		"7": {"class_type": "SaveImage", "inputs": {"filename_prefix": "out"}}
	}`
	code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/workflows/inspect", map[string]any{
		"workflowJson": apiWF,
		"name":         "Imported ZIT Test",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /workflows/inspect JSON failed: %d %s", code, raw)
	}
	if resp["format"] != "api_json" || int(resp["nodeCount"].(float64)) != 6 {
		t.Fatalf("unexpected inspect summary: %+v", resp)
	}
	ep, _ := resp["extractedParams"].(map[string]any)
	if ep["prompt"] != "golden hour lotus pond" || int(ep["seed"].(float64)) != 777 {
		t.Fatalf("unexpected extracted params: %+v", ep)
	}
	cnList, _ := resp["customNodes"].([]any)
	if len(cnList) == 0 || !strings.Contains(fmt.Sprint(cnList[0]), "ComfyUI-Spectrum-MOSS") {
		t.Fatalf("expected ComfyUI-Spectrum-MOSS custom node detected, got %+v", cnList)
	}
	draft, _ := resp["draftRecipe"].(map[string]any)
	if draft == nil || draft["name"] != "Imported ZIT Test" {
		t.Fatalf("expected populated draftRecipe, got %+v", draft)
	}

	// 2. Inspect PNG with embedded tEXt "prompt" chunk
	pngBytes := makeTestPNGWithTextChunk(t, "prompt", apiWF)
	upPath := filepath.Join(srv.studio.studioSubdir("uploads"), "sample_wf.png")
	if err := os.MkdirAll(filepath.Dir(upPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	codePNG, respPNG, rawPNG := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/workflows/inspect", map[string]any{
		"imagePath": upPath,
	})
	if codePNG != http.StatusOK || respPNG["format"] != "png_prompt" {
		t.Fatalf("expected png_prompt inspect OK, got %d: %s", codePNG, rawPNG)
	}

	// 3. UI-format workflow returns clear guidance
	uiWF := `{"nodes": [{"id": 1, "type": "KSampler"}], "links": []}`
	codeUI, respUI, rawUI := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/workflows/inspect", map[string]any{
		"workflowJson": uiWF,
	})
	if codeUI != http.StatusOK || respUI["format"] != "ui_json" {
		t.Fatalf("expected ui_json fallback, got %d: %s", codeUI, rawUI)
	}
}

func TestStudioSubmitJobValidationSingleImageAndMask(t *testing.T) {
	srv, ts, _ := newStudioTestEnv(t)
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		return nil
	}

	// 1. Missing required source_image
	code1, _, raw1 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_inpaint_outpaint",
		"params":   map[string]any{"edit_mode": "hand_mask", "prompt": "red dress"},
	})
	if code1 != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing source_image, got %d: %s", code1, raw1)
	}

	// 2. Path traversal attempt on source_image
	code2, _, raw2 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_inpaint_outpaint",
		"params": map[string]any{
			"source_image": "../../etc/passwd",
			"edit_mode":    "outpaint",
			"prompt":       "extend",
		},
	})
	if code2 != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid source_image traversal, got %d: %s", code2, raw2)
	}

	// 3. Valid uploaded source_image + hand_mask without mask_image -> 400
	srcFile := filepath.Join(srv.studio.studioSubdir("uploads"), "src.png")
	maskFile := filepath.Join(srv.studio.studioSubdir("uploads"), "mask.png")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	pngData := makeTestPNGWithTextChunk(t, "k", "v")
	if err := os.WriteFile(srcFile, pngData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(maskFile, pngData, 0o644); err != nil {
		t.Fatal(err)
	}
	code3, _, raw3 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_inpaint_outpaint",
		"params": map[string]any{
			"source_image": srcFile,
			"edit_mode":    "hand_mask",
			"prompt":       "red silk dress",
		},
	})
	if code3 != http.StatusBadRequest {
		t.Fatalf("expected 400 for hand_mask without mask_image, got %d: %s", code3, raw3)
	}

	// 4. Valid source_image + mask_image -> 202 Accepted
	code4, _, raw4 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_inpaint_outpaint",
		"params": map[string]any{
			"source_image": srcFile,
			"mask_image":   maskFile,
			"edit_mode":    "hand_mask",
			"prompt":       "red silk dress",
		},
	})
	if code4 != http.StatusAccepted {
		t.Fatalf("expected 202 with valid source_image & mask_image, got %d: %s", code4, raw4)
	}
}

func doStudioJSONWithHeaders(t *testing.T, method, url string, headers map[string]string, body any) (int, map[string]any, string) {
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
	for k, v := range headers {
		req.Header.Set(k, v)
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

func TestStudioAIGuardrailsSettingsAndEnforcement(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)
	ctx := context.Background()
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		return nil
	}

	// Seed mock Bailian config (default = PAYG api_key, swas = token/subscription)
	cfgPath := filepath.Join(tmpDir, "bailian.json")
	cfgDoc := map[string]any{
		"active_config": "default",
		"api_key":       "sk-payg-123",
		"base_url":      "https://dashscope.aliyuncs.com",
		"swas": map[string]any{
			"api_key":              "swas.sub-123",
			"base_url":             "https://swas.example.com",
			"api_key_capabilities": []string{"image.generate"},
		},
	}
	rawCfg, _ := json.Marshal(cfgDoc)
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	srv.studio.bailian = newStudioBailianInspector(cfgPath, "bl")
	srv.studio.bailian.skipQuota = true

	// 1. Default settings expose AI guardrail defaults safely
	code0, setResp0, raw0 := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/settings", nil)
	if code0 != http.StatusOK {
		t.Fatalf("GET /settings = %d: %s", code0, raw0)
	}
	set0, _ := setResp0["settings"].(map[string]any)
	if set0["aiApiEnabled"] != true || set0["aiAllowPaidGpu"] != "ask" || set0["aiAllowPaygBailian"] != "ask" || set0["aiAllowColdStartGpu"] != "allow" || int(set0["aiMaxBatchPerJob"].(float64)) != 2 {
		t.Fatalf("unexpected default AI guardrail settings: %+v", set0)
	}

	// Partial PUT preserves aiApiEnabled=true via *bool normalization
	codePutPartial, partialResp, rawPartial := doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"defaultGpu":  "L4",
		"leaseTtlSec": 900,
	})
	if codePutPartial != http.StatusOK {
		t.Fatalf("partial PUT /settings = %d: %s", codePutPartial, rawPartial)
	}
	if partialResp["settings"].(map[string]any)["aiApiEnabled"] != true {
		t.Fatalf("expected aiApiEnabled preserved true on partial PUT, got %+v", partialResp["settings"])
	}

	aiHdr := map[string]string{"X-Grock-Caller": "ai"}

	// 2. aiApiEnabled=false blocks AI callers with 403 while human UI still succeeds
	_, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"aiApiEnabled": false,
	})
	cAIBlock, rAIBlock, rawAIBlock := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cAIBlock != http.StatusForbidden || rAIBlock["rule"] != "aiApiEnabled" || rAIBlock["aiBlocked"] != true {
		t.Fatalf("expected 403 aiApiEnabled block for AI, got %d: %s", cAIBlock, rawAIBlock)
	}
	cUIAllow, _, rawUIAllow := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cUIAllow != http.StatusAccepted {
		t.Fatalf("expected 202 for human UI while AI disabled, got %d: %s", cUIAllow, rawUIAllow)
	}

	// 3. aiMaxBatchPerJob=2 enforcement
	_, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"aiApiEnabled":        true,
		"aiAllowPaidGpu":      "ask",
		"aiAllowPaygBailian":  "ask",
		"aiAllowColdStartGpu": "allow",
		"aiMaxBatchPerJob":    2,
		"aiAllowedGpus":       []string{"L4", "G4", "A100"},
	})
	cBatch, rBatch, rawBatch := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "lotus", "batch": 3},
	})
	if cBatch != http.StatusConflict || rBatch["rule"] != "aiMaxBatchPerJob" {
		t.Fatalf("expected 409 aiMaxBatchPerJob, got %d: %s", cBatch, rawBatch)
	}

	// 4. GPU whitelist aiAllowedGpus
	cWL, rWL, rawWL := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "T4",
		"params":   map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cWL != http.StatusForbidden || rWL["rule"] != "aiAllowedGpus" {
		t.Fatalf("expected 403 aiAllowedGpus for T4, got %d: %s", cWL, rawWL)
	}

	// 5. Paid GPU policy: ask -> 409 confirmPaidGpu, ask+confirm -> 202, deny -> 403, allow -> 202
	cPaidAsk, rPaidAsk, rawPaidAsk := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "A100",
		"params":   map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cPaidAsk != http.StatusConflict || rPaidAsk["confirmFlag"] != "confirmPaidGpu" || rPaidAsk["rule"] != "aiAllowPaidGpu" {
		t.Fatalf("expected 409 ask confirmPaidGpu, got %d: %s", cPaidAsk, rawPaidAsk)
	}
	cPaidConf, _, rawPaidConf := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId":       "colab_zit_t2i",
		"gpuType":        "A100",
		"confirmPaidGpu": true,
		"params":         map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cPaidConf != http.StatusAccepted {
		t.Fatalf("expected 202 with confirmPaidGpu=true, got %d: %s", cPaidConf, rawPaidConf)
	}
	_, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"aiApiEnabled":        true,
		"aiAllowPaidGpu":      "deny",
		"aiAllowPaygBailian":  "ask",
		"aiAllowColdStartGpu": "allow",
		"aiMaxBatchPerJob":    2,
		"aiAllowedGpus":       []string{"L4", "G4", "A100"},
	})
	cPaidDeny, rPaidDeny, rawPaidDeny := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId":       "colab_zit_t2i",
		"gpuType":        "A100",
		"confirmPaidGpu": true,
		"params":         map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cPaidDeny != http.StatusForbidden || rPaidDeny["rule"] != "aiAllowPaidGpu" {
		t.Fatalf("expected 403 when aiAllowPaidGpu=deny, got %d: %s", cPaidDeny, rawPaidDeny)
	}
	_, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"aiApiEnabled":        true,
		"aiAllowPaidGpu":      "allow",
		"aiAllowPaygBailian":  "ask",
		"aiAllowColdStartGpu": "allow",
		"aiMaxBatchPerJob":    2,
		"aiAllowedGpus":       []string{"L4", "G4", "A100"},
	})
	cPaidAllow, _, rawPaidAllow := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "A100",
		"params":   map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cPaidAllow != http.StatusAccepted {
		t.Fatalf("expected 202 when aiAllowPaidGpu=allow without confirm, got %d: %s", cPaidAllow, rawPaidAllow)
	}

	// 6. Bailian PAYG policy: ask -> 409 confirmPayg, ask+confirm -> 202, deny -> 403
	cPaygAsk, rPaygAsk, rawPaygAsk := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId":  "bl_t2i",
		"channelId": "default",
		"params":    map[string]any{"prompt": "lotus", "n": 1},
	})
	if cPaygAsk != http.StatusConflict || rPaygAsk["confirmFlag"] != "confirmPayg" || rPaygAsk["rule"] != "aiAllowPaygBailian" {
		t.Fatalf("expected 409 ask confirmPayg, got %d: %s", cPaygAsk, rawPaygAsk)
	}
	cPaygConf, _, rawPaygConf := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId":    "bl_t2i",
		"channelId":   "default",
		"confirmPayg": true,
		"params":      map[string]any{"prompt": "lotus", "n": 1},
	})
	if cPaygConf != http.StatusAccepted {
		t.Fatalf("expected 202 with confirmPayg=true, got %d: %s", cPaygConf, rawPaygConf)
	}

	// 7. Cold-start GPU policy: ask -> 409 confirmColdStart, hot lease bypasses cold-start check, deny blocks cold GPU
	_, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"aiApiEnabled":        true,
		"aiAllowPaidGpu":      "allow",
		"aiAllowPaygBailian":  "deny",
		"aiAllowColdStartGpu": "ask",
		"aiMaxBatchPerJob":    2,
		"aiAllowedGpus":       []string{"L4", "G4", "A100"},
	})
	cColdAsk, rColdAsk, rawColdAsk := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "G4",
		"params":   map[string]any{"prompt": "lotus", "batch": 1},
	})
	if cColdAsk != http.StatusConflict || rColdAsk["confirmFlag"] != "confirmColdStart" || rColdAsk["rule"] != "aiAllowColdStartGpu" {
		t.Fatalf("expected 409 confirmColdStart for cold G4, got %d: %s", cColdAsk, rawColdAsk)
	}
	if err := srv.studio.store.UpsertLease(ctx, StudioGPULease{
		ID:           "lease_hot_l4_ai",
		SessionName:  "studio-l4-5555",
		GPUType:      "L4",
		Status:       leaseStatusReady,
		LoadedFamily: "z_image",
		StartedAt:    studioNowISO(),
		LastActiveAt: studioNowISO(),
	}); err != nil {
		t.Fatal(err)
	}
	_, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/settings", map[string]any{
		"aiApiEnabled":        true,
		"aiAllowPaidGpu":      "allow",
		"aiAllowPaygBailian":  "deny",
		"aiAllowColdStartGpu": "deny",
		"aiMaxBatchPerJob":    2,
		"aiAllowedGpus":       []string{"L4", "G4", "A100"},
	})
	cHotReuse, jobResp, rawHotReuse := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "L4",
		"params":   map[string]any{"prompt": "hot reuse", "batch": 1},
	})
	if cHotReuse != http.StatusAccepted {
		t.Fatalf("expected hot L4 reuse to succeed under aiAllowColdStartGpu=deny, got %d: %s", cHotReuse, rawHotReuse)
	}
	cColdDeny, rColdDeny, rawColdDeny := doStudioJSONWithHeaders(t, http.MethodPost, ts.URL+"/api/studio/jobs", aiHdr, map[string]any{
		"recipeId": "colab_zit_t2i",
		"gpuType":  "G4",
		"params":   map[string]any{"prompt": "cold g4", "batch": 1},
	})
	if cColdDeny != http.StatusForbidden || rColdDeny["rule"] != "aiAllowColdStartGpu" {
		t.Fatalf("expected 403 aiAllowColdStartGpu for cold G4 under deny, got %d: %s", cColdDeny, rawColdDeny)
	}

	// 8. Job GET returns outputs[] and GET /outputs?jobId=... filters precisely
	createdJobID := fmt.Sprint(jobResp["job"].(map[string]any)["id"])
	if err := srv.studio.store.InsertOutput(ctx, StudioOutput{
		ID:        "out_ai_1",
		JobID:     createdJobID,
		Seq:       0,
		Kind:      "image",
		LocalPath: "/tmp/ai_out.png",
		Filename:  "ai_out.png",
		Width:     896,
		Height:    1152,
		CreatedAt: studioNowISO(),
	}); err != nil {
		t.Fatal(err)
	}
	cGetJob, rGetJob, rawGetJob := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/jobs/"+createdJobID, nil)
	if cGetJob != http.StatusOK {
		t.Fatalf("GET /jobs/{id} = %d: %s", cGetJob, rawGetJob)
	}
	jobOuts, _ := rGetJob["outputs"].([]any)
	if len(jobOuts) != 1 || jobOuts[0].(map[string]any)["id"] != "out_ai_1" {
		t.Fatalf("expected outputs=[out_ai_1] in GET /jobs/{id}, got %+v", rGetJob)
	}
	cListJobOuts, rListJobOuts, rawListJobOuts := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/outputs?jobId="+createdJobID, nil)
	if cListJobOuts != http.StatusOK || int(rListJobOuts["total"].(float64)) != 1 {
		t.Fatalf("GET /outputs?jobId failed: %d %s", cListJobOuts, rawListJobOuts)
	}
}

func TestStudioBuiltinFlux3KleinReferenceMultiLatentConfig(t *testing.T) {
	var flux3 *StudioRecipe
	for _, r := range builtinStudioRecipes() {
		if r.ID == "colab_flux3_klein" {
			rc := r
			flux3 = &rc
			break
		}
	}
	if flux3 == nil {
		t.Fatalf("missing builtin colab_flux3_klein recipe")
	}
	if flux3.SchemaVersion != 3 {
		t.Fatalf("expected colab_flux3_klein SchemaVersion=3, got %d", flux3.SchemaVersion)
	}
	var comfy struct {
		Graph map[string]struct {
			ClassType string         `json:"class_type"`
			Inputs    map[string]any `json:"inputs"`
		} `json:"graph"`
	}
	if err := json.Unmarshal(flux3.Comfy, &comfy); err != nil {
		t.Fatalf("unmarshal colab_flux3_klein comfy config: %v", err)
	}
	node20, ok := comfy.Graph["20"]
	if !ok || node20.ClassType != "ReferenceMultiLatent" {
		t.Fatalf("expected node 20 ReferenceMultiLatent, got %+v", node20)
	}
	if node20.Inputs["resolution"] != "resize" {
		t.Fatalf("expected resolution=resize, got %v", node20.Inputs["resolution"])
	}
	mp, ok := node20.Inputs["resolution.megapixels"].(float64)
	if !ok || mp != 1.0 {
		t.Fatalf("expected resolution.megapixels=1.0, got %#v", node20.Inputs["resolution.megapixels"])
	}
}

func TestStudioVideoUploadAndValidation(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed in PATH")
	}
	srv, ts, tmpDir := newStudioTestEnv(t)

	mp4Src := filepath.Join(tmpDir, "sample.mp4")
	ffCmd := exec.Command(
		"ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1.5:size=160x120:rate=15",
		"-pix_fmt", "yuv420p", mp4Src,
	)
	if out, err := ffCmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate mp4: %v: %s", err, string(out))
	}
	mp4Bytes, err := os.ReadFile(mp4Src)
	if err != nil {
		t.Fatal(err)
	}

	uploadMultipart := func(filename string, data []byte) map[string]any {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()
		resp, err := http.Post(ts.URL+"/api/studio/uploads", mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload %s status = %d: %s", filename, resp.StatusCode, string(raw))
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	vidUp := uploadMultipart("drive.mp4", mp4Bytes)
	vidPath, _ := vidUp["path"].(string)
	if !strings.HasSuffix(vidPath, ".mp4") {
		t.Fatalf("expected .mp4 upload path, got %q", vidPath)
	}
	if vidUp["mediaType"] != "video" {
		t.Fatalf("expected mediaType=video, got %v", vidUp["mediaType"])
	}
	if w, _ := vidUp["width"].(float64); w != 160 {
		t.Fatalf("expected width=160, got %v", vidUp["width"])
	}
	if h, _ := vidUp["height"].(float64); h != 120 {
		t.Fatalf("expected height=120, got %v", vidUp["height"])
	}
	if dur, _ := vidUp["durationSec"].(float64); dur < 1.0 {
		t.Fatalf("expected durationSec > 1.0, got %v", vidUp["durationSec"])
	}
	if fps, _ := vidUp["fps"].(float64); fps <= 0 {
		t.Fatalf("expected fps > 0, got %v", vidUp["fps"])
	}
	if !strings.Contains(fmt.Sprint(vidUp["thumbUrl"]), "/api/files/thumb") || !strings.Contains(fmt.Sprint(vidUp["rawUrl"]), "/api/files/raw") {
		t.Fatalf("expected thumbUrl and rawUrl, got %v", vidUp)
	}

	imgUp := uploadMultipart("char.png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00"))
	imgPath, _ := imgUp["path"].(string)

	// Missing required video_single
	codeMissing, _, rawMissing := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_scail2_video",
		"gpuType":  "L4",
		"params": map[string]any{
			"source_image": imgPath,
			"prompt":       "indoor fixed camera",
		},
	})
	if codeMissing != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing driving_video, got %d: %s", codeMissing, rawMissing)
	}

	// Disallow path traversal outside studio uploads/outputs
	codeBadPath, _, rawBadPath := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_scail2_video",
		"gpuType":  "L4",
		"params": map[string]any{
			"source_image":  imgPath,
			"driving_video": "/etc/passwd",
			"prompt":        "indoor fixed camera",
		},
	})
	if codeBadPath != http.StatusBadRequest {
		t.Fatalf("expected 400 for external driving_video path, got %d: %s", codeBadPath, rawBadPath)
	}

	// Valid video submit should clamp batch <= 2
	doneCh := make(chan struct{})
	var doneOnce sync.Once
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) > 0 && args[0] == "run" {
			defer doneOnce.Do(func() { close(doneCh) })
			outVid := filepath.Join(tmpDir, "studio", "outputs", "scail_out.mp4")
			_ = os.MkdirAll(filepath.Dir(outVid), 0o755)
			_ = os.WriteFile(outVid, mp4Bytes, 0o644)
			onLine(`{"event":"lease_update","session_name":"studio-l4-2001","gpu_type":"L4","loaded_family":"scail2","loaded_models":[],"status":"busy"}`)
			onLine(fmt.Sprintf(`{"event":"output_ready","seq":1,"kind":"video","local_path":%q,"filename":"scail_out.mp4","width":160,"height":120,"size_bytes":%d,"elapsed_sec":2.5,"seed":99,"meta":{"recipeId":"colab_scail2_video","mediaType":"video","durationSec":1.5,"fps":15,"hasAudio":false}}`, outVid, len(mp4Bytes)))
			onLine(`{"event":"done","outputs_count":1}`)
		}
		return nil
	}

	codeOK, respOK, rawOK := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_scail2_video",
		"gpuType":  "L4",
		"params": map[string]any{
			"source_image":  imgPath,
			"driving_video": vidPath,
			"prompt":        "indoor fixed camera",
			"batch":         4,
		},
	})
	if codeOK != http.StatusAccepted {
		t.Fatalf("expected 202 for valid video job, got %d: %s", codeOK, rawOK)
	}
	var submittedParams map[string]any
	if rawP, ok := respOK["job"].(map[string]any)["params"]; ok {
		switch tv := rawP.(type) {
		case map[string]any:
			submittedParams = tv
		case string:
			_ = json.Unmarshal([]byte(tv), &submittedParams)
		}
	}
	if b, _ := submittedParams["batch"].(float64); b != 2 {
		t.Fatalf("expected video batch clamped to 2, got %v (params=%v)", submittedParams["batch"], submittedParams)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for mock video runner")
	}
}

func TestStudioQueueCancelFreesCapacityImmediately(t *testing.T) {
	// 1. Direct studioJobQueue FIFO order after middle Remove + multi-worker concurrent Dequeue
	q := newStudioJobQueue(4)
	for _, id := range []string{"j1", "j2", "j3", "j4"} {
		if !q.Enqueue(id) {
			t.Fatalf("expected Enqueue(%s) to succeed", id)
		}
	}
	if !q.Full() || q.Enqueue("j5") {
		t.Fatalf("expected full queue to reject 5th item")
	}
	if !q.Remove("j2") {
		t.Fatalf("expected Remove(j2) true")
	}
	if q.Full() || q.Len() != 3 {
		t.Fatalf("expected Len=3 & not Full after Remove(j2), got Len=%d Full=%v", q.Len(), q.Full())
	}
	if !q.Enqueue("j5") {
		t.Fatalf("expected Enqueue(j5) to succeed after Remove")
	}
	stopQ := make(chan struct{})
	var dqMu sync.Mutex
	var got []string
	var dqWG sync.WaitGroup
	for w := 0; w < 2; w++ {
		dqWG.Add(1)
		go func() {
			defer dqWG.Done()
			for {
				id, ok := q.Dequeue(stopQ)
				if !ok {
					return
				}
				dqMu.Lock()
				got = append(got, id)
				dqMu.Unlock()
			}
		}()
	}
	deadlineQ := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineQ) {
		dqMu.Lock()
		n := len(got)
		dqMu.Unlock()
		if n == 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stopQ)
	dqWG.Wait()
	dqMu.Lock()
	if len(got) != 4 {
		t.Fatalf("expected 4 items dequeued by concurrent workers, got %v", got)
	}
	seenSet := map[string]bool{}
	for _, x := range got {
		seenSet[x] = true
	}
	for _, want := range []string{"j1", "j3", "j4", "j5"} {
		if !seenSet[want] {
			t.Fatalf("missing dequeued item %s in %v", want, got)
		}
	}
	dqMu.Unlock()

	// Test deterministic single-worker FIFO preservation across middle removal
	stopQF := make(chan struct{})
	defer close(stopQF)
	qf := newStudioJobQueue(4)
	_ = qf.Enqueue("a")
	_ = qf.Enqueue("b")
	_ = qf.Enqueue("c")
	_ = qf.Remove("b")
	_ = qf.Enqueue("d")
	var fifoGot []string
	for i := 0; i < 3; i++ {
		id, ok := qf.Dequeue(stopQF)
		if !ok {
			t.Fatal("unexpected stop")
		}
		fifoGot = append(fifoGot, id)
	}
	if strings.Join(fifoGot, ",") != "a,c,d" {
		t.Fatalf("expected FIFO a,c,d after Remove(b), got %v", fifoGot)
	}

	// 2. End-to-end SubmitJob -> block worker -> fill cap -> 503 -> Cancel queued -> immediate 202 -> complete
	srv, ts, tmpDir := newStudioTestEnv(t)
	srv.studio.slotForGPU("L4").queue.maxCap = 3

	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	var mu sync.Mutex
	var executedPrompts []string

	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) >= 3 && args[0] == "run" && args[1] == "--spec" {
			rawSpec, _ := os.ReadFile(args[2])
			var sp struct {
				JobID  string         `json:"job_id"`
				Params map[string]any `json:"params"`
			}
			_ = json.Unmarshal(rawSpec, &sp)
			prompt := fmt.Sprint(sp.Params["prompt"])
			mu.Lock()
			executedPrompts = append(executedPrompts, sp.JobID+":"+prompt)
			mu.Unlock()
			if prompt == "job1_blocking" {
				firstOnce.Do(func() { close(startedFirst) })
				select {
				case <-releaseFirst:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			outImg := filepath.Join(tmpDir, "studio", "outputs", sp.JobID+".png")
			_ = os.MkdirAll(filepath.Dir(outImg), 0o755)
			_ = os.WriteFile(outImg, []byte("\x89PNG\r\n\x1a\n"), 0o644)
			onLine(`{"event":"lease_update","session_name":"studio-l4-3001","gpu_type":"L4","loaded_family":"krea2","loaded_models":[],"status":"busy"}`)
			onLine(fmt.Sprintf(`{"event":"output_ready","seq":1,"kind":"image","local_path":%q,"filename":"%s.png","width":512,"height":512,"size_bytes":8,"elapsed_sec":0.1,"seed":1,"meta":{"recipeId":"colab_krea2_t2i"}}`, outImg, sp.JobID))
			onLine(`{"event":"done","outputs_count":1}`)
		}
		return nil
	}

	submitL4 := func(prompt string) (int, map[string]any, string) {
		return doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
			"recipeId": "colab_krea2_t2i",
			"gpuType":  "L4",
			"params":   map[string]any{"prompt": prompt},
		})
	}

	c1, r1, raw1 := submitL4("job1_blocking")
	if c1 != http.StatusAccepted {
		t.Fatalf("job1 status = %d: %s", c1, raw1)
	}
	id1 := fmt.Sprint(r1["job"].(map[string]any)["id"])
	select {
	case <-startedFirst:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for job1 to start and block in mock runner")
	}

	var queuedIDs []string
	for i := 2; i <= 4; i++ {
		code, resp, raw := submitL4(fmt.Sprintf("queued_%d", i))
		if code != http.StatusAccepted {
			t.Fatalf("queued job %d expected 202, got %d: %s", i, code, raw)
		}
		queuedIDs = append(queuedIDs, fmt.Sprint(resp["job"].(map[string]any)["id"]))
	}
	if l := srv.studio.slotForGPU("L4").queue.Len(); l != 3 {
		t.Fatalf("expected L4 queue Len=3, got %d", l)
	}

	// 5th queued attempt must return 503 without inserting a ghost job row
	c5, r5, raw5 := submitL4("overflow_5")
	if c5 != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when queue full, got %d: %s", c5, raw5)
	}
	if !strings.Contains(fmt.Sprint(r5["error"]), "队列已满") {
		t.Fatalf("expected queue full error message, got %v", r5)
	}
	_, listBefore, _ := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/jobs?limit=20", nil)
	if jobsArr, _ := listBefore["jobs"].([]any); len(jobsArr) != 4 {
		t.Fatalf("expected exactly 4 persisted jobs (no ghost failed row on 503), got %d", len(jobsArr))
	}

	// Cancel all 3 queued jobs while job1 is STILL blocked
	for _, qid := range queuedIDs {
		cc, cr, craw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs/"+qid+"/cancel", nil)
		if cc != http.StatusOK {
			t.Fatalf("cancel %s failed: %d %s", qid, cc, craw)
		}
		if st := fmt.Sprint(cr["job"].(map[string]any)["status"]); st != jobStatusCancelled {
			t.Fatalf("expected %s status=cancelled, got %s", qid, st)
		}
	}
	if l := srv.studio.slotForGPU("L4").queue.Len(); l != 0 {
		t.Fatalf("expected L4 queue Len=0 immediately after cancelling all queued jobs, got %d", l)
	}

	// Submit 2 new jobs while job1 is STILL blocked -> both must be 202 Accepted immediately
	var freshIDs []string
	for _, p := range []string{"fresh_a", "fresh_b"} {
		cf, rf, rawf := submitL4(p)
		if cf != http.StatusAccepted {
			t.Fatalf("expected 202 after freeing cancelled capacity (%s), got %d: %s", p, cf, rawf)
		}
		freshIDs = append(freshIDs, fmt.Sprint(rf["job"].(map[string]any)["id"]))
	}

	// Release blocking job1 and wait for job1 + both fresh jobs to complete
	close(releaseFirst)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, targetID := range append([]string{id1}, freshIDs...) {
			j, err := srv.studio.store.GetJob(context.Background(), targetID)
			if err != nil || j.Status != jobStatusDone {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, targetID := range append([]string{id1}, freshIDs...) {
		j, _ := srv.studio.store.GetJob(context.Background(), targetID)
		if j.Status != jobStatusDone {
			t.Fatalf("expected job %s done, got %s (err=%s)", targetID, j.Status, j.Error)
		}
	}
	for _, qid := range queuedIDs {
		j, _ := srv.studio.store.GetJob(context.Background(), qid)
		if j.Status != jobStatusCancelled {
			t.Fatalf("cancelled queued job %s drifted to %s", qid, j.Status)
		}
	}
	mu.Lock()
	if len(executedPrompts) != 3 {
		t.Fatalf("expected exactly 3 executions (job1, fresh_a, fresh_b), got %v", executedPrompts)
	}
	for _, entry := range executedPrompts {
		if strings.Contains(entry, ":queued_") {
			t.Fatalf("cancelled queued job executed unexpectedly: %v", executedPrompts)
		}
	}
	mu.Unlock()

	// 3. CancelAssetJob removes queued migration items from assetQueue immediately
	aID := newStudioID("ajob")
	_ = srv.studio.store.CreateAssetJob(context.Background(), StudioAssetJob{
		ID: aID, AssetID: "a1", Filename: "f.safetensors", Status: jobStatusQueued, CreatedAt: studioNowISO(),
	})
	_ = srv.studio.assetQueue.Enqueue(aID)
	if srv.studio.assetQueue.Len() == 0 {
		t.Fatal("expected assetQueue non-empty before cancel")
	}
	cAsset, rAsset, rawAsset := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/asset-jobs/"+aID+"/cancel", nil)
	if cAsset != http.StatusOK {
		t.Fatalf("cancel asset job failed: %d %s", cAsset, rawAsset)
	}
	if st := fmt.Sprint(rAsset["job"].(map[string]any)["status"]); st != jobStatusCancelled {
		t.Fatalf("expected asset job cancelled, got %v", rAsset)
	}
	if srv.studio.assetQueue.Remove(aID) {
		t.Fatalf("expected CancelAssetJob to have already removed %s from assetQueue", aID)
	}
}

func TestStudioAudioUploadNewRecipesAndLocalFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed in PATH")
	}
	srv, ts, tmpDir := newStudioTestEnv(t)

	// 1. Builtin recipes seeding check (new recipes + upgraded H3 schema v5)
	cRec, rRec, rawRec := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/recipes", nil)
	if cRec != http.StatusOK {
		t.Fatalf("list recipes failed: %d %s", cRec, rawRec)
	}
	recList, _ := rRec["recipes"].([]any)
	byID := map[string]map[string]any{}
	for _, it := range recList {
		if m, ok := it.(map[string]any); ok {
			byID[fmt.Sprint(m["id"])] = m
		}
	}
	for _, reqID := range []string{"colab_viggle_remake", "colab_minimax_h3_dub", "colab_minimax_music3", "local_video_tool"} {
		if _, ok := byID[reqID]; !ok {
			t.Fatalf("expected builtin recipe %s to be seeded", reqID)
		}
	}
	if sv, _ := byID["colab_minimax_h3_video"]["schemaVersion"].(float64); int(sv) < 5 {
		t.Fatalf("expected colab_minimax_h3_video schemaVersion>=5, got %v", byID["colab_minimax_h3_video"]["schemaVersion"])
	}
	if eng := fmt.Sprint(byID["local_video_tool"]["engine"]); eng != engineLocalFFmpeg {
		t.Fatalf("expected local_video_tool engine=%s, got %q", engineLocalFFmpeg, eng)
	}
	if mt := fmt.Sprint(byID["colab_minimax_music3"]["mediaType"]); mt != "audio" {
		t.Fatalf("expected colab_minimax_music3 mediaType=audio, got %q", mt)
	}

	// 2. Audio upload + ffprobe metadata
	wavSrc := filepath.Join(tmpDir, "ref_voice.wav")
	ffAud := exec.Command("ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=32000:duration=1.2", wavSrc)
	if out, err := ffAud.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate wav: %v: %s", err, string(out))
	}
	wavBytes, _ := os.ReadFile(wavSrc)

	mp4Src := filepath.Join(tmpDir, "clip.mp4")
	ffVid := exec.Command("ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=1.0:size=160x120:rate=24", "-pix_fmt", "yuv420p", mp4Src)
	if out, err := ffVid.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate mp4: %v: %s", err, string(out))
	}
	mp4Bytes, _ := os.ReadFile(mp4Src)

	uploadMultipart := func(filename string, data []byte) map[string]any {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", filename)
		_, _ = fw.Write(data)
		_ = mw.Close()
		resp, err := http.Post(ts.URL+"/api/studio/uploads", mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload %s status=%d: %s", filename, resp.StatusCode, string(raw))
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	audUp := uploadMultipart("ref_voice.wav", wavBytes)
	audPath := fmt.Sprint(audUp["path"])
	if audUp["mediaType"] != "audio" {
		t.Fatalf("expected mediaType=audio, got %v", audUp["mediaType"])
	}
	if _, hasThumb := audUp["thumbUrl"]; hasThumb {
		t.Fatalf("did not expect thumbUrl on audio upload: %v", audUp)
	}
	if srVal, _ := audUp["sampleRate"].(float64); int(srVal) != 32000 {
		t.Fatalf("expected sampleRate=32000, got %v", audUp["sampleRate"])
	}
	if durVal, _ := audUp["durationSec"].(float64); durVal <= 0.8 {
		t.Fatalf("expected durationSec > 0.8, got %v", audUp["durationSec"])
	}

	vid1Up := uploadMultipart("c1.mp4", mp4Bytes)
	vid2Up := uploadMultipart("c2.mp4", mp4Bytes)
	vid1Path := fmt.Sprint(vid1Up["path"])
	vid2Path := fmt.Sprint(vid2Up["path"])

	// 3. Submit validation for local_video_tool (merge requires >=2 videos; trim requires source_video)
	cBadMerge, _, rBadMerge := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "local_video_tool",
		"params":   map[string]any{"op": "merge", "videos": []string{vid1Path}},
	})
	if cBadMerge != http.StatusBadRequest {
		t.Fatalf("expected 400 for merge with <2 videos, got %d: %s", cBadMerge, rBadMerge)
	}

	cBadTrim, _, rBadTrim := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "local_video_tool",
		"params":   map[string]any{"op": "trim"},
	})
	if cBadTrim != http.StatusBadRequest {
		t.Fatalf("expected 400 for trim without source_video, got %d: %s", cBadTrim, rBadTrim)
	}

	// 4. Valid local_video_tool merge + H3 audio_single upload path validation
	cBadAud, _, rBadAud := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_minimax_h3_dub",
		"gpuType":  "L4",
		"params": map[string]any{
			"source_video":    vid1Path,
			"reference_audio": "/etc/passwd",
			"prompt":          "rain",
		},
	})
	if cBadAud != http.StatusBadRequest {
		t.Fatalf("expected 400 for external reference_audio path, got %d: %s", cBadAud, rBadAud)
	}
	_ = audPath

	doneCh := make(chan struct{})
	var doneOnce sync.Once
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) >= 3 && args[0] == "run" && args[1] == "--spec" {
			defer doneOnce.Do(func() { close(doneCh) })
			outVid := filepath.Join(tmpDir, "studio", "outputs", "merged.mp4")
			_ = os.MkdirAll(filepath.Dir(outVid), 0o755)
			_ = os.WriteFile(outVid, mp4Bytes, 0o644)
			onLine(fmt.Sprintf(`{"event":"output_ready","seq":1,"kind":"video","local_path":%q,"filename":"merged.mp4","width":160,"height":120,"size_bytes":%d,"elapsed_sec":0.3,"seed":0,"meta":{"engine":"local_ffmpeg","recipeId":"local_video_tool","mediaType":"video","durationSec":2.0}}`, outVid, len(mp4Bytes)))
			onLine(`{"event":"done","outputs_count":1}`)
		}
		return nil
	}

	cOk, rOk, rawOk := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "local_video_tool",
		"params": map[string]any{
			"op":     "merge",
			"videos": []string{vid1Path, vid2Path},
		},
	})
	if cOk != http.StatusAccepted {
		t.Fatalf("expected 202 for valid local_video_tool merge, got %d: %s", cOk, rawOk)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for local_video_tool mock runner")
	}
	jobID := fmt.Sprint(rOk["job"].(map[string]any)["id"])
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, _ := srv.studio.store.GetJob(context.Background(), jobID)
		if j.Status == jobStatusDone {
			if !strings.Contains(j.StageLabel, "已完成 (1 段)") {
				t.Fatalf("expected '已完成 (1 段)', got %q", j.StageLabel)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStudioEnhanceH3PromptStyles(t *testing.T) {
	if got := normalizeEnhanceStyle("h3_video"); got != "h3_video" {
		t.Fatalf("normalizeEnhanceStyle(h3_video) = %q", got)
	}
	if got := normalizeEnhanceStyle(" H3_Ref2VA "); got != "h3_ref2va" {
		t.Fatalf("normalizeEnhanceStyle(H3_Ref2VA) = %q", got)
	}

	sysVid, usrVid := buildEnhancePromptPrompts("h3_video", "雨夜街头霓虹闪烁", "keep moody lighting", "MiniMax H3 · 文/图/首尾帧音视频 | 模式: I2VA")
	for _, needle := range []string{
		"integrated_multimodal_description",
		"overall_soundscape",
		"non_diegetic_music",
		"<Picture 1> (from [Shot 1]) is fully referenced.",
		"Picture 1 (from Shot 1) aligns with the 0.00-second mark",
		"<Picture 1> (from [Shot N]) aligns with the S.SS-second mark",
	} {
		if !strings.Contains(sysVid, needle) {
			t.Fatalf("h3_video system prompt missing %q", needle)
		}
	}
	if !strings.Contains(usrVid, "目标配方：MiniMax H3") || !strings.Contains(usrVid, "额外润色要求：keep moody lighting") || !strings.Contains(usrVid, "原始描述：雨夜街头霓虹闪烁") {
		t.Fatalf("unexpected h3_video user prompt: %q", usrVid)
	}

	sysRef, _ := buildEnhancePromptPrompts("h3_ref2va", "角色在海边跳舞", "", "MiniMax H3 · 多图参考音视频 (Ref2VA)")
	for _, needle := range []string{
		"subject_definitions:",
		"summary:",
		"retention_analysis:",
		"detailed_description:",
		"overall_soundscape:",
		"non_diegetic_music:",
		"fully_preserved",
		"partially_preserved",
		"attribute_transfer",
		"weak_reference",
	} {
		if !strings.Contains(sysRef, needle) {
			t.Fatalf("h3_ref2va system prompt missing %q", needle)
		}
	}

	srv, ts, tmpDir := newStudioTestEnv(t)
	cfgPath := filepath.Join(tmpDir, "bailian.json")
	cfgDoc := map[string]any{
		"active_config": "default",
		"api_key":       "sk-default-secret",
		"base_url":      "https://dashscope.aliyuncs.com",
		"default": map[string]any{
			"api_key":              "sk-default-secret",
			"base_url":             "https://dashscope.aliyuncs.com",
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

	var seenHints []string
	srv.studio.blEnhance = func(ctx context.Context, ch StudioBailianChannel, prompt, model, recipeHint string) (string, error) {
		seenHints = append(seenHints, recipeHint)
		return "h3 rewritten: " + prompt, nil
	}

	for _, tc := range []struct {
		style string
		hint  string
	}{
		{style: "h3_video", hint: "MiniMax H3 | 模式: T2VA | 时长: 5.00s"},
		{style: "h3_ref2va", hint: "MiniMax H3 Ref2VA | 参考图: <Picture 1> | 时长: 5.00s"},
	} {
		code, resp, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
			"prompt":     "cinematic shot",
			"channelId":  "default",
			"style":      tc.style,
			"recipeHint": tc.hint,
		})
		if code != http.StatusOK {
			t.Fatalf("expected 200 for style %s, got %d: %s", tc.style, code, raw)
		}
		if resp["style"] != tc.style {
			t.Fatalf("expected style=%q in response, got %#v", tc.style, resp)
		}
	}
	if len(seenHints) != 2 || !strings.Contains(seenHints[0], "T2VA") || !strings.Contains(seenHints[1], "<Picture 1>") {
		t.Fatalf("unexpected forwarded recipe hints: %#v", seenHints)
	}
}
