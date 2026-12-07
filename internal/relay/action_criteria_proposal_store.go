package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"
)

// action_criteria_proposal_store.go —— 「申请改达成条件」的存储（W4，设计 KITE-DOSSIER-USER-TODOS /，
// 对接「等你决定」门面 KITE-SHOW-INBOX）。
//
// 申请放独立表 agent_criteria_proposals（迁移 0160），不进 agent_decisions：回滚到旧镜像时，旧镜像里读写提问表的调用点
// 都没有 kind 条件，混进去会把申请当成「智能体的提问」。ID 前缀 cc_，门面按前缀分派（与待看记录 vw_ 同一做法）。
//
// 同意时「核对 criteria_rev → 应用全部改动 → 记结论」在同一个事务里（锁任务行，与 ApplyCriteria 同一把锁），
// 期间用户亲手改过条件（criteria_rev 变了）就转为 stale，一条都不应用。

const (
	proposalIDPrefix   = "cc_"
	proposalTTL        = 7 * 24 * time.Hour
	proposalPendingMax = 3 // 每条行动同时在途的申请上限
	proposalReasonMax  = 500
)

// 申请的状态词表与提问表一致（pending / answered / expired / withdrawn）；answered 时 outcome 说明结果。
const (
	proposalOutcomeApplied  = "applied"  // 用户同意，改动已全部生效
	proposalOutcomeRejected = "rejected" // 用户没同意（自由答复也算），什么都没改
	proposalOutcomeStale    = "stale"    // 用户同意时条件已被改过，一条都没应用

)

// 解决申请的动作。
const (
	proposalActAgree    = "agree"
	proposalActReject   = "reject"
	proposalActWithdraw = "withdraw"
	proposalActExpire   = "expire"
)

var (
	errProposalNotFound = errors.New("proposal_not_found")
	errProposalLimit    = errors.New("proposal_limit_reached")
)

func newProposalID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return proposalIDPrefix + hex.EncodeToString(b)
}

func isProposalRef(id string) bool { return strings.HasPrefix(id, proposalIDPrefix) }

// ProposalChange 是申请里的一条改动。From* 是申请那一刻条目的样子（给用户的改动清单显示「旧文」）。
type ProposalChange struct {
	Op            string  `json:"op"` // add / edit / remove / reorder
	ID            string  `json:"id,omitempty"`
	Title         *string `json:"title,omitempty"`
	Detail        *string `json:"detail,omitempty"`
	SortOrder     *int    `json:"sortOrder,omitempty"`
	FromTitle     string  `json:"fromTitle,omitempty"`
	FromDetail    string  `json:"fromDetail,omitempty"`
	FromSortOrder *int    `json:"fromSortOrder,omitempty"`
}

// 申请里的操作名（与 CriteriaOp 的 add / edit / remove 对应，reorder 是只改排序的 edit）。
const proposalOpReorder = "reorder"

// criteriaOp 把一条申请改动转成存储层的操作。申请不核对单条 version：期间有人动过条件由 criteria_rev 把关。
func (c ProposalChange) criteriaOp() CriteriaOp {
	switch c.Op {
	case criteriaOpAdd:
		return CriteriaOp{Op: criteriaOpAdd, ID: c.ID, Title: c.Title, Detail: c.Detail, SortOrder: c.SortOrder}
	case criteriaOpRemove:
		return CriteriaOp{Op: criteriaOpRemove, ID: c.ID}
	case proposalOpReorder:
		return CriteriaOp{Op: criteriaOpEdit, ID: c.ID, SortOrder: c.SortOrder}
	}
	return CriteriaOp{Op: criteriaOpEdit, ID: c.ID, Title: c.Title, Detail: c.Detail, SortOrder: c.SortOrder}
}

// CriteriaProposal 是一条申请改条件的待决项。
type CriteriaProposal struct {
	ID              string `json:"id"`
	Owner           string `json:"-"`
	TaskID          string `json:"taskId"`
	ProposerSession string `json:"proposerSession,omitempty"`
	// ProposerCredential / ProposerName：用户的远程智能体凭据提的（与 ProposerSession 二选一）。
	ProposerCredential string           `json:"proposerCredential,omitempty"`
	ProposerName       string           `json:"proposerName,omitempty"`
	MachineID          string           `json:"machineId,omitempty"`
	Reason             string           `json:"reason"`
	Changes            []ProposalChange `json:"changes"`
	CriteriaRevAt      int64            `json:"criteriaRev"`
	Status             string           `json:"status"`
	Outcome            string           `json:"outcome,omitempty"`
	Answer             string           `json:"answer,omitempty"`
	CreatedAt          time.Time        `json:"createdAt"`
	ExpiresAt          time.Time        `json:"expiresAt"`
	ResolvedAt         *time.Time       `json:"resolvedAt,omitempty"`
	ResolvedBy         string           `json:"resolvedBy,omitempty"` // user / asker / relay
	ResolvedVia        string           `json:"resolvedVia,omitempty"`
}

func (p CriteriaProposal) pending() bool { return p.Status == decisionPending }

// effectiveStatus：到了期限但还没落库的 pending 按 expired 呈现。
func (p CriteriaProposal) effectiveStatus(now time.Time) string {
	if p.Status == decisionPending && !now.Before(p.ExpiresAt) {
		return decisionExpired
	}
	return p.Status
}

func cloneProposal(p CriteriaProposal) CriteriaProposal {
	p.Changes = append([]ProposalChange(nil), p.Changes...)
	if p.ResolvedAt != nil {
		v := *p.ResolvedAt
		p.ResolvedAt = &v
	}
	return p
}

// CriteriaProposalCreate 是创建一条申请。Changes 里只需要 Op/ID/Title/Detail/SortOrder，From* 由存储层按现状补。
type CriteriaProposalCreate struct {
	Owner, TaskID   string
	ProposerSession string
	// ProposerCredential / ProposerName：远程智能体凭据提的（ProposerSession 空）。
	ProposerCredential, ProposerName string
	MachineID                        string
	Reason                           string
	Changes                          []ProposalChange
	ByKind, ByID                     string
	Now                              time.Time
	Idem                             *WriteKeyClaim
	// Guard 在锁住任务行的同一个事务里核对（主持会话须是此刻的主持；凭据须行动未结束）。
	Guard TaskGuard
}

// CriteriaProposalCreateResult：Replayed=true 表示这是同一个幂等键的重发，回的是第一次的结果。
type CriteriaProposalCreateResult struct {
	Proposal CriteriaProposal `json:"proposal"`
	Replayed bool             `json:"-"`
}

// CriteriaProposalResolve 是对一条申请的处理：用户同意 / 不同意，发问方撤回，到期。
type CriteriaProposalResolve struct {
	Owner, ID string
	Action    string // agree / reject / withdraw / expire
	Answer    string
	By        string // user / asker / relay
	Via       string
	Now       time.Time
	// RequireWritable：同意时行动必须还没结束；在锁住任务行的同一个事务里核对，结束了就改按撤下落定（不改条件，复审 R1）。
	RequireWritable bool
}

// CriteriaProposalResolveResult：Changed=false 表示它早就结束了（只认第一个处理），Proposal 是现状。
// Applied 只在同意且真的应用了改动时有。
type CriteriaProposalResolveResult struct {
	Proposal CriteriaProposal
	Changed  bool
	Applied  *CriteriaApplyResult
}

// ── 纯逻辑（内存版与 MySQL 版共用）──────────────────────────────────────────

// buildProposal 校验一批申请改动、对着现状补 From*，并整批试跑一遍（不落库）：任何一条不成立整批拒绝。
func buildProposal(in CriteriaProposalCreate, cur []ActionCriterion, rev int64, id string) (CriteriaProposal, error) {
	now := in.Now.UTC().Truncate(time.Millisecond)
	if len(in.Changes) == 0 || len(in.Changes) > actionCriteriaMax {
		return CriteriaProposal{}, criterionRejected(rejBatchSize)
	}
	if strings.TrimSpace(in.Reason) == "" {
		return CriteriaProposal{}, criterionRejected(rejReasonRequired)
	}
	byID := map[string]ActionCriterion{}
	for _, c := range cur {
		byID[c.ID] = c
	}
	changes := make([]ProposalChange, 0, len(in.Changes))
	ops := make([]CriteriaOp, 0, len(in.Changes))
	for _, ch := range in.Changes {
		switch ch.Op {
		case criteriaOpAdd:
			if ch.Title == nil {
				return CriteriaProposal{}, criterionRejected(rejTitleRequired)
			}
			if ch.ID != "" {
				return CriteriaProposal{}, criterionRejected(rejOpMisused) // 新增的条件编号由云鸢生成，不要自己给 id
			}
			// 编号在申请时就定下，同意时不会因为重新生成而与用户看到的清单对不上。
			ch.ID = newCriterionID()
		case criteriaOpEdit, criteriaOpRemove, proposalOpReorder:
			old, ok := byID[ch.ID]
			if !ok || ch.ID == "" {
				return CriteriaProposal{}, errCriterionNotFound
			}
			ch.FromTitle, ch.FromDetail = old.Title, old.Detail
			so := old.SortOrder
			ch.FromSortOrder = &so
			if ch.Op == proposalOpReorder && (ch.SortOrder == nil || ch.Title != nil || ch.Detail != nil) {
				return CriteriaProposal{}, criterionRejected(rejOpMisused)
			}
			if ch.Op == criteriaOpEdit && ch.Title == nil && ch.Detail == nil && ch.SortOrder == nil {
				return CriteriaProposal{}, criterionRejected(rejNothingToChange)
			}
			if ch.Op == criteriaOpRemove && (ch.Title != nil || ch.Detail != nil || ch.SortOrder != nil) {
				return CriteriaProposal{}, criterionRejected(rejOpMisused)
			}
		default:
			return CriteriaProposal{}, criterionRejected(rejOpInvalid)
		}
		changes = append(changes, ch)
		ops = append(ops, ch.criteriaOp())
	}
	if _, _, _, err := applyCriteriaOps(cur, ops, in.Owner, in.TaskID, writerDecision, id, now); err != nil {
		return CriteriaProposal{}, err
	}
	return CriteriaProposal{
		ID: id, Owner: in.Owner, TaskID: in.TaskID, ProposerSession: in.ProposerSession, ProposerCredential: in.ProposerCredential, ProposerName: in.ProposerName, MachineID: in.MachineID,
		Reason: strings.TrimSpace(in.Reason), Changes: changes, CriteriaRevAt: rev,
		Status: decisionPending, CreatedAt: now, ExpiresAt: now.Add(proposalTTL),
	}, nil
}

// proposalOps 是同意时要应用的整批改动。
func proposalOps(p CriteriaProposal) []CriteriaOp {
	ops := make([]CriteriaOp, 0, len(p.Changes))
	for _, ch := range p.Changes {
		ops = append(ops, ch.criteriaOp())
	}
	return ops
}

// decideProposal 决定一次处理的走向，不动存储：
//
//	(nil, false)    早就结束了：什么都不做，回现状
//	(&p, true)      p 是处理后的样子（pending → 结束态）；agree 且 apply=true 时调用方还要应用改动
//
// 到期的 pending 不论来的是什么动作，都先落成 expired（同意也不应用：用户看到的清单已经过期了）。
func decideProposal(p CriteriaProposal, in CriteriaProposalResolve, curRev int64, taskEnded bool) (out CriteriaProposal, changed bool, apply bool) {
	if !p.pending() {
		return p, false, false
	}
	now := in.Now.UTC().Truncate(time.Millisecond)
	p = cloneProposal(p)
	p.ResolvedAt = &now
	p.ResolvedVia = in.Via
	if !now.Before(p.ExpiresAt) || in.Action == proposalActExpire {
		p.Status, p.ResolvedBy, p.ResolvedVia = decisionExpired, decisionByRelay, "deadline"
		return p, true, false
	}
	// 同意时行动已经结束（锁内读到的现状）：申请没有意义了，按撤下落定，不改条件。
	if in.Action == proposalActAgree && in.RequireWritable && taskEnded {
		p.Status, p.ResolvedBy, p.ResolvedVia = decisionWithdrawn, decisionByRelay, "task_ended"
		return p, true, false
	}
	switch in.Action {
	case proposalActWithdraw:
		p.Status, p.ResolvedBy = decisionWithdrawn, in.By
		return p, true, false
	case proposalActReject:
		p.Status, p.Outcome, p.Answer, p.ResolvedBy = decisionAnswered, proposalOutcomeRejected, in.Answer, in.By
		return p, true, false
	case proposalActAgree:
		p.Status, p.Answer, p.ResolvedBy = decisionAnswered, in.Answer, in.By
		if curRev != p.CriteriaRevAt {
			p.Outcome = proposalOutcomeStale
			return p, true, false
		}
		p.Outcome = proposalOutcomeApplied
		return p, true, true
	}
	return p, false, false
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

func (s *memActionDossierStore) proposals() map[string]CriteriaProposal {
	o := s.ov()
	if o.proposals == nil {
		o.proposals = map[string]CriteriaProposal{}
	}
	return o.proposals
}

func (s *memActionDossierStore) CreateCriteriaProposal(ctx context.Context, in CriteriaProposalCreate) (CriteriaProposalCreateResult, error) {
	return s.createCriteriaProposalCA2(ctx, in)
}

func (s *memActionDossierStore) GetCriteriaProposal(_ context.Context, owner, id string) (CriteriaProposal, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.proposals()[id]
	if !ok || p.Owner != owner {
		return CriteriaProposal{}, false, nil
	}
	return cloneProposal(p), true, nil
}

func (s *memActionDossierStore) ListCriteriaProposals(_ context.Context, owner string, pendingOnly bool, limit int) ([]CriteriaProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []CriteriaProposal{}
	for _, p := range s.proposals() {
		if p.Owner == owner && (!pendingOnly || p.pending()) {
			out = append(out, cloneProposal(p))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memActionDossierStore) DueCriteriaProposals(_ context.Context, now time.Time, limit int) ([]CriteriaProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []CriteriaProposal{}
	for _, p := range s.proposals() {
		if p.pending() && !now.Before(p.ExpiresAt) {
			out = append(out, cloneProposal(p))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memActionDossierStore) ResolveCriteriaProposal(ctx context.Context, in CriteriaProposalResolve) (CriteriaProposalResolveResult, error) {
	return s.resolveCriteriaProposalCA2(ctx, in)
}
