package relay

import "strings"

// ── 每台机器的「默认工作目录」覆盖 ─────────────────────────────────────────
//
// 机器自己上报的目录来自 daemon 的环境变量（缺省是家目录），网页和智能体都改不了它。这里让用户在 relay 侧
// 给每台机器指定一个默认目录：不改 daemon，旧 daemon 照常可用——凡是「没说在哪个目录」的入口都由 relay 补上
// 一个明确的路径，daemon 收到的永远是显式 workspace。
//
// 取值规则（resolveDefaultWorkspace）：
//   - 用户没设：沿用机器上报的目录，行为与此前完全一致。
//   - 用户设了，且落在「可访问的目录」白名单内（白名单为空=不限）：用用户设的。
//   - 用户设了，但白名单后来收窄、容不下它：回落到机器上报的目录，并标 stale 让机器设置里提示。
//
// 显式传了 workspace 的入口一律不动；只补空的。

const (
	// WorkspaceSourceCustom / WorkspaceSourceMachine 是机群快照里 workspaceSource 的取值（界面据此说明目录是谁定的）。
	machineWorkspaceCustom  = "custom"
	machineWorkspaceMachine = "machine"
)

// resolveDefaultWorkspace 在「机器上报的目录」与「用户设的目录」之间定出生效值。
func resolveDefaultWorkspace(reported string, scope MachineScope) (path, source string, stale bool) {
	reported = strings.TrimSpace(reported)
	custom := strings.TrimSpace(scope.DefaultWorkspace)
	if custom == "" {
		return reported, machineWorkspaceMachine, false
	}
	if scope.AllowsWorkspace(custom) {
		return custom, machineWorkspaceCustom, false
	}
	return reported, machineWorkspaceMachine, true
}

// applyDefaultWorkspaceView 把生效值与来源写进机群快照里的一台机器（Workspace 即生效值）。
func applyDefaultWorkspaceView(m *Machine, scope MachineScope) {
	reported := m.Workspace
	path, source, stale := resolveDefaultWorkspace(reported, scope)
	m.Workspace = path
	m.WorkspaceSource = source
	m.DefaultWorkspace = strings.TrimSpace(scope.DefaultWorkspace)
	m.DefaultWorkspaceStale = stale
	if source == machineWorkspaceCustom {
		m.ReportedWorkspace = strings.TrimSpace(reported)
	}
}

// defaultWorkspaceFor 返回该机现在生效的默认工作目录（用户设的优先，否则机器上报的）。查不到返回 ""。
func (a *App) defaultWorkspaceFor(machineID string) string {
	reported := ""
	if m, ok := a.registry.Get(machineID); ok {
		reported = m.Workspace
	}
	scope, _, err := lookupMachineScope(a.authn, machineID)
	if err != nil {
		scope = MachineScope{}
	}
	path, _, _ := resolveDefaultWorkspace(reported, scope)
	return path
}

// withDefaultWorkspace 给「没说在哪个目录」的入口补上默认目录；调用方显式给了就原样返回。
func (a *App) withDefaultWorkspace(machineID, workspace string) string {
	if strings.TrimSpace(workspace) != "" {
		return workspace
	}
	return a.defaultWorkspaceFor(machineID)
}

// validDefaultWorkspace 判断一个目录能不能被设为默认工作目录：绝对路径，并落在「可访问的目录」之内（为空 = 不限）。
func validDefaultWorkspace(dir string, accessible []string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" || len(dir) > 512 {
		return false
	}
	if _, ok := cleanPortableWorkspacePath(dir); !ok {
		return false
	}
	return MachineScope{Workspaces: accessible}.AllowsWorkspace(dir)
}
