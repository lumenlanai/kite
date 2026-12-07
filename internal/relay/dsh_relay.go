package relay

import (
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// DSH（DeepSeek Harness）在 relay 上的共用部分（P3）：哪些会话算「走 ACP 的 DSH」、哪些开关按它打开。
// 判据只有一条：厂商是 DSH，并且 relay 在新建或续接时给它定的承载是 acp。旧路径上的 DSH（旧机器、
// 只合了 relay 没合 daemon）承载为空，所有 DSH 专属行为一概不生效，走原来的路。

const (
	dshMigrationNameRelay = "0215_dsh_relay_shared.sql"

	// 送达行的原因码：只在 relay 内部与 MCP 回执里出现。
	deliveryReasonExpiring    = "expiring"             // 到期了，已让 daemon 撤回，等它给权威结果
	deliveryReasonProvisional = "timeout_provisional"  // 撤回后 2 分钟仍无回执，暂定为超时；迟到的回执可以覆盖
	deliveryReasonReplacedPro = "replaced_provisional" // 暂定超时的行被用户重发顶替了；迟到的回执仍更新它的结果，但不再展示

	// expiringGrace：撤回发出后等 daemon 回执的时间。到点仍无回执才落暂定超时。
	expiringGrace = 2 * time.Minute

	// 续接请求的有效期：超过它仍没收到匹配的 SessionStarted，就清掉 pending，会话保持已结束。
	pendingResumeTTL = 10 * time.Minute

	// resumeIncompleteCode 是「续接没有完成」的稳定码，网页按码查文案（P4）。
	resumeIncompleteCode = "resume_incomplete"
)

const dshRelayMigrationName = dshMigrationNameRelay

// isDSHVendor 判断一个 vendor / 别名是不是 DSH。
func isDSHVendor(vendorOrAgent string) bool { return ext.IsDSHVendor(vendorOrAgent) }

// dshACPSession：这个会话是走 ACP 承载的 DSH。
func dshACPSession(s Session) bool {
	return isDSHVendor(s.Vendor) && isACPSession(s)
}

func isACPSession(s Session) bool {
	return s.Transport == wire.SessionTransportACP
}

func acpWaitCarrier(s Session) string {
	if dshACPSession(s) {
		return ext.DSHVendor
	}
	return "acp"
}

func isACPWaitCarrier(carrier string) bool {
	return carrier == "acp" || carrier == ext.DSHVendor
}

// acceptsDelivery is the shared carrier predicate. Callers still enforce kind,
// authorization, capability and lifecycle gates.
func acceptsDelivery(s Session) bool {
	return s.TUI || isACPSession(s)
}

// attendedSession describes an interactive agent session, not a shell or an
// unattended action process. Identity and ownership are checked separately.
func attendedSession(s Session) bool {
	return s.Kind != wire.SessionKindShell && s.ActionRole == "" && (s.TUI || isACPSession(s))
}

// deadlineInherit applies the relay's admission deadline to every carrier.
func deadlineInherit(_ Session) bool { return true }

// machineDeclaresDSHACP：这台机器的 daemon 声明了能以 ACP 承载 DSH。
func (a *App) machineDeclaresDSHACP(machineID string) bool {
	return a.hub != nil && machineID != "" && a.hub.DaemonSupportsDSHACP(machineID)
}

// vendorOneShot 是「这一家只能一次性任务执行」的判据，已把机器能力算进去：
// DSH 在声明了 ACP 能力位的机器上能做成员（会话可续接、能交报告），不再是一次性形态。
// acp 为 false（没声明、读不到）时回落到登记表里的静态值，所以旧机器的行为一点不变。
func vendorOneShot(agent string, machineACP bool) bool {
	spec, known := wire.VendorSpecByName(agent)
	if !known || !spec.OneShotTask {
		return false
	}
	if machineACP && isDSHVendor(agent) {
		return false
	}
	return true
}

// dshUpdateRequiredMessage 是 dsh_update_required 回到网页与智能体的那句话：说用户能做的事，不出现内部名词。
const dshUpdateRequiredMessage = "这台电脑上的云鸢接入程序需要先更新，才能用 DeepSeek 做这件事。更新后重试即可。"

// dshStartTransport 定新建会话时 DSH 的承载（只有 relay 说了算，客户端传的 Transport 一律不采信）：
// 机器声明了 ACP 能力就走 acp；没声明就保持原样（空 = 旧路径）。只有 ACP 才有的功能（选模型、选思考深度）
// 落到没声明的机器上，返回 dsh_update_required——普通新建不受影响。非 DSH 原样返回客户端的值。
func (a *App) dshStartTransport(start wire.SessionStart) (wire.SessionTransport, string) {
	if start.Kind == wire.SessionKindShell || !isDSHVendor(start.Agent) {
		return start.Transport, ""
	}
	if a.machineDeclaresDSHACP(start.MachineID) {
		return wire.SessionTransportACP, ""
	}
	if start.Model != "" || start.Effort != "" {
		return "", wire.DSHUpdateRequired
	}
	return "", ""
}

func (a *App) acpModelRow(machineID, agent string) bool {
	return !isDSHVendor(agent) && a.machineAgentUsesACP(machineID, agent)
}

func (a *App) acpModelSelectable(machineID, agent string) bool {
	return a.acpModelRow(machineID, agent) && a.hub.DaemonSupportsACPModel(machineID)
}

func (a *App) machineAgentUsesACP(machineID, agent string) bool {
	if a.hub == nil || a.registry == nil || !a.hub.DaemonSupportsACP(machineID) {
		return false
	}
	info, ok := a.reportedAgentInfo(machineID, agent)
	return ok && info.Caps != nil && info.Caps.ACP
}

// Select the interactive carrier from both the machine capability and the agent row.
func (a *App) acpStartTransport(start wire.SessionStart) (wire.SessionTransport, string) {
	if start.Kind == wire.SessionKindShell {
		return start.Transport, ""
	}
	if a.machineAgentUsesACP(start.MachineID, start.Agent) {
		return wire.SessionTransportACP, ""
	}
	if isDSHVendor(start.Agent) {
		return a.dshStartTransport(start)
	}
	if start.Transport == wire.SessionTransportACP {
		return "", "transport_unsupported"
	}
	return start.Transport, ""
}

// vendorOneShotOn 回答某台机器上这一家是不是一次性任务形态。成员派活、行动工单、执行体的各道门都经它。
// 领队的门（leadAgentCannotOrchestrate / leadTargetCapable）不经它：领队走 headless，DSH 在那里仍是一次性的。
func (a *App) vendorOneShotOn(machineID, agent string) bool {
	if a.machineAgentUsesACP(machineID, agent) {
		return false
	}
	return vendorOneShot(agent, a.machineDeclaresDSHACP(machineID))
}
