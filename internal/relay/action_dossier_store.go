package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/ext"
)

// action_dossier_store.go 定义行动档案的持久化边界。
//
// 档案只存「这次行动自己的东西」：目标、定稿规格、任务单、报告（文件，带版本）、成员分路名册、待办、运行记录；
// 项目管理应用的判据、文档应用的条文、Git 的 PR 只存引用。档案里不放密钥值：写入口（action_dossier_service.go）统一拒收密钥形态。

const (
	actionDocMaxBytes = 8 << 20
	// actionRetroMinBytes estimates the minimum room for a complete retrospective.
	actionRetroMinBytes    = 4 << 10
	actionDocPathMaxBytes  = 255
	actionDocPathMaxDepth  = 6
	actionLogBodyMaxRunes  = 2000
	actionTodoBodyMaxRunes = 500
	actionRefsMax          = 200
	actionLanesMax         = 300
	actionTodosMax         = 500
)

// 文件类别。
const (
	docKindGoal   = ext.DocKindGoal
	docKindSpec   = "spec"
	docKindBrief  = "brief"
	docKindReport = "report"
	docKindReview = "review"
	docKindLaunch = "launch"
	docKindOther  = "other"
)

// 分路状态。
const (
	laneStatusPlanned    = "planned"
	laneStatusQueued     = "queued"
	laneStatusDispatched = "dispatched"
	laneStatusRework     = "rework"
	laneStatusBlocked    = "blocked"
	laneStatusRunning    = "running"
	laneStatusDelivered  = "delivered"
	laneStatusInReview   = "in_review"
	laneStatusDone       = "done"
	laneStatusDropped    = "dropped"
)

func validLaneStatus(s string) bool {
	switch s {
	case laneStatusQueued, laneStatusDispatched, laneStatusRework, laneStatusBlocked, laneStatusPlanned, laneStatusRunning, laneStatusDelivered, laneStatusInReview, laneStatusDone, laneStatusDropped:
		return true
	}
	return false
}

// 引用类别。
const (
	refKindRobinMilestone   = "robin_milestone"
	refKindRobinPlanItem    = "robin_plan_item"
	refKindDeerlightProject = "deerlight_project"
	refKindFlickerProject   = "flicker_project"
	refKindDeerlightDoc     = "deerlight_doc"
	refKindGit              = "git"
	refKindURL              = "url"
)

func validRefKind(k string) bool {
	switch k {
	case refKindDeerlightProject, refKindFlickerProject, refKindRobinMilestone, refKindRobinPlanItem, refKindDeerlightDoc, refKindGit, refKindURL:
		return true
	}
	return false
}

// 运行记录类别。
const (
	logKindDecision = "decision"
	logKindDispatch = "dispatch"
	logKindReview   = "review"
	logKindMerge    = "merge"
	logKindHandoff  = "handoff"
	logKindState    = "state"
	logKindNote     = "note"
)

func validLogKind(k string) bool {
	switch k {
	case logKindDecision, logKindDispatch, logKindReview, logKindMerge, logKindHandoff, logKindState, logKindNote, "ops_call":
		return true
	}
	return false
}

type ActionDoc = ext.ActionDoc

// ActionDocsSummary 是一条行动档案文件的概况（详情页不再带整份目录）。
type ActionDocsSummary struct {
	Files    int         // 文件个数（按路径，不计历史版本）
	Writes   int         // 全部版本的行数：新文件、新版本都会让它加一，定稿不会
	KeyFiles []ActionDoc // keyPaths 指名的 + 已定稿的最新版本
}

// ActionDocPut 是一次写文件。AllowFinalized=false 时，最新版本已定稿就拒绝（调用方走预览 → 确认）。
type ActionDocPut = ext.ActionDocPut

// ActionRef 是一条外部引用。
type ActionRef = ext.ActionRef

// ActionLane 是成员分路名册里的一路。
type ActionLane struct {
	Rev uint64 `json:"rev"`
	// SyncActor is authenticated write context, never stored or decoded from lane input.
	SyncActor              *dossierActor `json:"-"`
	DispatchDeclarationSHA string        `json:"-"`
	DeclarationOnly        bool          `json:"-"`
	Contract               *LaneContract `json:"-"`
	TaskID                 string        `json:"-"`
	Owner                  string        `json:"-"`
	LaneKey                string        `json:"laneKey"`
	Role                   string        `json:"role,omitempty"`
	Coordinator            string        `json:"coordinator,omitempty"`
	RoleUpdate             *string       `json:"-"`
	CoordinatorUpdate      *string       `json:"-"`
	Title                  string        `json:"title,omitempty"`
	Agent                  string        `json:"-"` // Old write input only; canonicalized to Contract.Planned.
	Model                  string        `json:"-"`
	Effort                 string        `json:"-"`
	BriefDoc               string        `json:"briefDoc,omitempty"`
	ReportDoc              string        `json:"reportDoc,omitempty"`
	Status                 string        `json:"status"`
	SessionID              string        `json:"sessionId,omitempty"` // 此刻的会话
	History                []string      `json:"history,omitempty"`   // 历任会话（含迁移进来的旧陪同行动编号）
	SortOrder              int           `json:"sortOrder,omitempty"`
	UpdatedAt              time.Time     `json:"updatedAt"`
}

// ActionTodo 是行动内部待办：who=user 等用户，who=host 主持自己。
type ActionTodo struct {
	submissionID string    // Set only by the unhosted submission notice writer.
	Rev          uint64    `json:"rev"`
	ID           int64     `json:"id"`
	TaskID       string    `json:"-"`
	Owner        string    `json:"-"`
	Body         string    `json:"body"`
	Who          string    `json:"who"`
	State        string    `json:"state"` // open / done / dropped
	LaneKey      string    `json:"laneKey,omitempty"`
	DecisionID   string    `json:"decisionId,omitempty"`
	Refs         []string  `json:"refs,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	// 行动概览改版新增：种类（do 网页上能办 / external 要到别处做 / decide 等你决定里的事）、关联入口、单条版本、谁何时标的完成。
	Kind    string     `json:"kind"`
	Links   []TodoLink `json:"links,omitempty"`
	Version int        `json:"version"`
	DoneAt  *time.Time `json:"doneAt,omitempty"`
	DoneBy  string     `json:"doneBy,omitempty"`
	// ExpectedVersion 只在更新时用：非零则必须等于现有版本，否则不写（主持改自己写的待办时防止盖掉用户刚做的改动）。不落库、不出现在接口里。
	ExpectedVersion int `json:"-"`
}

// ActionLogEntry 是运行记录里的一条（只追加）。
type ActionLogEntry struct {
	Idem   *WriteKeyClaim `json:"-"`
	ID     int64          `json:"id"`
	TaskID string         `json:"-"`
	Owner  string         `json:"-"`
	Kind   string         `json:"kind"`
	Body   string         `json:"body"`
	Writer string         `json:"writer,omitempty"`
	Refs   []string       `json:"refs,omitempty"`
	At     time.Time      `json:"at"`
}

// ActionDossierStore 是档案的持久边界。所有读写都带 owner：别的账号的行动一律当不存在。
type ActionDossierStore interface {
	ApplyDossierBatch(context.Context, AgentTaskStore, string, string, dossierBatch) (dossierBatchResult, error)
	EnsureActionTodo(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (ActionTodo, error)
	UpdateActionTelemetry(ctx context.Context, in ActionTelemetryWrite) (ActionWorkRecord, error)
	WriteActionRecord(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error)
	ListActionRecords(ctx context.Context, owner, taskID, kind string) ([]ActionWorkRecord, error)
	GetActionRecord(ctx context.Context, owner, taskID, kind, id string) (ActionWorkRecord, bool, error)
	PutDoc(ctx context.Context, p ActionDocPut) (ActionDoc, error)
	// GetDoc version=0 取最新版本；带 Content。
	GetDoc(ctx context.Context, owner, taskID, path string, version int) (ActionDoc, bool, error)
	// ListDocs 每个路径的最新版本（不带正文），按路径排序。
	ListDocs(ctx context.Context, owner, taskID string) ([]ActionDoc, error)
	ListDocsPage(ctx context.Context, owner, taskID, after string, limit int) ([]ActionDoc, error)
	// DocsSummary 给详情页用，不带整份目录：文件个数（按路径）、写入总次数（任何新文件 / 新版本都会让它变），
	// 加上 keyPaths 指名的文件与已定稿的文件（都是最新版本、不带正文，按路径排序）。
	DocsSummary(ctx context.Context, owner, taskID string, keyPaths []string) (ActionDocsSummary, error)
	ListDocVersions(ctx context.Context, owner, taskID, path string) ([]ActionDoc, error)
	DossierBytes(ctx context.Context, owner, taskID string) (dossierBytes, error)
	LargestDossierFiles(ctx context.Context, owner, taskID string) ([]ext.DossierLargeFile, int, error)

	UpsertRef(ctx context.Context, r ActionRef) error
	ListRefs(ctx context.Context, owner, taskID string) ([]ActionRef, error)

	// UpsertLane 合并写：空字段不覆盖已有值；新路 Status 空时记 planned。
	UpsertLane(ctx context.Context, l ActionLane) (ActionLane, error)
	RecordLaneFact(ctx context.Context, fact LaneFact) (ActionLane, error)
	GetLane(ctx context.Context, owner, taskID, laneKey string) (ActionLane, bool, error)
	ListLanes(ctx context.Context, owner, taskID string) ([]ActionLane, error)

	ListTodos(ctx context.Context, owner, taskID string, openOnly bool) ([]ActionTodo, error)
	// ListOpenUserTodos returns the owner's open to-dos waiting for them across
	// several actions, oldest first.
	ListOpenUserTodos(ctx context.Context, owner string, taskIDs []string, limit int) ([]ActionTodo, error)

	AppendLog(ctx context.Context, e ActionLogEntry) (ActionLogEntry, error)
	// ListLogTail 最后 limit 条，按时间正序。
	ListLogTail(ctx context.Context, owner, taskID string, limit int) ([]ActionLogEntry, error)
	// ListLogAfter 游标之后的记录，正序。
	ListLogAfter(ctx context.Context, owner, taskID string, afterID int64, limit int) ([]ActionLogEntry, error)

	// DeleteAccount 注销账号时清掉它全部行动档案。
	DeleteAccount(ctx context.Context, owner string) error

	// ── 行动概览（action_overview_store.go）──
	// ListCriteria 未删除的达成条件（按排序）与条件集修订号 criteria_rev。
	ListCriteria(ctx context.Context, owner, taskID string) ([]ActionCriterion, int64, error)
	// ApplyCriteria 一个事务里应用一批改动（全成或全不成），按单条 version 做 CAS，带幂等键。
	ApplyCriteria(ctx context.Context, in CriteriaApply) (CriteriaApplyResult, error)
	GetTodo(ctx context.Context, owner, taskID string, todoID int64) (ActionTodo, bool, error)
	// SetTodoState 单条待办标完成 / 重新打开，按该条 version 做 CAS，带幂等键。
	SetTodoState(ctx context.Context, in TodoStateChange) (TodoStateResult, error)
	AddTodoReply(ctx context.Context, in TodoReplyAdd) (TodoReplyResult, error)
	SetTodoReplyDelivery(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) error
	ListTodoReplies(ctx context.Context, owner, taskID string) ([]ActionTodoReply, error)

	// ── 申请改达成条件（action_criteria_proposal_store.go）──
	// CreateCriteriaProposal 校验整批改动并落一条 pending 申请（带幂等键；每条行动在途的有上限）。
	CreateCriteriaProposal(ctx context.Context, in CriteriaProposalCreate) (CriteriaProposalCreateResult, error)
	GetCriteriaProposal(ctx context.Context, owner, id string) (CriteriaProposal, bool, error)
	ListCriteriaProposals(ctx context.Context, owner string, pendingOnly bool, limit int) ([]CriteriaProposal, error)
	// DueCriteriaProposals 是已过期却还没落定的 pending（跨账号，扫描器用）。
	DueCriteriaProposals(ctx context.Context, now time.Time, limit int) ([]CriteriaProposal, error)
	// ResolveCriteriaProposal 同意 / 不同意 / 撤回 / 到期。同意时在同一个事务里核对 criteria_rev 并应用全部改动。
	ResolveCriteriaProposal(ctx context.Context, in CriteriaProposalResolve) (CriteriaProposalResolveResult, error)

	// ── 草稿的先后依赖（action_dependency_store.go）──
	// AddDependency 同一条草稿重复添加同一个依赖是幂等的（返回 created=false）；超过上限回 errDependencyLimit。
	AddDependency(ctx context.Context, d ActionDependency) (ActionDependency, bool, error)
	RemoveDependency(ctx context.Context, owner, taskID, depID string) (bool, error)
	ListDependencies(ctx context.Context, owner, taskID string) ([]ActionDependency, error)
	// ListDependentTasks 是还在等 targetTaskID 这条行动结束、「已满足」通知还没处理过的草稿。
	ListDependentTasks(ctx context.Context, owner, targetTaskID string, limit int) ([]string, error)
	// ListWaitingDependencyTasks 是挂着依赖、通知还没处理过的草稿（跨账号，按 after 游标翻页，兜底扫描用）。
	ListWaitingDependencyTasks(ctx context.Context, after DependencyTaskRef, limit int) ([]DependencyTaskRef, error)
	// SettleDependencies 把这条草稿**指定的那几个**依赖标成「通知已处理」（通知发过，或草稿不再等了）；返回新标记的行数。
	// 只结清调用方这次核对过的那一组：核对期间新加的依赖不受影响，它们满足时还会再通知。
	SettleDependencies(ctx context.Context, owner, taskID string, depIDs []string, at time.Time) (int, error)
	// RecordNoticeFailure 给这几个未结清的依赖记一次「通知写失败」，返回它们当中的最大失败次数。次数落库，重启不清零。
	RecordNoticeFailure(ctx context.Context, owner, taskID string, depIDs []string) (int, error)
}

// validDocPath：相对路径，至多 6 级，不含 `..`、反斜杠、控制字符与空段。
func validDocPath(p string) bool {
	if p == "" || len(p) > actionDocPathMaxBytes || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return false
		}
	}
	parts := strings.Split(p, "/")
	if len(parts) > actionDocPathMaxDepth {
		return false
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// docKindOf 按路径前缀推断文件类别（调用方没给时）。
func docKindOf(path string) string {
	switch {
	case path == "目标.md":
		return docKindGoal
	case strings.HasPrefix(path, "规格/"):
		return docKindSpec
	case strings.HasPrefix(path, "任务单/"):
		return docKindBrief
	case strings.HasPrefix(path, "报告/"):
		return docKindReport
	case strings.HasPrefix(path, "评审/"):
		return docKindReview
	case path == "启动步骤.md":
		return docKindLaunch
	}
	return docKindOther
}

func validDocKind(k string) bool {
	switch k {
	case docKindGoal, docKindSpec, docKindBrief, docKindReport, docKindReview, docKindLaunch, docKindOther:
		return true
	}
	return false
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

type memActionDossierStore struct {
	write dossierWritePolicy
	ca2TelemetryBinding
	tasks         *memAgentTaskStore
	decisions     AgentDecisionStore
	views         AgentViewStore
	records       map[string]ActionWorkRecord
	mu            sync.Mutex
	docs          map[string][]ActionDoc // key = taskID + "\x00" + path，版本升序
	refTombstones map[string][]actionRefTombstone
	refs          map[string][]ActionRef        // key = taskID
	deps          map[string][]ActionDependency // key = taskID（草稿的先后依赖）
	lanes         map[string][]ActionLane
	todos         map[string][]ActionTodo
	logs          map[string][]ActionLogEntry
	nextID        int64

	overview *memOverviewState
	// section 在持有任务库读锁的前提下给出读任务现状的函数与释放函数（见 lockFor）；nil = 不核对（纯存储层测试）。
	section func() (read func(owner, taskID string) taskGateView, release func())
	// afterGuard 是测试接缝：受保护写入核对通过之后、真正写入之前调用（持有全部锁）。
	afterGuard func()
}

func newMemActionDossierStore() *memActionDossierStore {
	return &memActionDossierStore{refTombstones: map[string][]actionRefTombstone{}, docs: map[string][]ActionDoc{}, refs: map[string][]ActionRef{}, lanes: map[string][]ActionLane{}, todos: map[string][]ActionTodo{}, logs: map[string][]ActionLogEntry{}}
}

func docKey(taskID, path string) string { return taskID + "\x00" + path }

func (s *memActionDossierStore) PutDoc(ctx context.Context, p ActionDocPut) (ActionDoc, error) {
	return s.putDocCA2(ctx, p)
}

func (s *memActionDossierStore) GetDoc(_ context.Context, owner, taskID, path string, version int) (ActionDoc, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	versions := s.docs[docKey(taskID, path)]
	if len(versions) == 0 || versions[0].Owner != owner {
		return ActionDoc{}, false, nil
	}
	if version <= 0 {
		version = len(versions)
	}
	if version > len(versions) {
		return ActionDoc{}, false, nil
	}
	d := versions[version-1]
	d.Content = append([]byte(nil), d.Content...)
	return d, true, nil
}

func (s *memActionDossierStore) ListDocs(_ context.Context, owner, taskID string) ([]ActionDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionDoc{}
	for k, vs := range s.docs {
		if strings.HasPrefix(k, taskID+"\x00") && len(vs) > 0 && vs[0].Owner == owner {
			d := vs[len(vs)-1]
			d.Content = nil
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (s *memActionDossierStore) DocsSummary(_ context.Context, owner, taskID string, keyPaths []string) (ActionDocsSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[string]bool{}
	for _, p := range keyPaths {
		want[p] = true
	}
	out := ActionDocsSummary{KeyFiles: []ActionDoc{}}
	for k, vs := range s.docs {
		if !strings.HasPrefix(k, taskID+"\x00") || len(vs) == 0 || vs[0].Owner != owner {
			continue
		}
		out.Files++
		out.Writes += len(vs)
		d := vs[len(vs)-1]
		if want[d.Path] || d.FinalizedAt != nil {
			d.Content = nil
			out.KeyFiles = append(out.KeyFiles, d)
		}
	}
	sort.Slice(out.KeyFiles, func(i, j int) bool { return out.KeyFiles[i].Path < out.KeyFiles[j].Path })
	return out, nil
}

func (s *memActionDossierStore) ListDocVersions(_ context.Context, owner, taskID, path string) ([]ActionDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.docs[docKey(taskID, path)]
	out := []ActionDoc{}
	if len(vs) == 0 || vs[0].Owner != owner {
		return out, nil
	}
	for _, d := range vs {
		d.Content = nil
		out = append(out, d)
	}
	return out, nil
}

func (s *memActionDossierStore) DossierBytes(_ context.Context, owner, taskID string) (dossierBytes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total dossierBytes
	lanePaths := lanePathsOf(s.lanes[taskID])
	for k, vs := range s.docs {
		if strings.HasPrefix(k, taskID+"\x00") && len(vs) > 0 && vs[0].Owner == owner {
			for _, d := range vs {
				total.add(d.Path, d.Size, d.State, lanePaths)
			}
		}
	}
	return total, nil
}

func (s *memActionDossierStore) finalizeDocs(ctx context.Context, owner, taskID string, paths []string, at time.Time) ([]string, error) {
	return s.finalizeDocsCA2(ctx, owner, taskID, paths, at)
}

func (s *memActionDossierStore) UpsertRef(ctx context.Context, r ActionRef) error {
	return s.upsertRefCA2(ctx, r)
}
func (s *memActionDossierStore) ListRefs(_ context.Context, owner, taskID string) ([]ActionRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionRef{}
	for _, r := range s.refs[taskID] {
		if r.Owner == owner {
			out = append(out, r)
		}
	}
	return out, nil
}

func mergeLane(old, in ActionLane) ActionLane {
	if in.RoleUpdate != nil {
		old.Role = *in.RoleUpdate
	}
	if in.CoordinatorUpdate != nil {
		old.Coordinator = *in.CoordinatorUpdate
	}
	old.RoleUpdate, old.CoordinatorUpdate = nil, nil
	old, in = cloneLane(old), cloneLane(in)
	if in.Contract != nil {
		if in.DispatchDeclarationSHA != "" && old.Contract != nil {
			old.Contract.BriefVersion = in.Contract.BriefVersion
			old.Contract.DispatchedAt = in.Contract.DispatchedAt
			old.Contract.DispatchKey = in.Contract.DispatchKey
			old.Contract.DependencyOverrideReason = in.Contract.DependencyOverrideReason
			old.Contract.Actual = nil
		} else if in.DeclarationOnly && old.Contract != nil {
			if in.Contract.Git != nil {
				old.Contract.Git = in.Contract.Git
			}
			if in.Contract.Kind != "" {
				old.Contract.Kind = in.Contract.Kind
			}
			if in.Contract.Scenes != nil {
				old.Contract.Scenes = in.Contract.Scenes
			}
			if in.Contract.PreloadTools != nil {
				old.Contract.PreloadTools = append([]string(nil), in.Contract.PreloadTools...)
			}
			if in.Contract.Tags != nil {
				old.Contract.Tags = in.Contract.Tags
			}
			if in.Contract.Covers != nil {
				old.Contract.Covers = in.Contract.Covers
			}
			if in.Contract.DependsOn != nil {
				old.Contract.DependsOn = in.Contract.DependsOn
			}
			if in.Contract.Planned != nil {
				old.Contract.Planned = in.Contract.Planned
			}
		} else {
			old.Contract = in.Contract
		}
	}
	if old.Contract != nil && old.Contract.Git != nil && old.Contract.Git.Repo == "" && old.Contract.Git.Branch == "" {
		old.Contract.Git = nil
	}
	if in.Title != "" {
		old.Title = in.Title
	}
	if in.BriefDoc != "" {
		old.BriefDoc = in.BriefDoc
	}
	if in.ReportDoc != "" {
		old.ReportDoc = in.ReportDoc
	}
	if in.Status != "" {
		old.Status = in.Status
	}
	if in.SessionID != "" {
		old.SessionID = in.SessionID
		old.History = appendUnique(old.History, in.SessionID)
	}
	for _, h := range in.History {
		old.History = appendUnique(old.History, h)
	}
	if in.SortOrder != 0 {
		old.SortOrder = in.SortOrder
	}
	old.UpdatedAt = in.UpdatedAt
	old.DeclarationOnly = false
	old.DispatchDeclarationSHA = ""
	return old
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// validateLaneCoordinator is shared by the direct and batch repository writes.
// The caller holds the task write lock while using the resulting topology.
func validateLaneCoordinator(l ActionLane, lanes []ActionLane) error {
	if l.Role != "" && l.Role != "coordinator" {
		return errors.New("invalid_lane_role")
	}
	if l.Role == "coordinator" && l.Coordinator != "" {
		return errors.New("invalid_lane_coordinator")
	}
	if l.Coordinator == "" {
		return nil
	}
	if l.Coordinator == l.LaneKey {
		return errors.New("invalid_lane_coordinator")
	}
	for _, target := range lanes {
		if target.Owner == l.Owner && target.TaskID == l.TaskID && target.LaneKey == l.Coordinator && target.Role == "coordinator" {
			return nil
		}
	}
	return errors.New("invalid_lane_coordinator")
}

func (s *memActionDossierStore) UpsertLane(ctx context.Context, l ActionLane) (ActionLane, error) {
	return s.upsertLaneCA2(ctx, l)
}

func (s *memActionDossierStore) GetLane(_ context.Context, owner, taskID, laneKey string) (ActionLane, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.lanes[taskID] {
		if l.Owner == owner && l.LaneKey == laneKey {
			return cloneLane(l), true, nil
		}
	}
	return ActionLane{}, false, nil
}

func (s *memActionDossierStore) ListLanes(_ context.Context, owner, taskID string) ([]ActionLane, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionLane{}
	for _, l := range s.lanes[taskID] {
		if l.Owner == owner {
			out = append(out, cloneLane(l))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].LaneKey < out[j].LaneKey
	})
	return out, nil
}

func (s *memActionDossierStore) upsertTodo(_ context.Context, t ActionTodo) (ActionTodo, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.todos[t.TaskID]
	if t.ID != 0 {
		for i, old := range list {
			if old.ID == t.ID && old.Owner == t.Owner {
				if t.ExpectedVersion != 0 && t.ExpectedVersion != old.Version {
					return ActionTodo{}, false, errDossierConflict
				}
				t.submissionID = old.submissionID
				t.CreatedAt, t.Version = old.CreatedAt, old.Version+1
				if t.Kind == "" {
					t.Kind = old.Kind
				}
				if t.Links == nil {
					t.Links = old.Links
				}
				switch {
				case t.State != "done":
					t.DoneAt, t.DoneBy = nil, ""
				case old.State == "done" && old.DoneAt != nil:
					t.DoneAt, t.DoneBy = old.DoneAt, old.DoneBy
				default:
					now := t.UpdatedAt.UTC()
					t.DoneAt = &now
				}
				t.ExpectedVersion = 0
				list[i] = t
				return t, true, nil
			}
		}
		return ActionTodo{}, false, nil
	}
	s.nextID++
	t.ID, t.Version, t.ExpectedVersion = s.nextID, 1, 0
	if t.Kind == "" {
		t.Kind = todoKindDo
	}
	// 与 MySQL 存储同口径：完成者只在新建时就已完成的待办上有。
	if t.State == "done" {
		now := t.UpdatedAt.UTC()
		t.DoneAt = &now
	} else {
		t.DoneAt, t.DoneBy = nil, ""
	}
	s.todos[t.TaskID] = append(list, t)
	return t, true, nil
}

func (s *memActionDossierStore) ListTodos(_ context.Context, owner, taskID string, openOnly bool) ([]ActionTodo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionTodo{}
	for _, t := range s.todos[taskID] {
		if t.Owner == owner && (!openOnly || t.State == "open") {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *memActionDossierStore) ListOpenUserTodos(_ context.Context, owner string, taskIDs []string, limit int) ([]ActionTodo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionTodo{}
	for _, id := range taskIDs {
		for _, t := range s.todos[id] {
			if t.Owner == owner && t.State == "open" && t.Who == "user" {
				out = append(out, t)
			}
		}
	}
	slices.SortFunc(out, func(a, b ActionTodo) int { return cmp.Compare(a.ID, b.ID) })
	return out[:min(len(out), limit)], nil
}

func (s *memActionDossierStore) AppendLog(_ context.Context, e ActionLogEntry) (ActionLogEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if raw, found, err := s.memClaim(e.TaskID, e.Idem, e.At); err != nil {
		return ActionLogEntry{}, err
	} else if found {
		var prev ActionLogEntry
		err = json.Unmarshal(raw, &prev)
		prev.Owner, prev.TaskID = e.Owner, e.TaskID
		return prev, err
	}
	s.nextID++
	e.ID = s.nextID
	s.memRemember(e.TaskID, e.Idem, e, e.At)
	e.Idem = nil
	s.logs[e.TaskID] = append(s.logs[e.TaskID], e)
	return e, nil
}

func (s *memActionDossierStore) ListLogTail(_ context.Context, owner, taskID string, limit int) ([]ActionLogEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := []ActionLogEntry{}
	for _, e := range s.logs[taskID] {
		if e.Owner == owner && e.Kind != logKindDossierRevision {
			all = append(all, e)
		}
	}
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all, nil
}

func (s *memActionDossierStore) ListLogAfter(_ context.Context, owner, taskID string, afterID int64, limit int) ([]ActionLogEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionLogEntry{}
	for _, e := range s.logs[taskID] {
		if e.Owner == owner && e.ID > afterID && e.Kind != logKindDossierRevision {
			out = append(out, e)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (s *memActionDossierStore) DeleteAccount(_ context.Context, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteDependenciesOf(owner)
	for id, list := range s.refTombstones {
		if len(list) > 0 && list[0].Owner == owner {
			delete(s.refTombstones, id)
		}
	}
	for key, r := range s.records {
		if r.Owner == owner {
			delete(s.records, key)
		}
	}
	for k, vs := range s.docs {
		if len(vs) > 0 && vs[0].Owner == owner {
			delete(s.docs, k)
		}
	}
	for id, list := range s.refs {
		if len(list) > 0 && list[0].Owner == owner {
			delete(s.refs, id)
		}
	}
	for id, list := range s.lanes {
		if len(list) > 0 && list[0].Owner == owner {
			delete(s.lanes, id)
		}
	}
	for id, list := range s.todos {
		if len(list) > 0 && list[0].Owner == owner {
			delete(s.todos, id)
		}
	}
	for id, list := range s.logs {
		if len(list) > 0 && list[0].Owner == owner {
			delete(s.logs, id)
		}
	}
	if o := s.overview; o != nil {
		for id, list := range o.criteria {
			if len(list) > 0 && list[0].Owner == owner {
				delete(o.criteria, id)
				delete(o.rev, id)
				delete(o.keys, id)
			}
		}
		for id, list := range o.replies {
			if len(list) > 0 && list[0].Owner == owner {
				delete(o.replies, id)
			}
		}
		for id, p := range o.proposals {
			if p.Owner == owner {
				delete(o.proposals, id)
			}
		}
	}
	return nil
}

func (s *memActionDossierStore) ListDocsPage(_ context.Context, owner, taskID, after string, limit int) ([]ActionDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionDoc{}
	for _, versions := range s.docs {
		if len(versions) == 0 {
			continue
		}
		d := versions[len(versions)-1]
		if d.Owner == owner && d.TaskID == taskID && d.Path > after {
			d.Content = nil
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
