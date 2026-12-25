package admin

import (
	"context"
	"errors"
	"time"

	"github.com/yourname/dayz-killfeed/internal/health"
	"github.com/yourname/dayz-killfeed/internal/server"
)

var errLeaderboardRefreshUnavailable = errors.New("leaderboard refresh is not available")

type Service struct {
	state               *server.State
	registry            *health.Registry
	workers             *health.WorkerRegistry
	linkDiagnostics     func(context.Context) map[string]any
	presenceDiagnostics func(context.Context) map[string]any
	pipelineDiagnostics func(context.Context) map[string]any
	leaderboardRefresh  func(context.Context) error
	admSourceScan       func(context.Context) (map[string]any, error)
	workerEvidence      func(context.Context) WorkerEvidence
	started             time.Time
}

func NewService(state *server.State, registry *health.Registry) *Service {
	return &Service{state: state, registry: registry, started: time.Now()}
}
func (s *Service) SetWorkers(w *health.WorkerRegistry)                        { s.workers = w }
func (s *Service) SetLinkDiagnostics(fn func(context.Context) map[string]any) { s.linkDiagnostics = fn }
func (s *Service) SetPresenceDiagnostics(fn func(context.Context) map[string]any) {
	s.presenceDiagnostics = fn
}
func (s *Service) SetPipelineDiagnostics(fn func(context.Context) map[string]any) {
	s.pipelineDiagnostics = fn
}
func (s *Service) SetLeaderboardRefresh(fn func(context.Context) error) { s.leaderboardRefresh = fn }
func (s *Service) SetADMSourceScan(fn func(context.Context) (map[string]any, error)) {
	s.admSourceScan = fn
}

var errADMSourceScanUnavailable = errors.New("ADM source scan is not available")

// RunADMSourceScan runs the live ADM source scan. This is a slow (~30s)
// operation and is intentionally excluded from Status()/Diagnostics().
func (s *Service) RunADMSourceScan(ctx context.Context) (map[string]any, error) {
	if s == nil || s.admSourceScan == nil {
		return nil, errADMSourceScanUnavailable
	}
	return s.admSourceScan(ctx)
}

// RefreshLeaderboard triggers an immediate manual leaderboard refresh, reusing
// the same scheduler used for the automatic 3-hour refresh.
func (s *Service) RefreshLeaderboard(ctx context.Context) error {
	if s == nil || s.leaderboardRefresh == nil {
		return errLeaderboardRefreshUnavailable
	}
	return s.leaderboardRefresh(ctx)
}
func (s *Service) Status(ctx context.Context) map[string]any {
	return s.StatusWith(ctx, "link_diagnostics", "presence_diagnostics", "pipeline_diagnostics")
}

// StatusWith is Status with only the named diagnostic sections
// ("link_diagnostics", "presence_diagnostics", "pipeline_diagnostics"); those
// query the database and Discord, the rest is in memory.
func (s *Service) StatusWith(ctx context.Context, sections ...string) map[string]any {
	want := func(name string) bool {
		for _, section := range sections {
			if section == name {
				return true
			}
		}
		return false
	}
	out := map[string]any{"uptime": time.Since(s.started).String()}
	if s.state != nil {
		runtime := s.state.Snapshot()
		s.applyWorkerEvidence(ctx, runtime)
		out["runtime"] = runtime
	}
	if s.registry != nil {
		out["health"] = s.registry.Snapshot()
	}
	if s.workers != nil {
		out["workers"] = s.workers.Snapshot(30 * time.Second)
	}
	if s.linkDiagnostics != nil && want("link_diagnostics") {
		out["link_diagnostics"] = s.linkDiagnostics(ctx)
	}
	if s.presenceDiagnostics != nil && want("presence_diagnostics") {
		out["presence_diagnostics"] = s.presenceDiagnostics(ctx)
	}
	if s.pipelineDiagnostics != nil && want("pipeline_diagnostics") {
		out["pipeline_diagnostics"] = s.pipelineDiagnostics(ctx)
	}
	return out
}
func (s *Service) Diagnostics(ctx context.Context) map[string]any { return s.Status(ctx) }
