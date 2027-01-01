package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	kitdigest "github.com/lumenlanai/kite/kit/digest"
	kitids "github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// agent_tasks_end.go —— 陪同行动的结束与留痕（反馈）。
//
// 原话：「陪同行动缺少结束的交互，直接结束会话又会导致行动记录里没有本次任务的任何历史记录和痕迹」。
// 两件事：
//   - **能结束**：行动页「结束这条行动」/ 智能体 end_action。先预览（谁会被关掉、谁保留），再确认；
//     确认幂等（任务只结束一次，CAS 在仓储上）。收尾记录可以请主对话自己写（它最清楚产出了哪些 PR、
//     版本、文件），也可以不写——记录的结构化部分（成员、时间线、产出线索）总在。
//   - **任何方式结束都留痕**：行动记录不再只靠机群里还剩下的会话拼。会话被移除之前，它在行动里的样子
//     先写进 agent_task_members（SessionStore 的删除钩子，所有删会话的路都经过它）；行动列表的历史由
//     服务端列出。对话全被移除，记录照样在。
//
// 服务端只回结构化数据与码，不写给人看的话（服务端没有账号语言）；收尾记录正文是主对话写的，原样存。

const (
	// taskEndRequestTTL：请主对话写收尾记录后，它可能要先做完手上那一轮——给足时间（同交接）。
	taskEndRequestTTL      = 2 * time.Hour
	taskEndSummaryMaxBytes = 64 << 10
	taskOutputsMax         = 40
	taskListCompanionsMax  = 30
)

// 结束行动时收起成员会话的等待上限（var：单测缩短）。
var (
	// taskEndCloseDelay：主对话自己结束并关掉自己时，它这一轮回复完之后再留的一小会儿，让最后一段话流出去。
	taskEndCloseDelay = 3 * time.Second
	// taskEndSelfTurnWait：等发起者这一轮回复完的上限（没有完成信号或这一轮卡住时，到点照常收起）；
	// taskEndSelfTurnPoll：等待中看它是否已经不在跑的间隔。
	taskEndSelfTurnWait = 10 * time.Minute
	taskEndSelfTurnPoll = time.Second
	// taskEndStopWait：关闭后等会话真正停下的时间；超时就不移除，留在列表里并在记录里标出。
	taskEndStopWait = 30 * time.Second
	// taskEndArchiveWait：刚被关闭的会话，等它的归档落下再移除（归档里的标题、目录取自会话）；归档不一定会有，到点就继续。
	taskEndArchiveWait = 10 * time.Second
	// taskEndRemoveRetry：移除遇到「还在收敛 / 正在恢复」时的重试间隔与次数。
	taskEndRemoveRetryEvery = 500 * time.Millisecond
	taskEndRemoveRetries    = 20
)

// taskEndSpec 是一次结束要做的事。
//
// Close（沿用旧字段名）：结束后要收起的对话——在跑的先关闭再归档；已结束的直接归档。
// 不在其中的对话保留：解除归属，继续存在。
type taskEndSpec struct {
	// 强制结束：只有网页上本人的确认票能带上；MCP 从不解析它（智能体要强制结束只能请本人在卡上选）。
	Force   bool   `json:"force,omitempty"`
	TaskID  string `json:"taskId"`
	Reason  string `json:"reason"`
	Note    string `json:"note,omitempty"`
	Summary string `json:"summary,omitempty"` // 主对话写的收尾记录；空 = 不写
	// Close（沿用旧字段名）：结束后要收起的对话——在跑的先关闭再归档；已结束的直接归档。
	// 不在其中的对话保留：解除归属，继续存在。
	Close   []string `json:"close,omitempty"`
	By      string   `json:"by"` // user / agent
	AskMain bool     `json:"askMain,omitempty"`
	Caller  string   `json:"caller,omitempty"` // 发起结束的会话（主对话自己结束时关它要晚一拍）
	// Digest：预览时结束门依据的摘要（条件 + 治理快照 + 复盘凭据）。确认时重新算门，摘要变了就是 action_end_conflict，
	// 让用户看一眼新的缺项再决定；空 = 系统调用方（并入、空行动收尾），不核对。
	Digest string `json:"digest,omitempty"`
}

// taskEndPendingFailed 是预览里「收尾请求没送到主对话」的事实，只带原因码，文案由前端按码出。
type taskEndPendingFailed struct {
	Reason string `json:"reason"`
}

// taskEndRequest 是网页上「请主对话写收尾记录」留下的那张请求。
type taskEndRequest struct {
	Prompt    string
	ID        string
	Owner     string
	Main      string
	Spec      taskEndSpec
	At        time.Time
	ExpiresAt time.Time
}

// taskEndFailure 记着「请主对话写收尾记录」的请求没能送到它那里：请求本身已经作废（不能再被取用），
// 这条只为预览如实说一句，到期或再发新请求时消失。
type taskEndFailure struct {
	Owner     string
	Reason    string // main_update_required / main_offline / main_unreachable
	ExpiresAt time.Time
}

// taskRecordDoc 是结束时写进 agent_tasks.record_json 的那份记录。
type taskRecordDoc struct {
	RetroDoc      *retroDocProof `json:"retroDoc,omitempty"`
	ForcedEnd     *forcedEndFact `json:"forcedEnd,omitempty"`
	Summary       string         `json:"summary,omitempty"`
	SummarySource string         `json:"summarySource,omitempty"` // self = 主对话写的；空 = 没写
	Outputs       []taskOutput   `json:"outputs,omitempty"`
	// Tidy：结束时选定要收起的对话（持久）。收起的进度由它加上会话是否还在、是否有协程在处理推出（见 tidyStateOf）。
	Tidy []string `json:"tidy,omitempty"`
	// TidyGaveUp：收起重试用尽仍没收掉的成员（持久）。之后续做都跳过它，状态判定显示 notTidied，留给用户手动处理。
	TidyGaveUp []string `json:"tidyGaveUp,omitempty"`
	// TidyReleased：行动结束之后用户对它做过操作（恢复、发送输入、改名等）的成员（持久）。
	// 用户接手了就退出收起名单，任何续做都不再碰它。
	TidyReleased []string `json:"tidyReleased,omitempty"`
}

// taskOutput 是从收尾记录、最后进展、交接说明里找出来的一条产出线索。
type taskOutput struct {
	Kind  string `json:"kind"` // link / pr / version / path
	Value string `json:"value"`
}

// taskMemberView 是行动记录里的一个对话（网页与 MCP 同一份）。
type taskMemberView = ext.TaskMemberView

// taskRecordView 是一条陪同行动的完整记录（GET /v1/tasks/:id 与 get_action 同一份）。
type taskRecordView struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"` // companion
	Title  string `json:"title"`
	Status string `json:"status"` // active / ended；带代号的行动另有 draft（定稿未启动）/ unhosted（没人主持）
	// 带代号的行动才有（牵线 J1）：旧客户端不读这几项，行为不变。
	Codename        string            `json:"codename,omitempty"`
	Brief           string            `json:"brief,omitempty"`
	DossierRevision uint64            `json:"dossierRevision,omitempty"`
	UnhostedAt      *time.Time        `json:"unhostedAt,omitempty"`
	CreatedAt       time.Time         `json:"createdAt"`
	EndedAt         *time.Time        `json:"endedAt,omitempty"`
	EndReason       string            `json:"endReason,omitempty"`
	EndNote         string            `json:"endNote,omitempty"`
	EndedBy         string            `json:"endedBy,omitempty"`
	MainSessionID   string            `json:"mainSessionId"`
	Summary         string            `json:"summary,omitempty"`
	SummarySource   string            `json:"summarySource,omitempty"`
	Outputs         []taskOutput      `json:"outputs"`
	Members         []taskMemberView  `json:"members"`
	Handoffs        []taskHandoffView `json:"handoffs"`
	// EndPending：已请主对话写收尾记录、它还没交回来（之前的时间）。
	EndPending *time.Time `json:"endPending,omitempty"`
	// EndPendingFailed：请主对话写收尾记录的请求送不到它那里（原因码）；有它时 EndPending 不再带，界面不能再说「正在整理」。
	EndPendingFailed *taskEndPendingFailed `json:"endPendingFailed,omitempty"`
	// Effective：主对话的生效配置（effort 空串 = 智能体默认）。老行动没有记下时按此刻主对话补；
	// 都不知道就不给，不猜。
	Effective *taskEffectiveView `json:"effective,omitempty"`
	// MemberGrant：这条行动当前有效的「不逐个问」授权（牵线 H-3）；没有就不带。
	MemberGrant *actionGrantView `json:"memberGrant,omitempty"`
	// ApprovalMode / MaxConcurrent / Running：审批方式（ask 逐个问我 / auto 不逐个问）与「最多同时几路」及此刻在跑数——两个独立设置。
	ApprovalMode  string `json:"approvalMode,omitempty"`
	MaxConcurrent int    `json:"maxConcurrent,omitempty"`
	Running       int    `json:"running"`
	Starting      int    `json:"starting"`
	// StartingSessionIDs：启动中成员的会话号（同列表项）。
	StartingSessionIDs []string `json:"startingSessionIds,omitempty"`
}

// taskListItem 是行动列表里的一条陪同行动（紧凑：MCP 客户端单次结果有上限）。
type taskListItem struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind,omitempty"`
	ServerID  string     `json:"serverId,omitempty"`
	MachineID string     `json:"machineId,omitempty"`
	Title     string     `json:"title"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"createdAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	// HistoryAt 是历史分组的排序键（打开过就变）；行上显示的时间仍是 EndedAt（R5）。
	HistoryAt *time.Time `json:"historyAt,omitempty"`
	EndReason string     `json:"endReason,omitempty"`
	// 带代号的行动才有（牵线 J1）。
	Codename        string `json:"codename,omitempty"`
	Brief           string `json:"brief,omitempty"`
	DossierRevision uint64 `json:"dossierRevision,omitempty"`
	Members         int    `json:"members"`
	// Running / Waiting 只数成员（不含主对话）；Starting 是正在启动 / 恢复、会话还没在跑的成员。
	Running  int `json:"running"`
	Starting int `json:"starting"`
	// StartingSessionIDs 是启动中成员的会话号：网页按会话号去重——占位的会话一旦出现在实时会话里，就不再算「启动中」。
	StartingSessionIDs []string `json:"startingSessionIds,omitempty"`
	Waiting            int      `json:"waiting"`
}

// machineNameOnly 取机器给人看的名字；查不到就不说（不拿机器 id 充数）。
func (a *App) machineNameOnly(machineID string) string {
	if a.registry == nil || machineID == "" {
		return ""
	}
	if m, ok := a.registry.Get(machineID); ok {
		if v := strings.TrimSpace(m.DisplayName); v != "" {
			return v
		}
		return strings.TrimSpace(m.Hostname)
	}
	return ""
}

// memberSnapshot 把一个会话此刻在行动里的样子做成快照。
func (a *App) memberSnapshot(t AgentTask, s Session, now time.Time) AgentTaskMember {
	m := AgentTaskMember{
		TaskID: t.ID, Owner: t.Owner, SessionID: s.ID, Role: taskRoleOf(t, s),
		MachineID: s.MachineID, MachineName: a.machineNameOnly(s.MachineID), Agent: s.Agent, Workspace: s.Workspace,
		Title: a.sessionDisplayTitle(s), Goal: s.Goal, StartedAt: s.StartedAt, EndedAt: s.EndedAt, EndCode: s.Code, UpdatedAt: now,
	}
	if s.LastNotice != nil {
		n := *s.LastNotice
		m.LastNotice = &n
	}
	return m
}

// noteTaskSessionRemoved 是 SessionStore 的删除钩子：会话属于某条陪同行动时，删之前把它的快照写进记录。
// 写失败拒绝删除并允许重试，不能以丢失行动历史为代价完成删除。
func (a *App) noteTaskSessionRemoved(s Session) error {
	return a.noteTaskSessionTakenOffList(s)
}

func (a *App) noteTaskSessionArchived(s Session) error {
	return a.noteTaskSessionTakenOffList(s)
}

func (a *App) noteTaskSessionTakenOffList(s Session) error {
	if s.TaskID == "" {
		return nil
	}
	if a.tasks == nil {
		return errors.New("request_unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	t, ok, err := a.tasks.GetTask(ctx, s.TaskID)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("task_not_found")
	}
	now := time.Now().UTC()
	m := a.memberSnapshot(t, s, now)
	// An ended action owns its frozen conclusion. Later removal only updates
	// availability; it must not replace that conclusion with subsequent progress.
	if t.EndedAt != nil {
		snapshots, listErr := a.tasks.ListMembers(ctx, t.Owner, t.ID)
		if listErr != nil {
			return listErr
		}
		for _, snapshot := range snapshots {
			if snapshot.SessionID == s.ID {
				m = snapshot
				break
			}
		}
	}
	m.UpdatedAt = now
	m.RemovedAt = &now
	if m.EndedAt == nil {
		m.EndedAt = &now
	}
	if err := a.tasks.SaveMember(ctx, m); err != nil {
		a.log.Warn("relay: 会话收起前写行动记录快照失败", zap.String("task", t.ID), zap.String("session", s.ID), zap.Error(err))
		return err
	}
	return nil
}

// taskMemberViews 合成一条行动的成员：在机群里的会话读现状，被移除的读快照；
// 结束时被保留下来的对话（已离开这条行动）按快照记的角色列出，状态读它现在的样子。
func (a *App) taskMemberViews(ctx context.Context, t AgentTask) ([]taskMemberView, error) {
	snaps, err := a.tasks.ListMembers(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	out := a.taskMemberViewsFrom(t, snaps, a.taskSessions(t.ID))
	a.attachArchiveIDs(ctx, t.Owner, out)
	return out, nil
}

// taskMemberViewsFrom 把快照与此刻在机群里的会话（按开始时间排好）合成成员视图；不读库、不挂归档。
// 列表一次读齐所有行动的快照后逐条调它，详情走 taskMemberViews。
func (a *App) taskMemberViewsFrom(t AgentTask, snaps []AgentTaskMember, sessions []Session) []taskMemberView {
	byID := map[string]taskMemberView{}
	order := []string{}
	put := func(v taskMemberView) {
		if _, seen := byID[v.SessionID]; !seen {
			order = append(order, v.SessionID)
		}
		byID[v.SessionID] = v
	}
	liveView := func(s Session, role string) taskMemberView {
		v := taskMemberView{
			SessionID: s.ID, Role: role, MachineID: s.MachineID, MachineName: a.machineNameOnly(s.MachineID),
			Agent: s.Agent, Workspace: s.Workspace, Title: a.sessionDisplayTitle(s), Goal: s.Goal, StartedAt: s.StartedAt, EndedAt: s.EndedAt,
			SuspendedAt: s.SuspendedAt, Running: s.Running, Waiting: s.Running && s.Blocked, Resumable: !s.Running && s.Resumable,
		}
		if s.TaskID == t.ID && t.hasCodename() {
			v.Lane = s.TaskLane
		}
		if s.LastNotice != nil {
			n := *s.LastNotice
			v.LastNotice = &n
		}
		return v
	}
	for _, m := range snaps {
		v := taskMemberView{
			SessionID: m.SessionID, Role: m.Role, MachineID: m.MachineID, MachineName: m.MachineName, Agent: m.Agent,
			Workspace: m.Workspace, Title: m.Title, Goal: m.Goal, StartedAt: m.StartedAt, EndedAt: m.EndedAt,
			Removed: m.RemovedAt != nil, LastNotice: m.LastNotice,
		}
		if s, ok := a.sessions.Get(m.SessionID); ok {
			v.Removed = false
			live := liveView(s, m.Role)
			if s.TaskID == t.ID {
				live.Role = taskRoleOf(t, s)
			}
			if live.LastNotice == nil {
				live.LastNotice = v.LastNotice
			}
			if live.MachineName == "" {
				live.MachineName = v.MachineName
			}
			if t.EndedAt != nil {
				// 只补分路显示名与当前可用性，角色、目标等历史事实仍读快照。
				if s.TaskID == t.ID && s.TaskLane != "" && t.hasCodename() {
					v.Title, v.Lane = live.Title, live.Lane
				}
				v.Running, v.Waiting, v.Resumable = live.Running, live.Waiting, live.Resumable
			} else {
				v = live
			}
		} else if !v.Removed && t.EndedAt == nil {
			// 快照在、会话却不在了（例如 relay 换库前的旧数据）：如实标成已移除。
			v.Removed = true
		}
		put(v)
	}
	for _, s := range sessions {
		if t.EndedAt != nil {
			if _, exists := byID[s.ID]; exists {
				continue
			}
		}
		put(liveView(s, taskRoleOf(t, s)))
	}
	out := make([]taskMemberView, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// attachArchiveIDs 给每个已结束的对话挂上它的会话归档（有的话）：行动记录里点进去就是那段对话的全文。
func (a *App) attachArchiveIDs(ctx context.Context, owner string, members []taskMemberView) {
	if a.archiveRepo == nil || len(members) == 0 {
		return
	}
	want := map[string]int{}
	for i, m := range members {
		if !m.Running {
			want[m.SessionID] = i
		}
	}
	if len(want) == 0 {
		return
	}
	list, err := a.archiveRepo.ListByAccount(ctx, owner, 1000)
	if err != nil {
		return
	}
	for _, ar := range list {
		if i, ok := want[ar.SessionID]; ok && members[i].ArchiveID == "" {
			members[i].ArchiveID = ar.ID
		}
	}
}

// taskStatusOf：手动结束过就是 ended；否则对话都结束了（含都被移除）也算结束，时间取最后结束的那个。
func taskStatusOf(t AgentTask, members []taskMemberView) (status string, endedAt *time.Time, reason string) {
	if t.EndedAt != nil {
		return "ended", t.EndedAt, t.EndReason
	}
	// 带代号的行动（牵线 J1）：状态由生命周期状态机说了算，不按成员现状推导——主对话没了是「没人主持」，不是「已结束」。
	if t.hasCodename() {
		return t.codenameState(), nil, ""
	}
	if len(members) == 0 {
		return "active", nil, ""
	}
	var last time.Time
	for _, m := range members {
		if m.Running || (m.SuspendedAt != nil && m.EndedAt == nil) {
			return "active", nil, ""
		}
		at := m.StartedAt
		if m.EndedAt != nil {
			at = *m.EndedAt
		}
		if at.After(last) {
			last = at
		}
	}
	return "ended", &last, taskEndSessionsEnded
}

func decodeTaskRecordDoc(raw string) taskRecordDoc {
	var doc taskRecordDoc
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &doc)
	}
	return doc
}

// buildTaskRecord 组一条陪同行动的完整记录。found=false：不存在或不是 owner 的。
func (a *App) buildTaskRecord(ctx context.Context, owner, id string) (taskRecordView, bool, error) {
	if a.tasks == nil {
		return taskRecordView{}, false, errors.New("request_unavailable")
	}
	t, found, err := a.tasks.GetTask(ctx, id)
	if err != nil {
		return taskRecordView{}, false, err
	}
	if !found || t.Owner != owner {
		return taskRecordView{}, false, nil
	}
	members, err := a.taskMemberViews(ctx, t)
	if err != nil {
		return taskRecordView{}, false, err
	}
	list, err := a.tasks.ListHandoffs(ctx, owner, t.ID)
	if err != nil {
		return taskRecordView{}, false, err
	}
	handoffs := make([]taskHandoffView, 0, len(list))
	for _, h := range list {
		handoffs = append(handoffs, taskHandoffView{At: h.At, FromSessionID: h.FromSessionID, ToSessionID: h.ToSessionID, By: h.By, BriefSource: h.BriefSource, Brief: h.Brief})
	}
	status, endedAt, reason := taskStatusOf(t, members)
	doc := decodeTaskRecordDoc(t.Record)
	if t.EndedAt != nil && len(doc.Tidy) > 0 {
		for i := range members {
			switch a.tidyStateOf(t, doc, members[i].SessionID) {
			case tidyStateTidying:
				members[i].Tidying = true
			case tidyStateOffline:
				members[i].WaitingOnline = true
				if s, ok := a.sessions.Get(members[i].SessionID); ok && a.memberRemovableNow(s) {
					members[i].RemoveNow = true
				}
			case tidyStateFailed:
				members[i].NotTidied = true
			}
		}
	}
	outputs := doc.Outputs
	if t.EndedAt == nil {
		// 还没手动结束：产出线索按此刻的最后进展与交接说明现找（结束时会定格进记录）。
		outputs = extractTaskOutputs(taskOutputSources("", members, list)...)
	}
	if outputs == nil {
		outputs = []taskOutput{}
	}
	view := taskRecordView{
		ID: t.ID, Kind: "companion", Title: t.Title, Status: status, CreatedAt: t.CreatedAt, EndedAt: endedAt, EndReason: reason,
		EndNote: t.EndNote, EndedBy: t.EndedBy, MainSessionID: t.MainSessionID,
		Summary: doc.Summary, SummarySource: doc.SummarySource, Outputs: outputs, Members: members, Handoffs: handoffs,
		Effective: a.taskEffective(ctx, t), MemberGrant: a.activeGrantViewFor(ctx, t),
		Codename: t.Codename, Brief: t.Brief, DossierRevision: t.DossierRev, UnhostedAt: t.UnhostedAt,
	}
	if t.EndedAt == nil {
		cv := a.actionConcurrencyViewOf(ctx, t)
		view.ApprovalMode, view.MaxConcurrent, view.Running, view.Starting = a.approvalModeOf(ctx, t), cv.MaxConcurrent, cv.Running, cv.Starting
		view.StartingSessionIDs = cv.StartingSessionIDs
	}
	if req, ok := a.pendingEndRequestFor(owner, t.ID); ok && t.EndedAt == nil {
		at := req.At
		view.EndPending = &at
	} else if f, ok := a.endFailureFor(owner, t.ID); ok && t.EndedAt == nil {
		view.EndPendingFailed = &taskEndPendingFailed{Reason: f.Reason}
	}
	return view, true, nil
}

// listTaskItems 列出 owner 的陪同行动（最近建的在前）。
func (a *App) listTaskItems(ctx context.Context, owner, include string, limit int) ([]taskListItem, error) {
	if a.tasks == nil {
		return []taskListItem{}, nil
	}
	tasks, err := a.tasks.ListTasksByKind(ctx, owner, include, limit)
	if err != nil {
		return nil, err
	}
	return a.taskItemsOf(ctx, owner, tasks, false)
}

// taskItemsOf 把一批行动补成列表行（成员数 / 在跑 / 等你 / 启动中）。只为传进来的这批行动付查询费用。
func (a *App) taskItemsOf(ctx context.Context, owner string, tasks []AgentTask, terminalHistory bool) ([]taskListItem, error) {
	var err error
	// 会话快照只取一次：逐条行动各扫一遍全部会话，是行动越多越慢的那种写法。
	live := map[string][]Session{}
	for _, s := range a.sessions.List() {
		if s.TaskID != "" {
			live[s.TaskID] = append(live[s.TaskID], s)
		}
	}
	for id := range live {
		sort.SliceStable(live[id], func(i, j int) bool { return live[id][i].StartedAt.Before(live[id][j].StartedAt) })
	}
	liveOnly := func(t AgentTask) bool { return len(live[t.ID]) > 0 && t.EndedAt == nil }
	// 🔴 要读快照的那些行动一次读齐（生产：一页三十来条已结束的行动，此前逐条各查一次成员、
	// 再各读一遍该账号最多一千条会话归档，串行几十次往返压在列表的时限上，库稍一慢整页就 503）。
	// 列表只要成员数与在跑 / 等你，用不到归档号，不挂归档。
	need := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if !liveOnly(t) {
			need = append(need, t.ID)
		}
	}
	snapshots := map[string][]AgentTaskMember{}
	if len(need) > 0 {
		snapshots, err = a.tasks.ListMembersForTasks(ctx, owner, need)
		if err != nil {
			return nil, err
		}
	}
	out := make([]taskListItem, 0, len(tasks))
	for _, t := range tasks {
		item := taskListItem{ID: t.ID, Kind: "companion", Title: t.Title, CreatedAt: t.CreatedAt, HistoryAt: t.HistoryAt, Codename: t.Codename, Brief: t.Brief, DossierRevision: t.DossierRev}
		var members []taskMemberView
		if liveOnly(t) {
			// 常见情形：对话都还在机群里，不必打库。
			for _, s := range live[t.ID] {
				members = append(members, taskMemberView{SessionID: s.ID, Role: taskRoleOf(t, s), StartedAt: s.StartedAt, EndedAt: s.EndedAt, SuspendedAt: s.SuspendedAt, Running: s.Running, Waiting: s.Running && s.Blocked})
			}
		} else {
			members = a.taskMemberViewsFrom(t, snapshots[t.ID], live[t.ID])
		}
		item.Status, item.EndedAt, item.EndReason = taskStatusOf(t, members)
		item.Members = len(members)
		if terminalHistory && t.EndedAt != nil && !t.hasCodename() && t.MainSessionID != "" {
			// The fleet's web window clips ended sessions, but their session
			// rows are still resident. The main session provides the grouping key.
			if s, ok := a.sessions.Get(t.MainSessionID); ok &&
				s.TaskID == t.ID && s.EndedAt != nil && wire.IsTerminalKind(s.Kind) &&
				s.Operator == "" && a.webSessionVisible(owner, s.ID) {
				item.Kind, item.ServerID, item.MachineID = s.Kind, s.ServerID, s.MachineID
			}
		}
		// 「在跑」只数成员（不含主对话和交接前的前主对话），与「最多同时几路」的判定、页头徽标、成员列表是同一个口径；
		// 「启动中」是已占位、会话还没在跑的成员（见 action_reservations.go）。
		for _, m := range members {
			if m.Role == taskRoleMember && m.Running {
				item.Running++
			}
			if m.Role == taskRoleMember && m.Waiting {
				item.Waiting++
			}
		}
		if t.EndedAt == nil {
			item.StartingSessionIDs = a.startingSessionIDs(ctx, t)
			item.Starting = len(item.StartingSessionIDs)
		}
		out = append(out, item)
	}
	return out, nil
}

// ── 产出线索 ──────────────────────────────────────────────────────────────

var (
	taskOutputURL     = regexp.MustCompile(`https?://[^\s<>"'（）()，。；、]+`)
	taskOutputPR      = regexp.MustCompile(`(?i)\bPR\s*#\d{1,7}\b`)
	taskOutputVersion = regexp.MustCompile(`\bv\d{1,3}\.\d{1,4}\.\d{1,5}(?:-rc\d{1,3})?\b`)
	taskOutputPath    = regexp.MustCompile(`(?:~|/home|/opt|/srv|/var|/etc|/Users)(?:/[\w.@+\-\p{Han}]+){2,}/?|\b(?:docs|apps|internal|scripts|deployments|evidence)/[\w.@+\-/]+`)
)

// taskOutputSources 把能找线索的文本收齐：收尾记录、每个对话最后一条进展、交接说明。
func taskOutputSources(summary string, members []taskMemberView, handoffs []AgentTaskHandoff) []string {
	out := []string{summary}
	for _, m := range members {
		if m.LastNotice != nil {
			out = append(out, m.LastNotice.Text)
		}
	}
	for _, h := range handoffs {
		if h.BriefSource == handoffBriefSelf {
			out = append(out, h.Brief)
		}
	}
	return out
}

// extractTaskOutputs 找出链接、PR 号、版本号、文件路径（能取多少取多少；去重，按出现先后，有上限）。
func extractTaskOutputs(texts ...string) []taskOutput {
	out := []taskOutput{}
	seen := map[string]bool{}
	add := func(kind, v string) {
		v = strings.TrimRight(strings.TrimSpace(v), ".,;:!?)]}>」』】")
		if v == "" || len(out) >= taskOutputsMax {
			return
		}
		key := kind + "\x00" + strings.ToLower(v)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, taskOutput{Kind: kind, Value: v})
	}
	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		urls := taskOutputURL.FindAllString(text, -1)
		for _, u := range urls {
			add("link", u)
		}
		// 链接里的路径与版本号不重复算。
		rest := taskOutputURL.ReplaceAllString(text, " ")
		for _, v := range taskOutputPR.FindAllString(rest, -1) {
			add("pr", "PR #"+strings.TrimLeft(strings.TrimSpace(v[2:]), " #"))
		}
		for _, v := range taskOutputVersion.FindAllString(rest, -1) {
			add("version", v)
		}
		for _, v := range taskOutputPath.FindAllString(rest, -1) {
			add("path", v)
		}
	}
	return out
}

// ── 结束 ──────────────────────────────────────────────────────────────────

// taskEndTidyCandidates 是结束时可以收起的对话：还在会话列表里、仍归这条行动的成员（在跑与否都算）。
// 已经被移除的只剩快照，没有什么可收的；已离开这条行动的不归它管。
func (a *App) taskEndTidyCandidates(taskID string, members []taskMemberView) []taskMemberView {
	out := []taskMemberView{}
	for _, m := range members {
		if m.Removed {
			continue
		}
		if s, ok := a.sessions.Get(m.SessionID); ok && s.TaskID == taskID {
			out = append(out, m)
		}
	}
	return out
}

// taskEndDefaultClose：默认收起所有仍在列表里的成员（含主对话）；用户可在预览中取消勾选以保留。
func taskEndDefaultClose(_ string, _ bool) bool {
	return true
}

// taskMemberState 是预览里给人看的状态：在跑 / 已关闭 / 已关闭但可继续 / 机器离线。
// 「机器离线」包括挂起、在跑却连不上机器、被 relay 单方面收尸而机器还没上线确认的——这些都不能立刻收起。
func (a *App) taskMemberState(m taskMemberView) string {
	if s, ok := a.sessions.Get(m.SessionID); ok && a.sessionNeedsMachine(s) {
		return "offline"
	}
	switch {
	case m.Running:
		return "running"
	case m.Resumable:
		return "resumable"
	}
	return "closed"
}

// previewTaskEnd 给结束对话框 / end_action 预览用。
func (a *App) previewTaskEnd(ctx context.Context, owner, taskID string) (taskRecordView, map[string]any, error) {
	rec, found, err := a.buildTaskRecord(ctx, owner, taskID)
	if err != nil {
		return taskRecordView{}, nil, errors.New("request_unavailable")
	}
	if !found {
		return taskRecordView{}, nil, errors.New("task_not_found")
	}
	type candidate struct {
		Lane         string `json:"lane,omitempty"`
		SessionID    string `json:"sessionId"`
		Role         string `json:"role"`
		Goal         string `json:"goal,omitempty"`
		Title        string `json:"title,omitempty"`
		MachineName  string `json:"machineName,omitempty"`
		Agent        string `json:"agent,omitempty"`
		Running      bool   `json:"running"`
		State        string `json:"state"` // running 在跑 / closed 已关闭 / resumable 已关闭但可继续 / offline 机器离线（挂起）
		DefaultClose bool   `json:"defaultClose"`
	}
	// sessions：结束后可收起的全部对话（在跑的先停止再收起，不在跑的直接收起）。
	sessions := []candidate{}
	for _, m := range a.taskEndTidyCandidates(rec.ID, rec.Members) {
		sessions = append(sessions, candidate{Lane: m.Lane, SessionID: m.SessionID, Role: m.Role, Goal: m.Goal, Title: m.Title, MachineName: m.MachineName, Agent: m.Agent, Running: m.Running, State: a.taskMemberState(m), DefaultClose: taskEndDefaultClose(m.Role, m.Running)})
	}
	task, found, err := a.tasks.GetTask(ctx, rec.ID)
	if err != nil || !found {
		return rec, nil, errors.New("request_unavailable")
	}
	gate, err := a.taskEndGate(ctx, task, false)
	if err != nil {
		return rec, nil, err
	}
	status := "ready"
	switch {
	case rec.Status == "ended":
		status = "ended"
	case !gate.CanEnd():
		status = "blocked"
	}
	blockers := gate.Blockers
	if blockers == nil {
		blockers = []endBlocker{}
	}
	out := map[string]any{
		"taskId": rec.ID, "title": rec.Title, "status": status, "sessions": sessions,
		"members": len(rec.Members), "handoffs": len(rec.Handoffs),
		"canEnd": gate.CanEnd(), "blockers": blockers, "mainReach": gate.Reach, "previewDigest": gate.Digest,
		"endPending": rec.EndPending,
	}
	if gate.Closure.BindingView != nil {
		view := *gate.Closure.BindingView
		view.CriteriaError = "" // 原因文案足够；结束弹框不暴露底层读取代号。
		out["bindingView"] = &view
	}
	if rec.EndPendingFailed != nil {
		out["endPendingFailed"] = rec.EndPendingFailed
	}
	// 代号行动：结束前还开着的待办一并列出——主持逐条决定转给项目管理应用、或明确放弃，不让它们随行动一起沉底。
	if rec.Codename != "" && a.dossier != nil {
		out["codename"] = rec.Codename
		if todos, err := a.dossier.ListTodos(ctx, owner, rec.ID, true); err == nil {
			out["openTodos"] = presentTodos(todos)
		}
	}
	return rec, out, nil
}

// validateTaskEndClose 核对要收起的对话都在这条行动里；已经被移除的忽略（没什么可收的）。
func (a *App) validateTaskEndClose(taskID string, members []taskMemberView, ids []string) ([]string, error) {
	in := map[string]taskMemberView{}
	for _, m := range members {
		in[m.SessionID] = m
	}
	out := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		m, ok := in[id]
		if !ok {
			return nil, errors.New("invalid_arguments")
		}
		if m.Removed || seen[id] {
			continue
		}
		if s, live := a.sessions.Get(id); !live || s.TaskID != taskID {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// performTaskEnd 结束一条陪同行动：定格每个对话的快照、写下记录、落结束信息（CAS），再按选择关掉对话。
// 已经结束过的再来一次，只回现状（幂等），不重写记录、不再关任何东西。
func (a *App) performTaskEnd(ctx context.Context, owner string, spec taskEndSpec) (map[string]any, error) {
	a.taskEndMu.Lock()
	defer a.taskEndMu.Unlock()
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	if !(validTaskEndReason(spec.Reason) || (spec.Reason == taskEndSessionsEnded && spec.By == "system")) || len(spec.Summary) > taskEndSummaryMaxBytes {
		return nil, errors.New("invalid_arguments")
	}
	t, found, err := a.tasks.GetTask(ctx, spec.TaskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner {
		return nil, errors.New("task_not_found")
	}
	if t.EndedAt != nil {
		return map[string]any{"status": "ended", "taskId": t.ID, "alreadyEnded": true, "endedAt": t.EndedAt}, nil
	}
	if spec.Force && spec.By != handoffByUser {
		return nil, errors.New(endHumanIdentity)
	}
	gate, err := a.taskEndGate(ctx, t, spec.Force)
	if err != nil {
		return nil, err
	}
	if !gate.CanEnd() {
		return nil, &endGateError{Gate: gate}
	}
	// 预览之后条件、治理范围或复盘变过：让用户重新核对一眼，不替他按旧的依据结束。
	if spec.Digest != "" && spec.Digest != gate.Digest {
		return nil, &endConflictError{Gate: gate}
	}
	closure, retro := gate.Closure, gate.Retro
	members, err := a.taskMemberViews(ctx, t)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if spec.Reason == taskEndSessionsEnded && !a.companionRemovalProven(ctx, t) {
		return map[string]any{"status": "active", "taskId": t.ID}, nil
	}
	closing, err := a.validateTaskEndClose(t.ID, members, spec.Close)
	if err != nil {
		return nil, err
	}
	// 选定的对话先登记为「正在收起」：记录一落下就会被人读到，那一刻不能把它们当成「没收掉」。
	// 行动没能结束（写库失败、别处先结束了）就撤销登记，由下面的协程接手后才由协程自己撤销。
	a.tidy.begin(closing...)
	handedOff := false
	defer func() {
		if !handedOff {
			a.tidy.end(closing...)
		}
	}()
	now := time.Now().UTC()
	// 先定格每个对话（之后被关掉、被保留、被移除，记录里都还是结束这一刻的样子）。
	for _, m := range members {
		if m.Removed {
			continue
		}
		s, ok := a.sessions.Get(m.SessionID)
		if !ok {
			continue
		}
		snap := a.memberSnapshot(t, s, now)
		if s.TaskID != t.ID {
			snap.Role = m.Role
		}
		if err := a.tasks.SaveMember(ctx, snap); err != nil {
			return nil, errors.New("request_unavailable")
		}
	}
	handoffs, _ := a.tasks.ListHandoffs(ctx, owner, t.ID)
	doc := taskRecordDoc{Outputs: extractTaskOutputs(taskOutputSources(spec.Summary, members, handoffs)...), Tidy: closing, ForcedEnd: retro.Forced, RetroDoc: retro.Doc}
	if s := strings.TrimSpace(spec.Summary); s != "" {
		doc.Summary, doc.SummarySource = s, handoffBriefSelf
	}
	raw, _ := json.Marshal(doc)
	end := AgentTaskEnd{CriteriaSnapshot: closure.Snapshot, At: now, Reason: spec.Reason, Note: strings.TrimSpace(spec.Note), By: spec.By, Record: string(raw)}
	if closure.Snapshot != nil {
		end.MemoryCriteria = a.dossier.ListCriteria
	}
	updated, changed, err := a.tasks.EndTask(ctx, owner, t.ID, end)
	if err != nil {
		if errors.Is(err, errDossierConflict) {
			return nil, err
		}
		return nil, errors.New("request_unavailable")
	}
	a.cacheTask(updated)
	if !changed {
		return map[string]any{"status": "ended", "taskId": t.ID, "alreadyEnded": true, "endedAt": updated.EndedAt}, nil
	}
	a.sealTaskMemberEventsAfterEnd(updated) // 把本行动的成员动态固化下来，历史记录一直能看
	if updated.hasCodename() {
		go a.reconcileDependents(owner, updated.ID) // 等这条行动结束的草稿：依赖全部满足就通知用户
	}
	if updated.hasCodename() {
		_, _ = a.appendDossierLog(ctx, updated, logKindState, "会话已结束："+spec.Reason, "relay", nil)
	}
	if spec.Reason == taskEndSessionsEnded {
		active := a.sessions.HasPendingTaskDispatch(t.ID)
		for _, session := range a.taskSessions(t.ID) {
			if session.Running || session.Resumable || (session.SuspendedAt != nil && session.EndedAt == nil) {
				active = true
				break
			}
		}
		if active {
			a.log.Warn("relay: 空陪同行动收尾后出现活跃成员", zap.String("task", t.ID))
		}
	}
	a.dropEndRequestsFor(owner, t.ID)
	// 保留下来的在跑对话原子迁入全新轻量行动，不留下无归属窗口，也不复用已交接过的旧编号。
	// 保留下来的不在跑的对话仍挂在这条行动上（和以前一样），之后被移除时快照照常补上移除时间。
	closeSet := map[string]bool{}
	for _, id := range closing {
		closeSet[id] = true
	}
	kept := []string{}
	for _, m := range members {
		if m.Removed || closeSet[m.SessionID] {
			continue
		}
		if s, ok := a.sessions.Get(m.SessionID); ok && s.TaskID == t.ID {
			kept = append(kept, m.SessionID)
			if m.Running {
				if err := a.sessions.releaseTaskSession(m.SessionID, t.ID, t.Owner); err != nil {
					// The end is committed: retain the old assignment on failure and
					// finish closing, audit and notification without reporting a false failure.
					a.log.Warn("relay: kept session migration failed", zap.String("task", t.ID), zap.String("session", m.SessionID), zap.Error(err))
				}
			}
		}
	}
	// 选定要收起的对话：在跑的先关闭，停下后归档。行动记录、成员快照与对话记录都保留。
	closingRunning := []string{}
	waitingOnline := []string{}
	waits := currentTaskTidyWaits()
	handedOff = true
	for _, id := range closing {
		if s, ok := a.sessions.Get(id); ok {
			if a.sessionNeedsMachine(s) {
				waitingOnline = append(waitingOnline, id)
			} else if s.Running {
				closingRunning = append(closingRunning, id)
			}
		}
		var hold func()
		if id == spec.Caller {
			// 主对话自己结束行动并关掉自己：等它这一轮回复完（结果回到它、它把话说完）再关闭并归档。
			hold = a.holdForOwnTurnEnd(id, waits)
		}
		go a.tidyTaskMember(owner, spec.Caller, t.ID, id, hold, waits, false)
	}
	a.audit.Log(AuditEntry{
		Kind: AuditTaskEnd, Actor: owner, SessionID: t.MainSessionID, Result: "ok",
		Detail: appAuditDetail(ctx, fmt.Sprintf("task=%s reason=%s by=%s summary=%t tidy=%d keep=%d", t.ID, spec.Reason, spec.By, doc.Summary != "", len(closing), len(kept))),
	})
	a.broadcastFleet()
	return map[string]any{"status": "ended", "taskId": t.ID, "endedAt": updated.EndedAt, "closing": closingRunning, "tidying": closing, "waitingOnline": waitingOnline, "kept": kept, "summaryFromMain": doc.Summary != ""}, nil
}

// askMainToEnd：网页上选了「请主对话写一份收尾记录」——留一张请求，再往主对话里送一段话请它写。
func (a *App) askMainToEnd(ctx context.Context, owner string, spec taskEndSpec) (map[string]any, error) {
	if !validTaskEndReason(spec.Reason) {
		return nil, errors.New("invalid_arguments")
	}
	t, found, err := a.tasks.GetTask(ctx, spec.TaskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner {
		return nil, errors.New("task_not_found")
	}
	if t.EndedAt != nil {
		return map[string]any{"status": "ended", "taskId": t.ID, "alreadyEnded": true, "endedAt": t.EndedAt}, nil
	}
	// 能不能结束、预览以来有没有变：和确认结束走同一道门。
	gate, err := a.taskEndGate(ctx, t, false)
	if err != nil {
		return nil, err
	}
	if !gate.CanEnd() {
		return nil, &endGateError{Gate: gate}
	}
	if spec.Digest != "" && spec.Digest != gate.Digest {
		return nil, &endConflictError{Gate: gate}
	}
	if !gate.Reach.CanAsk {
		return nil, &endMainUnreachableError{Reach: gate.Reach}
	}
	main, _ := a.sessions.Get(t.MainSessionID)
	members, err := a.taskMemberViews(ctx, t)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if spec.Close, err = a.validateTaskEndClose(t.ID, members, spec.Close); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	req := taskEndRequest{ID: "er_" + newTaskID()[3:], Owner: owner, Main: main.ID, Spec: spec, At: now, ExpiresAt: now.Add(taskEndRequestTTL)}
	a.taskPromptMu.Lock()
	a.dropEndRequestsFor(owner, t.ID) // 同一条行动只留最新那一张
	a.taskEndRequests.Store(req.ID, req)
	a.taskPromptMu.Unlock()
	var b strings.Builder
	b.WriteString("【云鸢 · 用户请你收尾这个会话】用户在网页上确认要结束这条陪同会话。请做完手上这一轮之后：\n")
	b.WriteString("1. 写一份收尾记录，写给以后回来翻记录的人：目标是什么、做了什么、产出（PR / 版本 / 文件 / 证据路径，逐条写清、写全路径或链接）、每个成员的结论、没做完或留给以后的事。具体、可核对，不要贴大段日志。\n")
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.action_end.confirmed_call", agenttext.P{"requestId": req.ID}))
	closesMain := false
	for _, id := range spec.Close {
		if id == main.ID {
			closesMain = true
		}
	}
	if closesMain {
		b.WriteString("结束后你这个对话会被关闭。")
	} else {
		b.WriteString("结束后你这个对话保留，但不再属于这个会话。")
	}
	delivery, err := a.sendTaskMainPrompt(ctx, owner, main, b.String(), req.ID)
	if err != nil {
		a.taskEndRequests.Delete(req.ID)
		// 预览之后主对话才变得送不到：如实回投递被拒的原因，不改写成「主对话不在了」。
		reach := gate.Reach
		reach.CanAsk, reach.Reason = false, taskPromptFailureReason(err)
		return nil, &endMainUnreachableError{Reach: reach}
	}
	if delivery == "pending_questions" {
		req.Prompt = b.String()
		a.taskPromptMu.Lock()
		if _, exists := a.taskEndRequests.Load(req.ID); exists {
			a.taskEndRequests.Store(req.ID, req)
		}
		a.taskPromptMu.Unlock()
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskEnd, Actor: owner, SessionID: main.ID, Result: "asked", Detail: "task=" + t.ID + " request=" + req.ID})
	a.broadcastFleet()
	return map[string]any{"status": "asked", "taskId": t.ID, "delivery": delivery, "requestId": req.ID}, nil
}

// askMainToWriteRetro：弹框里「请主对话写复盘」。往主对话送一段固定提示，请它按六节写好；
// 同一个幂等键只送一次。主对话此刻收不到消息（离线、需更新、已结束），或正停在等回答的问题上，如实回码，不假装送到。
func (a *App) askMainToWriteRetro(ctx context.Context, owner, taskID, key string) (map[string]any, error) {
	if a.tasks == nil || !kitids.ValidIdemKey(key) {
		return nil, errors.New("invalid_arguments")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner || !t.hasCodename() {
		return nil, errors.New("task_not_found")
	}
	if t.EndedAt != nil {
		return map[string]any{"status": "ended", "taskId": t.ID, "alreadyEnded": true}, nil
	}
	sendKey := "ask-retro:" + kitdigest.JSON([]string{owner, t.ID, key})[:24]
	if done, ok := a.handoffDone.Load(sendKey); ok {
		return done.(map[string]any), nil
	}
	reach := a.mainReachOf(t)
	if !reach.CanAsk {
		return nil, &endMainUnreachableError{Reach: reach}
	}
	main, _ := a.sessions.Get(t.MainSessionID)
	var b strings.Builder
	b.WriteString("【云鸢 · 用户请你补复盘】用户准备结束这个会话，但还没有合格的复盘。请做完手上这一轮之后：\n")
	loc := a.agentLocaleOf(t.MainSessionID)
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.action_end.write_retro", agenttext.P{"path": actionRetroPath, "sections": strings.Join(retroSectionsLocalized(loc), agenttext.T(loc, "retro.prompt.list_sep", nil))}))
	b.WriteString("2. " + a.retroAllowedTargets() + "。\n")
	b.WriteString("3. 写好后告诉用户一声；结束会话由用户在网页上确认，不需要你再调用结束。")
	delivery, err := a.sendTaskMainPrompt(ctx, owner, main, b.String(), sendKey)
	if err != nil {
		reach.CanAsk, reach.Reason = false, taskPromptFailureReason(err)
		return nil, &endMainUnreachableError{Reach: reach}
	}
	if delivery == "pending_questions" {
		reach.CanAsk, reach.Reason = false, endMainWaitingAnswer
		return nil, &endMainUnreachableError{Reach: reach}
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskEnd, Actor: owner, SessionID: main.ID, Result: "asked_retro", Detail: "task=" + t.ID})
	out := map[string]any{"status": "asked", "taskId": t.ID, "delivery": delivery}
	a.handoffDone.Store(sendKey, out)
	return out, nil
}

func (a *App) takeEndRequest(id, owner string) (taskEndRequest, bool) {
	v, ok := a.taskEndRequests.Load(id)
	if !ok {
		return taskEndRequest{}, false
	}
	req := v.(taskEndRequest)
	if req.Owner != owner || time.Now().After(req.ExpiresAt) {
		return taskEndRequest{}, false
	}
	return req, true
}

func (a *App) pendingEndRequestFor(owner, taskID string) (taskEndRequest, bool) {
	var found taskEndRequest
	ok := false
	now := time.Now()
	a.taskEndRequests.Range(func(_, v any) bool {
		req := v.(taskEndRequest)
		if req.Owner == owner && req.Spec.TaskID == taskID && now.Before(req.ExpiresAt) {
			found, ok = req, true
			return false
		}
		return true
	})
	return found, ok
}

func (a *App) endFailureFor(owner, taskID string) (taskEndFailure, bool) {
	v, ok := a.taskEndFailures.Load(taskID)
	if !ok {
		return taskEndFailure{}, false
	}
	f := v.(taskEndFailure)
	if f.Owner != owner || !time.Now().Before(f.ExpiresAt) {
		return taskEndFailure{}, false
	}
	return f, true
}

func (a *App) dropEndRequestsFor(owner, taskID string) {
	a.taskEndFailures.Delete(taskID) // 新的请求顶掉旧的失败记录
	a.taskEndRequests.Range(func(k, v any) bool {
		req := v.(taskEndRequest)
		if req.Owner == owner && req.Spec.TaskID == taskID {
			a.taskEndRequests.Delete(k)
		}
		return true
	})
}

// ── end_action ───────────────────────────────────────────────────────

// agentEndActionTool：主对话里的智能体（或已接入的远程智能体）结束一条陪同行动。
//   - 带 requestId：用户已在网页上确认过，智能体写好 summary（收尾记录）直接执行；
//   - 否则先预览（谁会被关掉、谁保留），用户同意后只带 confirmationToken 确认（幂等）。
//
// The action can span several machines. Its main conversation's authorization
// alone is insufficient to disclose or close the other members.
func (a *App) checkTaskEndMachines(ctx context.Context, c agentCredential, taskID string) error {
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner {
		return errors.New("task_not_found")
	}
	members, err := a.taskMemberViews(ctx, t)
	if err != nil {
		return errors.New("request_unavailable")
	}
	for _, m := range members {
		if m.MachineID != "" && !a.agentMachineAllowed(c, m.MachineID) {
			return errors.New("machine_denied")
		}
	}
	return nil
}

const approvalActionEnd = "action_end"

type frozenActionEnd struct {
	Spec     taskEndSpec `json:"spec"`
	Sessions string      `json:"sessions"`
}

func (a *App) agentEndActionTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.EndAction, raw)
	if err != nil {
		return nil, err
	}
	var p struct {
		ActionID        string    `json:"actionId"`
		RequestID       string    `json:"requestId"`
		Summary         string    `json:"summary"`
		Reason          string    `json:"reason"`
		Note            string    `json:"note"`
		CloseSessionIDs *[]string `json:"closeSessionIds"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil || len(p.Summary) > taskEndSummaryMaxBytes || len(p.ActionID) > 64 || len(p.RequestID) > 64 ||
		len([]rune(p.Note)) > taskEndNoteMaxRunes || (p.CloseSessionIDs != nil && len(*p.CloseSessionIDs) > 64) {
		return nil, errors.New("invalid_arguments")
	}
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	caller := callerSessionOf(c)
	if p.RequestID != "" {
		req, ok := a.takeEndRequest(p.RequestID, c.Owner)
		if !ok {
			return nil, errors.New("end_request_not_found")
		}
		if caller != req.Main {
			return nil, errors.New("not_task_main")
		}
		if strings.TrimSpace(p.Summary) == "" {
			return nil, errors.New("summary_required")
		}
		if err := a.checkTaskEndMachines(ctx, c, req.Spec.TaskID); err != nil {
			return nil, err
		}
		spec := req.Spec
		spec.Summary, spec.By, spec.Caller = p.Summary, handoffByAgent, caller
		spec.Digest = "" // 主对话收尾期间自己写的复盘、改的条件会让摘要变：用户确认的是「结束」，门照常重算、不核对旧摘要
		return a.performTaskEnd(ctx, c.Owner, spec)
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalActionEnd, input)
	if err != nil || replay != nil {
		return replay, err
	}
	// 预览。会话内智能体不给 actionId 时就是它自己主持的那条行动。
	taskID := p.ActionID
	if taskID == "" && caller != "" {
		if s, ok := a.sessions.Get(caller); ok {
			taskID = s.TaskID
		}
	}
	if taskID == "" || !strings.HasPrefix(taskID, "tk_") {
		return nil, errors.New("task_not_found")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner {
		return nil, errors.New("task_not_found")
	}
	// 谁能结束一条行动（牵线 H-3 收紧 #1311 的放宽）：当前主对话、relay 记下的派发者（派出这条行动的会话 / 远程凭据），
	// 或用户本人（网页，不走这里）。同账号的其它会话 / 凭据即便显式给了 actionId 也不行；
	// 行动自己的其它成员（含已交接的前主对话）同样不行。
	if caller != "" && t.MainSessionID != caller {
		if p.ActionID == "" {
			return nil, errors.New("not_task_main")
		}
		if cs, ok := a.sessions.Get(caller); ok && cs.TaskID == t.ID {
			return nil, errors.New("not_task_main")
		}
		if !a.mayEndAction(ctx, c, t) {
			return nil, notActionDispatcher()
		}
		caller = "" // 派发者不是这条行动的主对话：不按「主对话自己结束」处理（关自己要晚一拍、算自己关的）
	} else if caller == "" && !a.mayEndAction(ctx, c, t) {
		return nil, notActionDispatcher()
	}
	if main, ok := a.sessions.Get(t.MainSessionID); ok && !a.agentMachineAllowed(c, main.MachineID) {
		return nil, errors.New("machine_denied")
	}
	reason := p.Reason
	if reason == "" {
		reason = taskEndDone
	}
	if !validTaskEndReason(reason) {
		return nil, errors.New("invalid_arguments")
	}
	if err := a.checkTaskEndMachines(ctx, c, t.ID); err != nil {
		return nil, err
	}
	rec, previewed, err := a.previewTaskEnd(ctx, c.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	if rec.Status == "ended" && t.EndedAt != nil {
		return map[string]any{"status": "ended", "actionId": t.ID, "alreadyEnded": true, "endedAt": t.EndedAt}, nil
	}
	blockers, _ := previewed["blockers"].([]endBlocker)
	digest, _ := previewed["previewDigest"].(string)
	if len(blockers) > 0 {
		// 不短路：条件没闭合和缺复盘一次列全，每道门带上智能体读的下一步。预览是只读的，只记日志、不写审计。
		a.logTaskEndRefusal(c.Owner, t.ID, handoffByAgent, endStagePreview, blockers[0].Code, blockerCodes(blockers), nil)
		loc := a.accountAgentLocale(c.Owner)
		if caller != "" {
			loc = a.agentLocaleOf(caller)
		}
		return map[string]any{"status": "blocked", "actionId": t.ID, "canEnd": false, "blockers": withHints(blockers, loc), "mainReach": previewed["mainReach"], "bindingView": previewed["bindingView"]}, nil
	}
	candidates := a.taskEndTidyCandidates(t.ID, rec.Members)
	var closeIDs []string
	if p.CloseSessionIDs != nil {
		if closeIDs, err = a.validateTaskEndClose(t.ID, rec.Members, *p.CloseSessionIDs); err != nil {
			return nil, err
		}
	} else {
		for _, m := range candidates {
			if taskEndDefaultClose(m.Role, m.Running) {
				closeIDs = append(closeIDs, m.SessionID)
			}
		}
	}
	closeSet := map[string]bool{}
	for _, id := range closeIDs {
		closeSet[id] = true
	}
	type line struct {
		SessionID   string `json:"sessionId"`
		Role        string `json:"role"`
		Label       string `json:"label,omitempty"`
		MachineName string `json:"machineName,omitempty"`
		Agent       string `json:"agent,omitempty"`
		Running     bool   `json:"running"`
		// State：running 在跑 / closed 已关闭 / resumable 已关闭但还能继续（收起后不能再继续）/ offline 机器离线。
		State string `json:"state"`
		// Effect：close_and_archive 先关闭再归档（在跑的）/ archive 直接归档（已结束的）/
		// close_and_archive_when_online 机器离线，等它重新上线后再关闭并归档 / keep 保留。
		// 归档后不能再继续，对话记录保留。
		Effect string `json:"effect"`
	}
	sessions := []line{}
	running := []line{}
	for _, m := range candidates {
		label := m.Goal
		if label == "" {
			label = m.Title
		}
		if m.Lane != "" {
			label = m.Title
		}
		effect := "keep"
		if closeSet[m.SessionID] {
			effect = "archive"
			switch a.taskMemberState(m) {
			case "running":
				effect = "close_and_archive"
			case "offline":
				effect = "close_and_archive_when_online"
			}
		}
		row := line{SessionID: m.SessionID, Role: m.Role, Label: label, MachineName: m.MachineName, Agent: m.Agent, Running: m.Running, State: a.taskMemberState(m), Effect: effect}
		sessions = append(sessions, row)
		if m.Running {
			running = append(running, row)
		}
	}
	spec := taskEndSpec{TaskID: t.ID, Reason: reason, Note: strings.TrimSpace(p.Note), Summary: p.Summary, Close: closeIDs, By: handoffByAgent, Caller: caller, Digest: digest}
	result := map[string]any{
		"actionId": t.ID, "title": t.Title, "reason": reason, "summaryFromYou": strings.TrimSpace(p.Summary) != "",
		"sessions": sessions, "runningSessions": running, "members": len(rec.Members), "handoffs": len(rec.Handoffs),
		"effect": "ends_the_action_and_tidies_marked_sessions",
		// 门全过才会走到这里：blockers 恒为空；mainReach 说明「请主对话写收尾记录」此刻行不行（结束本身不依赖它）。
		"blockers": []endBlocker{}, "mainReach": previewed["mainReach"], "bindingView": previewed["bindingView"],
	}
	members := a.taskSessions(t.ID)
	machines := make([]string, 0, len(members))
	for _, member := range members {
		machines = append(machines, member.MachineID)
	}
	payload := actionApprovalPayload{Kind: approvalActionEnd, Subject: t.Title, MachineIDs: machines}
	ap := actionApproval{TaskID: t.ID, Kind: approvalActionEnd, Payload: payload}
	frozen := frozenActionEnd{Spec: spec, Sessions: approvalSessionBasis(members)}
	return a.createConsent(ctx, c, id, input, ap, frozen, result, approvalAsk(approvalActionEnd, "", agenttext.P{"action": trimLine(t.Title)}), "")
}

func (a *App) executeActionEndApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenActionEnd](ap)
	if err != nil {
		return approvalFailure(err)
	}
	if approvalSessionBasis(a.taskSessions(frozen.Spec.TaskID)) != frozen.Sessions {
		return approvalFailure(errors.New("preview_stale"))
	}
	out, err := a.performTaskEnd(ctx, d.Owner, frozen.Spec)
	if err != nil {
		_, body, blockers := endErrorBody(err)
		code, _ := body["error"].(string)
		a.logTaskEndRefusal(d.Owner, frozen.Spec.TaskID, handoffByAgent, endStageConfirm, code, blockers, err)
		if code == endActionConflict {
			return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: code}
		}
		return approvalFailure(errors.New(code))
	}
	if out["status"] == "ended" {
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": frozen.Spec.TaskID}}
	}
	return approvalFailure(errors.New("request_unavailable"))
}

func (a *App) reconcileActionEndApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenActionEnd](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	task, found, err := a.tasks.GetTask(ctx, frozen.Spec.TaskID)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if found && task.Owner == d.Owner && task.EndedAt != nil {
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": task.ID}}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

// taskEffective 回显陪同主对话的生效配置：任务上记下的为准；老任务没记，就看此刻主对话。
func (a *App) taskEffective(ctx context.Context, t AgentTask) *taskEffectiveView {
	if t.Agent != "" {
		machineID := ""
		if s, ok := a.sessions.Get(t.MainSessionID); ok {
			machineID = s.MachineID
		}
		v := a.withModelFields(ctx, t.Owner, machineID, taskEffectiveView{Agent: t.Agent, Effort: t.Effort, Model: t.Model})
		return &v
	}
	if s, ok := a.sessions.Get(t.MainSessionID); ok && s.Agent != "" {
		v := a.withModelFields(ctx, t.Owner, s.MachineID, taskEffectiveView{Agent: s.Agent, Effort: s.Effort, Model: s.Model})
		return &v
	}
	return nil
}
