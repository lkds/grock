package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	leaseStatusStarting = "starting"
	leaseStatusReady    = "ready"
	leaseStatusBusy     = "busy"
	leaseStatusStopping = "stopping"
	leaseStatusStopped  = "stopped"
	leaseStatusError    = "error"

	jobStatusQueued        = "queued"
	jobStatusStartingGPU   = "starting_gpu"
	jobStatusSyncingAssets = "syncing_assets"
	jobStatusStartingComfy = "starting_comfy"
	jobStatusRunning       = "running"
	jobStatusArchiving     = "archiving"
	jobStatusDone          = "done"
	jobStatusFailed        = "failed"
	jobStatusCancelled     = "cancelled"

	quarkStatusNone     = "none"
	quarkStatusPending  = "pending"
	quarkStatusArchived = "archived"
	quarkStatusFailed   = "failed"
)

var errStudioNotFound = errors.New("studio: not found")

// StudioGPULease tracks a Studio-managed Colab GPU session and its idle countdown.
type StudioGPULease struct {
	ID           string   `json:"id"`
	SessionName  string   `json:"sessionName"`
	GPUType      string   `json:"gpuType"`
	Status       string   `json:"status"`
	LoadedFamily string   `json:"loadedFamily"`
	LoadedModels []string `json:"loadedModels"`
	StartedAt    string   `json:"startedAt"`
	LastActiveAt string   `json:"lastActiveAt"`
	ExpiresAt    string   `json:"expiresAt,omitempty"`
	StoppedAt    string   `json:"stoppedAt,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// StudioJob represents one Studio image generation task.
type StudioJob struct {
	ID           string          `json:"id"`
	Engine       string          `json:"engine"`
	RecipeID     string          `json:"recipeId"`
	RecipeName   string          `json:"recipeName"`
	ChannelID    string          `json:"channelId,omitempty"`
	Family       string          `json:"family,omitempty"`
	Status       string          `json:"status"`
	StageLabel   string          `json:"stageLabel"`
	ProgressPct  int             `json:"progressPct"`
	StepCurrent  int             `json:"stepCurrent"`
	StepTotal    int             `json:"stepTotal"`
	Params       json.RawMessage `json:"params"`
	ResolvedMeta json.RawMessage `json:"resolvedMeta,omitempty"`
	Warnings     []string        `json:"warnings,omitempty"`
	Error        string          `json:"error,omitempty"`
	LeaseID      string          `json:"leaseId,omitempty"`
	LogPath      string          `json:"logPath,omitempty"`
	CreatedAt    string          `json:"createdAt"`
	StartedAt    string          `json:"startedAt,omitempty"`
	FinishedAt   string          `json:"finishedAt,omitempty"`
	Outputs      []StudioOutput  `json:"outputs,omitempty"`
}

// StudioOutput represents one generated image or contact sheet.
type StudioOutput struct {
	ID          string          `json:"id"`
	JobID       string          `json:"jobId"`
	Seq         int             `json:"seq"`
	Kind        string          `json:"kind"`
	LocalPath   string          `json:"localPath"`
	Filename    string          `json:"filename"`
	Width       int             `json:"width"`
	Height      int             `json:"height"`
	SizeBytes   int64           `json:"sizeBytes"`
	ElapsedSec  float64         `json:"elapsedSec"`
	Seed        int64           `json:"seed"`
	Meta        json.RawMessage `json:"meta,omitempty"`
	QuarkStatus string          `json:"quarkStatus"`
	QuarkPath   string          `json:"quarkPath,omitempty"`
	QuarkError  string          `json:"quarkError,omitempty"`
	LocalPruned bool            `json:"localPruned"`
	CreatedAt   string          `json:"createdAt"`
}

// StudioAssetJob tracks a standalone Quark -> Google Drive background asset migration job.
type StudioAssetJob struct {
	ID               string `json:"id"`
	AssetID          string `json:"assetId,omitempty"`
	Filename         string `json:"filename"`
	Family           string `json:"family,omitempty"`
	Role             string `json:"role,omitempty"`
	SizeBytes        int64  `json:"sizeBytes"`
	SizeHuman        string `json:"sizeHuman,omitempty"`
	SourcePath       string `json:"sourcePath"`
	TargetGDrivePath string `json:"targetGdrivePath"`
	Status           string `json:"status"`
	StageLabel       string `json:"stageLabel"`
	ProgressPct      int    `json:"progressPct"`
	SpeedText        string `json:"speedText,omitempty"`
	Error            string `json:"error,omitempty"`
	CreatedAt        string `json:"createdAt"`
	StartedAt        string `json:"startedAt,omitempty"`
	FinishedAt       string `json:"finishedAt,omitempty"`
}

// StudioSettings persists Studio preferences across gateway restarts.
type StudioSettings struct {
	DefaultGPU             string   `json:"defaultGpu"`
	LeaseTTLSec            int      `json:"leaseTtlSec"`
	AutoArchiveQuark       bool     `json:"autoArchiveQuark"`
	QuarkParentFID         string   `json:"quarkParentFid"`
	LocalCacheMaxMB        int      `json:"localCacheMaxMb"`
	DefaultBailianChannel  string   `json:"defaultBailianChannel"`
	CopilotProvider        string   `json:"copilotProvider"`
	CopilotEnhanceProvider string   `json:"copilotEnhanceProvider"`
	CopilotVisionModel     string   `json:"copilotVisionModel"`
	CopilotTextModel       string   `json:"copilotTextModel"`
	CopilotReverseStyle    string   `json:"copilotReverseStyle"`
	CopilotEnhanceStyle    string   `json:"copilotEnhanceStyle"`
	AIAPIEnabled           *bool    `json:"aiApiEnabled"`
	AIAllowPaidGPU         string   `json:"aiAllowPaidGpu"`
	AIAllowPaygBailian     string   `json:"aiAllowPaygBailian"`
	AIAllowColdStartGPU    string   `json:"aiAllowColdStartGpu"`
	AIMaxBatchPerJob       int      `json:"aiMaxBatchPerJob"`
	AIAllowedGPUs          []string `json:"aiAllowedGpus"`
}

func ptrBool(v bool) *bool { return &v }

// IsAIAPIEnabled returns whether external AI callers (Skill / MCP) are allowed to invoke Studio actions.
func (s StudioSettings) IsAIAPIEnabled() bool {
	if s.AIAPIEnabled == nil {
		return true
	}
	return *s.AIAPIEnabled
}

func defaultStudioSettings() StudioSettings {
	return normalizeStudioSettings(StudioSettings{
		DefaultGPU:            "L4",
		LeaseTTLSec:           600,
		AutoArchiveQuark:      false,
		QuarkParentFID:        "",
		LocalCacheMaxMB:       2048,
		DefaultBailianChannel: "",
		CopilotReverseStyle:   "zh_natural",
		CopilotEnhanceStyle:   "zh_rich",
		AIAPIEnabled:          ptrBool(true),
		AIAllowPaidGPU:        "ask",
		AIAllowPaygBailian:    "ask",
		AIAllowColdStartGPU:   "allow",
		AIMaxBatchPerJob:      2,
		AIAllowedGPUs:         []string{"L4", "G4", "T4", "A100", "H100"},
	})
}

func normalizePolicyChoice(raw, def string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "allow", "ask", "deny":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return def
	}
}

func normalizeStudioSettings(st StudioSettings) StudioSettings {
	return normalizeStudioSettingsWithGPUs(st, defaultStudioRuntimeConfig().EnabledGPUIDs())
}

func normalizeStudioSettingsWithGPUs(st StudioSettings, validGPUList []string) StudioSettings {
	if strings.TrimSpace(st.DefaultGPU) == "" {
		st.DefaultGPU = "L4"
	}
	st.DefaultGPU = strings.ToUpper(strings.TrimSpace(st.DefaultGPU))
	if st.LeaseTTLSec <= 0 {
		st.LeaseTTLSec = 600
	} else if st.LeaseTTLSec < 60 {
		st.LeaseTTLSec = 60
	} else if st.LeaseTTLSec > 7200 {
		st.LeaseTTLSec = 7200
	}
	if st.LocalCacheMaxMB <= 0 {
		st.LocalCacheMaxMB = 2048
	} else if st.LocalCacheMaxMB < 256 {
		st.LocalCacheMaxMB = 256
	}
	st.CopilotProvider = strings.TrimSpace(st.CopilotProvider)
	st.CopilotEnhanceProvider = strings.TrimSpace(st.CopilotEnhanceProvider)
	st.CopilotVisionModel = strings.TrimSpace(st.CopilotVisionModel)
	st.CopilotTextModel = strings.TrimSpace(st.CopilotTextModel)
	if strings.TrimSpace(st.CopilotReverseStyle) == "" {
		st.CopilotReverseStyle = "zh_natural"
	} else {
		st.CopilotReverseStyle = strings.TrimSpace(st.CopilotReverseStyle)
	}
	if strings.TrimSpace(st.CopilotEnhanceStyle) == "" {
		st.CopilotEnhanceStyle = "zh_rich"
	} else {
		st.CopilotEnhanceStyle = strings.TrimSpace(st.CopilotEnhanceStyle)
	}
	if st.AIAPIEnabled == nil {
		st.AIAPIEnabled = ptrBool(true)
	} else {
		st.AIAPIEnabled = ptrBool(*st.AIAPIEnabled)
	}
	st.AIAllowPaidGPU = normalizePolicyChoice(st.AIAllowPaidGPU, "ask")
	st.AIAllowPaygBailian = normalizePolicyChoice(st.AIAllowPaygBailian, "ask")
	st.AIAllowColdStartGPU = normalizePolicyChoice(st.AIAllowColdStartGPU, "allow")
	if st.AIMaxBatchPerJob <= 0 {
		st.AIMaxBatchPerJob = 2
	} else if st.AIMaxBatchPerJob > 4 {
		st.AIMaxBatchPerJob = 4
	}
	if len(validGPUList) == 0 {
		validGPUList = defaultStudioRuntimeConfig().EnabledGPUIDs()
	}
	validGPUs := make(map[string]bool, len(validGPUList))
	for _, vg := range validGPUList {
		ug := strings.ToUpper(strings.TrimSpace(vg))
		if ug != "" {
			validGPUs[ug] = true
		}
	}
	seenGPU := map[string]bool{}
	cleanedGPUs := make([]string, 0, len(validGPUList))
	for _, g := range st.AIAllowedGPUs {
		ug := strings.ToUpper(strings.TrimSpace(g))
		if validGPUs[ug] && !seenGPU[ug] {
			seenGPU[ug] = true
			cleanedGPUs = append(cleanedGPUs, ug)
		}
	}
	if len(cleanedGPUs) == 0 {
		cleanedGPUs = append(cleanedGPUs, validGPUList...)
	}
	st.AIAllowedGPUs = cleanedGPUs
	return st
}

type studioStore struct {
	db          *sql.DB
	validGPUsFn func() []string
}

func openStudioStore(path string) (*studioStore, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		p = ":memory:"
	}
	if p != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, fmt.Errorf("studio store: mkdir: %w", err)
		}
	}
	dsn := p
	if p != ":memory:" {
		dsn = "file:" + p + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("studio store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	st := &studioStore{db: db}
	if err := st.configure(context.Background(), p != ":memory:"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := st.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

func (s *studioStore) configure(ctx context.Context, wal bool) error {
	pragmas := []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
		"PRAGMA synchronous=NORMAL",
	}
	if wal {
		pragmas = append([]string{"PRAGMA journal_mode=WAL"}, pragmas...)
	}
	for _, pr := range pragmas {
		if _, err := s.db.ExecContext(ctx, pr); err != nil {
			return fmt.Errorf("studio store: %s: %w", pr, err)
		}
	}
	return nil
}

func (s *studioStore) migrate(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS studio_gpu_leases (
			id TEXT PRIMARY KEY,
			session_name TEXT UNIQUE NOT NULL,
			gpu_type TEXT NOT NULL,
			status TEXT NOT NULL,
			loaded_family TEXT NOT NULL DEFAULT '',
			loaded_models_json TEXT NOT NULL DEFAULT '[]',
			started_at TEXT NOT NULL DEFAULT '',
			last_active_at TEXT NOT NULL DEFAULT '',
			expires_at TEXT NOT NULL DEFAULT '',
			stopped_at TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS studio_jobs (
			id TEXT PRIMARY KEY,
			engine TEXT NOT NULL,
			recipe_id TEXT NOT NULL,
			recipe_name TEXT NOT NULL,
			channel_id TEXT NOT NULL DEFAULT '',
			family TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			stage_label TEXT NOT NULL DEFAULT '',
			progress_pct INTEGER NOT NULL DEFAULT 0,
			step_current INTEGER NOT NULL DEFAULT 0,
			step_total INTEGER NOT NULL DEFAULT 0,
			params_json TEXT NOT NULL DEFAULT '{}',
			resolved_meta_json TEXT NOT NULL DEFAULT '{}',
			warnings_json TEXT NOT NULL DEFAULT '[]',
			error TEXT NOT NULL DEFAULT '',
			lease_id TEXT NOT NULL DEFAULT '',
			log_path TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT '',
			finished_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS studio_outputs (
			id TEXT PRIMARY KEY,
			job_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'image',
			local_path TEXT NOT NULL,
			filename TEXT NOT NULL,
			width INTEGER NOT NULL DEFAULT 0,
			height INTEGER NOT NULL DEFAULT 0,
			size_bytes INTEGER NOT NULL DEFAULT 0,
			elapsed_sec REAL NOT NULL DEFAULT 0,
			seed INTEGER NOT NULL DEFAULT -1,
			meta_json TEXT NOT NULL DEFAULT '{}',
			quark_status TEXT NOT NULL DEFAULT 'none',
			quark_path TEXT NOT NULL DEFAULT '',
			quark_error TEXT NOT NULL DEFAULT '',
			local_pruned INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS studio_settings (
			key TEXT PRIMARY KEY,
			value_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS model_deployments (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			preset_id TEXT NOT NULL,
			model_id TEXT NOT NULL,
			hf_repo TEXT NOT NULL DEFAULT '',
			gpu_type TEXT NOT NULL,
			session_name TEXT NOT NULL,
			local_port INTEGER NOT NULL DEFAULT 0,
			provider_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			stage_label TEXT NOT NULL DEFAULT '',
			progress_pct INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			log_path TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT '',
			ready_at TEXT NOT NULL DEFAULT '',
			stopped_at TEXT NOT NULL DEFAULT '',
			last_health_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS studio_asset_jobs (
			id TEXT PRIMARY KEY,
			asset_id TEXT NOT NULL DEFAULT '',
			filename TEXT NOT NULL,
			family TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT '',
			size_bytes INTEGER NOT NULL DEFAULT 0,
			size_human TEXT NOT NULL DEFAULT '',
			source_path TEXT NOT NULL,
			target_gdrive_path TEXT NOT NULL,
			status TEXT NOT NULL,
			stage_label TEXT NOT NULL DEFAULT '',
			progress_pct INTEGER NOT NULL DEFAULT 0,
			speed_text TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT '',
			finished_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_studio_jobs_created ON studio_jobs(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_studio_outputs_created ON studio_outputs(created_at DESC, seq ASC)`,
		`CREATE INDEX IF NOT EXISTS idx_studio_outputs_job ON studio_outputs(job_id, seq ASC)`,
		`CREATE INDEX IF NOT EXISTS idx_studio_leases_status ON studio_gpu_leases(status, last_active_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_studio_asset_jobs_created ON studio_asset_jobs(created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS external_providers (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			base_url TEXT NOT NULL,
			api_key TEXT NOT NULL DEFAULT '',
			model_id TEXT NOT NULL DEFAULT '',
			models_json TEXT NOT NULL DEFAULT '[]',
			context_len INTEGER NOT NULL DEFAULT 0,
			for_codex INTEGER NOT NULL DEFAULT 0,
			image_detail TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_model_deployments_created ON model_deployments(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_model_deployments_status ON model_deployments(status)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("studio store: migrate: %w", err)
		}
	}
	// Columns added after initial release (SQLite has no ADD COLUMN IF NOT EXISTS).
	if err := s.ensureColumn(ctx, "external_providers", "image_detail", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("studio store: migrate external_providers.image_detail: %w", err)
	}
	return nil
}

func (s *studioStore) ensureColumn(ctx context.Context, table, column, ddl string) error {
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if strings.EqualFold(name, column) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+column+" "+ddl)
	return err
}

func (s *studioStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func studioNowISO() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func rawJSONOr(raw json.RawMessage, fallback string) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return fallback
	}
	return s
}

func (s *studioStore) CreateJob(ctx context.Context, job StudioJob) error {
	if job.ID == "" {
		return fmt.Errorf("studio store: job id required")
	}
	if job.CreatedAt == "" {
		job.CreatedAt = studioNowISO()
	}
	if job.Status == "" {
		job.Status = jobStatusQueued
	}
	warnJSON, _ := json.Marshal(job.Warnings)
	if len(job.Warnings) == 0 {
		warnJSON = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO studio_jobs
		(id, engine, recipe_id, recipe_name, channel_id, family, status, stage_label, progress_pct,
		 step_current, step_total, params_json, resolved_meta_json, warnings_json, error, lease_id, log_path,
		 created_at, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.Engine, job.RecipeID, job.RecipeName, job.ChannelID, job.Family,
		job.Status, job.StageLabel, job.ProgressPct, job.StepCurrent, job.StepTotal,
		rawJSONOr(job.Params, "{}"), rawJSONOr(job.ResolvedMeta, "{}"), string(warnJSON),
		job.Error, job.LeaseID, job.LogPath, job.CreatedAt, job.StartedAt, job.FinishedAt)
	if err != nil {
		return fmt.Errorf("studio store: create job: %w", err)
	}
	return nil
}

func (s *studioStore) UpdateJob(ctx context.Context, id string, fn func(*StudioJob) error) (StudioJob, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StudioJob{}, fmt.Errorf("studio store: begin update job: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	job, err := scanStudioJob(tx.QueryRowContext(ctx, `SELECT
		id, engine, recipe_id, recipe_name, channel_id, family, status, stage_label, progress_pct,
		step_current, step_total, params_json, resolved_meta_json, warnings_json, error, lease_id, log_path,
		created_at, started_at, finished_at
		FROM studio_jobs WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StudioJob{}, errStudioNotFound
		}
		return StudioJob{}, fmt.Errorf("studio store: load job: %w", err)
	}
	if err := fn(&job); err != nil {
		return StudioJob{}, err
	}
	warnJSON, _ := json.Marshal(job.Warnings)
	if len(job.Warnings) == 0 {
		warnJSON = []byte("[]")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE studio_jobs SET
		channel_id = ?, family = ?, status = ?, stage_label = ?, progress_pct = ?,
		step_current = ?, step_total = ?, params_json = ?, resolved_meta_json = ?, warnings_json = ?,
		error = ?, lease_id = ?, log_path = ?, started_at = ?, finished_at = ?
		WHERE id = ?`,
		job.ChannelID, job.Family, job.Status, job.StageLabel, job.ProgressPct,
		job.StepCurrent, job.StepTotal, rawJSONOr(job.Params, "{}"), rawJSONOr(job.ResolvedMeta, "{}"),
		string(warnJSON), job.Error, job.LeaseID, job.LogPath, job.StartedAt, job.FinishedAt, id); err != nil {
		return StudioJob{}, fmt.Errorf("studio store: save job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return StudioJob{}, fmt.Errorf("studio store: commit job: %w", err)
	}
	return job, nil
}

func scanStudioJob(scanner interface{ Scan(...any) error }) (StudioJob, error) {
	var (
		job                   StudioJob
		params, resolved, wrn string
	)
	err := scanner.Scan(
		&job.ID, &job.Engine, &job.RecipeID, &job.RecipeName, &job.ChannelID, &job.Family,
		&job.Status, &job.StageLabel, &job.ProgressPct, &job.StepCurrent, &job.StepTotal,
		&params, &resolved, &wrn, &job.Error, &job.LeaseID, &job.LogPath,
		&job.CreatedAt, &job.StartedAt, &job.FinishedAt,
	)
	if err != nil {
		return StudioJob{}, err
	}
	if params != "" {
		job.Params = json.RawMessage(params)
	}
	if resolved != "" {
		job.ResolvedMeta = json.RawMessage(resolved)
	}
	if wrn != "" {
		_ = json.Unmarshal([]byte(wrn), &job.Warnings)
	}
	return job, nil
}

func (s *studioStore) GetJob(ctx context.Context, id string) (StudioJob, error) {
	job, err := scanStudioJob(s.db.QueryRowContext(ctx, `SELECT
		id, engine, recipe_id, recipe_name, channel_id, family, status, stage_label, progress_pct,
		step_current, step_total, params_json, resolved_meta_json, warnings_json, error, lease_id, log_path,
		created_at, started_at, finished_at
		FROM studio_jobs WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StudioJob{}, errStudioNotFound
		}
		return StudioJob{}, fmt.Errorf("studio store: get job: %w", err)
	}
	outs, err := s.ListOutputsByJob(ctx, job.ID)
	if err == nil && len(outs) > 0 {
		job.Outputs = outs
	}
	return job, nil
}

func (s *studioStore) ListJobs(ctx context.Context, limit int) ([]StudioJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, engine, recipe_id, recipe_name, channel_id, family, status, stage_label, progress_pct,
		step_current, step_total, params_json, resolved_meta_json, warnings_json, error, lease_id, log_path,
		created_at, started_at, finished_at
		FROM studio_jobs ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("studio store: list jobs: %w", err)
	}
	defer rows.Close()
	out := make([]StudioJob, 0)
	for rows.Next() {
		j, err := scanStudioJob(rows)
		if err != nil {
			return nil, fmt.Errorf("studio store: scan job: %w", err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *studioStore) MarkInterruptedJobsFailed(ctx context.Context) (int64, error) {
	now := studioNowISO()
	res, err := s.db.ExecContext(ctx, `UPDATE studio_jobs
		SET status = ?, stage_label = ?, error = ?, finished_at = ?
		WHERE status IN (?, ?, ?, ?, ?, ?)`,
		jobStatusFailed, "网关重启中断", "gateway_restart", now,
		jobStatusQueued, jobStatusStartingGPU, jobStatusSyncingAssets, jobStatusStartingComfy, jobStatusRunning, jobStatusArchiving,
	)
	if err != nil {
		return 0, fmt.Errorf("studio store: mark interrupted jobs: %w", err)
	}
	n, _ := res.RowsAffected()
	res2, err2 := s.db.ExecContext(ctx, `UPDATE studio_asset_jobs
		SET status = ?, stage_label = ?, error = ?, finished_at = ?
		WHERE status IN (?, ?)`,
		jobStatusFailed, "网关重启中断", "gateway_restart", now,
		jobStatusQueued, jobStatusRunning,
	)
	if err2 == nil {
		n2, _ := res2.RowsAffected()
		n += n2
	}
	return n, nil
}

func (s *studioStore) CreateAssetJob(ctx context.Context, job StudioAssetJob) error {
	if job.ID == "" {
		return fmt.Errorf("studio store: asset job id required")
	}
	if job.CreatedAt == "" {
		job.CreatedAt = studioNowISO()
	}
	if job.Status == "" {
		job.Status = jobStatusQueued
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO studio_asset_jobs
		(id, asset_id, filename, family, role, size_bytes, size_human, source_path, target_gdrive_path,
		 status, stage_label, progress_pct, speed_text, error, created_at, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.AssetID, job.Filename, job.Family, job.Role, job.SizeBytes, job.SizeHuman,
		job.SourcePath, job.TargetGDrivePath, job.Status, job.StageLabel, job.ProgressPct,
		job.SpeedText, job.Error, job.CreatedAt, job.StartedAt, job.FinishedAt)
	if err != nil {
		return fmt.Errorf("studio store: create asset job: %w", err)
	}
	return nil
}

func scanStudioAssetJob(scanner interface{ Scan(...any) error }) (StudioAssetJob, error) {
	var j StudioAssetJob
	err := scanner.Scan(
		&j.ID, &j.AssetID, &j.Filename, &j.Family, &j.Role,
		&j.SizeBytes, &j.SizeHuman, &j.SourcePath, &j.TargetGDrivePath,
		&j.Status, &j.StageLabel, &j.ProgressPct, &j.SpeedText, &j.Error,
		&j.CreatedAt, &j.StartedAt, &j.FinishedAt,
	)
	if err != nil {
		return StudioAssetJob{}, err
	}
	return j, nil
}

func (s *studioStore) UpdateAssetJob(ctx context.Context, id string, fn func(*StudioAssetJob) error) (StudioAssetJob, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StudioAssetJob{}, fmt.Errorf("studio store: begin update asset job: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	job, err := scanStudioAssetJob(tx.QueryRowContext(ctx, `SELECT
		id, asset_id, filename, family, role, size_bytes, size_human, source_path, target_gdrive_path,
		status, stage_label, progress_pct, speed_text, error, created_at, started_at, finished_at
		FROM studio_asset_jobs WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StudioAssetJob{}, errStudioNotFound
		}
		return StudioAssetJob{}, fmt.Errorf("studio store: load asset job: %w", err)
	}
	if err := fn(&job); err != nil {
		return StudioAssetJob{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE studio_asset_jobs SET
		status = ?, stage_label = ?, progress_pct = ?, speed_text = ?, error = ?, started_at = ?, finished_at = ?
		WHERE id = ?`,
		job.Status, job.StageLabel, job.ProgressPct, job.SpeedText, job.Error, job.StartedAt, job.FinishedAt, id); err != nil {
		return StudioAssetJob{}, fmt.Errorf("studio store: save asset job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return StudioAssetJob{}, fmt.Errorf("studio store: commit asset job: %w", err)
	}
	return job, nil
}

func (s *studioStore) GetAssetJob(ctx context.Context, id string) (StudioAssetJob, error) {
	job, err := scanStudioAssetJob(s.db.QueryRowContext(ctx, `SELECT
		id, asset_id, filename, family, role, size_bytes, size_human, source_path, target_gdrive_path,
		status, stage_label, progress_pct, speed_text, error, created_at, started_at, finished_at
		FROM studio_asset_jobs WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StudioAssetJob{}, errStudioNotFound
		}
		return StudioAssetJob{}, fmt.Errorf("studio store: get asset job: %w", err)
	}
	return job, nil
}

func (s *studioStore) ListAssetJobs(ctx context.Context, limit int) ([]StudioAssetJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, asset_id, filename, family, role, size_bytes, size_human, source_path, target_gdrive_path,
		status, stage_label, progress_pct, speed_text, error, created_at, started_at, finished_at
		FROM studio_asset_jobs ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("studio store: list asset jobs: %w", err)
	}
	defer rows.Close()
	out := make([]StudioAssetJob, 0)
	for rows.Next() {
		j, err := scanStudioAssetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("studio store: scan asset job: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *studioStore) HasPendingAssetJob(ctx context.Context, assetID, filename string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM studio_asset_jobs
		WHERE status IN (?, ?) AND ((? != '' AND asset_id = ?) OR lower(filename) = lower(?))`,
		jobStatusQueued, jobStatusRunning, assetID, assetID, filename).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *studioStore) InsertOutput(ctx context.Context, out StudioOutput) error {
	if out.ID == "" {
		return fmt.Errorf("studio store: output id required")
	}
	if out.CreatedAt == "" {
		out.CreatedAt = studioNowISO()
	}
	if out.Kind == "" {
		out.Kind = "image"
	}
	if out.QuarkStatus == "" {
		out.QuarkStatus = quarkStatusNone
	}
	pruned := 0
	if out.LocalPruned {
		pruned = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO studio_outputs
		(id, job_id, seq, kind, local_path, filename, width, height, size_bytes, elapsed_sec,
		 seed, meta_json, quark_status, quark_path, quark_error, local_pruned, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		out.ID, out.JobID, out.Seq, out.Kind, out.LocalPath, out.Filename,
		out.Width, out.Height, out.SizeBytes, out.ElapsedSec, out.Seed,
		rawJSONOr(out.Meta, "{}"), out.QuarkStatus, out.QuarkPath, out.QuarkError,
		pruned, out.CreatedAt)
	if err != nil {
		return fmt.Errorf("studio store: insert output: %w", err)
	}
	return nil
}

func scanStudioOutput(scanner interface{ Scan(...any) error }) (StudioOutput, error) {
	var (
		out    StudioOutput
		meta   string
		pruned int
	)
	err := scanner.Scan(
		&out.ID, &out.JobID, &out.Seq, &out.Kind, &out.LocalPath, &out.Filename,
		&out.Width, &out.Height, &out.SizeBytes, &out.ElapsedSec, &out.Seed,
		&meta, &out.QuarkStatus, &out.QuarkPath, &out.QuarkError, &pruned, &out.CreatedAt,
	)
	if err != nil {
		return StudioOutput{}, err
	}
	if meta != "" {
		out.Meta = json.RawMessage(meta)
	}
	out.LocalPruned = pruned != 0
	return out, nil
}

func (s *studioStore) GetOutput(ctx context.Context, id string) (StudioOutput, error) {
	out, err := scanStudioOutput(s.db.QueryRowContext(ctx, `SELECT
		id, job_id, seq, kind, local_path, filename, width, height, size_bytes, elapsed_sec,
		seed, meta_json, quark_status, quark_path, quark_error, local_pruned, created_at
		FROM studio_outputs WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StudioOutput{}, errStudioNotFound
		}
		return StudioOutput{}, fmt.Errorf("studio store: get output: %w", err)
	}
	return out, nil
}

func (s *studioStore) ListOutputsByJob(ctx context.Context, jobID string) ([]StudioOutput, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, job_id, seq, kind, local_path, filename, width, height, size_bytes, elapsed_sec,
		seed, meta_json, quark_status, quark_path, quark_error, local_pruned, created_at
		FROM studio_outputs WHERE job_id = ? ORDER BY seq ASC, created_at ASC`, jobID)
	if err != nil {
		return nil, fmt.Errorf("studio store: list outputs by job: %w", err)
	}
	defer rows.Close()
	out := make([]StudioOutput, 0)
	for rows.Next() {
		item, err := scanStudioOutput(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func buildOutputsFilterWhere(engine, recipeID string) (string, []any) {
	where := make([]string, 0, 2)
	args := make([]any, 0, 2)
	if e := strings.TrimSpace(engine); e != "" {
		where = append(where, "j.engine = ?")
		args = append(args, e)
	}
	if r := strings.TrimSpace(recipeID); r != "" {
		where = append(where, "j.recipe_id = ?")
		args = append(args, r)
	}
	if len(where) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

func (s *studioStore) CountOutputs(ctx context.Context, engine, recipeID string) (int, error) {
	whereSQL, args := buildOutputsFilterWhere(engine, recipeID)
	q := `SELECT COUNT(*)
		FROM studio_outputs o
		LEFT JOIN studio_jobs j ON o.job_id = j.id` + whereSQL
	var total int
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("studio store: count outputs: %w", err)
	}
	return total, nil
}

func (s *studioStore) ListOutputs(ctx context.Context, limit, offset int, engine, recipeID string) ([]StudioOutput, error) {
	if limit <= 0 {
		limit = 60
	} else if limit > 1000 {
		limit = 1000
	}
	if offset < 0 {
		offset = 0
	}
	whereSQL, args := buildOutputsFilterWhere(engine, recipeID)
	q := `SELECT o.id, o.job_id, o.seq, o.kind, o.local_path, o.filename, o.width, o.height,
		o.size_bytes, o.elapsed_sec, o.seed, o.meta_json, o.quark_status, o.quark_path,
		o.quark_error, o.local_pruned, o.created_at
		FROM studio_outputs o
		LEFT JOIN studio_jobs j ON o.job_id = j.id` + whereSQL +
		` ORDER BY o.created_at DESC, o.seq ASC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("studio store: list outputs: %w", err)
	}
	defer rows.Close()
	out := make([]StudioOutput, 0)
	for rows.Next() {
		item, err := scanStudioOutput(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *studioStore) UpdateOutputArchive(ctx context.Context, id, status, quarkPath, quarkErr string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE studio_outputs
		SET quark_status = ?, quark_path = ?, quark_error = ?
		WHERE id = ?`, status, quarkPath, quarkErr, id)
	if err != nil {
		return fmt.Errorf("studio store: update output archive: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errStudioNotFound
	}
	return nil
}

func (s *studioStore) MarkOutputPruned(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE studio_outputs SET local_pruned = 1 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("studio store: mark output pruned: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errStudioNotFound
	}
	return nil
}

func (s *studioStore) ListPrunableArchivedOutputs(ctx context.Context) ([]StudioOutput, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, job_id, seq, kind, local_path, filename, width, height, size_bytes, elapsed_sec,
		seed, meta_json, quark_status, quark_path, quark_error, local_pruned, created_at
		FROM studio_outputs
		WHERE quark_status = ? AND local_pruned = 0
		ORDER BY created_at ASC`, quarkStatusArchived)
	if err != nil {
		return nil, fmt.Errorf("studio store: list prunable outputs: %w", err)
	}
	defer rows.Close()
	out := make([]StudioOutput, 0)
	for rows.Next() {
		item, err := scanStudioOutput(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *studioStore) DeleteOutput(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM studio_outputs WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("studio store: delete output: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errStudioNotFound
	}
	return nil
}

func (s *studioStore) UpsertLease(ctx context.Context, lease StudioGPULease) error {
	if lease.ID == "" || lease.SessionName == "" {
		return fmt.Errorf("studio store: lease id and session_name required")
	}
	modelsJSON, _ := json.Marshal(lease.LoadedModels)
	if len(lease.LoadedModels) == 0 {
		modelsJSON = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO studio_gpu_leases
		(id, session_name, gpu_type, status, loaded_family, loaded_models_json,
		 started_at, last_active_at, expires_at, stopped_at, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_name) DO UPDATE SET
			id = excluded.id,
			gpu_type = excluded.gpu_type,
			status = excluded.status,
			loaded_family = excluded.loaded_family,
			loaded_models_json = excluded.loaded_models_json,
			started_at = CASE WHEN excluded.started_at != '' THEN excluded.started_at ELSE studio_gpu_leases.started_at END,
			last_active_at = excluded.last_active_at,
			expires_at = excluded.expires_at,
			stopped_at = excluded.stopped_at,
			error = excluded.error`,
		lease.ID, lease.SessionName, lease.GPUType, lease.Status, lease.LoadedFamily,
		string(modelsJSON), lease.StartedAt, lease.LastActiveAt, lease.ExpiresAt,
		lease.StoppedAt, lease.Error)
	if err != nil {
		return fmt.Errorf("studio store: upsert lease: %w", err)
	}
	return nil
}

func scanStudioLease(scanner interface{ Scan(...any) error }) (StudioGPULease, error) {
	var (
		l          StudioGPULease
		modelsJSON string
	)
	err := scanner.Scan(
		&l.ID, &l.SessionName, &l.GPUType, &l.Status, &l.LoadedFamily,
		&modelsJSON, &l.StartedAt, &l.LastActiveAt, &l.ExpiresAt, &l.StoppedAt, &l.Error,
	)
	if err != nil {
		return StudioGPULease{}, err
	}
	if modelsJSON != "" {
		_ = json.Unmarshal([]byte(modelsJSON), &l.LoadedModels)
	}
	if l.LoadedModels == nil {
		l.LoadedModels = []string{}
	}
	return l, nil
}

const studioLeaseSelectCols = `id, session_name, gpu_type, status, loaded_family, loaded_models_json,
	started_at, last_active_at, expires_at, stopped_at, error`

func (s *studioStore) ListActiveLeases(ctx context.Context) ([]StudioGPULease, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+studioLeaseSelectCols+`
		FROM studio_gpu_leases
		WHERE status IN (?, ?, ?, ?)
		ORDER BY last_active_at DESC`,
		leaseStatusStarting, leaseStatusReady, leaseStatusBusy, leaseStatusStopping)
	if err != nil {
		return nil, fmt.Errorf("studio store: list active leases: %w", err)
	}
	defer rows.Close()
	out := make([]StudioGPULease, 0)
	for rows.Next() {
		l, err := scanStudioLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *studioStore) GetActiveLease(ctx context.Context) (*StudioGPULease, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+studioLeaseSelectCols+`
		FROM studio_gpu_leases
		WHERE status IN (?, ?, ?, ?)
		ORDER BY last_active_at DESC LIMIT 1`,
		leaseStatusStarting, leaseStatusReady, leaseStatusBusy, leaseStatusStopping)
	l, err := scanStudioLease(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("studio store: get active lease: %w", err)
	}
	return &l, nil
}

func (s *studioStore) GetActiveLeaseByGPU(ctx context.Context, gpuType string) (*StudioGPULease, error) {
	gpu := strings.ToUpper(strings.TrimSpace(gpuType))
	if gpu == "" {
		return s.GetActiveLease(ctx)
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+studioLeaseSelectCols+`
		FROM studio_gpu_leases
		WHERE UPPER(gpu_type) = ? AND status IN (?, ?, ?, ?)
		ORDER BY last_active_at DESC LIMIT 1`,
		gpu, leaseStatusStarting, leaseStatusReady, leaseStatusBusy, leaseStatusStopping)
	l, err := scanStudioLease(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("studio store: get active lease by gpu: %w", err)
	}
	return &l, nil
}

func (s *studioStore) GetLeaseBySession(ctx context.Context, sessionName string) (*StudioGPULease, error) {
	name := strings.TrimSpace(sessionName)
	if name == "" {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+studioLeaseSelectCols+`
		FROM studio_gpu_leases WHERE session_name = ? LIMIT 1`, name)
	l, err := scanStudioLease(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("studio store: get lease by session: %w", err)
	}
	return &l, nil
}

func (s *studioStore) ListLeases(ctx context.Context, limit int) ([]StudioGPULease, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+studioLeaseSelectCols+`
		FROM studio_gpu_leases ORDER BY last_active_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("studio store: list leases: %w", err)
	}
	defer rows.Close()
	out := make([]StudioGPULease, 0)
	for rows.Next() {
		l, err := scanStudioLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const studioSettingsKey = "studio_settings_v1"

func (s *studioStore) validGPUsList() []string {
	if s.validGPUsFn != nil {
		if list := s.validGPUsFn(); len(list) > 0 {
			return list
		}
	}
	return defaultStudioRuntimeConfig().EnabledGPUIDs()
}

func (s *studioStore) LoadSettings(ctx context.Context) (StudioSettings, error) {
	st := defaultStudioSettings()
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM studio_settings WHERE key = ?`, studioSettingsKey).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return normalizeStudioSettingsWithGPUs(st, s.validGPUsList()), nil
		}
		return st, fmt.Errorf("studio store: load settings: %w", err)
	}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return normalizeStudioSettingsWithGPUs(defaultStudioSettings(), s.validGPUsList()), nil
		}
	}
	return normalizeStudioSettingsWithGPUs(st, s.validGPUsList()), nil
}

func (s *studioStore) SaveSettings(ctx context.Context, st StudioSettings) (StudioSettings, error) {
	st = normalizeStudioSettingsWithGPUs(st, s.validGPUsList())
	raw, err := json.Marshal(st)
	if err != nil {
		return st, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO studio_settings (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		studioSettingsKey, string(raw), studioNowISO())
	if err != nil {
		return st, fmt.Errorf("studio store: save settings: %w", err)
	}
	return st, nil
}
