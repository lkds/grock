package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Model deployment lifecycle states for the local Colab LLM deployment feature.
const (
	deployStatusQueued         = "queued"
	deployStatusStartingGPU    = "starting_gpu"
	deployStatusInstalling     = "installing"
	deployStatusStartingServer = "starting_server"
	deployStatusConnecting     = "connecting"
	deployStatusReady          = "ready"
	deployStatusDegraded       = "degraded"
	deployStatusStopping       = "stopping"
	deployStatusStopped        = "stopped"
	deployStatusFailed         = "failed"
)

// deployActiveStatuses are the states that still own a Colab session / tunnel.
func deployStatusActive(status string) bool {
	switch status {
	case deployStatusQueued, deployStatusStartingGPU, deployStatusInstalling,
		deployStatusStartingServer, deployStatusConnecting, deployStatusReady,
		deployStatusDegraded, deployStatusStopping:
		return true
	}
	return false
}

// ModelDeployment is one open-source model served on a Colab GPU and exposed
// to the local host through an SSH port-forward tunnel.
type ModelDeployment struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	PresetID     string `json:"presetId"`
	ModelID      string `json:"modelId"`
	HFRepo       string `json:"hfRepo,omitempty"`
	GPUType      string `json:"gpuType"`
	SessionName  string `json:"sessionName"`
	LocalPort    int    `json:"localPort"`
	ProviderID   string `json:"providerId,omitempty"`
	Status       string `json:"status"`
	StageLabel   string `json:"stageLabel"`
	ProgressPct  int    `json:"progressPct"`
	Error        string `json:"error,omitempty"`
	LogPath      string `json:"-"`
	CreatedAt    string `json:"createdAt"`
	StartedAt    string `json:"startedAt,omitempty"`
	ReadyAt      string `json:"readyAt,omitempty"`
	StoppedAt    string `json:"stoppedAt,omitempty"`
	LastHealthAt string `json:"lastHealthAt,omitempty"`
}

// LocalBaseURL is the OpenAI-compatible endpoint reachable on this machine.
func (d ModelDeployment) LocalBaseURL() string {
	port := d.LocalPort
	if port <= 0 {
		port = 18000
	}
	return fmt.Sprintf("http://127.0.0.1:%d/v1", port)
}

func (s *studioStore) CreateDeployment(ctx context.Context, d ModelDeployment) error {
	if d.ID == "" {
		return fmt.Errorf("deploy store: id required")
	}
	if d.CreatedAt == "" {
		d.CreatedAt = studioNowISO()
	}
	if d.Status == "" {
		d.Status = deployStatusQueued
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO model_deployments
		(id, name, preset_id, model_id, hf_repo, gpu_type, session_name, local_port, provider_id,
		 status, stage_label, progress_pct, error, log_path, created_at, started_at, ready_at,
		 stopped_at, last_health_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.Name, d.PresetID, d.ModelID, d.HFRepo, d.GPUType, d.SessionName, d.LocalPort,
		d.ProviderID, d.Status, d.StageLabel, d.ProgressPct, d.Error, d.LogPath, d.CreatedAt,
		d.StartedAt, d.ReadyAt, d.StoppedAt, d.LastHealthAt)
	if err != nil {
		return fmt.Errorf("deploy store: create deployment: %w", err)
	}
	return nil
}

func (s *studioStore) UpdateDeployment(ctx context.Context, id string, fn func(*ModelDeployment) error) (ModelDeployment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ModelDeployment{}, fmt.Errorf("deploy store: begin update: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	dep, err := scanModelDeployment(tx.QueryRowContext(ctx, `SELECT
		id, name, preset_id, model_id, hf_repo, gpu_type, session_name, local_port, provider_id,
		status, stage_label, progress_pct, error, log_path, created_at, started_at, ready_at,
		stopped_at, last_health_at
		FROM model_deployments WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ModelDeployment{}, errStudioNotFound
		}
		return ModelDeployment{}, fmt.Errorf("deploy store: load deployment: %w", err)
	}
	if err := fn(&dep); err != nil {
		return ModelDeployment{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE model_deployments SET
		name = ?, status = ?, stage_label = ?, progress_pct = ?, error = ?, provider_id = ?,
		log_path = ?, started_at = ?, ready_at = ?, stopped_at = ?, last_health_at = ?
		WHERE id = ?`,
		dep.Name, dep.Status, dep.StageLabel, dep.ProgressPct, dep.Error, dep.ProviderID,
		dep.LogPath, dep.StartedAt, dep.ReadyAt, dep.StoppedAt, dep.LastHealthAt, id); err != nil {
		return ModelDeployment{}, fmt.Errorf("deploy store: save deployment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ModelDeployment{}, fmt.Errorf("deploy store: commit deployment: %w", err)
	}
	return dep, nil
}

func (s *studioStore) GetDeployment(ctx context.Context, id string) (ModelDeployment, error) {
	dep, err := scanModelDeployment(s.db.QueryRowContext(ctx, `SELECT
		id, name, preset_id, model_id, hf_repo, gpu_type, session_name, local_port, provider_id,
		status, stage_label, progress_pct, error, log_path, created_at, started_at, ready_at,
		stopped_at, last_health_at
		FROM model_deployments WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ModelDeployment{}, errStudioNotFound
		}
		return ModelDeployment{}, fmt.Errorf("deploy store: get deployment: %w", err)
	}
	return dep, nil
}

func (s *studioStore) ListDeployments(ctx context.Context, limit int) ([]ModelDeployment, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, preset_id, model_id, hf_repo, gpu_type, session_name, local_port, provider_id,
		status, stage_label, progress_pct, error, log_path, created_at, started_at, ready_at,
		stopped_at, last_health_at
		FROM model_deployments ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("deploy store: list deployments: %w", err)
	}
	defer rows.Close()
	out := make([]ModelDeployment, 0)
	for rows.Next() {
		d, err := scanModelDeployment(rows)
		if err != nil {
			return nil, fmt.Errorf("deploy store: scan deployment: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanModelDeployment(scanner interface{ Scan(...any) error }) (ModelDeployment, error) {
	var d ModelDeployment
	err := scanner.Scan(
		&d.ID, &d.Name, &d.PresetID, &d.ModelID, &d.HFRepo, &d.GPUType, &d.SessionName,
		&d.LocalPort, &d.ProviderID, &d.Status, &d.StageLabel, &d.ProgressPct, &d.Error,
		&d.LogPath, &d.CreatedAt, &d.StartedAt, &d.ReadyAt, &d.StoppedAt, &d.LastHealthAt,
	)
	if err != nil {
		return ModelDeployment{}, err
	}
	return d, nil
}

// MarkInterruptedDeploymentsFailed flips any deployment that was mid-launch
// when the gateway died to failed state so the UI can show a clear reason.
func (s *studioStore) MarkInterruptedDeploymentsFailed(ctx context.Context, reason string) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE model_deployments
		SET status = ?, error = ?, stopped_at = ?
		WHERE status IN (?, ?, ?, ?, ?)`,
		deployStatusFailed, reason, now,
		deployStatusQueued, deployStatusStartingGPU, deployStatusInstalling,
		deployStatusStartingServer, deployStatusConnecting)
	if err != nil {
		return 0, fmt.Errorf("deploy store: mark interrupted: %w", err)
	}
	return res.RowsAffected()
}
