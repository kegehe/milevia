package app

import (
	"context"

	"errors"
	"runtime"
	"strings"

	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

// Runner identity is the management namespace, not necessarily the execution
// environment: a WSL runner can address both Linux and mounted Windows projects.
// A route is frozen independently of project paths and contains no credentials.
type workspaceGuardRoute struct {
	Key         string         `json:"key"`
	RunnerID    string         `json:"runnerId"`
	Environment agentTargetEnv `json:"environment"`
}

const workspaceGuardRoutePrefix = "supervision-route-v1:"

func (s *Server) projectWorkspaceGuardRoute(p Project) workspaceGuardRoute {
	id := p.RunnerID
	if id == "" {
		id = p.Runner
	}
	if id == "" {
		id = s.localRunnerID()
	}
	return newWorkspaceGuardRoute(id, s.resolveAgentTargetEnv(id, p.Path))
}

func newWorkspaceGuardRoute(id string, environment agentTargetEnv) workspaceGuardRoute {
	route := workspaceGuardRoute{RunnerID: id, Environment: environment}
	route.Key = workspaceGuardRoutePrefix + sha256Hex(mustJSON([]string{id, string(route.Environment)}))
	return route
}

func (route workspaceGuardRoute) local() bool {
	return isLocalRunnerID(route.RunnerID) && ((runtime.GOOS == "windows") == (route.Environment == agentTargetEnvWindows))
}

func (s *Server) migrateWorkspaceGuardRoutes(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `create table if not exists supervision_target_routes (
	 connection_key text primary key, runner_id text not null, environment text not null,
	 unique(runner_id,environment)
	)`)
	return err
}

func loadWorkspaceGuardRoute(ctx context.Context, q sqlQueryer, key string) (workspaceGuardRoute, error) {
	route := workspaceGuardRoute{Key: key}
	err := q.QueryRowContext(ctx, `select runner_id,environment from supervision_target_routes where connection_key=?`, key).Scan(&route.RunnerID, &route.Environment)
	if err == nil && (route.RunnerID == "" || key != workspaceGuardRoutePrefix+sha256Hex(mustJSON([]string{route.RunnerID, string(route.Environment)})) || route.Environment != agentTargetEnvWindows && route.Environment != agentTargetEnvWSL && route.Environment != agentTargetEnvRemote) {
		return route, targetexec.ErrConflict
	}
	return route, err
}

func (s *Server) workspaceGuardRouteRunner(ctx context.Context, key string) (AgentRunner, string, error) {
	if !strings.HasPrefix(key, workspaceGuardRoutePrefix) {
		runner, ok := s.runnerRegistry.get(key)
		if !ok {
			return nil, "", errors.New("项目目标 Runner 尚未连接或注册")
		}
		return runner, key, nil // Existing sessions retain their exact old mapping.
	}
	route, err := loadWorkspaceGuardRoute(ctx, s.db, key)
	if err != nil {
		return nil, "", err // A missing routed identity must not fall back locally.
	}
	switch route.Environment {
	case agentTargetEnvRemote:
		runner, ok := s.runnerRegistry.get(route.RunnerID)
		if !ok {
			return nil, "", errors.New("项目目标 Runner 尚未连接或注册")
		}
		if _, ok := runner.(*sshRunner); !ok {
			return nil, "", targetexec.ErrConflict
		}
		return runner, route.RunnerID, nil
	case agentTargetEnvWindows:
		if runtime.GOOS == "windows" {
			// Native sessions use their existing local driver, not a second owner.
			return nil, "", errSupervisionProcessUnsupported
		}
		if !isLocalRunnerID(route.RunnerID) && route.RunnerID != "windows-local" {
			return nil, "", targetexec.ErrConflict
		}
		return s.windowsAgentRunner(), "windows-local", nil
	case agentTargetEnvWSL:
		if runtime.GOOS != "windows" || route.RunnerID != "wsl-local" {
			return nil, "", errSupervisionProcessUnsupported
		}
		runner := s.wslAgentRunner()
		if runner == nil {
			return nil, "", errors.New("项目 WSL 目标尚未连接")
		}
		return runner, "wsl-local", nil
	}
	return nil, "", targetexec.ErrConflict
}
