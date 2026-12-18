package chat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mcpProtocolVersion   = "2024-11-05"
	mcpCallTimeout       = 11 * time.Minute
	mcpProbeTimeout      = 12 * time.Second
	maxMCPImagesPerCall  = 4
	maxMCPImageBase64Len = 8 << 20
)

// MCPServerConfig represents one server entry in mcp_config.json.
type MCPServerConfig struct {
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	URL       string            `json:"url,omitempty"`
	ServerURL string            `json:"serverUrl,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
}

// EndpointURL returns the remote Streamable HTTP URL if configured.
func (c MCPServerConfig) EndpointURL() string {
	if u := strings.TrimSpace(c.URL); u != "" {
		return u
	}
	return strings.TrimSpace(c.ServerURL)
}

// Transport returns "http" when EndpointURL is set, otherwise "stdio".
func (c MCPServerConfig) Transport() string {
	if c.EndpointURL() != "" {
		return "http"
	}
	return "stdio"
}

// MCPConfigFile is the standard Antigravity/Claude-style mcp_config.json schema.
type MCPConfigFile struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

// MCPToolSummary describes one tool exposed by an MCP server for UI/API inspection.
type MCPToolSummary struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MCPServerStatus reports runtime/config status for one configured MCP server.
type MCPServerStatus struct {
	Name      string           `json:"name"`
	Transport string           `json:"transport"`
	Command   string           `json:"command,omitempty"`
	Args      []string         `json:"args,omitempty"`
	URL       string           `json:"url,omitempty"`
	Enabled   bool             `json:"enabled"`
	Connected bool             `json:"connected"`
	ToolCount int              `json:"toolCount"`
	Tools     []MCPToolSummary `json:"tools"`
	Error     string           `json:"error,omitempty"`
}

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

type openAIToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type openAITool struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type mcpToolBinding struct {
	Server      string
	ToolName    string
	FunctionID  string
	Description string
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *jsonRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message)
}

// LoadMCPConfig reads mcp_config.json, returning an empty config if missing or blank.
func LoadMCPConfig(path string) (MCPConfigFile, error) {
	cfg := MCPConfigFile{MCPServers: make(map[string]MCPServerConfig)}
	p := strings.TrimSpace(path)
	if p == "" {
		return cfg, nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse mcp config %s: %w", p, err)
	}
	if cfg.MCPServers == nil {
		cfg.MCPServers = make(map[string]MCPServerConfig)
	}
	return cfg, nil
}

// SaveMCPConfig atomically writes mcp_config.json to disk.
func SaveMCPConfig(path string, cfg MCPConfigFile) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return errors.New("mcp config path is empty")
	}
	if cfg.MCPServers == nil {
		cfg.MCPServers = make(map[string]MCPServerConfig)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

type mcpToolImage struct {
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

type mcpToolCallOutput struct {
	Text    string
	Images  []mcpToolImage
	IsError bool
}

type mcpTransport interface {
	ensureTools(ctx context.Context, forceRefresh bool) ([]mcpToolDef, error)
	callTool(ctx context.Context, name string, args map[string]any) (mcpToolCallOutput, error)
	snapshot() (connected bool, tools []mcpToolDef, lastErr string)
	close() error
}

// stdioMCPClient manages one persistent newline-delimited JSON-RPC stdio subprocess.
type stdioMCPClient struct {
	name   string
	cfg    MCPServerConfig
	logger *log.Logger

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	doneCh  chan struct{}
	nextID  atomic.Int64
	pending map[int64]chan rpcResult

	connected bool
	tools     []mcpToolDef
	lastErr   string
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

func newStdioMCPClient(name string, cfg MCPServerConfig, logger *log.Logger) *stdioMCPClient {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &stdioMCPClient{
		name:    name,
		cfg:     cfg,
		logger:  logger,
		pending: make(map[int64]chan rpcResult),
	}
}

func (c *stdioMCPClient) snapshot() (bool, []mcpToolDef, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]mcpToolDef, len(c.tools))
	copy(cp, c.tools)
	return c.connected && c.cmd != nil && c.doneCh != nil && !isClosed(c.doneCh), cp, c.lastErr
}

func isClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (c *stdioMCPClient) ensureConnected(ctx context.Context) error {
	c.mu.Lock()
	if c.connected && c.cmd != nil && !isClosed(c.doneCh) {
		c.mu.Unlock()
		return nil
	}
	c.closeLocked()

	cmdName := strings.TrimSpace(c.cfg.Command)
	if cmdName == "" {
		c.lastErr = "command is empty"
		c.mu.Unlock()
		return errors.New("mcp stdio command is empty")
	}
	cmd := exec.Command(cmdName, c.cfg.Args...)
	if strings.TrimSpace(c.cfg.Cwd) != "" {
		cmd.Dir = strings.TrimSpace(c.cfg.Cwd)
	}
	if len(c.cfg.Env) > 0 {
		env := append([]string(nil), os.Environ()...)
		for k, v := range c.cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		c.lastErr = err.Error()
		c.mu.Unlock()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c.lastErr = err.Error()
		_ = stdin.Close()
		c.mu.Unlock()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		c.lastErr = err.Error()
		_ = stdin.Close()
		_ = stdout.Close()
		c.mu.Unlock()
		return err
	}
	if err := cmd.Start(); err != nil {
		c.lastErr = err.Error()
		c.mu.Unlock()
		return fmt.Errorf("start mcp server %s: %w", c.name, err)
	}

	doneCh := make(chan struct{})
	c.cmd = cmd
	c.stdin = stdin
	c.doneCh = doneCh
	c.pending = make(map[int64]chan rpcResult)
	c.mu.Unlock()

	go c.drainStderr(stderr)
	go c.readLoop(cmd, stdout, doneCh)

	if _, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "grock-chat", "version": "1.0.0"},
	}); err != nil {
		c.mu.Lock()
		c.lastErr = err.Error()
		c.closeLocked()
		c.mu.Unlock()
		return err
	}
	_ = c.notify("notifications/initialized", map[string]any{})

	c.mu.Lock()
	c.connected = true
	c.lastErr = ""
	c.mu.Unlock()
	return nil
}

func (c *stdioMCPClient) drainStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16<<10), 256<<10)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			c.logger.Printf("[mcp:%s] %s", c.name, line)
		}
	}
}

func (c *stdioMCPClient) readLoop(cmd *exec.Cmd, stdout io.Reader, doneCh chan struct{}) {
	defer close(doneCh)
	defer func() {
		_ = cmd.Wait()
		c.mu.Lock()
		for id, ch := range c.pending {
			delete(c.pending, id)
			ch <- rpcResult{err: errors.New("mcp server exited")}
		}
		if c.cmd == cmd {
			c.connected = false
		}
		c.mu.Unlock()
	}()

	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var resp jsonRPCResponse
				if json.Unmarshal(trimmed, &resp) == nil && len(resp.ID) > 0 {
					var idVal int64
					if json.Unmarshal(resp.ID, &idVal) == nil {
						c.mu.Lock()
						ch := c.pending[idVal]
						if ch != nil {
							delete(c.pending, idVal)
						}
						c.mu.Unlock()
						if ch != nil {
							if resp.Error != nil {
								ch <- rpcResult{err: resp.Error}
							} else {
								ch <- rpcResult{result: resp.Result}
							}
						}
					}
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				c.mu.Lock()
				if c.cmd == cmd && c.lastErr == "" {
					c.lastErr = err.Error()
				}
				c.mu.Unlock()
			}
			return
		}
	}
}

func (c *stdioMCPClient) notify(method string, params any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stdin == nil || isClosed(c.doneCh) {
		return errors.New("mcp stdio pipe closed")
	}
	_, err = c.stdin.Write(raw)
	return err
}

func (c *stdioMCPClient) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcResult, 1)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')

	c.mu.Lock()
	if c.stdin == nil || isClosed(c.doneCh) {
		c.mu.Unlock()
		return nil, errors.New("mcp stdio transport not running")
	}
	c.pending[id] = ch
	_, werr := c.stdin.Write(raw)
	doneCh := c.doneCh
	c.mu.Unlock()

	if werr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, werr
	}

	select {
	case res := <-ch:
		return res.result, res.err
	case <-doneCh:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, errors.New("mcp stdio server closed unexpectedly")
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *stdioMCPClient) ensureTools(ctx context.Context, forceRefresh bool) ([]mcpToolDef, error) {
	c.mu.Lock()
	if !forceRefresh && c.connected && len(c.tools) > 0 && !isClosed(c.doneCh) {
		cp := make([]mcpToolDef, len(c.tools))
		copy(cp, c.tools)
		c.mu.Unlock()
		return cp, nil
	}
	c.mu.Unlock()

	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	raw, err := c.rpc(ctx, "tools/list", map[string]any{})
	if err != nil {
		// Retry once on broken subprocess
		_ = c.close()
		if err2 := c.ensureConnected(ctx); err2 != nil {
			return nil, err2
		}
		raw, err = c.rpc(ctx, "tools/list", map[string]any{})
		if err != nil {
			c.mu.Lock()
			c.lastErr = err.Error()
			c.mu.Unlock()
			return nil, err
		}
	}
	var parsed struct {
		Tools []mcpToolDef `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.tools = parsed.Tools
	c.lastErr = ""
	cp := make([]mcpToolDef, len(c.tools))
	copy(cp, c.tools)
	c.mu.Unlock()
	return cp, nil
}

func (c *stdioMCPClient) callTool(ctx context.Context, name string, args map[string]any) (mcpToolCallOutput, error) {
	if err := c.ensureConnected(ctx); err != nil {
		return mcpToolCallOutput{}, err
	}
	params := map[string]any{
		"name":      name,
		"arguments": args,
	}
	raw, err := c.rpc(ctx, "tools/call", params)
	if err != nil {
		if ctx.Err() != nil {
			return mcpToolCallOutput{}, ctx.Err()
		}
		// One reconnect attempt if pipe closed cleanly
		if strings.Contains(err.Error(), "closed") || strings.Contains(err.Error(), "exited") || strings.Contains(err.Error(), "broken pipe") {
			_ = c.close()
			if err2 := c.ensureConnected(ctx); err2 == nil {
				raw, err = c.rpc(ctx, "tools/call", params)
			}
		}
	}
	if err != nil {
		return mcpToolCallOutput{}, err
	}
	return extractMCPToolResult(raw)
}

func (c *stdioMCPClient) closeLocked() {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	cmd := c.cmd
	doneCh := c.doneCh
	c.cmd = nil
	c.doneCh = nil
	c.connected = false
	for id, ch := range c.pending {
		delete(c.pending, id)
		ch <- rpcResult{err: errors.New("mcp client closed")}
	}
	if cmd != nil && cmd.Process != nil && !isClosed(doneCh) {
		go func(p *os.Process, done chan struct{}) {
			timer := time.NewTimer(350 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				_ = p.Kill()
			}
		}(cmd.Process, doneCh)
	}
}

func (c *stdioMCPClient) close() error {
	c.mu.Lock()
	doneCh := c.doneCh
	c.closeLocked()
	c.mu.Unlock()
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(600 * time.Millisecond):
		}
	}
	return nil
}

// httpMCPClient speaks Streamable HTTP MCP (JSON or SSE responses).
type httpMCPClient struct {
	name       string
	cfg        MCPServerConfig
	httpClient *http.Client

	mu          sync.Mutex
	sessionID   string
	initialized bool
	tools       []mcpToolDef
	lastErr     string
	nextID      atomic.Int64
}

func newHTTPMCPClient(name string, cfg MCPServerConfig, client *http.Client) *httpMCPClient {
	if client == nil {
		client = &http.Client{Timeout: mcpCallTimeout}
	}
	return &httpMCPClient{
		name:       name,
		cfg:        cfg,
		httpClient: client,
	}
}

func (c *httpMCPClient) snapshot() (bool, []mcpToolDef, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]mcpToolDef, len(c.tools))
	copy(cp, c.tools)
	return c.initialized, cp, c.lastErr
}

func (c *httpMCPClient) close() error {
	c.mu.Lock()
	c.initialized = false
	c.sessionID = ""
	c.mu.Unlock()
	return nil
}

func (c *httpMCPClient) postRPC(ctx context.Context, method string, params any, isNotification bool) (json.RawMessage, error) {
	urlStr := c.cfg.EndpointURL()
	if urlStr == "" {
		return nil, errors.New("mcp http url is empty")
	}
	id := c.nextID.Add(1)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if !isNotification {
		payload["id"] = id
	}
	if params != nil {
		payload["params"] = params
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if newSid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSid != "" {
		c.mu.Lock()
		c.sessionID = newSid
		c.mu.Unlock()
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("mcp http %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	if isNotification || len(bytes.TrimSpace(bodyBytes)) == 0 {
		return nil, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") || bytes.HasPrefix(bytes.TrimSpace(bodyBytes), []byte("data:")) || bytes.HasPrefix(bytes.TrimSpace(bodyBytes), []byte("event:")) {
		sc := bufio.NewScanner(bytes.NewReader(bodyBytes))
		var lastData []byte
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			d := bytes.TrimSpace([]byte(strings.TrimPrefix(line, "data:")))
			if len(d) == 0 {
				continue
			}
			lastData = d
			var rpc jsonRPCResponse
			if json.Unmarshal(d, &rpc) == nil && len(rpc.ID) > 0 {
				var gotID int64
				if json.Unmarshal(rpc.ID, &gotID) == nil && gotID == id {
					if rpc.Error != nil {
						return nil, rpc.Error
					}
					return rpc.Result, nil
				}
			}
		}
		if len(lastData) > 0 {
			var rpc jsonRPCResponse
			if err := json.Unmarshal(lastData, &rpc); err == nil {
				if rpc.Error != nil {
					return nil, rpc.Error
				}
				return rpc.Result, nil
			}
		}
		return nil, errors.New("empty SSE response from mcp server")
	}

	var rpc jsonRPCResponse
	if err := json.Unmarshal(bodyBytes, &rpc); err != nil {
		return nil, fmt.Errorf("decode mcp http json: %w", err)
	}
	if rpc.Error != nil {
		return nil, rpc.Error
	}
	return rpc.Result, nil
}

func (c *httpMCPClient) ensureInitialized(ctx context.Context) error {
	c.mu.Lock()
	done := c.initialized
	c.mu.Unlock()
	if done {
		return nil
	}
	if _, err := c.postRPC(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "grock-chat", "version": "1.0.0"},
	}, false); err != nil {
		c.mu.Lock()
		c.lastErr = err.Error()
		c.mu.Unlock()
		return err
	}
	_, _ = c.postRPC(ctx, "notifications/initialized", map[string]any{}, true)
	c.mu.Lock()
	c.initialized = true
	c.lastErr = ""
	c.mu.Unlock()
	return nil
}

func (c *httpMCPClient) ensureTools(ctx context.Context, forceRefresh bool) ([]mcpToolDef, error) {
	c.mu.Lock()
	if !forceRefresh && c.initialized && len(c.tools) > 0 {
		cp := make([]mcpToolDef, len(c.tools))
		copy(cp, c.tools)
		c.mu.Unlock()
		return cp, nil
	}
	c.mu.Unlock()

	if err := c.ensureInitialized(ctx); err != nil {
		return nil, err
	}
	raw, err := c.postRPC(ctx, "tools/list", map[string]any{}, false)
	if err != nil {
		c.mu.Lock()
		c.lastErr = err.Error()
		c.mu.Unlock()
		return nil, err
	}
	var parsed struct {
		Tools []mcpToolDef `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.tools = parsed.Tools
	c.lastErr = ""
	cp := make([]mcpToolDef, len(c.tools))
	copy(cp, c.tools)
	c.mu.Unlock()
	return cp, nil
}

func (c *httpMCPClient) callTool(ctx context.Context, name string, args map[string]any) (mcpToolCallOutput, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return mcpToolCallOutput{}, err
	}
	params := map[string]any{"name": name, "arguments": args}
	raw, err := c.postRPC(ctx, "tools/call", params, false)
	if err != nil && strings.Contains(err.Error(), "mcp http 404") {
		c.mu.Lock()
		c.initialized = false
		c.sessionID = ""
		c.mu.Unlock()
		if err2 := c.ensureInitialized(ctx); err2 == nil {
			raw, err = c.postRPC(ctx, "tools/call", params, false)
		}
	}
	if err != nil {
		return mcpToolCallOutput{}, err
	}
	return extractMCPToolResult(raw)
}

func extractMCPToolResult(raw json.RawMessage) (mcpToolCallOutput, error) {
	var res struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return mcpToolCallOutput{Text: string(raw)}, nil
	}
	if len(res.Content) == 0 {
		if len(bytes.TrimSpace(raw)) == 0 {
			return mcpToolCallOutput{Text: "{}", IsError: res.IsError}, nil
		}
		return mcpToolCallOutput{Text: string(raw), IsError: res.IsError}, nil
	}
	parts := make([]string, 0, len(res.Content))
	var images []mcpToolImage
	for _, item := range res.Content {
		t := strings.ToLower(strings.TrimSpace(item.Type))
		if t == "image" {
			data := strings.TrimSpace(item.Data)
			if data != "" && len(images) < maxMCPImagesPerCall && len(data) <= maxMCPImageBase64Len {
				mime := strings.TrimSpace(item.MimeType)
				if mime == "" {
					mime = "image/jpeg"
				}
				images = append(images, mcpToolImage{Data: data, MimeType: mime})
			}
			continue
		}
		if item.Text != "" {
			parts = append(parts, item.Text)
		} else {
			b, _ := json.Marshal(item)
			parts = append(parts, string(b))
		}
	}
	if len(parts) == 0 && len(images) > 0 {
		parts = append(parts, fmt.Sprintf(`{"ok": true, "imagesReturned": %d}`, len(images)))
	}
	return mcpToolCallOutput{
		Text:    strings.Join(parts, "\n"),
		Images:  images,
		IsError: res.IsError,
	}, nil
}

type managedMCPServer struct {
	name      string
	cfg       MCPServerConfig
	sig       string
	transport mcpTransport
}

// MCPManager manages configured MCP servers with hot reload on mcp_config.json changes.
type MCPManager struct {
	configPath string
	logger     *log.Logger
	httpClient *http.Client

	mu      sync.Mutex
	modTime time.Time
	size    int64
	loaded  bool
	servers map[string]*managedMCPServer
}

// NewMCPManager creates a manager bound to configPath (typically ~/.gemini/config/mcp_config.json).
func NewMCPManager(configPath string, logger *log.Logger) *MCPManager {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &MCPManager{
		configPath: strings.TrimSpace(configPath),
		logger:     logger,
		servers:    make(map[string]*managedMCPServer),
	}
}

// ConfigPath returns the bound mcp_config.json path.
func (m *MCPManager) ConfigPath() string {
	return m.configPath
}

// Close shuts down all live MCP clients and subprocesses.
func (m *MCPManager) Close() error {
	m.mu.Lock()
	toClose := make([]mcpTransport, 0, len(m.servers))
	for _, s := range m.servers {
		if s.transport != nil {
			toClose = append(toClose, s.transport)
		}
	}
	m.servers = make(map[string]*managedMCPServer)
	m.loaded = false
	m.mu.Unlock()
	for _, tr := range toClose {
		_ = tr.close()
	}
	return nil
}

// ReloadIfChanged stats configPath and refreshes changed/removed/added MCP servers.
func (m *MCPManager) ReloadIfChanged(force bool) error {
	if m.configPath == "" {
		return nil
	}
	info, err := os.Stat(m.configPath)
	var modTime time.Time
	var size int64
	if err == nil {
		modTime = info.ModTime()
		size = info.Size()
	}

	m.mu.Lock()
	if !force && m.loaded && err == nil && modTime.Equal(m.modTime) && size == m.size {
		m.mu.Unlock()
		return nil
	}
	if !force && m.loaded && os.IsNotExist(err) && len(m.servers) == 0 {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	cfg, loadErr := LoadMCPConfig(m.configPath)
	if loadErr != nil {
		return loadErr
	}

	var toClose []mcpTransport
	m.mu.Lock()
	next := make(map[string]*managedMCPServer, len(cfg.MCPServers))
	for name, scfg := range cfg.MCPServers {
		sigBytes, _ := json.Marshal(scfg)
		sig := string(sigBytes)
		if prev, ok := m.servers[name]; ok && prev.sig == sig {
			next[name] = prev
			continue
		} else if ok && prev.transport != nil {
			toClose = append(toClose, prev.transport)
		}
		var tr mcpTransport
		if !scfg.Disabled {
			if scfg.Transport() == "http" {
				tr = newHTTPMCPClient(name, scfg, m.httpClient)
			} else {
				tr = newStdioMCPClient(name, scfg, m.logger)
			}
		}
		next[name] = &managedMCPServer{
			name:      name,
			cfg:       scfg,
			sig:       sig,
			transport: tr,
		}
	}
	for name, prev := range m.servers {
		if _, keep := next[name]; !keep && prev.transport != nil {
			toClose = append(toClose, prev.transport)
		}
	}
	m.servers = next
	m.modTime = modTime
	m.size = size
	m.loaded = true
	m.mu.Unlock()

	for _, tr := range toClose {
		_ = tr.close()
	}
	return nil
}

// ServerNames returns sorted enabled MCP server names.
func (m *MCPManager) ServerNames() []string {
	_ = m.ReloadIfChanged(false)
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.servers))
	for name, s := range m.servers {
		if !s.cfg.Disabled && s.transport != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (m *MCPManager) snapshotServers(mode string) []*managedMCPServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	targetServer := ""
	if strings.HasPrefix(mode, "server:") {
		targetServer = strings.TrimPrefix(mode, "server:")
	}
	names := make([]string, 0, len(m.servers))
	for name := range m.servers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*managedMCPServer, 0, len(names))
	for _, name := range names {
		s := m.servers[name]
		if s.cfg.Disabled || s.transport == nil {
			continue
		}
		if targetServer != "" && name != targetServer {
			continue
		}
		out = append(out, s)
	}
	return out
}

func sanitizeOpenAIToolName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), "_")
	if s == "" {
		s = "mcp_tool"
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

func normalizeToolParameters(schema map[string]any) map[string]any {
	out := make(map[string]any)
	for k, v := range schema {
		out[k] = v
	}
	if _, ok := out["type"]; !ok {
		out["type"] = "object"
	}
	if _, ok := out["properties"]; !ok {
		out["properties"] = map[string]any{}
	}
	return out
}

// OpenAITools connects to matching active MCP servers and converts their tools to OpenAI format.
func (m *MCPManager) OpenAITools(ctx context.Context, mode string) ([]openAITool, map[string]mcpToolBinding) {
	cleanMode := strings.TrimSpace(strings.ToLower(mode))
	if cleanMode == MCPOff || cleanMode == "none" {
		return nil, nil
	}
	if err := m.ReloadIfChanged(false); err != nil {
		m.logger.Printf("mcp: reload config error: %v", err)
	}
	targets := m.snapshotServers(strings.TrimSpace(mode))
	if len(targets) == 0 {
		return nil, nil
	}

	type serverTools struct {
		server string
		tools  []mcpToolDef
	}
	var all []serverTools
	baseCounts := make(map[string]int)

	for _, srv := range targets {
		probeCtx, cancel := context.WithTimeout(ctx, mcpProbeTimeout)
		tools, err := srv.transport.ensureTools(probeCtx, false)
		cancel()
		if err != nil {
			m.logger.Printf("mcp: connect/list server %s failed: %v", srv.name, err)
			continue
		}
		all = append(all, serverTools{server: srv.name, tools: tools})
		for _, t := range tools {
			baseCounts[sanitizeOpenAIToolName(t.Name)]++
		}
	}

	oaTools := make([]openAITool, 0)
	bindings := make(map[string]mcpToolBinding)
	for _, st := range all {
		for _, t := range st.tools {
			fnName := sanitizeOpenAIToolName(t.Name)
			if baseCounts[fnName] > 1 {
				fnName = sanitizeOpenAIToolName(st.server + "__" + t.Name)
			}
			if _, exists := bindings[fnName]; exists {
				base := fnName
				for i := 2; ; i++ {
					cand := fmt.Sprintf("%s_%d", base, i)
					if len(cand) > 64 {
						cand = base[:64-len(fmt.Sprintf("_%d", i))] + fmt.Sprintf("_%d", i)
					}
					if _, dup := bindings[cand]; !dup {
						fnName = cand
						break
					}
				}
			}
			desc := strings.TrimSpace(t.Description)
			if desc != "" {
				desc = fmt.Sprintf("[%s] %s", st.server, desc)
			} else {
				desc = fmt.Sprintf("[%s] %s", st.server, t.Name)
			}
			oaTools = append(oaTools, openAITool{
				Type: "function",
				Function: openAIToolFunction{
					Name:        fnName,
					Description: desc,
					Parameters:  normalizeToolParameters(t.InputSchema),
				},
			})
			bindings[fnName] = mcpToolBinding{
				Server:      st.server,
				ToolName:    t.Name,
				FunctionID:  fnName,
				Description: desc,
			}
		}
	}
	return oaTools, bindings
}

// CallTool invokes the bound MCP server's tool with JSON arguments.
func (m *MCPManager) CallTool(ctx context.Context, binding mcpToolBinding, argsJSON string) (mcpToolCallOutput, error) {
	args := make(map[string]any)
	trimmed := strings.TrimSpace(argsJSON)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return mcpToolCallOutput{
				Text:    fmt.Sprintf(`{"error": "invalid tool arguments JSON: %s"}`, err.Error()),
				IsError: true,
			}, nil
		}
	}
	m.mu.Lock()
	srv := m.servers[binding.Server]
	m.mu.Unlock()
	if srv == nil || srv.transport == nil || srv.cfg.Disabled {
		return mcpToolCallOutput{
			Text:    fmt.Sprintf(`{"error": "mcp server %s is unavailable or disabled"}`, binding.Server),
			IsError: true,
		}, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	out, err := srv.transport.callTool(callCtx, binding.ToolName, args)
	if err != nil {
		if out.Text == "" {
			out.Text = fmt.Sprintf(`{"error": %q}`, err.Error())
		}
		out.IsError = true
		return out, err
	}
	return out, nil
}

// ListServersStatus returns status of all configured MCP servers; when probe is true, connects to list live tools.
func (m *MCPManager) ListServersStatus(ctx context.Context, probe bool) ([]MCPServerStatus, error) {
	if err := m.ReloadIfChanged(false); err != nil {
		return nil, err
	}
	m.mu.Lock()
	names := make([]string, 0, len(m.servers))
	entries := make(map[string]*managedMCPServer, len(m.servers))
	for k, v := range m.servers {
		names = append(names, k)
		entries[k] = v
	}
	m.mu.Unlock()
	sort.Strings(names)

	statuses := make([]MCPServerStatus, 0, len(names))
	for _, name := range names {
		s := entries[name]
		item := MCPServerStatus{
			Name:      name,
			Transport: s.cfg.Transport(),
			Command:   s.cfg.Command,
			Args:      append([]string(nil), s.cfg.Args...),
			URL:       s.cfg.EndpointURL(),
			Enabled:   !s.cfg.Disabled,
			Tools:     []MCPToolSummary{},
		}
		if s.transport != nil && !s.cfg.Disabled {
			var tools []mcpToolDef
			var conn bool
			var errStr string
			if probe {
				probeCtx, cancel := context.WithTimeout(ctx, mcpProbeTimeout)
				got, err := s.transport.ensureTools(probeCtx, true)
				cancel()
				if err != nil {
					errStr = err.Error()
				} else {
					conn = true
					tools = got
				}
			} else {
				conn, tools, errStr = s.transport.snapshot()
			}
			item.Connected = conn
			item.Error = errStr
			item.ToolCount = len(tools)
			for _, t := range tools {
				item.Tools = append(item.Tools, MCPToolSummary{
					Name:        t.Name,
					Description: t.Description,
				})
			}
		}
		statuses = append(statuses, item)
	}
	return statuses, nil
}
