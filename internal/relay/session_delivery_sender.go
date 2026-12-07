package relay

import "github.com/lumenlanai/kite/wire"

// 发件方的可读身份（送达记录给网页看的 fromName / fromRole）。
// 记录里的 sender 是账号编号，只用来分账、不是给人看的；会话发来的消息在界面上说「谁发来的」，
// 靠这里按来源会话查出标题和角色。查不到的留空，由网页按 fromRole 出话，任何情况下都不回落到账号编号。
const (
	senderRoleHost    = "host"    // 来源会话是目标所在行动的主对话
	senderRoleMember  = "member"  // 与目标同一个行动的成员
	senderRoleSession = "session" // 其余会话
)

// deliverySender 回来源会话的标题与角色；不是会话发的（页面、系统）两个都为空。
func (a *App) deliverySender(d sessionDelivery) (name, role string) {
	if d.Origin == nil || d.Origin.Kind != wire.OriginSession || d.Origin.SessionID == "" {
		return "", ""
	}
	src, ok := a.sessions.Get(d.Origin.SessionID)
	if !ok {
		return "", senderRoleSession
	}
	name, role = a.sessionDisplayTitle(src), senderRoleSession
	dst, ok := a.sessions.Get(d.SessionID)
	if !ok {
		return name, role
	}
	srcTask, srcOK := a.codenameTaskOfSession(src)
	dstTask, dstOK := a.codenameTaskOfSession(dst)
	if srcOK && dstOK && srcTask.ID == dstTask.ID {
		if srcTask.MainSessionID == src.ID {
			return name, senderRoleHost
		}
		return name, senderRoleMember
	}
	return name, role
}

// withSender 给要对外的送达记录补上发件方的可读身份（不落库）。
func (a *App) withSender(d sessionDelivery) sessionDelivery {
	d.FromName, d.FromRole = a.deliverySender(d)
	return d
}

func (a *App) withSenders(rows []sessionDelivery) []sessionDelivery {
	out := make([]sessionDelivery, len(rows))
	for i, d := range rows {
		out[i] = a.withSender(d)
	}
	return out
}
