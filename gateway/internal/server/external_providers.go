package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ExternalProvider is a user-configured third-party OpenAI-compatible API
// service (DeepSeek, OpenRouter, a self-hosted gateway, ...). It can be used
// directly in CHAT mode and optionally exposed to Codex as a provider.
type ExternalProvider struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	BaseURL     string   `json:"baseUrl"`
	APIKey      string   `json:"-"`
	HasAPIKey   bool     `json:"hasApiKey"`
	APIKeyHint  string   `json:"apiKeyHint,omitempty"`
	ModelID     string   `json:"modelId"`
	Models      []string `json:"models,omitempty"`
	ContextLen  int      `json:"contextLen,omitempty"`
	ForCodex    bool     `json:"forCodex,omitempty"`
	ImageDetail string   `json:"imageDetail,omitempty"`
	CreatedAt   string   `json:"createdAt"`
	UpdatedAt   string   `json:"updatedAt"`
}

// normalizeImageDetail restricts the OpenAI image detail hint to the standard
// values. Empty means "let the provider decide (auto)".
func normalizeImageDetail(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "auto", "low", "high", "original":
		return v, nil
	default:
		return "", &studioBadRequestError{Msg: "imageDetail 仅支持 auto / low / high / original"}
	}
}

func (p *ExternalProvider) redact() {
	if p == nil {
		return
	}
	key := strings.TrimSpace(p.APIKey)
	p.HasAPIKey = key != ""
	if len(key) > 4 {
		p.APIKeyHint = "••••" + key[len(key)-4:]
	} else if key != "" {
		p.APIKeyHint = "••••"
	}
	p.APIKey = ""
}

func normalizeProviderBaseURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", &studioBadRequestError{Msg: "Base URL 不能为空"}
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", &studioBadRequestError{Msg: "Base URL 需为 http(s):// 开头的完整地址，例如 https://api.deepseek.com/v1"}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "" {
		// Bare host like https://api.deepseek.com -> default to /v1.
		u.Path = "/v1"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

func (s *studioStore) CreateExternalProvider(ctx context.Context, p ExternalProvider) error {
	if p.ID == "" {
		return fmt.Errorf("external provider: id required")
	}
	now := studioNowISO()
	if p.CreatedAt == "" {
		p.CreatedAt = now
	}
	if p.UpdatedAt == "" {
		p.UpdatedAt = now
	}
	modelsJSON, _ := json.Marshal(p.Models)
	if len(p.Models) == 0 {
		modelsJSON = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO external_providers
		(id, name, base_url, api_key, model_id, models_json, context_len, for_codex, image_detail, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.BaseURL, p.APIKey, p.ModelID, string(modelsJSON), p.ContextLen, boolToInt(p.ForCodex), p.ImageDetail, p.CreatedAt, p.UpdatedAt)
	if err != nil {
		return fmt.Errorf("external provider: create: %w", err)
	}
	return nil
}

func (s *studioStore) UpdateExternalProvider(ctx context.Context, p ExternalProvider) error {
	p.UpdatedAt = studioNowISO()
	modelsJSON, _ := json.Marshal(p.Models)
	if len(p.Models) == 0 {
		modelsJSON = []byte("[]")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE external_providers SET
		name = ?, base_url = ?, api_key = ?, model_id = ?, models_json = ?, context_len = ?, for_codex = ?, image_detail = ?, updated_at = ?
		WHERE id = ?`,
		p.Name, p.BaseURL, p.APIKey, p.ModelID, string(modelsJSON), p.ContextLen, boolToInt(p.ForCodex), p.ImageDetail, p.UpdatedAt, p.ID)
	if err != nil {
		return fmt.Errorf("external provider: update: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errStudioNotFound
	}
	return nil
}

func (s *studioStore) DeleteExternalProvider(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM external_providers WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("external provider: delete: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errStudioNotFound
	}
	return nil
}

func (s *studioStore) GetExternalProvider(ctx context.Context, id string) (ExternalProvider, error) {
	p, err := scanExternalProvider(s.db.QueryRowContext(ctx, `SELECT
		id, name, base_url, api_key, model_id, models_json, context_len, for_codex, image_detail, created_at, updated_at
		FROM external_providers WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ExternalProvider{}, errStudioNotFound
		}
		return ExternalProvider{}, fmt.Errorf("external provider: get: %w", err)
	}
	return p, nil
}

func (s *studioStore) ListExternalProviders(ctx context.Context) ([]ExternalProvider, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, base_url, api_key, model_id, models_json, context_len, for_codex, image_detail, created_at, updated_at
		FROM external_providers ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("external provider: list: %w", err)
	}
	defer rows.Close()
	out := make([]ExternalProvider, 0)
	for rows.Next() {
		p, err := scanExternalProvider(rows)
		if err != nil {
			return nil, fmt.Errorf("external provider: scan: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanExternalProvider(scanner interface{ Scan(...any) error }) (ExternalProvider, error) {
	var p ExternalProvider
	var modelsJSON string
	var forCodex int
	if err := scanner.Scan(&p.ID, &p.Name, &p.BaseURL, &p.APIKey, &p.ModelID, &modelsJSON, &p.ContextLen, &forCodex, &p.ImageDetail, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return ExternalProvider{}, err
	}
	p.ForCodex = forCodex != 0
	if strings.TrimSpace(modelsJSON) != "" {
		_ = json.Unmarshal([]byte(modelsJSON), &p.Models)
	}
	return p, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- HTTP handlers --------------------------------------------------------

type externalProviderRequest struct {
	Name        string  `json:"name"`
	BaseURL     string  `json:"baseUrl"`
	APIKey      string  `json:"apiKey"`
	ModelID     string  `json:"modelId"`
	ContextLen  int     `json:"contextLen"`
	ForCodex    *bool   `json:"forCodex"`
	ImageDetail *string `json:"imageDetail"`
	ClearAPIKey bool    `json:"clearApiKey"`
}

func (s *Server) listExternalProvidersMasked(ctx context.Context) []ExternalProvider {
	provs, err := s.studio.store.ListExternalProviders(ctx)
	if err != nil {
		return []ExternalProvider{}
	}
	for i := range provs {
		provs[i].redact()
	}
	return provs
}

func (s *Server) handleExternalProvidersList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"providers": s.listExternalProvidersMasked(r.Context())})
}

func (s *Server) handleExternalProviderCreate(w http.ResponseWriter, r *http.Request) {
	var req externalProviderRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "名称不能为空")
		return
	}
	baseURL, err := normalizeProviderBaseURL(req.BaseURL)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	modelID := strings.TrimSpace(req.ModelID)
	if modelID == "" {
		writeError(w, http.StatusBadRequest, "模型 ID 不能为空（例如 gpt-4o-mini / deepseek-chat）")
		return
	}
	ctx := r.Context()
	forCodex := false
	if req.ForCodex != nil {
		forCodex = *req.ForCodex
	}
	imageDetail := ""
	if req.ImageDetail != nil {
		v, verr := normalizeImageDetail(*req.ImageDetail)
		if verr != nil {
			s.studioWriteErr(w, verr)
			return
		}
		imageDetail = v
	}
	p := ExternalProvider{
		ID:          "ext_" + newDeployID(),
		Name:        name,
		BaseURL:     baseURL,
		APIKey:      strings.TrimSpace(req.APIKey),
		ModelID:     modelID,
		ContextLen:  req.ContextLen,
		ForCodex:    forCodex,
		ImageDetail: imageDetail,
		CreatedAt:   studioNowISO(),
		UpdatedAt:   studioNowISO(),
	}
	if err := s.studio.store.CreateExternalProvider(ctx, p); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	s.deploy.syncCodexProviders(context.Background())
	out := p
	out.redact()
	writeJSON(w, http.StatusCreated, map[string]any{"provider": out})
}

func (s *Server) handleExternalProviderUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ctx := r.Context()
	existing, err := s.studio.store.GetExternalProvider(ctx, id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	var req externalProviderRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		existing.Name = name
	}
	if strings.TrimSpace(req.BaseURL) != "" {
		baseURL, err := normalizeProviderBaseURL(req.BaseURL)
		if err != nil {
			s.studioWriteErr(w, err)
			return
		}
		existing.BaseURL = baseURL
	}
	if req.ClearAPIKey {
		existing.APIKey = ""
	} else if key := strings.TrimSpace(req.APIKey); key != "" {
		existing.APIKey = key
	}
	if modelID := strings.TrimSpace(req.ModelID); modelID != "" {
		existing.ModelID = modelID
	}
	if req.ContextLen > 0 {
		existing.ContextLen = req.ContextLen
	}
	if req.ForCodex != nil {
		existing.ForCodex = *req.ForCodex
	}
	if req.ImageDetail != nil {
		v, verr := normalizeImageDetail(*req.ImageDetail)
		if verr != nil {
			s.studioWriteErr(w, verr)
			return
		}
		existing.ImageDetail = v
	}
	if err := s.studio.store.UpdateExternalProvider(ctx, existing); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	s.deploy.syncCodexProviders(context.Background())
	out := existing
	out.redact()
	writeJSON(w, http.StatusOK, map[string]any{"provider": out})
}

func (s *Server) handleExternalProviderDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ctx := r.Context()
	if err := s.studio.store.DeleteExternalProvider(ctx, id); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	s.deploy.syncCodexProviders(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

// handleExternalProviderModels fetches /v1/models from the configured service
// so the UI can pick a model id without typing it by hand.
func (s *Server) handleExternalProviderModels(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ctx := r.Context()
	p, err := s.studio.store.GetExternalProvider(ctx, id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	models, err := fetchExternalProviderModels(ctx, p, s.deployHTTPClient())
	if err != nil {
		writeError(w, http.StatusBadGateway, "拉取模型列表失败: "+err.Error())
		return
	}
	p.Models = models
	if strings.TrimSpace(p.ModelID) == "" && len(models) > 0 {
		p.ModelID = models[0]
	}
	if err := s.studio.store.UpdateExternalProvider(ctx, p); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	s.deploy.syncCodexProviders(context.Background())
	out := p
	out.redact()
	writeJSON(w, http.StatusOK, map[string]any{"provider": out, "models": models})
}

func (s *Server) deployHTTPClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second}
}

func fetchExternalProviderModels(ctx context.Context, p ExternalProvider, client *http.Client) ([]string, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if key := strings.TrimSpace(p.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, errors.New(msg)
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		var arr []string
		if err2 := json.Unmarshal(raw, &arr); err2 != nil {
			return nil, fmt.Errorf("无法解析 /models 响应")
		}
		sort.Strings(arr)
		return arr, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	if len(out) > 500 {
		out = out[:500]
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("服务返回了空的模型列表")
	}
	return out, nil
}
