package relay

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// 审计两层投影。
//
// 在这之前同一批事记在三个页面里，两边各瞎一半：调用审计是平的，看不出哪几条属于同一件事；
// 委派页那张任务表又看不出这件事花了几次调用、卡在哪一次；授权审计单独一个页签。
// 这里把三份合成两层：
//
//	上层：一行 = 一件事（一次委派任务 / 一场行动），**或**一条不挂在任何一件事下面的独立记录
//	下层：一行 = 一次调用或一次权限判定
//
// 🔴 只做**读侧投影**：三个数据源的写入路径、留存期与导出/验签一律不动，也不新增关联表。
// 关联走既有字段——headless 调用审计的明细已带 projectId / workOrderId / taskId / sourceApp，
// 工单的 delegatedTaskId 指向的就是委派任务本体（orchestrator_action_lease.go:465），
// 因此一条 headless 调用既能找到它所属的行动、也能找到交办它的那次委派。
//
// 🔴 隐私口径（判据 C5）在这一层原样成立并**覆盖新并入的两份流水**：DTO 里没有任务正文、提示词、
// 回复、调用方 Skill、请求体、结果内容与凭据的位置。上层行的「事由」取的是标题位——行动的 Title
// （短名，48 字硬上限）或委派任务的 Summary（委派页今天展示的同一字段），**不是**执行结果或回复；
// 委派任务的 result / error 正文在这一页一个字都不出现。

const (
	auditThreadKindTask   = "task"   // 上层：一次委派任务（可展开）
	auditThreadKindAction = "action" // 上层：一场行动（可展开）
	auditThreadKindRecord = "record" // 上层：一条独立记录（不可展开）
	// 上层：一串连续重复记录折成的容器（可展开）。它不是新记录——
	// 组内每一行原样留在下层，容器本身不进任何计数等式。
	auditThreadKindGroup = "group"

	auditStepTypeTask = "task" // 下层：被折叠的一行（来自委派表，不是审计流水，因此不进守恒等式）

	auditStepTypeCall       = "call"       // 下层：一次调用
	auditStepTypePermission = "permission" // 下层：一次权限判定

	auditThreadPageMax = 100
)

// auditStandaloneKinds 是「不挂在任何一件事下面」的记录：手动接管机器、机器分享、机群解锁、
// agent 越权被拒、第三方应用连接授权。它们按时间进上层，不可展开（判据 C3）。
// 集合 = 授权中心页签今天那一份（authzAuditKinds）+ 分享 / 应用连接 / 委托短票越界，
// 合并后一条不丢。
var auditStandaloneKinds = func() map[AuditKind]struct{} {
	set := make(map[AuditKind]struct{}, len(authzAuditKinds)+8)
	for kind := range authzAuditKinds {
		set[kind] = struct{}{}
	}
	for _, kind := range []AuditKind{
		AuditShareInvite, AuditShareAccept, AuditShareExpire,
		AuditAppConnectAuthorize, AuditAppConnectEstablish, AuditAppConnectRotate, AuditAppConnectRevoke, AuditAppConnectFirstParty,
		AuditScopeDenied,
	} {
		set[kind] = struct{}{}
	}

	return set
}()

// auditThreadDTO 是上层一行。两类行共用一个结构，靠 Expandable 区分——界面上就是有没有展开箭头。
type auditThreadDTO struct {
	ID   string    `json:"id"`
	Kind string    `json:"kind"`
	At   time.Time `json:"at"`
	// Title 只有「一件事」那两类行有，取的是标题位（行动 Title / 委派任务 Summary）——它是用户
	// 自己写下的文字，与界面语言无关。独立记录没有 Title，它说的是「发生了什么」，见 Event。
	Title string `json:"title,omitempty"`
	// Event 是独立记录发生了什么（审计 kind 原值）。**故意不在这里翻成中文**：relay 没有账号语言
	// 这个概念，一旦在服务端拼中文，英文界面上就会冒出中文。前端按它查文案，它自己不上界面。
	Event string `json:"event,omitempty"`
	// Category 是业务模块：跨机调用 / 授权 / 行动 / 应用委托。
	// 界面按它分组与筛选；Origin 只剩「谁交办的」这一层含义，供旧链接与应用委托那一类使用。
	Category   string `json:"category"`
	Origin     string `json:"origin"`               // app（应用交办）/ self（用户自己）/ agent（机器上的智能体）
	SourceApp  string `json:"sourceApp,omitempty"`  // 应用标识（界面不直接展示，供筛选）
	SourceName string `json:"sourceName,omitempty"` // 应用展示名
	MachineID  string `json:"machineId,omitempty"`
	Agent      string `json:"agent,omitempty"`
	Method     string `json:"method,omitempty"`
	Path       string `json:"path,omitempty"`
	DurationMs int64  `json:"durationMs"`
	Result     string `json:"result"`
	Status     string `json:"status,omitempty"` // 一件事的状态（running / done / failed / …）
	Steps      int    `json:"steps"`
	Expandable bool   `json:"expandable"`
	// LastAt 是这件事最后一次有动静的时刻。**时间窗筛选按它算，排序仍按 At（事情开始的时刻）**：
	// 一件三天前开始、今天还在跑的行动，按开始时间会被「最近 24 小时」直接筛掉——
	// 而它恰恰是最该看见的那一件。排序不跟着改，是因为审计流按事情发生的顺序读才对得上直觉。
	LastAt time.Time `json:"lastAt"`

	// 以下两个字段不下发：折叠用的同类判据，与折叠后容器行的可搜索文本。
	groupKey   string
	searchText string
}

// auditStepDTO 是下层一行：一次调用，或一次权限判定。
type auditStepDTO struct {
	At   time.Time `json:"at"`
	Type string    `json:"type"`
	// 一次调用做的是什么（route / plan / evaluate / decide…）与一次权限判定发生了什么（审计 kind），
	// 同样只给码不给文案，理由同 auditThreadDTO.Event。
	Purpose     string `json:"purpose,omitempty"`
	Event       string `json:"event,omitempty"`
	Category    string `json:"category,omitempty"`
	Title       string `json:"title,omitempty"` // 只有被折叠的那类下层行有：它自己的标题
	State       string `json:"state,omitempty"` // 同上：被折叠行的状态（进行中 / 已完成…）
	MachineID   string `json:"machineId,omitempty"`
	Agent       string `json:"agent,omitempty"`
	SourceApp   string `json:"sourceApp,omitempty"`
	SourceName  string `json:"sourceName,omitempty"`
	Method      string `json:"method,omitempty"`
	Path        string `json:"path,omitempty"`
	Status      int    `json:"status,omitempty"`
	Attempts    int    `json:"attempts,omitempty"`
	DurationMs  int64  `json:"durationMs"`
	Result      string `json:"result"`
	ErrorCode   string `json:"errorCode,omitempty"`
	WorkOrderID string `json:"workOrderId,omitempty"`
}

// auditMergedCounts 让「一条不丢」成为可断言的事实（判据 C3）。
//
// 两组数各说一件事：Calls / Permissions 是**合并前**两份流水各有多少条；
// Standalone / Steps 是它们**合并后**落在哪——落进上层成了独立记录，或落进某件事的下层。
//
//	守恒等式：Standalone + Steps == Calls + Permissions      （流水一条不丢，也不重复）
//	          Tasks           == 委派页主视口那张表的行数     （任务一条不丢）
//
// 上层 kind=action 的行是**容器**不是记录（它的内容全在下层），因此不进等式。
// 这两条由 TestAuditMergedConservesEveryRecord 钉住。
type auditMergedCounts struct {
	Tasks       int `json:"tasks"`       // 上层的委派任务行（= 委派页主视口那张表的行数）
	Actions     int `json:"actions"`     // 上层的行动行（容器，不计入守恒等式）
	Standalone  int `json:"standalone"`  // 上层的独立记录行（落点）
	Steps       int `json:"steps"`       // 下层条目总数（落点）
	Calls       int `json:"calls"`       // 合并前：调用审计条目数
	Permissions int `json:"permissions"` // 合并前：授权审计条目数
	// Grouped 是被折进容器行的上层行数。容器不是记录，被折的行一条不少地
	// 在容器下层列出——这个数只是让「折了多少」可断言、可在界面上如实说出来。
	Grouped int `json:"grouped"`
}

// auditMergedSource 是装配好的一份合并投影（未分页）。
type auditMergedSource struct {
	err     error
	threads []auditThreadDTO
	steps   map[string][]auditStepDTO
	groups  map[string][]auditThreadDTO // 容器 id → 被折叠的原始上层行
	counts  auditMergedCounts
	calls   []callAuditDTO // 供复用调用审计那套低噪音异常聚合
}

func auditThreadTaskID(id string) string { return auditThreadKindTask + ":" + id }

// auditIDSafe 把路径这类含斜杠的东西挡在行 id 之外。
// 行 id 会进 URL 路径段（`/v1/audit/threads/:id/steps`），而 gin 的路由匹配走的是 unescape 后的
// 路径：id 里留一个 `/`（哪怕前端 encodeURIComponent 成 %2F）就会匹配不上，变成 404。
func auditIDSafe(raw string) string {
	return strings.NewReplacer("/", "~", "?", "~", "#", "~", " ", "_").Replace(raw)
}
func auditThreadActionID(id string) string { return auditThreadKindAction + ":" + id }

// auditVisibleToOwner 复刻 getAuthzAudit 的可见性口径：本人的动作，或针对本 owner 机器的动作
// （后者是「他人·已拒·越权」那一类，必须让机器主人看得见）。dev 逃生不过滤。
func (a *App) auditVisibleToOwner(entry AuditEntry, owner string, owned map[string]struct{}, filter bool) bool {
	if !filter {
		return true
	}
	if entry.Actor == owner {
		return true
	}
	_, machineOwned := owned[entry.MachineID]
	return machineOwned
}

// buildAuditMerged 把三份记录装配成两层。
//
// 归属规则（判据 C2 / C3）：
//  1. 调用条目带 taskId → 归那次委派任务；只带 projectId → 归那场行动；两者都没有 → 它不属于任何
//     一件事，按时间进上层且不可展开（不丢件）。
//  2. 权限判定带 sessionId 且那个会话是某场行动的领队会话 → 归那场行动；否则进上层独立记录。
//  3. 一次 managed 委托既有委派任务、又派生行动：**合成一行**，用委派任务那一行（交办它的应用在
//     任务上），行动贡献标题与状态；否则同一件事会在上层出现两次。
func (a *App) buildAuditMerged(ctx context.Context, owner string, w auditReadWindow) auditMergedSource {
	out := auditMergedSource{steps: map[string][]auditStepDTO{}, groups: map[string][]auditThreadDTO{}}
	q, err := a.auditOwnerQuery(owner, true)
	if err != nil {
		out.err = err
		return out
	}
	q.Since = w.Since
	q.MaxRows = auditReadMaxRows
	owned := map[string]struct{}{}
	for _, id := range q.MachineIDs {
		owned[id] = struct{}{}
	}
	filter := q.Scoped

	q.Until = w.Until
	rows := []AuditEntry{}
	if a.audit != nil {
		rows, err = readAuditEntries(a.audit, q)
		if err != nil {
			out.err = err
			return out
		}
	}
	rows = foldConfirmAttempts(rows)
	projectIDs, taskIDs := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		if dto, ok := decodeCallAuditEntry(row); ok {
			if dto.ProjectID != "" {
				projectIDs[dto.ProjectID] = true
			}
			if dto.TaskID != "" {
				taskIDs[dto.TaskID] = true
			}
		}
	}
	projects := map[string]ActionProject{}
	projectTaskLinks := map[string]string{}
	sessionToProject := map[string]string{}
	w.MaxRows = max(1, auditReadMaxRows-len(rows))
	for id := range projectIDs {
		w.IDs = append(w.IDs, id)
	}
	if a.actionRuntime != nil {
		list, readErr := a.actionRuntime.ListAuditProjects(ctx, owner, w)
		if readErr != nil {
			out.err = readErr
			return out
		}
		for _, project := range list {
			projects[project.ID] = project
			if project.OrchestratorSessionID != "" {
				sessionToProject[project.OrchestratorSessionID] = project.ID
			}
		}
		ids := []string{}
		for id, project := range projects {
			if project.DelegateSource.AppID != "" {
				ids = append(ids, id)
			}
		}
		links, linkErr := a.actionRuntime.AuditProjectTasks(ctx, owner, ids)
		if linkErr != nil {
			out.err = linkErr
			return out
		}
		projectTaskLinks = links
		for _, task := range links {
			if task != "" {
				taskIDs[task] = true
			}
		}
	}
	tasks := map[string]DelegatedTask{}
	var taskList []DelegatedTask
	w.IDs = nil
	for id := range taskIDs {
		w.IDs = append(w.IDs, id)
	}
	w.MaxRows = max(1, auditReadMaxRows-len(rows)-len(projects))
	if a.delegations != nil {
		taskList, err = a.delegations.ListAuditTasks(ctx, owner, w)
		if err != nil {
			out.err = err
			return out
		}
		for _, task := range taskList {
			tasks[task.ID] = task
		}
	}
	if len(taskList)+len(projects)+len(rows) > auditReadMaxRows {
		out.err = errAuditReadLimit
		return out
	}

	type pending struct {
		threadID string
		step     auditStepDTO
	}
	var pendingSteps []pending
	var standalone []auditThreadDTO
	projectToTask := map[string]string{}
	if a.actionRuntime != nil && len(projects) > 0 {
		ids := []string{}
		seen := map[string]bool{}
		for _, row := range rows {
			if _, relevant := auditStandaloneKinds[row.Kind]; !relevant || row.SessionID == "" {
				continue
			}
			if _, known := sessionToProject[row.SessionID]; known || seen[row.SessionID] {
				continue
			}
			seen[row.SessionID] = true
			ids = append(ids, row.SessionID)
		}
		links, err := a.actionRuntime.AuditSessionProjects(ctx, owner, ids)
		if err != nil {
			out.err = err
			return out
		}
		for id, project := range links {
			sessionToProject[id] = project
		}
	}

	for _, row := range rows {
		switch {
		case row.Kind == AuditHeadlessCall || row.Kind == AuditDelegateContract || row.Kind == AuditAppContract:
			if !isDevEscapeActor(owner) && row.Actor != owner {
				continue
			}
			dto, ok := decodeCallAuditEntry(row)
			if !ok {
				continue
			}
			out.calls = append(out.calls, dto)
			out.counts.Calls++
			if dto.ProjectID != "" && dto.TaskID != "" {
				projectToTask[dto.ProjectID] = dto.TaskID
			}
			step := auditStepDTO{
				At: dto.At, Type: auditStepTypeCall, Purpose: dto.Purpose,
				Category:  auditCategoryOfCall(dto),
				MachineID: dto.MachineID, Agent: dto.Agent,
				SourceApp: dto.SourceApp, SourceName: dto.SourceName,
				Method: dto.Method, Path: dto.Path, Status: dto.Status, Attempts: dto.Attempts,
				DurationMs: dto.DurationMs, Result: dto.Result, ErrorCode: dto.ErrorCode,
				WorkOrderID: dto.WorkOrderID,
			}
			switch {
			case dto.TaskID != "":
				pendingSteps = append(pendingSteps, pending{threadID: auditThreadTaskID(dto.TaskID), step: step})
			case dto.ProjectID != "":
				pendingSteps = append(pendingSteps, pending{threadID: auditThreadActionID(dto.ProjectID), step: step})
			default:
				// 不挂在任何一件事下面的调用（外部应用直接打契约端点那种）：进上层，不可展开。
				standalone = append(standalone, auditThreadDTO{
					ID:   auditThreadKindRecord + ":call:" + dto.At.UTC().Format(time.RFC3339Nano) + ":" + auditIDSafe(dto.Path),
					Kind: auditThreadKindRecord, At: dto.At, Event: auditEventOfCall(dto),
					Category: auditCategoryOfCall(dto),
					Origin:   auditOriginOf(dto.SourceApp), SourceApp: dto.SourceApp, SourceName: dto.SourceName,
					MachineID: dto.MachineID, Agent: dto.Agent, Method: dto.Method, Path: dto.Path,
					DurationMs: dto.DurationMs, Result: dto.Result,
					groupKey: "call|" + auditEventOfCall(dto) + "|" + dto.MachineID + "|" + dto.Agent,
				})
				out.counts.Standalone++
			}
		default:
			if _, relevant := auditStandaloneKinds[row.Kind]; !relevant {
				continue
			}
			if !a.auditVisibleToOwner(row, owner, owned, filter) {
				continue
			}
			out.counts.Permissions++
			step := auditStepDTO{
				At: row.At, Type: auditStepTypePermission, Event: string(row.Kind),
				Category:  auditCategoryOfEvent(string(row.Kind)),
				MachineID: row.MachineID, Result: defaultAuditResult(row.Result),
			}
			if projectID := sessionToProject[row.SessionID]; projectID != "" {
				pendingSteps = append(pendingSteps, pending{threadID: auditThreadActionID(projectID), step: step})
				continue
			}
			groupKey := "record|" + string(row.Kind) + "|" + row.MachineID
			if row.Kind == AuditDecisionConfirm {
				// 同意、没通过、没办成说的是三句话，不能折进一行。
				if step.Result == "failed" {
					groupKey = ""
				} else {
					groupKey += "|" + step.Result
				}
			}
			// 手动接管机器、机器分享、机群解锁、越权被拒、应用连接授权：不挂在任何一件事下面。
			standalone = append(standalone, auditThreadDTO{
				ID:        auditThreadKindRecord + ":" + string(row.Kind) + ":" + row.At.UTC().Format(time.RFC3339Nano) + ":" + auditIDSafe(row.Target),
				Kind:      auditThreadKindRecord,
				At:        row.At,
				Event:     string(row.Kind),
				Category:  auditCategoryOfEvent(string(row.Kind)),
				Origin:    auditOriginSelf,
				MachineID: row.MachineID,
				Result:    defaultAuditResult(row.Result),
				groupKey:  groupKey,
			})
			out.counts.Standalone++
		}
	}

	// ── 上层：委派任务一行 ──
	for _, task := range taskList {
		thread := auditThreadDTO{
			ID: auditThreadTaskID(task.ID), Kind: auditThreadKindTask, At: task.CreatedAt,
			Title: task.Summary, Category: auditCategoryOfTask(task), Origin: auditOriginOfTask(task),
			Event:     auditEventOfTask(task),
			MachineID: task.TargetMachine, Agent: task.TargetAgent,
			DurationMs: auditDurationMs(task.CreatedAt, task.UpdatedAt),
			Result:     auditResultOfTaskStatus(task.Status), Status: task.Status,
			Expandable: true, LastAt: task.UpdatedAt,
			groupKey: "task|" + task.OriginKind + "|" + task.TargetMachine + "|" + task.TargetAgent + "|" + task.Action,
		}
		out.threads = append(out.threads, thread)
		out.counts.Tasks++
	}

	// 委托派生的行动：调用审计里未必有一条同时带 projectId 与 taskId（领队调用只带前者，
	// 只有执行体调用两者都带）。缺这条映射，同一件事会在上层出现两次——一次是那场行动、
	// 一次是交办它的委派任务。工单的 delegatedTaskId 是这条关联的权威来源，按需补查。
	for id, task := range projectTaskLinks {
		if _, known := projectToTask[id]; !known {
			projectToTask[id] = task
		}
	}

	// ── 上层：行动一行（已并进某次委派任务的不另起一行）──
	for id, project := range projects {
		if taskID, ok := projectToTask[id]; ok {
			if _, exists := tasks[taskID]; exists {
				// 同一件事：把这场行动的调用改挂到那次委派任务那一行，并借行动的标题与状态。
				for i := range pendingSteps {
					if pendingSteps[i].threadID == auditThreadActionID(id) {
						pendingSteps[i].threadID = auditThreadTaskID(taskID)
					}
				}
				for i := range out.threads {
					if out.threads[i].ID == auditThreadTaskID(taskID) && project.Title != "" {
						out.threads[i].Title = project.Title
						out.threads[i].Status = project.State
					}
				}
				continue
			}
		}
		thread := auditThreadDTO{
			ID: auditThreadActionID(id), Kind: auditThreadKindAction, At: project.CreatedAt,
			Title: auditActionTitle(project), Category: auditCategoryOfProject(project), Origin: auditOriginSelf,
			MachineID:  project.OrchestratorSnapshot.MachineID,
			Agent:      project.OrchestratorSnapshot.Agent,
			DurationMs: auditDurationMs(project.CreatedAt, project.UpdatedAt),
			Result:     auditResultOfActionState(project.State), Status: project.State,
			Expandable: true, LastAt: project.UpdatedAt,
		}
		// 谁交办的这一列，行动这一侧的权威来源是它自己的 DelegateSource（结构化，不是拼进标题的文字）。
		if appID := strings.TrimSpace(project.DelegateSource.AppID); appID != "" {
			thread.Origin = auditOriginApp
			thread.SourceApp = appID
			thread.SourceName = project.DelegateSource.DisplayName
			if thread.SourceName == "" {
				thread.SourceName = appID
			}
		}
		out.threads = append(out.threads, thread)
		out.counts.Actions++
	}

	// ── 下层归位；归不到任何上层行的调用不许凭空消失，退回上层作独立记录 ──
	known := map[string]struct{}{}
	for _, thread := range out.threads {
		known[thread.ID] = struct{}{}
	}
	for _, item := range pendingSteps {
		if _, ok := known[item.threadID]; !ok {
			standalone = append(standalone, auditThreadDTO{
				ID:   auditThreadKindRecord + ":orphan:" + item.step.At.UTC().Format(time.RFC3339Nano) + ":" + auditIDSafe(item.threadID),
				Kind: auditThreadKindRecord, At: item.step.At, Event: auditEventOfStep(item.step),
				Category: auditCategoryOfEvent(auditEventOfStep(item.step)),
				Origin:   auditOriginOf(item.step.SourceApp), SourceApp: item.step.SourceApp,
				SourceName: item.step.SourceName, MachineID: item.step.MachineID, Agent: item.step.Agent,
				Method: item.step.Method, Path: item.step.Path,
				DurationMs: item.step.DurationMs, Result: item.step.Result,
			})
			out.counts.Standalone++
			continue
		}
		out.steps[item.threadID] = append(out.steps[item.threadID], item.step)
	}
	out.threads = append(out.threads, standalone...)

	for id := range out.steps {
		steps := out.steps[id]
		sort.SliceStable(steps, func(i, j int) bool { return steps[i].At.Before(steps[j].At) })
		out.steps[id] = steps
	}
	for i := range out.threads {
		steps := out.steps[out.threads[i].ID]
		out.threads[i].Steps = len(steps)
		out.counts.Steps += len(steps)
		last := out.threads[i].LastAt
		if last.Before(out.threads[i].At) {
			last = out.threads[i].At
		}
		for _, step := range steps {
			if last.Before(step.At) {
				last = step.At
			}
		}
		out.threads[i].LastAt = last
	}
	sortThreadsByTime(out.threads)
	// 连续重复的记录折成容器行：一次传输被切成几十片、每片一条记录，
	// 折起来之后上层留一行、展开一条不少。折叠在装配这一层做，容器 id 才对同一份数据稳定——
	// 展开那个端点按 id 回找，id 每次变的话点开就是 404。
	threads, groups, grouped := groupRepeatedThreads(out.threads)
	out.threads, out.groups, out.counts.Grouped = threads, groups, grouped
	return out
}

// auditEventOfTask 给一条委派任务一个事件码，让界面能说出「这是哪一类跨机调用」
// （执行命令 / 委派任务 / 读写文件）。码不带文案，理由同 auditThreadDTO.Event。
func auditEventOfTask(task DelegatedTask) string {
	switch task.Action {
	case wire.RemoteActionExec:
		return string(AuditRemoteExec)
	case wire.RemoteActionAgent:
		return string(AuditRemoteAgent)
	case wire.RemoteActionFilePut:
		return string(AuditRemoteFilePut)
	case wire.RemoteActionFileRead:
		return string(AuditRemoteFileRead)
	case wire.RemoteActionDebugPage:
		return string(AuditDebugTunnelOpen)
	case wire.RemoteActionList:
		return string(AuditRemoteList)
	default:
		return ""
	}
}

func auditDurationMs(from, to time.Time) int64 {
	if from.IsZero() || to.IsZero() || !to.After(from) {
		return 0
	}
	return to.Sub(from).Milliseconds()
}

const (
	auditOriginApp   = "app"   // 某个应用交办
	auditOriginSelf  = "self"  // 用户自己
	auditOriginAgent = "agent" // 机器上的智能体发起
)

func auditOriginOf(sourceApp string) string {
	if strings.TrimSpace(sourceApp) != "" {
		return auditOriginApp
	}
	return auditOriginSelf
}

func auditOriginOfTask(task DelegatedTask) string {
	switch task.OriginKind {
	case DelegationOriginApp:
		return auditOriginApp
	case DelegationOriginAgent:
		return auditOriginAgent
	default:
		return auditOriginSelf
	}
}

func auditActionTitle(project ActionProject) string {
	if title := strings.TrimSpace(project.Title); title != "" {
		return title
	}
	// 没有标题位时退回摘要位；机读任务书（Objective）不上界面。
	return strings.TrimSpace(project.Brief)
}

func auditResultOfTaskStatus(status string) string {
	switch status {
	case DelegationFailed:
		return "error"
	case DelegationPendingAuth:
		return "denied"
	default:
		return "ok"
	}
}

func auditResultOfActionState(state string) string {
	if strings.Contains(state, "failed") {
		return "error"
	}
	return "ok"
}

// auditEventOfCall / auditEventOfStep 给「一次调用」一个码，让前端能查到文案。
// headless 调用用它的用途（route / plan / evaluate / decide…），契约调用统一记成 call.delegate。
func auditEventOfCall(dto callAuditDTO) string {
	if dto.Type == callAuditTypeApp {
		return string(AuditAppContract)
	}
	if purpose := strings.TrimSpace(dto.Purpose); purpose != "" {
		return "call.headless." + purpose
	}
	return string(AuditHeadlessCall)
}

func auditEventOfStep(step auditStepDTO) string {
	if step.Type == auditStepTypePermission {
		return step.Event
	}
	if purpose := strings.TrimSpace(step.Purpose); purpose != "" {
		return "call.headless." + purpose
	}
	return string(AuditHeadlessCall)
}

// getAuditThreads 上层列表：一行 = 一件事，或一条独立记录（判据 C1 C3）。
func (a *App) getAuditThreads(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, auditThreadPageMax)
	// 分类是这一页现在的主筛选：跨机调用 / 授权 / 行动 / 应用委托。
	// origin 仍然受理，旧链接（委派页迁走时留的 `?origin=app`）不 404 也不落空。
	categoryFilter := strings.TrimSpace(c.Query("category"))
	if categoryFilter == auditCategoryDelegation {
		categoryFilter = auditCategoryFromApp
	}
	originFilter := strings.TrimSpace(c.Query("origin"))
	resultFilter := strings.TrimSpace(c.Query("result"))
	if categoryFilter != "" && !auditCategoryValid(categoryFilter) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "category must be crossMachine, authorization, action, fromApp, delegation or release"})
		return
	}
	if originFilter != "" && originFilter != auditOriginApp &&
		originFilter != auditOriginSelf && originFilter != auditOriginAgent {
		c.JSON(http.StatusBadRequest, gin.H{"error": "origin must be app, self or agent"})
		return
	}
	if resultFilter != "" && resultFilter != "ok" && resultFilter != "error" && resultFilter != "denied" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "result must be ok, error or denied"})
		return
	}
	w, ok := auditRequestWindow(c)
	if !ok {
		return
	}
	since := w.Since
	windowKey := auditWindowCacheKey(c, w)
	source := a.auditMergedFor(c.Request.Context(), owner, w, windowKey)
	if source.err != nil {
		auditReadError(c, source.err)
		return
	}
	filtered := make([]auditThreadDTO, 0, len(source.threads))
	for _, thread := range source.threads {
		if categoryFilter != "" && thread.Category != categoryFilter {
			continue
		}
		if originFilter != "" && thread.Origin != originFilter {
			continue
		}
		if resultFilter != "" && thread.Result != resultFilter {
			continue
		}
		if !since.IsZero() && thread.LastAt.Before(since) {
			continue
		}
		// 折叠出来的容器行按**被折那几行的标题**搜：搜一个分片名，仍要能找到折着它的那一行。
		if !matchQ(p.Q, thread.Title, thread.Event, thread.SourceName, thread.SourceApp,
			thread.MachineID, thread.Agent, thread.Status, thread.Path, thread.searchText) {
			continue
		}
		filtered = append(filtered, thread)
	}
	page, total := pageSlice(filtered, p)
	c.JSON(http.StatusOK, gin.H{
		"entries": page, "total": total, "limit": p.Limit, "offset": p.Offset,
		"summary": buildCallAuditSummary(source.calls, time.Now()),
		"counts":  source.counts,
	})
}

// getAuditThreadSteps 下层：展开一件事时才取它的调用流水与权限判定（判据 C2）。
// 列表接口不内联子行——一屏几十件事，每件事几十条调用，全内联会把首屏拖垮。
func (a *App) getAuditThreadSteps(c *gin.Context) {
	owner := webActor(c)
	threadID := strings.TrimSpace(c.Param("id"))
	if threadID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "thread id required"})
		return
	}
	// 展开与列表共用同一份装配（同一个 since 归到同一档窗口 → 同一份缓存），
	// 不再为一次展开把三张表重算一遍。
	w, ok := auditRequestWindow(c)
	if !ok {
		return
	}
	windowKey := auditWindowCacheKey(c, w)
	source := a.auditMergedFor(c.Request.Context(), owner, w, windowKey)
	if source.err != nil {
		auditReadError(c, source.err)
		return
	}
	var found *auditThreadDTO
	for i := range source.threads {
		if source.threads[i].ID == threadID {
			found = &source.threads[i]
			break
		}
	}
	if found == nil {
		// 不区分「不存在」与「不属于你」：两者都是 404，不泄露记录存在性。
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	// 容器行展开的是**被折叠的那几行本身**（不是审计流水）：它们来自委派表，
	// 因此不进守恒等式，界面上按「一行一件小事」列出。
	if rows, ok := source.groups[threadID]; ok {
		steps := make([]auditStepDTO, 0, len(rows))
		for _, row := range rows {
			steps = append(steps, auditStepDTO{
				At: row.At, Type: auditStepTypeTask, Title: row.Title, Event: row.Event,
				Category: row.Category, MachineID: row.MachineID, Agent: row.Agent,
				SourceApp: row.SourceApp, SourceName: row.SourceName,
				DurationMs: row.DurationMs, Result: row.Result, State: row.Status,
			})
		}
		sort.SliceStable(steps, func(i, j int) bool { return steps[i].At.Before(steps[j].At) })
		c.JSON(http.StatusOK, gin.H{"thread": found, "steps": steps, "total": len(steps)})
		return
	}
	steps := source.steps[threadID]
	if steps == nil {
		steps = []auditStepDTO{}
	}
	c.JSON(http.StatusOK, gin.H{"thread": found, "steps": steps, "total": len(steps)})
}
