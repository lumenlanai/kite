package relay

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

// dispatch_notify.go —— 派出的会话有动静时，云鸢提醒派发它的会话。
//
// 主路径是派发者自己等：wait_events 或命令行 `kite-daemon wait-events`（Claude Code 放在后台跑，
// 等到即被叫醒）。派发者此刻没有等待覆盖这个派出会话时（忘了等、等到点没续、或它的智能体根本没有
// 「后台命令结束即叫醒」的能力），云鸢把一条标明来源的简短提醒送进派发者的终端——这是兜底。
// 提醒默认开启，派发时可以关（start_session notifyDispatcher=false），之后在网页或
// set_dispatch_notify 里随时改。

// memberNoticeMaxAge 之后还没送出去的提醒不再送：派发者那时早该自己看过一眼，迟到的一串提醒只会添乱。
// 事件本身仍可经 wait_events 拉取。
var memberNoticeMaxAge = 30 * time.Minute

// dispatchNotifyStore 记显式设置过的「是否提醒派发者」（默认提醒，只存设过的）。
type dispatchNotifyStore struct {
	mu   sync.Mutex
	rows map[string]bool // sessionID → enabled
	db   *sql.DB
}

func (s *dispatchNotifyStore) load(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id, enabled FROM session_dispatch_notify`)
	if err != nil {
		return err
	}
	defer rows.Close()
	loaded := map[string]bool{}
	for rows.Next() {
		var id string
		var enabled bool
		if err := rows.Scan(&id, &enabled); err != nil {
			return err
		}
		loaded[id] = enabled
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.rows = loaded
	s.mu.Unlock()
	return nil
}

func (s *dispatchNotifyStore) enabled(sessionID string) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[sessionID]
	return !ok || v
}

func (s *dispatchNotifyStore) set(ctx context.Context, owner, sessionID string, enabled bool) error {
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO session_dispatch_notify (owner,session_id,enabled,updated_at) VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE enabled=VALUES(enabled),updated_at=VALUES(updated_at)`, owner, sessionID, enabled, time.Now().UTC()); err != nil {
			return err
		}
	}
	s.mu.Lock()
	if s.rows == nil {
		s.rows = map[string]bool{}
	}
	s.rows[sessionID] = enabled
	s.mu.Unlock()
	return nil
}

// memberNoticeState 是某个派出会话最近一条提醒的下落（内存视图，供网页与会话工具显示）。
type memberNoticeState struct {
	Status string
	At     time.Time
	cursor uint64
}

func (q *memberNoticeQueue) noteState(member string, cursor uint64, status string) {
	if q == nil || member == "" {
		return
	}
	q.mu.Lock()
	if q.states == nil {
		q.states = map[string]memberNoticeState{}
	}
	if old, ok := q.states[member]; !ok || cursor > old.cursor || (cursor == old.cursor && status != "pending" && status != old.Status) {
		q.states[member] = memberNoticeState{Status: status, At: time.Now().UTC(), cursor: cursor}
	}
	q.mu.Unlock()
}

func (q *memberNoticeQueue) stateOf(member string) (memberNoticeState, bool) {
	if q == nil {
		return memberNoticeState{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	st, ok := q.states[member]
	return st, ok
}

// dispatcherNotice 是会话视图里的「完成后提醒派发者」：开关与最近一次的下落。
// state 是给界面查文案的码：delivered 已提醒 / watching 派发者正在等它 / watched 已直接交给在等的派发者 /
// queued 等对方空闲 / outdated 对方所在电脑的云鸢版本较旧、暂时提醒不了 / offline 对方已不在线 /
// expired 太久没送出、不再送 / failed 没送成 / off 已关闭 / read 已提醒且派发者已看过 /
// routine 最近只是例行进展（后台仍在跑等），没有打扰派发者 / gave_up 派发者一直忙，多次没送进去。
type dispatcherNotice struct {
	Enabled bool       `json:"enabled"`
	State   string     `json:"state,omitempty"`
	At      *time.Time `json:"at,omitempty"`
}

func (a *App) dispatcherNoticeView(s Session) *dispatcherNotice {
	recipient := a.memberRecipient(s)
	if recipient == "" {
		return nil
	}
	out := &dispatcherNotice{Enabled: a.dispatchNotify.enabled(s.ID)}
	if !out.Enabled {
		out.State = "off"
		return out
	}
	if a.agentEventWaiters.waitingNow(a.loopOwnerOf(s), recipient, s.ID) {
		out.State = "watching"
		return out
	}
	if st, ok := a.memberQueue.stateOf(s.ID); ok {
		out.State = dispatcherNoticeStateCode(st.Status)
		at := st.At
		out.At = &at
	}
	return out
}

func dispatcherNoticeStateCode(status string) string {
	switch status {
	case "injected":
		return "delivered"
	case "waiter":
		return "watched"
	case "busy", "draft", "unknown_screen", "pending":
		return "queued"
	case "outdated":
		return "outdated"
	case "recipient_gone", "ended":
		return "offline"
	case "disabled":
		return "off"
	case "expired":
		return "expired"
	case "failed", "unconfirmed":
		return "failed"
	case "read":
		return "read"
	case "routine":
		return "routine"
	case "gave_up":
		return "gave_up"
	}
	return "queued"
}

// ── 旧版 daemon 的兜底送达 ───────────────────────────────────────────────────
//
// 派发者所在机器的 daemon 早于 时没有专门的提醒通道；而一直有会话在跑的机器（协调者常驻的那台）
// 按「排空后升级」可能很久都升不了。旧 daemon 自 就会把「晚到的待决项答复」作为一条带来源的
// 输入送进会话（屏上停着菜单时不送），提醒借这条已上线的通道送达。
//
// 只对 Claude Code 派发者这样送：它忙时收到的输入会排进队列，空闲时直接开始新一轮；Codex 忙时回车不提交，
const legacyNoticePrefix = "mn_"

// noteLegacyNoticeDelivered 收旧 daemon 对兜底送达的回执（review.delivered，reqId 带 mn_ 前缀）。
func (a *App) noteLegacyNoticeDelivered(machineID string, ev wire.ReviewDelivered) {
	target, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeReviewDelivered)
	if !ok {
		return
	}
	q := a.memberQueue
	q.mu.Lock()
	rows := q.pending[ev.ReqID]
	if len(rows) > 0 && rows[0].Recipient == target.ID {
		delete(q.pending, ev.ReqID)
		delete(q.legacySent, ev.ReqID)
	} else {
		rows = nil
	}
	status := "failed"
	if ev.Via == wire.ReviewDeliveredInject {
		status = "injected"
		q.last[target.ID] = time.Now()
	}
	q.mu.Unlock()
	if len(rows) == 0 {
		return
	}
	if status == "failed" && ev.Reason == reviewDeliveredSessionGoneReason {
		status = "ended"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, row := range rows {
		if err := a.markMemberNotice(ctx, row, status); err != nil {
			a.log.Warn("member notice receipt persistence failed", zap.Error(err))
		}
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: rows[0].Owner, MachineID: machineID, SessionID: target.ID, Result: status, Detail: "source=member_events path=legacy"})
}

const reviewDeliveredSessionGoneReason = "session_gone"

// ── 设置 ─────────────────────────────────────────────────────────────────────

// setDispatchNotify 改一个派出会话的「完成后提醒派发者」。可以改的人：会话的主人（网页），
// 或派发它的那个会话 / 远程凭据（智能体）。
func (a *App) setDispatchNotify(ctx context.Context, owner, sessionID string, enabled bool) (map[string]any, error) {
	s, ok := a.sessions.Get(sessionID)
	if !ok || !a.sessionAccessibleTo(owner, sessionID) {
		return nil, errors.New("not_found")
	}
	if a.memberRecipient(s) == "" {
		return nil, errors.New("not_dispatched")
	}
	if err := a.dispatchNotify.set(ctx, owner, sessionID, enabled); err != nil {
		return nil, errors.New("request_unavailable")
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: sessionID, Result: "configured", Detail: "dispatch_notify=" + boolWord(enabled)})
	a.broadcastFleet()
	return map[string]any{"sessionId": sessionID, "notifyDispatcher": a.dispatcherNoticeView(s)}, nil
}

func boolWord(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func (a *App) agentSetDispatchNotify(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	var p struct {
		SessionID string `json:"sessionId"`
		Enabled   *bool  `json:"enabled"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.SessionID == "" || len(p.SessionID) > 160 || p.Enabled == nil {
		return nil, errors.New("invalid_arguments")
	}
	s, ok := a.sessions.Get(p.SessionID)
	if !ok || !a.sessionAccessibleTo(c.Owner, s.ID) || !a.agentMachineAllowed(c, s.MachineID) {
		return nil, errors.New("not_found")
	}
	if caller := callerSessionOf(c); caller != "" {
		if a.memberRecipient(s) != caller {
			return nil, errors.New("not_dispatcher")
		}
	} else if c.ID == "" || s.DispatchedByCredential != c.ID {
		return nil, errors.New("not_dispatcher")
	}
	return a.setDispatchNotify(ctx, c.Owner, s.ID, *p.Enabled)
}

// putDispatchNotify 是网页会话详情里的「有动静时提醒派发它的会话」开关，与 set_dispatch_notify 同一处落库。
func (a *App) putDispatchNotify(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var p struct {
		Enabled *bool `json:"enabled"`
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4097))
	if err != nil || len(raw) > 4096 || jsonx.DecodeStrict(raw, &p) != nil || p.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	s, ok := a.sessions.Get(c.Param("id"))
	if !ok || !a.ownsMachine(owner, s.MachineID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	out, err := a.setDispatchNotify(c.Request.Context(), owner, s.ID, *p.Enabled)
	if err != nil {
		switch err.Error() {
		case "not_found":
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		case "not_dispatched":
			c.JSON(http.StatusConflict, gin.H{"error": "not_dispatched"})
		default:
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, out)
}
