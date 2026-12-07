package relay

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// machine_update_notice.go —— 派发成员时，说清目标电脑的接入程序还没更新。
//
// 会话里能用的云鸢工具由那台电脑上的接入程序在会话连上时给出，跟接入程序的版本走，不跟云鸢服务端的版本走。
// 更新会等那台电脑上的会话全部结束才落地——主持常驻的电脑因此可能一直停在旧版本，
// 在它上面派出的成员看不到新工具，却没有任何地方说一声。预览与派发结果里写清是哪台、停在哪个版本、在等什么，
// 由主持决定改派到已更新的电脑，或让用户先更新这一台。

// machineUpdateNotice 返回目标电脑「该更新而未更新」的说明；已是目标版本、离线、查不到、没开自动更新时返回 nil。
func (a *App) machineUpdateNotice(machineID string) map[string]any {
	if a.registry == nil || machineID == "" {
		return nil
	}
	m, ok := a.registry.Get(machineID)
	if !ok || !m.Online {
		return nil
	}
	a.populateMachineUpdateView(&m, time.Now())
	target := a.upgradePendingTargetFor(&m)
	if target == "" {
		return nil
	}
	out := map[string]any{
		"machineId":       m.ID,
		"name":            machineName(m),
		"currentVersion":  m.DaemonVersion,
		"targetVersion":   target,
		"waitingForKnown": m.UpgradeBlockersKnown,
		// 在这台电脑上新开的会话看不到新版本才有的工具；要先更新，用 update_machine（先预览后确认）。
		"effect":      "member_tools_may_be_missing",
		"updateState": m.UpdateState,
	}
	if m.UpdateState == "scheduled" && m.UpdateScheduledUntil != nil {
		out["scheduled"] = map[string]any{"target": target, "until": m.UpdateScheduledUntil.UTC().Format(time.RFC3339)}
	}
	n, known := upgradeWaitingCount(m)
	out["waitingForKnown"] = known
	if known { // 活动来源未知时不能把缺省值当成 0
		out["waitingForRunningSessions"] = n
		out["waitingFor"] = upgradeBlockerRows(m.UpgradeBlockers)
	}
	if since, ok := a.upgradeWaiting.sinceOf(m.ID, target); ok {
		out["waitingSince"] = since.UTC().Format(time.RFC3339)
	}
	return out
}

// withMachineUpdateNotice 把说明并进一个派发结果；结果不是对象、或这台电脑不需要更新时原样返回。
// 复制一份再写：结果可能是幂等记录里的同一个对象，不能改它。
func (a *App) withMachineUpdateNotice(res any, machineID string) any {
	notice := a.machineUpdateNotice(machineID)
	if notice == nil {
		return res
	}
	m := decodeJournalResult(res)
	if len(m) == 0 {
		return res
	}
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out["machineUpdateNeeded"] = notice
	if scheduled, ok := notice["scheduled"]; ok {
		out["machineUpdateScheduled"] = scheduled
	}
	return out
}

// upgradeBlockerRows 把更新阻塞清单写成给智能体看的行（非 nil，空清单序列化成 []）。
func upgradeBlockerRows(blockers []wire.UpgradeBlocker) []map[string]string {
	rows := make([]map[string]string, 0, len(blockers))
	for _, b := range blockers {
		row := map[string]string{"reason": b.Reason}
		if b.SessionID != "" {
			row["sessionId"] = b.SessionID
		}
		if b.JobID != "" {
			row["jobId"] = b.JobID
		}
		rows = append(rows, row)
	}
	return rows
}
