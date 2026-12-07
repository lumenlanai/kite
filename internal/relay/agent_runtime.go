package relay

import (
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

func copyInstallProgress(in *wire.AgentInstallProgress) *wire.AgentInstallProgress {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func copyInstallPlan(in *wire.AgentInstallPlan) *wire.AgentInstallPlan {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

// agentRuntimeUsable 判断这一家现在能不能用来起对话。不从请求空窗推导安装态。
//
// 「现在用的是哪一份」与「云鸢那份装到哪一步」是两件事，分开判断：
//   - DSH 只认云鸢装的那份（DS-T23），按安装状态判断；
//   - 其余各家现在用的是用户自己装的那份（daemon 报 InstallSource=self，或旧 daemon 没报来源）时，
//     只要 PATH 上探到了就能用——云鸢那份是 absent（从没点过）、正在装、还是装失败了都不影响它；
//   - 现在用的是云鸢装的那份（InstallSource=managed）时，按安装状态判断。
func agentRuntimeUsable(info AgentInfo) bool {
	if !installableVendor(info.Vendor) || info.InstallState == "" {
		return info.Installed
	}
	managedUsable := false
	switch info.InstallState {
	case wire.AgentInstallStateReady, wire.AgentInstallStateUpdating, wire.AgentInstallStateUpdateFailed:
		managedUsable = true
	}
	if wire.VendorOf(info.Vendor) == agents.SelfVendor {
		return managedUsable
	}
	switch info.InstallSource {
	case wire.AgentInstallSourceManaged:
		return managedUsable
	case wire.AgentInstallSourceSelf:
		return info.Installed
	}
	// 旧 daemon 没报来源：受管那份可用，或 PATH 上有用户自己装的那份，都算能用。
	return managedUsable || info.Installed
}

// scoped 快照已经完成 owner/share/scope 投影；不为无权限机器恢复安装事实。
func (a *App) projectAgentRuntimeSnapshot(snapshot fleetSnapshot, runtimeV1 bool) fleetSnapshot {
	if runtimeV1 {
		for i := range snapshot.Machines {
			m := &snapshot.Machines[i]
			if m.Owned && m.SupportedAgents != nil {
				previous := m.SupportedAgents
				m.SupportedAgents = a.buildSupportedAgents(m.ID, m.ReportedAgents, true)
				// Runtime installation projection must preserve the already
				// owner-scoped key answer and relay-authored launch shape.
				for j := range m.SupportedAgents {
					for _, old := range previous {
						if old.Vendor == m.SupportedAgents[j].Vendor {
							m.SupportedAgents[j].KeySupport = old.KeySupport
							m.SupportedAgents[j].KeyResult = old.KeyResult
							if old.OneShot != nil {
								m.SupportedAgents[j].OneShot = old.OneShot
							}
							break
						}
					}
				}
			}
		}
	}
	return snapshot
}
