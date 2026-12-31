package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// action_reservations.go —— 行动里「正在启动 / 正在恢复」的成员占位（L 路，复审返工两轮后的形态）。
//
// 【拓扑前提：relay 单实例】仓库把「relay 只支持单实例」定为可核实的前提：scripts/check_relay_topology.py 在 CI 里检查 compose
// 合成模型，deploy-prod.sh 替换 relay 前在生产机上勘察。本文件按**单写者**设计：「本进程的连接表」可以当作 daemon 在线与否的
// 判据，进程内互斥锁加 MySQL 命名锁只是为了把「数 + 占位」「入表 + 占位转换」「读后写上限」串行；**多副本须先改这里**
// （连接表要变成全局可见、取消回执要路由到持有 daemon 连接的副本）。但**进程重启**必须正确：库里的占位、租约代次与派发归属
// 是重启之后唯一可信的事实，不依赖任何本机内存。
//
// 「占着名额」= 这条行动里 running 的成员会话（sessions 表）∪ 占位（state=starting）且会话还没在跑的那些。有库时读数据库，
// 没有库（dev / 测试）时用同形的内存实现。
//
// 占位的生命周期：
//   - starting：reserveMemberSlot 在锁内数完、没满就写入（带租约、租约代次 attempt、派发归属）；
//   - consumed：会话真的起来了（SessionStore.Start 在同一把锁里入表——归属取自占位里持久化的派发记录——再改成它）；
//   - released：派发在产生任何会话之前就失败了；
//   - fenced（墓碑）：租约到期，**且**拿到 daemon 对这个派发号「会话不存在」（session_not_found）的明确回执，或 daemon 权威离线
//     （本进程连接表里不在线、且已超过重连宽限——刚重启、daemon 还没重连不算离线）。在线但没回执、路由失败、普通 kill_failed
//     一律继续占位并重试。fenced 之后迟到的 session.started 一律拒绝并让 daemon 终结；墓碑永不按时间清理（daemon outbox 的
//     可靠投递没有过期），每个会话号只留一行。
//
// 取消 / 确认 / 释放 / 围栏都带 attempt 做 CAS，拿到锁之后还要复核当前租约确实到期——旧回执、旧扫描动不了新一轮。

const (
	reservationStarting = "starting"
	reservationConsumed = "consumed"
	reservationReleased = "released"
	reservationFenced   = "fenced"

	reservationKindStart  = "start"
	reservationKindResume = "resume"

	// reservationLease：占位的租约。到期只触发「对账」（对 daemon 发取消、等明确回执），不会直接释放名额。
	reservationLease = 3 * time.Minute
	// reservationCancelRetry：取消没有回执时，隔多久重发一次（在线但没回执只会继续占位并重试，不会放名额）。
	reservationCancelRetry = time.Minute
	// reservationReconnectGrace：daemon 离线要持续多久（且 relay 自己也已运行这么久）才算权威离线。
	reservationReconnectGrace = 3 * time.Minute
	// reservationCancelPrefix 是取消帧的 RequestID 前缀：reservation-cancel:<attempt>:<sessionID>，回执靠它认出是哪一轮。
	reservationCancelPrefix = "reservation-cancel:"
	// reservationKeep：已 consumed / released（非墓碑）的占位行保留多久。
	reservationKeep = 24 * time.Hour
)

// 对账每页多少行、一轮最多几页。
var (
	reclaimPageSize = 50
	reclaimMaxPages = 20
)

// errReservationFenced：这个会话的占位已经被围栏，迟到的 session.started 不能再登记。
var errReservationFenced = errors.New("reservation_fenced")

type memberReservation struct {
	SessionID    string
	TaskID       string
	Owner        string
	MachineID    string
	Kind         string
	State        string
	Attempt      int
	Tombstone    bool
	Dispatch     reservationDispatch
	CreatedAt    time.Time
	LeaseUntil   time.Time
	CancelSentAt *time.Time
	// NextCheckAt：下一次对账时间。对账过一次仍不确定的行被排到后面（轮转），空 = 还没对账过。
	NextCheckAt *time.Time
}

// reservationDispatch 是占位时一并持久化的派发归属（relay 重启后据此恢复，不依赖本机 pendingDispatch）。
type reservationDispatch struct {
	ContainerID  string             `json:"containerId,omitempty"`
	LaneSnapshot *laneStartSnapshot `json:"laneSnapshot,omitempty"`
	BySession    string             `json:"bySession,omitempty"`
	ByCredential string             `json:"byCredential,omitempty"`
	Ref          string             `json:"ref,omitempty"`
	Goal         string             `json:"goal,omitempty"`
	TaskRole     string             `json:"taskRole,omitempty"`
	TaskLane     string             `json:"taskLane,omitempty"`
}

func reservationDispatchOf(d sessionDispatch) reservationDispatch {
	return reservationDispatch{LaneSnapshot: d.LaneSnapshot, BySession: d.BySession, ByCredential: d.ByCredential, Ref: d.Ref, Goal: d.Goal, TaskRole: d.TaskRole, TaskLane: d.TaskLane}
}

func (r memberReservation) sessionDispatch() sessionDispatch {
	role := r.Dispatch.TaskRole
	if role == "" {
		role = taskRoleMember
	}
	return sessionDispatch{LaneSnapshot: r.Dispatch.LaneSnapshot, BySession: r.Dispatch.BySession, ByCredential: r.Dispatch.ByCredential, Ref: r.Dispatch.Ref, Goal: r.Dispatch.Goal,
		TaskID: r.TaskID, TaskRole: role, TaskLane: r.Dispatch.TaskLane}
}

// ── 存储（挂在 actionGrantStore 上，同一份 db / 内存）────────────────────────────

// reserveRow 写入一个新的占位（新一轮租约，attempt +1），返回写入后的状态与代次。
// 开成员（start）已经被围栏的会话号不复活（会话号由幂等键派生，换键就是新号）；恢复（resume）可以在墓碑之上开新一轮——
// 同一个会话号在 daemon 上同时只有一个进程，按会话号计数最多占一个名额。
func (s *actionGrantStore) reserveRow(ctx context.Context, r memberReservation) (string, int, error) {
	if s == nil {
		return "", 0, errors.New("request_unavailable")
	}
	now := time.Now().UTC()
	r.CreatedAt, r.LeaseUntil, r.State = now, now.Add(reservationLease), reservationStarting
	if s.db != nil {
		dispatch, _ := json.Marshal(r.Dispatch)
		const keep = `(state='fenced' AND VALUES(kind)='start')`
		_, err := s.db.ExecContext(ctx, `INSERT INTO action_member_reservations(session_id, task_id, owner, machine_id, kind, state, attempt, tombstone, dispatch_json, created_at, lease_until)
			VALUES(?,?,?,?,?,?,1,0,?,?,?)
			ON DUPLICATE KEY UPDATE
			 attempt=IF(`+keep+`, attempt, attempt+1),
			 task_id=IF(`+keep+`, task_id, VALUES(task_id)),
			 owner=IF(`+keep+`, owner, VALUES(owner)),
			 machine_id=IF(`+keep+`, machine_id, VALUES(machine_id)),
			 dispatch_json=IF(`+keep+`, dispatch_json, VALUES(dispatch_json)),
			 created_at=IF(`+keep+`, created_at, VALUES(created_at)),
			 lease_until=IF(`+keep+`, lease_until, VALUES(lease_until)),
			 cancel_sent_at=IF(`+keep+`, cancel_sent_at, NULL),
			 next_check_at=IF(`+keep+`, next_check_at, NULL),
			 settled_at=IF(`+keep+`, settled_at, NULL),
			 kind=IF(`+keep+`, kind, VALUES(kind)),
			 state=IF(`+keep+`, 'fenced', 'starting')`,
			r.SessionID, r.TaskID, r.Owner, r.MachineID, r.Kind, r.State, dispatch, r.CreatedAt, r.LeaseUntil)
		if err != nil {
			return "", 0, err
		}
		cur, found, err := s.reservationOf(ctx, r.SessionID)
		if err != nil || !found {
			return "", 0, errors.New("request_unavailable")
		}
		return cur.State, cur.Attempt, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reservations == nil {
		s.reservations = map[string]memberReservation{}
	}
	old, existed := s.reservations[r.SessionID]
	if existed && old.State == reservationFenced && r.Kind == reservationKindStart {
		return reservationFenced, old.Attempt, nil
	}
	r.Attempt = 1
	if existed {
		r.Attempt = old.Attempt + 1
		r.Tombstone = old.Tombstone
	}
	s.reservations[r.SessionID] = r
	return reservationStarting, r.Attempt, nil
}

func (s *actionGrantStore) reservationOf(ctx context.Context, sessionID string) (memberReservation, bool, error) {
	if s == nil {
		return memberReservation{}, false, nil
	}
	if s.db != nil {
		var (
			r        memberReservation
			cancel   sql.NullTime
			next     sql.NullTime
			tomb     int
			dispatch []byte
		)
		err := s.db.QueryRowContext(ctx, `SELECT session_id, task_id, owner, machine_id, kind, state, attempt, tombstone, dispatch_json, created_at, lease_until, cancel_sent_at, next_check_at
			FROM action_member_reservations WHERE session_id=?`, sessionID).
			Scan(&r.SessionID, &r.TaskID, &r.Owner, &r.MachineID, &r.Kind, &r.State, &r.Attempt, &tomb, &dispatch, &r.CreatedAt, &r.LeaseUntil, &cancel, &next)
		if errors.Is(err, sql.ErrNoRows) {
			return memberReservation{}, false, nil
		}
		if err != nil {
			return memberReservation{}, false, err
		}
		r.Tombstone = tomb == 1
		if len(dispatch) > 0 {
			_ = json.Unmarshal(dispatch, &r.Dispatch)
		}
		r.CreatedAt, r.LeaseUntil = r.CreatedAt.UTC(), r.LeaseUntil.UTC()
		if cancel.Valid {
			at := cancel.Time.UTC()
			r.CancelSentAt = &at
		}
		if next.Valid {
			at := next.Time.UTC()
			r.NextCheckAt = &at
		}
		return r, true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reservations[sessionID]
	return r, ok, nil
}

// startingLeases returns, for each of the given sessions whose reservation is
// still starting and not tombstoned, the lease end. One query for the whole set.
func (s *actionGrantStore) startingLeases(ctx context.Context, sessionIDs []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time, len(sessionIDs))
	if s == nil || len(sessionIDs) == 0 {
		return out, nil
	}
	if s.db != nil {
		args := make([]any, len(sessionIDs))
		for i, id := range sessionIDs {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT session_id, lease_until FROM action_member_reservations
			WHERE state='starting' AND tombstone=0 AND session_id IN (?`+strings.Repeat(",?", len(sessionIDs)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var lease time.Time
			if err := rows.Scan(&id, &lease); err != nil {
				return nil, err
			}
			out[id] = lease.UTC()
		}
		return out, rows.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range sessionIDs {
		if r, ok := s.reservations[id]; ok && !r.Tombstone && r.State == reservationStarting {
			out[id] = r.LeaseUntil
		}
	}
	return out, nil
}

// consumeReservation：会话真的起来了。只把 starting 改成 consumed（围栏的不动）。
func (s *actionGrantStore) consumeReservation(ctx context.Context, sessionID string) error {
	if s == nil {
		return nil
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET state='consumed', settled_at=? WHERE session_id=? AND state='starting'`, time.Now().UTC(), sessionID)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.reservations[sessionID]; ok && r.State == reservationStarting {
		r.State = reservationConsumed
		s.reservations[sessionID] = r
	}
	return nil
}

// releaseReservation：派发在产生任何会话之前就失败了，把占位还回去。只放自己这一轮（attempt 对得上、还是 starting）的；
// 曾经围栏过的会话号放回墓碑状态，不丢拦截记录。
func (s *actionGrantStore) releaseReservation(ctx context.Context, sessionID string, attempt int) error {
	if s == nil {
		return nil
	}
	now := time.Now().UTC()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET state=IF(tombstone=1,'fenced','released'), settled_at=? WHERE session_id=? AND state='starting' AND attempt=?`, now, sessionID, attempt)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.reservations[sessionID]; ok && r.State == reservationStarting && r.Attempt == attempt {
		if r.Tombstone {
			r.State = reservationFenced
		} else {
			r.State = reservationReleased
		}
		s.reservations[sessionID] = r
	}
	return nil
}

// fenceReservation：围栏（CAS：必须还是 starting 且 attempt 对得上）。返回是否真的变成了 fenced。
func (s *actionGrantStore) fenceReservation(ctx context.Context, sessionID string, attempt int) (bool, error) {
	if s == nil {
		return false, nil
	}
	now := time.Now().UTC()
	if s.db != nil {
		res, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET state='fenced', tombstone=1, settled_at=? WHERE session_id=? AND state='starting' AND attempt=?`, now, sessionID, attempt)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.reservations[sessionID]; ok && r.State == reservationStarting && r.Attempt == attempt {
		r.State, r.Tombstone = reservationFenced, true
		s.reservations[sessionID] = r
		return true, nil
	}
	return false, nil
}

// markCancelSent 记下这一轮取消发出的时间（CAS：attempt 对得上、仍是 starting）。
func (s *actionGrantStore) markCancelSent(ctx context.Context, sessionID string, attempt int) error {
	if s == nil {
		return nil
	}
	now := time.Now().UTC()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET cancel_sent_at=? WHERE session_id=? AND state='starting' AND attempt=?`, now, sessionID, attempt)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.reservations[sessionID]; ok && r.State == reservationStarting && r.Attempt == attempt {
		r.CancelSentAt = &now
		s.reservations[sessionID] = r
	}
	return nil
}

// expiredReservations：租约已到期、仍是 starting、且「到了下一次对账时间」的占位，按下一次对账时间（没对账过的按租约到期时间）
// 由早到晚给出。对账过一次仍不确定的行会被 deferReservation 排到后面——前排长期不确定的行轮转到队尾，
// 不会永久占住队首、把后排本可回收的租约饿死（调用方分页处理到没有新行为止）。
func (s *actionGrantStore) expiredReservations(ctx context.Context, now time.Time, limit int) ([]memberReservation, error) {
	if s == nil {
		return nil, nil
	}
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT session_id FROM action_member_reservations
			WHERE state='starting' AND lease_until < ? AND (next_check_at IS NULL OR next_check_at <= ?)
			ORDER BY COALESCE(next_check_at, lease_until), session_id LIMIT ?`, now.UTC(), now.UTC(), limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out := make([]memberReservation, 0, len(ids))
		for _, id := range ids {
			if r, ok, err := s.reservationOf(ctx, id); err == nil && ok {
				out = append(out, r)
			}
		}
		return out, nil
	}
	s.mu.Lock()
	var all []memberReservation
	for _, r := range s.reservations {
		if r.State == reservationStarting && r.LeaseUntil.Before(now) && (r.NextCheckAt == nil || !r.NextCheckAt.After(now)) {
			all = append(all, r)
		}
	}
	s.mu.Unlock()
	key := func(r memberReservation) time.Time {
		if r.NextCheckAt != nil {
			return *r.NextCheckAt
		}
		return r.LeaseUntil
	}
	sort.Slice(all, func(i, j int) bool {
		if !key(all[i]).Equal(key(all[j])) {
			return key(all[i]).Before(key(all[j]))
		}
		return all[i].SessionID < all[j].SessionID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// deferReservation：这一轮对账之后结果仍不确定（继续占位），把下一次对账排到 until 之后（只动这一轮 attempt 的）。
func (s *actionGrantStore) deferReservation(ctx context.Context, sessionID string, attempt int, until time.Time) {
	if s == nil {
		return
	}
	until = until.UTC()
	if s.db != nil {
		_, _ = s.db.ExecContext(ctx, `UPDATE action_member_reservations SET next_check_at=? WHERE session_id=? AND state='starting' AND attempt=?`, until, sessionID, attempt)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.reservations[sessionID]; ok && r.State == reservationStarting && r.Attempt == attempt {
		r.NextCheckAt = &until
		s.reservations[sessionID] = r
	}
}

// purgeReservations 清掉早已结案、且不是墓碑的占位行（墓碑永不按时间清理）。
func (s *actionGrantStore) purgeReservations(ctx context.Context, before time.Time) {
	if s == nil {
		return
	}
	if s.db != nil {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM action_member_reservations WHERE state IN ('consumed','released') AND tombstone=0 AND settled_at < ? LIMIT 500`, before.UTC())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.reservations {
		if (r.State == reservationConsumed || r.State == reservationReleased) && !r.Tombstone && r.CreatedAt.Before(before) {
			delete(s.reservations, id)
		}
	}
}

// ── 现算：running ∪ starting ──────────────────────────────────────────────────

// memberLoad 是一条行动里占着名额的成员数：Running 是在跑的成员会话，Starting 是占位且会话还没在跑的（两者不重叠）。
// 三个名字各管各的口径：在跑（Running）、启动中（Starting）、占用（Total = 占着的名额，判上限用它）。
type memberLoad struct {
	Running  int
	Starting int
}

func (l memberLoad) Total() int { return l.Running + l.Starting }

// loadDB 在**一条语句**里数完两部分（同一个读视图），只读数据库。exclude 是调用方自己这次占位的会话号。
func (s *actionGrantStore) loadDB(ctx context.Context, t AgentTask, exclude string) (memberLoad, error) {
	var l memberLoad
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM sessions WHERE task_id=? AND running=1 AND task_role NOT IN ('main','former') AND id<>? AND id<>?),
		(SELECT COUNT(*) FROM action_member_reservations r WHERE r.task_id=? AND r.state='starting' AND r.session_id<>?
			AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id=r.session_id AND s.running=1))`,
		t.ID, t.MainSessionID, exclude, t.ID, exclude).Scan(&l.Running, &l.Starting)
	return l, err
}

// startingSessionIDs 列出这条行动里正在启动的占位的会话号（给网页按会话号去重：占位的会话一旦出现在会话列表里就不再算「启动中」）。
func (a *App) startingSessionIDs(ctx context.Context, t AgentTask) []string {
	if a.actionGrants == nil {
		return nil
	}
	var ids []string
	if a.actionGrants.db != nil {
		rows, err := a.actionGrants.db.QueryContext(ctx, `SELECT r.session_id FROM action_member_reservations r WHERE r.task_id=? AND r.state='starting'
			AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id=r.session_id AND s.running=1) ORDER BY r.session_id`, t.ID)
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		return ids
	}
	a.actionGrants.mu.Lock()
	for id, r := range a.actionGrants.reservations {
		if r.TaskID == t.ID && r.State == reservationStarting {
			ids = append(ids, id)
		}
	}
	a.actionGrants.mu.Unlock()
	out := ids[:0]
	for _, id := range ids {
		if s, ok := a.sessions.Get(id); ok && s.Running {
			continue
		}
		out = append(out, id)
	}
	return out
}

// actionLoad 是这条行动此刻占着名额的成员数（running + starting）。有库只读数据库；没有库（dev / 测试）读本机内存：
// 先读占位、后读会话——占位只在会话入表之后才改状态，所以不会两边都漏掉。
func (a *App) actionLoad(ctx context.Context, t AgentTask, exclude string) (memberLoad, error) {
	if a.actionGrants == nil {
		return memberLoad{}, errors.New("request_unavailable")
	}
	if a.actionGrants.db != nil {
		l, err := a.actionGrants.loadDB(ctx, t, exclude)
		if err != nil {
			return memberLoad{}, errors.New("request_unavailable")
		}
		return l, nil
	}
	starting := map[string]struct{}{}
	a.actionGrants.mu.Lock()
	for id, r := range a.actionGrants.reservations {
		if r.TaskID == t.ID && r.State == reservationStarting && id != exclude {
			starting[id] = struct{}{}
		}
	}
	a.actionGrants.mu.Unlock()
	var l memberLoad
	for _, s := range a.sessions.List() {
		if s.TaskID != t.ID || !s.Running || s.ID == exclude {
			continue
		}
		delete(starting, s.ID)
		if taskRoleOf(t, s) == taskRoleMember {
			l.Running++
		}
	}
	l.Starting = len(starting)
	return l, nil
}

// reserveForResume：行动主对话恢复本行动的成员前先占位（与开成员同一个「数 + 占位」）。不是行动主对话在恢复自己行动的成员时
// 返回 (nil, nil)，不设门（用户本人在网页上恢复、其它会话的恢复照旧）。满了返回 action_concurrency_full。
func (a *App) reserveForResume(ctx context.Context, s Session) (func(), error) {
	c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		return nil, nil
	}
	t, isMain, err := a.actionMainCaller(ctx, c)
	if err != nil {
		return nil, err
	}
	if !isMain || s.TaskID != t.ID || taskRoleOf(t, s) != taskRoleMember {
		return nil, nil
	}
	load, max, attempt, reserved, err := a.reserveMemberSlot(ctx, t, s.ID, s.MachineID, reservationKindResume, sessionDispatch{TaskID: t.ID, TaskRole: taskRoleMember}, nil)
	if err != nil {
		return nil, err
	}
	if !reserved {
		return nil, actionConcurrencyFullError(load.Total(), max)
	}
	return func() { _ = a.actionGrants.releaseReservation(context.Background(), s.ID, attempt) }, nil
}

// ── 会话入表与占位的同一把锁 ────────────────────────────────────────────────────

// admitSessionStart 是 SessionStore.Start 的准入钩子：这个会话有占位时，在行动锁里完成「入表 + 占位改 consumed」，
// 与 reserveMemberSlot 的「数 + 占位」互斥——数的人要么看到占位、要么看到已在跑的会话，不会两边都漏；
// 占位已经被围栏的，拒绝登记（调用方让 daemon 终结它）。没有占位的会话（用户自己起的等）原样放行。
//
// relay 重启之后 started 才到：本机没有 pendingDispatch，这里用占位里持久化的派发归属补上（行动 / 角色 / 派发者 / 目的…），
// 让会话以**完整归属**入库，再消费占位——不会出现「已经在跑、却没有行动归属、从权威计数里消失」的会话。
func (a *App) admitSessionStart(ev wire.SessionStarted) (func(error), error) {
	noop := func(error) {}
	if a.actionGrants == nil || ev.SessionID == "" {
		return noop, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r, found, err := a.actionGrants.reservationOf(ctx, ev.SessionID)
	if err != nil {
		return nil, err
	}
	if !found {
		return noop, nil
	}
	if r.State == reservationFenced {
		return nil, errReservationFenced
	}
	unlock, err := a.lockActionStart(ctx, r.TaskID)
	if err != nil {
		return nil, err
	}
	cur, found, err := a.actionGrants.reservationOf(ctx, ev.SessionID)
	if err != nil {
		unlock()
		return nil, err
	}
	if found && cur.State == reservationFenced {
		unlock()
		return nil, errReservationFenced
	}
	if found && cur.State == reservationStarting {
		if _, hasPending := a.sessions.pendingDispatch.Load(ev.SessionID); !hasPending {
			a.sessions.NoteDispatch(ev.SessionID, cur.sessionDispatch())
		}
	}
	return func(startErr error) {
		defer unlock()
		if startErr != nil || !found {
			return
		}
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		if err := a.actionGrants.consumeReservation(cctx, ev.SessionID); err != nil {
			a.log.Warn("relay: 占位转 consumed 失败（对账会补）", zap.String("session", ev.SessionID), zap.Error(err))
		}
	}, nil
}

// fencedLateStart：迟到的 session.started 被围栏拒绝——会话已经在 daemon 上跑起来了，让它终结，不登记、不占名额。
func (a *App) fencedLateStart(machineID string, ev wire.SessionStarted) {
	a.log.Warn("relay: 占位已围栏，拒绝迟到的 session.started 并让 daemon 终结它",
		zap.String("machine", machineID), zap.String("session", ev.SessionID))
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: ev.StartedBy, SessionID: ev.SessionID, MachineID: machineID, Result: "fenced",
		Detail: "reason=reservation_fenced late_start=1"})
	a.killDaemonSession(machineID, ev.SessionID)
}

// ── 对账：到期 → 取消 → 明确回执 / 权威离线 → 围栏 ───────────────────────────────────

// reclaimReservations 对账租约到期的占位：先看会话是不是其实已经起来了；没有就对 daemon 发取消（带租约代次），
// 只有拿到「会话不存在」的明确回执、或 daemon 权威离线才围栏并放掉名额；在线但没回执就隔一段时间重发，继续占位。
// 每 30 秒由清扫调一次，幂等。
func (a *App) reclaimReservations(ctx context.Context) {
	if a.actionGrants == nil {
		return
	}
	// 分页处理到没有新行为止（每处理一行，不确定的会被排到后面，已决的离开队列，所以会收敛）；
	// 一轮最多 reclaimMaxPages 页，剩下的下一轮接着来。前排长期不确定的行不会挡住后排。
	seen := map[string]struct{}{}
	for page := 0; page < reclaimMaxPages; page++ {
		list, err := a.actionGrants.expiredReservations(ctx, time.Now(), reclaimPageSize)
		if err != nil {
			return
		}
		fresh := 0
		for _, r := range list {
			if _, dup := seen[r.SessionID]; dup {
				continue
			}
			seen[r.SessionID] = struct{}{}
			fresh++
			a.reclaimOne(ctx, r)
			// 仍不确定（还是 starting）就排到后面，下一次对账至少隔一个取消重发间隔。
			a.actionGrants.deferReservation(ctx, r.SessionID, r.Attempt, time.Now().Add(reservationCancelRetry))
		}
		if fresh == 0 || len(list) < reclaimPageSize {
			break
		}
	}
	a.actionGrants.purgeReservations(ctx, time.Now().Add(-reservationKeep))
}

func (a *App) reclaimOne(ctx context.Context, snapshot memberReservation) {
	unlock, err := a.lockActionStart(ctx, snapshot.TaskID)
	if err != nil {
		return
	}
	defer unlock()
	// 拿到锁之后复核：扫描选中它之后，它可能已被续租（新一轮）、起来了或已结案。
	cur, found, err := a.actionGrants.reservationOf(ctx, snapshot.SessionID)
	if err != nil || !found || cur.State != reservationStarting || cur.Attempt != snapshot.Attempt || !cur.LeaseUntil.Before(time.Now()) {
		return
	}
	// 会话其实已经起来了（回执 / 钩子丢了）：直接记 consumed。
	running, starting := a.reservedSessionRunning(ctx, cur)
	if starting {
		if err := a.actionGrants.renewStartingReservation(ctx, cur.SessionID, cur.Attempt); err != nil {
			a.log.Warn("could not renew the starting session reservation", zap.String("session", cur.SessionID), zap.Int("attempt", cur.Attempt), zap.Error(err))
		}
		return
	}
	if running {
		_ = a.actionGrants.consumeReservation(ctx, cur.SessionID)
		return
	}
	// No dispatch can occur before binding a real machine. This also closes
	// a restart between reserving the slot and persisting its container target.
	if cur.MachineID == "" && cur.Kind == reservationKindStart {
		if err := a.fenceReserved(ctx, cur, "container_start_timeout"); err != nil {
			a.log.Warn("relay: 容器启动超时后未能释放成员占位", zap.String("session", cur.SessionID), zap.Error(err))
		}
		return
	}
	if a.machineAuthoritativelyOffline(cur.MachineID) {
		if err := a.fenceReserved(ctx, cur, "offline"); err != nil {
			a.log.Warn("relay: 设备确认离线后未能释放成员占位", zap.String("session", cur.SessionID), zap.Error(err))
		}
		return
	}
	// 在线（或还在重连宽限里）：问 daemon 这个派发号的下落；没有明确回执就继续占位、隔一段时间重发。
	if cur.CancelSentAt != nil && time.Since(*cur.CancelSentAt) < reservationCancelRetry {
		return
	}
	if a.hub != nil && a.hub.DaemonOnline(cur.MachineID) {
		kf, ferr := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{RequestID: reservationCancelRequestID(cur.Attempt, cur.SessionID), SessionID: cur.SessionID})
		if ferr == nil {
			a.routeToDaemon(cur.MachineID, kf)
		}
	}
	_ = a.actionGrants.markCancelSent(ctx, cur.SessionID, cur.Attempt)
}

func reservationCancelRequestID(attempt int, sessionID string) string {
	return reservationCancelPrefix + strconv.Itoa(attempt) + ":" + sessionID
}

// parseReservationCancelRequestID 解出取消帧里的租约代次与会话号。
func parseReservationCancelRequestID(id string) (attempt int, sessionID string, ok bool) {
	rest, found := strings.CutPrefix(id, reservationCancelPrefix)
	if !found {
		return 0, "", false
	}
	num, sid, found := strings.Cut(rest, ":")
	if !found || sid == "" {
		return 0, "", false
	}
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return 0, "", false
	}
	return n, sid, true
}

// machineAuthoritativelyOffline：这台机器的 daemon 是不是「权威离线」。relay 单实例，本进程的连接表可以当判据，
// 但「刚重启、daemon 还没重连」不算离线：离线时长从 max(转离线时刻, 本进程启动时刻) 起算，要满重连宽限期。
func (a *App) machineAuthoritativelyOffline(machineID string) bool {
	if machineID == "" || a.hub == nil {
		return false
	}
	if a.hub.DaemonOnline(machineID) {
		return false
	}
	since := a.bootAt
	if m, ok := a.registry.Get(machineID); ok && m.OfflineSince.After(since) {
		since = m.OfflineSince
	}
	return time.Since(since) >= reservationReconnectGrace
}

// fenceReserved 围栏一个占位（CAS 带代次）并放掉名额。
func (a *App) fenceReserved(ctx context.Context, r memberReservation, why string) error {
	changed, err := a.actionGrants.fenceReservation(ctx, r.SessionID, r.Attempt)
	if changed {
		a.sessions.ForgetDispatch(r.SessionID)
		a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: r.Owner, SessionID: r.SessionID, MachineID: r.MachineID, Result: "fenced",
			Detail: "task=" + r.TaskID + " kind=" + r.Kind + " attempt=" + strconv.Itoa(r.Attempt) + " why=" + why + " reservation=1"})
	}
	return err
}

// plannedSessionIDOfStartRequest 从 session.start 的 RequestID 反推派发号：
// RequestID = "mcp_" + sessionCommandID(owner, key)（64 位十六进制），派发号 = sessionCommandSessionID(owner, key) = "s_" + uuid.NewSHA1(OID, 那串十六进制)，
// 两者一一对应，所以 daemon 只回 RequestID（会话还没诞生、没有 SessionID）时也能找到对应的占位。
func plannedSessionIDOfStartRequest(requestID string) (string, bool) {
	hexID, ok := strings.CutPrefix(requestID, "mcp_")
	if !ok || len(hexID) != 64 {
		return "", false
	}
	for _, c := range hexID {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return "s_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(hexID)).String(), true
}

// A terminal startup failure fences only the matching machine's unconsumed
// reservation so a late start cannot reclaim the member slot.
func (a *App) fenceFailedMemberStart(ctx context.Context, machineID, sid string) error {
	if a.actionGrants == nil {
		return nil
	}
	r, found, err := a.actionGrants.reservationOf(ctx, sid)
	if err != nil || !found || r.MachineID != machineID || r.State != reservationStarting || r.Kind != reservationKindStart {
		return err
	}
	unlock, err := a.lockActionStart(ctx, r.TaskID)
	if err != nil {
		return err
	}
	defer unlock()
	cur, found, err := a.actionGrants.reservationOf(ctx, sid)
	if err != nil || !found || cur.MachineID != machineID || cur.State != reservationStarting || cur.Attempt != r.Attempt {
		return err
	}
	if a.actionGrants.db != nil {
		var running bool
		err := a.actionGrants.db.QueryRowContext(ctx, `SELECT running FROM sessions WHERE id=?`, sid).Scan(&running)
		if running || (err != nil && !errors.Is(err, sql.ErrNoRows)) {
			return err
		}
	} else if s, found := a.sessions.Get(sid); found && s.Running {
		return nil
	}
	return a.fenceReserved(ctx, cur, "start_rejected")
}

// reservedSessionRunning：占位对应的会话此刻是不是在跑（有库读库）。
func (a *App) reservedSessionRunning(ctx context.Context, r memberReservation) (running, starting bool) {
	if a.actionGrants != nil && a.actionGrants.db != nil {
		var running int
		var phase wire.SessionPhaseValue
		err := a.actionGrants.db.QueryRowContext(ctx, `SELECT running,phase FROM sessions WHERE id=?`, r.SessionID).Scan(&running, &phase)
		return err == nil && running == 1, err == nil && phase == wire.PhasePreparing
	}
	s, ok := a.sessions.Get(r.SessionID)
	return ok && s.Running, ok && s.Phase == wire.PhasePreparing
}

func (s *actionGrantStore) renewStartingReservation(ctx context.Context, sid string, attempt int) error {
	until := time.Now().Add(reservationLease).UTC()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET lease_until=?,cancel_sent_at=NULL,next_check_at=NULL
			WHERE session_id=? AND state='starting' AND attempt=?`, until, sid, attempt)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.reservations[sid]; ok && r.State == reservationStarting && r.Attempt == attempt {
		r.LeaseUntil, r.CancelSentAt, r.NextCheckAt = until, nil, nil
		s.reservations[sid] = r
	}
	return nil
}

// noteReservationCancelAck 处理对取消帧（session.kill.result）的回执。返回是否是我们的取消回执。
// 只有 daemon 明确回了 session_not_found（它的登记表里没有这个派发号：还没起来 / 已经结束并移除）才围栏，
// 而且必须是**这一轮**（attempt 对得上、这一轮确实发出过取消、仍是 starting）的回执、租约确实已到期；
// accepted（它有这个会话，正在终结）、普通 kill_failed（有会话、关闭失败，进程可能还在）、旧 daemon 不带码的失败，
// 一律按「不确定」处理：继续占位。
func (a *App) noteReservationCancelAck(machineID string, res wire.SessionKillResult) bool {
	attempt, sid, ok := parseReservationCancelRequestID(res.RequestID)
	if !ok || a.actionGrants == nil {
		return false
	}
	if sid != res.SessionID || res.Status != wire.SessionKillFailed || (res.Code != wire.SessionKillCodeNotFound && res.Code != "session_starting") {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, found, err := a.actionGrants.reservationOf(ctx, sid)
	if err != nil || !found || r.MachineID != machineID || r.State != reservationStarting || r.Attempt != attempt || r.CancelSentAt == nil {
		return true
	}
	unlock, err := a.lockActionStart(ctx, r.TaskID)
	if err != nil {
		return true
	}
	defer unlock()
	cur, found, err := a.actionGrants.reservationOf(ctx, sid)
	if err != nil || !found || cur.State != reservationStarting || cur.Attempt != attempt || !cur.LeaseUntil.Before(time.Now()) {
		return true
	}
	if res.Code == "session_starting" {
		if err := a.actionGrants.renewStartingReservation(ctx, sid, attempt); err != nil {
			a.log.Warn("could not renew reservation after daemon startup acknowledgement", zap.String("session", sid), zap.Int("attempt", attempt), zap.Error(err))
		}
		return true
	}
	if err := a.fenceReserved(ctx, cur, "ack_not_found"); err != nil {
		a.log.Warn("relay: 取消回执确认会话不存在后未能释放成员占位", zap.String("session", cur.SessionID), zap.Error(err))
	}
	return true
}

// Bind the admitted container machine before any session dispatch or reconciliation.
func (s *actionGrantStore) bindReservationMachine(ctx context.Context, id string, attempt int, machine string) error {
	if machine == "" {
		return errors.New("not_found")
	}
	if s.db != nil {
		res, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET machine_id=? WHERE session_id=? AND attempt=? AND state='starting' AND (machine_id='' OR machine_id=?)`, machine, id, attempt, machine)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			r, found, e := s.reservationOf(ctx, id)
			if e != nil {
				return e
			}
			if !found || r.Attempt != attempt || r.State != reservationStarting || r.MachineID != machine {
				return errReservationFenced
			}
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reservations[id]
	if !ok || r.Attempt != attempt || r.State != reservationStarting || r.MachineID != "" && r.MachineID != machine {
		return errReservationFenced
	}
	r.MachineID = machine
	s.reservations[id] = r
	return nil
}
