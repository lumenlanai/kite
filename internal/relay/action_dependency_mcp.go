package relay

import (
	"context"
	"encoding/json"

	"github.com/lumenlanai/kite/kit/jsonx"
)

// action_dependency_mcp.go —— 草稿先后依赖的 MCP 面（add_action_dependency / remove_action_dependency / list_action_dependencies）。
//
// 与网页同一批服务层方法（action_dependency.go）：身份落成 dossierActor、权限与状态检查都在服务层。
// 添加与去掉按依赖内容幂等（同一个依赖重复添加只留一行，去掉不存在的得到 dependency_not_found），所以不带幂等键。

func (a *App) agentAddDependency(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		DependsOn *dependencyInput `json:"dependsOn"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.DependsOn == nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	view, created, err := a.addActionDependency(ctx, c.Owner, a.dossierActorOf(c), t.ID, *p.DependsOn)
	if err != nil {
		return nil, err
	}
	status := "exists"
	if created {
		status = "added"
	}
	return map[string]any{"status": status, "actionId": t.ID, "dependency": view,
		"next": "依赖没满足时 launch_action 会得到 dependency_unmet；用 list_action_dependencies 看全部依赖的现状。"}, nil
}

func (a *App) agentRemoveDependency(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		DependencyID string `json:"dependencyId"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.DependencyID == "" {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	if err = a.removeActionDependency(ctx, c.Owner, a.dossierActorOf(c), t.ID, p.DependencyID); err != nil {
		return nil, err
	}
	return map[string]any{"status": "removed", "actionId": t.ID, "dependencyId": p.DependencyID}, nil
}

func (a *App) agentListDependencies(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p dossierTarget
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p)
	if err != nil {
		return nil, err
	}
	var views []dependencyView
	if t.codenameState() == actionStateDraft {
		if views, err = a.evaluateDependencies(ctx, t); err != nil {
			return nil, err
		}
	}
	view := newDependenciesView(views)
	return map[string]any{"actionId": t.ID, "state": t.codenameState(), "dependencies": view.Dependencies, "canLaunch": view.CanLaunch}, nil
}
