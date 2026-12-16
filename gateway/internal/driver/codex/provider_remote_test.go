package codex

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"grock/gateway/internal/driver"
)

func TestProviderSwitchingAndRemoteModelFetch(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	var extraModelB atomic.Value
	extraModelB.Store("")

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-a" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hitsA.Add(1)
		_, _ = w.Write([]byte(`{"data":[
			{"id":"qwen4-max"},
			{"id":"glm-5.4"},
			{"id":"qwen-image-3.0-pro"},
			{"id":"wan3.0-video"},
			{"id":"qwen-audio-3.0-tts-plus"}
		]}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-b" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hitsB.Add(1)
		items := []string{
			`{"id":"deepseek-v5-new"}`,
			`{"id":"auto"}`,
			`{"id":"decision-model"}`,
			`{"id":"text-embedding-v4"}`,
		}
		if extra, _ := extraModelB.Load().(string); extra != "" {
			items = append(items, fmt.Sprintf(`{"id":%q}`, extra))
		}
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(items, ",") + `]}`))
	}))
	defer srvB.Close()

	dir := t.TempDir()
	root := t.TempDir()
	catalogPath := filepath.Join(dir, "model-catalog.local.json")
	configPath := filepath.Join(dir, "config.toml")
	statePath := filepath.Join(dir, "sessions.json")

	localCatalog := `{"models":[
		{"slug":"qwen4-max","display_name":"Qwen 4 Max","description":"local desc","default_reasoning_level":"high"}
	]}`
	if err := os.WriteFile(catalogPath, []byte(localCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	toml := fmt.Sprintf(`
model_provider = "ProviderA"
model = "qwen4-max"

[model_providers.ProviderA]
name = "SWAS Agentic"
base_url = "%s/v1"
wire_api = "responses"
experimental_bearer_token = "tok-a"

[model_providers.ProviderB]
name = "Token Plan"
base_url = "%s/v1"
wire_api = "responses"
experimental_bearer_token = "tok-b"
`, srvA.URL, srvB.URL)
	if err := os.WriteFile(configPath, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		Bin:             "codex",
		AllowedRoot:     root,
		CatalogPath:     catalogPath,
		ConfigPath:      configPath,
		StatePath:       statePath,
		HTTPClient:      srvA.Client(),
		RemoteModelsTTL: 5 * time.Minute,
	})

	ctx := context.Background()
	res, err := d.NewSession(ctx, root, nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	opts := decodeOptions(t, res.ConfigOptions)
	if opts["provider"].CurrentValue != "ProviderA" || len(opts["provider"].Options) != 2 {
		t.Fatalf("provider option = %+v", opts["provider"])
	}
	if opts["model"].CurrentValue != "qwen4-max" {
		t.Fatalf("model current = %q, want qwen4-max", opts["model"].CurrentValue)
	}
	var gotModelsA []string
	for _, m := range opts["model"].Options {
		gotModelsA = append(gotModelsA, m.Value)
	}
	if !slices.Contains(gotModelsA, "glm-5.4") || !slices.Contains(gotModelsA, "qwen4-max") {
		t.Fatalf("ProviderA models = %v, want qwen4-max and glm-5.4", gotModelsA)
	}
	for _, banned := range []string{"qwen-image-3.0-pro", "wan3.0-video", "qwen-audio-3.0-tts-plus"} {
		if slices.Contains(gotModelsA, banned) {
			t.Fatalf("non-chat model %q leaked into ProviderA list: %v", banned, gotModelsA)
		}
	}

	// Switch provider to ProviderB: models must refresh to ProviderB's catalog
	// and default away from ProviderA-only qwen4-max.
	updated, err := d.SetConfigOption(ctx, res.NativeSessionID, ConfigProvider, "ProviderB")
	if err != nil {
		t.Fatalf("SetConfigOption(provider=ProviderB): %v", err)
	}
	optsB := decodeOptions(t, updated)
	if optsB["provider"].CurrentValue != "ProviderB" {
		t.Fatalf("provider after switch = %q", optsB["provider"].CurrentValue)
	}
	var gotModelsB []string
	for _, m := range optsB["model"].Options {
		gotModelsB = append(gotModelsB, m.Value)
	}
	if !slices.Contains(gotModelsB, "deepseek-v5-new") || !slices.Contains(gotModelsB, "auto") {
		t.Fatalf("ProviderB models = %v", gotModelsB)
	}
	if slices.Contains(gotModelsB, "decision-model") || slices.Contains(gotModelsB, "text-embedding-v4") {
		t.Fatalf("non-chat models leaked into ProviderB list: %v", gotModelsB)
	}
	if !slices.Contains(gotModelsB, optsB["model"].CurrentValue) {
		t.Fatalf("current model %q not in ProviderB models %v", optsB["model"].CurrentValue, gotModelsB)
	}

	// Select ProviderB's newly discovered model and verify buildArgs passes -c model_provider.
	updated, err = d.SetConfigOption(ctx, res.NativeSessionID, ConfigModel, "deepseek-v5-new")
	if err != nil {
		t.Fatalf("SetConfigOption(model=deepseek-v5-new): %v", err)
	}
	if decodeOptions(t, updated)["model"].CurrentValue != "deepseek-v5-new" {
		t.Fatalf("model not updated: %s", updated)
	}

	args := buildArgs(root, "", sessionPrefs{Provider: "ProviderB", Model: "deepseek-v5-new", ThoughtLevel: "high", Mode: ModeFullAuto}, nil, "hello")
	argsJoined := strings.Join(args, " ")
	if !strings.Contains(argsJoined, `-c model_provider="ProviderB"`) {
		t.Fatalf("buildArgs missing provider override: %v", args)
	}

	// Persistence across reload (fresh Driver instance).
	d2 := New(Config{
		Bin:             "codex",
		AllowedRoot:     root,
		CatalogPath:     catalogPath,
		ConfigPath:      configPath,
		StatePath:       statePath,
		HTTPClient:      srvA.Client(),
		RemoteModelsTTL: 5 * time.Minute,
	})
	loaded, err := d2.LoadSession(ctx, res.NativeSessionID, root)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	optsReload := decodeOptions(t, loaded.ConfigOptions)
	if optsReload["provider"].CurrentValue != "ProviderB" || optsReload["model"].CurrentValue != "deepseek-v5-new" {
		t.Fatalf("reloaded options = %s", loaded.ConfigOptions)
	}

	// Explicit refresh bypasses TTL cache and pulls newly released models.
	beforeHits := hitsB.Load()
	extraModelB.Store("qwen5-ultra")
	cachedRaw, err := d.ConfigOptionsFor(ctx, driver.ConfigOptionsQuery{Provider: "ProviderB", Refresh: false})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cachedRaw), "qwen5-ultra") {
		t.Fatalf("expected cached response before refresh, got: %s", cachedRaw)
	}
	refreshedRaw, err := d.ConfigOptionsFor(ctx, driver.ConfigOptionsQuery{Provider: "ProviderB", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(refreshedRaw), "qwen5-ultra") {
		t.Fatalf("expected qwen5-ultra after refresh, got: %s", refreshedRaw)
	}
	if hitsB.Load() <= beforeHits {
		t.Fatalf("expected remote fetch hit on refresh")
	}
}

func TestRemoteFetchFallsBackToLocalCatalogOnError(t *testing.T) {
	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srvErr.Close()

	dir := t.TempDir()
	root := t.TempDir()
	catalogPath := filepath.Join(dir, "model-catalog.local.json")
	configPath := filepath.Join(dir, "config.toml")
	statePath := filepath.Join(dir, "sessions.json")

	if err := os.WriteFile(catalogPath, []byte(`{"models":[{"slug":"local-fallback","display_name":"Local Fallback"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	toml := fmt.Sprintf("model_provider = \"Broken\"\nmodel = \"local-fallback\"\n\n[model_providers.Broken]\nname = \"Broken\"\nbase_url = \"%s/v1\"\n", srvErr.URL)
	if err := os.WriteFile(configPath, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		Bin:         "codex",
		AllowedRoot: root,
		CatalogPath: catalogPath,
		ConfigPath:  configPath,
		StatePath:   statePath,
		HTTPClient:  srvErr.Client(),
	})
	raw, err := d.DefaultConfigOptions(context.Background())
	if err != nil {
		t.Fatalf("DefaultConfigOptions: %v", err)
	}
	opts := decodeOptions(t, raw)
	if opts["model"].CurrentValue != "local-fallback" {
		t.Fatalf("expected local fallback model, got %s", raw)
	}
}

func TestSessionCatalogHotReloadsWithoutRestart(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	catalogPath := filepath.Join(dir, "model-catalog.local.json")
	configPath := filepath.Join(dir, "config.toml")
	statePath := filepath.Join(dir, "sessions.json")

	writeCat := func(slugs ...string) {
		var items []map[string]string
		for _, s := range slugs {
			items = append(items, map[string]string{"slug": s, "display_name": s})
		}
		b, _ := json.Marshal(map[string]any{"models": items})
		if err := os.WriteFile(catalogPath, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCat("model-old")
	if err := os.WriteFile(configPath, []byte("model = \"model-old\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		Bin:                 "codex",
		AllowedRoot:         root,
		CatalogPath:         catalogPath,
		ConfigPath:          configPath,
		StatePath:           statePath,
		DisableRemoteModels: true,
	})
	ctx := context.Background()
	res, err := d.NewSession(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Update local catalog after session creation; SetConfigOption must accept
	// the newly added model immediately without restarting the driver.
	writeCat("model-old", "model-new")
	updated, err := d.SetConfigOption(ctx, res.NativeSessionID, ConfigModel, "model-new")
	if err != nil {
		t.Fatalf("SetConfigOption(model-new) after hot catalog update: %v", err)
	}
	if decodeOptions(t, updated)["model"].CurrentValue != "model-new" {
		t.Fatalf("updated options = %s", updated)
	}
}

func TestSyncThreadProviderUpdatesCodexSQLite(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	catalogPath := filepath.Join(dir, "model-catalog.local.json")
	configPath := filepath.Join(dir, "config.toml")
	statePath := filepath.Join(dir, "sessions.json")
	dbPath := filepath.Join(dir, "state_5.sqlite")

	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, model_provider TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO threads (id, model_provider) VALUES ('tid-legacy-1', 'Token_Plan')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if err := os.WriteFile(catalogPath, []byte(`{"models":[{"slug":"m1","display_name":"m1"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	toml := `
model_provider = "SWAS_Agentic"
model = "m1"

[model_providers.SWAS_Agentic]
name = "SWAS_Agentic"
base_url = "https://example.invalid/v1"

[model_providers.Token_Plan]
name = "Token_Plan"
base_url = "https://example2.invalid/v1"
`
	if err := os.WriteFile(configPath, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		Bin:                 "codex",
		AllowedRoot:         root,
		CatalogPath:         catalogPath,
		ConfigPath:          configPath,
		StatePath:           statePath,
		DisableRemoteModels: true,
	})
	ctx := context.Background()
	if _, err := d.LoadSession(ctx, "tid-legacy-1", root); err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if _, err := d.SetConfigOption(ctx, "tid-legacy-1", ConfigProvider, "SWAS_Agentic"); err != nil {
		t.Fatalf("SetConfigOption(provider): %v", err)
	}

	db2, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var got string
	if err := db2.QueryRow(`SELECT model_provider FROM threads WHERE id = 'tid-legacy-1'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "SWAS_Agentic" {
		t.Fatalf("threads.model_provider = %q, want SWAS_Agentic", got)
	}
}
