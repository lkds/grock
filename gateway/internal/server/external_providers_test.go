package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExternalProviderCRUDAndModelsFetch(t *testing.T) {
	srv, ts, tmp := newStudioTestEnv(t)
	ctx := context.Background()

	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"},{"id":"deepseek-reasoner"}]}`))
	}))
	defer upstream.Close()

	// Create (api key must never be echoed back).
	code, body, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/llm-providers", map[string]any{
		"name": "DeepSeek", "baseUrl": upstream.URL, "apiKey": "sk-super-secret-1234",
		"modelId": "deepseek-chat", "forCodex": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", code, raw)
	}
	if strings.Contains(raw, "sk-super-secret-1234") {
		t.Fatalf("response leaked api key: %s", raw)
	}
	prov, _ := body["provider"].(map[string]any)
	id, _ := prov["id"].(string)
	if id == "" || prov["hasApiKey"] != true || prov["apiKeyHint"] != "••••1234" {
		t.Fatalf("provider = %s", raw)
	}
	if prov["baseUrl"] != upstream.URL+"/v1" {
		t.Fatalf("normalized baseUrl = %v", prov["baseUrl"])
	}
	if prov["forCodex"] != true {
		t.Fatalf("forCodex = %v", prov["forCodex"])
	}

	// List
	code, body, _ = doStudioJSON(t, http.MethodGet, ts.URL+"/api/llm-providers", nil)
	if code != http.StatusOK {
		t.Fatalf("list status=%d", code)
	}
	provs, _ := body["providers"].([]any)
	if len(provs) != 1 {
		t.Fatalf("providers = %v", body["providers"])
	}

	// Fetch models from upstream (uses stored API key).
	code, body, raw = doStudioJSON(t, http.MethodPost, ts.URL+"/api/llm-providers/"+id+"/models", nil)
	if code != http.StatusOK {
		t.Fatalf("fetch models status=%d body=%s", code, raw)
	}
	if gotAuth != "Bearer sk-super-secret-1234" {
		t.Fatalf("upstream auth = %q", gotAuth)
	}
	models, _ := body["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("models = %v", body["models"])
	}
	updated, _ := body["provider"].(map[string]any)
	if got, _ := updated["models"].([]any); len(got) != 2 {
		t.Fatalf("stored models = %v", updated["models"])
	}

	// Update modelId without resending the key -> key preserved.
	code, body, raw = doStudioJSON(t, http.MethodPut, ts.URL+"/api/llm-providers/"+id, map[string]any{
		"modelId": "deepseek-reasoner",
	})
	if code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", code, raw)
	}
	if body["provider"].(map[string]any)["modelId"] != "deepseek-reasoner" || body["provider"].(map[string]any)["hasApiKey"] != true {
		t.Fatalf("updated provider = %s", raw)
	}
	// Unchecking forCodex must work on partial update.
	code, body, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/llm-providers/"+id, map[string]any{"forCodex": false})
	if code != http.StatusOK || body["provider"].(map[string]any)["forCodex"] == true {
		t.Fatalf("forCodex unset failed: %v", body)
	}

	// Chat targets include the external provider with source=external + raw key.
	targets := srv.ChatDeploymentTargets()
	found := false
	for _, tgt := range targets {
		if tgt.ID == id {
			found = true
			if tgt.Source != "external" || tgt.APIKey != "sk-super-secret-1234" || tgt.ModelID != "deepseek-reasoner" || tgt.BaseURL != upstream.URL+"/v1" {
				t.Fatalf("chat target = %+v", tgt)
			}
		}
	}
	if !found {
		t.Fatalf("external provider missing from chat targets: %+v", targets)
	}

	// Codex feed includes it while forCodex was enabled (re-enable first).
	if code, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/llm-providers/"+id, map[string]any{"forCodex": true}); code != http.StatusOK {
		t.Fatalf("re-enable forCodex status=%d", code)
	}
	feedRaw, err := os.ReadFile(filepath.Join(tmp, "codex", grockCodexProvidersFile))
	if err != nil {
		t.Fatalf("read codex feed: %v", err)
	}
	var feed []grockCodexProvider
	if err := json.Unmarshal(feedRaw, &feed); err != nil {
		t.Fatal(err)
	}
	foundFeed := false
	for _, p := range feed {
		if p.ID == id {
			foundFeed = true
			if p.BaseURL != upstream.URL+"/v1" || p.WireAPI != "responses" || p.ExperimentalBearerToken != "sk-super-secret-1234" {
				t.Fatalf("feed provider = %+v", p)
			}
		}
	}
	if !foundFeed {
		t.Fatalf("external provider missing from codex feed: %+v", feed)
	}

	// Delete removes it from list and chat targets.
	code, _, raw = doStudioJSON(t, http.MethodDelete, ts.URL+"/api/llm-providers/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", code, raw)
	}
	for _, tgt := range srv.ChatDeploymentTargets() {
		if tgt.ID == id {
			t.Fatalf("deleted provider still in chat targets")
		}
	}
	_ = ctx
}

func TestExternalProviderValidation(t *testing.T) {
	_, ts, _ := newStudioTestEnv(t)
	cases := []map[string]any{
		{"name": "", "baseUrl": "https://x.test/v1", "modelId": "m"},
		{"name": "x", "baseUrl": "not-a-url", "modelId": "m"},
		{"name": "x", "baseUrl": "ftp://x.test", "modelId": "m"},
		{"name": "x", "baseUrl": "https://x.test/v1", "modelId": ""},
	}
	for _, body := range cases {
		code, _, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/llm-providers", body)
		if code != http.StatusBadRequest {
			t.Fatalf("body=%v status=%d raw=%s", body, code, raw)
		}
	}
	if code, _, _ := doStudioJSON(t, http.MethodDelete, ts.URL+"/api/llm-providers/missing", nil); code != http.StatusNotFound {
		t.Fatalf("delete missing status=%d", code)
	}
}

func TestExternalProviderImageDetail(t *testing.T) {
	_, ts, _ := newStudioTestEnv(t)
	code, body, raw := doStudioJSON(t, http.MethodPost, ts.URL+"/api/llm-providers", map[string]any{
		"name": "V", "baseUrl": "https://vision.example/v1", "modelId": "v-model",
		"imageDetail": "low",
	})
	if code != http.StatusCreated {
		t.Fatalf("create status=%d raw=%s", code, raw)
	}
	prov, _ := body["provider"].(map[string]any)
	if prov["imageDetail"] != "low" {
		t.Fatalf("imageDetail = %v", prov["imageDetail"])
	}
	id, _ := prov["id"].(string)
	code, body, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/llm-providers/"+id, map[string]any{"imageDetail": "high"})
	if code != http.StatusOK || body["provider"].(map[string]any)["imageDetail"] != "high" {
		t.Fatalf("update imageDetail failed: %v", body)
	}
	code, _, _ = doStudioJSON(t, http.MethodPut, ts.URL+"/api/llm-providers/"+id, map[string]any{"imageDetail": "bogus"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid imageDetail status=%d, want 400", code)
	}
}

func TestExternalProviderRetryAfterAddColumn(t *testing.T) {
	// Older studio.db files lack external_providers.image_detail; migrate must
	// add it without failing.
	dir := t.TempDir()
	path := filepath.Join(dir, "studio.db")
	st1, err := openStudioStore(path)
	if err != nil {
		t.Fatal(err)
	}
	st1.Close()
	st2, err := openStudioStore(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	p := ExternalProvider{ID: "ext_x", Name: "n", BaseURL: "https://x/v1", ModelID: "m", ImageDetail: "low"}
	if err := st2.CreateExternalProvider(context.Background(), p); err != nil {
		t.Fatalf("create: %v", err)
	}
}
