package relay

import (
	"time"

	"go.uber.org/zap"
)

// reclaimZombieTokens 回收「僵尸」machine token：daemon 领了接入凭证（token），但**从未进入活跃机群**
// （registry 无该 machine_id）、且签发已超过 grace 的，标 revoked 以释放配额并清理数据。典型来源 = daemon 重装
// 清 keyring 后换了新 machine_id（旧 id 的 token 从未被显式 DELETE 故 revoked=FALSE）、E2E 残留接入等——它们
// 既不在机群视图、用户也删不到，却会在「曾领 token 即占额」的旧口径下永久占名额（症状：接入显示 6/3 实际只有
// 1 台、删机 / 重装几台后再也接不进新机）。只 revoke 不物理删行（留审计可追溯）。返回本轮回收的机器数。
//
// 安全边界（绝不误伤真实机器）：
//   - 仍在 registry 的机器（含**离线占位**的真实机——machines 表持久化、SweepStale 只标离线不删）一律跳过：
//     只回收连机群记录都没有的领号残留。
//   - grace（默认 30 天）给「enroll 成功但 daemon 还没来得及上线」留充足窗口，超期才回收。
//   - 已 revoked/removed 的不重复处理；按每台机器**最新**未吊销 token 的签发时间判 grace（防旧 token 误触发）。
//
// now 注入便于测试（生产由 reconciler 传 time.Now()）。grace<=0 关闭回收。
func (a *App) reclaimZombieTokens(now time.Time, grace time.Duration) int {
	if grace <= 0 || a.authn == nil {
		return 0
	}
	active := map[string]struct{}{}
	for _, m := range a.registry.List() {
		active[m.ID] = struct{}{}
	}
	// 聚合每台「不在活跃机群」机器的最新未吊销 token 签发时间。
	latest := map[string]time.Time{}
	tokens, listErr := lookupMachineTokens(a.authn)
	if listErr != nil {
		a.log.Warn("kite-relay: token 列举暂不可用，跳过本轮僵尸 token 回收", zap.Error(listErr))
		return 0
	}
	for _, mt := range tokens {
		if mt.Revoked || mt.Removed {
			continue
		}
		if _, ok := active[mt.MachineID]; ok {
			continue // 活跃机群（含离线占位真实机）—— 保留
		}
		if t, ok := latest[mt.MachineID]; !ok || mt.IssuedAt.After(t) {
			latest[mt.MachineID] = mt.IssuedAt
		}
	}
	reclaimed := 0
	for id, issued := range latest {
		if now.Sub(issued) < grace {
			continue // grace 内（待上线窗口）—— 保留
		}
		revoked, revokeErr := revokeMachineTokens(a.authn, id)
		if revokeErr != nil {
			a.log.Warn("kite-relay: 僵尸 token 吊销暂不可用，本轮保留", zap.String("machine", id), zap.Error(revokeErr))
			continue
		}
		if revoked {
			reclaimed++
			a.audit.Log(AuditEntry{Kind: AuditTokenRevoke, MachineID: id, Detail: "zombie_gc: 领号但从未进入活跃机群，超 grace 自动回收"})
		}
	}
	if reclaimed > 0 {
		a.log.Info("kite-relay: 回收僵尸 machine token",
			zap.Int("reclaimed", reclaimed), zap.Int("offlineCandidates", len(latest)))
	}
	return reclaimed
}
