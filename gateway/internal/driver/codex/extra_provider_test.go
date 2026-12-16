package codex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"grock/gateway/internal/driver"
)

func TestExtraDeploymentProvidersMergedAndPassedViaCLI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-8b"}]}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	catalogPath := filepath.Join(dir, "model-catalog.local.json")
	providersPath := filepath.Join(dir, "grock-providers.json")
	extraCatalog := filepath.Join(dir, "grock-deployments-catalog.json")

	if err := os.WriteFile(configPath, []byte(fmt.Sprintf(`
model_provider = "base"
model = "base-model"

[model_providers.base]
name = "Base"
base_url = "%s/v1"
wire_api = "responses"
`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalogPath, []byte(`{"models":[{"slug":"base-model","display_name":"Base Model","description":"base","default_reasoning_level":"medium"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(providersPath, []byte(fmt.Sprintf(`[
  {"id":"colab_dep_x","name":"Colab · Qwen3 8B","base_url":"%s/v1","wire_api":"responses","requires_openai_auth":false},
  {"id":"bad id","name":"bad","base_url":"http://127.0.0.1:1/v1"},
  {"id":"no_url","name":"no url"}
]`, srv.URL)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraCatalog, []byte(`{"models":[{"slug":"qwen3-8b","display_name":"Qwen3 8B","description":"deploy","default_reasoning_level":"medium","supported_reasoning_levels":[{"effort":"low","description":"low"},{"effort":"medium","description":"med"},{"effort":"high","description":"high"}],"context_window":32768,"effective_context_window_percent":90,"supports_parallel_tool_calls":false,"supports_image_detail_original":false,"input_modalities":["text"],"shell_type":"default","visibility":"list","supported_in_api":true,"priority":1,"base_instructions":"","support_verbosity":false,"supports_reasoning_summaries":false,"experimental_supported_tools":[],"truncation_policy":{"mode":"bytes","limit":10000}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		Bin:                "codex",
		AllowedRoot:        dir,
		CatalogPath:        catalogPath,
		ConfigPath:         configPath,
		StatePath:          filepath.Join(dir, "state.json"),
		ExtraProvidersPath: providersPath,
		ExtraCatalogPath:   extraCatalog,
		HTTPClient:         srv.Client(),
		RemoteModelsTTL:    5 * time.Minute,
	})
	ctx := context.Background()

	opts := decodeOptions(t, mustConfigOptions(t, d, driver.ConfigOptionsQuery{}))
	providerOpt := opts["provider"]
	if providerOpt.Options == nil {
		t.Fatalf("missing provider option")
	}
	var providerIDs []string
	for _, o := range providerOpt.Options {
		providerIDs = append(providerIDs, o.Value)
	}
	if !slices.Contains(providerIDs, "colab_dep_x") {
		t.Fatalf("provider choices = %v, want colab_dep_x", providerIDs)
	}
	if slices.Contains(providerIDs, "bad id") || slices.Contains(providerIDs, "no_url") {
		t.Fatalf("invalid extra providers leaked into choices: %v", providerIDs)
	}

	deployOpts := decodeOptions(t, mustConfigOptions(t, d, driver.ConfigOptionsQuery{Provider: "colab_dep_x", Refresh: true}))
	var modelIDs []string
	for _, o := range deployOpts["model"].Options {
		modelIDs = append(modelIDs, o.Value)
	}
	if !slices.Contains(modelIDs, "qwen3-8b") {
		t.Fatalf("deployment models = %v, want qwen3-8b", modelIDs)
	}
	if deployOpts["provider"].CurrentValue != "colab_dep_x" {
		t.Fatalf("active provider = %q", deployOpts["provider"].CurrentValue)
	}

	cat := d.resolveCatalogFor(ctx, "colab_dep_x", true)
	p, ok := findProvider(cat.providers, "colab_dep_x")
	if !ok || !p.Extra {
		t.Fatalf("extra provider not resolved: %+v", p)
	}
	args := buildArgsWithProviders(dir, "", sessionPrefs{
		Provider: "colab_dep_x", Model: "qwen3-8b", ThoughtLevel: "medium", Mode: ModeFullAuto,
	}, nil, "hi", cat.providers, d.extraCatalogPath())
	joined := strings.Join(args, " ")
	for _, want := range []string{
		`model_provider="colab_dep_x"`,
		`model_providers.colab_dep_x.base_url="` + srv.URL + `/v1"`,
		`model_providers.colab_dep_x.wire_api="responses"`,
		`model_providers.colab_dep_x.requires_openai_auth=false`,
		`model_catalog_json="` + extraCatalog + `"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q:\n%s", want, joined)
		}
	}

	// A regular (config.toml) provider must not carry extra -c overrides.
	baseArgs := buildArgsWithProviders(dir, "", sessionPrefs{
		Provider: "base", Model: "base-model", ThoughtLevel: "medium", Mode: ModeFullAuto,
	}, nil, "hi", cat.providers, d.extraCatalogPath())
	baseJoined := strings.Join(baseArgs, " ")
	if strings.Contains(baseJoined, "requires_openai_auth") || strings.Contains(baseJoined, "model_catalog_json") {
		t.Fatalf("base provider args should not contain extra overrides: %s", baseJoined)
	}
}

func mustConfigOptions(t *testing.T, d *Driver, q driver.ConfigOptionsQuery) []byte {
	t.Helper()
	raw, err := d.ConfigOptionsFor(context.Background(), q)
	if err != nil {
		t.Fatalf("ConfigOptionsFor: %v", err)
	}
	return raw
}

func TestExtraDeploymentReasoningLevelsClamp(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	catalogPath := filepath.Join(dir, "model-catalog.local.json")
	providersPath := filepath.Join(dir, "grock-providers.json")
	extraCatalog := filepath.Join(dir, "grock-deployments-catalog.json")
	if err := os.WriteFile(configPath, []byte("model = \"base-model\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalogPath, []byte(`{"models":[{"slug":"base-model","display_name":"Base","default_reasoning_level":"medium"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(providersPath, []byte(`[{"id":"colab_dep_q4","name":"Colab · Qwen4","base_url":"http://127.0.0.1:18000/v1","wire_api":"responses"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraCatalog, []byte(`{"models":[{"slug":"qwen4-35b-a3b-abliterated","display_name":"Qwen4 35B","description":"deploy","default_reasoning_level":"high","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"xhigh"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Serve /v1/models for the deployment provider so the model is discovered.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen4-35b-a3b-abliterated"}]}`))
	}))
	defer srv.Close()
	if err := os.WriteFile(providersPath, []byte(fmt.Sprintf(`[{"id":"colab_dep_q4","name":"Colab · Qwen4","base_url":"%s/v1","wire_api":"responses"}]`, srv.URL)), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		Bin: "codex", AllowedRoot: dir, CatalogPath: catalogPath, ConfigPath: configPath,
		StatePath:          filepath.Join(dir, "state.json"),
		ExtraProvidersPath: providersPath, ExtraCatalogPath: extraCatalog,
		HTTPClient: srv.Client(), RemoteModelsTTL: 5 * time.Minute,
	})
	ctx := context.Background()

	cat := d.resolveCatalogFor(ctx, "colab_dep_q4", true)
	m, ok := findModelSpec(cat.models, "qwen4-35b-a3b-abliterated")
	if !ok || len(m.Levels) != 3 || m.Default != "high" {
		t.Fatalf("model metadata = %+v ok=%v", m, ok)
	}
	// medium is unsupported by Qwen4 -> clamp to model default (high).
	if got := clampThoughtForModel(cat.models, m.Slug, "medium"); got != "high" {
		t.Fatalf("clamp medium -> %q, want high", got)
	}
	if got := clampThoughtForModel(cat.models, m.Slug, "low"); got != "low" {
		t.Fatalf("clamp low -> %q, want low", got)
	}
	prefs, cat2 := d.normalizePrefs(ctx, sessionPrefs{
		Provider: "colab_dep_q4", Model: "qwen4-35b-a3b-abliterated", ThoughtLevel: "medium",
	})
	if prefs.ThoughtLevel != "high" {
		t.Fatalf("normalized thought = %q, want high", prefs.ThoughtLevel)
	}
	opts := decodeOptions(t, buildConfigOptions(cat2.providers, cat2.models, prefs))
	var vals []string
	for _, o := range opts["thought_level"].Options {
		vals = append(vals, o.Value)
	}
	if slices.Contains(vals, "medium") || len(vals) != 3 {
		t.Fatalf("thought choices = %v, want low/high/xhigh only", vals)
	}
	if opts["thought_level"].CurrentValue != "high" {
		t.Fatalf("thought current = %q, want high", opts["thought_level"].CurrentValue)
	}
}

func TestExtraProviderTokenUsesEnvVar(t *testing.T) {
	p := providerSpec{
		ID: "ext_x", Name: "API X", BaseURL: "http://127.0.0.1:1/v1",
		WireAPI: "responses", BearerToken: "sk-should-not-leak", Extra: true,
	}
	args := extraProviderArgs(p, "")
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "sk-should-not-leak") {
		t.Fatalf("bearer token leaked into argv: %s", joined)
	}
	wantEnv := `model_providers.ext_x.env_key="` + extraProviderEnvVar("ext_x") + `"`
	if !strings.Contains(joined, wantEnv) {
		t.Fatalf("args missing env_key %q: %s", wantEnv, joined)
	}
	if got := extraProviderEnvVar("ext_x"); got != "GROCK_PROVIDER_KEY_EXT_X" {
		t.Fatalf("env var name = %q", got)
	}
}
