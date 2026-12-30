package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_concurrency.go —— 行动的「最多同时几路」。
//
// 一条行动同时在跑的成员不超过 N（1–20，默认 10），与「要不要逐个问用户」是两个互不相干的设置：
//   - 「在跑」= 这条行动里 running 的成员会话（不论当初是凭授权起的还是用户同意起的），主对话本身不算；
//     每次现算，不存计数，所以成员结束、被收起、被移除，名额自动还回来，没有会退款的计数器；
//     已登记派发、还没等到 session.started 的成员也占着名额（登记就是占位），按会话号去重；
//   - 判定串行：按行动加锁（进程内互斥 + MySQL 命名锁），「数 + 占位」在同一把锁里完成，
//     两个同时到的请求不会都挤进最后一个名额；
//   - 只有用户本人能调高：网页上用户自己改立即生效；智能体想调高只能发起一条「等你决定」，用户同意才生效；
//     调低谁（主对话 / 派出这条行动的会话）都可以直接生效。

const (
	actionConcurrencyDefault = 10
	actionConcurrencyMin     = 1
	actionConcurrencyMax     = 20

	// codeActionConcurrencyFull 是「这条行动同时在跑的成员已满」的拒绝码。
	codeActionConcurrencyFull = "action_concurrency_full"
)

// actionConcurrencyFullError 是满了的拒绝：附 running / max 与处理办法，不发任何放行凭据。
func actionConcurrencyFullError(running, max int) error {
	return hintedError{code: codeActionConcurrencyFull, hint: fmt.Sprintf(
		"running=%d max=%d。这个会话里同时在跑的成员已满：先用 get_action 看哪些成员已交付 / 已结束，再把它们关闭并移除（可用 tidy_reported_members 的授权，或 close_session / remove_session），名额会自动还回来；"+
			"确实需要更多成员时用 set_action_concurrency 请用户调高上限。不要反复重试起对话。", running, max)}
}

func validActionConcurrency(n int) bool {
	return n >= actionConcurrencyMin && n <= actionConcurrencyMax
}

// ── 上限的存取（挂在 actionGrantStore 上，同一份 db / 内存）──────────────────────

// limitOf 读一条行动的上限；found=false：没设过。没设过时：行动有 旧授权就取
// LEAST(GREATEST(旧个数, 10), 20) 作初始上限（迁移不改数据，旧版回滚也安全），否则默认 10。
func (s *actionGrantStore) limitOf(ctx context.Context, taskID string) (int, bool, error) {
	if s == nil {
		return actionConcurrencyDefault, false, nil
	}
	seed := func(oldMax int) int {
		if oldMax < actionConcurrencyDefault {
			return actionConcurrencyDefault
		}
		if oldMax > actionConcurrencyMax {
			return actionConcurrencyMax
		}
		return oldMax
	}
	if s.db != nil {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT max_concurrent FROM agent_task_concurrency WHERE task_id=?`, taskID).Scan(&n)
		if err == nil {
			return n, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		var oldMax int
		err = s.db.QueryRowContext(ctx, `SELECT max_members FROM agent_task_dispatch_grants WHERE task_id=?`, taskID).Scan(&oldMax)
		if errors.Is(err, sql.ErrNoRows) {
			return actionConcurrencyDefault, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		return seed(oldMax), false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n, ok := s.limits[taskID]; ok {
		return n, true, nil
	}
	if g, ok := s.grants[taskID]; ok {
		return seed(g.MaxMembers), false, nil
	}
	return actionConcurrencyDefault, false, nil
}

// setLimit 写一条行动的上限（覆盖）。调用方先过 validActionConcurrency。
func (s *actionGrantStore) setLimit(ctx context.Context, taskID, owner string, n int, by string) error {
	if s == nil {
		return errors.New("request_unavailable")
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `INSERT INTO agent_task_concurrency(task_id, owner, max_concurrent, updated_by, updated_at) VALUES(?,?,?,?,?)
			ON DUPLICATE KEY UPDATE max_concurrent=VALUES(max_concurrent), updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
			taskID, owner, n, by, time.Now().UTC())
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limits == nil {
		s.limits = map[string]int{}
	}
	s.limits[taskID] = n
	return nil
}

// ── 现算在跑数 ──────────────────────────────────────────────────────────────

// actionMaxConcurrent 是这条行动此刻的上限；读不到就按默认（宁可按默认放行一次，也不因为读库抖动把整条行动卡死——
// 真正的判定在 reserveMemberSlot 里再读一遍，那里读不到会直接失败）。
func (a *App) actionMaxConcurrent(ctx context.Context, taskID string) int {
	n, _, err := a.actionGrants.limitOf(ctx, taskID)
	if err != nil || !validActionConcurrency(n) {
		return actionConcurrencyDefault
	}
	return n
}

// ── 串行：按行动加锁 ─────────────────────────────────────────────────────────

var actionStartMutexes sync.Map // taskID → *sync.Mutex

func actionStartLockName(taskID string) string {
	name := "kite_act_" + taskID
	if len(name) > 60 {
		sum := sha256.Sum256([]byte(taskID))
		name = "kite_act_" + hex.EncodeToString(sum[:])[:40]
	}
	return name
}

// 释放锁 / 丢弃坏连接的上限：不能因为网络断了就让释放一直挂着。
const actionLockReleaseTimeout = 5 * time.Second

// testHookAfterLimitRead 只给测试用：停在「读到当前上限」与「写入」之间，复现竞态。生产为 nil。
var testHookAfterLimitRead func()

// lockActionStart 取这条行动的「起成员 / 改上限」锁：进程内互斥 + 有库时再加 MySQL 命名锁（多副本 / 滚动发布时也串行）。
// 锁内只做「数 + 占位」「入表 + 占位转 consumed」「读后写上限」这些很短的事，不跨越起会话本身。
// 释放有超时；释放失败（连接已坏）就把这条连接丢弃，MySQL 在连接断开时自己放锁。
func (a *App) lockActionStart(ctx context.Context, taskID string) (func(), error) {
	v, _ := actionStartMutexes.LoadOrStore(taskID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	if a.actionGrants == nil || a.actionGrants.db == nil {
		return mu.Unlock, nil
	}
	conn, err := a.actionGrants.db.Conn(ctx)
	if err != nil {
		mu.Unlock()
		return nil, errors.New("request_unavailable")
	}
	name := actionStartLockName(taskID)
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, 10)`, name).Scan(&got); err != nil || !got.Valid || got.Int64 != 1 {
		discardConn(conn)
		mu.Unlock()
		return nil, errors.New("request_unavailable")
	}
	return func() {
		rctx, cancel := context.WithTimeout(context.Background(), actionLockReleaseTimeout)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(rctx, `SELECT RELEASE_LOCK(?)`, name).Scan(&released); err != nil || !released.Valid || released.Int64 != 1 {
			discardConn(conn) // 释放没成功：这条连接可能已经坏了，不放回连接池，断开连接即放锁
		} else {
			_ = conn.Close()
		}
		mu.Unlock()
	}, nil
}

// discardConn 把一条不可信的连接标成坏连接丢掉（不放回连接池）。
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

// reserveMemberSlot 在锁里只读数据库数一遍、没满就写入占位（有库时占位在数据库里，所有副本可见）。
// ok=false：已满，load / max 是此刻读到的数。读不到上限或读不到占用时一律失败（不放行）。
//
// 占位带租约代次（attempt）与派发归属（d）一并写进数据库：relay 重启后 started 才到时据此恢复完整归属；
// 起失败要用返回的 attempt 释放（只放自己这一轮）。
func (a *App) reserveMemberSlot(ctx context.Context, t AgentTask, plannedID, machineID, kind string, d sessionDispatch, rules *laneRuleDispatchInfo) (load memberLoad, max, attempt int, ok bool, err error) {
	var checkedLane *ActionLane
	var checkedGovernance string
	if t.Codename != "" && kind == reservationKindStart {
		fresh, e := a.loadCodenameTask(ctx, t.Owner, t.ID)
		if e != nil {
			return memberLoad{}, 0, 0, false, e
		}
		// Resolve project tracker references before taking the action lock. Inside the lock we
		// compare declarations/binding and repeat only local, bounded checks.
		lane, _, e := a.validateLaneDispatch(ctx, fresh, d.TaskLane, d.LaneOverrideReason)
		if e != nil {
			return memberLoad{}, 0, 0, false, e
		}
		current, e := a.loadCodenameTask(ctx, t.Owner, t.ID)
		if e != nil {
			return memberLoad{}, 0, 0, false, e
		}
		checkedLane, checkedGovernance = &lane, current.GovernanceJSON
	}

	unlock, err := a.lockActionStart(ctx, t.ID)
	if err != nil {
		return memberLoad{}, 0, 0, false, err
	}
	defer unlock()
	var dispatchLane *ActionLane
	if t.Codename != "" && kind == reservationKindStart {
		fresh, e := a.loadCodenameTask(ctx, t.Owner, t.ID)
		if e != nil {
			return memberLoad{}, 0, 0, false, e
		}
		lane, _, e := a.validateLaneDispatchChecked(ctx, fresh, d.TaskLane, d.LaneOverrideReason, false)
		if e != nil {
			return memberLoad{}, 0, 0, false, e
		}
		if checkedLane == nil || fresh.GovernanceJSON != checkedGovernance || laneDeclarationSHA(lane) != laneDeclarationSHA(*checkedLane) {
			return memberLoad{}, 0, 0, false, errors.New("preview_stale")
		}
		if snapshot := d.LaneSnapshot; snapshot != nil {
			if snapshot.DeclarationSHA != laneDeclarationSHA(lane) {
				return memberLoad{}, 0, 0, false, errors.New("preview_stale")
			}
			if snapshot.BriefVersion > 0 {
				doc, found, e := a.dossier.GetDoc(ctx, t.Owner, t.ID, snapshot.BriefPath, snapshot.BriefVersion)
				if e != nil {
					return memberLoad{}, 0, 0, false, e
				}
				if !found {
					return memberLoad{}, 0, 0, false, errors.New("lane_brief_required")
				}
				lane.Contract.BriefVersion = doc.Version
			}
		}
		g, e := governanceOf(fresh)
		if e != nil {
			return memberLoad{}, 0, 0, false, e
		}
		if g.Mode == "enforce" && (fresh.MainSessionID == "" || d.BySession != fresh.MainSessionID || fresh.EndedAt != nil) {
			return memberLoad{}, 0, 0, false, errNotActionHost
		}
		if g.Mode == "enforce" && d.TaskLane != "" {
			busy, e := a.actionGrants.laneReserved(ctx, t.Owner, t.ID, d.TaskLane, plannedID)
			if e != nil {
				return memberLoad{}, 0, 0, false, e
			}
			if busy {
				return memberLoad{}, 0, 0, false, errors.New("lane_already_active")
			}
		}
		if d.TaskLane != "" {
			now := time.Now().UTC()
			lane.DispatchDeclarationSHA = laneDeclarationSHA(lane)
			lane.Contract.DispatchedAt = &now
			lane.Contract.DispatchKey = plannedID
			lane.Contract.DependencyOverrideReason = d.LaneOverrideReason
			lane.UpdatedAt = now
			// A concurrent delivery/block declaration remains authoritative input;
			// this write only records the new dispatch snapshot.
			lane.Status = ""
			dispatchLane = &lane
		}
	}
	n, _, readErr := a.actionGrants.limitOf(ctx, t.ID)
	if readErr != nil || !validActionConcurrency(n) {
		return memberLoad{}, 0, 0, false, errors.New("request_unavailable")
	}
	max = n
	load, err = a.actionLoad(ctx, t, plannedID)
	if err != nil {
		return memberLoad{}, 0, 0, false, err
	}
	if load.Total() >= max {
		return load, max, 0, false, nil
	}
	state, attempt, err := a.actionGrants.reserveRow(ctx, memberReservation{SessionID: plannedID, TaskID: t.ID, Owner: t.Owner, MachineID: machineID, Kind: kind, Dispatch: reservationDispatchOf(d)})
	if err != nil {
		return memberLoad{}, 0, 0, false, errors.New("request_unavailable")
	}
	if state == reservationFenced {
		return load, max, attempt, false, hintedError{code: "dispatch_fenced", hint: "这次派发已经被取消了（确认没起来之后围栏），不会再起；请用新的 idempotencyKey 重新发起。"}
	}
	if dispatchLane != nil {
		info, materializeErr := a.materializeLaneBrief(ctx, t, dispatchLane)
		if materializeErr != nil {
			if releaseErr := a.actionGrants.releaseReservation(ctx, plannedID, attempt); releaseErr != nil {
				return memberLoad{}, 0, 0, false, errors.Join(materializeErr, releaseErr)
			}
			return memberLoad{}, 0, 0, false, materializeErr
		}
		if info.Snapshot != nil && !d.LaneSnapshot.sameBrief(info.Snapshot) {
			d.LaneSnapshot = info.Snapshot
			if err := a.actionGrants.updateReservationDispatch(ctx, plannedID, attempt, reservationDispatchOf(d)); err != nil {
				if releaseErr := a.actionGrants.releaseReservation(ctx, plannedID, attempt); releaseErr != nil {
					return memberLoad{}, 0, 0, false, errors.Join(err, releaseErr)
				}
				return memberLoad{}, 0, 0, false, err
			}
		}
		if rules != nil {
			*rules = info
		}
		if _, err = a.upsertLane(ctx, *dispatchLane); err != nil {
			if releaseErr := a.actionGrants.releaseReservation(ctx, plannedID, attempt); releaseErr != nil {
				return memberLoad{}, 0, 0, false, releaseErr
			}
			return memberLoad{}, 0, 0, false, err
		}
	}
	return load, max, attempt, true, nil
}

// ── 视图 ────────────────────────────────────────────────────────────────────

// actionConcurrencyView 是网页与 MCP 共用的「最多同时几路」视图。
// Running 是在跑的成员（不含主对话），Starting 是正在启动 / 恢复、会话还没在跑的占位，两者不重叠；占着名额的是两者之和。
type actionConcurrencyView struct {
	MaxConcurrent int  `json:"maxConcurrent"`
	Running       int  `json:"running"`
	Starting      int  `json:"starting"`
	Remaining     int  `json:"remaining"`
	Full          bool `json:"full"`
	// StartingSessionIDs：启动中成员的会话号（网页按会话号去重，不把两个不同时刻的计数相加）。
	StartingSessionIDs []string `json:"startingSessionIds,omitempty"`
}

func (a *App) actionConcurrencyViewOf(ctx context.Context, t AgentTask) actionConcurrencyView {
	max := a.actionMaxConcurrent(ctx, t.ID)
	load, _ := a.actionLoad(ctx, t, "")
	remaining := max - load.Total()
	if remaining < 0 {
		remaining = 0
	}
	view := actionConcurrencyView{MaxConcurrent: max, Running: load.Running, Starting: load.Starting, Remaining: remaining, Full: load.Total() >= max}
	if load.Starting > 0 {
		view.StartingSessionIDs = a.startingSessionIDs(ctx, t)
	}
	return view
}

// approvalModeOf 是这条行动的审批方式：auto = 不逐个问（有未收回的授权），ask = 逐个问我。
func (a *App) approvalModeOf(ctx context.Context, t AgentTask) string {
	if a.activeGrantViewFor(ctx, t) != nil {
		return "auto"
	}
	return "ask"
}

// ── 改上限：网页（用户本人，立即生效）────────────────────────────────────────

func (a *App) getActionConcurrency(c *gin.Context) {
	_, t, ok := a.webGrantTask(c)
	if !ok {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.actionConcurrencyViewOf(c.Request.Context(), t))
}

// putActionConcurrency：用户本人改这条行动的上限（调高调低都立即生效）。
func (a *App) putActionConcurrency(c *gin.Context) {
	actor, t, ok := a.webGrantTask(c)
	if !ok {
		return
	}
	var req struct {
		MaxConcurrent int `json:"maxConcurrent"`
	}
	if decodeStrictJSONBody(c, 4<<10, &req) != nil || !validActionConcurrency(req.MaxConcurrent) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_concurrency"})
		return
	}
	if t.EndedAt != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "action_ended"})
		return
	}
	if err := a.setActionConcurrency(c.Request.Context(), t, req.MaxConcurrent, "user:"+actor); err != nil {
		writeGrantError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.actionConcurrencyViewOf(c.Request.Context(), t))
}

// setActionConcurrency 写上限并记审计。调用方负责权限（用户本人 / 用户已同意的决定）。与智能体「调低」共用同一把行动锁，
// 谁先谁后有确定顺序，不会互相覆盖。
func (a *App) setActionConcurrency(ctx context.Context, t AgentTask, n int, by string, expected ...int) error {
	unlock, err := a.lockActionStart(ctx, t.ID)
	if err != nil {
		return err
	}
	defer unlock()
	prev, _, err := a.actionGrants.limitOf(ctx, t.ID)
	if len(expected) > 0 {
		if err != nil {
			return errors.New("request_unavailable")
		}
		if prev != expected[0] {
			return errors.New("preview_stale")
		}
	}
	if err := a.actionGrants.setLimit(ctx, t.ID, t.Owner, n, by); err != nil {
		return errors.New("request_unavailable")
	}
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: t.Owner, SessionID: t.MainSessionID, Result: "limit_set",
		Detail: appAuditDetail(ctx, fmt.Sprintf("task=%s by=%s from=%d to=%d", t.ID, by, prev, n))})
	return nil
}

// lowerActionConcurrency 是智能体的「调低」：在行动锁里重读**权威**当前值，写入那一刻仍必须小于它才写——
// 权限判断用的是读取的真实结果（读失败就失败），不是读错回落的默认值。applied=false 时 cur 是此刻的权威值。
func (a *App) lowerActionConcurrency(ctx context.Context, t AgentTask, n int, by string) (cur int, applied bool, err error) {
	unlock, err := a.lockActionStart(ctx, t.ID)
	if err != nil {
		return 0, false, err
	}
	defer unlock()
	cur, _, err = a.actionGrants.limitOf(ctx, t.ID)
	if err != nil || !validActionConcurrency(cur) {
		return 0, false, errors.New("request_unavailable")
	}
	if n >= cur {
		return cur, false, nil
	}
	if err := a.actionGrants.setLimit(ctx, t.ID, t.Owner, n, by); err != nil {
		return 0, false, errors.New("request_unavailable")
	}
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: t.Owner, SessionID: t.MainSessionID, Result: "limit_set",
		Detail: appAuditDetail(ctx, fmt.Sprintf("task=%s by=%s from=%d to=%d", t.ID, by, cur, n))})
	return cur, true, nil
}

// ── 改上限：智能体（调低直接生效，调高转用户决定）────────────────────────────

func (a *App) agentSetActionConcurrency(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.SetActionConcurrency, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalRaiseLimit, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p struct {
		ActionID      string `json:"actionId"`
		MaxConcurrent int    `json:"maxConcurrent"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil || len(p.ActionID) > 64 || !validActionConcurrency(p.MaxConcurrent) {
		return nil, errors.New("invalid_arguments")
	}
	t, err := a.liveOwnedTask(ctx, c.Owner, a.callerActionID(c, p.ActionID))
	if err != nil {
		return nil, err
	}
	// 谁能动上限：这条行动当前的主对话，或派出这条行动的会话 / 凭据（与结束行动同一口径）。成员不行。
	if !a.mayEndAction(ctx, c, t) {
		return nil, hintedError{code: "not_action_dispatcher", hint: "只有这个会话当前的主持的对话、或派出这个会话的对话 / 凭据能调整同时成员数；其它对话请让用户在云鸢里操作。"}
	}
	// 权限判断读权威值（读失败就失败）：读错回落的默认值只用于展示，不能用来决定「是不是在调低」。
	current, _, err := a.actionGrants.limitOf(ctx, t.ID)
	if err != nil || !validActionConcurrency(current) {
		return nil, errors.New("request_unavailable")
	}
	if testHookAfterLimitRead != nil {
		testHookAfterLimitRead()
	}
	if p.MaxConcurrent < current {
		if c.App != nil && c.App.AskFirst {
			return nil, errAppMustAsk
		}
		prev, applied, err := a.lowerActionConcurrency(ctx, t, p.MaxConcurrent, "agent:"+c.ID)
		if err != nil {
			return nil, err
		}
		if applied {
			return map[string]any{"status": "updated", "actionId": t.ID, "previous": prev, "view": a.actionConcurrencyViewOf(ctx, t)}, nil
		}
		current = prev // 读到之后别处改过：按此刻的权威值重新判断
	}
	if p.MaxConcurrent == current {
		return map[string]any{"status": "unchanged", "actionId": t.ID, "view": a.actionConcurrencyViewOf(ctx, t)}, nil
	}
	// 调高：只有用户本人能点头。生成一条「等你决定」，同意才生效；同一件事已经在等就回同一条，不重复发。
	return a.requestRaiseApproval(ctx, c, t, id, input, current, p.MaxConcurrent)
}

// revertLaneDispatch 撤回 reserveMemberSlot 在路上写的「已派出」记录（派出时间、派发键、越权理由）。
// 派发在最终准入时被设备用途闸拒绝，这一路并没有真的派出去；留着记录，路会显示成「已派出」，
// 后面的依赖判断和报告校验都会拿它当事实。只撤回键与本次占位一致的那一条，别人后来写的不动。
func (a *App) revertLaneDispatch(ctx context.Context, t AgentTask, laneKey, plannedID string) {
	laneKey = strings.TrimSpace(laneKey)
	if laneKey == "" || a.dossier == nil {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	lane, found, err := a.dossier.GetLane(cleanup, t.Owner, t.ID, laneKey)
	if err != nil || !found || lane.Contract == nil || lane.Contract.DispatchKey != plannedID {
		return
	}
	lane.DispatchDeclarationSHA = laneDeclarationSHA(lane)
	lane.Contract.DispatchedAt = nil
	lane.Contract.DispatchKey = ""
	lane.Contract.DependencyOverrideReason = ""
	lane.UpdatedAt = time.Now().UTC()
	if _, err := a.upsertLane(cleanup, lane); err != nil {
		a.log.Warn("relay: 派发被拒后撤回路的派出记录失败", zap.String("task", t.ID), zap.String("lane", laneKey), zap.Error(err))
	}
}
