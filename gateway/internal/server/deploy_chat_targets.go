package server

import "context"

// ChatDeploymentTarget is the subset of a ready model deployment needed by the
// direct-chat driver ("CHAT" mode).
type ChatDeploymentTarget struct {
	ID      string
	Name    string
	ModelID string
	BaseURL string
	GPUType string
	Status  string
}

// ChatDeploymentTargets lists ready (or degraded/reconnecting) deployments.
func (s *Server) ChatDeploymentTargets() []ChatDeploymentTarget {
	if s.deploy == nil {
		return nil
	}
	deps, err := s.deploy.store.ListDeployments(context.Background(), 100)
	if err != nil {
		return nil
	}
	out := make([]ChatDeploymentTarget, 0, len(deps))
	for _, dep := range deps {
		if dep.Status != deployStatusReady && dep.Status != deployStatusDegraded {
			continue
		}
		out = append(out, ChatDeploymentTarget{
			ID:      dep.ID,
			Name:    dep.Name,
			ModelID: dep.ModelID,
			BaseURL: dep.LocalBaseURL(),
			GPUType: dep.GPUType,
			Status:  dep.Status,
		})
	}
	return out
}
