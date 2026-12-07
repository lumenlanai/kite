package relay

import (
	"strings"

	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// AttentionKind is the only user-facing classification for a session waiting
// on a person. Raw tool/protocol names remain available to controlled debug
// logs and the internal SessionStore, but never drive UI or notification copy.
type AttentionKind string

const (
	AttentionInput    AttentionKind = "input"
	AttentionApproval AttentionKind = "approval"
	AttentionReview   AttentionKind = "review"
	AttentionAction   AttentionKind = "action"
	// AttentionDecision 是行动项目停在「等人拍板」时的档位：不是要输入一句话、不是批一条命令，
	// 而是要用户从领队给出的几个方向里选一个。
	AttentionDecision AttentionKind = "decision"
	// AttentionSettled 是「这场行动跑完了」。
	//
	// 🔴 它不是「需要处理」，但同样必须到得了人：一场行动可能跑几十分钟，用户不会一直盯着。
	// 跑完不说一声，等于要求他每隔几分钟回来看一眼——而那正是「把活交出去」本该消除的负担。
	AttentionSettled AttentionKind = "settled"
)

// attentionKindForBlockedTool is the single boundary from daemon-internal
// waiting markers to the public attention vocabulary. Unknown values fail
// closed to action and are never echoed.
func attentionKindForBlockedTool(tool string) AttentionKind {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "request_user_input":
		return AttentionInput
	case "approval":
		return AttentionApproval
	case "approval_or_question":
		return AttentionAction
	default:
		return AttentionAction
	}
}

// attentionCompatDetail keeps the deprecated detail field short and stable
// for older clients while avoiding raw tool names or dynamic question text.
func attentionCompatDetail(kind AttentionKind) string {
	switch kind {
	case AttentionInput:
		return "需要输入"
	case AttentionApproval:
		return "需要确认"
	case AttentionReview:
		return "需要评审"
	case AttentionDecision:
		return "需要你拍板"
	case AttentionSettled:
		return "已经跑完"
	default:
		return "需要处理"
	}
}

func attentionAgentLabel(agent string) string {
	if spec, ok := wire.VendorSpecByName(agent); ok {
		return spec.Display
	}
	if label := textx.SanitizeForNotify(agent, 24); label != "" {
		return label
	}
	return "智能体"
}

// attentionTarget 是「这条通知说的是哪个会话」的最小定位信息。
//
// 通知里**必须**答得出「哪个会话」（用户反馈）：此前正文恒为「点此返回会话继续。」这类
// 套话，用户在多机多会话下收到只能干瞪眼——不知道是哪台机器、哪个任务，也就无从判断该不该立刻去看。
// Machine 取用户自己起的显示名（退回 hostname），Session 取会话标题（首条任务派生 / 用户改名）。
type attentionTarget struct {
	Machine string
	Session string
	// Action 是「哪一场行动」。
	//
	// 🔴 定位不是只有会话一种。领队改成 headless 之后它没有会话，于是它发出的每一条等待通知
	// 都在 describe() 这里返回空串、被上游当成「说不清哪个会话」静默丢掉——用户那边一个字
	// 都收不到，行动就停在等他拍板上过夜。日志里有一行 warn，仅此而已。
	//
	// 一场行动完全说得清它是谁：它有名字。定位形态该跟着承载走，而不是让承载迁移之后
	// 把整条提醒链一起废掉。
	Action string
	// Codename 是会话所在的代号行动（牵线 J4），带分路时是「代号 · 路」。非空时通知标题用它打头：
	// 「牵线 · J 设计 需要你的输入」，而不是一个谁都认不出的「Claude Code 需要你的输入」。
	Codename string
}

// describe 拼出定位串：「PC-A · 修复领队会话」。全空才返回空串——调用方据此**放弃发送**。
func (t attentionTarget) describe() string {
	machine := textx.SanitizeForNotify(t.Machine, 24)
	session := textx.SanitizeForNotify(t.Session, 40)
	action := textx.SanitizeForNotify(t.Action, 40)
	// 行动是比会话更上位的定位：说得出是哪一场行动，就不必再提是哪把终端。
	if action != "" {
		if machine != "" {
			return machine + " · " + action
		}
		return action
	}
	switch {
	case machine != "" && session != "":
		return machine + " · " + session
	case machine != "":
		return machine
	default:
		return session
	}
}

// attentionSessionLabel 取会话标题，并剥掉标题里冗余的「<agent|vendor> · 」前缀。
//
// relay 给普通会话的默认标题形如「claude · myrepo」，而通知标题已经写着「Claude Code 需要你的输入」——
// 不剥就会变成「Claude Code 需要你的输入 / PC-A · claude · myrepo」，同一个 agent 说三遍。
// 这里按本会话真实的 agent/vendor 精确匹配剥离，不用正则去猜，绝不误伤用户自定义标题。
func attentionSessionLabel(sess Session) string {
	title := strings.TrimSpace(sess.Title)
	for _, prefix := range []string{strings.TrimSpace(sess.Agent), strings.TrimSpace(sess.Vendor)} {
		if prefix == "" {
			continue
		}
		if trimmed, ok := strings.CutPrefix(title, prefix+" · "); ok {
			title = strings.TrimSpace(trimmed)
		}
	}
	return title
}

// attentionTargetOf 从会话与机群注册表取定位信息。机器显示名优先用用户起的别名。
func (a *App) attentionTargetOf(sess Session) attentionTarget {
	target := attentionTarget{Session: attentionSessionLabel(a.withDisplayTitle(sess))}
	if t, ok := a.codenameTaskOfSession(sess); ok {
		target.Codename = t.Codename
		if lane := strings.TrimSpace(sess.TaskLane); lane != "" {
			target.Codename += " · " + lane
		}
	}
	if a.registry == nil || strings.TrimSpace(sess.MachineID) == "" {
		return target
	}
	if m, ok := a.registry.Get(sess.MachineID); ok {
		if name := strings.TrimSpace(m.DisplayName); name != "" {
			target.Machine = name
		} else {
			target.Machine = strings.TrimSpace(m.Hostname)
		}
	}
	return target
}

// attentionNotificationCopy is shared by notification-center writes, their
// optimistic WebSocket projection, and APNs/Android push dispatch.
//
// 正文一律是**定位信息**（哪台机器、哪个会话），不再是「点此返回会话继续」之类的零信息套话——
// 「点一下能回到会话」是通知本身就有的行为，不值得占用正文这唯一一行。
// target 为空（既无机器名也无会话标题）时返回空 title —— 调用方必须据此放弃发送，见 emitSessionAttention。
func attentionNotificationCopy(kind AttentionKind, agent string, target attentionTarget) (string, string) {
	body := target.describe()
	if body == "" {
		return "", ""
	}
	label := attentionAgentLabel(agent)
	if c := strings.TrimSpace(target.Codename); c != "" {
		label = c
	}
	var title string
	switch kind {
	case AttentionInput:
		title = label + " 需要你的输入"
	case AttentionApproval:
		title = label + " 需要你的确认"
	case AttentionReview:
		title = label + " 需要你的评审"
	case AttentionDecision:
		title = label + " 在等你拍板"
	case AttentionSettled:
		title = "会话已经跑完"
	default:
		title = label + " 对话需要处理"
	}
	return textx.SanitizeForNotify(title, 48), textx.SanitizeForNotify(body, pushBodyRunes)
}

func attentionDedupeKey(notifType, eventID, sessionID string) string {
	key := strings.TrimSpace(eventID)
	if key == "" {
		key = strings.TrimSpace(sessionID)
	}
	return "kite:attention:" + strings.TrimSpace(notifType) + ":" + key
}

// normalizeHistoricalBlockedNotification only repairs known internal markers
// on the session.blocked read path. Announcements and administrator-authored
// notifications of every other type are deliberately untouched.
func normalizeHistoricalBlockedNotification(n *notify.Notification) {
	if n == nil || n.Type != notify.TypeSessionBlocked {
		return
	}
	replacer := strings.NewReplacer(
		"request_user_input", "需要你的输入",
		"approval_or_question", "需要处理",
		"approval", "需要你的确认",
	)
	n.Title = replacer.Replace(n.Title)
	n.Body = replacer.Replace(n.Body)
}
