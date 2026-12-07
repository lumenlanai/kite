package relay

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// workflowRepo 是受控工作流行动的持久层。
//
// 🔴 行动整体是一份文档（任务、当前计划、等人状态都在里面），写入按 Version 做 CAS：
// 引擎与接口（终止 / 批计划 / 回应）会并发写同一场行动，谁拿着旧快照写谁就撞冲突，
// **冲突必须回错误**——被吃掉的冲突会让下游如实工作而链条早断了（2026-09 行动链的教训）。
type workflowRepo interface {
	CreateRun(ctx context.Context, run WorkflowRun) (WorkflowRun, error)
	GetRun(ctx context.Context, owner, id string) (WorkflowRun, bool, error)
	// ListRuns 是旧形态 GET /v1/workflows（{runs}，最近更新的 workflowListLimit 条）的取数。
	// 🗑 与旧形态 {runs} 一起在 删除：网页已换成按页取（ListRunsPage），旧形态只给还没升级的网页包留一个版本。
	ListRuns(ctx context.Context, owner string, limit int) ([]WorkflowRunSummary, error)
	// ListRunsPage 按页列出 owner 的行动，最近更新的在前（同一时刻按编号降序）。多取一行（Limit+1）供调用方判断有没有下一页。
	// Ended=false：还没到终态的（少数，不翻页）；Ended=true：到了终态的，可带游标翻页。
	ListRunsPage(ctx context.Context, owner string, q WorkflowPageQuery) ([]WorkflowRunSummary, error)
	// ListWaitingRuns 列出 owner 名下停下来等人的行动（awaiting_approval / waiting_user），最近更新的在前，不受
	// 「没到终态的只给 workflowOpenMax 条」的截断：红点计数和「等你决定」靠它，少算一场就是一颗灭不掉 / 亮不起来的红点。
	// 至多取 workflowWaitingMax 条（超出只能截断，调用方记告警）。
	ListWaitingRuns(ctx context.Context, owner string) ([]WorkflowRunSummary, error)
	// UpdateRun 按 Version 做 CAS；成功后回 Version+1 的那一份。
	UpdateRun(ctx context.Context, run WorkflowRun) (WorkflowRun, error)
	// ListUnfinishedRuns 列出所有账号下未到终态的行动（relay 启动时续跑用）。
	ListUnfinishedRuns(ctx context.Context) ([]WorkflowRun, error)

	AppendEvent(ctx context.Context, owner, runID string, event WorkflowEvent) (WorkflowEvent, error)
	ListEvents(ctx context.Context, owner, runID string, limit int) ([]WorkflowEvent, error)
	PutPlan(ctx context.Context, owner, runID string, plan WorkflowPlan) error
	ListPlans(ctx context.Context, owner, runID string) ([]WorkflowPlan, error)
}

const (
	workflowListLimit   = 100
	workflowEventsLimit = 500
	// workflowOpenMax 是「没到终态的行动」一次最多给多少。它们是少数；超过时只能截断，调用方要记告警。
	workflowOpenMax = 300
	// workflowWaitingMax 是「停下来等人的行动」一次最多取多少：一个账号同时等着的行动远到不了这个数，纯粹是兜底。
	workflowWaitingMax = 1000
	// 已到终态的行动按页取：默认每页 20、上限 100。
	workflowEndedPageDefault = 20
	workflowEndedPageMax     = 100
)

// WorkflowPageQuery 是 ListRunsPage 的参数。
type WorkflowPageQuery struct {
	Ended bool
	After *cursorPos // Key = updated_at 的 unix 微秒（库里的精度）；只对 Ended=true 有意义
	Limit int
}

// canonicalWorkflowRun 把时间落成库里的精度（DATETIME(6)＝微秒、UTC）。
//
// 🔴 写入前就截断：行动文档里存的 UpdatedAt 带纳秒，而 DATETIME(6) 会把它四舍五入进列里。游标键取自文档、
// 排序条件作用在列上，两边差 1µs 时同一账号 1µs 内并列的行会在翻页处整行丢掉（纳秒部分 ≥ 500 时）。
// 内存实现照同一口径处理，两个实现过同一套契约用例。
func canonicalWorkflowRun(run *WorkflowRun) {
	run.CreatedAt = run.CreatedAt.UTC().Truncate(time.Microsecond)
	run.UpdatedAt = run.UpdatedAt.UTC().Truncate(time.Microsecond)
}

// workflowRunKey 是行动在游标里的排序键：更新时间的 unix 微秒（库里 DATETIME(6) 的精度）。
func workflowRunKey(r WorkflowRunSummary) int64 { return r.UpdatedAt.UnixMicro() }

func clampWorkflowPageLimit(q WorkflowPageQuery) int {
	switch {
	case !q.Ended:
		return workflowOpenMax
	case q.Limit <= 0:
		return workflowEndedPageDefault
	case q.Limit > workflowEndedPageMax:
		return workflowEndedPageMax
	}
	return q.Limit
}

// deepCopyJSON 用一次 JSON 往返做深拷贝：内存实现交出去的对象不能与仓里那份共享切片。
func deepCopyJSON[T any](in T) T {
	raw, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return out
}

type memWorkflowRepo struct {
	mu     sync.Mutex
	runs   map[string]WorkflowRun // id → run
	owners map[string]string      // run id → owner
	events map[string][]WorkflowEvent
	plans  map[string][]WorkflowPlan
}

func newMemWorkflowRepo() *memWorkflowRepo {
	return &memWorkflowRepo{
		runs:   make(map[string]WorkflowRun),
		owners: make(map[string]string),
		events: make(map[string][]WorkflowEvent),
		plans:  make(map[string][]WorkflowPlan),
	}
}

var _ workflowRepo = (*memWorkflowRepo)(nil)

func (r *memWorkflowRepo) CreateRun(_ context.Context, run WorkflowRun) (WorkflowRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.runs[run.ID]; exists {
		return WorkflowRun{}, errWorkflowConflict
	}
	canonicalWorkflowRun(&run)
	run.Version = 1
	r.runs[run.ID] = deepCopyJSON(run)
	r.owners[run.ID] = run.Owner
	return r.withOwner(run.ID), nil
}

func (r *memWorkflowRepo) withOwner(id string) WorkflowRun {
	run := deepCopyJSON(r.runs[id])
	run.Owner = r.owners[id]
	return run
}

func (r *memWorkflowRepo) GetRun(_ context.Context, owner, id string) (WorkflowRun, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.runs[id]; !ok || r.owners[id] != owner {
		return WorkflowRun{}, false, nil
	}
	return r.withOwner(id), true, nil
}

func (r *memWorkflowRepo) ListRuns(_ context.Context, owner string, limit int) ([]WorkflowRunSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]WorkflowRunSummary, 0)
	for id, run := range r.runs {
		if r.owners[id] == owner {
			out = append(out, run.summary())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit <= 0 || limit > workflowListLimit {
		limit = workflowListLimit
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memWorkflowRepo) ListRunsPage(_ context.Context, owner string, q WorkflowPageQuery) ([]WorkflowRunSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := make([]WorkflowRunSummary, 0)
	for id, run := range r.runs {
		if r.owners[id] != owner || workflowStatusTerminal(run.Status) != q.Ended {
			continue
		}
		rows = append(rows, run.summary())
	}
	sort.Slice(rows, func(i, j int) bool {
		ki, kj := workflowRunKey(rows[i]), workflowRunKey(rows[j])
		if ki != kj {
			return ki > kj
		}
		return rows[i].ID > rows[j].ID
	})
	if q.Ended && q.After != nil {
		kept := rows[:0]
		for _, row := range rows {
			k := workflowRunKey(row)
			if k < q.After.Key || (k == q.After.Key && row.ID < q.After.ID) {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	if limit := clampWorkflowPageLimit(q) + 1; len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (r *memWorkflowRepo) ListWaitingRuns(_ context.Context, owner string) ([]WorkflowRunSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := make([]WorkflowRunSummary, 0)
	for id, run := range r.runs {
		if r.owners[id] == owner && workflowStatusWaiting(run.Status) {
			rows = append(rows, run.summary())
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		ki, kj := workflowRunKey(rows[i]), workflowRunKey(rows[j])
		if ki != kj {
			return ki > kj
		}
		return rows[i].ID > rows[j].ID
	})
	if len(rows) > workflowWaitingMax {
		rows = rows[:workflowWaitingMax]
	}
	return rows, nil
}

func (r *memWorkflowRepo) UpdateRun(_ context.Context, run WorkflowRun) (WorkflowRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.runs[run.ID]
	if !ok || r.owners[run.ID] != run.Owner {
		return WorkflowRun{}, errWorkflowNotFound
	}
	if current.Version != run.Version {
		return WorkflowRun{}, errWorkflowConflict
	}
	canonicalWorkflowRun(&run)
	run.Version++
	r.runs[run.ID] = deepCopyJSON(run)
	return r.withOwner(run.ID), nil
}

func (r *memWorkflowRepo) ListUnfinishedRuns(_ context.Context) ([]WorkflowRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]WorkflowRun, 0)
	for id, run := range r.runs {
		if !workflowStatusTerminal(run.Status) {
			out = append(out, r.withOwner(id))
		}
	}
	return out, nil
}

func (r *memWorkflowRepo) AppendEvent(_ context.Context, owner, runID string, event WorkflowEvent) (WorkflowEvent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners[runID] != owner {
		return WorkflowEvent{}, errWorkflowNotFound
	}
	event.Seq = int64(len(r.events[runID]) + 1)
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	r.events[runID] = append(r.events[runID], deepCopyJSON(event))
	return event, nil
}

func (r *memWorkflowRepo) ListEvents(_ context.Context, owner, runID string, limit int) ([]WorkflowEvent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners[runID] != owner {
		return nil, nil
	}
	events := r.events[runID]
	if limit <= 0 || limit > workflowEventsLimit {
		limit = workflowEventsLimit
	}
	if len(events) > limit {
		events = events[len(events)-limit:]
	}
	return deepCopyJSON(events), nil
}

func (r *memWorkflowRepo) PutPlan(_ context.Context, owner, runID string, plan WorkflowPlan) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners[runID] != owner {
		return errWorkflowNotFound
	}
	for _, existing := range r.plans[runID] {
		if existing.Revision == plan.Revision {
			// 同一版重放（续跑）：原样保留第一次写下的那一份。
			return nil
		}
	}
	r.plans[runID] = append(r.plans[runID], deepCopyJSON(plan))
	return nil
}

func (r *memWorkflowRepo) ListPlans(_ context.Context, owner, runID string) ([]WorkflowPlan, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners[runID] != owner {
		return nil, nil
	}
	return deepCopyJSON(r.plans[runID]), nil
}
