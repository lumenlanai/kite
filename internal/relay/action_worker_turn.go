package relay

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

// 执行智能体的过程留存。
//
// 🔴 在此之前，执行智能体干了什么只存在于直播通道里：人不在那一刻盯着，就再也看不到了。
// 行动跑完只剩一份最终报告，中间那几轮「它试了什么、为什么改主意」全部消失——
// 而验收时最需要的恰恰是这一段。
//
// 留的是**可读的过程**（每一轮的阶段性结论），不是每一个终端字节：终端字节是有状态序列，
// 半路截取回放就是花屏；逐字节留存还会让归档体量随会话时长线性膨胀。

const (
	// maxWorkerTurnRunes 单轮正文上界。超了截断并如实标注——静默丢一半比不留还糟。
	maxWorkerTurnRunes = 8000
	// maxWorkerTurnsPerAttempt 一次执行留几轮。到顶不静默停记，补一条「后面还有」的标记。
	maxWorkerTurnsPerAttempt = 200
)

// ActionWorkerTurn 是执行智能体的一轮过程留存。
type ActionWorkerTurn = ext.ActionWorkerTurn

// ActionWorkerTurnRepo 是过程留存的持久化边界。
type ActionWorkerTurnRepo interface {
	// AppendActionWorkerTurn 幂等追加。created=false 表示这一轮已经记过了
	// （同一轮会被重放：daemon 重连补发、relay 重启后迟到的完成帧）。
	AppendActionWorkerTurn(
		ctx context.Context,
		turn ActionWorkerTurn,
	) (ActionWorkerTurn, bool, error)
	// ListActionWorkerTurns 读一次执行的过程，按轮次升序。
	ListActionWorkerTurns(
		ctx context.Context,
		owner, workOrderID string,
		attempt uint32,
		limit int,
	) ([]ActionWorkerTurn, error)
}

func normalizeActionWorkerTurn(turn *ActionWorkerTurn) bool {
	turn.Owner = strings.TrimSpace(turn.Owner)
	turn.ProjectID = strings.TrimSpace(turn.ProjectID)
	turn.WorkOrderID = strings.TrimSpace(turn.WorkOrderID)
	turn.SessionID = strings.TrimSpace(turn.SessionID)
	turn.MachineID = strings.TrimSpace(turn.MachineID)
	turn.Agent = strings.TrimSpace(turn.Agent)
	turn.Code = strings.TrimSpace(turn.Code)
	turn.IdempotencyKey = strings.TrimSpace(turn.IdempotencyKey)
	if !ids.ValidOpaqueID(turn.Owner, 191) ||
		!ids.ValidOpaqueID(turn.ProjectID, 64) ||
		!ids.ValidOpaqueID(turn.WorkOrderID, 64) ||
		!ids.ValidOpaqueID(turn.IdempotencyKey, 191) ||
		turn.Attempt == 0 {
		return false
	}
	turn.Text, turn.Truncated = truncateWorkerTurnText(turn.Text)
	if turn.Overflow {
		// 溢出标记不带正文：它说的是「后面还有」，不是「后面是这些」。
		turn.Text, turn.Truncated = "", false
	}
	return utf8.ValidString(turn.Text) && utf8.ValidString(turn.Code)
}

// truncateWorkerTurnText 按上界裁剪一轮正文，并报告有没有被裁。
func truncateWorkerTurnText(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= maxWorkerTurnRunes {
		return text, false
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:maxWorkerTurnRunes])), true
}

// recordWorkerTurn 在执行智能体一轮结束时留下这一轮的过程。
//
// 与 emitWorkerTurnIdle 共用同一个 generation 锚：同一轮被重放多少次都只留一条。
// 任何失败都只记日志——过程留存是给人看的辅助材料，不该反过来影响这一轮的推进。
func (a *App) recordWorkerTurn(session Session, generation, text, code string) {
	if a.actionRuntime == nil ||
		session.ActionRole != wire.ActionRoleWorker ||
		session.ActionProjectID == "" ||
		session.ActionWorkOrderID == "" ||
		session.ActionAttempt == 0 {
		return
	}
	if strings.TrimSpace(text) == "" {
		// 没有可读内容的一轮不留白条：一屏「（空）」比没有更难读。
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, session.MachineID)
	if err != nil || !owned || owner == "" {
		return
	}
	now := time.Now().UTC()
	anchor := generation
	if anchor == "" {
		// 旧 daemon 没有逐轮标识：退到秒级时间锚，与兜底事件同一处理。
		anchor = now.Format("20060102T150405Z")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := a.actionRuntime.AppendActionWorkerTurn(ctx, ActionWorkerTurn{
		Owner: owner, ProjectID: session.ActionProjectID,
		WorkOrderID: session.ActionWorkOrderID, Attempt: session.ActionAttempt,
		SessionID: session.ID, MachineID: session.MachineID, Agent: session.Agent,
		Text: text, Code: code, CreatedAt: now,
		IdempotencyKey: "turn:" + anchor,
	}); err != nil {
		a.log.Warn("relay: 执行过程留存写入失败")
	}
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

func workerTurnIndex(owner, workOrderID string, attempt uint32) string {
	return owner + "\x00" + workOrderID + "\x00" + uint32String(attempt)
}

func (r *memActionRuntimeRepo) AppendActionWorkerTurn(
	_ context.Context,
	turn ActionWorkerTurn,
) (ActionWorkerTurn, bool, error) {
	if !normalizeActionWorkerTurn(&turn) {
		return ActionWorkerTurn{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	index := workerTurnIndex(turn.Owner, turn.WorkOrderID, turn.Attempt)
	rows := r.workerTurns[index]
	for _, existing := range rows {
		if existing.IdempotencyKey == turn.IdempotencyKey {
			return existing, false, nil
		}
	}
	if turn, ok := appendWorkerTurnBounded(&rows, turn); !ok {
		r.workerTurns[index] = rows
		return turn, false, nil
	}
	r.workerTurns[index] = rows
	return rows[len(rows)-1], true, nil
}

// appendWorkerTurnBounded 把一轮追加进 rows，并在到达上界时改记一条「后面还有」。
// 返回 (最终写入的那一行, 是否是新写入)。
func appendWorkerTurnBounded(rows *[]ActionWorkerTurn, turn ActionWorkerTurn) (ActionWorkerTurn, bool) {
	if len(*rows) >= maxWorkerTurnsPerAttempt {
		if len(*rows) > 0 && (*rows)[len(*rows)-1].Overflow {
			// 已经标过「后面还有」，不再重复标。
			return (*rows)[len(*rows)-1], false
		}
		turn.Overflow = true
		turn.Text, turn.Truncated, turn.Code = "", false, ""
		turn.IdempotencyKey = "overflow"
	}
	turn.Seq = uint64(len(*rows)) + 1
	if turn.CreatedAt.IsZero() {
		turn.CreatedAt = time.Now().UTC()
	}
	*rows = append(*rows, turn)
	return turn, true
}

func (r *memActionRuntimeRepo) ListActionWorkerTurns(
	_ context.Context,
	owner, workOrderID string,
	attempt uint32,
	limit int,
) ([]ActionWorkerTurn, error) {
	if limit <= 0 || limit > maxWorkerTurnsPerAttempt+1 {
		limit = maxWorkerTurnsPerAttempt + 1
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	rows := r.workerTurns[workerTurnIndex(owner, workOrderID, attempt)]
	out := make([]ActionWorkerTurn, 0, limit)
	for _, turn := range rows {
		if turn.Owner != owner {
			continue
		}
		out = append(out, turn)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}
