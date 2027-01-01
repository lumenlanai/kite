package relay

import (
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 谁能答一个终端菜单，只在这里判。网页本人什么都能答；应用里的本人能点列出的项和「拒绝」；
// 智能体与其他委托方只能点普通命令里不扩大权限的项，以及与命令审批无关的菜单。

const menuReasonUserConfirmation = "user_confirmation_required"

// menuAnswerGate 返回拒绝原因码，空串表示放行。menu / shown 是会话此刻停着的菜单帧；
// legacy 表示那台电脑不打审批标记，命令审批靠编号与选项形状认。看标记，不看 options 是否为空。
func menuAnswerGate(origin *wsConn, cmd wire.TermMenuSelect, menu wire.TermMenu, shown, legacy bool) string {
	if origin != nil && !origin.delegated {
		return ""
	}
	// Codex 的接口授权卡没有自己的菜单帧，维持原状。其余编号都要和此刻的帧对得上。
	codex := strings.HasPrefix(cmd.MenuID, "conv:codex:")
	hook := strings.HasPrefix(cmd.MenuID, wire.ConvPermissionMenuPrefix)
	// 应用里的本人：委托连接，但能读待决项且能写对话。
	owner := origin != nil && origin.decisionApp && origin.appWrite
	// 旧电脑发不出对话卡编号：应用里的本人照旧按此刻的帧看项（那边没有审批标记可借错，写入前电脑端还会核对编号）。
	oldCard := legacy && owner && !hook && strings.HasPrefix(cmd.MenuID, "conv:") && !strings.HasSuffix(cmd.MenuID, ":manual")
	same := shown && (codex || oldCard || menuFrameMatches(cmd.MenuID, menu))
	// 对不上或没有帧（刚换框、服务端刚重启帧还没到）：不借用任何标记或选项。
	if !same && !codex {
		if owner && hook {
			return wire.MenuReasonConfirmRequired
		}
		return menuReasonUserConfirmation
	}
	listed := -1
	var approval *wire.TermApproval
	if same {
		listed = slices.IndexFunc(menu.Options, func(o wire.TermMenuOption) bool { return o.Index == cmd.OptionIndex })
		approval = menu.Approval
	}
	unlisted := same && (len(menu.Options) == 0 || listed < 0)
	// 旧电脑上的命令审批：对智能体按认不出处理。
	oldApproval := legacy && approval == nil && (hook || same && looksLikeApproval(menu))
	if owner {
		// 同一框里唯一的那个「拒绝」，不看风险直接过。
		if approval != nil && approval.DenyIndex != nil && *approval.DenyIndex == cmd.OptionIndex && len(cmd.Picks) == 0 {
			return ""
		}
		switch {
		case !unlisted && (approval == nil || approval.Risk == wire.ApprovalRiskNormal):
			return ""
		case hook:
			// 只有每次等待随机生成的编号能做逐笔确认；终端菜单的编号由内容算出、会重复。
			return wire.MenuReasonConfirmRequired
		}
		return menuReasonUserConfirmation
	}
	if unlisted || oldApproval || approval != nil && (approval.OwnerOnly || listed >= 0 && menu.Options[listed].Widens) {
		return menuReasonUserConfirmation
	}
	return ""
}

// menuFrameMatches：点的编号和菜单帧是不是同一框。终端菜单与钩子卡认 MenuID，对话卡认帧里带的卡编号。
func menuFrameMatches(menuID string, m wire.TermMenu) bool {
	return menuID == m.MenuID || m.ConvMenuID != "" && menuID == m.ConvMenuID
}

// looksLikeApproval：至少一个以 Yes 开头、至少一个以 No 开头，且帧里没有提问菜单的结构标记。
func looksLikeApproval(m wire.TermMenu) bool {
	starts := func(prefix string) bool {
		return slices.ContainsFunc(m.Options, func(o wire.TermMenuOption) bool { return strings.HasPrefix(o.Label, prefix) })
	}
	return !menuIsQuestion(m) && starts("Yes") && starts("No")
}

// menuOwnerOnly：智能体读到菜单时就知道要不要请用户本人来。
func (a *App) menuOwnerOnly(machineID string, m wire.TermMenu) bool {
	if len(m.Options) == 0 {
		return true
	}
	if m.Approval != nil {
		return m.Approval.OwnerOnly
	}
	return (a.hub == nil || !a.hub.DaemonSupportsMenuApproval(machineID)) && (strings.HasPrefix(m.MenuID, wire.ConvPermissionMenuPrefix) || looksLikeApproval(m))
}

// selectTermMenuAs 应答 PTY 会话里探测到的选项菜单：路由 daemon 注入按键，daemon 注入前按
// menuId 重探防过期。网页 term.menu.select 与 MCP answer_session_menu 同一处判定。
// 补齐与 term.input 相同的两道门：到期锁输入、跨机观察镜像只读期——点选本质就是注入按键，
// 此前少这两道，等于从菜单这一侧绕过了按键那一侧的闸。
func (a *App) selectTermMenuAs(actor string, origin *wsConn, cmd wire.TermMenuSelect) string {
	if code := checkTermMenuPayload(cmd); code != "" {
		return code
	}
	machineID, ok := a.sessions.MachineOf(cmd.SessionID)
	if !ok {
		return "not_found"
	}
	// 会话级 scope：term.menu.select 是会话级写（注入按键），grantee 不得对 grant 外会话点选。
	if !a.ownsMachine(actor, machineID) || !a.sessionAccessibleTo(actor, cmd.SessionID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.menu.select")
		return "not_found"
	}
	if !a.activeSessionExecutionAllowed(actor, cmd.SessionID, "term.menu.select") || !a.allowSessionInput(actor, machineID, cmd.SessionID) {
		return "execution_denied"
	}
	if owner, isMirror := a.attaches.mirrorInputOwner(cmd.SessionID); isMirror && owner != attachInputUser {
		return "observe_only"
	}
	// 确认票只在这里用：取出即清空，不转给电脑，不进日志。
	token := cmd.Confirm
	cmd.Confirm = ""
	m, shown := a.currentSessionMenu(cmd.SessionID)
	legacy := a.hub == nil || !a.hub.DaemonSupportsMenuApproval(machineID)
	code := menuAnswerGate(origin, cmd, m, shown, legacy)
	if code == wire.MenuReasonConfirmRequired {
		code = a.confirmMenuAnswer(actor, cmd, token)
	}
	if code != "" {
		a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: actor, MachineID: machineID, SessionID: cmd.SessionID, Result: "denied", Detail: "channel=menu reason=" + code})
		// 旧版应用不认得这两个码：回它认得的「没有提交」，按钮才会解锁。
		if origin != nil && origin.decisionApp && !origin.deviceConfirmCap {
			return "execution_denied"
		}
		return code
	}
	a.noteUserTouchedSession(cmd.SessionID) // 鉴权都过了：用户在答菜单
	f, err := wire.NewFrame(wire.TypeTermMenuSelect, cmd)
	if err != nil {
		return "internal"
	}
	if !a.routeToDaemon(machineID, f) {
		return "machine_offline"
	}
	return ""
}
