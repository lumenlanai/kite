package relay

import (
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// 多租授权底线：relay = RCE 级信任边界，公网上多个 account 用户共享同一
// relay，**任一登录用户都不得操控 / 读取 / 收到他人机器的会话与审批**。owner 维度的真源是
// authn.OwnerOf(machineID)（per-machine token 入册时绑的 account sub），本文件在其上提供：
//   - ownsMachine：写命令路由前的所有权守门（handleWebCommand）；
//   - machineIDsOwnedBy / sessionVisibleTo：读接口 / 广播按 owner 过滤。
//
// dev 逃生（与 enroll.go guardMachineOwner 同口径）：actor=="" 或 "web"（未配 account JWT 的
// 本地 / 测试逃生身份）不强制所有权——无真实身份时不隔离，避免本地拉不起来；生产 webAuth 必有
// 真实 sub，逃生路径在 prod 被 LoadConfig 关死。

// isDevEscapeActor 报告 actor 是否为 dev 逃生身份（无真实 account 身份，不做隔离）。
func isDevEscapeActor(actor string) bool {
	return ext.IsDevEscapeActor(actor)
}

// ownsMachine 报告 actor 是否有权操控 / 读取该机器：
//   - dev 逃生身份：恒 true（不隔离）；
//   - 机器无主（bootstrap / 未绑定 owner）：恒 true（无主机器人人可碰，与 guardMachineOwner 同口径）；
//   - 机器有主：仅 owner==actor 为 true。
//
// 注意与 guardMachineOwner 的差异：guardMachineOwner 是「防夺取」（无主可铸 token），本函数是
// 「操控 / 读取守门」；二者对「有主且非本人」都拒、对「无主 / 本人 / 逃生」都放，语义一致。
func (a *App) ownsMachine(actor, machineID string) bool {
	if isDevEscapeActor(actor) {
		return true
	}
	return a.machineVisibleTo(strings.TrimSpace(actor), machineID)
}

// machineVisibleTo 报告某机器对一个**真实身份** actor 可见（owner 匹配 / 真正无主 bootstrap /
// **命中 active 分享 grant**）。
//
// 分享放行：owner 把使用权交给 grantee（独立授权层，不改 token.Owner）。命中 active grant 的
// grantee 对该单台机可见——session/file/prompt 等读写路径据此放行（管理类 rename/scope/delete/再分享走
// guardMachineOwner 的**严格 OwnerOf**，grantee 天然被拒）。计数（max_machines）走 machineIDsOwnedStrict，
// 不含 grant，故被分享机不虚增 grantee 名额（AC-19/20）。
func (a *App) machineVisibleTo(actor, machineID string) bool {
	visible, err := a.machineVisibleToChecked(actor, machineID)
	return err == nil && visible
}

// machineVisibleToChecked preserves the difference between a truly unowned bootstrap
// machine and an unavailable owner store.  The former follows the documented open dev
// semantics; the latter must fail closed and can be retried by durable callers.
func (a *App) machineVisibleToChecked(actor, machineID string) (bool, error) {
	if machineID == "" {
		return false, nil
	}
	owner, ok, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		return false, err
	}
	if !ok {
		if a.hasTeamPolicy() {
			return false, nil
		}
		return true, nil // 无主机器（bootstrap / 未经 enroll 绑 owner）可见
	}
	if owner == actor {
		return true, nil
	}
	// 分享放行：grantee 命中该机 active grant → 可见。
	_, granted, err := a.activeShareGrant(strings.TrimSpace(actor), machineID)
	return granted, err
}

// machineIDsOwnedBy 返回 actor 可见的机器 ID 集合（owner 匹配 + 无主机器）。
// dev 逃生身份返回 (nil, false)，调用方据 ok=false 表示「不过滤、全量可见」。
func (a *App) machineIDsOwnedBy(actor string) (set map[string]struct{}, ok bool) {
	set, ok, _ = a.machineIDsOwnedByChecked(actor)
	return set, ok
}

func (a *App) machineIDsOwnedByChecked(actor string) (set map[string]struct{}, ok bool, err error) {
	return a.visibleMachineIDsChecked(actor)
}

// sessionVisibleTo 报告某会话对 actor 可见（其所属机器对 actor 可见）。
// dev 逃生身份恒可见；会话找不到所属机器（重启后未回填等）保守拒，避免越权读他人历史。
//
// 防御纵深 fail-close：根治是 mysqlAuthn 让 owner 跨重启存活，
// 重启后 machineVisibleTo 仍解得出 owner、跨租 replay 正常 404。但若跑非持久 authn（memAuthn）
// 重启后 owner 全丢，会话仍从 MySQL 回填 → machineVisibleTo 走「无主→恒公开」会把 A 重启前的
// transcript 泄露给 B。故对**跨重启幸存（hydrated）且其机器 owner 解不出**的会话 fail-close：
// 宁可本人也暂看不到（重连绑回 owner 后即恢复），也不跨租泄露。真正 live 的 bootstrap 会话
// （非 hydrated）不受影响，仍按 WS-A 既有「无主公开」语义。
func (a *App) sessionVisibleTo(actor, sessionID string) bool {
	sess, ok := a.sessions.Get(sessionID)
	if !ok {
		return isDevEscapeActor(actor)
	}
	return a.sessionVisibleToActor(actor, sess)
}

func sessionRequiresMachineOwner(sess Session) bool {
	return sess.MachineID != "" && (sess.Kind == wire.SessionKindShell || strings.HasPrefix(sess.Agent, "custom:"))
}

func (a *App) sessionVisibleToActor(actor string, sess Session) bool {
	if sessionRequiresMachineOwner(sess) {
		owner, err := a.ownsMachineStrictChecked(actor, sess.MachineID)
		return err == nil && owner && !isDevEscapeActor(actor)
	}
	if isDevEscapeActor(actor) {
		return true
	}
	_, owned, ownerErr := lookupMachineOwner(a.authn, sess.MachineID)
	if ownerErr != nil {
		return false
	}
	if !owned && a.sessions.WasHydrated(sess.ID) {
		// 持久会话但机器 owner 解不出（重启 owner 丢失）→ fail-close，不当公开。
		return false
	}
	return a.machineVisibleTo(strings.TrimSpace(actor), sess.MachineID)
}

// sessionAccessibleTo 报告某会话对 actor **可读写**：在机器级 sessionVisibleTo 之上
// 对 grantee 叠加会话级 scope 双校验——分享 scope 收窄须下沉到「看会话/发输入/收 PTY」路径，否则
// grantee 命中机器 grant 即能越 grant 的 workspace/agent 收窄读写该机任意会话（实时层越权根因）。
//
//   - 电脑终端和自定义智能体会话只对严格机主开放。
//   - 其余会话保持既有 dev、owner 与分享授权判定。
//   - 机器级不可见（sessionVisibleTo=false，含 hydrated owner 解不出 fail-close）→ false。
//   - owner / 无主机器 → true（owner 看自己机器上全部会话，含 grantee 起的；机器级已足够）。
//   - grantee（经 active grant 可见但非 owner）→ 会话 Workspace ∈ effectiveScope.Workspaces
//     且会话 agent ∈ effectiveScope.Agents 才放行（整机分享 = grant 空 Workspaces/Agents → 不限 → 放行，零回归）。
//   - 取不到会话 / 取不到 scope → fail-close 拒。
//
// 不直读 a.authn.ScopeOf——经 effectiveScope 单一收口（effectivescope_guard_test.go AST 守卫保持绿）。
func (a *App) sessionAccessibleTo(actor, sessionID string) bool {
	actor = strings.TrimSpace(actor)
	sess, ok := a.sessions.Get(sessionID)
	if !ok {
		return isDevEscapeActor(actor)
	}
	if sess.MachineID == "" && sess.ServerID != "" || !a.sessionVisibleToActor(actor, sess) {
		return false
	}
	if sessionRequiresMachineOwner(sess) || a.machineOwnerExempt(actor, sess.MachineID) {
		return true
	}
	allowed, err := a.sessionWithinEffectiveScope(actor, sess)
	return err == nil && allowed
}

// sessionWithinEffectiveScope is the active-credential execution gate for an
// existing session. sessionAccessibleTo deliberately exempts an owner from the
// grantee-only read filter so owners can still see retained history, but routes
// that execute work (file attachment and git probes/actions) must additionally
// prove that the machine has a readable active scope. This distinction keeps a
// revoked/removed machine tenant-bound without turning its retained projection
// into an executable capability, and preserves backend errors for retry.
func (a *App) sessionWithinEffectiveScope(actor string, sess Session) (bool, error) {
	scope, ok, err := a.effectiveScope(actor, sess.MachineID)
	if err != nil || !ok {
		return false, err
	}
	if len(scope.Workspaces) > 0 && !scope.AllowsWorkspace(sess.Workspace) {
		return false, nil
	}
	scopeKey := sess.Agent
	if sess.Kind == wire.SessionKindShell {
		scopeKey = wire.SessionKindShell
	}
	return scope.AllowsAgent(scopeKey), nil
}

// machineOwnerExempt 报告 actor 在机器级是否「已足够」、无需再做会话/路径级 scope 收窄：
//   - dev 逃生 → true（无隔离）；
//   - 无主机器（bootstrap/未绑 owner）→ true；
//   - 机器 owner 本人 → true（owner 看自己机器上一切，含 grantee 起的会话 / 浏览的目录）；
//   - grantee（非 owner）→ false（须再过 effectiveScope）。
//
// 用于 sessionAccessibleTo ② / filePathVisibleTo / getAudit 过滤：把「owner 机器级已足够」与「grantee
// 须会话/路径级再收窄」一处判定，避免对 owner 误施 fail-close（如审计条目引用的会话已被清出 store 时，
// owner 仍应可见其机器审计——只对 grantee 才 fail-close）。
func (a *App) machineOwnerExempt(actor, machineID string) bool {
	if isDevEscapeActor(actor) {
		return true
	}
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		return false
	}
	return !owned || owner == strings.TrimSpace(actor)
}

// filePathVisibleTo 报告某机器上一条**带工作区绝对路径**的文件/目录浏览响应对 actor 可见（[ BUG#2
// MEDIUM]）：响应侧按机器级广播会让收窄 grantee 被动收到 owner 浏览的 scope 外目录/文件树。
//   - 机器级不可见（ownsMachine=false）→ false；
//   - owner / dev / 无主 → true（机器级已足够）；
//   - grantee → 该绝对路径须落在 effectiveScope 内（空 scope = 整机分享 → 放行，零回归），fail-close。
//
// **仅用于响应侧带可判定绝对路径的浏览帧**（DirListResponse.Path / FileTreeResponse.Root）。无绝对路径的
// 文件内容响应（FileRead/FileGet 的 ContentB64/GetURL、FileWrite/FilePut 的相对 RelPath、FileOpResult）
// 不走此路——其响应侧收窄需 reqId→发起连接的投递模型重构，转 （见 PR 说明 / RK）。
func (a *App) filePathVisibleTo(actor, machineID, path string) bool {
	if !a.ownsMachine(actor, machineID) {
		return false
	}
	if a.machineOwnerExempt(actor, machineID) {
		return true
	}
	scope, ok, err := a.effectiveScope(actor, machineID)
	if err != nil || !ok {
		return false
	}
	if len(scope.Workspaces) > 0 && !scope.AllowsWorkspace(path) {
		return false
	}
	return true
}
