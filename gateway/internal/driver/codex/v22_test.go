package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDefaultConfigOptionsRereadsCatalog(t *testing.T) {
	dir := t.TempDir()
	catalog := filepath.Join(dir, "model-catalog.local.json")
	configPath := filepath.Join(dir, "config.toml")
	writeCatalog := func(slug, name string) {
		data := `{"models":[{"slug":"` + slug + `","display_name":"` + name + `","default_reasoning_level":"medium"}]}`
		if err := os.WriteFile(catalog, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCatalog("alpha-model", "Alpha")
	d := New(Config{Bin: "codex", CatalogPath: catalog, ConfigPath: configPath, StatePath: filepath.Join(dir, "state.json")})
	ctx := context.Background()
	raw, err := d.DefaultConfigOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "alpha-model") {
		t.Fatalf("first configOptions = %s", raw)
	}
	writeCatalog("beta-model", "Beta")
	raw, err = d.DefaultConfigOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "beta-model") || strings.Contains(string(raw), "alpha-model") {
		t.Fatalf("configOptions did not refresh: %s", raw)
	}
}

func TestToolPayloadTruncatesAggregatedOutput(t *testing.T) {
	huge := strings.Repeat("a", 40000)
	raw := toolPayload(codexItem{
		ID:               "item_1",
		Type:             "command_execution",
		Command:          "cat big.txt",
		AggregatedOutput: huge,
		Status:           "completed",
	}, "item.completed")
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	out, _ := obj["rawOutput"].(string)
	if len(out) >= len(huge) {
		t.Fatalf("rawOutput not truncated: %d", len(out))
	}
	if !strings.Contains(out, "内容已截断") || !utf8.ValidString(out) {
		t.Fatalf("bad truncated output: %q", out[:min(len(out), 200)])
	}
	if obj["toolCallId"] != "item_1" || obj["status"] != "completed" {
		t.Fatalf("core fields changed: %+v", obj)
	}
	// args embeds the same item, but must contain the already-truncated copy.
	argsRaw, _ := json.Marshal(obj["args"])
	if len(argsRaw) > 4*maxToolOutputBytes {
		t.Fatalf("args not truncated: %d bytes", len(argsRaw))
	}
}
