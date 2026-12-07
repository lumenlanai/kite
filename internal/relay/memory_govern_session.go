package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 记忆治理会话的去程与回程──────────────────────────────
//
// 用户 2026-08-23 生产实拍：
//
//	点击整理，派出去了一个真会话。这个会话都结束了，结果记忆模块显示的上次更新时间还是不对，
//	感知不到 PTY 的结束，任务无法闭环。
//
// 那句话是准的：**relay 手里根本没有可以感知的东西**——起会话时它不知道这是一场整理，
// 结束时也就没有人认领它。这个文件补的就是那条回程。
//
// 承接方在这里定死：
//   - 提炼（headless）承接方是 relay 自己；
//   - 治理（PTY）承接方是**用户自己**，relay 负责两端——去程打身份、回程记账。

// memoryGovernRunTimeout 是回流那一笔的读写预算。会话结束这条路上还有别的收尾要做，
// 记账慢一点没关系，但绝不能把它卡住。
const memoryGovernRunTimeout = 8 * time.Second

// authoritativeSessionPurpose 判定这次 session.start 到底算不算一场「记忆治理」。
//
// 🔴 与 Action* 同一条纪律：web 自报的一律不作数。判据只有一条——
// 这次起会话的机器与智能体，必须就是这个账号在记忆设置里配的那一台、那一个。
// 核不过就清空：会话照起（用户想开会话是他的自由），只是不带这个身份，
// 结束时也就不会被算成一次整理。
func (a *App) authoritativeSessionPurpose(actor, requested string, isShell bool, machineID, agent string) string {
	requested = strings.TrimSpace(requested)
	if requested == "" || !wire.ValidSessionPurpose(requested) {
		return ""
	}
	if isShell {
		return "" // shell 会话里没有智能体，谈不上整理记忆
	}
	if requested != wire.SessionPurposeMemoryGovern {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), memoryAPITimeout)
	defer cancel()
	settings, err := a.memories.GetSettings(ctx, actor)
	if err != nil {
		// 读不到设置就不给身份。宁可这一轮不记账，也不凭一个没核过的自报值往记忆上写东西。
		a.log.Warn("relay: 记忆设置读不到，这次会话不给治理身份", zap.Error(err))
		return ""
	}
	if !settings.ContextEnabled {
		return "" // 这一层关着，就没有「整理」这件事
	}
	if a.hasTeamPolicy() {
		settings.AgentMachineID, settings.Agent, _, _, err = a.teamMemoryDigestTarget(ctx, actor)
		if err != nil {
			return ""
		}
	}
	if strings.TrimSpace(settings.AgentMachineID) != strings.TrimSpace(machineID) ||
		!sameAgentName(settings.Agent, agent) {
		return ""
	}
	return wire.SessionPurposeMemoryGovern
}

// sameAgentName 比较两个智能体名。大小写与首尾空白不算差别，其余一律算不同——
// 这里宁严勿宽：认错了就等于把别的会话算成一次整理。
func sameAgentName(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// handleMemoryGovernSessionEnded 是治理会话的回程：这一场聊完了，把它记成一次整理。
//
// 🔴 挂在**收敛**那一步（convergeEndedSession）上，不挂 app.go 的帧路径：
// 帧路径是内存态，relay 重启就丢，而这一版收的正是「跑完了没人认」。
// 收敛这一步是真结束、僵尸清扫、daemon 明说结束、用户删会话的共同出口——
// 挂在其中任一条具体路径上，另外几条就又没有人认领了。
//
// 🔴 「读了多少条归档」这一项**不编**——治理会话没有「批次」这个概念。
// 改成说得出的那件事：这一轮**改了记忆的几条**。它查得到：MCP 写入都落
// SourceRef = sessionID（memory_tools.go），按它数一次即可。
func (a *App) handleMemoryGovernSessionEnded(session Session) {
	if session.Purpose != wire.SessionPurposeMemoryGovern {
		return
	}
	owner := strings.TrimSpace(session.StartedBy)
	if owner == "" {
		owner = a.ownerOfMachine(session.MachineID)
	}
	if owner == "" {
		a.log.Warn("relay: 这场记忆整理认不出归谁，没能记账",
			zap.String("session", session.ID))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), memoryGovernRunTimeout)
	defer cancel()
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		a.log.Warn("relay: 记忆设置读不到，这场整理没能记账", zap.Error(err))
		return
	}
	endedAt := time.Now().UTC()
	if session.EndedAt != nil {
		endedAt = session.EndedAt.UTC()
	}
	// 幂等：收敛这条路会重试，而「上次整理」不该被同一场会话记两遍，
	// 更不该把一轮更晚的提炼往回倒。按结束时刻判一次就够。
	//
	// 🔴 比之前先**对齐精度**：库里是 DATETIME(6)，写进去的纳秒会被截掉，
	// 回读出来的值因此永远「早于」内存里的那个时刻——不截齐，这道守卫等于没有。
	// 2026-08-24 实验场实撞：同一场会话被认领了两遍（第二遍值相同、只是白写一版）。
	if settings.LastRunAt != nil &&
		!settings.LastRunAt.Truncate(time.Microsecond).Before(endedAt.Truncate(time.Microsecond)) {
		return
	}
	settings.LastRunAt = &endedAt
	settings.LastRunStatus = "ok"
	settings.LastRunTrigger = MemoryTriggerGovern
	settings.LastRunArchives = 0 // 治理会话没有「批次」，这一项不编
	settings.LastRunChanges = a.countMemoryChangesBy(ctx, owner, session.ID)
	if !session.StartedAt.IsZero() {
		settings.LastRunMillis = int(endedAt.Sub(session.StartedAt.UTC()).Milliseconds())
	}
	if _, err := a.memories.PutSettings(ctx, owner, settings); err != nil {
		a.log.Warn("relay: 这场记忆整理的实情没写进设置", zap.Error(err))
		return
	}
	a.log.Info("relay: 记忆整理会话已认领",
		zap.String("session", session.ID), zap.Int("changes", settings.LastRunChanges))
}

// countMemoryChangesBy 数「这一轮改了记忆的几条」：按 SourceRef = sessionID。
// 数不出来时回 0——这一项宁可说 0，也不估一个数出来。
func (a *App) countMemoryChangesBy(ctx context.Context, owner, sessionID string) int {
	entries, err := a.memories.List(ctx, owner, "", true)
	if err != nil {
		a.log.Warn("relay: 这一轮改了几条数不出来", zap.Error(err))
		return 0
	}
	count := 0
	for _, entry := range entries {
		if entry.SourceRef == sessionID {
			count++
		}
	}
	return count
}

// ownerOfMachine 解出这台机器归谁。会话上没有发起 actor（旧档 / dev）时的兜底。
func (a *App) ownerOfMachine(machineID string) string {
	owner, ok, err := lookupMachineOwner(a.authn, machineID)
	if err != nil || !ok {
		return ""
	}
	return owner
}
