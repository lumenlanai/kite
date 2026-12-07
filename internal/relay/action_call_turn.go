package relay

import (
	"context"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

// 无人值守链路的过程留存——领队与执行体共用一条路。
//
// 🔴 为什么不是既有的 action_worker_turns：那张表（0073）的写入点 recordWorkerTurn
// 挂在 wire.TypeTurnDone 上，要先拿到**会话**。行动派出去的活全部走 headless
// 一次性调用——它没有会话、也不发 turn.done，那条路从此一次都没触发过。
// 2026-08-28 复核生产：`action_worker_turns` 全表 0 行，而界面上每一步都挂着「看过程」，
// 点开是「这一步并没有可看的过程。」
//
// 用户当天的原话是冲着领队说的：「同步都不知道领队历史做了什么？状态应该流式向下滚」。
// 查下去才发现执行体那半同样是空的——**整条无人值守链路的过程留存压根没实现过**，
// 只是执行体那边还留着一个点开必然为空的入口，比没有更糟。
//
// 已经把两边的过程都收进了 HeadlessCall.Notes（内存，跟着调用活）。
// 这一版把它落库：调用结束之后仍然查得到「它当时做过什么」。

const (
	// maxCallTurnsPerCall 一次调用最多留几步，与内存那份的上界同源
	// （maxHeadlessLeadNotes）：内存里留多少，落库就留多少，两边不该各有一套。
	maxCallTurnsPerCall = maxHeadlessLeadNotes
	// maxCallTurnRunes 单步正文上界，同样与内存那份对齐。
	maxCallTurnRunes = maxHeadlessLeadNoteRunes
)

// ActionCallTurn 是一次 headless 调用走过的一步。
type ActionCallTurn = ext.ActionCallTurn

// ActionCallTurnRepo 是过程留存的持久化边界。
type ActionCallTurnRepo interface {
	// AppendActionCallTurns 幂等落一批步子。
	//
	// 🔴 按 (owner, reqId, seq) 主键幂等：同一次调用被重复落盘（relay 重启后补写、
	// 结束时兜底再写一次）不会长出重复行，也不会因为撞主键而整批失败。
	AppendActionCallTurns(ctx context.Context, turns []ActionCallTurn) error
	// ListActionCallTurns 读一次调用走过的步子，按 seq 升序。
	ListActionCallTurns(ctx context.Context, owner, reqID string, limit int) ([]ActionCallTurn, error)
	// ListActionCallTurnsByWorkOrder 读某张工单某一次执行走过的步子。
	//
	// 🔴 它存在是为了让既有的「看过程」零改动地活过来：那个接口按 (工单, 尝试次) 问，
	// 而这张表按 reqId 存——中间隔着一层，但对用户来说是同一个问题
	//「这一步当时做了什么」。
	ListActionCallTurnsByWorkOrder(
		ctx context.Context, owner, workOrderID string, attempt uint32, limit int,
	) ([]ActionCallTurn, error)
	// ListActionCallTurnHeads 列出这场行动有哪几次调用留下了过程（每次一行摘要）。
	//
	// 界面要先知道「有哪几次可看」，再决定展开哪一次——一次性把几千步全拉回来，
	// 用户还没点开就先付了代价。
	ListActionCallTurnHeads(ctx context.Context, owner, projectID string, limit int) ([]ActionCallTurnHead, error)
}

// ActionCallTurnHead 是一次调用的过程摘要：它是谁、跑在哪、留了几步。
type ActionCallTurnHead = ext.ActionCallTurnHead

func normalizeActionCallTurn(turn *ActionCallTurn) bool {
	turn.Owner = strings.TrimSpace(turn.Owner)
	turn.ProjectID = strings.TrimSpace(turn.ProjectID)
	turn.ReqID = strings.TrimSpace(turn.ReqID)
	turn.Kind = strings.TrimSpace(turn.Kind)
	turn.Purpose = strings.TrimSpace(turn.Purpose)
	turn.WorkOrderID = strings.TrimSpace(turn.WorkOrderID)
	turn.MachineID = strings.TrimSpace(turn.MachineID)
	turn.Agent = strings.TrimSpace(turn.Agent)
	turn.Code = strings.TrimSpace(turn.Code)
	if !ids.ValidOpaqueID(turn.Owner, 191) ||
		!ids.ValidOpaqueID(turn.ProjectID, 64) ||
		!ids.ValidOpaqueID(turn.ReqID, 191) ||
		turn.Seq == 0 {
		return false
	}
	if turn.WorkOrderID != "" && !ids.ValidOpaqueID(turn.WorkOrderID, 64) {
		return false
	}
	turn.Action = truncateRunes(turn.Action, maxCallTurnRunes)
	turn.Text = truncateRunes(turn.Text, maxCallTurnRunes)
	if turn.CreatedAt.IsZero() {
		turn.CreatedAt = time.Now().UTC()
	}
	turn.CreatedAt = turn.CreatedAt.UTC()
	// 三样都空的一步说不出任何事，落它只是占位置（同 appendHeadlessLeadNote 的口径）。
	if turn.Code == "" && turn.Action == "" && turn.Text == "" {
		return false
	}
	return utf8.ValidString(turn.Action) && utf8.ValidString(turn.Text) &&
		utf8.ValidString(turn.Code)
}

// callTurnsFromHeadlessCall 把一次调用手上的那份内存过程转成可落库的行。
//
// 🔴 seq 从 1 起、按 Notes 的顺序给：它就是「第几步」，也是幂等键的一半。
// 同一次调用重复落盘时，同一步拿到同一个 seq，因此撞主键而被忽略——
// 这正是我们要的：**多写几次不会长出重复行**。
func callTurnsFromHeadlessCall(call HeadlessCall) []ActionCallTurn {
	if call.Owner == "" || call.ProjectID == "" || call.ID == "" || len(call.Notes) == 0 {
		return nil
	}
	out := make([]ActionCallTurn, 0, len(call.Notes))
	for i, note := range call.Notes {
		turn := ActionCallTurn{
			Owner: call.Owner, ProjectID: call.ProjectID, ReqID: call.ID,
			Seq: uint64(i + 1), Kind: call.Kind, Purpose: call.Purpose,
			WorkOrderID: call.WorkOrderID, Attempt: call.Attempt,
			MachineID: call.MachineID, Agent: call.Agent,
			Code: note.Code, Action: note.Action, Text: note.Text,
			CreatedAt: note.At,
		}
		if !normalizeActionCallTurn(&turn) {
			continue
		}
		out = append(out, turn)
	}
	if len(out) > maxCallTurnsPerCall {
		out = out[len(out)-maxCallTurnsPerCall:]
	}
	return out
}

// recordCallTurns 把一次调用的过程落库。
//
// 🔴 任何失败都只记日志：过程留存是给人看的辅助材料，不该反过来影响这一轮的推进
// （与 recordWorkerTurn 同一条口径）。
func (a *App) recordCallTurns(call HeadlessCall) {
	if a.actionRuntime == nil {
		return
	}
	turns := callTurnsFromHeadlessCall(call)
	if len(turns) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.actionRuntime.AppendActionCallTurns(ctx, turns); err != nil {
		a.log.Warn("relay: 调用过程留存写入失败")
	}
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

func (r *memActionRuntimeRepo) AppendActionCallTurns(
	_ context.Context,
	turns []ActionCallTurn,
) error {
	if len(turns) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, turn := range turns {
		if !normalizeActionCallTurn(&turn) {
			continue
		}
		index := turn.Owner + "\x00" + turn.ReqID
		rows := r.callTurns[index]
		duplicate := false
		for _, existing := range rows {
			if existing.Seq == turn.Seq {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if len(rows) >= maxCallTurnsPerCall {
			continue
		}
		r.callTurns[index] = append(rows, turn)
	}
	return nil
}

func (r *memActionRuntimeRepo) ListActionCallTurns(
	_ context.Context,
	owner, reqID string,
	limit int,
) ([]ActionCallTurn, error) {
	if limit <= 0 || limit > maxCallTurnsPerCall {
		limit = maxCallTurnsPerCall
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	rows := append([]ActionCallTurn(nil), r.callTurns[owner+"\x00"+reqID]...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (r *memActionRuntimeRepo) ListActionCallTurnsByWorkOrder(
	_ context.Context,
	owner, workOrderID string,
	attempt uint32,
	limit int,
) ([]ActionCallTurn, error) {
	if limit <= 0 || limit > maxCallTurnsPerCall {
		limit = maxCallTurnsPerCall
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ActionCallTurn, 0, limit)
	for _, rows := range r.callTurns {
		for _, row := range rows {
			if row.Owner == owner && row.WorkOrderID == workOrderID && row.Attempt == attempt {
				out = append(out, row)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memActionRuntimeRepo) ListActionCallTurnHeads(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]ActionCallTurnHead, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	heads := make([]ActionCallTurnHead, 0, 8)
	for _, rows := range r.callTurns {
		if len(rows) == 0 || rows[0].Owner != owner || rows[0].ProjectID != projectID {
			continue
		}
		head := ActionCallTurnHead{
			ReqID: rows[0].ReqID, Kind: rows[0].Kind, Purpose: rows[0].Purpose,
			WorkOrderID: rows[0].WorkOrderID, Attempt: rows[0].Attempt,
			MachineID: rows[0].MachineID, Agent: rows[0].Agent,
			Steps: len(rows), StartedAt: rows[0].CreatedAt, EndedAt: rows[0].CreatedAt,
		}
		for _, row := range rows {
			if row.CreatedAt.Before(head.StartedAt) {
				head.StartedAt = row.CreatedAt
			}
			if row.CreatedAt.After(head.EndedAt) {
				head.EndedAt = row.CreatedAt
			}
		}
		heads = append(heads, head)
	}
	sort.Slice(heads, func(i, j int) bool { return heads[i].StartedAt.Before(heads[j].StartedAt) })
	if len(heads) > limit {
		heads = heads[:limit]
	}
	return heads, nil
}
