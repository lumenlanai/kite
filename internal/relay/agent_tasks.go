package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// agent_tasks.go —— 陪同行动（/03 拍板）：主对话 → 任务对话，主对话能交接。
//
// 三个入口，同一个任务实体：
//   - 有人在看的会话第一次经本地 MCP 派出任务对话 → 自动建任务，派发者成为主对话（ensureDispatchTask）；
//   - 网页「新建行动 · 陪同」→ 建任务并在选定机器与目录起主对话，用户那句话是它的第一句（startCompanionTask）；
//   - 交接（performHandoff）：主对话换成一个新开的对话或任务里在跑的对话，接手者从一份交接说明开始，
//     不背原主对话的全部上下文——这正是交接的用处：主对话上下文越长，越容易记混前面定下的事。
//
// 交接说明两种来源：原主对话自己写（它最清楚做到哪了；网页发起时先给它留一张「交接请求」，它写好后带着
// requestId 调 handoff_task）；或云鸢按任务现状整理（composeHandoffBrief）。两种都附上任务里每个对话
// 此刻的状态与原主对话在哪——要细节让接手者自己去读，不一股脑塞进去（渐进式披露）。

const (
	taskRoleMain   = "main"
	taskRoleMember = ext.TaskRoleMember
	taskRoleFormer = "former"

	// handoffRequestTTL：网页上请原主对话自己写交接说明后，它可能要先做完手上那一轮——给足时间。
	handoffRequestTTL = 2 * time.Hour
)

// sessionTaskView 是会话视图里的任务归属（网页与会话工具同一份）。
type sessionTaskView struct {
	ID            string `json:"id"`
	Title         string `json:"title,omitempty"`
	Role          string `json:"role"`
	MainSessionID string `json:"mainSessionId,omitempty"`
	// Ended 与任务 ended_at 同源；原主对话继续后清除此标记，网页恢复进行中入口。
	Ended bool `json:"ended,omitempty"`
	// Tidy：结束行动时选了要收起它，目前的进度——tidying 正在收起 / offline 机器离线、上线后自动收起；空 = 与收起无关或没收掉。
	Tidy string `json:"tidy,omitempty"`
	// Codename / Lane（牵线 J1）：带代号的行动显示代号作标题，会话标签显示「代号 · 路」。
	Codename     string `json:"codename,omitempty"`
	Lane         string `json:"lane,omitempty"`
	LaunchClient string `json:"launchClient,omitempty"`
	// Coordinator：这个对话所在的路是协理（与 apps/kite-web/src/wire/view.ts 的 SessionTask.coordinator 逐字段对齐）。
	Coordinator bool `json:"coordinator,omitempty"`
	// Foreign：这条行动不是当前观看账号发起的（会话在你能看到的机器上，行动记录归发起人）。
	// 观看者视图派生态：只在按账号出的快照 / 分页里由 markForeignTasks 写，缺省 = 是本人的，旧网页照常。
	// 网页据此不给只有发起人能做的入口（升级为代号行动、读记录……），而不是点了才失败。
	Foreign bool `json:"foreign,omitempty"`
	// owner 是行动的发起账号，只供 markForeignTasks 比对，不下发。
	owner string
}

// sessionContextUsage 是一个会话的上下文用量（token 数）。
type sessionContextUsage struct {
	Used   int64     `json:"used"`
	Window int64     `json:"window"`
	At     time.Time `json:"at"`
}

func encodeSessionNotice(n *sessionNotice) any {
	if n == nil {
		return nil
	}
	data, err := json.Marshal(n)
	if err != nil || len(data) > 4000 {
		return nil
	}
	return string(data)
}

func decodeSessionNotice(raw string) *sessionNotice {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var n sessionNotice
	if json.Unmarshal([]byte(raw), &n) != nil || n.Text == "" {
		return nil
	}
	return &n
}

func newTaskID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("tk_%d", time.Now().UnixNano())
	}
	return "tk_" + hex.EncodeToString(b[:])
}

func taskTitleFrom(text string) string {
	return textx.TruncRunes(strings.Join(strings.Fields(text), " "), 60)
}

// taskOf 读任务（先查缓存，缓存没有再查库并记下）。机群快照每次广播都会为每个会话问一次，不能每次都打库。
func (a *App) taskOf(id string) (AgentTask, bool) {
	if id == "" || a.tasks == nil {
		return AgentTask{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t, found, err := a.TaskEntity().Get(ctx, id)
	return t, found && err == nil
}

func (a *App) cacheTask(t AgentTask) { a.invalidateTaskCA2(t.ID) }

// taskRoleOf 是一个会话在它的任务里此刻的角色：以任务当前的主对话为准，其次看会话上记的。
func taskRoleOf(t AgentTask, s Session) string {
	switch {
	case t.MainSessionID == s.ID:
		return taskRoleMain
	case s.TaskRole == taskRoleFormer || s.TaskRole == taskRoleMain:
		// 会话上还记着 main、任务却已经换了人：它就是交接前的那一个。
		return taskRoleFormer
	}
	return taskRoleMember
}

func (a *App) decorateSessionTask(r *snapshotReads, s Session) Session {
	if r == nil {
		r = a.newSnapshotReads()
	}
	if s.TaskID == "" {
		return s
	}
	// 任务号只由 relay 写到会话上，不必再核一遍归属；按会话所在机器的可见性已经在列表那一层过滤过。
	t, ok := a.taskOf(s.TaskID)
	if !ok {
		return s
	}
	view := &sessionTaskView{ID: t.ID, Title: t.Title, Role: taskRoleOf(t, s), MainSessionID: t.MainSessionID, Ended: t.EndedAt != nil, Codename: t.Codename, Lane: s.TaskLane, LaunchClient: t.LaunchClient, owner: t.Owner}
	if s.TaskLane != "" && a.dossier != nil {
		if l, found := r.lane(t, s.TaskLane); found {
			view.Coordinator = l.Role == "coordinator"
		}
	}
	if t.EndedAt != nil {
		if st := a.tidyStateOf(t, decodeTaskRecordDoc(t.Record), s.ID); st == tidyStateTidying || st == tidyStateOffline {
			view.Tidy = st
		}
	}
	s.Action = &sessionActionView{ID: t.ID, Codename: t.Codename, Kind: lightActionKind(t), Role: taskRoleOf(t, s)}
	s.Task = view
	return s
}

// markForeignTasks 给 actor 的视图补上「这条行动不是你发起的」：行动的发起人（AgentTask.Owner）与观看账号不一致。
// 比对的就是读记录 / 改名 / 结束时服务端按 Owner 放行的那个字段，所以界面隐藏入口与服务端拒绝同一个事实。
// 发起人答不出（空）或 actor 是开发逃生身份时不标，保持原样。sessions 须是 decorateSessionsForWeb 之后的副本。
func markForeignTasks(sessions []Session, actor string) {
	actor = strings.TrimSpace(actor)
	if actor == "" || isDevEscapeActor(actor) {
		return
	}
	for i := range sessions {
		if v := sessions[i].Task; v != nil && v.owner != "" && v.owner != actor {
			foreign := *v
			foreign.Foreign = true
			sessions[i].Task = &foreign
		}
	}
}

// taskSessions 列出一个任务里的全部会话（按开始时间）。
func (a *App) taskSessions(taskID string) []Session {
	out := []Session{}
	for _, s := range a.sessions.List() {
		if s.TaskID == taskID {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

// sessionLedBy 回答「这个会话是不是 caller 此刻主持的任务里的对话」（成员事件的默认可见范围用）：
// 交接之后，任务对话的事件要叫醒**新的**主对话，而派发记录上写的还是原来那个。
func (a *App) sessionLedBy(sessionID, caller string) bool {
	if sessionID == "" || caller == "" || sessionID == caller {
		return false
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok || s.TaskID == "" || s.TaskRole == taskRoleFormer {
		// 交接前的主对话即便还开着，也不再叫醒新主对话——它已经不主持这件事了。
		return false
	}
	t, ok := a.taskOf(s.TaskID)
	return ok && t.MainSessionID == caller
}

// ensureDispatchTask：会话第一次派出任务对话时为它建任务、它成为主对话；已在任务里就沿用那个任务。
func (a *App) ensureDispatchTask(ctx context.Context, owner, parentID string) (string, error) {
	if a.tasks == nil || parentID == "" {
		return "", nil
	}
	parent, ok := a.sessions.Get(parentID)
	if !ok || !a.ownsMachine(owner, parent.MachineID) {
		return "", nil
	}
	// Read access to a shared machine never grants ownership of its parent's action.
	// Use the session's own starter before consulting the action, and fail closed
	// on repository errors (taskOf intentionally hides those for display callers).
	check := func(parent Session) (string, bool, error) {
		starter := archiveAccountFor("", parent)
		if starter == "" {
			var err error
			starter, _, err = lookupMachineOwner(a.authn, parent.MachineID)
			if err != nil {
				return "", false, err
			}
		}
		if starter == "" || starter != owner {
			return "", false, nil
		}
		if parent.TaskID != "" {
			t, found, err := a.tasks.GetTask(ctx, parent.TaskID)
			if err != nil {
				return "", false, err
			}
			if found {
				if t.Owner != owner {
					return "", false, nil
				}
				if t.EndedAt == nil {
					if !t.hasCodename() && (t.Origin == "session" || t.Origin == "migrated") {
						t, err = a.tasks.MarkTaskDispatched(ctx, owner, t.ID)
						if err != nil {
							return "", false, err
						}
						a.cacheTask(t)
					}
					return t.ID, false, nil
				}
			}
		}
		return "", true, nil
	}
	if id, create, err := check(parent); err != nil || !create {
		return id, err
	}
	a.taskCreateMu.Lock()
	defer a.taskCreateMu.Unlock()
	var found bool
	parent, found = a.sessions.Get(parentID)
	if !found {
		return "", nil
	}
	if id, create, err := check(parent); err != nil || !create {
		return id, err
	}
	now := time.Now().UTC()
	// 派发自动建的任务不记智能体与深度：那是会话自报的、没经过可选清单校验的值，记下来会让交接沿用一个
	// 可能根本选不了的深度、整条行动永远交接不了。生效配置回显按此刻主对话补（taskEffective）。
	t := AgentTask{ID: newTaskID(), Origin: "dispatch", Owner: owner, Title: taskTitleFrom(parent.Title), MainSessionID: parentID, CreatedAt: now, UpdatedAt: now}
	if err := a.tasks.CreateTask(ctx, t); err != nil {
		return "", err
	}

	rollback := func(cause error) (string, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		grantErr := a.actionGrants.deleteDispatcher(cleanup, owner, t.ID)
		taskErr := a.tasks.DeleteTask(cleanup, owner, t.ID)
		return "", errors.Join(cause, grantErr, taskErr)
	}
	if err := a.actionGrants.setDispatcher(ctx, t.ID, owner, actionDispatcher{BySession: parentID}); err != nil {
		return rollback(err)
	}
	if found, err := a.sessions.SetTask(parentID, t.ID, taskRoleMain); err != nil {
		return rollback(err)
	} else if !found {
		return rollback(errSessionNotFound)
	}
	a.cacheTask(t)
	a.audit.Log(AuditEntry{Kind: AuditTaskCreate, Actor: owner, SessionID: parentID, MachineID: parent.MachineID, Result: "ok", Detail: "task=" + t.ID + " via=dispatch"})
	return t.ID, nil
}

// startCompanionTask：「新建行动 · 陪同」——建任务、在选定机器与目录起主对话，goal 是它收到的第一句。
//
// effort：主对话的思考深度，空 = 智能体默认。调用方须先按 interactiveEffortOptions 校验过；
// 它记在任务上，交接新开的继任主对话沿用同一深度。model同理：调用方须先按 checkSessionModel 校验过。
func (a *App) startCompanionTask(ctx context.Context, owner, goal, machineID, workspace, agent, effort, model string) (taskID, sessionID, code string, err error) {
	return a.startCompanionTaskAs(ctx, newTaskID(), owner, goal, machineID, workspace, agent, effort, model)
}

// startCompanionTaskAs 同 startCompanionTask，任务号由调用方给（MCP 确认票派生，见 agent_action_create.go）。
func (a *App) startCompanionTaskAs(ctx context.Context, id, owner, goal, machineID, workspace, agent, effort, model string, initialOptions ...initialStartOptions) (taskID, sessionID, code string, err error) {
	if a.tasks == nil {
		return "", "", "request_unavailable", nil
	}
	// 建任务有副作用：起会话一定会被拒的情形（机器离线 / 权益 / 并发 / 频率限制）先挡掉，不留下孤儿行动。
	if code := a.companionStartPrecheck(owner, machineID); code != "" {
		return "", "", taskStartCode(code), nil
	}
	now := time.Now().UTC()
	t := AgentTask{ID: id, Origin: "companion", Owner: owner, Title: taskTitleFrom(goal), Agent: agent, Effort: effort, Model: model, CreatedAt: now, UpdatedAt: now}
	key := "companion:" + t.ID
	planned := sessionCommandSessionID(owner, key)
	t.MainSessionID = planned
	if err := a.tasks.CreateTask(ctx, t); err != nil {
		return "", "", "request_unavailable", err
	}
	a.cacheTask(t)
	a.sessions.NoteDispatch(planned, sessionDispatch{TaskID: t.ID, TaskRole: taskRoleMain})
	var opts initialStartOptions
	if len(initialOptions) > 0 {
		opts = initialOptions[0]
	}
	sid, startCode, err := a.startUserSessionWithOptions(owner, machineID, agent, workspace, effort, model, goal, key, "task_web", " task="+t.ID, opts)
	if err != nil || startCode != "" {
		a.sessions.ForgetDispatch(planned)
		return "", "", taskStartCode(startCode), err
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskCreate, Actor: owner, SessionID: sid, MachineID: machineID, Result: "ok", Detail: "task=" + t.ID + " via=web"})
	return t.ID, sid, "", nil
}

// companionStartPrecheck 在建陪同行动之前问一遍「这次起会话会不会被拒」：在线、权益 / 并发、频率限制名额。
// 返回起会话的拒绝码，空串 = 可以往下走（真正占名额在派发时）。
func (a *App) companionStartPrecheck(owner, machineID string) string {
	if !a.hub.DaemonOnline(machineID) {
		return "machine.offline"
	}
	if allowed, code, _ := a.evaluateAgentSessionStart(owner, machineID); !allowed {
		return code
	}
	if ok, code, _ := a.sessionStartSlotAvailable(owner); !ok {
		return code
	}
	return ""
}

// taskStartCode 把起会话的拒绝码收成任务接口对外的几个码（界面按码出话、有兜底）。
func taskStartCode(code string) string {
	switch code {
	case "":
		return ""
	case errSessionStartRateLimited:
		return errSessionStartRateLimited
	case "machine.offline", "machine.upgrading":
		return "machine_offline"
	case "scope.denied", "workspace.jail_required":
		return "scope_denied"
	case "permission_mode_invalid":
		return code
	case machinePurposeStartDenied, machinePurposeUnavailable:
		// 电脑用途闸的码原样透传：用户要做的事（换一台开发机 / 改用途 / 稍后再试）和泛化的失败完全不同。
		return code
	}
	if strings.Contains(code, "quota") || strings.Contains(code, "concurren") || strings.Contains(code, "limit") {
		return "quota_exceeded"
	}
	return "start_failed"
}

// handoffSpec 是一次交接要做的事。
type handoffSpec struct {
	TaskID        string
	Successor     string // 空 = 新开一个对话（同机器、同目录、同智能体）；否则是任务里一个在跑的对话
	Summary       string // 原主对话自己写的交接说明（空 = 云鸢按任务现状整理）
	Note          string // 用户补充
	ClosePrevious bool
	By            string // user / agent
	// ExpectedMain（可选）：发起方看到的当前主对话。非空且与此刻不符 = 别处已交接过，回 handoff_conflict，
	// 不在别人刚换上的主对话上再交接一次。
	ExpectedMain string `json:",omitempty"`
	RequestID    string `json:"requestId,omitempty"`
	// Target（牵线 J2）：非空 = 换主持到另一台电脑 / 另一家智能体（带代号的行动）。前任写完交接说明后，
	// 照 Target 起新主持，不再要求同机、同目录、同智能体，前任也不必还在。
	Target *actionStartParams `json:",omitempty"`
}

// handoffRequest 是网页上「先请原主对话写交接说明」留下的那张请求：原主对话写好后带着它的号来交接。
type handoffRequest struct {
	FallbackAt   time.Time
	claimedUntil time.Time
	Prompt       string
	ID           string
	Owner        string
	Main         string
	Spec         handoffSpec
	ExpiresAt    time.Time
}

// composeHandoffBrief 写给接手者的交接说明。这是给智能体看的，不是界面文案。
func (a *App) composeHandoffBrief(t AgentTask, prev *Session, successor string, spec handoffSpec) string {
	var b strings.Builder
	title := t.Title
	if title == "" {
		title = "（未命名）"
	}
	fmt.Fprintf(&b, "【云鸢 · 主持交接】你现在是任务「%s」的主持。", title)
	if prev != nil {
		fmt.Fprintf(&b, "前任主持的对话是对话 %s（%s · %s · %s）。", prev.ID, prev.Agent, a.machineLabelFor(prev.MachineID), prev.Workspace)
	}
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.handoff.prior_context", nil))
	if s := strings.TrimSpace(spec.Summary); s != "" {
		b.WriteString("\n## 前任写的交接说明\n")
		b.WriteString(s)
		b.WriteString("\n")
	}
	b.WriteString("\n## 任务里的对话（交接这一刻）\n")
	n := 0
	for _, s := range a.taskSessions(t.ID) {
		if (prev != nil && s.ID == prev.ID) || s.ID == successor {
			continue
		}
		n++
		state := "已结束"
		switch {
		case s.Running && s.Blocked:
			state = "停下来等人"
		case s.Running:
			state = "在跑"
		}
		label := a.sessionWorkLabel(s)
		fmt.Fprintf(&b, "- 「%s」· %s · %s · %s · 对话 %s\n", label, s.Agent, a.machineLabelFor(s.MachineID), state, s.ID)
		if s.LastNotice != nil && s.LastNotice.Text != "" {
			fmt.Fprintf(&b, "  最近进展：%s\n", s.LastNotice.Text)
		}
	}
	if n == 0 {
		b.WriteString("- （没有别的对话）\n")
	}
	if note := strings.TrimSpace(spec.Note); note != "" {
		b.WriteString("\n## 用户补充\n")
		b.WriteString(note)
		b.WriteString("\n")
	}
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.handoff.next", nil))
	out := b.String()
	if len(out) > handoffBriefMaxBytes {
		out = out[:handoffBriefMaxBytes]
	}
	return out
}

// performHandoff 执行一次交接。返回给调用方的结果里 status 是 started / dispatch_unconfirmed。
func (a *App) performHandoff(ctx context.Context, owner string, spec handoffSpec) (map[string]any, error) {
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	if spec.Target != nil {
		p := *spec.Target
		p.TaskID, p.Summary, p.KeepPrevious, p.By, p.NoReopen = spec.TaskID, spec.Summary, !spec.ClosePrevious, spec.By, true
		if spec.ExpectedMain != "" {
			p.ExpectedMain = spec.ExpectedMain
		}
		// 这张请求是用户确认过「换主持」之后才发出去的（requestActionHandover 已过 Confirmed），所以这里带着确认。
		return a.executeActionStart(ctx, owner, dossierActor{Kind: dossierActorUser, Confirmed: true}, p)
	}
	t, found, err := a.tasks.GetTask(ctx, spec.TaskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner {
		return nil, errors.New("task_not_found")
	}
	if spec.ExpectedMain != "" && spec.ExpectedMain != t.MainSessionID {
		return nil, errors.New("handoff_conflict")
	}
	var prev *Session
	if s, ok := a.sessions.Get(t.MainSessionID); ok {
		prev = &s
	}
	briefSource := handoffBriefRelay
	if strings.TrimSpace(spec.Summary) != "" {
		briefSource = handoffBriefSelf
	}
	brief := a.composeHandoffBrief(t, prev, spec.Successor, spec)
	successor := spec.Successor
	started := true
	if successor != "" {
		s, ok := a.sessions.Get(successor)
		if !ok || s.TaskID != t.ID || !s.Running || s.ID == t.MainSessionID {
			return nil, errors.New("successor_unavailable")
		}
		if _, waiting := a.currentSessionQuestions(s.ID); waiting || s.Vendor == "codex" && s.Blocked && s.BlockedTool == "request_user_input" {
			return nil, errors.New("successor_waiting_question")
		}
		if _, err := a.sendSessionToolInput(ctx, owner, s, sessionToolArgs{SessionID: s.ID, Text: brief, Submit: true, Key: "handoff:" + t.ID + ":" + s.ID}); err != nil {
			if err.Error() == "question_changed" {
				return nil, errors.New("successor_waiting_question")
			}
			return nil, errors.New("successor_unavailable")
		}
	} else {
		if prev == nil {
			return nil, errors.New("successor_unavailable")
		}
		source := "task_web"
		if spec.By == handoffByAgent {
			source = "session_mcp"
		}
		// 模型与深度同理：沿用任务记下的取值；那台机器上已不能选它（CLI 升级换了清单、机器版本回退）
		// 就如实拒绝，不悄悄降成默认。OpenCode 的深度按模型给，所以两件事要一起判。
		model, _ := a.readStoredModel(ctx, owner, prev.MachineID, prev.Agent, handoffModel(t, *prev)) // 任务记下的可能是旧写法
		if model != "" && a.checkSessionModel(ctx, prev.MachineID, prev.Agent, model) != "" {
			return nil, errors.New(errModelInvalid)
		}
		effort := handoffEffort(t, *prev)
		if err := a.checkSessionEffort(ctx, prev.MachineID, prev.Agent, model, effort); err != nil {
			return nil, err
		}
		requestID := spec.RequestID
		if requestID == "" {
			requestID = newTaskID()
		}
		key := "handoff:" + t.ID + ":" + requestID
		planned := sessionCommandSessionID(owner, key)
		a.sessions.NoteDispatch(planned, sessionDispatch{TaskID: t.ID, TaskRole: taskRoleMain})
		sid, code, startErr := a.startUserSessionClassed(owner, prev.MachineID, prev.Agent, prev.Workspace, effort, model, brief, key, source, " task="+t.ID+" handoff=1", wire.ConvClassHandoff, a.handoffPermission(owner, *prev))
		if startErr != nil || code != "" {
			a.sessions.ForgetDispatch(planned)
			if c := taskStartCode(code); c != "" {
				return nil, errors.New(c)
			}
			return nil, errors.New("start_failed")
		}
		successor = sid
		started = a.waitSessionReady(sid, 8*time.Second)
	}
	now := time.Now().UTC()
	updated, changed, err := a.tasks.SetTaskMain(ctx, owner, t.ID, t.MainSessionID, successor, now)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !changed {
		// 别处先交接了：这次开出来的对话留在任务里当任务对话，如实回报。
		if _, err := a.sessions.SetTask(successor, t.ID, taskRoleMember); err != nil {
			return nil, err
		}
		return nil, errors.New("handoff_conflict")
	}
	a.cacheTask(updated)
	if err := a.dropHandoffRequestsFor(ctx, owner, t.ID); err != nil {
		return nil, err
	} // 换过主持，请求作废
	if _, err := a.sessions.SetTask(successor, t.ID, taskRoleMain); err != nil {
		return nil, err
	}
	if prev != nil {
		if _, err := a.sessions.SetTask(prev.ID, t.ID, taskRoleFormer); err != nil {
			return nil, err
		}
	}
	if err := a.tasks.AppendHandoff(ctx, AgentTaskHandoff{
		TaskID: t.ID, Owner: owner, FromSessionID: t.MainSessionID, ToSessionID: successor,
		By: spec.By, BriefSource: briefSource, Brief: brief, At: now,
	}); err != nil {
		a.log.Warn("relay: 交接记录落库失败", zap.String("task", t.ID), zap.Error(err))
	}
	closing := false
	if spec.ClosePrevious && prev != nil && prev.Running && started {
		closing = true
		a.retirePreviousMain(owner, t.ID, prev.ID, spec.By == handoffByAgent)
	}
	a.audit.Log(AuditEntry{
		Kind: AuditTaskHandoff, Actor: owner, SessionID: successor, Result: "ok",
		Detail: fmt.Sprintf("task=%s from=%s by=%s brief=%s close=%t", t.ID, t.MainSessionID, spec.By, briefSource, closing),
	})
	a.broadcastFleet()
	status := "started"
	if !started {
		status = "dispatch_unconfirmed"
	}
	out := map[string]any{"status": status, "taskId": t.ID, "sessionId": successor, "previousClosed": closing}
	if s, ok := a.sessions.Get(successor); ok {
		eff := taskEffectiveView{Agent: s.Agent, Effort: s.Effort, Model: s.Model}
		if spec.Successor == "" {
			// 新开的继任者：回显的是这次请求的深度与模型（session.started 回来之前会话上还没有）。
			eff.Effort = handoffEffort(t, s)
			eff.Model, _ = a.readStoredModel(ctx, t.Owner, s.MachineID, s.Agent, handoffModel(t, s))
			if prev != nil {
				eff.Agent = prev.Agent
			}
		}
		out["effective"] = eff
	}
	return out, nil
}

// handoffPermission 是继任主对话带上的权限档：只带机主本人批准过的那一档，读回值不带；默认档就不指定。
func (a *App) handoffPermission(owner string, prev Session) initialStartOptions {
	approved := approvedPermission(prev)
	strict, err := a.ownsMachineStrictChecked(prev.StartedBy, prev.MachineID)
	// 「没指定」不带，明确选的原生默认带字面量。
	if approved == permissionModeDefault && !approvedNativeDefault(prev) || prev.StartedBy != owner || err != nil || !strict {
		return initialStartOptions{}
	}
	return initialStartOptions{PermissionMode: approved, OwnerApproved: true}
}

// handoffEffort 是继任主对话要沿用的深度：只在任务记下的智能体与原主对话同一家时沿用（老任务没记 = 智能体默认）。
func handoffEffort(t AgentTask, prev Session) string {
	if t.Effort == "" || t.Agent == "" || wire.VendorOf(t.Agent) != wire.VendorOf(prev.Agent) {
		return ""
	}
	return t.Effort
}

// handoffModel 是继任主对话要沿用的模型：规则同 handoffEffort（老任务没记 = 智能体默认）。
func handoffModel(t AgentTask, prev Session) string {
	if t.Model == "" || t.Agent == "" || wire.VendorOf(t.Agent) != wire.VendorOf(prev.Agent) {
		return ""
	}
	return t.Model
}

var errHandoffMainUnavailable = errors.New("main_not_running")

// askMainToHandoff：网页选了「先请原主对话写一份」——留一张交接请求，再往原主对话里送一段话请它写。
func (a *App) askMainToHandoff(ctx context.Context, owner string, spec handoffSpec) (map[string]any, error) {
	t, found, err := a.tasks.GetTask(ctx, spec.TaskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner {
		return nil, errors.New("task_not_found")
	}
	if spec.ExpectedMain != "" && spec.ExpectedMain != t.MainSessionID {
		return nil, errors.New("handoff_conflict")
	}
	main, ok := a.sessions.Get(t.MainSessionID)
	if !ok || !main.Running {
		return nil, errHandoffMainUnavailable
	}
	if spec.Successor != "" {
		if s, ok := a.sessions.Get(spec.Successor); !ok || s.TaskID != t.ID || !s.Running || s.ID == main.ID {
			return nil, errors.New("successor_unavailable")
		}
	}
	req := handoffRequest{ID: "hr_" + newTaskID()[3:], Owner: owner, Main: main.ID, Spec: spec, ExpiresAt: time.Now().Add(handoffRequestTTL)}
	a.taskPromptMu.Lock()
	if err := a.dropHandoffRequestsFor(ctx, owner, t.ID); err != nil {
		a.taskPromptMu.Unlock()
		return nil, err
	}
	if err := a.handoffRequests.put(ctx, req); err != nil {
		a.taskPromptMu.Unlock()
		return nil, err
	}
	a.taskPromptMu.Unlock()
	var b strings.Builder
	b.WriteString("【云鸢 · 用户请你交接主持职责】用户在网页上确认了：这个任务换一个对话来主持，免得你的上下文继续变长。请做完手上这一轮之后：\n")
	b.WriteString("1. 写一份交接说明，写给一个完全不了解前情的接手者：任务目标、已经定下的决定、目前进展、还没解决的事、每个成员在做什么、下一步建议。具体、可执行，不要贴大段日志。\n")
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.handoff.confirmed_call", agenttext.P{"requestId": req.ID}))
	if spec.Successor == "" {
		b.WriteString("接手的是一个新开的对话（同一台机器、同一目录、同一智能体）。")
	} else {
		fmt.Fprintf(&b, "接手的是任务里已有的对话（对话 %s）。", spec.Successor)
	}
	if spec.ClosePrevious {
		b.WriteString("交接成立后，你这个对话会被关闭。")
	}
	delivery, err := a.sendTaskMainPrompt(ctx, owner, main, b.String(), req.ID)
	if err != nil {
		if deleteErr := a.handoffRequests.remove(ctx, req.ID); deleteErr != nil {
			return nil, deleteErr
		}
		return nil, errHandoffMainUnavailable
	}
	if delivery == "pending_questions" {
		a.taskPromptMu.Lock()
		err := a.handoffRequests.setPrompt(ctx, req.ID, owner, b.String())
		a.taskPromptMu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskHandoff, Actor: owner, SessionID: main.ID, Result: "asked", Detail: "task=" + t.ID + " request=" + req.ID})
	return map[string]any{"status": "asked", "taskId": t.ID, "delivery": delivery, "requestId": req.ID}, nil
}

// Keep only the latest authorized request for this action, as with end requests.
func (a *App) dropHandoffRequestsFor(ctx context.Context, owner, taskID string) error {
	return a.handoffRequests.drop(ctx, owner, taskID)
}

func (a *App) takeHandoffRequest(ctx context.Context, id, owner string) (handoffRequest, bool, error) {
	return a.handoffRequests.get(ctx, id, owner)
}

// ── handoff_task ─────────────────────────────────────────────────────

// agentHandoffTool：主对话里的智能体（或已接入的远程智能体）交接一个任务。
//   - 带 requestId：用户已在网页上确认过，智能体写好 summary 直接执行；
//   - 否则先预览（说清谁接手、会不会关掉原主对话），用户同意后只带 confirmationToken 确认（幂等）。
const approvalActionHandoff = "action_handoff"

func (a *App) agentHandoffTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.HandoffTask, raw)
	if err != nil {
		return nil, err
	}
	var p struct {
		TaskID             string `json:"taskId"`
		RequestID          string `json:"requestId"`
		Summary            string `json:"summary"`
		SuccessorSessionID string `json:"successorSessionId"`
		ClosePrevious      *bool  `json:"closePrevious"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil || len(p.Summary) > 32000 || len(p.TaskID) > 64 || len(p.RequestID) > 64 || len(p.SuccessorSessionID) > 160 {
		return nil, errors.New("invalid_arguments")
	}
	caller := callerSessionOf(c)
	if p.RequestID != "" {
		req, ok, getErr := a.takeHandoffRequest(ctx, p.RequestID, c.Owner)
		if getErr != nil {
			return nil, getErr
		}
		if !ok {
			return nil, errors.New("handoff_request_not_found")
		}
		if caller != "" && caller != req.Main {
			return nil, errors.New("not_task_main")
		}
		if caller == "" {
			// 远程凭据带着交接请求号：同样要是这条行动记下的派发者（请求号是发给主对话的，不是通行证）。
			if t, found, getErr := a.tasks.GetTask(ctx, req.Spec.TaskID); getErr != nil || !found || t.Owner != c.Owner {
				return nil, errors.New("task_not_found")
			} else if !a.mayEndAction(ctx, c, t) {
				return nil, notActionDispatcher()
			}
		}
		if strings.TrimSpace(p.Summary) == "" {
			return nil, errors.New("summary_required")
		}
		spec := req.Spec
		spec.Summary = p.Summary
		// 先取走请求再执行（取走是原子的）：同一张请求不会被兜底和前任各执行一次。失败（还没成立）就放回去，让它能再试。
		if claimed, claimErr := a.handoffRequests.claim(ctx, req.ID, c.Owner); claimErr != nil {
			return nil, claimErr
		} else if !claimed {
			return nil, errors.New("handoff_request_not_found")
		}
		out, err := a.performHandoff(ctx, c.Owner, spec)
		if err != nil && time.Now().Before(req.ExpiresAt) {
			if saveErr := a.handoffRequests.put(ctx, req); saveErr != nil {
				return nil, saveErr
			}
			// 换主持的请求（带目标）放回去的同时重新挂一次兜底：前任再不交也不会让它一直悬着。
			if req.Spec.Target != nil {
				wait := handoverAskWait
				if left := time.Until(req.ExpiresAt); left < wait {
					wait = left
				}
				if armErr := a.armHandoverFallback(ctx, c.Owner, req.ID, wait); armErr != nil {
					return nil, armErr
				}
			}
		}
		if err == nil {
			if deleteErr := a.handoffRequests.remove(ctx, req.ID); deleteErr != nil {
				return nil, deleteErr
			}
		}
		return out, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalActionHandoff, input)
	if err != nil || replay != nil {
		return replay, err
	}
	// 预览。会话内智能体不给 taskId 时就是它自己主持的那个任务。
	taskID := p.TaskID
	if taskID == "" && caller != "" {
		if s, ok := a.sessions.Get(caller); ok {
			taskID = s.TaskID
		}
	}
	if taskID == "" {
		return nil, errors.New("task_not_found")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner {
		return nil, errors.New("task_not_found")
	}
	// 谁能交接：当前主对话、relay 记下的派发者（同结束行动一套资格）；行动自己的成员 / 前主对话仍回 not_task_main。
	if caller != "" && t.MainSessionID != caller {
		if cs, ok := a.sessions.Get(caller); ok && cs.TaskID == t.ID || p.TaskID == "" {
			return nil, errors.New("not_task_main")
		}
		if !a.mayEndAction(ctx, c, t) {
			return nil, notActionDispatcher()
		}
	} else if caller == "" && !a.mayEndAction(ctx, c, t) {
		return nil, notActionDispatcher()
	}
	main, mainKnown := a.sessions.Get(t.MainSessionID)
	if mainKnown && !a.agentMachineAllowed(c, main.MachineID) {
		return nil, errors.New("machine_denied")
	}
	successor := map[string]any{"kind": "new"}
	if p.SuccessorSessionID != "" {
		s, ok := a.sessions.Get(p.SuccessorSessionID)
		if !ok || s.TaskID != t.ID || !s.Running || s.ID == t.MainSessionID {
			return nil, errors.New("successor_unavailable")
		}
		successor = map[string]any{"kind": "existing", "sessionId": s.ID, "goal": s.Goal, "machineId": s.MachineID, "agent": s.Agent}
	} else if mainKnown {
		successor["machineId"], successor["agent"], successor["workspace"] = main.MachineID, main.Agent, main.Workspace
	} else {
		return nil, errors.New("successor_unavailable")
	}
	closePrevious := p.ClosePrevious == nil || *p.ClosePrevious
	spec := handoffSpec{
		TaskID: t.ID, Successor: p.SuccessorSessionID, Summary: p.Summary, ClosePrevious: closePrevious,
		By: handoffByAgent, ExpectedMain: t.MainSessionID, RequestID: id,
	}
	out := map[string]any{
		"taskId": t.ID, "title": t.Title, "currentMainSessionId": t.MainSessionID,
		"successor": successor, "closesPrevious": closePrevious && mainKnown && main.Running,
		"briefFromYou":            strings.TrimSpace(p.Summary) != "",
		"concurrentSlotsRequired": map[bool]int{true: 1, false: 0}[p.SuccessorSessionID == ""],
	}
	machines := []string{}
	if mainKnown {
		machines = append(machines, main.MachineID)
	}
	if machine, _ := successor["machineId"].(string); machine != "" {
		if !a.agentMachineAllowed(c, machine) {
			return nil, errors.New("machine_denied")
		}
		machines = append(machines, machine)
	}
	ap := actionApproval{TaskID: t.ID, Kind: approvalActionHandoff, Payload: actionApprovalPayload{
		Kind: approvalActionHandoff, Subject: t.Title, MachineIDs: machines,
	}}
	return a.createConsent(ctx, c, id, input, ap, spec, out, approvalAsk(approvalActionHandoff, "", agenttext.P{"action": trimLine(t.Title)}), "")
}

func (a *App) executeHandoffApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[handoffSpec](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	out, err := a.performHandoff(ctx, d.Owner, frozen)
	if err != nil {
		return approvalFailure(err), true
	}
	if out["status"] == "dispatch_unconfirmed" {
		return actionApprovalOutcome{}, false
	}
	sid, _ := out["sessionId"].(string)
	return actionApprovalOutcome{Status: "started", SessionID: sid, Receipt: map[string]string{"taskId": frozen.TaskID, "sessionId": sid}}, true
}

func (a *App) reconcileHandoffApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[handoffSpec](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	task, found, err := a.tasks.GetTask(ctx, frozen.TaskID)
	if err != nil || !found || task.Owner != d.Owner {
		return actionApprovalOutcome{}, false
	}
	expected := frozen.Successor
	if expected == "" {
		expected = sessionCommandSessionID(d.Owner, "handoff:"+task.ID+":"+frozen.RequestID)
	}
	if task.MainSessionID == expected {
		if _, running := a.sessionRowState(ctx, expected); running {
			return actionApprovalOutcome{Status: "started", SessionID: expected,
				Receipt: map[string]string{"taskId": task.ID, "sessionId": expected}}, true
		}
	}
	return actionApprovalOutcome{}, false
}
