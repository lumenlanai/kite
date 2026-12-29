package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// agent_tasks_store.go —— 陪同行动的持久状态。
//
// 一条陪同行动 = 一个任务：一个主对话（你和它商量的那个会话）+ 它派出的任务对话 + 每次交接的记录。
// 「哪个会话属于哪个任务、是什么角色」记在会话上（sessions.task_id / task_role）；任务本身只记名字、
// 当前主对话是谁，以及交接记录。主对话换人只走 CAS：只有当前主对话还是调用方看到的那个时才改。
//
// relay 权威：任务由 relay 在新建会话、旧会话首次派出或新建陪同行动时建，调用方自报的不作数。

// AgentTask 是一个陪同行动。
type AgentTask ext.AgentTask

// 结束原因（界面按码出话；sessions_ended 由自动收尾持久化）。
const (
	taskEndDone          = "done"
	taskEndAbandoned     = "abandoned"
	taskEndChangedCourse = "changed_course"
	taskEndOther         = "other"
	taskEndSessionsEnded = "sessions_ended"
)

func validTaskEndReason(r string) bool {
	switch r {
	case taskEndDone, taskEndAbandoned, taskEndChangedCourse, taskEndOther:
		return true
	}
	return false
}

func validStoredTaskEnd(end AgentTaskEnd) bool {
	return validTaskEndReason(end.Reason) || end.By == "system" &&
		(end.Reason == taskEndSessionsEnded || end.Reason == "team_member_disabled")
}

// AgentTaskEnd 是一次结束要落下的东西。
type AgentTaskEnd struct {
	CriteriaSnapshot *actionCriteriaSnapshot                                                 `json:"-"`
	MemoryCriteria   func(context.Context, string, string) ([]ActionCriterion, int64, error) `json:"-"`

	At     time.Time
	Reason string
	Note   string
	By     string
	Record string
}

// AgentTaskMember 是行动里一个对话的快照。
//
// 对话本身在 sessions 表里，行动记录平时直接读它；但会话一被移除（用户点「移除」、机器被移除时清会话），
// 那一行就没了—— 的行动记录完全靠机群里还剩下的会话拼，对话全被移除后整条行动从列表里消失，
// 用户 2026-10-04 反馈「行动记录里没有本次任务的任何历史记录和痕迹」。所以在删会话之前、以及结束行动时，
// 把它在这条行动里的样子写一份进来。
type AgentTaskMember struct {
	TaskID      string
	Owner       string
	SessionID   string
	Role        string
	MachineID   string
	MachineName string
	Agent       string
	Workspace   string
	Title       string
	Goal        string
	StartedAt   time.Time
	EndedAt     *time.Time
	EndCode     string
	LastNotice  *sessionNotice
	RemovedAt   *time.Time
	UpdatedAt   time.Time
}

// 交接由谁发起、交接说明由谁写。
const (
	handoffByUser  = "user"             // 用户在网页上发起
	handoffByAgent = ext.HandoffByAgent // 主对话里的智能体自己调用 handoff_task

	handoffBriefSelf  = "self"  // 原主对话自己写的交接说明
	handoffBriefRelay = "relay" // 云鸢按任务现状整理
)

// AgentTaskHandoff 是一次交接的记录（行动记录的时间线用）。
type AgentTaskHandoff struct {
	TaskID        string
	Owner         string
	FromSessionID string
	ToSessionID   string
	By            string
	BriefSource   string
	Brief         string
	At            time.Time
}

func bindMemDossier(dossier *memActionDossierStore, tasks AgentTaskStore) {
	dossier.tasks, _ = tasks.(*memAgentTaskStore)
	if m, ok := tasks.(*memAgentTaskStore); ok {
		m.dossier = dossier
	}
}

// actionInsightFacts 是 kite_list_action_insights 一页里的衍生字段。
type actionInsightFacts struct {
	HasRetroDoc bool
	MemberCount int
	ReworkCount int
}

// AgentTaskStore 是陪同行动的持久边界。
type AgentTaskStore interface {
	ListDeviceIDs(ctx context.Context, owner, taskID string) ([]string, error)
	codenameTaskStore
	CreateTask(ctx context.Context, t AgentTask) error
	MarkTaskDispatched(ctx context.Context, owner, id string) (AgentTask, error)
	DeleteTask(ctx context.Context, owner, id string) error
	GetTask(ctx context.Context, id string) (AgentTask, bool, error)
	// App reads must constrain both the account and the verified client before limiting results.
	GetTaskForClient(ctx context.Context, owner, client, id string) (AgentTask, bool, error)
	ListTasksForClient(ctx context.Context, owner, client, state string, limit int) ([]AgentTask, error)
	// SetTaskMain 只在当前主对话等于 expected 时改成 next；changed=false 表示别处先改了（返回现状）。
	SetTaskMain(ctx context.Context, owner, id, expected, next string, at time.Time) (AgentTask, bool, error)
	AppendHandoff(ctx context.Context, h AgentTaskHandoff) error
	ListHandoffs(ctx context.Context, owner, taskID string) ([]AgentTaskHandoff, error)

	// 结束与留痕。
	// EndTask 只在任务还没结束时落下结束信息；changed=false 表示早已结束（返回现状，结束信息不覆盖）。
	EndTask(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error)
	ReopenTaskForContinue(ctx context.Context, owner, id, sid string, at time.Time) (AgentTask, bool, error)
	// UpdateEndedTaskRecord 改写一条已结束行动的 record_json（结束之后收起成员的进展：放弃 / 被用户接手）；
	// 行动没结束时不动。调用方负责读-改-写的互斥。
	UpdateEndedTaskRecord(ctx context.Context, owner, id, record string) (AgentTask, error)
	// SaveMember 写（覆盖）一个对话在行动里的快照；RemovedAt 一旦写过就不会被后来的快照抹掉。
	SaveMember(ctx context.Context, m AgentTaskMember) error
	ListMembers(ctx context.Context, owner, taskID string) ([]AgentTaskMember, error)
	// ListMembersForTasks 一次读出多条行动的成员快照（按 task_id 分组，组内顺序同 ListMembers）。
	// 列表用它代替逐条 ListMembers：一页三十来条行动不该是三十来次往返。
	ListMembersForTasks(ctx context.Context, owner string, taskIDs []string) (map[string][]AgentTaskMember, error)
	// ListTasks 列出 owner 的行动，最近建的在前。
	ListTasks(ctx context.Context, owner string, limit int) ([]AgentTask, error)
	ListTasksByKind(ctx context.Context, owner, include string, limit int) ([]AgentTask, error)
	// TouchTaskHistory 打开一条已结束的行动：只写 history_at（= at），起止时间不动；
	// history_at 已在 sinceWindow 内则不写。返回写后的值，changed=false 表示没动。
	TouchTaskHistory(ctx context.Context, owner, id string, at time.Time) (time.Time, bool, error)
	// ListTasksPage 按页列出 owner 的行动。Ended=false：还没结束的（EndedAt 为空），最近建的在前，不翻页；
	// Ended=true：已结束的，最近结束的在前，同一时刻按 id 降序（与 (owner, ended_at, id) 升序索引同向倒扫），After 是上一页最后一行的位置。
	// 多取一行（最多 Limit+1）让调用方知道有没有下一页。
	ListTasksPage(ctx context.Context, owner string, q AgentTaskPageQuery) ([]AgentTask, error)
	ListEndedCodenameForRules(ctx context.Context, owner string, limit int) ([]AgentTask, error)
	// ActionInsightFacts 批量补齐行动洞察列表的衍生字段（≤3 条批量 IN 查询，不逐条 N+1）。
	ActionInsightFacts(ctx context.Context, owner string, taskIDs []string) (map[string]actionInsightFacts, error)
	// ListTaskLaunches 无分页截断，供账号档位引用完整性检查使用。
	ListTaskLaunches(ctx context.Context, owner string) ([]AgentTask, error)
	// ListUnendedTasks pages across owners for relay reconciliation only.
	ListUnendedTasks(ctx context.Context, afterID string, limit int) ([]AgentTask, error)
	// DeleteAccount 注销账号时清掉它的全部行动、交接与快照。
	DeleteAccount(ctx context.Context, owner string) error
}

var errAgentTaskInvalid = errors.New("agent task invalid")

const (
	agentTaskTitleMaxRunes = 200
	handoffBriefMaxBytes   = 64 << 10
	// 结束补充一句话、行动记录全文的上限（中文按字节算：记录里有收尾记录全文）。
	taskEndNoteMaxRunes  = 500
	taskRecordMaxBytes   = 256 << 10
	taskMemberTextRunes  = 200
	taskListDefaultLimit = 50
	taskListMaxLimit     = ext.TaskListMaxLimit
)

func validAgentTaskMember(m AgentTaskMember) bool {
	return strings.HasPrefix(m.TaskID, "tk_") && m.Owner != "" && m.SessionID != "" && len(m.SessionID) <= 160
}

// clampMember 把快照里给人看的字段裁到列宽之内（中文按字数裁）。
func clampMember(m AgentTaskMember) AgentTaskMember {
	m.Title, m.Goal = textx.TruncRunes(m.Title, taskMemberTextRunes), textx.TruncRunes(m.Goal, taskMemberTextRunes)
	m.MachineName = textx.TruncRunes(m.MachineName, 100)
	m.Workspace = textx.TruncRunes(m.Workspace, 1000)
	m.Agent, m.EndCode, m.Role = textx.TruncRunes(m.Agent, 32), textx.TruncRunes(m.EndCode, 64), textx.TruncRunes(m.Role, 16)
	return m
}

func validAgentTask(t AgentTask) bool {
	return strings.HasPrefix(t.ID, "tk_") && len(t.ID) <= 64 && strings.TrimSpace(t.Owner) != "" && len(t.Owner) <= 191 &&
		len(t.MainSessionID) <= 160 && len([]rune(t.Title)) <= agentTaskTitleMaxRunes && len(t.Agent) <= 64 && len(t.Effort) <= 40 && len(t.Model) <= wire.ModelValueMaxLen && len(t.LaunchClient) <= 64
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

type memAgentTaskStore struct {
	ca2TaskBinding
	mu       sync.RWMutex
	tasks    map[string]AgentTask
	handoffs map[string][]AgentTaskHandoff
	members  map[string]map[string]AgentTaskMember
	// codenames 是代号占用表（牵线 J1）：key = owner + 规范化代号。
	codenames map[string]memCodenameRow
	// dossier 是同一进程内存档存储，用于批量补齐行动洞察衍生字段；MySQL 实现直接查库。
	dossier *memActionDossierStore
}

func newMemAgentTaskStore() *memAgentTaskStore {
	return &memAgentTaskStore{tasks: map[string]AgentTask{}, handoffs: map[string][]AgentTaskHandoff{}, members: map[string]map[string]AgentTaskMember{}}
}

func (s *memAgentTaskStore) EndTask(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error) {
	return s.endTaskCA2(ctx, owner, id, end)
}

func (s *memAgentTaskStore) UpdateEndedTaskRecord(ctx context.Context, owner, id, record string) (AgentTask, error) {
	return s.updateEndedTaskRecordCA2(ctx, owner, id, record)
}

func (s *memAgentTaskStore) SaveMember(_ context.Context, m AgentTaskMember) error {
	if !validAgentTaskMember(m) {
		return errAgentTaskInvalid
	}
	m = clampMember(m)
	s.mu.Lock()
	defer s.mu.Unlock()
	byID := s.members[m.TaskID]
	if byID == nil {
		byID = map[string]AgentTaskMember{}
		s.members[m.TaskID] = byID
	}
	if prev, ok := byID[m.SessionID]; ok && prev.RemovedAt != nil && m.RemovedAt == nil {
		m.RemovedAt = prev.RemovedAt
	}
	m.StartedAt, m.UpdatedAt = m.StartedAt.UTC(), m.UpdatedAt.UTC()
	byID[m.SessionID] = m
	return nil
}

func (s *memAgentTaskStore) ListMembers(_ context.Context, owner, taskID string) ([]AgentTaskMember, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTaskMember{}
	for _, m := range s.members[taskID] {
		if m.Owner == owner {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, nil
}

func (s *memAgentTaskStore) ListMembersForTasks(ctx context.Context, owner string, taskIDs []string) (map[string][]AgentTaskMember, error) {
	out := make(map[string][]AgentTaskMember, len(taskIDs))
	for _, id := range taskIDs {
		members, err := s.ListMembers(ctx, owner, id)
		if err != nil {
			return nil, err
		}
		out[id] = members
	}
	return out, nil
}

func (s *memAgentTaskStore) ListTasks(_ context.Context, owner string, limit int) ([]AgentTask, error) {
	limit = clampTaskListLimit(limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTask{}
	for _, t := range s.tasks {
		if t.Owner == owner && t.DeletedAt == nil {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentTaskStore) GetTaskForClient(_ context.Context, owner, client, id string) (AgentTask, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[id]
	if !ok || owner == "" || client == "" || t.Owner != owner || t.LaunchClient != client || t.DeletedAt != nil {
		return AgentTask{}, false, nil
	}
	return t, true, nil
}

func (s *memAgentTaskStore) ListTasksForClient(_ context.Context, owner, client, state string, limit int) ([]AgentTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTask{}
	if owner == "" || client == "" {
		return out, nil
	}
	for _, t := range s.tasks {
		if t.Owner == owner && t.LaunchClient == client && t.DeletedAt == nil && (state == "" || t.State == state) {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID > out[j].ID
	})
	limit = clampTaskListLimit(limit)
	if limit > 50 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentTaskStore) ListTasksPage(_ context.Context, owner string, q AgentTaskPageQuery) ([]AgentTask, error) {
	limit := clampTaskListLimit(q.Limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTask{}
	for _, t := range s.tasks {
		if t.Owner != owner || t.DeletedAt != nil || (t.EndedAt != nil) != q.Ended || !matchesActionKind(t, q.Kind) {
			continue
		}
		if q.After != nil {
			k := t.CreatedAt.UnixMicro()
			if q.Ended {
				k = agentTaskEndedKey(t)
			}
			if k > q.After.Key || (k == q.After.Key && t.ID >= q.After.ID) {
				continue
			}
		}
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if q.Ended {
			ki, kj := agentTaskEndedKey(out[i]), agentTaskEndedKey(out[j])
			if ki != kj {
				return ki > kj
			}
			return out[i].ID > out[j].ID
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit+1 {
		out = out[:limit+1]
	}
	return out, nil
}

func (s *memAgentTaskStore) ListEndedCodenameForRules(_ context.Context, owner string, limit int) ([]AgentTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := []AgentTask{}
	for _, task := range s.tasks {
		if task.Owner == owner && task.DeletedAt == nil && task.EndedAt != nil && task.hasCodename() {
			rows = append(rows, task)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].EndedAt.Equal(*rows[j].EndedAt) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].EndedAt.After(*rows[j].EndedAt)
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (s *memAgentTaskStore) ListTaskLaunches(_ context.Context, owner string) ([]AgentTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTask{}
	for _, t := range s.tasks {
		if t.Owner == owner && t.DeletedAt == nil && t.LaunchJSON != "" {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *memAgentTaskStore) DeleteAccount(ctx context.Context, owner string) error {
	return s.deleteAccountCA2(ctx, owner)
}

// AgentTaskPageQuery 是 ListTasksPage 的参数。
type AgentTaskPageQuery = ext.AgentTaskPageQuery

// agentTaskEndedKey 是已结束行动在游标里的排序键：历史分组按 history_at 排，
// 旧行没有 history_at 时回落结束时间。
func agentTaskEndedKey(t AgentTask) int64 {
	if t.HistoryAt != nil {
		return t.HistoryAt.UnixMicro()
	}
	if t.EndedAt == nil {
		return 0
	}
	return t.EndedAt.UnixMicro()
}

func clampTaskListLimit(limit int) int {
	switch {
	case limit <= 0:
		return taskListDefaultLimit
	case limit > taskListMaxLimit:
		return taskListMaxLimit
	}
	return limit
}

func (s *memAgentTaskStore) CreateTask(ctx context.Context, t AgentTask) error {
	return s.createTaskCA2(ctx, t)
}

func (s *memAgentTaskStore) GetTask(ctx context.Context, id string) (AgentTask, bool, error) {
	if source, _ := ctx.Value(ca2TaskSourceKey{}).(bool); s.entity != nil && !source {
		return s.entity.Get(context.WithValue(ctx, ca2TaskReadSourceKey{}, ca2TaskLoader(s.loadTaskCA2)), id)
	}
	return s.loadTaskCA2(ctx, id)
}

func (s *memAgentTaskStore) SetTaskMain(ctx context.Context, owner, id, expected, next string, at time.Time) (AgentTask, bool, error) {
	return s.setTaskMainCA2(ctx, owner, id, expected, next, at)
}

func (s *memAgentTaskStore) AppendHandoff(_ context.Context, h AgentTaskHandoff) error {
	if h.TaskID == "" || h.Owner == "" || len(h.Brief) > handoffBriefMaxBytes {
		return errAgentTaskInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h.At = h.At.UTC()
	s.handoffs[h.TaskID] = append(s.handoffs[h.TaskID], h)
	return nil
}

func (s *memAgentTaskStore) ListHandoffs(_ context.Context, owner, taskID string) ([]AgentTaskHandoff, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTaskHandoff{}
	for _, h := range s.handoffs[taskID] {
		if h.Owner == owner {
			out = append(out, h)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// ActionInsightFacts 在内存档案存储里批量读取；未接上档案存储时返回空事实。
func (s *memAgentTaskStore) ActionInsightFacts(_ context.Context, owner string, taskIDs []string) (map[string]actionInsightFacts, error) {
	out := make(map[string]actionInsightFacts, len(taskIDs))
	if s.dossier == nil {
		return out, nil
	}
	s.dossier.mu.Lock()
	defer s.dossier.mu.Unlock()
	for _, id := range taskIDs {
		facts := actionInsightFacts{}
		versions := s.dossier.docs[docKey(id, actionRetroPath)]
		var last *ActionDoc
		for i := range versions {
			if versions[i].Owner == owner && (last == nil || versions[i].Version > last.Version) {
				last = &versions[i]
			}
		}
		if last != nil {
			facts.HasRetroDoc = last.State == "" || last.State == "active"
		}
		seen := map[string]bool{}
		for _, lane := range s.dossier.lanes[id] {
			if lane.Owner != owner {
				continue
			}
			if !seen[lane.LaneKey] {
				seen[lane.LaneKey] = true
				facts.MemberCount++
			}
			if lane.Contract != nil {
				for _, review := range lane.Contract.Reviews {
					if review.Verdict == "must_fix" {
						facts.ReworkCount++
					}
				}
			}
		}
		out[id] = facts
	}
	return out, nil
}

// ── MySQL 实现 ──────────────────────────────────────────────────────────────

type mysqlAgentTaskStore struct {
	ca2TaskBinding
	pg *MySQLStore
}

// NewMysqlAgentTaskStore 返回落 agent_tasks / agent_task_handoffs（迁移 0127）与 agent_task_members（0128）的实现。
func NewMysqlAgentTaskStore(pg *MySQLStore) AgentTaskStore { return newMysqlAgentTaskStoreCA2(pg) }

func (s *mysqlAgentTaskStore) CreateTask(ctx context.Context, t AgentTask) error {
	return s.createTaskCA2(ctx, t)
}

const agentTaskColumns = `id, owner, title, main_session_id, agent, effort, model, created_at, updated_at, ended_at, end_reason, end_note, ended_by, record_json,
	codename, codename_key, state, brief, goal_doc_path, launch_json, dossier_rev, notice_cursor, unhosted_at, unhosted_reminded_at, deleted_at, governance_json, origin, title_custom, brief_rev, launch_rev, codename_rev, governance_rev, refs_pruned_rev, history_at, launch_client, launch_request_hash, launch_pending`

func scanAgentTask(row rowScanner) (AgentTask, error) {
	var t AgentTask
	var ended, unhosted, reminded, deleted, historyAt sql.NullTime
	var record, launch, governance sql.NullString
	if err := row.Scan(&t.ID, &t.Owner, &t.Title, &t.MainSessionID, &t.Agent, &t.Effort, &t.Model, &t.CreatedAt, &t.UpdatedAt, &ended, &t.EndReason, &t.EndNote, &t.EndedBy, &record,
		&t.Codename, &t.CodenameKey, &t.State, &t.Brief, &t.GoalDocPath, &launch, &t.DossierRev, &t.NoticeCursor, &unhosted, &reminded, &deleted, &governance, &t.Origin, &t.TitleCustom, &t.BriefRev, &t.LaunchRev, &t.CodenameRev, &t.GovernanceRev, &t.RefsPrunedRev, &historyAt, &t.LaunchClient, &t.LaunchRequestHash, &t.LaunchPending); err != nil {
		return AgentTask{}, err
	}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	for _, f := range []struct {
		src sql.NullTime
		dst **time.Time
	}{{ended, &t.EndedAt}, {historyAt, &t.HistoryAt}, {unhosted, &t.UnhostedAt}, {reminded, &t.UnhostedRemindedAt}, {deleted, &t.DeletedAt}} {
		if f.src.Valid {
			at := f.src.Time.UTC()
			*f.dst = &at
		}
	}
	t.Record, t.LaunchJSON, t.GovernanceJSON = record.String, launch.String, governance.String
	return t, nil
}

func (s *mysqlAgentTaskStore) GetTask(ctx context.Context, id string) (AgentTask, bool, error) {
	if source, _ := ctx.Value(ca2TaskSourceKey{}).(bool); s.entity != nil && !source {
		return s.entity.Get(context.WithValue(ctx, ca2TaskReadSourceKey{}, ca2TaskLoader(s.loadTaskCA2)), id)
	}
	return s.loadTaskCA2(ctx, id)
}

func (s *mysqlAgentTaskStore) GetTaskForClient(ctx context.Context, owner, client, id string) (AgentTask, bool, error) {
	if owner == "" || client == "" {
		return AgentTask{}, false, nil
	}
	return s.readTaskQueryCA2(ctx, &ca2TaskQuery{
		SQL:  `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE owner=? AND BINARY owner=BINARY ? AND launch_client=? AND BINARY launch_client=BINARY ? AND id=? AND deleted_at IS NULL`,
		Args: []any{owner, owner, client, client, id}, Owner: owner,
	})
}

func (s *mysqlAgentTaskStore) ListTasksForClient(ctx context.Context, owner, client, state string, limit int) ([]AgentTask, error) {
	if owner == "" || client == "" {
		return []AgentTask{}, nil
	}
	limit = clampTaskListLimit(limit)
	if limit > 50 {
		limit = 50
	}
	query := `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE owner=? AND BINARY owner=BINARY ? AND launch_client=? AND BINARY launch_client=BINARY ? AND deleted_at IS NULL`
	args := []any{owner, owner, client, client}
	if state != "" {
		query += ` AND state=?`
		args = append(args, state)
	}
	query += ` ORDER BY updated_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	return s.scanTasksCA2(ctx, query, owner, false, args...)
}

func (s *mysqlAgentTaskStore) EndTask(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error) {
	return s.endTaskCA2(ctx, owner, id, end)
}

func (s *mysqlAgentTaskStore) UpdateEndedTaskRecord(ctx context.Context, owner, id, record string) (AgentTask, error) {
	return s.updateEndedTaskRecordCA2(ctx, owner, id, record)
}

func nullableString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *mysqlAgentTaskStore) SaveMember(ctx context.Context, m AgentTaskMember) error {
	if !validAgentTaskMember(m) {
		return errAgentTaskInvalid
	}
	m = clampMember(m)
	_, err := s.pg.db.ExecContext(ctx, `INSERT INTO agent_task_members
		(task_id, session_id, owner, role, machine_id, machine_name, agent, workspace, title, goal, started_at, ended_at, end_code, last_notice_json, removed_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE role=VALUES(role), machine_id=VALUES(machine_id), machine_name=VALUES(machine_name), agent=VALUES(agent),
		  workspace=VALUES(workspace), title=VALUES(title), goal=VALUES(goal), started_at=VALUES(started_at), ended_at=VALUES(ended_at),
		  end_code=VALUES(end_code), last_notice_json=VALUES(last_notice_json), removed_at=COALESCE(removed_at, VALUES(removed_at)), updated_at=VALUES(updated_at)`,
		m.TaskID, m.SessionID, m.Owner, m.Role, m.MachineID, m.MachineName, m.Agent, m.Workspace, m.Title, m.Goal,
		m.StartedAt.UTC(), nullableTime(m.EndedAt), m.EndCode, encodeSessionNotice(m.LastNotice), nullableTime(m.RemovedAt), m.UpdatedAt.UTC())
	return err
}

const agentTaskMemberColumns = `task_id, session_id, owner, role, machine_id, machine_name, agent, workspace, title, goal,
		started_at, ended_at, end_code, last_notice_json, removed_at, updated_at`

// agentTaskMembersPerTaskMax 是一条行动读回的成员快照上限（ListMembers 与批量读同一个口径）。
const agentTaskMembersPerTaskMax = 500

func (s *mysqlAgentTaskStore) ListMembers(ctx context.Context, owner, taskID string) ([]AgentTaskMember, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+agentTaskMemberColumns+`
		FROM agent_task_members WHERE task_id=? AND owner=? ORDER BY started_at, session_id LIMIT ?`, taskID, owner, agentTaskMembersPerTaskMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAgentTaskMembers(rows)
}

// ListMembersForTasks 走 idx_agent_task_members_owner (owner, task_id) 一次取回；每条行动仍只留前 500 个。
func (s *mysqlAgentTaskStore) ListMembersForTasks(ctx context.Context, owner string, taskIDs []string) (map[string][]AgentTaskMember, error) {
	out := make(map[string][]AgentTaskMember, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(taskIDs)+1)
	args = append(args, owner)
	for _, id := range taskIDs {
		args = append(args, id)
		out[id] = []AgentTaskMember{}
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+agentTaskMemberColumns+`
		FROM agent_task_members WHERE owner=? AND task_id IN (?`+strings.Repeat(",?", len(taskIDs)-1)+`)
		ORDER BY task_id, started_at, session_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members, err := scanAgentTaskMembers(rows)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		if list, ok := out[m.TaskID]; ok && len(list) < agentTaskMembersPerTaskMax {
			out[m.TaskID] = append(list, m)
		}
	}
	return out, nil
}

func scanAgentTaskMembers(rows *sql.Rows) ([]AgentTaskMember, error) {
	out := []AgentTaskMember{}
	for rows.Next() {
		var m AgentTaskMember
		var ended, removed sql.NullTime
		var notice sql.NullString
		if err := rows.Scan(&m.TaskID, &m.SessionID, &m.Owner, &m.Role, &m.MachineID, &m.MachineName, &m.Agent, &m.Workspace, &m.Title, &m.Goal,
			&m.StartedAt, &ended, &m.EndCode, &notice, &removed, &m.UpdatedAt); err != nil {
			return nil, err
		}
		m.StartedAt, m.UpdatedAt = m.StartedAt.UTC(), m.UpdatedAt.UTC()
		if ended.Valid {
			at := ended.Time.UTC()
			m.EndedAt = &at
		}
		if removed.Valid {
			at := removed.Time.UTC()
			m.RemovedAt = &at
		}
		m.LastNotice = decodeSessionNotice(notice.String)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *mysqlAgentTaskStore) ListTasks(ctx context.Context, owner string, limit int) ([]AgentTask, error) {
	return s.listTasksCA2(ctx, owner, limit)
}

// 行动列表按页取的三条查询（测试里对同一份 SQL 做 EXPLAIN，保证分页走 idx_agent_tasks_owner_ended）。
//
// 🔴 索引必须是普通升序的 (owner, ended_at, id)，查询用「同向倒扫」：ORDER BY ended_at DESC, id DESC，游标条件
// 也按这个顺序写（ended_at < ? OR (ended_at = ? AND id < ?)）。不要建 (owner, ended_at DESC, id ASC) 这种倒序索引、
// 也不要写「ended_at DESC, id ASC」：实测 MySQL 8.0.13 在倒序索引上读 OR 形式的游标条件会丢并列行（同一结束时间的
// 两行里，游标落在第一行时第二行翻不出来；忽略索引或改用升序索引都正确），而「ended_at DESC, id ASC」配升序索引
// 则要文件排序。排序键同值时按 id 降序，与内存实现一致。

func (s *mysqlAgentTaskStore) ListTasksPage(ctx context.Context, owner string, q AgentTaskPageQuery) ([]AgentTask, error) {
	return s.listTasksPageCA2(ctx, owner, q)
}

func (s *mysqlAgentTaskStore) ActionInsightFacts(ctx context.Context, owner string, taskIDs []string) (map[string]actionInsightFacts, error) {
	out := make(map[string]actionInsightFacts, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	for _, id := range taskIDs {
		out[id] = actionInsightFacts{}
	}
	ph := "?" + strings.Repeat(",?", len(taskIDs)-1)
	args := make([]any, 0, len(taskIDs)+2)
	args = append(args, owner)
	for _, id := range taskIDs {
		args = append(args, id)
	}
	// 1）档案表里复盘文档的最新版本仍为 active（只认最新版本，旧版本被删不算）。
	docArgs := append(append([]any{}, args...), actionRetroPath)
	rows, err := s.pg.db.QueryContext(ctx, `SELECT d.task_id FROM agent_task_docs d WHERE d.owner=? AND d.task_id IN (`+ph+`) AND d.path=? AND d.state='active' AND d.version=(SELECT MAX(m.version) FROM agent_task_docs m WHERE m.owner=d.owner AND m.task_id=d.task_id AND m.path=d.path)`, docArgs...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if f, ok := out[id]; ok {
			f.HasRetroDoc = true
			out[id] = f
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	// 2）一次读回该页全部成员分路：去重 lane_key 计成员/分路数，并在 Go 内存统计 must_fix 返工。
	rows, err = s.pg.db.QueryContext(ctx, `SELECT task_id, lane_key, contract_json FROM agent_task_lanes WHERE owner=? AND task_id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	seenLanes := make(map[string]map[string]bool, len(taskIDs))
	for rows.Next() {
		var id, laneKey string
		var raw sql.NullString
		if err := rows.Scan(&id, &laneKey, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		f, ok := out[id]
		if !ok {
			continue
		}
		seen := seenLanes[id]
		if seen == nil {
			seen = map[string]bool{}
			seenLanes[id] = seen
		}
		if !seen[laneKey] {
			seen[laneKey] = true
			f.MemberCount++
		}
		if raw.Valid {
			var contract struct {
				Reviews []struct {
					Verdict string `json:"verdict"`
				} `json:"reviews"`
			}
			if json.Unmarshal([]byte(raw.String), &contract) == nil {
				for _, review := range contract.Reviews {
					if review.Verdict == "must_fix" {
						f.ReworkCount++
					}
				}
			}
		}
		out[id] = f
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return out, nil
}

func (s *mysqlAgentTaskStore) ListTaskLaunches(ctx context.Context, owner string) ([]AgentTask, error) {
	return s.listTaskLaunchesCA2(ctx, owner)
}

func (s *mysqlAgentTaskStore) DeleteAccount(ctx context.Context, owner string) error {
	return s.deleteAccountCA2(ctx, owner)
}

func (s *mysqlAgentTaskStore) SetTaskMain(ctx context.Context, owner, id, expected, next string, at time.Time) (AgentTask, bool, error) {
	return s.setTaskMainCA2(ctx, owner, id, expected, next, at)
}

func (s *mysqlAgentTaskStore) AppendHandoff(ctx context.Context, h AgentTaskHandoff) error {
	if h.TaskID == "" || h.Owner == "" || len(h.Brief) > handoffBriefMaxBytes {
		return errAgentTaskInvalid
	}
	_, err := s.pg.db.ExecContext(ctx, `INSERT INTO agent_task_handoffs
		(task_id, owner, from_session_id, to_session_id, by_kind, brief_source, brief, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		h.TaskID, h.Owner, h.FromSessionID, h.ToSessionID, h.By, h.BriefSource, h.Brief, h.At.UTC())
	return err
}

func (s *mysqlAgentTaskStore) ListHandoffs(ctx context.Context, owner, taskID string) ([]AgentTaskHandoff, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT task_id, owner, from_session_id, to_session_id, by_kind, brief_source, brief, created_at
		FROM agent_task_handoffs WHERE task_id=? AND owner=? ORDER BY created_at, id LIMIT 200`, taskID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentTaskHandoff{}
	for rows.Next() {
		var h AgentTaskHandoff
		var brief sql.NullString
		if err := rows.Scan(&h.TaskID, &h.Owner, &h.FromSessionID, &h.ToSessionID, &h.By, &h.BriefSource, &brief, &h.At); err != nil {
			return nil, err
		}
		h.Brief, h.At = brief.String, h.At.UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *memAgentTaskStore) ListUnendedTasks(_ context.Context, afterID string, limit int) ([]AgentTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := []AgentTask{}
	for _, t := range s.tasks {
		if t.EndedAt == nil && t.ID > afterID {
			rows = append(rows, t)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	limit = clampTaskListLimit(limit)
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (s *mysqlAgentTaskStore) ListUnendedTasks(ctx context.Context, afterID string, limit int) ([]AgentTask, error) {
	return s.listUnendedTasksCA2(ctx, afterID, limit)
}

// DeleteTask compensates a newly created task before it is published. A codename the task had just reserved
// is released with it (otherwise the name would stay held by a task that no longer exists).
func (s *memAgentTaskStore) DeleteTask(ctx context.Context, owner, id string) error {
	return s.deleteTaskCA2(ctx, owner, id)
}
func (s *mysqlAgentTaskStore) DeleteTask(ctx context.Context, owner, id string) error {
	return s.deleteTaskCA2(ctx, owner, id)
}

func (s *mysqlAgentTaskStore) rawDeleteAccountCA2(ctx context.Context, owner string) error {
	for _, q := range []string{
		`DELETE FROM agent_task_members WHERE owner=?`,
		`DELETE FROM agent_task_handoffs WHERE owner=?`,
		`DELETE FROM agent_task_codenames WHERE owner=?`,
	} {
		if _, err := s.pg.db.ExecContext(ctx, q, owner); err != nil {
			return err
		}
	}
	return s.deleteTaskOwnerRowsCA2(ctx, owner)
}

func (s *mysqlAgentTaskStore) rawDeleteTaskCA2(ctx context.Context, owner, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		hasBytes, err := storageTaskHasBytesTx(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		if hasBytes {
			return errors.New("storage_task_compensation_has_dossier")
		}

		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_task_codenames WHERE owner=? AND task_id=?", owner, id); err != nil {
			return err
		}
		err = s.deleteTaskRowCA2(ctx, tx, owner, id)
		return err
	})
}
