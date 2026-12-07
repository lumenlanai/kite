package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
)

// action_overview_store.go —— 行动概览改版的存储层（W1，设计 KITE-DOSSIER-USER-TODOS）。
//
// 三块东西：
//   - 达成条件（agent_task_criteria）：状态 / 进度 / 一句进展 / 依据只由本行动当前主持写，条件本身（名称、口径、排序）只经用户确认或用户本人改。
//     这条规矩由服务层判（action_overview_service.go），存储层只提供「一次事务里按单条版本 CAS 应用一批改动」。
//   - 待办的单条版本与关联、回复：用户在网页上勾掉待办、回复主持不再走「整份档案修订号」的 CAS。
//   - 写入幂等键：同键同参回原结果，同键异参拒绝；键与写入在同一个事务里，并发重发不会写两遍。

const (
	actionCriteriaMax         = 30
	criterionTitleMaxRunes    = 120
	criterionDetailMaxRunes   = 1000
	criterionNoteMaxRunes     = 120
	criterionEvidenceMax      = 5
	criterionEvidenceLabelMax = 80
	criterionEvidenceURLMax   = 2048
	todoRepliesMax            = 50
	todoReplyMaxRunes         = 2000
	todoLinksMax              = 8
	todoLinkLabelMaxRunes     = 80
	todoLinkRefMax            = 500
	writeKeyTTL               = 24 * time.Hour
	writeKeyMaxBytes          = ids.WriteKeyMaxBytes
)

// 条件状态。
const (
	criterionHandoff  = "handoff"
	criterionPending  = "pending"
	criterionActive   = "active"
	criterionMet      = "met"
	criterionDeferred = "deferred"
	// criterionDropped：用户本人决定不再追这一条。只来自用户本人（网页，或用户在决策卡上的答复），智能体凭据写不进来。
	criterionDropped = "dropped"
)

func validCriterionState(s string) bool {
	switch s {
	case criterionHandoff, criterionPending, criterionActive, criterionMet, criterionDeferred, criterionDropped:
		return true
	}
	return false
}

// 待办种类与关联种类。
const (
	todoKindDo       = "do"       // 在网页上就能办的事
	todoKindExternal = "external" // 要到别处做的事
	todoKindDecide   = "decide"   // 等你决定里的一件事

	todoLinkSession  = "session"
	todoLinkDecision = "decision"
	todoLinkDoc      = "doc"
	todoLinkURL      = "url"
)

func validTodoKind(k string) bool {
	return k == todoKindDo || k == todoKindExternal || k == todoKindDecide
}

func validTodoLinkKind(k string) bool {
	switch k {
	case todoLinkSession, todoLinkDecision, todoLinkDoc, todoLinkURL:
		return true
	}
	return false
}

// 写入方（updated_by_kind / writer.kind）：沿用档案的 dossierActor* 之外再加一个「待决项同意后应用」。
const writerDecision = "decision"

var (
	errCriterionNotFound = errors.New("criterion_not_found")
	errTodoNotFound      = errors.New("todo_not_found")
	errTodoStateInvalid  = errors.New("todo_state_invalid")
	errIdempotencyClash  = errors.New("idempotency_conflict")
	errCriteriaStale     = errors.New("criteria_stale")
	errCriteriaLimit     = errors.New("criteria_limit_reached")
	errReplyLimit        = errors.New("reply_limit_reached")
	errNotActionHost     = errors.New("not_action_host")
	errNotForHost        = errors.New("not_for_host")
)

// CriterionEvidence 是一条 https 或本行动档案固定版本的依据链接。
type CriterionEvidence struct {
	Label string `json:"label,omitempty"`
	URL   string `json:"url"`
}

// 条件由用户本人收口的方式（CriterionClosure.Kind）。
const (
	closureAttested = "attested" // 本人确认达成：不带依据链接也算已闭合
	closureDropped  = "dropped"  // 本人放弃这一条
)

// CriterionClosure 记下一条条件是谁、经哪条路收口的。只有用户本人能写：网页（via=web）或用户答复的决策卡（via=decision）。
// 状态再被写动（改回进行中、转交等）就清掉，不留过期的「本人确认」。
type CriterionClosure struct {
	Kind string    `json:"kind"`
	By   string    `json:"by"`
	Via  string    `json:"via"`
	At   time.Time `json:"at"`
}

// ActionCriterion 是一条达成条件。
type ActionCriterion struct {
	Handoff       *CriterionHandoff   `json:"handoff,omitempty"`
	Closure       *CriterionClosure   `json:"closure,omitempty"`
	ID            string              `json:"id"`
	TaskID        string              `json:"-"`
	Owner         string              `json:"-"`
	Title         string              `json:"title"`
	Detail        string              `json:"detail,omitempty"`
	SortOrder     int                 `json:"sortOrder"`
	State         string              `json:"state"`
	Progress      *int                `json:"progress,omitempty"`
	Note          string              `json:"note,omitempty"`
	Evidence      []CriterionEvidence `json:"evidence,omitempty"`
	Version       int                 `json:"version"`
	UpdatedByKind string              `json:"updatedByKind"`
	UpdatedByID   string              `json:"updatedById,omitempty"`
	CreatedAt     time.Time           `json:"createdAt"`
	UpdatedAt     time.Time           `json:"updatedAt"`
}

// 条件改动的操作名。add / edit / remove 动「条件本身」；status 动状态与进度。
const (
	criteriaOpAdd    = "add"
	criteriaOpEdit   = "edit"
	criteriaOpRemove = "remove"
	criteriaOpStatus = "status"
)

// CriteriaOp 是一批改动里的一条。指针字段 nil = 不动。
type CriteriaOp struct {
	Handoff *CriterionHandoff
	// Closure：本人收口的记号。写状态时一并带上；状态被写动而没带它，旧记号就清掉。
	Closure *CriterionClosure
	Op      string
	ID      string // add 时可空（由存储层生成）；其余必填
	// 条件本身（add / edit）。
	Title     *string
	Detail    *string
	SortOrder *int
	// 状态与进度（status；add 时也可带初始状态）。
	State         *string
	Progress      *int
	ClearProgress bool
	Note          *string
	Evidence      *[]CriterionEvidence
	// ExpectedVersion：status 必填；edit / remove 选填（nil = 不核对，用户在网页上改时一律带）。
	ExpectedVersion *int
}

// definitionOp：这条操作是否动了「条件本身」（动了就要推进 criteria_rev）。
func (o CriteriaOp) changesDefinition() bool {
	switch o.Op {
	case criteriaOpAdd, criteriaOpRemove:
		return true
	case criteriaOpEdit:
		return o.Title != nil || o.Detail != nil || o.SortOrder != nil
	}
	return false
}

// TaskGuard 是写入的前置条件：锁住任务行之后、写入之前、同一个事务里再核对一次（复审 R1）。
// 不能只在事务外检查——检查通过之后、写入之前，行动可能刚好交接或结束。零值 = 不核对。
type TaskGuard struct {
	GovernanceJSON *string // exact policy snapshot, checked under the task lock

	// Writable：行动没结束、没被删除；否则 errActionNotWritable。
	Writable bool
	// Draft：行动还是草稿（没启动）；否则 errActionState。草稿的依赖写入与启动提交都在任务行锁里核对它，互斥。
	Draft bool
	// Host 非空：行动必须正由这个会话主持（active 且 main_session_id 等于它）；否则 errNotActionHost（行动已结束仍是 errActionNotWritable）。
	Host string
}

func (g TaskGuard) active() bool {
	return g.Writable || g.Draft || g.Host != "" || g.GovernanceJSON != nil
}

// taskGateView 是任务行里与前置条件有关的几列。
type taskGateView struct {
	GovernanceJSON string
	Found          bool
	Owner          string
	State          string // draft / unhosted / active / ended
	MainSession    string
	Ended          bool // ended_at 或 deleted_at 非空，或 state=ended
}

// taskSectionOf 给内存版档案存储接上任务库：内存任务库（memAgentTaskStore）直接持它的写锁、读它的 map（对象写入还会推进变更游标）——任务库所有状态迁移都拿写锁，
// 所以受保护的 dossier 写入与迁移互斥（复审）。别的任务库实现（测试包装等）退回“逐次读快照”，没有跨步骤的原子性，仅供无库环境。
func taskSectionOf(tasks AgentTaskStore) func() (func(owner, taskID string) taskGateView, func()) {
	if mem, ok := tasks.(*memAgentTaskStore); ok {
		return func() (func(owner, taskID string) taskGateView, func()) {
			mem.mu.Lock()
			return func(owner, taskID string) taskGateView {
				return gateViewOfTask(mem.tasks[taskID], mem.tasks != nil && hasTask(mem.tasks, taskID))
			}, mem.mu.Unlock
		}
	}
	return func() (func(owner, taskID string) taskGateView, func()) {
		return func(owner, taskID string) taskGateView {
			t, found, err := tasks.GetTask(context.Background(), taskID)
			return gateViewOfTask(t, err == nil && found)
		}, func() {}
	}
}

func hasTask(m map[string]AgentTask, id string) bool { _, ok := m[id]; return ok }

// gateViewOfTask 把任务行整理成写入前置条件用的现状（口径与 MySQL 版 lockTaskView 一致）。
func gateViewOfTask(t AgentTask, found bool) taskGateView {
	if !found {
		return taskGateView{}
	}
	state := t.State
	switch state {
	case actionStateDraft, actionStateUnhosted, actionStateActive, actionStateEnded:
	default:
		state = actionStateActive
	}
	return taskGateView{GovernanceJSON: t.GovernanceJSON, Found: true, Owner: t.Owner, State: state, MainSession: t.MainSessionID, Ended: t.EndedAt != nil || t.DeletedAt != nil || state == actionStateEnded}
}

// check 按前置条件核对任务行现状。owner 不符一律当作行动不存在。
func (g TaskGuard) check(owner string, v taskGateView) error {
	if !v.Found || v.Owner != owner {
		return errActionNotFound
	}
	if !g.active() {
		return nil
	}
	if v.Ended {
		return errActionNotWritable
	}
	if g.Draft && v.State != actionStateDraft {
		return errActionState
	}
	if g.GovernanceJSON != nil && v.GovernanceJSON != *g.GovernanceJSON {
		return errors.New("action_policy_changed")
	}
	if g.Host != "" && (v.State != actionStateActive || v.MainSession == "" || v.MainSession != g.Host) {
		return errNotActionHost
	}
	return nil
}

// WriteKeyClaim 是一次写入带的幂等键。ArgsSHA 是调用参数的摘要：同键异参回 idempotency_conflict。
type WriteKeyClaim struct {
	Key     string
	Op      string
	ArgsSHA string
}

func (c *WriteKeyClaim) valid() bool {
	return c != nil && c.Key != "" && len(c.Key) <= writeKeyMaxBytes && c.Op != "" && len(c.ArgsSHA) == 64
}

// CriteriaApply 是一次批量改动。整批在一个事务里：任何一条不成立，整批都不写。
type CriteriaApply struct {
	Owner, TaskID string
	Ops           []CriteriaOp
	// ExpectedCriteriaRev 非 nil 时，条件集的修订号必须等于它（申请修改同意时核对期间有没有人改过）。
	ExpectedCriteriaRev *int64
	ByKind, ByID        string
	Now                 time.Time
	Idem                *WriteKeyClaim
	Guard               TaskGuard
}

// CriteriaChange 是一条已应用的改动（审计、通知、运行记录用）。
type CriteriaChange struct {
	Op     string           `json:"op"`
	Before *ActionCriterion `json:"before,omitempty"`
	After  *ActionCriterion `json:"after,omitempty"`
}

// CriteriaApplyResult 是应用结果；Replayed=true 表示这是同一个幂等键的重发，回的是第一次的结果、什么都没再写。
type CriteriaApplyResult struct {
	Changes     []CriteriaChange `json:"changes"`
	CriteriaRev int64            `json:"criteriaRev"`
	DefChanged  bool             `json:"defChanged"`
	Replayed    bool             `json:"-"`
}

// TodoLink 是待办的关联入口。
type TodoLink struct {
	Kind  string `json:"kind"`
	Ref   string `json:"ref"`
	Label string `json:"label,omitempty"`
}

// TodoStateChange 是用户（或替用户的凭据 / 主持）把一条待办标成完成或重新打开。
type TodoStateChange struct {
	Owner, TaskID   string
	TodoID          int64
	ExpectedVersion int
	State           string // done / open / dropped（dropped 只由决策卡结束时自动收尾写）
	RequireWho      string // 非空时，待办的 who 必须等于它
	By              string // 写入方（kind[:id]）
	Now             time.Time
	Idem            *WriteKeyClaim
	Guard           TaskGuard
}

// TodoStateResult：Before 是改之前的样子。Changed=false 表示已经是目标状态（不再推进版本）。
type TodoStateResult struct {
	Todo     ActionTodo `json:"todo"`
	Before   ActionTodo `json:"before"`
	Changed  bool       `json:"changed"`
	Replayed bool       `json:"-"`
}

// ActionTodoReply 是用户对一条待办的回复。
type ActionTodoReply struct {
	ID        int64     `json:"id"`
	TodoID    int64     `json:"todoId"`
	TaskID    string    `json:"-"`
	Owner     string    `json:"-"`
	Text      string    `json:"text"`
	ByKind    string    `json:"byKind"`
	ByID      string    `json:"byId,omitempty"`
	Delivery  string    `json:"delivery"` // queued / delivered
	NoticeID  string    `json:"-"`
	CreatedAt time.Time `json:"createdAt"`
}

// TodoReplyAdd 是新增一条回复。
type TodoReplyAdd struct {
	Owner, TaskID string
	TodoID        int64
	Text          string
	ByKind, ByID  string
	RequireWho    string
	Now           time.Time
	Idem          *WriteKeyClaim
	Guard         TaskGuard
}

// TodoReplyResult：Todo 是被回复的那条待办（通知主持时带原文）。
type TodoReplyResult struct {
	Reply    ActionTodoReply `json:"reply"`
	Todo     ActionTodo      `json:"todo"`
	Replayed bool            `json:"-"`
}

// ── 纯逻辑：条件改动的校验与应用（内存版与 MySQL 版共用，两边行为只可能一致）──

func newCriterionID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "c_" + hex.EncodeToString(b)
}

func normalizeEvidence(in []CriterionEvidence) ([]CriterionEvidence, error) {
	if len(in) > criterionEvidenceMax {
		return nil, criterionRejected(rejEvidenceTooMany)
	}
	out := make([]CriterionEvidence, 0, len(in))
	for _, e := range in {
		e.URL, e.Label = strings.TrimSpace(e.URL), strings.TrimSpace(e.Label)
		u, err := url.Parse(e.URL)
		_, _, _, fileErr := parseActionFileLink(e.URL)
		switch {
		case err != nil || (u.Scheme != "https" && fileErr != nil) || u.Host == "" || u.User != nil:
			return nil, criterionRejected(rejEvidenceURLInvalid)
		case len(e.URL) > criterionEvidenceURLMax:
			return nil, criterionRejected(rejEvidenceURLLong)
		case utf8.RuneCountInString(e.Label) > criterionEvidenceLabelMax:
			return nil, criterionRejected(rejEvidenceLabelLong)
		}
		out = append(out, e)
	}
	return out, nil
}

func validateCriterionFields(c ActionCriterion) error {
	if c.State == criterionHandoff && !validCriterionHandoff(c.Handoff) {
		return errors.New("criterion_handoff_invalid")
	}
	switch t := strings.TrimSpace(c.Title); {
	case t == "":
		return criterionRejected(rejTitleRequired)
	case utf8.RuneCountInString(t) > criterionTitleMaxRunes:
		return criterionRejected(rejTitleTooLong)
	}
	if utf8.RuneCountInString(c.Detail) > criterionDetailMaxRunes {
		return criterionRejected(rejDetailTooLong)
	}
	if utf8.RuneCountInString(c.Note) > criterionNoteMaxRunes {
		return criterionRejected(rejNoteTooLong)
	}
	if !validCriterionState(c.State) {
		return criterionRejected(rejStateInvalid)
	}
	if c.Progress != nil && (*c.Progress < 0 || *c.Progress > 100) {
		return criterionRejected(rejProgressRange)
	}
	return nil
}

func cloneCriterion(c ActionCriterion) ActionCriterion {
	if c.Progress != nil {
		v := *c.Progress
		c.Progress = &v
	}
	c.Evidence = append([]CriterionEvidence(nil), c.Evidence...)
	if c.Handoff != nil {
		h := *c.Handoff
		c.Handoff = &h
	}
	if c.Closure != nil {
		cl := *c.Closure
		c.Closure = &cl
	}
	return c
}

// applyCriteriaOps 把一批改动应用到现有条件（不含已删除的）上，返回新的完整列表与逐条变化。
// 全成或全不成：任何一条不成立就返回错误，调用方什么都不写。
func applyCriteriaOps(cur []ActionCriterion, ops []CriteriaOp, owner, taskID, byKind, byID string, now time.Time) ([]ActionCriterion, []CriteriaChange, bool, error) {
	if len(ops) == 0 || len(ops) > actionCriteriaMax {
		return nil, nil, false, criterionRejected(rejBatchSize)
	}
	now = now.UTC().Truncate(time.Millisecond)
	list := make([]ActionCriterion, len(cur))
	index := map[string]int{}
	for i, c := range cur {
		list[i] = cloneCriterion(c)
		index[c.ID] = i
	}
	seen := map[string]bool{}
	changes := make([]CriteriaChange, 0, len(ops))
	defChanged := false
	for _, op := range ops {
		switch op.Op {
		case criteriaOpAdd:
			if op.Title == nil {
				return nil, nil, false, criterionRejected(rejTitleRequired)
			}
			if op.ExpectedVersion != nil {
				return nil, nil, false, criterionRejected(rejOpMisused)
			}
			id := op.ID
			if id == "" {
				id = newCriterionID()
			}
			if seen[id] {
				return nil, nil, false, criterionRejected(rejDuplicateInBatch)
			}
			if _, exists := index[id]; len(id) > 32 || exists {
				return nil, nil, false, errInvalidArguments
			}
			seen[id] = true
			c := ActionCriterion{ID: id, TaskID: taskID, Owner: owner, Title: strings.TrimSpace(*op.Title), State: criterionPending, Version: 1, UpdatedByKind: byKind, UpdatedByID: byID, CreatedAt: now, UpdatedAt: now}
			if op.Detail != nil {
				c.Detail = strings.TrimSpace(*op.Detail)
			}
			if op.SortOrder != nil {
				c.SortOrder = *op.SortOrder
			} else {
				c.SortOrder = len(list) + 1
				for _, x := range list {
					if x.SortOrder >= c.SortOrder {
						c.SortOrder = x.SortOrder + 1
					}
				}
			}
			if op.State != nil {
				c.State = *op.State
			}
			if op.Progress != nil {
				v := *op.Progress
				c.Progress = &v
			}
			if op.Handoff != nil {
				h := *op.Handoff
				c.Handoff = &h
			}
			if op.Note != nil {
				c.Note = strings.TrimSpace(*op.Note)
			}
			if op.Evidence != nil {
				ev, err := normalizeEvidence(*op.Evidence)
				if err != nil {
					return nil, nil, false, err
				}
				c.Evidence = ev
			}
			if err := validateCriterionFields(c); err != nil {
				return nil, nil, false, err
			}
			if len(list) >= actionCriteriaMax {
				return nil, nil, false, errCriteriaLimit
			}
			index[id] = len(list)
			list = append(list, c)
			after := cloneCriterion(c)
			changes = append(changes, CriteriaChange{Op: criteriaOpAdd, After: &after})
			defChanged = true
		case criteriaOpEdit, criteriaOpRemove, criteriaOpStatus:
			i, ok := index[op.ID]
			if !ok || op.ID == "" {
				return nil, nil, false, errCriterionNotFound
			}
			if seen[op.ID] {
				return nil, nil, false, criterionRejected(rejDuplicateInBatch)
			}
			seen[op.ID] = true
			if op.Op == criteriaOpStatus && op.ExpectedVersion == nil {
				return nil, nil, false, criterionRejected(rejVersionRequired)
			}
			old := list[i]
			if op.ExpectedVersion != nil && *op.ExpectedVersion != old.Version {
				return nil, nil, false, errDossierConflict
			}
			before := cloneCriterion(old)
			switch op.Op {
			case criteriaOpRemove:
				list = append(list[:i:i], list[i+1:]...)
				index = map[string]int{}
				for j, c := range list {
					index[c.ID] = j
				}
				changes = append(changes, CriteriaChange{Op: criteriaOpRemove, Before: &before})
				defChanged = true
				continue
			case criteriaOpEdit:
				// edit 只动条件本身：带了状态 / 进度 / 进展 / 依据就是用错了入口。
				if op.State != nil || op.Progress != nil || op.ClearProgress || op.Note != nil || op.Evidence != nil || op.Handoff != nil {
					return nil, nil, false, criterionRejected(rejOpMisused)
				}
				if op.Title != nil {
					old.Title = strings.TrimSpace(*op.Title)
				}
				if op.Detail != nil {
					old.Detail = strings.TrimSpace(*op.Detail)
				}
				if op.SortOrder != nil {
					old.SortOrder = *op.SortOrder
				}
				if op.Title == nil && op.Detail == nil && op.SortOrder == nil {
					return nil, nil, false, criterionRejected(rejNothingToChange)
				}
			case criteriaOpStatus:
				// status 只动状态与进度：带了名称 / 口径 / 排序就是用错了入口。
				if op.Title != nil || op.Detail != nil || op.SortOrder != nil {
					return nil, nil, false, criterionRejected(rejOpMisused)
				}
				if op.State == nil && op.Progress == nil && !op.ClearProgress && op.Note == nil && op.Evidence == nil && op.Handoff == nil {
					return nil, nil, false, criterionRejected(rejNothingToChange)
				}
				if op.Progress != nil && op.ClearProgress {
					return nil, nil, false, criterionRejected(rejProgressConflict)
				}
				if op.State != nil {
					old.State = *op.State
				}
				if op.Progress != nil {
					v := *op.Progress
					old.Progress = &v
				}
				if op.ClearProgress {
					old.Progress = nil
				}
				if op.Handoff != nil {
					h := *op.Handoff
					old.Handoff = &h
				}
				if op.State != nil && *op.State != criterionHandoff {
					old.Handoff = nil
				}
				if op.State != nil {
					old.Closure = nil
					if op.Closure != nil {
						cl := *op.Closure
						old.Closure = &cl
					}
				}
				if op.Note != nil {
					old.Note = strings.TrimSpace(*op.Note)
				}
				if op.Evidence != nil {
					ev, err := normalizeEvidence(*op.Evidence)
					if err != nil {
						return nil, nil, false, err
					}
					old.Evidence = ev
				}
			}
			if err := validateCriterionFields(old); err != nil {
				return nil, nil, false, err
			}
			if digest.JSON(old) == digest.JSON(before) {
				continue
			}
			old.Version++
			old.UpdatedByKind, old.UpdatedByID, old.UpdatedAt = byKind, byID, now
			list[i] = old
			after := cloneCriterion(old)
			changes = append(changes, CriteriaChange{Op: op.Op, Before: &before, After: &after})
			if op.changesDefinition() {
				defChanged = true
			}
		default:
			return nil, nil, false, criterionRejected(rejOpInvalid)
		}
	}
	return list, changes, defChanged, nil
}

// sortCriteria：按 sort_order，同序按创建时间与编号，保证列表顺序稳定。
func sortCriteria(list []ActionCriterion) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.SortOrder != b.SortOrder {
			return a.SortOrder < b.SortOrder
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

// validateTodoLinks 只做形态校验（种类、长度、https）；会话 / 待决项的归属与文件路径是否在档案里由服务层核对。
func validateTodoLinks(links []TodoLink) ([]TodoLink, error) {
	if len(links) > todoLinksMax {
		return nil, errInvalidArguments
	}
	out := make([]TodoLink, 0, len(links))
	for _, l := range links {
		l.Kind, l.Ref, l.Label = strings.TrimSpace(l.Kind), strings.TrimSpace(l.Ref), strings.TrimSpace(l.Label)
		if !validTodoLinkKind(l.Kind) || l.Ref == "" || len(l.Ref) > todoLinkRefMax || utf8.RuneCountInString(l.Label) > todoLinkLabelMaxRunes {
			return nil, errInvalidArguments
		}
		switch l.Kind {
		case todoLinkURL:
			u, err := url.Parse(l.Ref)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				return nil, errInvalidArguments
			}
		case todoLinkDoc:
			if !validDocPath(l.Ref) {
				return nil, errInvalidArguments
			}
		}
		out = append(out, l)
	}
	return out, nil
}

// ── 内存实现（挂在 memActionDossierStore 上；测试与无库环境用）─────────────────

type memOverviewState struct {
	criteria map[string][]ActionCriterion // key = taskID；含已删除的不留（删除即移除，审计在运行记录里）
	rev      map[string]int64
	replies  map[string][]ActionTodoReply // key = taskID
	keys     map[string]memWriteKey       // key = taskID + "\x00" + key
	nextID   int64
	// proposals 是申请改条件的待决项（cc_，见 action_criteria_proposal_store.go）。
	proposals map[string]CriteriaProposal
}

type memWriteKey struct {
	claim   WriteKeyClaim
	result  []byte
	created time.Time
}

// lockFor 是内存版受保护写入的入口：**先**拿任务库的读锁（section），**再**拿 dossier 自己的锁，全程持有到 release。
// 任务状态迁移（交接、结束、改名……）在任务库里要拿写锁，所以与受保护写入互斥：读任务现状、核对前置条件、提交写入这三步
// 之间不会被迁移插进来（复审；MySQL 版靠任务行 FOR UPDATE 做到同样的事）。
// 锁顺序固定为 任务库 → dossier；任务库的方法从不回调 dossier，所以不会死锁。没接任务库（纯存储层测试）就只拿 dossier 的锁，不核对。
// 返回的 view 读的是同一把读锁保护下的任务现状（调用方在持锁期间可以多次调用，不会再去拿任务库的锁）。
func (s *memActionDossierStore) lockFor(owner, taskID string, g TaskGuard) (view func() taskGateView, release func(), err error) {
	var read func(owner, taskID string) taskGateView
	var rel func()
	if s.section != nil {
		read, rel = s.section()
	}
	s.mu.Lock()
	release = func() {
		s.mu.Unlock()
		if rel != nil {
			rel()
		}
	}
	view = func() taskGateView {
		if read == nil {
			return taskGateView{}
		}
		return read(owner, taskID)
	}
	if read != nil && g.active() {
		if err := g.check(owner, view()); err != nil {
			release()
			return nil, nil, err
		}
	}
	if s.afterGuard != nil {
		s.afterGuard() // 测试接缝：核对通过之后、写入之前
	}
	return view, release, nil
}

func (s *memActionDossierStore) ov() *memOverviewState {
	if s.overview == nil {
		s.overview = &memOverviewState{criteria: map[string][]ActionCriterion{}, rev: map[string]int64{}, replies: map[string][]ActionTodoReply{}, keys: map[string]memWriteKey{}}
	}
	return s.overview
}

// memClaim 在已持锁的情况下查幂等键：命中返回上次结果。过期（24 小时）的键视为不存在并清掉。
func (s *memActionDossierStore) memClaim(taskID string, c *WriteKeyClaim, now time.Time) ([]byte, bool, error) {
	if c == nil {
		return nil, false, nil
	}
	if !c.valid() {
		return nil, false, errInvalidArguments
	}
	o := s.ov()
	k := taskID + "\x00" + c.Key
	if got, ok := o.keys[k]; ok {
		if now.Sub(got.created) > writeKeyTTL {
			delete(o.keys, k)
			return nil, false, nil
		}
		if got.claim.Op != c.Op || got.claim.ArgsSHA != c.ArgsSHA {
			return nil, false, errIdempotencyClash
		}
		return got.result, true, nil
	}
	return nil, false, nil
}

func (s *memActionDossierStore) memRemember(taskID string, c *WriteKeyClaim, result any, now time.Time) {
	if c == nil {
		return
	}
	raw, _ := json.Marshal(result)
	s.ov().keys[taskID+"\x00"+c.Key] = memWriteKey{claim: *c, result: raw, created: now}
}

func (s *memActionDossierStore) ListCriteria(_ context.Context, owner, taskID string) ([]ActionCriterion, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.ov()
	out := []ActionCriterion{}
	for _, c := range o.criteria[taskID] {
		if c.Owner == owner {
			out = append(out, cloneCriterion(c))
		}
	}
	sortCriteria(out)
	return out, o.rev[taskID], nil
}

func (s *memActionDossierStore) ApplyCriteria(ctx context.Context, in CriteriaApply) (CriteriaApplyResult, error) {
	return s.applyCriteriaCA2(ctx, in)
}

func (s *memActionDossierStore) GetTodo(_ context.Context, owner, taskID string, todoID int64) (ActionTodo, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.todos[taskID] {
		if t.ID == todoID && t.Owner == owner {
			return cloneTodo(t), true, nil
		}
	}
	return ActionTodo{}, false, nil
}

func cloneTodo(t ActionTodo) ActionTodo {
	t.Refs = append([]string(nil), t.Refs...)
	t.Links = append([]TodoLink(nil), t.Links...)
	if t.DoneAt != nil {
		v := *t.DoneAt
		t.DoneAt = &v
	}
	return t
}

func (s *memActionDossierStore) SetTodoState(ctx context.Context, in TodoStateChange) (TodoStateResult, error) {
	return s.setTodoStateCA2(ctx, in)
}

// validTodoStateTarget：单条改状态能去的目标。dropped 只给决策卡结束时的自动收尾用（见 settleTodosForDecision）。
func validTodoStateTarget(state string) bool {
	return state == "done" || state == "open" || state == "dropped"
}

// changeTodoState 是单条待办勾掉 / 重新打开 / 放弃的纯逻辑（两种存储共用）。
func changeTodoState(t ActionTodo, in TodoStateChange) (TodoStateResult, error) {
	if in.RequireWho != "" && t.Who != in.RequireWho {
		return TodoStateResult{}, errTodoStateInvalid
	}
	if t.State != "open" && t.State != "done" {
		return TodoStateResult{}, errTodoStateInvalid
	}
	if in.State == "dropped" && t.State != "open" {
		return TodoStateResult{}, errTodoStateInvalid // 只放弃还开着的
	}
	if in.ExpectedVersion != t.Version {
		return TodoStateResult{}, errDossierConflict
	}
	before := cloneTodo(t)
	if t.State == in.State {
		return TodoStateResult{Todo: cloneTodo(t), Before: before, Changed: false}, nil
	}
	now := in.Now.UTC().Truncate(time.Millisecond)
	t.State, t.UpdatedAt, t.Version = in.State, now, t.Version+1
	if in.State == "done" {
		t.DoneAt, t.DoneBy = &now, in.By
	} else {
		t.DoneAt, t.DoneBy = nil, ""
	}
	return TodoStateResult{Todo: cloneTodo(t), Before: before, Changed: true}, nil
}

func (s *memActionDossierStore) AddTodoReply(ctx context.Context, in TodoReplyAdd) (TodoReplyResult, error) {
	return s.addTodoReplyCA2(ctx, in)
}

func (s *memActionDossierStore) SetTodoReplyDelivery(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) error {
	return s.setTodoReplyDeliveryCA2(ctx, owner, taskID, replyID, delivery, noticeID)
}

func (s *memActionDossierStore) ListTodoReplies(_ context.Context, owner, taskID string) ([]ActionTodoReply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionTodoReply{}
	for _, r := range s.ov().replies[taskID] {
		if r.Owner == owner {
			out = append(out, r)
		}
	}
	return out, nil
}
