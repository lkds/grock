package server

import (
	"net/http"
	"regexp"
	"strings"

	"grock/gateway/internal/driver/chat"
)

var validMCPNameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

type saveMCPServerRequest struct {
	Name       string            `json:"name"`
	Transport  string            `json:"transport"` // "stdio" | "http"
	Command    string            `json:"command"`
	Args       []string          `json:"args"`
	ArgsText   string            `json:"argsText"`
	Env        map[string]string `json:"env"`
	Cwd        string            `json:"cwd"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers"`
	Disabled   bool              `json:"disabled"`
	ToggleOnly bool              `json:"toggleOnly"`
}

func (s *Server) handleMCPListServers(w http.ResponseWriter, r *http.Request) {
	if s.mcpMgr == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configPath": "",
			"servers":    []chat.MCPServerStatus{},
		})
		return
	}
	probe := r.URL.Query().Get("probe") == "1" || strings.EqualFold(r.URL.Query().Get("probe"), "true")
	statuses, err := s.mcpMgr.ListServersStatus(r.Context(), probe)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configPath": s.mcpMgr.ConfigPath(),
		"servers":    statuses,
	})
}

func (s *Server) handleMCPSaveServer(w http.ResponseWriter, r *http.Request) {
	if s.mcpMgr == nil || strings.TrimSpace(s.mcpMgr.ConfigPath()) == "" {
		writeError(w, http.StatusServiceUnavailable, "未配置 MCP 配置文件路径")
		return
	}
	var req saveMCPServerRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validMCPNameRe.MatchString(name) {
		writeError(w, http.StatusBadRequest, "MCP 名称仅支持字母、数字、点、下划线和短横线 (1-64 字符)")
		return
	}

	transport := strings.ToLower(strings.TrimSpace(req.Transport))
	urlVal := strings.TrimSpace(req.URL)
	cmdVal := strings.TrimSpace(req.Command)
	if !req.ToggleOnly {
		if transport == "" {
			if urlVal != "" && cmdVal == "" {
				transport = "http"
			} else {
				transport = "stdio"
			}
		}

		switch transport {
		case "http", "streamable_http", "url":
			if !strings.HasPrefix(strings.ToLower(urlVal), "http://") && !strings.HasPrefix(strings.ToLower(urlVal), "https://") {
				writeError(w, http.StatusBadRequest, "HTTP 类型 MCP 必须填写合法的 http:// 或 https:// URL")
				return
			}
		case "stdio":
			if cmdVal == "" {
				writeError(w, http.StatusBadRequest, "Stdio 类型 MCP 必须填写启动命令 (例如 python3 / npx)")
				return
			}
		default:
			writeError(w, http.StatusBadRequest, "不支持的 MCP 传输类型: "+req.Transport)
			return
		}
	}

	var entry chat.MCPServerConfig
	entry.Disabled = req.Disabled
	switch transport {
	case "http", "streamable_http", "url":
		entry.URL = urlVal
		if len(req.Headers) > 0 {
			entry.Headers = req.Headers
		}
	case "stdio":
		entry.Command = cmdVal
		args := append([]string(nil), req.Args...)
		if len(args) == 0 && strings.TrimSpace(req.ArgsText) != "" {
			args = strings.Fields(req.ArgsText)
		}
		if len(args) > 0 {
			entry.Args = args
		}
		if len(req.Env) > 0 {
			entry.Env = req.Env
		}
		if strings.TrimSpace(req.Cwd) != "" {
			entry.Cwd = strings.TrimSpace(req.Cwd)
		}
	}

	cfg, err := chat.LoadMCPConfig(s.mcpMgr.ConfigPath())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.ToggleOnly {
		existing, ok := cfg.MCPServers[name]
		if !ok {
			writeError(w, http.StatusNotFound, "未找到 MCP 服务: "+name)
			return
		}
		existing.Disabled = req.Disabled
		cfg.MCPServers[name] = existing
	} else {
		cfg.MCPServers[name] = entry
	}
	if err := chat.SaveMCPConfig(s.mcpMgr.ConfigPath(), cfg); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.mcpMgr.ReloadIfChanged(true); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	statuses, _ := s.mcpMgr.ListServersStatus(r.Context(), false)
	writeJSON(w, http.StatusOK, map[string]any{
		"saved":      name,
		"configPath": s.mcpMgr.ConfigPath(),
		"servers":    statuses,
	})
}

func (s *Server) handleMCPDeleteServer(w http.ResponseWriter, r *http.Request) {
	if s.mcpMgr == nil || strings.TrimSpace(s.mcpMgr.ConfigPath()) == "" {
		writeError(w, http.StatusServiceUnavailable, "未配置 MCP 配置文件路径")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "MCP 名称不能为空")
		return
	}
	cfg, err := chat.LoadMCPConfig(s.mcpMgr.ConfigPath())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := cfg.MCPServers[name]; !ok {
		writeError(w, http.StatusNotFound, "未找到 MCP 服务: "+name)
		return
	}
	delete(cfg.MCPServers, name)
	if err := chat.SaveMCPConfig(s.mcpMgr.ConfigPath(), cfg); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.mcpMgr.ReloadIfChanged(true)
	statuses, _ := s.mcpMgr.ListServersStatus(r.Context(), false)
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    name,
		"configPath": s.mcpMgr.ConfigPath(),
		"servers":    statuses,
	})
}
