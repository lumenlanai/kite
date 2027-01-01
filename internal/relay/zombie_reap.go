package relay

import (
	"strings"

	"go.uber.org/zap"
)

// 历史遗留重复僵尸条收尸。
//
// 根因（用户反馈：移除机器重加后存机器设置报「无有效接入凭证」404）：早期无指纹随机 uuid / 曾丢 keyring 的
// 机器会在 registry 留下与指纹派生条**不同 machine_id** 的离线条。这类条 token 已吊销/无效 → `OwnerOf`
// 解不出 owner → `machineVisibleTo` 把它当「无主机器」对所有人可见 → 用户点进它存 scope 时 `UpdateScope`
// 找不到未吊销 token → 404。web 侧 `dedupeMachines` 只在显示层隐藏（孪生在线 + hostname 一致才生效），
// 孪生当前不在线 / hostname 不符即失效、僵尸暴露。enroll 自 #371 已用稳定指纹恒等 id，**源头不再产新僵尸**；
// 缺的是对**历史遗留**僵尸的服务端清理——本文件补上。
//
// 安全铁律：**绝不收有未吊销 token 的机器**（可能是他人的活机 / 本机规范条）。四条判据全满足才收。

// reapHostnameZombies 在一台机器入册后，收掉与它**同一物理机的历史遗留重复僵尸条**。keepID = 刚入册的规范
// machine_id（不动它）；hostname = 入册机 hostname（同机比对键）；owner = 入册者（仅审计留痕）。返回收了几条。
//
// 判据（保守，宁漏不误伤，全满足才收）：
//   - `m.ID != keepID`：不误删刚发 token 的规范条；
//   - `!m.Online`：在线机不动（活机必有 token，双保险）；
//   - `m.Hostname` 非空且与入册机同（大小写不敏感）：同一物理机的强信号；空 hostname 不收，避免误伤；
//   - `ScopeOf(m.ID)` !ok：**无未吊销 token**——铁律，有有效 token 的一律不收（活机 / 他人机）。
func (a *App) reapHostnameZombies(keepID, hostname, owner string) int {
	host := strings.TrimSpace(hostname)
	if host == "" {
		return 0 // 无 hostname 无从比对，稳妥不收
	}
	reaped := 0
	for _, m := range a.registry.List() {
		if m.ID == keepID || m.Online || m.Retired {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(m.Hostname), host) {
			continue
		}
		_, hasToken, scopeErr := lookupMachineScope(a.authn, m.ID)
		if scopeErr != nil {
			a.log.Warn("kite-relay: 收尸跳过——无法确认候选机是否仍有有效 token",
				zap.String("machine", m.ID), zap.Error(scopeErr))
			continue // 后端故障绝不能冒充「无 token」并触发不可逆删除
		}
		if hasToken {
			continue // 有未吊销 token = 活/规范条，绝不收（多租安全铁律）
		}
		if a.reapZombie(m.ID, owner, "enroll("+keepID+")") {
			reaped++
		}
	}
	return reaped
}

// reapZombie 移除一条已确认的僵尸注册项：吊销其全部 token（补 removed 标）+ 删 registry 行 + 审计留痕。
// 调用方须**先**确认该条无未吊销 token（ScopeOf !ok）——本函数不再复核，专注执行。
func (a *App) reapZombie(id, actor, reason string) bool {
	if _, err := removeMachineTokens(a.authn, id); err != nil {
		a.log.Warn("kite-relay: 收尸暂缓——token removed 终态无法确认",
			zap.String("machine", id), zap.String("owner", actor), zap.Error(err))
		return false
	}
	a.queueMachineOfflineRecovery(actor, id, true)
	a.registry.Remove(id) // 删 registry 行（web 据 broadcastFleet 看到消失）
	a.announceFleetChange(actor, id)
	a.dropRemovedMachineTargets(id)
	a.audit.Log(AuditEntry{
		Kind:      AuditMachineRemove,
		MachineID: id,
		Actor:     actor,
		Target:    id,
		Result:    "ok",
		Detail:    "zombie-reap " + reason,
	})
	a.log.Info("kite-relay: 收尸——移除历史遗留重复僵尸条",
		zap.String("machine", id), zap.String("owner", actor), zap.String("reason", reason))
	return true
}
