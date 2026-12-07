package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// sameReviewFocus 判两份评审重点内容是否一样（nil 与 nil 一样；合并时据此决定算不算「内容变了」）。
func sameReviewFocus(a, b *wire.ReviewFocus) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if a.Items[i] != b.Items[i] {
			return false
		}
	}
	return true
}

// encodeReviewFocus / decodeReviewFocus 是落库形态（JSON；nil ↔ SQL NULL）。
func encodeReviewFocus(f *wire.ReviewFocus) any {
	if f == nil {
		return nil
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return nil
	}
	return string(raw)
}

func decodeReviewFocus(raw []byte) *wire.ReviewFocus {
	if len(raw) == 0 {
		return nil
	}
	var f wire.ReviewFocus
	if json.Unmarshal(raw, &f) != nil || len(f.Items) == 0 {
		return nil
	}
	return &f
}

// view_store.go —— 智能体「请你看一眼」的待看记录（设计 KITE-SHOW-INBOX / / /）。
//
// 待看记录放独立表 agent_view_requests（迁移 0155），不进 agent_decisions：回滚到 .x 镜像时，
// 旧镜像里读写提问表的十五处调用点都没有 kind 条件，混在一起会把待看当成「智能体的提问」。
// 状态词表与提问表一致（pending / answered(=opened) / expired / withdrawn），上层门面按 ID 前缀 vw_ 分派。
//
// 一切「到没到期」「租约还有没有效」的判断都以数据库时钟（UTC_TIMESTAMP(6)）为准；内存实现用可注入的时钟模拟。

// viewIDPrefix 是待看记录的 ID 前缀；dc_ / av_ 仍是提问表的 ID。
const viewIDPrefix = "vw_"

// viewTTL 是待看记录的有效期：从第一次创建起算，合并与完全相同的重复都不顺延。
const viewTTL = 24 * time.Hour

// viewOpenLease 是一次打开尝试占位的硬上限：超时后持有人不能凭没被覆盖的令牌继续落定。
const viewOpenLease = 30 * time.Second

func newViewID() string { return viewIDPrefix + strings.ReplaceAll(uuid.NewString(), "-", "") }

// 待看记录的结束方式（resolved_via）。
const (
	viewViaWeb      = "web"
	viewViaDelegate = "delegate"
	viewViaMCP      = "mcp"
	viewViaDeadline = "deadline"
)

// ViewParticipant 是发问方之一：最初的发问方与之后每一个合并进来的发问方。
// 身份取自认证上下文（会话 ID / 凭据 ID），不采信请求自报。
type ViewParticipant struct {
	SessionID   string     `json:"sessionId,omitempty"`
	Credential  string     `json:"credential,omitempty"`
	FirstAt     time.Time  `json:"firstAt"`
	WithdrawnAt *time.Time `json:"withdrawnAt,omitempty"`
}

// key 是参与者的身份：会话优先，其次凭据；两者都空（没有会话的本机调用）不算参与者。
func (p ViewParticipant) key() string {
	if p.SessionID != "" {
		return "s:" + p.SessionID
	}
	if p.Credential != "" {
		return "c:" + p.Credential
	}
	return ""
}

// AgentView 是一条待看记录。
type AgentView struct {
	ID        string
	Owner     string
	MachineID string
	Port      int
	Path      string
	Title     string
	Note      string
	// ReviewFocus 是结构化评审重点；没有就是 nil。当作不可变值共享，要改就整份换。
	ReviewFocus     *wire.ReviewFocus
	Agent           string
	SessionID       string
	AskerCredential string
	DelegateTaskID  string
	DelegateAppID   string
	Participants    []ViewParticipant
	Status          string
	Revision        uint32
	ResolvedBy      string
	ResolvedVia     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	ResolvedAt      *time.Time
	SurfacedAt      *time.Time
	OpenAttempt     string
	OpenAttemptTill *time.Time
	OpenRevision    *uint32
	OpenedIdem      string
	OpenedTunnel    string
	// Lapsed：落库还是 pending，但按数据库时钟已经过了期（扫描器还没扫到）。视图层一律按 expired 呈现。
	Lapsed bool
	// Occupied：此刻有一个有效的打开占位（租约未过期）。
	Occupied bool
}

// EffectiveStatus 是对外呈现的状态：已过期但还没落库的 pending 按 expired 算。
func (v AgentView) EffectiveStatus() string {
	if v.Status == decisionPending && v.Lapsed {
		return decisionExpired
	}
	return v.Status
}

// Live 表示它还在等用户（pending 且没过期）。
func (v AgentView) Live() bool { return v.Status == decisionPending && !v.Lapsed }

// ActiveParticipants 是还没撤回的发问方数。
func (v AgentView) ActiveParticipants() int {
	n := 0
	for _, p := range v.Participants {
		if p.WithdrawnAt == nil {
			n++
		}
	}
	return n
}

// pendingKey 与迁移 0155 里 pending_key 生成列的表达式逐字节一致：
// SHA2(CONCAT_WS(0x1F, machine_id, port, IF(task=”, ”, CONCAT('t', 0x1F, task, 0x1F, path))), 256)。
// 普通请求 =（机器, 端口）；委托请求 =（机器, 端口, 任务, 规范化路径）。title / note 不参与身份。
func viewPendingKey(machineID string, port int, delegateTaskID, path string) string {
	third := ""
	if delegateTaskID != "" {
		third = "t\x1f" + delegateTaskID + "\x1f" + path
	}
	sum := sha256.Sum256([]byte(machineID + "\x1f" + strconv.Itoa(port) + "\x1f" + third))
	return hex.EncodeToString(sum[:])
}

// ViewCreate 是一次创建请求（ask_to_show 的 relay 侧）。
type ViewCreate struct {
	Owner          string
	MachineID      string
	Port           int
	Path           string
	Title          string
	Note           string
	ReviewFocus    *wire.ReviewFocus
	Agent          string
	Asker          ViewParticipant
	DelegateTaskID string
	DelegateAppID  string
}

// 创建结果。
const (
	// viewCreated：新建了一条。
	viewCreated = "created"
	// viewMerged：业务键相同，合并进了已有的那一条（内容变没变看 ContentChanged）。
	viewMerged = "merged"
	// viewRetryLater：已有的那一条过了期、但正被打开，不能终结也不能合并。
	viewRetryLater = "retry_later"
)

// ViewCreateResult 是创建 / 合并的结果。
type ViewCreateResult struct {
	Kind string
	View AgentView
	// ContentChanged：合并时 title / note / path / agent 有没有变（决定对智能体报 merged_request 还是 duplicate）。
	ContentChanged bool
	// Expired：冲突协议里顺手落成 expired 的旧行（调用方要广播 decision.updated）。
	Expired []AgentView
}

// 打开占位的结果。
const (
	occupyOK    = "ok"
	occupyBusy  = "busy"
	occupyFinal = "final"
	occupyGone  = "gone"
)

// ViewOccupy 是占位 CAS 加冻结快照的结果。
type ViewOccupy struct {
	State string
	// View：ok 时是占位后读到的冻结快照（签票的唯一依据）；final / busy 时是重读的当前值。
	View AgentView
	// Consistent：快照的 revision 等于占位时冻结的 open_revision。false = 合并刚好插在两条语句之间，
	// 调用方按失败分支释放占位、重做。
	Consistent bool
}

// 撤回 / 不用看了 的结果。
const (
	viewOpSkipped              = "skipped"
	viewOpWithdrawn            = "withdrawn"
	viewOpWithdrawnParticipant = "withdrawn_participant"
	viewOpNotAsker             = "not_asker"
	viewOpFinal                = "final"
	viewOpBusyOpening          = "busy_opening"
	viewOpNotFound             = "not_found"
)

// ViewOpResult 是 Skip / Withdraw 的结果。
type ViewOpResult struct {
	Kind string
	View AgentView
	// Remaining：参与者级撤回之后还没撤回的发问方数。
	Remaining int
}

// 查询状态过滤。
const (
	viewFilterPending = "pending" // 仍在等且没过期
	viewFilterEnded   = "ended"   // 已结束：非 pending，或 pending 但已过期
	viewFilterAll     = "all"
)

var errViewInvalid = errors.New("agent view record invalid")

// AgentViewStore 是待看记录的持久边界。所有时间判断以数据库时钟为准。
type AgentViewStore interface {
	// ProbePending is internal maintenance; no account-facing route exposes it.
	ProbePending(ctx context.Context) ([]AgentView, error)
	EndUnavailable(ctx context.Context, owner, id string, revision uint32) (AgentView, bool, error)
	// CreateOrMerge 新建一条；业务键撞上已有 pending 时走冲突协议（行锁内按库时钟核验期限）。
	CreateOrMerge(ctx context.Context, in ViewCreate) (ViewCreateResult, error)
	Get(ctx context.Context, owner, id string) (AgentView, bool, error)
	// List 按创建时间倒序；filter 见 viewFilter*。
	List(ctx context.Context, owner, filter string, limit int) ([]AgentView, error)
	// Skip 用户本人「不用看了」：pending → withdrawn / user / via。
	Skip(ctx context.Context, owner, id, via string) (ViewOpResult, error)
	// Withdraw 参与者级撤回；最后一个未撤回的参与者撤回时整条变 withdrawn / asker / mcp。
	Withdraw(ctx context.Context, owner, id string, who ViewParticipant) (ViewOpResult, error)
	// Occupy 打开服务的占位 CAS，并立刻读冻结快照。
	Occupy(ctx context.Context, owner, id, attempt string) (ViewOccupy, error)
	// ReleaseAttempt 只释放自己的占位（令牌相同才动）。
	ReleaseAttempt(ctx context.Context, id, attempt string) error
	// Settle 落定 CAS：占位仍有效、期限未到、内容版本没变，才把 pending 落成 answered(opened)。
	Settle(ctx context.Context, id, attempt, by, via, idem, tunnel string) (bool, error)
	// MarkSurfaced 首次展示：单条 CAS，状态校验与首写同条件；changed=false 表示没写（已展示过或已结算）。
	MarkSurfaced(ctx context.Context, owner, id string) (AgentView, bool, error)
	// ExpireDue 把到期的 pending 落成 expired（跳过有有效占位的行）；返回实际落定的行与剩余积压数。
	ExpireDue(ctx context.Context, limit int) (expired []AgentView, backlog int, err error)
}

// ── 内存实现（单测与未接库的开发环境；语义与 MySQL 实现一致）─────────────────────────────

type memAgentViewStore struct {
	mu      sync.Mutex
	rows    map[string]*AgentView
	now     func() time.Time
	newID   func() string
	pending map[string]string // owner|pendingKey → id
	// afterOccupy 是测试接缝：占位 CAS 已成功、冻结快照还没读的那一刻（模拟合并插在两条语句之间）。
	afterOccupy func()
}

func newMemAgentViewStore() *memAgentViewStore {
	return &memAgentViewStore{
		rows: map[string]*AgentView{}, pending: map[string]string{},
		now: func() time.Time { return time.Now().UTC() }, newID: newViewID,
	}
}

func (s *memAgentViewStore) clock() time.Time { return s.now().UTC() }

func cloneView(v *AgentView, now time.Time) AgentView {
	out := *v
	out.Participants = append([]ViewParticipant(nil), v.Participants...)
	out.Lapsed = v.Status == decisionPending && !v.ExpiresAt.After(now)
	out.Occupied = v.OpenAttempt != "" && v.OpenAttemptTill != nil && !v.OpenAttemptTill.Before(now)
	return out
}

func (s *memAgentViewStore) pendingIndexKey(v *AgentView) string {
	return v.Owner + "|" + viewPendingKey(v.MachineID, v.Port, v.DelegateTaskID, v.Path)
}

func (s *memAgentViewStore) CreateOrMerge(_ context.Context, in ViewCreate) (ViewCreateResult, error) {
	if in.Owner == "" || in.MachineID == "" || in.Port <= 0 {
		return ViewCreateResult{}, errViewInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res := ViewCreateResult{}
	for try := 0; try < 3; try++ {
		now := s.clock()
		key := in.Owner + "|" + viewPendingKey(in.MachineID, in.Port, in.DelegateTaskID, canonicalViewPath(in))
		id, exists := s.pending[key]
		if !exists {
			v := &AgentView{
				ID: s.newID(), Owner: in.Owner, MachineID: in.MachineID, Port: in.Port, Path: in.Path,
				Title: in.Title, Note: in.Note, ReviewFocus: in.ReviewFocus, Agent: in.Agent,
				SessionID: in.Asker.SessionID, AskerCredential: in.Asker.Credential,
				DelegateTaskID: in.DelegateTaskID, DelegateAppID: in.DelegateAppID,
				Status: decisionPending, Revision: 1, CreatedAt: now, ExpiresAt: now.Add(viewTTL),
			}
			if in.Asker.key() != "" {
				p := in.Asker
				p.FirstAt = now
				v.Participants = []ViewParticipant{p}
			}
			s.rows[v.ID] = v
			s.pending[s.pendingIndexKey(v)] = v.ID
			res.Kind, res.View = viewCreated, cloneView(v, now)
			return res, nil
		}
		v := s.rows[id]
		if v.ExpiresAt.After(now) {
			res.ContentChanged = mergeViewContent(v, in, now)
			res.Kind, res.View = viewMerged, cloneView(v, now)
			return res, nil
		}
		if !(v.OpenAttempt != "" && v.OpenAttemptTill != nil && !v.OpenAttemptTill.Before(now)) {
			v.Status, v.ResolvedBy, v.ResolvedVia, v.ResolvedAt = decisionExpired, decisionByRelay, viewViaDeadline, &now
			delete(s.pending, key)
			res.Expired = append(res.Expired, cloneView(v, now))
			continue
		}
		res.Kind, res.View = viewRetryLater, cloneView(v, now)
		return res, nil
	}
	res.Kind = viewRetryLater
	return res, nil
}

// canonicalViewPath：委托请求的业务键含路径，普通请求不含（但 viewPendingKey 对空任务忽略路径参数）。
func canonicalViewPath(in ViewCreate) string { return in.Path }

// mergeViewContent 把一次再请求的内容并进已有的那一条：更新 title / note / path / agent，revision+1，
// 发问方追加进参与者（已撤回的重新加入）。返回内容有没有变。期限不顺延。
func mergeViewContent(v *AgentView, in ViewCreate, now time.Time) bool {
	changed := v.Title != in.Title || v.Note != in.Note || v.Path != in.Path || v.Agent != in.Agent || !sameReviewFocus(v.ReviewFocus, in.ReviewFocus)
	v.Title, v.Note, v.Path, v.Agent, v.ReviewFocus = in.Title, in.Note, in.Path, in.Agent, in.ReviewFocus
	v.Revision++
	if k := in.Asker.key(); k != "" {
		found := false
		for i := range v.Participants {
			if v.Participants[i].key() == k {
				v.Participants[i].WithdrawnAt = nil
				found = true
			}
		}
		if !found {
			p := in.Asker
			p.FirstAt, p.WithdrawnAt = now, nil
			v.Participants = append(v.Participants, p)
		}
	}
	return changed
}

func (s *memAgentViewStore) Get(_ context.Context, owner, id string) (AgentView, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[id]
	if !ok || v.Owner != owner {
		return AgentView{}, false, nil
	}
	return cloneView(v, s.clock()), true, nil
}

func (s *memAgentViewStore) ProbePending(_ context.Context) ([]AgentView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	out := []AgentView{}
	for _, v := range s.rows {
		if v.Status == decisionPending && now.Before(v.ExpiresAt) {
			out = append(out, cloneView(v, now))
		}
	}
	return out, nil
}

func (s *memAgentViewStore) EndUnavailable(_ context.Context, owner, id string, revision uint32) (AgentView, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[id]
	if !ok || v.Owner != owner {
		return AgentView{}, false, nil
	}
	now := s.clock()
	c := cloneView(v, now)
	if v.Revision != revision || c.Occupied || (v.Status != decisionPending && v.Status != decisionAnswered) {
		return c, false, nil
	}
	s.finish(v, decisionWithdrawn, decisionByRelay, "port_closed", now)
	return cloneView(v, now), true, nil
}

func (s *memAgentViewStore) List(_ context.Context, owner, filter string, limit int) ([]AgentView, error) {
	limit = normalizeDecisionLimit(limit)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	out := []AgentView{}
	for _, v := range s.rows {
		if v.Owner != owner {
			continue
		}
		c := cloneView(v, now)
		switch filter {
		case viewFilterPending:
			if !c.Live() {
				continue
			}
		case viewFilterEnded:
			if c.Live() {
				continue
			}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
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

func (s *memAgentViewStore) finish(v *AgentView, status, by, via string, now time.Time) {
	v.Status, v.ResolvedBy, v.ResolvedVia, v.ResolvedAt = status, by, via, &now
	delete(s.pending, s.pendingIndexKey(v))
}

func (s *memAgentViewStore) Skip(_ context.Context, owner, id, via string) (ViewOpResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[id]
	if !ok || v.Owner != owner {
		return ViewOpResult{Kind: viewOpNotFound}, nil
	}
	now := s.clock()
	c := cloneView(v, now)
	if !c.Live() {
		return ViewOpResult{Kind: viewOpFinal, View: c}, nil
	}
	if c.Occupied {
		return ViewOpResult{Kind: viewOpBusyOpening, View: c}, nil
	}
	s.finish(v, decisionWithdrawn, decisionByUser, via, now)
	return ViewOpResult{Kind: viewOpSkipped, View: cloneView(v, now)}, nil
}

func (s *memAgentViewStore) Withdraw(_ context.Context, owner, id string, who ViewParticipant) (ViewOpResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[id]
	if !ok || v.Owner != owner {
		return ViewOpResult{Kind: viewOpNotFound}, nil
	}
	now := s.clock()
	c := cloneView(v, now)
	if !c.Live() {
		return ViewOpResult{Kind: viewOpFinal, View: c}, nil
	}
	if c.Occupied {
		return ViewOpResult{Kind: viewOpBusyOpening, View: c}, nil
	}
	k := who.key()
	idx := -1
	for i := range v.Participants {
		if k != "" && v.Participants[i].key() == k {
			idx = i
		}
	}
	if idx < 0 {
		return ViewOpResult{Kind: viewOpNotAsker, View: c}, nil
	}
	if v.Participants[idx].WithdrawnAt == nil {
		t := now
		v.Participants[idx].WithdrawnAt = &t
	}
	c = cloneView(v, now)
	if c.ActiveParticipants() == 0 {
		s.finish(v, decisionWithdrawn, decisionByAsker, viewViaMCP, now)
		return ViewOpResult{Kind: viewOpWithdrawn, View: cloneView(v, now)}, nil
	}
	return ViewOpResult{Kind: viewOpWithdrawnParticipant, View: c, Remaining: c.ActiveParticipants()}, nil
}

func (s *memAgentViewStore) Occupy(_ context.Context, owner, id, attempt string) (ViewOccupy, error) {
	s.mu.Lock()
	v, ok := s.rows[id]
	if !ok || v.Owner != owner {
		s.mu.Unlock()
		return ViewOccupy{State: occupyGone}, nil
	}
	now := s.clock()
	c := cloneView(v, now)
	if !c.Live() {
		s.mu.Unlock()
		return ViewOccupy{State: occupyFinal, View: c}, nil
	}
	if c.Occupied {
		s.mu.Unlock()
		return ViewOccupy{State: occupyBusy, View: c}, nil
	}
	till := now.Add(viewOpenLease)
	rev := v.Revision
	v.OpenAttempt, v.OpenAttemptTill, v.OpenRevision = attempt, &till, &rev
	hook := s.afterOccupy
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := cloneView(v, s.clock())
	return ViewOccupy{State: occupyOK, View: snap, Consistent: v.OpenRevision != nil && *v.OpenRevision == v.Revision && v.OpenAttempt == attempt}, nil
}

func (s *memAgentViewStore) ReleaseAttempt(_ context.Context, id, attempt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.rows[id]; ok && v.OpenAttempt == attempt && attempt != "" {
		v.OpenAttempt, v.OpenAttemptTill, v.OpenRevision = "", nil, nil
	}
	return nil
}

func (s *memAgentViewStore) Settle(_ context.Context, id, attempt, by, via, idem, tunnel string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[id]
	now := s.clock()
	if !ok || v.Status != decisionPending || attempt == "" || v.OpenAttempt != attempt ||
		v.OpenAttemptTill == nil || !v.OpenAttemptTill.After(now) || !v.ExpiresAt.After(now) ||
		v.OpenRevision == nil || *v.OpenRevision != v.Revision {
		return false, nil
	}
	s.finish(v, decisionAnswered, by, via, now)
	v.OpenedIdem, v.OpenedTunnel = idem, tunnel
	v.OpenAttempt, v.OpenAttemptTill, v.OpenRevision = "", nil, nil
	return true, nil
}

func (s *memAgentViewStore) MarkSurfaced(_ context.Context, owner, id string) (AgentView, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[id]
	if !ok || v.Owner != owner {
		return AgentView{}, false, nil
	}
	now := s.clock()
	if v.Status != decisionPending || v.SurfacedAt != nil {
		return cloneView(v, now), false, nil
	}
	v.SurfacedAt = &now
	return cloneView(v, now), true, nil
}

func (s *memAgentViewStore) ExpireDue(_ context.Context, limit int) ([]AgentView, int, error) {
	if limit <= 0 {
		limit = 200
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	var due []*AgentView
	for _, v := range s.rows {
		if v.Status == decisionPending && !v.ExpiresAt.After(now) {
			due = append(due, v)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].ExpiresAt.Before(due[j].ExpiresAt) })
	var expired []AgentView
	skipped := 0
	for _, v := range due {
		if len(expired) >= limit {
			break
		}
		if v.OpenAttempt != "" && v.OpenAttemptTill != nil && !v.OpenAttemptTill.Before(now) {
			skipped++
			continue
		}
		s.finish(v, decisionExpired, decisionByRelay, viewViaDeadline, now)
		expired = append(expired, cloneView(v, now))
	}
	backlog := len(due) - len(expired)
	_ = skipped
	return expired, backlog, nil
}
