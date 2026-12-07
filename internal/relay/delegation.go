package relay

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// delegation.go —— 委派任务一等对象 DelegatedTask。
//
// 把「跨机委派」从藏在字节流背后的隐式动作**显式化成一等对象**：三入口（本机 agent 经 MCP / 控制台用户 /
// 生态应用）产出同一种对象，共用状态机 + 观测 + 归档。本增量（A1）先落**对象 + 存储 + 只读 API + 记录旁路**
// （把现有 agent-originated 跨机写记成一等任务，控制台「委派」路由可见）。现已承接 console 主动
// 创建、attended 真 PTY 观测，以及生态应用经通用委托面发起的委派。
//
// 红线：记录旁路是**观测侧车**，绝不改变跨机授权/路由决策（Record/Complete 全 nil-safe、失败仅 warn）；
// owner 边界由存储所有查询的 owner 过滤保证。

// 委派任务观测模式。
const (
	DelegationModeQuick    = "quick"    // headless 一次性、stdout 流回、无终端
	DelegationModeAttended = "attended" // 真 PTY 会话镜像、可观测
)

// 委派任务来源类型。
const (
	DelegationOriginAgent   = "agent"   // 本机 agent 经注入的 kite MCP 工具发起（现有主路）
	DelegationOriginConsole = "console" // 控制台用户（@补全 / 拖拽委派）
	DelegationOriginApp     = "app"     // 生态应用经受限 OpenAPI
)

// 委派任务状态机。
const (
	DelegationPendingAuth = "pending_authorization" // 撞四粒度门、待授权中心放行
	DelegationRunning     = "running"               // 已放行 + 已路由目标机执行中
	DelegationDone        = "done"                  // 目标机执行完成（有结果）
	DelegationFailed      = "failed"                // 目标离线 / 超时 / 越权拒 / 执行错误
	DelegationCancelled   = "cancelled"             // 发起方取消
)

type DelegatedTask = ext.DelegatedTask

// mapRemoteStatusToDelegation 把跨机响应状态映射到委派终态。
func mapRemoteStatusToDelegation(status string) string {
	switch status {
	case wire.RemoteStatusOK:
		return DelegationDone
	default:
		return DelegationFailed // error / denied / 未知
	}
}

// summarize 截断命令/prompt 作摘要（不存全文，隐私 + 体积）。
func summarize(s string) string {
	s = string([]rune(s)) // 保证按 rune 切
	r := []rune(s)
	if len(r) > 160 {
		return string(r[:160]) + "…"
	}
	return s
}

// delegatedTaskStore 是委派任务持久层（owner 边界）。
type delegatedTaskStore interface {
	ListAuditTasks(context.Context, string, auditReadWindow) ([]DelegatedTask, error)
	Add(t DelegatedTask) error
	// UpdateByReqID 据关联 reqId 更新状态/结果（quick 回投完成 / 超时用）；无匹配 → 无操作。
	UpdateByReqID(reqID string, mut func(*DelegatedTask)) (DelegatedTask, bool, error)
	// UpdateByID 据任务 id 更新（attended：session.started 到达时挂 SessionID）；无匹配 → 无操作。
	UpdateByID(id string, mut func(*DelegatedTask)) (DelegatedTask, bool, error)
	// UpdateBySessionID 据关联 sessionId 更新（attended：session.done 完成/失败）；无匹配 → 无操作。
	UpdateBySessionID(sessionID string, mut func(*DelegatedTask)) (DelegatedTask, bool, error)
	ListByOwner(owner string, limit int) ([]DelegatedTask, error)
	// ListRunningByOriginKind 跨 owner 列出某一来源（agent / console / app）仍在跑的任务，最新在前。
	// 给定期清扫用：把已经停在 reported、却没把「结果可以取了」说出去的 direct 委托补发出去。
	ListRunningByOriginKind(kind string, limit int) ([]DelegatedTask, error)
	// ListRunningByOriginKindAfter pages all running rows in ascending ID order.
	ListRunningByOriginKindAfter(ctx context.Context, kind, afterID string, limit int) ([]DelegatedTask, error)
	// ListByOwnerFiltered 返回符合过滤条件的一页任务 + 匹配总数（分页 + 搜索 + 状态筛，[F 批]）：
	// 依次托管控制会产生大量委派，控制台需分页/搜索/状态筛，不再全量平铺。总数供前端算页数。
	ListByOwnerFiltered(owner string, q delegationQuery) (rows []DelegatedTask, total int, err error)
	Get(owner, id string) (DelegatedTask, bool, error)
	// DeleteTerminal 只删除 owner 自己的终态记录。found=false 同时覆盖不存在与跨 owner，
	// 避免泄露记录存在性；found=true/deleted=false 表示记录仍在活动中。
	DeleteTerminal(owner, id string) (deleted, found bool, err error)
	// DeleteAllTerminal 清空 owner 的已结束历史，活动记录一律保留。
	DeleteAllTerminal(owner string) (count int, err error)
}

// delegationQuery 是委派列表的过滤 + 分页参数（[F 批]）。owner 边界由调用方保证（不在此结构）。
type delegationQuery = ext.DelegationQuery

// matchesDelegationQuery 判一条任务是否命中 Text/Status 过滤（mem 与单测共用，语义与 MySQL WHERE 对齐）。
func matchesDelegationQuery(t DelegatedTask, q delegationQuery) bool {
	if q.Status != "" && t.Status != q.Status {
		return false
	}
	if s := strings.TrimSpace(q.Text); s != "" {
		needle := strings.ToLower(s)
		hay := strings.ToLower(t.Summary + "\x00" + t.Result + "\x00" + t.TargetMachine + "\x00" + t.TargetAgent)
		if !strings.Contains(hay, needle) {
			return false
		}
	}
	return true
}

func isDelegationTerminal(status string) bool {
	switch status {
	case DelegationDone, DelegationFailed, DelegationCancelled:
		return true
	default:
		return false
	}
}

// newDelegatedTask 构造一条委派任务（初始态由调用方定）。
func newDelegatedTask(owner, originKind, originID, target, targetAgent, action, mode, payload, reqID, status string, now time.Time) DelegatedTask {
	return DelegatedTask{
		ID:            "del_" + uuid.NewString(),
		Owner:         owner,
		OriginKind:    originKind,
		OriginID:      originID,
		TargetMachine: target,
		TargetAgent:   targetAgent,
		Action:        action,
		Mode:          mode,
		Summary:       summarize(payload),
		Status:        status,
		ReqID:         reqID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

// ── 内存实现（dev / 无 DSN / 单测）──
type memDelegatedTaskStore struct {
	mu   sync.RWMutex
	rows map[string]DelegatedTask // id → task
}

func newMemDelegatedTaskStore() *memDelegatedTaskStore {
	return &memDelegatedTaskStore{rows: map[string]DelegatedTask{}}
}

var _ delegatedTaskStore = (*memDelegatedTaskStore)(nil)

func (s *memDelegatedTaskStore) Add(t DelegatedTask) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.rows[t.ID]; exists {
		return errActionRuntimeConflict
	}
	s.rows[t.ID] = t
	return nil
}

func (s *memDelegatedTaskStore) UpdateByReqID(reqID string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	if reqID == "" {
		return DelegatedTask{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.rows {
		if t.ReqID == reqID {
			mut(&t)
			t.UpdatedAt = time.Now()
			s.rows[id] = t
			return t, true, nil
		}
	}
	return DelegatedTask{}, false, nil
}

func (s *memDelegatedTaskStore) UpdateByID(id string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	if id == "" {
		return DelegatedTask{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.rows[id]
	if !ok {
		return DelegatedTask{}, false, nil
	}
	mut(&t)
	t.UpdatedAt = time.Now()
	s.rows[id] = t
	return t, true, nil
}

func (s *memDelegatedTaskStore) UpdateBySessionID(sessionID string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	if sessionID == "" {
		return DelegatedTask{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.rows {
		if t.SessionID == sessionID {
			mut(&t)
			t.UpdatedAt = time.Now()
			s.rows[id] = t
			return t, true, nil
		}
	}
	return DelegatedTask{}, false, nil
}

func (s *memDelegatedTaskStore) ListByOwner(owner string, limit int) ([]DelegatedTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []DelegatedTask
	for _, t := range s.rows {
		if t.Owner == owner && t.OriginKind != "app" {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) }) // 最新在前
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memDelegatedTaskStore) ListRunningByOriginKind(kind string, limit int) ([]DelegatedTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []DelegatedTask
	for _, t := range s.rows {
		if t.OriginKind == kind && t.Status == DelegationRunning {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memDelegatedTaskStore) ListByOwnerFiltered(owner string, q delegationQuery) ([]DelegatedTask, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matched []DelegatedTask
	for _, t := range s.rows {
		if t.Owner == owner && t.OriginKind != "app" && matchesDelegationQuery(t, q) {
			matched = append(matched, t)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].CreatedAt.After(matched[j].CreatedAt) }) // 最新在前
	total := len(matched)
	// 分页：先偏移再取页大小（越界偏移 → 空页 + 正确总数，前端据总数知已到尾）。
	if q.Offset >= total {
		return nil, total, nil
	}
	page := matched[q.Offset:]
	if q.Limit > 0 && len(page) > q.Limit {
		page = page[:q.Limit]
	}
	return page, total, nil
}

func (s *memDelegatedTaskStore) Get(owner, id string) (DelegatedTask, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.rows[id]
	if !ok || t.Owner != owner {
		return DelegatedTask{}, false, nil
	}
	return t, true, nil
}

func (s *memDelegatedTaskStore) DeleteTerminal(owner, id string) (bool, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.rows[id]
	if !ok || t.Owner != owner {
		return false, false, nil
	}
	if !isDelegationTerminal(t.Status) {
		return false, true, nil
	}
	delete(s.rows, id)
	return true, true, nil
}

func (s *memDelegatedTaskStore) DeleteAllTerminal(owner string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for id, t := range s.rows {
		if t.Owner == owner && isDelegationTerminal(t.Status) {
			delete(s.rows, id)
			count++
		}
	}
	return count, nil
}

func (s *memDelegatedTaskStore) ListRunningByOriginKindAfter(ctx context.Context, kind, afterID string, limit int) ([]DelegatedTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []DelegatedTask
	for _, task := range s.rows {
		if task.OriginKind == kind && task.Status == DelegationRunning && task.ID > afterID {
			out = append(out, task)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// toDelegationEvent 把域对象投影成下发态（隐 owner/reqId）。
func toDelegationEvent(t DelegatedTask) wire.DelegationEvent { return ext.ToDelegationEvent(t) }

// notifyDelegationUpdate 定向推 delegation.updated 给发起 owner 的在线 web（乐观 upsert；真态以 REST 为准）。
func (a *App) notifyDelegationUpdate(owner string, t DelegatedTask) {
	if a.hub == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	f, err := wire.NewFrame(wire.TypeDelegationUpdated, toDelegationEvent(t))
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(f, func(actor string) bool { return actor == owner })
}

// recordDelegation 记一条新委派任务（创建态：pending_authorization / running）。nil-safe（store 未装配 → no-op）。
func (a *App) recordDelegation(owner, originKind, originID, target, targetAgent, action, mode, payload, reqID, status string) {
	if a.delegations == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	t := newDelegatedTask(owner, originKind, originID, target, targetAgent, action, mode, payload, reqID, status, time.Now())
	if err := a.delegations.Add(t); err != nil {
		a.log.Warn("relay: 记录委派任务失败（观测侧车，不阻断）", zap.String("task", t.ID), zap.String("reqId", reqID), zap.Error(err))
		return
	}
	a.notifyDelegationUpdate(owner, t)
}

// completeDelegation 据 reqId 更新委派任务终态 + 结果（回投完成 / 超时 / 失败调）。nil-safe。
func (a *App) completeDelegation(reqID, status, result, errMsg string) {
	if a.delegations == nil || reqID == "" {
		return
	}
	t, ok, err := a.delegations.UpdateByReqID(reqID, func(t *DelegatedTask) {
		t.Status = status
		if result != "" {
			t.Result = summarize(result)
		}
		if errMsg != "" {
			t.Error = summarize(errMsg)
		}
	})
	if err != nil {
		a.log.Warn("relay: 更新委派任务终态失败（观测侧车）", zap.String("reqId", reqID), zap.Error(err))
		return
	}
	if ok {
		a.notifyDelegationUpdate(t.Owner, t)
		// 外发扇出：委派终态（完成/失败）推到 owner 配的群机器人 webhook（异步、旁路）。
		a.dispatchDelegationOutcome(t.Owner, t)
	}
}

func clampInt(v, lo, hi int) int { return ext.ClampInt(v, lo, hi) }
