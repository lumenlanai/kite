package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// 智能体推进与用户决策的两份持久状态。
//
//   - AgentDecision：智能体问用户的一件事（request_review 发起）。发起即落库，一直挂在用户的
//     待决队列里，直到用户答复、发问方或用户本人撤回、或到了发问时给的期限。结束态只能从 pending
//     迁出一次（CAS），只认第一个答复。
//   - AgentEvent：可被 wait_events 长轮询的事件。账号内单调游标、与事件同事务分配，读方按
//     cursor>since 取永远是无空洞前缀（与通知推送流、委托事件推送流同一做法）。
//
// 两者都是 relay 权威：daemon / 智能体自报的身份一律不作数，由调用方按认证连接填好再落库。

// 待决项状态。expired / withdrawn 都**不是拒绝**——拒绝是用户的一种答复，落在 answered。
const (
	decisionPending   = ext.DecisionPending
	decisionAnswered  = ext.DecisionAnswered
	decisionExpired   = ext.DecisionExpired
	decisionWithdrawn = ext.DecisionWithdrawn
)

// 待决项由谁结束（resolved_by）。
const (
	decisionByUser  = ext.DecisionByUser // 用户本人（网页 / 手机）
	decisionByAsker = "asker"            // 发问方撤回
	decisionByRelay = "relay"            // 到期、或老 daemon 等待窗到点撤销
	decisionByHost  = "host"             // 另一个会话（此刻的主持）撤回前任发起的申请：不是发问的那个会话自己
)

// selfWithdrawn 报告这条待决项是不是发问方自己撤下的：事实在撤下那一刻记进 resolved_by（asker），
// 读时不推断。自己撤下的不再回送「已被撤下」、也不为它唤醒 wait_events；到期（relay）、
// 用户撤下（user）、别的会话撤下（host）照常提醒。
func (d AgentDecision) selfWithdrawn() bool {
	return d.Status == decisionWithdrawn && d.ResolvedBy == decisionByAsker
}

// withdrawnByView 是给界面与工具返回的「谁撤的」：host 对外仍是发问方一侧（asker），不扩出新取值。
func withdrawnByView(by string) string {
	if by == decisionByHost {
		return decisionByAsker
	}
	return by
}

// AgentDecision 是一条待决项。
type AgentDecision ext.AgentDecision

func (d AgentDecision) pending() bool { return d.Status == decisionPending }

// AgentDecisionStore 是待决项的持久边界。
type AgentDecisionStore interface {
	DossierExpandDecisions(ctx context.Context, owner, taskID string) ([]AgentDecision, error)
	// CreateDecision 幂等落一条 pending；同 id 已存在时返回已有那条、created=false。
	CreateDecision(ctx context.Context, d AgentDecision) (AgentDecision, bool, error)
	UpdatePending(ctx context.Context, owner, id, body string, options []string) (bool, error)
	// UpdatePendingIf 只在仍待答且内容仍是 oldBody 时改写。
	UpdatePendingIf(ctx context.Context, owner, id, oldBody, body string, options []string) (bool, error)
	// SettleClaim 把占着 claim 的已答卡写成结局；reopen 时改回待答。claimedAt 是读回的那一轮占位时刻：
	// false 表示那一轮占位已经不在（已结，或又被占了一轮）。
	SettleClaim(ctx context.Context, owner, id, claim string, claimedAt time.Time, answer string, reopen bool) (bool, error)
	// StaleClaims 按编号顺序分批列出占位时刻不晚于 before 的卡，afterID 之后起。
	StaleClaims(ctx context.Context, claim string, before time.Time, afterID string, limit int) ([]AgentDecision, error)
	GetDecision(ctx context.Context, owner, id string) (AgentDecision, bool, error)
	// ListDecisions 按创建时间倒序；pendingOnly 只列仍在等的。
	ListDecisions(ctx context.Context, owner string, pendingOnly bool, limit int) ([]AgentDecision, error)
	// ListDecisionsHidingRunCards 同 ListDecisions，但不含运行确认卡；keepPending 时仍含还在等的那些。
	ListDecisionsHidingRunCards(ctx context.Context, owner string, pendingOnly, keepPending bool, limit int) ([]AgentDecision, error)
	// ListPendingDecisions 列出所有账号仍在等的待决项（relay 启动时恢复内存索引用）。
	ListPendingDecisions(ctx context.Context, limit int) ([]AgentDecision, error)
	// ResolveDecision 只在 pending 时迁到结束态；changed=false 表示它已经结束了（返回结束后的那份）。
	ResolveDecision(ctx context.Context, owner, id, status, answer, by, via string, at time.Time) (AgentDecision, bool, error)
	// MarkDecisionDelivered 记下已结束的待决项在发问会话里送到了哪儿（只记第一次）。
	MarkDecisionDelivered(ctx context.Context, owner, id, via string, at time.Time) error
	// DueDecisions 列出到期仍在等的待决项（过期清扫用）。运行确认卡不在内，由引擎连同运行一起到期。
	DueDecisions(ctx context.Context, now time.Time, limit int) ([]AgentDecision, error)
	// ListTaskDecisions 列出发问会话属于某条行动的待决项（任何状态，最新的在前；牵线 J2：主持换人后答复要跟着走）。
	ListTaskDecisions(ctx context.Context, owner, taskID string, limit int) ([]AgentDecision, error)
	// ListRedeliverableDecisions 只拣这条行动里此刻该补送的答复：已有结果、还没送到、没被记成不再送、
	// 不是发问方自己撤下的、也不是远程凭据发问的，且 delivery_next_at 为空或已到期。
	ListRedeliverableDecisions(ctx context.Context, owner, taskID string, now time.Time, limit int) ([]AgentDecision, error)
	// ListUndeliverableDecisions 列出被记成「不再送了」、没送到、且符合 f 的答复（电脑升级后续送、提问结束后放回补送用）；
	// 过滤全部在查询里做。
	ListUndeliverableDecisions(ctx context.Context, owner string, f undeliverableFilter, limit int) ([]AgentDecision, error)
	// NoteDecisionDeliveryAttempt 记一次补送失败（CAS）：只在它还没送到、没记终态、且 delivery_attempts 仍等于 expectedAttempts
	// 时落库；applied=false 表示条件不符，什么都没写。st.Undeliverable 非法时返回 errAgentLoopInvalid。
	NoteDecisionDeliveryAttempt(ctx context.Context, owner, id string, expectedAttempts int, st decisionDeliveryState) (bool, error)
	// RearmUndeliverableDecision 把终态为 reason 的答复清回去（次数归零、记下的电脑和失败简码清空），让它重新参与补送；
	// 返回是否真的清了。没送到、且终态仍是 reason 才会清。
	RearmUndeliverableDecision(ctx context.Context, owner, id, reason string) (bool, error)
}

// undeliverableFilter 是 ListUndeliverableDecisions 的条件；Reason 必填，其余为空表示不限。
type undeliverableFilter struct {
	Reason    string
	MachineID string // 记成「需更新」时被拒收的电脑
	TaskID    string
	LastError string
}

func (f undeliverableFilter) matches(d AgentDecision) bool {
	return d.Undeliverable == f.Reason && d.DeliveredVia == "" &&
		(f.MachineID == "" || d.DeliveryMachineID == f.MachineID) &&
		(f.TaskID == "" || d.TaskID == f.TaskID) &&
		(f.LastError == "" || d.DeliveryLastError == f.LastError)
}

var errAgentLoopInvalid = ext.ErrAgentLoopInvalid

func validDecisionStatus(status string) bool {
	switch status {
	case decisionAnswered, decisionExpired, decisionWithdrawn:
		return true
	}
	return false
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

type memAgentDecisionStore struct {
	mu   sync.RWMutex
	rows map[string]AgentDecision
}

func newMemAgentDecisionStore() *memAgentDecisionStore {
	return &memAgentDecisionStore{rows: make(map[string]AgentDecision)}
}

func cloneDecision(d AgentDecision) AgentDecision {
	d.Options = append([]string(nil), d.Options...)
	if d.Brief != nil {
		brief := *d.Brief
		brief.Points = slices.Clone(brief.Points)
		for i := range brief.Points {
			brief.Points[i].Basis = slices.Clone(brief.Points[i].Basis)
		}
		d.Brief = &brief
	}
	return d
}

func (s *memAgentDecisionStore) CreateDecision(_ context.Context, d AgentDecision) (AgentDecision, bool, error) {
	if d.ID == "" || d.Owner == "" || strings.TrimSpace(d.Question) == "" {
		return AgentDecision{}, false, errAgentLoopInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.rows[d.ID]; ok {
		return cloneDecision(existing), false, nil
	}
	d.Status = decisionPending
	d.CreatedAt = d.CreatedAt.UTC()
	s.rows[d.ID] = cloneDecision(d)
	return cloneDecision(d), true, nil
}

func (s *memAgentDecisionStore) GetDecision(_ context.Context, owner, id string) (AgentDecision, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.rows[id]
	if !ok || d.Owner != owner {
		return AgentDecision{}, false, nil
	}
	return cloneDecision(d), true, nil
}

func (s *memAgentDecisionStore) UpdatePending(_ context.Context, owner, id, body string, options []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, found := s.rows[id]
	if !found || d.Owner != owner || !d.pending() {
		return false, nil
	}
	d.Context, d.Options = body, append([]string(nil), options...)
	s.rows[id] = d
	return true, nil
}

func (s *memAgentDecisionStore) UpdatePendingIf(_ context.Context, owner, id, oldBody, body string, options []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, found := s.rows[id]
	if !found || d.Owner != owner || !d.pending() || d.Context != oldBody {
		return false, nil
	}
	d.Context, d.Options = body, append([]string(nil), options...)
	s.rows[id] = d
	return true, nil
}

func (s *memAgentDecisionStore) StaleClaims(_ context.Context, claim string, before time.Time, afterID string, limit int) ([]AgentDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []AgentDecision
	for id, d := range s.rows {
		if id > afterID && d.Status == decisionAnswered && d.Answer == claim && d.ResolvedAt != nil && !d.ResolvedAt.After(before) {
			out = append(out, cloneDecision(d))
		}
	}
	slices.SortFunc(out, func(a, b AgentDecision) int { return strings.Compare(a.ID, b.ID) })
	return out[:min(limit, len(out))], nil
}

func (s *memAgentDecisionStore) SettleClaim(_ context.Context, owner, id, claim string, claimedAt time.Time, answer string, reopen bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, found := s.rows[id]
	if !found || d.Owner != owner || d.Answer != claim || d.ResolvedAt == nil || !d.ResolvedAt.Equal(claimedAt) {
		return false, nil
	}
	d.Answer = answer
	if reopen {
		d.Status, d.Answer, d.ResolvedBy, d.ResolvedVia, d.ResolvedAt = decisionPending, "", "", "", nil
	}
	s.rows[id] = d
	return true, nil
}

func (s *memAgentDecisionStore) ListDecisions(_ context.Context, owner string, pendingOnly bool, limit int) ([]AgentDecision, error) {
	return s.listWhere(owner, pendingOnly, limit, func(AgentDecision) bool { return true })
}

func (s *memAgentDecisionStore) ListDecisionsHidingRunCards(_ context.Context, owner string, pendingOnly, keepPending bool, limit int) ([]AgentDecision, error) {
	return s.listWhere(owner, pendingOnly, limit, func(d AgentDecision) bool {
		return !isFlowRunRef(d.ID) || keepPending && d.pending()
	})
}

func (s *memAgentDecisionStore) listWhere(owner string, pendingOnly bool, limit int, keep func(AgentDecision) bool) ([]AgentDecision, error) {
	limit = normalizeDecisionLimit(limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentDecision{}
	for _, d := range s.rows {
		if d.Owner != owner || (pendingOnly && !d.pending()) || !keep(d) {
			continue
		}
		out = append(out, cloneDecision(d))
	}
	sortDecisionsNewestFirst(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentDecisionStore) ListPendingDecisions(_ context.Context, limit int) ([]AgentDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentDecision{}
	for _, d := range s.rows {
		if d.pending() {
			out = append(out, cloneDecision(d))
		}
	}
	sortDecisionsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentDecisionStore) ResolveDecision(_ context.Context, owner, id, status, answer, by, via string, at time.Time) (AgentDecision, bool, error) {
	if !validDecisionStatus(status) {
		return AgentDecision{}, false, errAgentLoopInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[id]
	if !ok || d.Owner != owner {
		return AgentDecision{}, false, sql.ErrNoRows
	}
	if !d.pending() || (status == decisionAnswered && d.ExpiresAt != nil && !at.Before(*d.ExpiresAt)) {
		return cloneDecision(d), false, nil
	}
	at = at.UTC()
	d.Status, d.Answer, d.ResolvedBy, d.ResolvedVia, d.ResolvedAt = status, answer, by, via, &at
	s.rows[id] = d
	return cloneDecision(d), true, nil
}

func (s *memAgentDecisionStore) MarkDecisionDelivered(_ context.Context, owner, id, via string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[id]
	if !ok || d.Owner != owner || d.DeliveredVia != "" {
		return nil
	}
	at = at.UTC()
	d.DeliveredVia, d.DeliveredAt = via, &at
	d.Undeliverable, d.DeliveryNextAt = "", nil // 实际送到了就不再是「不再送了」
	s.rows[id] = d
	return nil
}

func (s *memAgentDecisionStore) DueDecisions(_ context.Context, now time.Time, limit int) ([]AgentDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentDecision{}
	for _, d := range s.rows {
		if d.pending() && !isFlowRunRef(d.ID) && d.ExpiresAt != nil && !d.ExpiresAt.After(now) {
			out = append(out, cloneDecision(d))
		}
	}
	sortDecisionsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentDecisionStore) DossierExpandDecisions(_ context.Context, owner, taskID string) ([]AgentDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []AgentDecision
	for _, d := range s.rows {
		if d.Owner == owner && d.TaskID == taskID && strings.HasPrefix(d.ID, dossierExpandPrefix) {
			out = append(out, cloneDecision(d))
		}
	}
	return out, nil
}

func (s *memAgentDecisionStore) ListTaskDecisions(_ context.Context, owner, taskID string, limit int) ([]AgentDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentDecision{}
	for _, d := range s.rows {
		if d.Owner == owner && d.TaskID == taskID {
			out = append(out, cloneDecision(d))
		}
	}
	sortDecisionsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentDecisionStore) ListRedeliverableDecisions(_ context.Context, owner, taskID string, now time.Time, limit int) ([]AgentDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentDecision{}
	for _, d := range s.rows {
		if d.Owner != owner || d.TaskID != taskID || d.pending() || d.DeliveredVia != "" || d.Undeliverable != "" ||
			d.AskerCredential != "" || d.selfWithdrawn() || d.DeliveryNextAt != nil && d.DeliveryNextAt.After(now) {
			continue
		}
		out = append(out, cloneDecision(d))
	}
	sortDecisionsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentDecisionStore) ListUndeliverableDecisions(_ context.Context, owner string, f undeliverableFilter, limit int) ([]AgentDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentDecision{}
	for _, d := range s.rows {
		if d.Owner == owner && f.matches(d) {
			out = append(out, cloneDecision(d))
		}
	}
	sortDecisionsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memAgentDecisionStore) NoteDecisionDeliveryAttempt(_ context.Context, owner, id string, expectedAttempts int, st decisionDeliveryState) (bool, error) {
	if !st.valid() {
		return false, errAgentLoopInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[id]
	if !ok || d.Owner != owner || d.DeliveredVia != "" || d.Undeliverable != "" || d.DeliveryAttempts != expectedAttempts {
		return false, nil
	}
	d.DeliveryAttempts, d.Undeliverable = st.Attempts, st.Undeliverable
	d.DeliveryMachineID, d.DeliveryLastError = st.MachineID, st.LastError
	d.DeliveryNextAt = nil
	if st.NextAt != nil {
		t := st.NextAt.UTC().Truncate(time.Millisecond)
		d.DeliveryNextAt = &t
	}
	s.rows[id] = d
	return true, nil
}

func (s *memAgentDecisionStore) RearmUndeliverableDecision(_ context.Context, owner, id, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[id]
	if !ok || d.Owner != owner || reason == "" || d.Undeliverable != reason || d.DeliveredVia != "" {
		return false, nil
	}
	d.Undeliverable, d.DeliveryAttempts, d.DeliveryNextAt = "", 0, nil
	d.DeliveryMachineID, d.DeliveryLastError = "", ""
	s.rows[id] = d
	return true, nil
}

func sortDecisionsNewestFirst(out []AgentDecision) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
}

func normalizeDecisionLimit(limit int) int {
	if limit <= 0 || limit > 200 {
		return 200
	}
	return limit
}

// ── MySQL 实现 ──────────────────────────────────────────────────────────────

type mysqlAgentDecisionStore struct{ pg *MySQLStore }

func NewMysqlAgentDecisionStore(pg *MySQLStore) AgentDecisionStore {
	return &mysqlAgentDecisionStore{pg: pg}
}

const agentDecisionColumns = `id, owner, machine_id, session_id, asker_credential, asker_name, question, context_text,
	options_json, persistent, status, answer, resolved_by, resolved_via, created_at, expires_at, resolved_at,
	delivered_via, delivered_at, task_id, intake_id, delivery_attempts, delivery_next_at, undeliverable,
	delivery_machine_id, delivery_last_error, brief_json`

func scanAgentDecision(row rowScanner) (AgentDecision, error) {
	var (
		d                                AgentDecision
		ctxText, answer                  sql.NullString
		options, brief                   []byte
		expires, resolved, deliveredTime sql.NullTime
		nextAt                           sql.NullTime
	)
	if err := row.Scan(&d.ID, &d.Owner, &d.MachineID, &d.SessionID, &d.AskerCredential, &d.AskerName,
		&d.Question, &ctxText, &options, &d.Persistent, &d.Status, &answer, &d.ResolvedBy, &d.ResolvedVia,
		&d.CreatedAt, &expires, &resolved, &d.DeliveredVia, &deliveredTime, &d.TaskID, &d.IntakeID,
		&d.DeliveryAttempts, &nextAt, &d.Undeliverable, &d.DeliveryMachineID, &d.DeliveryLastError, &brief); err != nil {
		return AgentDecision{}, err
	}
	d.Context, d.Answer = ctxText.String, answer.String
	if len(options) > 0 {
		_ = json.Unmarshal(options, &d.Options)
	}
	if len(brief) > 0 {
		if err := json.Unmarshal(brief, &d.Brief); err != nil {
			return AgentDecision{}, err
		}
	}
	d.CreatedAt = d.CreatedAt.UTC()
	if expires.Valid {
		t := expires.Time.UTC()
		d.ExpiresAt = &t
	}
	if resolved.Valid {
		t := resolved.Time.UTC()
		d.ResolvedAt = &t
	}
	if deliveredTime.Valid {
		t := deliveredTime.Time.UTC()
		d.DeliveredAt = &t
	}
	if nextAt.Valid {
		t := nextAt.Time.UTC()
		d.DeliveryNextAt = &t
	}
	return d, nil
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

func (s *mysqlAgentDecisionStore) CreateDecision(ctx context.Context, d AgentDecision) (AgentDecision, bool, error) {
	err := insertAgentDecision(ctx, s.pg.db, d)
	if err != nil && !actionRuntimeDuplicate(err) {
		return AgentDecision{}, false, err
	}
	created := err == nil
	row := s.pg.db.QueryRowContext(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions WHERE id=?`, d.ID)
	got, scanErr := scanAgentDecision(row)
	if scanErr != nil {
		return AgentDecision{}, false, scanErr
	}
	if got.Owner != d.Owner {
		// 同 id 已被别的账号占用：不回别人的那条。
		return AgentDecision{}, false, errAgentLoopInvalid
	}
	return got, created, nil
}

func insertAgentDecision(ctx context.Context, store sqlExecer, d AgentDecision) error {
	if d.ID == "" || d.Owner == "" || strings.TrimSpace(d.Question) == "" || len(d.ID) > 160 {
		return errAgentLoopInvalid
	}
	var options any
	if len(d.Options) > 0 {
		encoded, _ := json.Marshal(d.Options)
		options = encoded
	}
	var ctxText any
	if d.Context != "" {
		ctxText = d.Context
	}
	var brief any
	if d.Brief != nil {
		encoded, err := json.Marshal(d.Brief)
		if err != nil {
			return err
		}
		brief = encoded
	}
	_, err := store.ExecContext(ctx, `INSERT INTO agent_decisions
		(id, owner, machine_id, session_id, asker_credential, asker_name, question, context_text, options_json,
		 persistent, status, created_at, expires_at, task_id, intake_id, brief_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.Owner, d.MachineID, d.SessionID, d.AskerCredential, d.AskerName, d.Question, ctxText, options,
		d.Persistent, decisionPending, d.CreatedAt.UTC(), nullableTime(d.ExpiresAt), d.TaskID, d.IntakeID, brief)
	return err
}

func (s *mysqlAgentDecisionStore) GetDecision(ctx context.Context, owner, id string) (AgentDecision, bool, error) {
	row := s.pg.db.QueryRowContext(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions WHERE id=? AND owner=?`, id, owner)
	d, err := scanAgentDecision(row)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentDecision{}, false, nil
	}
	if err != nil {
		return AgentDecision{}, false, err
	}
	return d, true, nil
}

func (s *mysqlAgentDecisionStore) UpdatePending(ctx context.Context, owner, id, body string, options []string) (bool, error) {
	encoded, err := json.Marshal(options)
	if err != nil {
		return false, err
	}
	result, err := s.pg.db.ExecContext(ctx, `UPDATE agent_decisions SET context_text=?,options_json=? WHERE owner=? AND id=? AND status=?`,
		body, encoded, owner, id, decisionPending)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *mysqlAgentDecisionStore) UpdatePendingIf(ctx context.Context, owner, id, oldBody, body string, options []string) (bool, error) {
	encoded, err := json.Marshal(options)
	if err != nil {
		return false, err
	}
	// 按字节比：列的排序规则不区分大小写与尾部空格。
	result, err := s.pg.db.ExecContext(ctx, `UPDATE agent_decisions SET context_text=?,options_json=? WHERE owner=? AND id=? AND status=? AND BINARY context_text=BINARY ?`,
		body, encoded, owner, id, decisionPending, oldBody)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *mysqlAgentDecisionStore) StaleClaims(ctx context.Context, claim string, before time.Time, afterID string, limit int) ([]AgentDecision, error) {
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE status=? AND answer=? AND resolved_at<=? AND id>? ORDER BY id LIMIT ?`,
		decisionAnswered, claim, before.UTC(), afterID, limit)
}

func (s *mysqlAgentDecisionStore) SettleClaim(ctx context.Context, owner, id, claim string, claimedAt time.Time, answer string, reopen bool) (bool, error) {
	query, args := `UPDATE agent_decisions SET answer=? WHERE owner=? AND id=? AND answer=? AND resolved_at=?`, []any{answer, owner, id, claim, claimedAt.UTC()}
	if reopen {
		query = `UPDATE agent_decisions SET status=?,answer='',resolved_by='',resolved_via='',resolved_at=NULL WHERE owner=? AND id=? AND answer=? AND resolved_at=?`
		args = []any{decisionPending, owner, id, claim, claimedAt.UTC()}
	}
	result, err := s.pg.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *mysqlAgentDecisionStore) queryDecisions(ctx context.Context, query string, args ...any) ([]AgentDecision, error) {
	return scanDecisionQuery(ctx, s.pg.db, query, args...)
}

type dossierSQLQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func scanDecisionQuery(ctx context.Context, q dossierSQLQuery, query string, args ...any) ([]AgentDecision, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AgentDecision{}
	for rows.Next() {
		d, err := scanAgentDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *mysqlAgentDecisionStore) ListDecisions(ctx context.Context, owner string, pendingOnly bool, limit int) ([]AgentDecision, error) {
	limit = normalizeDecisionLimit(limit)
	if pendingOnly {
		return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
			WHERE owner=? AND status=? ORDER BY created_at DESC, id DESC LIMIT ?`, owner, decisionPending, limit)
	}
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE owner=? ORDER BY created_at DESC, id DESC LIMIT ?`, owner, limit)
}

func (s *mysqlAgentDecisionStore) ListDecisionsHidingRunCards(ctx context.Context, owner string, pendingOnly, keepPending bool, limit int) ([]AgentDecision, error) {
	where, args := `owner=?`, []any{owner}
	if pendingOnly {
		where, args = where+` AND status=?`, append(args, decisionPending)
	}
	if keepPending {
		where, args = where+` AND (id NOT LIKE ? OR status=?)`, append(args, flowRunCardPattern, decisionPending)
	} else {
		where, args = where+` AND id NOT LIKE ?`, append(args, flowRunCardPattern)
	}
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, normalizeDecisionLimit(limit))...)
}

func (s *mysqlAgentDecisionStore) ListPendingDecisions(ctx context.Context, limit int) ([]AgentDecision, error) {
	if limit <= 0 {
		limit = 10000
	}
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE status=? ORDER BY created_at DESC, id DESC LIMIT ?`, decisionPending, limit)
}

func (s *mysqlAgentDecisionStore) ResolveDecision(ctx context.Context, owner, id, status, answer, by, via string, at time.Time) (AgentDecision, bool, error) {
	if !validDecisionStatus(status) {
		return AgentDecision{}, false, errAgentLoopInvalid
	}
	var answerValue any
	if answer != "" {
		answerValue = answer
	}
	result, err := s.pg.db.ExecContext(ctx, `UPDATE agent_decisions
		SET status=?, answer=?, resolved_by=?, resolved_via=?, resolved_at=?
		WHERE id=? AND owner=? AND status=? AND (? <> ? OR expires_at IS NULL OR expires_at > ?)`,
		status, answerValue, by, via, at.UTC(), id, owner, decisionPending, status, decisionAnswered, at.UTC())
	if err != nil {
		return AgentDecision{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return AgentDecision{}, false, err
	}
	d, found, err := s.GetDecision(ctx, owner, id)
	if err != nil {
		return AgentDecision{}, false, err
	}
	if !found {
		return AgentDecision{}, false, sql.ErrNoRows
	}
	return d, affected == 1, nil
}

func (s *mysqlAgentDecisionStore) MarkDecisionDelivered(ctx context.Context, owner, id, via string, at time.Time) error {
	_, err := s.pg.db.ExecContext(ctx, `UPDATE agent_decisions SET delivered_via=?, delivered_at=?, undeliverable='', delivery_next_at=NULL
		WHERE id=? AND owner=? AND delivered_via=''`, via, at.UTC(), id, owner)
	return err
}

// storeMCPDecisionReceipt 把本轮占位写成结局；claimedAt 对不上回 sql.ErrNoRows。
func (a *App) storeMCPDecisionReceipt(ctx context.Context, owner, id string, claimedAt time.Time, answer string) error {
	result, err := a.sqlDB().ExecContext(ctx, "UPDATE agent_decisions SET answer=? WHERE id=? AND owner=? AND answer=? AND resolved_at=?", answer, id, owner, mcpDecisionClaim, claimedAt.UTC())
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *mysqlAgentDecisionStore) DueDecisions(ctx context.Context, now time.Time, limit int) ([]AgentDecision, error) {
	if limit <= 0 {
		limit = 200
	}
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE status=? AND expires_at IS NOT NULL AND expires_at<=? AND id NOT LIKE ? ORDER BY expires_at LIMIT ?`,
		decisionPending, now.UTC(), flowRunCardPattern, limit)
}

func dossierExpandCardsQ(ctx context.Context, q dossierSQLQuery, owner, taskID string) ([]AgentDecision, error) {
	return scanDecisionQuery(ctx, q, `SELECT `+agentDecisionColumns+` FROM agent_decisions WHERE owner=? AND task_id=? AND id LIKE ?`, owner, taskID, dossierExpandPattern)
}

func dossierExpandCardsByTaskQ(ctx context.Context, q dossierSQLQuery, owner string, taskIDs []string) (map[string][]AgentDecision, error) {
	args := []any{owner}
	for _, id := range taskIDs {
		args = append(args, id)
	}
	args = append(args, dossierExpandPattern)
	rows, err := scanDecisionQuery(ctx, q, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE owner=? AND task_id IN (`+inPlaceholders(len(taskIDs))+`) AND id LIKE ?`, args...)
	if err != nil {
		return nil, err
	}
	cards := make(map[string][]AgentDecision, len(taskIDs))
	for _, row := range rows {
		cards[row.TaskID] = append(cards[row.TaskID], row)
	}
	return cards, nil
}

func (s *mysqlAgentDecisionStore) DossierExpandDecisions(ctx context.Context, owner, taskID string) ([]AgentDecision, error) {
	return dossierExpandCardsQ(ctx, s.pg.db, owner, taskID)
}

func (s *mysqlAgentDecisionStore) ListTaskDecisions(ctx context.Context, owner, taskID string, limit int) ([]AgentDecision, error) {
	limit = normalizeDecisionLimit(limit)
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE owner=? AND task_id=? ORDER BY created_at DESC, id DESC LIMIT ?`, owner, taskID, limit)
}

func (s *mysqlAgentDecisionStore) ListRedeliverableDecisions(ctx context.Context, owner, taskID string, now time.Time, limit int) ([]AgentDecision, error) {
	limit = normalizeDecisionLimit(limit)
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE owner=? AND task_id=? AND status<>? AND delivered_via='' AND undeliverable='' AND asker_credential=''
		  AND NOT (status=? AND resolved_by=?) AND (delivery_next_at IS NULL OR delivery_next_at<=?)
		ORDER BY created_at DESC, id DESC LIMIT ?`,
		owner, taskID, decisionPending, decisionWithdrawn, decisionByAsker, now.UTC(), limit)
}

func (s *mysqlAgentDecisionStore) ListUndeliverableDecisions(ctx context.Context, owner string, f undeliverableFilter, limit int) ([]AgentDecision, error) {
	limit = normalizeDecisionLimit(limit)
	return s.queryDecisions(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions
		WHERE owner=? AND undeliverable=? AND delivered_via=''
		  AND (?='' OR delivery_machine_id=?) AND (?='' OR task_id=?) AND (?='' OR delivery_last_error=?)
		ORDER BY created_at DESC, id DESC LIMIT ?`,
		owner, f.Reason, f.MachineID, f.MachineID, f.TaskID, f.TaskID, f.LastError, f.LastError, limit)
}

func (s *mysqlAgentDecisionStore) NoteDecisionDeliveryAttempt(ctx context.Context, owner, id string, expectedAttempts int, st decisionDeliveryState) (bool, error) {
	if !st.valid() {
		return false, errAgentLoopInvalid
	}
	result, err := s.pg.db.ExecContext(ctx, `UPDATE agent_decisions SET delivery_attempts=?, delivery_next_at=?, undeliverable=?,
		delivery_machine_id=?, delivery_last_error=?
		WHERE id=? AND owner=? AND delivered_via='' AND undeliverable='' AND delivery_attempts=?`,
		st.Attempts, nullableTime(st.NextAt), st.Undeliverable, st.MachineID, st.LastError, id, owner, expectedAttempts)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (s *mysqlAgentDecisionStore) RearmUndeliverableDecision(ctx context.Context, owner, id, reason string) (bool, error) {
	if reason == "" {
		return false, nil
	}
	result, err := s.pg.db.ExecContext(ctx, `UPDATE agent_decisions SET undeliverable='', delivery_attempts=0, delivery_next_at=NULL,
		delivery_machine_id='', delivery_last_error=''
		WHERE id=? AND owner=? AND undeliverable=? AND delivered_via=''`, id, owner, reason)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

// ═════════════════════════════════ 事件日志 ═════════════════════════════════

// agentEventRetention 是事件留存期：协调会话的一次等待最长 9 分钟，续等凭游标；一周足够覆盖
// 「协调会话隔夜再回来看」，又不让日志无限长。
const agentEventRetention = 7 * 24 * time.Hour

// AgentEvent 是一条可等待的事件。
type AgentEvent = ext.AgentEvent

// payloadBelongsToTask：事件落库时记下了 taskId 就必须等于该行动；没有这个键的老事件只按会话名单加行动起止时间判断。
func payloadBelongsToTask(payload json.RawMessage, taskID string, created, since, until time.Time) bool {
	var detail map[string]json.RawMessage
	if json.Unmarshal(payload, &detail) != nil {
		return false
	}
	raw, present := detail["taskId"]
	if !present {
		return (since.IsZero() || !created.Before(since)) && (until.IsZero() || !created.After(until))
	}
	var got string
	return json.Unmarshal(raw, &got) == nil && got == taskID
}

// AgentEventQuery 是按会话名单查事件的条件：只看这些会话、这些种类的事件。
// 走 (owner, session_id, cursor_id) 索引，代价跟账号里有多少别的事件无关。
type AgentEventQuery = ext.AgentEventQuery

// AgentEventLog 是事件日志的持久边界。
type AgentEventWindowCursor = ext.AgentEventWindowCursor

type AgentEventWindowQuery = ext.AgentEventWindowQuery

type AgentEventLog interface {
	ListAgentEventsInWindow(context.Context, AgentEventWindowQuery) ([]AgentEvent, error)
	// AppendAgentEvent 发号并落一条；dedupeKey 非空且已记过时不重复记（recorded=false）。
	AppendAgentEvent(ctx context.Context, ev AgentEvent, dedupeKey string) (AgentEvent, bool, error)
	// ListAgentEvents 按游标升序返回 cursor > since 的事件。
	ListAgentEvents(ctx context.Context, owner string, since uint64, limit int) ([]AgentEvent, error)
	// AgentEventHead 返回已发到的最大游标与仍保留的最早游标；从没发过都为 0。
	AgentEventBounds(ctx context.Context, owner string) (oldest, head uint64, err error)
	// ListSessionEvents 按会话名单取事件（成员动态按行动查，不再全账号顺序扫）。
	ListSessionEvents(ctx context.Context, q AgentEventQuery) ([]AgentEvent, error)
	PurgeAgentEventsBefore(ctx context.Context, before time.Time) (int64, error)

	// 行动结束后固化下来的成员动态（agent_events 只留 7 天，行动记录要一直能看）。
	// SealTaskEvents 把事件并入这条行动的固化内容（只增不减，可重复、可并发，不会写重）：
	// 超过 seal.Cap 时丢掉最早的并累计 Truncated；已丢弃的更早事件再次出现时不重复计数；
	// Lost 只在第一次固化时记下，Final 一旦为真不再回退。
	// applied=false 表示这条行动已不存在（例如账号已注销），什么都没写。
	SealTaskEvents(ctx context.Context, seal TaskEventSeal, events []AgentEvent) (applied bool, err error)
	// ListUnsettledSeals 列出还没等到稳定窗口之后再固化的标记（进程重启后补固化用）。
	ListUnsettledSeals(ctx context.Context, limit int) ([]TaskEventSeal, error)
	TaskEventSealOf(ctx context.Context, owner, taskID string) (TaskEventSeal, bool, error)
	ListSealedTaskEvents(ctx context.Context, q SealedEventQuery) ([]AgentEvent, error)
	// DeleteTaskEventSeals 注销账号时清掉它的全部固化动态。
	DeleteTaskEventSeals(ctx context.Context, owner string) error
}

// TaskEventSeal 是一条行动的成员动态固化记录。
type TaskEventSeal = ext.TaskEventSeal

// SealedEventQuery 查固化下来的成员动态，分页语义与 AgentEventQuery 一致。
type SealedEventQuery = ext.SealedEventQuery

func validAgentEvent(ev AgentEvent, dedupeKey string) bool {
	return strings.TrimSpace(ev.Owner) != "" && len(ev.Owner) <= 191 && ev.Kind != "" && len(ev.Kind) <= 48 &&
		len(ev.SessionID) <= 160 && len(ev.DecisionID) <= 160 && len(dedupeKey) <= 191 &&
		len(ev.Payload) > 0 && json.Valid(ev.Payload)
}

type memAgentEventLog struct {
	suppress func(AgentEvent) bool
	mu       sync.RWMutex
	events   map[string][]AgentEvent
	dedupe   map[string]map[string]AgentEvent
	heads    map[string]uint64
	sealed   map[string]*memSealedTask
}

func newMemAgentEventLog() *memAgentEventLog {
	return &memAgentEventLog{
		events: make(map[string][]AgentEvent),
		dedupe: make(map[string]map[string]AgentEvent),
		heads:  make(map[string]uint64),
	}
}

func (l *memAgentEventLog) AppendAgentEvent(_ context.Context, ev AgentEvent, dedupeKey string) (AgentEvent, bool, error) {
	if !validAgentEvent(ev, dedupeKey) {
		return AgentEvent{}, false, errAgentLoopInvalid
	}
	if l.suppress != nil && l.suppress(ev) {
		return AgentEvent{}, false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if dedupeKey != "" {
		if existing, ok := l.dedupe[ev.Owner][dedupeKey]; ok {
			return existing, false, nil
		}
	}
	l.heads[ev.Owner]++
	ev.Cursor = l.heads[ev.Owner]
	ev.CreatedAt = time.Now().UTC()
	ev.Payload = append(json.RawMessage(nil), ev.Payload...)
	l.events[ev.Owner] = append(l.events[ev.Owner], ev)
	if dedupeKey != "" {
		if l.dedupe[ev.Owner] == nil {
			l.dedupe[ev.Owner] = make(map[string]AgentEvent)
		}
		l.dedupe[ev.Owner][dedupeKey] = ev
	}
	return ev, true, nil
}

func (l *memAgentEventLog) ListAgentEvents(_ context.Context, owner string, since uint64, limit int) ([]AgentEvent, error) {
	limit = normalizeSharedEventPage(limit)
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]AgentEvent, 0, limit)
	for _, ev := range l.events[owner] {
		if ev.Cursor <= since {
			continue
		}
		ev.Payload = append(json.RawMessage(nil), ev.Payload...)
		out = append(out, ev)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (l *memAgentEventLog) AgentEventBounds(_ context.Context, owner string) (uint64, uint64, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	rows := l.events[owner]
	if len(rows) == 0 {
		return 0, l.heads[owner], nil
	}
	return rows[0].Cursor, l.heads[owner], nil
}

func (l *memAgentEventLog) ListSessionEvents(_ context.Context, q AgentEventQuery) ([]AgentEvent, error) {
	limit := normalizeSharedEventPage(q.Limit)
	sessions := make(map[string]bool, len(q.SessionIDs))
	for _, id := range q.SessionIDs {
		sessions[id] = true
	}
	kinds := make(map[string]bool, len(q.Kinds))
	for _, k := range q.Kinds {
		kinds[k] = true
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	rows := l.events[q.Owner]
	out := make([]AgentEvent, 0, limit)
	for i := range rows {
		ev := rows[i]
		if q.Newest {
			ev = rows[len(rows)-1-i]
		}
		if !sessions[ev.SessionID] || (len(kinds) > 0 && !kinds[ev.Kind]) || ev.Cursor <= q.After || (q.Before != 0 && ev.Cursor >= q.Before) {
			continue
		}
		if q.TaskID != "" && !payloadBelongsToTask(ev.Payload, q.TaskID, ev.CreatedAt, q.LegacySince, q.LegacyUntil) {
			continue
		}
		ev.Payload = append(json.RawMessage(nil), ev.Payload...)
		out = append(out, ev)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

type memSealedTask struct {
	seal   TaskEventSeal
	events []AgentEvent // 游标升序
}

func sealKey(owner, taskID string) string { return owner + "\x00" + taskID }

func (l *memAgentEventLog) SealTaskEvents(_ context.Context, seal TaskEventSeal, events []AgentEvent) (bool, error) {
	if seal.Owner == "" || seal.TaskID == "" {
		return false, errAgentLoopInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sealed == nil {
		l.sealed = make(map[string]*memSealedTask)
	}
	key := sealKey(seal.Owner, seal.TaskID)
	cur := l.sealed[key]
	if cur == nil {
		cur = &memSealedTask{seal: seal}
		cur.seal.Total, cur.seal.Truncated = 0, 0
		l.sealed[key] = cur
	}
	cur.seal.SealedAt = seal.SealedAt
	cur.seal.Final = cur.seal.Final || seal.Final
	var floor uint64
	if cur.seal.Truncated > 0 && len(cur.events) > 0 {
		floor = cur.events[0].Cursor
	}
	have := make(map[uint64]bool, len(cur.events))
	for _, ev := range cur.events {
		have[ev.Cursor] = true
	}
	for _, ev := range events {
		if ev.Cursor < floor || have[ev.Cursor] {
			continue
		}
		ev.Payload = append(json.RawMessage(nil), ev.Payload...)
		cur.events = append(cur.events, ev)
		have[ev.Cursor] = true
	}
	sort.Slice(cur.events, func(i, j int) bool { return cur.events[i].Cursor < cur.events[j].Cursor })
	if seal.Cap > 0 && len(cur.events) > seal.Cap {
		over := len(cur.events) - seal.Cap
		cur.events = append([]AgentEvent(nil), cur.events[over:]...)
		cur.seal.Truncated += over
	}
	cur.seal.Total = len(cur.events)
	return true, nil
}

func (l *memAgentEventLog) ListUnsettledSeals(_ context.Context, limit int) ([]TaskEventSeal, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := []TaskEventSeal{}
	for _, s := range l.sealed {
		if !s.seal.Final {
			out = append(out, s.seal)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SealedAt.Before(out[j].SealedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (l *memAgentEventLog) TaskEventSealOf(_ context.Context, owner, taskID string) (TaskEventSeal, bool, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if s := l.sealed[sealKey(owner, taskID)]; s != nil {
		return s.seal, true, nil
	}
	return TaskEventSeal{}, false, nil
}

func (l *memAgentEventLog) ListSealedTaskEvents(_ context.Context, q SealedEventQuery) ([]AgentEvent, error) {
	limit := normalizeSharedEventPage(q.Limit)
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sealed[sealKey(q.Owner, q.TaskID)]
	out := make([]AgentEvent, 0, limit)
	if s == nil {
		return out, nil
	}
	for i := range s.events {
		ev := s.events[i]
		if q.Newest {
			ev = s.events[len(s.events)-1-i]
		}
		if ev.Cursor <= q.After || (q.Before != 0 && ev.Cursor >= q.Before) {
			continue
		}
		ev.Payload = append(json.RawMessage(nil), ev.Payload...)
		out = append(out, ev)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (l *memAgentEventLog) DeleteTaskEventSeals(_ context.Context, owner string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, s := range l.sealed {
		if s.seal.Owner == owner {
			delete(l.sealed, k)
		}
	}
	return nil
}

func (l *memAgentEventLog) PurgeAgentEventsBefore(_ context.Context, before time.Time) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var removed int64
	for owner, rows := range l.events {
		kept := rows[:0]
		for _, ev := range rows {
			if ev.CreatedAt.Before(before) {
				removed++
				continue
			}
			kept = append(kept, ev)
		}
		l.events[owner] = kept
	}
	return removed, nil
}

type mysqlAgentEventLog struct {
	pg       *MySQLStore
	suppress func(AgentEvent) bool
}

func NewMysqlAgentEventLog(pg *MySQLStore) AgentEventLog { return &mysqlAgentEventLog{pg: pg} }

func (l *mysqlAgentEventLog) AppendAgentEvent(ctx context.Context, ev AgentEvent, dedupeKey string) (AgentEvent, bool, error) {
	if !validAgentEvent(ev, dedupeKey) {
		return AgentEvent{}, false, errAgentLoopInvalid
	}
	if l.suppress != nil && l.suppress(ev) {
		return AgentEvent{}, false, nil
	}
	var (
		out      AgentEvent
		recorded bool
		err      error
	)
	for attempt := 0; attempt < 3; attempt++ {
		out, recorded, err = l.appendOnce(ctx, ev, dedupeKey)
		if err == nil || !isMySQLErrorNumber(err, 1213) {
			break
		}
	}
	return out, recorded, err
}

// appendOnce 发号持锁到提交：同一账号的下一笔追加排在 heads 行锁后面，游标的提交顺序与数值顺序
// 一致；dedupe_key 撞唯一键时整笔回滚——刚发的号一并撤掉，不留空洞。
func (l *mysqlAgentEventLog) appendOnce(ctx context.Context, ev AgentEvent, dedupeKey string) (AgentEvent, bool, error) {
	now := time.Now().UTC()
	tx, err := l.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_event_heads (owner, last_cursor, updated_at) VALUES (?,1,?)
		ON DUPLICATE KEY UPDATE last_cursor=last_cursor+1, updated_at=VALUES(updated_at)`, ev.Owner, now); err != nil {
		return AgentEvent{}, false, err
	}
	var cursor uint64
	if err := tx.QueryRowContext(ctx, `SELECT last_cursor FROM agent_event_heads WHERE owner=?`, ev.Owner).Scan(&cursor); err != nil {
		return AgentEvent{}, false, err
	}
	var dedupe any
	if dedupeKey != "" {
		dedupe = dedupeKey
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_events
		(owner, cursor_id, kind, session_id, decision_id, dispatcher_session, dispatcher_credential, asker_credential,
		 dedupe_key, payload_json, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		ev.Owner, cursor, ev.Kind, ev.SessionID, ev.DecisionID, ev.DispatcherSession, ev.DispatcherCredential,
		ev.AskerCredential, dedupe, []byte(ev.Payload), now); err != nil {
		if actionRuntimeDuplicate(err) {
			return AgentEvent{}, false, nil
		}
		return AgentEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return AgentEvent{}, false, err
	}
	ev.Cursor, ev.CreatedAt = cursor, now
	return ev, true, nil
}

func (l *mysqlAgentEventLog) ListAgentEvents(ctx context.Context, owner string, since uint64, limit int) ([]AgentEvent, error) {
	limit = normalizeSharedEventPage(limit)
	rows, err := l.pg.db.QueryContext(ctx, `SELECT cursor_id, kind, session_id, decision_id, dispatcher_session,
		dispatcher_credential, asker_credential, payload_json, created_at FROM agent_events
		WHERE owner=? AND cursor_id>? ORDER BY cursor_id LIMIT ?`, owner, since, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AgentEvent, 0, limit)
	for rows.Next() {
		ev := AgentEvent{Owner: owner}
		var payload []byte
		if err := rows.Scan(&ev.Cursor, &ev.Kind, &ev.SessionID, &ev.DecisionID, &ev.DispatcherSession,
			&ev.DispatcherCredential, &ev.AskerCredential, &payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Payload = json.RawMessage(payload)
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (l *mysqlAgentEventLog) AgentEventBounds(ctx context.Context, owner string) (uint64, uint64, error) {
	var head uint64
	err := l.pg.db.QueryRowContext(ctx, `SELECT last_cursor FROM agent_event_heads WHERE owner=?`, owner).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	var oldest sql.NullInt64
	if err := l.pg.db.QueryRowContext(ctx, `SELECT MIN(cursor_id) FROM agent_events WHERE owner=?`, owner).Scan(&oldest); err != nil {
		return 0, 0, err
	}
	if !oldest.Valid {
		return 0, head, nil
	}
	return uint64(oldest.Int64), head, nil
}

func (l *mysqlAgentEventLog) ListSessionEvents(ctx context.Context, q AgentEventQuery) ([]AgentEvent, error) {
	limit := normalizeSharedEventPage(q.Limit)
	if len(q.SessionIDs) == 0 {
		return []AgentEvent{}, nil
	}
	args := []any{q.Owner}
	where := `owner=? AND session_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(q.SessionIDs)), ",") + `)`
	for _, id := range q.SessionIDs {
		args = append(args, id)
	}
	if len(q.Kinds) > 0 {
		where += ` AND kind IN (` + strings.TrimSuffix(strings.Repeat("?,", len(q.Kinds)), ",") + `)`
		for _, k := range q.Kinds {
			args = append(args, k)
		}
	}
	if q.TaskID != "" {
		// 早于 落库的事件 payload 里没有 taskId 这个键：按会话名单，再加行动起止时间窗。
		legacy := `JSON_CONTAINS_PATH(payload_json, 'one', '$.taskId')=0`
		legacyArgs := []any{}
		if !q.LegacySince.IsZero() {
			legacy += ` AND created_at>=?`
			legacyArgs = append(legacyArgs, q.LegacySince.UTC())
		}
		if !q.LegacyUntil.IsZero() {
			legacy += ` AND created_at<=?`
			legacyArgs = append(legacyArgs, q.LegacyUntil.UTC())
		}
		where += ` AND ((` + legacy + `) OR JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.taskId'))=?)`
		args = append(args, legacyArgs...)
		args = append(args, q.TaskID)
	}
	if q.After > 0 {
		where += ` AND cursor_id>?`
		args = append(args, q.After)
	}
	if q.Before > 0 {
		where += ` AND cursor_id<?`
		args = append(args, q.Before)
	}
	order := `ORDER BY cursor_id`
	if q.Newest {
		order += ` DESC`
	}
	args = append(args, limit)
	rows, err := l.pg.db.QueryContext(ctx, `SELECT cursor_id, kind, session_id, decision_id, dispatcher_session,
		dispatcher_credential, asker_credential, payload_json, created_at FROM agent_events
		WHERE `+where+` `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AgentEvent, 0, limit)
	for rows.Next() {
		ev := AgentEvent{Owner: q.Owner}
		var payload []byte
		if err := rows.Scan(&ev.Cursor, &ev.Kind, &ev.SessionID, &ev.DecisionID, &ev.DispatcherSession,
			&ev.DispatcherCredential, &ev.AskerCredential, &payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Payload = json.RawMessage(payload)
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}

// SealTaskEvents 在一个事务里并入：先确认行动还在（并对行动行加共享锁，注销账号删行动会排在它后面），
// 再写（或刷新）标记行拿到这条行动的行锁——并发的两次固化在这里排队，只增不减，所以谁先谁后结果一致。
// 遇到死锁 / 锁等待超时重试几次。
func (l *mysqlAgentEventLog) SealTaskEvents(ctx context.Context, seal TaskEventSeal, events []AgentEvent) (bool, error) {
	if seal.Owner == "" || seal.TaskID == "" {
		return false, errAgentLoopInvalid
	}
	var (
		applied bool
		err     error
	)
	for attempt := 0; attempt < 3; attempt++ {
		applied, err = l.sealOnce(ctx, seal, events)
		if err == nil || !(isMySQLErrorNumber(err, 1213) || isMySQLErrorNumber(err, 1205)) {
			break
		}
	}
	return applied, err
}

func (l *mysqlAgentEventLog) sealOnce(ctx context.Context, seal TaskEventSeal, events []AgentEvent) (bool, error) {
	tx, err := l.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if seal.CheckTask {
		if err := sharedTaskExistsCA2(ctx, tx, seal.Owner, seal.TaskID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_member_event_seals (owner, task_id, sealed_at, final, total, truncated, lost)
		VALUES (?,?,?,?,0,0,?)
		ON DUPLICATE KEY UPDATE sealed_at=VALUES(sealed_at), final=GREATEST(final, VALUES(final))`,
		seal.Owner, seal.TaskID, seal.SealedAt.UTC(), seal.Final, seal.Lost); err != nil {
		return false, err
	}
	var truncated int
	if err := tx.QueryRowContext(ctx, `SELECT truncated FROM task_member_event_seals WHERE owner=? AND task_id=? FOR UPDATE`, seal.Owner, seal.TaskID).Scan(&truncated); err != nil {
		return false, err
	}
	// 以前因超上限丢掉的更早事件，在事件日志里可能还在：低于现存最早游标的不再写回、也不再重复计数。
	var floor uint64
	if truncated > 0 {
		var minCursor sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MIN(cursor_id) FROM task_member_events WHERE owner=? AND task_id=?`, seal.Owner, seal.TaskID).Scan(&minCursor); err != nil {
			return false, err
		}
		if minCursor.Valid {
			floor = uint64(minCursor.Int64)
		}
	}
	fresh := make([]AgentEvent, 0, len(events))
	for _, ev := range events {
		if ev.Cursor >= floor {
			fresh = append(fresh, ev)
		}
	}
	for from := 0; from < len(fresh); from += 200 {
		to := from + 200
		if to > len(fresh) {
			to = len(fresh)
		}
		var sb strings.Builder
		sb.WriteString(`INSERT IGNORE INTO task_member_events (owner, task_id, cursor_id, kind, session_id, dispatcher_session, dispatcher_credential, payload_json, created_at) VALUES `)
		args := make([]any, 0, (to-from)*9)
		for i, ev := range fresh[from:to] {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?)")
			args = append(args, seal.Owner, seal.TaskID, ev.Cursor, ev.Kind, ev.SessionID, ev.DispatcherSession, ev.DispatcherCredential, []byte(ev.Payload), ev.CreatedAt.UTC())
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return false, err
		}
	}
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_member_events WHERE owner=? AND task_id=?`, seal.Owner, seal.TaskID).Scan(&total); err != nil {
		return false, err
	}
	if seal.Cap > 0 && total > seal.Cap {
		over := total - seal.Cap
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_member_events WHERE owner=? AND task_id=? ORDER BY cursor_id LIMIT ?`, seal.Owner, seal.TaskID, over); err != nil {
			return false, err
		}
		truncated += over
		total = seal.Cap
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_member_event_seals SET total=?, truncated=? WHERE owner=? AND task_id=?`, total, truncated, seal.Owner, seal.TaskID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (l *mysqlAgentEventLog) ListUnsettledSeals(ctx context.Context, limit int) ([]TaskEventSeal, error) {
	rows, err := l.pg.db.QueryContext(ctx, `SELECT owner, task_id, sealed_at, final, total, truncated, lost FROM task_member_event_seals WHERE final=0 ORDER BY sealed_at LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []TaskEventSeal{}
	for rows.Next() {
		var s TaskEventSeal
		if err := rows.Scan(&s.Owner, &s.TaskID, &s.SealedAt, &s.Final, &s.Total, &s.Truncated, &s.Lost); err != nil {
			return nil, err
		}
		s.SealedAt = s.SealedAt.UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

func (l *mysqlAgentEventLog) TaskEventSealOf(ctx context.Context, owner, taskID string) (TaskEventSeal, bool, error) {
	seal := TaskEventSeal{Owner: owner, TaskID: taskID}
	err := l.pg.db.QueryRowContext(ctx, `SELECT sealed_at, final, total, truncated, lost FROM task_member_event_seals WHERE owner=? AND task_id=?`, owner, taskID).
		Scan(&seal.SealedAt, &seal.Final, &seal.Total, &seal.Truncated, &seal.Lost)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskEventSeal{}, false, nil
	}
	if err != nil {
		return TaskEventSeal{}, false, err
	}
	seal.SealedAt = seal.SealedAt.UTC()
	return seal, true, nil
}

func (l *mysqlAgentEventLog) ListSealedTaskEvents(ctx context.Context, q SealedEventQuery) ([]AgentEvent, error) {
	limit := normalizeSharedEventPage(q.Limit)
	where := `owner=? AND task_id=?`
	args := []any{q.Owner, q.TaskID}
	if q.After > 0 {
		where += ` AND cursor_id>?`
		args = append(args, q.After)
	}
	if q.Before > 0 {
		where += ` AND cursor_id<?`
		args = append(args, q.Before)
	}
	order := `ORDER BY cursor_id`
	if q.Newest {
		order += ` DESC`
	}
	args = append(args, limit)
	rows, err := l.pg.db.QueryContext(ctx, `SELECT cursor_id, kind, session_id, dispatcher_session, dispatcher_credential, payload_json, created_at
		FROM task_member_events WHERE `+where+` `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]AgentEvent, 0, limit)
	for rows.Next() {
		ev := AgentEvent{Owner: q.Owner}
		var payload []byte
		if err := rows.Scan(&ev.Cursor, &ev.Kind, &ev.SessionID, &ev.DispatcherSession, &ev.DispatcherCredential, &payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Payload = json.RawMessage(payload)
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (l *mysqlAgentEventLog) DeleteTaskEventSeals(ctx context.Context, owner string) error {
	for _, q := range []string{`DELETE FROM task_member_events WHERE owner=?`, `DELETE FROM task_member_event_seals WHERE owner=?`} {
		if _, err := l.pg.db.ExecContext(ctx, q, owner); err != nil {
			return err
		}
	}
	return nil
}

func (l *mysqlAgentEventLog) PurgeAgentEventsBefore(ctx context.Context, before time.Time) (int64, error) {
	result, err := l.pg.db.ExecContext(ctx, `DELETE FROM agent_events WHERE created_at<? LIMIT 5000`, before.UTC())
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func normalizeSharedEventPage(limit int) int {
	if limit <= 0 || limit > 500 {
		return 100
	}
	return limit
}

// ListAgentEventsInWindow pages across owners by the created_at index.
func (l *memAgentEventLog) ListAgentEventsInWindow(_ context.Context, q AgentEventWindowQuery) ([]AgentEvent, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := []AgentEvent{}
	for _, events := range l.events {
		for _, ev := range events {
			if !containsStr(q.Kinds, ev.Kind) || !ev.CreatedAt.After(q.From) || ev.CreatedAt.After(q.To) {
				continue
			}
			if ev.CreatedAt.Before(q.After.At) || ev.CreatedAt.Equal(q.After.At) && (ev.Owner < q.After.Owner || ev.Owner == q.After.Owner && ev.Cursor <= q.After.Cursor) {
				continue
			}
			out = append(out, ev)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].Owner != out[j].Owner {
			return out[i].Owner < out[j].Owner
		}
		return out[i].Cursor < out[j].Cursor
	})
	if limit := normalizeSharedEventPage(q.Limit); len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (l *mysqlAgentEventLog) ListAgentEventsInWindow(ctx context.Context, q AgentEventWindowQuery) ([]AgentEvent, error) {
	if len(q.Kinds) == 0 {
		return []AgentEvent{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(q.Kinds)), ",")
	args := make([]any, 0, len(q.Kinds)+6)
	for _, kind := range q.Kinds {
		args = append(args, kind)
	}
	args = append(args, q.From, q.To, q.After.At, q.After.Owner, q.After.Cursor, normalizeSharedEventPage(q.Limit))
	rows, err := l.pg.db.QueryContext(ctx, `SELECT owner,cursor_id,kind,session_id,decision_id,dispatcher_session,dispatcher_credential,asker_credential,payload_json,created_at FROM agent_events WHERE kind IN (`+placeholders+`) AND created_at > ? AND created_at <= ? AND (created_at,owner,cursor_id) > (?,?,?) ORDER BY created_at,owner,cursor_id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AgentEvent{}
	for rows.Next() {
		var ev AgentEvent
		if err := rows.Scan(&ev.Owner, &ev.Cursor, &ev.Kind, &ev.SessionID, &ev.DecisionID, &ev.DispatcherSession, &ev.DispatcherCredential, &ev.AskerCredential, &ev.Payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// resolveDecisionTx is used only by feature decisions whose effect must commit
// with the user's answer. SQL remains within the decision store.
func (s *mysqlAgentDecisionStore) resolveDecisionTx(ctx context.Context, tx *sql.Tx, owner, id, status, answer, by, via string, at time.Time, effect func(AgentDecision) error) (AgentDecision, bool, error) {
	if !validDecisionStatus(status) {
		return AgentDecision{}, false, ext.ErrAgentLoopInvalid
	}
	current, err := scanAgentDecision(tx.QueryRowContext(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions WHERE owner=? AND id=? FOR UPDATE`, owner, id))
	if err != nil {
		return current, false, err
	}
	if current.Status != ext.DecisionPending {
		return current, false, nil
	}
	if status == ext.DecisionAnswered && (current.ExpiresAt == nil || !at.Before(*current.ExpiresAt)) {
		return current, false, errors.New("invalid_confirmation")
	}
	if effect != nil {
		if err = effect(current); err != nil {
			return current, false, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_decisions SET status=?,answer=?,resolved_by=?,resolved_via=?,resolved_at=? WHERE id=? AND owner=? AND status=?`, status, answer, by, via, at.UTC(), id, owner, ext.DecisionPending)
	if err != nil {
		return current, false, err
	}
	current.Status = status
	current.Answer = answer
	current.ResolvedBy = by
	current.ResolvedVia = via
	stamp := at.UTC()
	current.ResolvedAt = &stamp
	return current, true, nil
}
