package relay

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

// ── 关键变更的一次性授权─────────────────────────────────────────
//
// 缘由（2026-09-03 生产实撞，行动 ap_ac04cedb）：领队把「对齐发布分支」那一步声明成
// `["workspaceWrite","destructive"]`，派发前被 unattendedScopeGate 判 unattended_needs_human
// 拦下，行动停在等人。而界面给的三个选项是「换个方式办 / 我调整过了，现在再试一次 /
// 结束这个行动」——**没有一个是「我批准，去做」**。
//
// owner 的话：「这很奇怪，如果我想让 AI 帮我发布呢？那咋整？」「它不应该是一个获取授权的
// 过程么？为什么变成了断头路？」
//
// 「关键变更必须人拍板」这条红线没有错，错的是它落地成了「关键变更一律做不了」：
// permanentWaitReason() 把 needs_human 判为永久阻塞，而仓里那套 approvals_pending 按
// session_id / machine_id 索引，是给 PTY 会话用的，行动这条无人值守链路一行都没接。
// 挡住的正是产品的核心场景。
//
// 于是有了这张授权：**用户点头这件事本身**成为一个持久事实。
//
// 🔴 它必须是**窄**的，三个维度缺一不可：
//
//   - 这一场行动（ProjectID）—— 换一场重新问；
//   - 这一步（NodeID）—— 换一步重新问；
//   - 这一组动作面（ScopesKey）—— 动作面变大重新问。
//
// 三者任一不同就是另一把授权，查不到即等于没有。这不是保守：一次「同意发布」如果能覆盖
// 之后所有的发布，那它就不是授权，是把红线永久拆掉了。

const (
	// ActionScopeGrantApproved：用户点了头。
	ActionScopeGrantApproved = "approved"
	// ActionScopeGrantRejected：用户明确拒绝。
	//
	// 🔴 拒绝也要落库，且与「没问过」严格分开：领队下一轮要能读到「这一步被拒了」
	// 并据此重新安排或收口。不落的话，下一轮推进会原样再问一次同一件事——
	// 用户拒绝过的东西被反复端到他面前，那是最快耗尽信任的一种做法。
	ActionScopeGrantRejected = "rejected"
)

// ActionScopeGrant 是用户对**某一场行动的某一步的某一组动作面**的一次表态。
type ActionScopeGrant = ext.ActionScopeGrant

// ActionScopeGrantRepo 是这张授权的持久面。
type ActionScopeGrantRepo interface {
	// PutActionScopeGrant 落一次表态。同一把键重复落是幂等的（用户点两次不产生两条）。
	PutActionScopeGrant(context.Context, ActionScopeGrant) (ActionScopeGrant, error)
	// FindActionScopeGrant 按三维键点查。找不到 = 没问过或问的不是这一组。
	FindActionScopeGrant(
		ctx context.Context,
		owner, projectID, nodeID, scopesKey string,
	) (ActionScopeGrant, bool, error)
	// ConsumeActionScopeGrant 把一把已批准的授权标记为用掉。
	//
	// 返回是否真的由本次调用消费掉——并发下只有一个能拿到 true，剩下的看到 false。
	// 这是「批准之后只能做一次」那条不变量的落点，不能靠调用方自觉。
	ConsumeActionScopeGrant(
		ctx context.Context,
		owner, projectID, nodeID, scopesKey string,
		now time.Time,
	) (bool, error)
	// ListActionScopeGrants 列出这场行动下的全部表态，按时间升序。审计与投影用。
	ListActionScopeGrants(
		ctx context.Context,
		owner, projectID string,
		limit int,
	) ([]ActionScopeGrant, error)
}

// actionScopesKey 把一组动作面压成稳定指纹。
//
// 🔴 排序之后再连：领队两轮给出的顺序未必一样，而「同一组动作面」在语义上与顺序无关。
// 不排序就会出现「明明批过、下一轮却查不到」——用户被同一件事问第二次，
// 而每一层看起来都正常。
func actionScopesKey(scopes []string) string {
	normalized := wire.NormalizeActionScopes(scopes)
	if len(normalized) == 0 {
		return ""
	}
	sorted := append([]string(nil), normalized...)
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

func normalizeActionScopeGrant(grant *ActionScopeGrant) bool {
	grant.Owner = strings.TrimSpace(grant.Owner)
	grant.ProjectID = strings.TrimSpace(grant.ProjectID)
	grant.NodeID = strings.TrimSpace(grant.NodeID)
	grant.DecidedBy = strings.TrimSpace(grant.DecidedBy)
	// 这张表**只**记关键变更的授权，所以键在这里就收敛成关键变更子集。
	//
	// 约束挂在仓储入口，不挂在某个调用方身上： 上落库那一头传的是问话参数里的
	// 子集、查询那一头算的是节点声明的全集，两把键永远对不上——owner 点了「我批准」，
	// 行动一个字没动（生产行动 ap_d84bfc11）。把归一放在这里，谁传什么进来都对得上；
	// 放在调用方那里，换一条承载就整个消失。
	grant.Scopes = wire.CriticalActionScopes(grant.Scopes)
	grant.ScopesKey = actionScopesKey(grant.Scopes)
	if grant.ScopesKey == "" {
		// 一组里一项关键变更都没有 → 根本不需要这把授权，落它是调用方搞错了。
		return false
	}
	if !ids.ValidOpaqueID(grant.Owner, 191) ||
		!ids.ValidOpaqueID(grant.ProjectID, 64) ||
		!ids.ValidOpaqueID(grant.NodeID, 64) ||
		!ids.ValidOpaqueID(grant.DecidedBy, 191) {
		return false
	}
	switch grant.Decision {
	case ActionScopeGrantApproved, ActionScopeGrantRejected:
	default:
		return false
	}
	if grant.DecidedAt.IsZero() {
		return false
	}
	grant.DecidedAt = grant.DecidedAt.UTC()
	if !grant.ConsumedAt.IsZero() {
		grant.ConsumedAt = grant.ConsumedAt.UTC()
	}
	return true
}

func actionScopeGrantIndex(owner, projectID, nodeID, scopesKey string) string {
	return owner + "\x00" + projectID + "\x00" + nodeID + "\x00" + scopesKey
}

func (r *memActionRuntimeRepo) PutActionScopeGrant(
	_ context.Context,
	grant ActionScopeGrant,
) (ActionScopeGrant, error) {
	if !normalizeActionScopeGrant(&grant) {
		return ActionScopeGrant{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := actionScopeGrantIndex(grant.Owner, grant.ProjectID, grant.NodeID, grant.ScopesKey)
	if existing, found := r.scopeGrants[key]; found {
		// 已经表过态就不改写：一次批准不能被后来的一次调用悄悄翻成拒绝，反之亦然。
		// 用户要改主意走的是新一轮提问，那会是另一次表态。
		return existing, nil
	}
	if grant.CreatedAt.IsZero() {
		grant.CreatedAt = time.Now().UTC()
	}
	r.scopeGrants[key] = grant
	return grant, nil
}

func (r *memActionRuntimeRepo) FindActionScopeGrant(
	_ context.Context,
	owner, projectID, nodeID, scopesKey string,
) (ActionScopeGrant, bool, error) {
	if strings.TrimSpace(scopesKey) == "" {
		return ActionScopeGrant{}, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	grant, found := r.scopeGrants[actionScopeGrantIndex(owner, projectID, nodeID, scopesKey)]
	return grant, found, nil
}

func (r *memActionRuntimeRepo) ConsumeActionScopeGrant(
	_ context.Context,
	owner, projectID, nodeID, scopesKey string,
	now time.Time,
) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := actionScopeGrantIndex(owner, projectID, nodeID, scopesKey)
	grant, found := r.scopeGrants[key]
	if !found || grant.Decision != ActionScopeGrantApproved || !grant.ConsumedAt.IsZero() {
		return false, nil
	}
	grant.ConsumedAt = now.UTC()
	r.scopeGrants[key] = grant
	return true, nil
}

func (r *memActionRuntimeRepo) ListActionScopeGrants(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]ActionScopeGrant, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ActionScopeGrant, 0)
	for _, grant := range r.scopeGrants {
		if grant.Owner == owner && grant.ProjectID == projectID {
			out = append(out, grant)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DecidedAt.Equal(out[j].DecidedAt) {
			return out[i].NodeID < out[j].NodeID
		}
		return out[i].DecidedAt.Before(out[j].DecidedAt)
	})
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
