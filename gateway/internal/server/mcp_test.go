package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"grock/gateway/internal/driver/chat"
)

func TestMCPServersCRUDAndProbe(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)
	cfgPath := filepath.Join(tmpDir, "mcp_config.json")
	mgr := chat.NewMCPManager(cfgPath, nil)
	t.Cleanup(func() { _ = mgr.Close() })
	srv.mcpMgr = mgr

	// Mock remote Streamable HTTP MCP server
	mcpMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		if req.Method == "initialize" {
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock", "version": "1.0.0"},
			}
		} else {
			result = map[string]any{
				"tools": []map[string]any{{"name": "hello_tool", "description": "Hello"}},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer mcpMock.Close()

	// 1. Validation checks
	cBad1, _, rBad1 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/mcp/servers", map[string]any{
		"name":      "bad name!",
		"transport": "stdio",
		"command":   "python3",
	})
	if cBad1 != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad name, got %d: %s", cBad1, rBad1)
	}
	cBad2, _, rBad2 := doStudioJSON(t, http.MethodPost, ts.URL+"/api/mcp/servers", map[string]any{
		"name":      "bad_http",
		"transport": "http",
		"url":       "ftp://invalid",
	})
	if cBad2 != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid URL, got %d: %s", cBad2, rBad2)
	}

	// 2. Save HTTP server
	cAdd, respAdd, rawAdd := doStudioJSON(t, http.MethodPost, ts.URL+"/api/mcp/servers", map[string]any{
		"name":      "mock-remote",
		"transport": "http",
		"url":       mcpMock.URL,
	})
	if cAdd != http.StatusOK || respAdd["saved"] != "mock-remote" {
		t.Fatalf("POST /api/mcp/servers failed: %d %s", cAdd, rawAdd)
	}

	// 3. Probe tools via GET ?probe=1
	cProbe, respProbe, rawProbe := doStudioJSON(t, http.MethodGet, ts.URL+"/api/mcp/servers?probe=1", nil)
	if cProbe != http.StatusOK {
		t.Fatalf("GET /api/mcp/servers?probe=1 failed: %d %s", cProbe, rawProbe)
	}
	listProbe, _ := respProbe["servers"].([]any)
	if len(listProbe) != 1 {
		t.Fatalf("expected 1 server, got %+v", listProbe)
	}
	srv0 := listProbe[0].(map[string]any)
	if srv0["connected"] != true || int(srv0["toolCount"].(float64)) != 1 {
		t.Fatalf("expected connected=true toolCount=1, got %+v", srv0)
	}

	// 4. Toggle disabled preserving URL
	cTog, respTog, rawTog := doStudioJSON(t, http.MethodPost, ts.URL+"/api/mcp/servers", map[string]any{
		"name":       "mock-remote",
		"disabled":   true,
		"toggleOnly": true,
	})
	if cTog != http.StatusOK {
		t.Fatalf("toggle disabled failed: %d %s", cTog, rawTog)
	}
	togItem := respTog["servers"].([]any)[0].(map[string]any)
	if togItem["enabled"] != false || togItem["url"] != mcpMock.URL {
		t.Fatalf("expected disabled with URL preserved, got %+v", togItem)
	}

	// 5. Delete server
	cDel, respDel, rawDel := doStudioJSON(t, http.MethodDelete, ts.URL+"/api/mcp/servers/mock-remote", nil)
	if cDel != http.StatusOK || respDel["deleted"] != "mock-remote" {
		t.Fatalf("DELETE /api/mcp/servers/mock-remote failed: %d %s", cDel, rawDel)
	}
	if len(respDel["servers"].([]any)) != 0 {
		t.Fatalf("expected 0 servers after delete, got %+v", respDel["servers"])
	}
}
