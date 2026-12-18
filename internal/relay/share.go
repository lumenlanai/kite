package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// 机器分享：owner 自主把「以自己身份在这台机上 pair-programming 的权」交给信任的人。
// 分享是**独立授权层**——绝不改 machine_tokens.Owner（破坏 BindOwner 防夺取语义）。落地 = 降级 B：
// account 零改造，承接键 = phone（被邀请者首登当下 /v1/me 返回的 user_id 认领），全在 kite 仓自闭环。
//
// 诚实框架（不可违反）：目录限制 = 软引导，不是安全墙——拦得住 kite 文件 API / 会话默认 CWD，
// 拦不住 agent 自带 bash（cat ~/.ssh/id_rsa 仍可能，AC-9 钉死为已知设计行为）。

// ShareStatus 是 grant 状态机的态。
type ShareStatus = ext.ShareStatus

const (
	ShareStatusPending   ShareStatus = ext.ShareStatusPending // 已建未承接（知情同意 + 邀请承接埋点）
	ShareStatusActive    ShareStatus = ext.ShareStatusActive  // 已承接生效
	ShareStatusRevoked   ShareStatus = "revoked"              // 分享者撤销（终态）
	ShareStatusExpired   ShareStatus = "expired"              // 到期 sweeper 标记（终态）
	ShareStatusSuspended ShareStatus = "suspended"            // owner 会员 expired 挂起（不删，补缴恢复）
)

// ShareGrant 是 machine_shares 一行（grant 主表）。
type ShareGrant struct {
	ID             string       `json:"id"`
	MachineID      string       `json:"machineId"`
	SharerAccount  string       `json:"sharerAccount"`
	SharerPhone    string       `json:"sharerPhone"` // 分享者手机号（best-effort 捕获，供 grantee 徽标「来自 xxx」）
	GranteePhone   string       `json:"granteePhone"`
	GranteeAccount string       `json:"granteeAccount"`
	Scope          MachineScope `json:"scope"`
	Status         ShareStatus  `json:"status"`
	ExpiresAt      *time.Time   `json:"expiresAt,omitempty"`
	CreatedAt      time.Time    `json:"createdAt"`
	AcceptedAt     *time.Time   `json:"acceptedAt,omitempty"`
	Revoked        bool         `json:"revoked"`
}

// ShareInvite 是 machine_share_invites 一行（pending 邀请链接，DB 只存 token sha256 hash）。
type ShareInvite = ext.ShareInvite

// ShareRepo 是 grant + invite 的持久层（仿 Authn/ArchiveRepo「接口 + 实现 + nil 内存兜底」）。
// 热路径（machineVisibleTo / effectiveScope）不直读 repo——shareStore 在其上维护内存索引（仿 registry）。
type ShareRepo interface {
	// ListLiveGrants 取所有非终态 grant（pending/active/suspended），供 shareStore.Hydrate 回填内存索引。
	ListLiveGrants(ctx context.Context) ([]ShareGrant, error)
	SaveGrant(ctx context.Context, g ShareGrant) error // upsert by id
	ClaimGrant(ctx context.Context, id, claimer string, now time.Time) (bool, error)
	SaveInvite(ctx context.Context, in ShareInvite) error
	GetInviteByHash(ctx context.Context, hash string) (*ShareInvite, bool, error)
	InvitesForShare(ctx context.Context, shareID string) ([]ShareInvite, error)
	// TryClaimInvite 原子占用一枚邀请（[ should-fix，0024「承接是事务」）：条件 UPDATE
	// used_count+1 + 回填 claimed_by/at，**当且仅当**未撤销 / 未用满 / 未过期。返回是否本次抢占成功
	// （并发同号承接只一个 true，其余 false → 调用方回 410）。
	TryClaimInvite(ctx context.Context, tokenHash, claimer string, now time.Time) (bool, error)
}

// ─────────────────────────── 内存兜底实现 ───────────────────────────

// memShareRepo 是无 DB（dev / 单测）时的内存兜底仓。重启即丢，但链路通。
type memShareRepo struct {
	mu      sync.RWMutex
	grants  map[string]ShareGrant  // id → grant
	invites map[string]ShareInvite // tokenHash → invite
}

func newMemShareRepo() *memShareRepo {
	return &memShareRepo{grants: map[string]ShareGrant{}, invites: map[string]ShareInvite{}}
}

func (m *memShareRepo) ListLiveGrants(_ context.Context) ([]ShareGrant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []ShareGrant
	for _, g := range m.grants {
		if g.Revoked {
			continue
		}
		switch g.Status {
		case ShareStatusPending, ShareStatusActive, ShareStatusSuspended:
			out = append(out, g)
		}
	}
	return out, nil
}

// ClaimGrant binds an unclaimed grant once; competing accounts cannot overwrite it.
func (m *memShareRepo) ClaimGrant(_ context.Context, id, claimer string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[id]
	if !ok || g.Revoked || g.Status != ShareStatusPending || g.GranteeAccount != "" || (g.ExpiresAt != nil && !now.Before(*g.ExpiresAt)) {
		return false, nil
	}
	g.GranteeAccount, g.Status, g.AcceptedAt = claimer, ShareStatusActive, &now
	m.grants[id] = g
	return true, nil
}

func (m *memShareRepo) SaveGrant(_ context.Context, g ShareGrant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grants[g.ID] = g
	return nil
}

func (m *memShareRepo) SaveInvite(_ context.Context, in ShareInvite) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invites[in.TokenHash] = in
	return nil
}

func (m *memShareRepo) GetInviteByHash(_ context.Context, hash string) (*ShareInvite, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	in, ok := m.invites[hash]
	if !ok {
		return nil, false, nil
	}
	cp := in
	return &cp, true, nil
}

func (m *memShareRepo) InvitesForShare(_ context.Context, shareID string) ([]ShareInvite, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []ShareInvite
	for _, in := range m.invites {
		if in.ShareID == shareID {
			out = append(out, in)
		}
	}
	return out, nil
}

func (m *memShareRepo) TryClaimInvite(_ context.Context, hash, claimer string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, ok := m.invites[hash]
	if !ok || in.Revoked || now.After(in.ExpiresAt) || in.UsedCount >= in.MaxUses {
		return false, nil
	}
	in.UsedCount++
	in.ClaimedBy = claimer
	cp := now
	in.ClaimedAt = &cp
	m.invites[hash] = in
	return true, nil
}

// ─────────────────────────── 内存索引 + 写穿层 ───────────────────────────

// shareStore 在 ShareRepo 上维护 grant 内存索引（仿 registry）：热路径（machineVisibleTo /
// effectiveScope）只读内存、O(1)~O(小)；变更写穿 repo + 更新内存。invite 走 repo（claim 冷路径）。
type shareStore struct {
	mu     sync.RWMutex
	repo   ShareRepo
	grants map[string]ShareGrant // id → grant（仅非终态：pending/active/suspended 进内存）
}

func newShareStore(repo ShareRepo) *shareStore {
	if repo == nil {
		repo = newMemShareRepo()
	}
	return &shareStore{repo: repo, grants: map[string]ShareGrant{}}
}

// Hydrate 启动回填非终态 grant 进内存索引（relay 重启不丢分享授权，[plan 红线 G1]）。
func (s *shareStore) Hydrate(ctx context.Context) error {
	rows, err := s.repo.ListLiveGrants(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range rows {
		s.grants[g.ID] = g
	}
	return nil
}

// putLocked 更新内存索引：终态（revoked/expired）从内存剔除，非终态留存。
func (s *shareStore) putLocked(g ShareGrant) {
	if g.Revoked || g.Status == ShareStatusRevoked || g.Status == ShareStatusExpired {
		delete(s.grants, g.ID)
		return
	}
	s.grants[g.ID] = g
}

// SaveGrant 写穿：先持久化（失败不改内存，保一致），成功再更新内存索引。
func (s *shareStore) SaveGrant(ctx context.Context, g ShareGrant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.repo.SaveGrant(ctx, g); err != nil {
		return err
	}
	s.putLocked(g)
	return nil
}

func (s *shareStore) saveTeamGrant(ctx context.Context, grant ShareGrant) (ShareGrant, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.grants {
		if old.SharerAccount == grant.SharerAccount && old.GranteeAccount == grant.GranteeAccount &&
			old.MachineID == grant.MachineID && old.Status == ShareStatusActive && !old.Revoked {
			return old, false, nil
		}
	}
	if err := s.repo.SaveGrant(ctx, grant); err != nil {
		return ShareGrant{}, false, err
	}
	s.putLocked(grant)
	return grant, true, nil
}

// MutateGrant reads the latest persisted/indexed grant while holding the same
// lock as ClaimGrant. Callers must not write a previously fetched snapshot back.
// A failed save leaves the authorization index unchanged; successful revocation
// returns the current bound account so the caller can disconnect it after commit.
func (s *shareStore) MutateGrant(ctx context.Context, id string, change func(*ShareGrant) bool) (ShareGrant, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[id]
	if !ok || !change(&g) {
		return g, false, nil
	}
	if err := s.repo.SaveGrant(ctx, g); err != nil {
		return g, false, err
	}
	s.putLocked(g)
	return g, true, nil
}

// ClaimGrant persists the binding with CAS before changing the authorization index.
func (s *shareStore) ClaimGrant(ctx context.Context, id, claimer string, now time.Time) (ShareGrant, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, exists := s.grants[id]
	if !exists || claimer == "" || g.Revoked || (g.ExpiresAt != nil && !now.Before(*g.ExpiresAt)) {
		return g, false, nil
	}
	if g.Status == ShareStatusActive {
		return g, g.GranteeAccount == claimer, nil
	}
	if g.Status != ShareStatusPending || g.GranteeAccount != "" {
		return g, false, nil
	}
	ok, err := s.repo.ClaimGrant(ctx, id, claimer, now)
	if err != nil || !ok {
		return g, false, err
	}
	g.GranteeAccount, g.Status, g.AcceptedAt = claimer, ShareStatusActive, &now
	s.putLocked(g)
	return g, true, nil
}

// GetGrant 取内存中的非终态 grant（终态不在内存——撤销/到期后从 repo 查，本方法返回 false）。
func (s *shareStore) GetGrant(id string) (ShareGrant, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	g, ok := s.grants[id]
	return g, ok
}

// ActiveGrant 返回 grantee 在某机的 active grant（热路径，effectiveScope/可见性用）。
func (s *shareStore) ActiveGrant(granteeAccount, machineID string) (ShareGrant, bool) {
	granteeAccount = strings.TrimSpace(granteeAccount)
	if granteeAccount == "" {
		return ShareGrant{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, g := range s.grants {
		if g.Status == ShareStatusActive && !g.Revoked &&
			g.GranteeAccount == granteeAccount && g.MachineID == machineID {
			return g, true
		}
	}
	return ShareGrant{}, false
}

// MachineIDsForGrantee 返回 grantee 经 active grant 可见的机器 ID 集（machineVisibleTo / 读过滤叠加用）。
func (s *shareStore) MachineIDsForGrantee(granteeAccount string) map[string]struct{} {
	granteeAccount = strings.TrimSpace(granteeAccount)
	out := map[string]struct{}{}
	if granteeAccount == "" {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, g := range s.grants {
		if g.Status == ShareStatusActive && !g.Revoked && g.GranteeAccount == granteeAccount {
			out[g.MachineID] = struct{}{}
		}
	}
	return out
}

// ActiveGrantsForMachine 返回某机当前 active grant（撤销断连 / 改 scope 重过滤遍历用）。
func (s *shareStore) ActiveGrantsForMachine(machineID string) []ShareGrant {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ShareGrant
	for _, g := range s.grants {
		if g.Status == ShareStatusActive && !g.Revoked && g.MachineID == machineID {
			out = append(out, g)
		}
	}
	return out
}

// GrantsBySharer 返回某分享者发出的全部非终态 grant（管理面 SharedByMeList 用，按创建时间倒序）。
func (s *shareStore) GrantsBySharer(sharer string) []ShareGrant {
	sharer = strings.TrimSpace(sharer)
	s.mu.RLock()
	out := make([]ShareGrant, 0)
	for _, g := range s.grants {
		if g.SharerAccount == sharer {
			out = append(out, g)
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// PendingGrantsByPhone 返回某手机号待承接（pending 且未回填 account）的 grant（首登 /v1/me phone 匹配认领用）。
func (s *shareStore) PendingGrantsByPhone(phone string) []ShareGrant {
	phone = strings.TrimSpace(phone)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ShareGrant
	if phone == "" {
		return out
	}
	for _, g := range s.grants {
		if g.Status == ShareStatusPending && !g.Revoked && g.GranteeAccount == "" && g.GranteePhone == phone {
			out = append(out, g)
		}
	}
	return out
}

// PendingGrantForMachinePhone 查某机 + 某号是否已有未终态 grant（去重，防同号重复分享同机）。
func (s *shareStore) PendingGrantForMachinePhone(machineID, phone string) (ShareGrant, bool) {
	phone = strings.TrimSpace(phone)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, g := range s.grants {
		if g.MachineID == machineID && g.GranteePhone == phone && !g.Revoked &&
			(g.Status == ShareStatusPending || g.Status == ShareStatusActive || g.Status == ShareStatusSuspended) {
			return g, true
		}
	}
	return ShareGrant{}, false
}

// CountPendingBySharer 统计某分享者当前 pending 邀请数（封顶用）。
func (s *shareStore) CountPendingBySharer(sharer string) int {
	sharer = strings.TrimSpace(sharer)
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, g := range s.grants {
		if g.SharerAccount == sharer && g.Status == ShareStatusPending && !g.Revoked {
			n++
		}
	}
	return n
}

// LiveGrantsSnapshot 拷贝全部非终态 grant（sweeper 扫到期用，避免持锁回调）。
func (s *shareStore) LiveGrantsSnapshot() []ShareGrant {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ShareGrant, 0, len(s.grants))
	for _, g := range s.grants {
		out = append(out, g)
	}
	return out
}

// invite 委托 repo（冷路径）。
func (s *shareStore) SaveInvite(ctx context.Context, in ShareInvite) error {
	return s.repo.SaveInvite(ctx, in)
}
func (s *shareStore) GetInviteByHash(ctx context.Context, hash string) (*ShareInvite, bool, error) {
	return s.repo.GetInviteByHash(ctx, hash)
}
func (s *shareStore) InvitesForShare(ctx context.Context, shareID string) ([]ShareInvite, error) {
	return s.repo.InvitesForShare(ctx, shareID)
}
func (s *shareStore) TryClaimInvite(ctx context.Context, hash, claimer string, now time.Time) (bool, error) {
	return s.repo.TryClaimInvite(ctx, hash, claimer, now)
}

// ─────────────────────────── effectiveScope 单一收口（P0-B1）───────────────────────────

// effectiveScope 是会话起始 / 文件 / dirlist 取 scope 的**唯一收口**（CI 红线守护）。
//   - actor 是 owner / dev 逃生 / 无主机器 → 返回 token.Scope（原样，与既有语义一致）；
//   - actor 是 grantee（命中 active grant）→ 返回 grant.scope ∩ token.scope（取交集，grant 永不放大 owner scope）。
//
// effectiveScope **不是身份授权闸**（授权由 ownsMachine / machineVisibleTo 先拦），但它是 active
// credential 与 scope 的执行闸。bool=true 表示已得到可执行 scope（空 scope=明确不限）；已归属机器
// 没有 active token 返回 false。只有已确认 owner 为空的 bootstrap 才可在无 token 时返回空 scope,true。
// error 必须由每个调用点显式 fail-close，禁止折叠成「无 scope=不限」。
// defaultAgentFor 返回该机在「机器设置」里持久化的默认 agent（scope.DefaultAgent，[B9 真机验反馈]）；
// 无 token 记录 / 未设 → ""。委派 / 起会话未指定 agent 时的回落来源（仍空则 daemon 兜底 claude）。
func (a *App) defaultAgentFor(machineID string) string {
	if scope, ok, err := lookupMachineScope(a.authn, machineID); err == nil && ok {
		return strings.TrimSpace(scope.DefaultAgent)
	}
	return ""
}

func (a *App) effectiveScope(actor, machineID string) (MachineScope, bool, error) {
	tokenScope, hasToken, scopeErr := lookupMachineScope(a.authn, machineID)
	if scopeErr != nil {
		return MachineScope{}, false, scopeErr
	}
	actor = strings.TrimSpace(actor)
	owner, owned, ownerErr := lookupMachineOwner(a.authn, machineID)
	if ownerErr != nil {
		return MachineScope{}, false, ownerErr
	}
	if a.hasTeamPolicy() && !owned {
		return MachineScope{}, false, nil
	}
	if !hasToken {
		if !owned {
			return MachineScope{}, true, nil // confirmed bootstrap: explicit unrestricted scope
		}
		return MachineScope{}, false, nil // revoked/removed owner identity: no executable credential
	}
	if isDevEscapeActor(actor) || !owned || owner == actor {
		return tokenScope, true, nil
	}
	// 非 owner：命中 active grant → grant.scope ∩ token.scope（真双重收窄）。
	grant, ok, err := a.activeShareGrant(actor, machineID)
	if err != nil {
		return MachineScope{}, false, err
	}
	if ok {
		return intersectScope(grant.Scope, tokenScope), true, nil
	}
	// 分享可能在入口可见性检查后撤销/到期；这里必须再次失败关闭，不能恢复机主权限。
	return MachineScope{}, false, nil
}

// intersectScope 求 grant ∩ token 的有效 scope（grantee 永不超出 owner 自己的 token scope）。
//   - agents：空=不限。两者都非空时取交集；交集为空 → 哨兵「__none__」（不匹配任何真 agent = 全拒，fail-closed）。
//   - workspaces：空=不限目录。两者都非空时 = {grant 前缀∈token} ∪ {token 前缀∈grant}（取更深者，等价路径级交集）；
//     交集为空 → 哨兵前缀（不匹配任何真路径 = 全拒，fail-closed）。
func intersectScope(grant, token MachineScope) MachineScope {
	out := MachineScope{}
	switch {
	case len(grant.Agents) == 0:
		out.Agents = append([]string(nil), token.Agents...)
	case len(token.Agents) == 0:
		out.Agents = append([]string(nil), grant.Agents...)
	default:
		for _, ga := range grant.Agents {
			if token.AllowsAgent(ga) {
				out.Agents = append(out.Agents, ga)
			}
		}
		if len(out.Agents) == 0 {
			out.Agents = []string{scopeNoneSentinel}
		}
	}
	switch {
	case len(grant.Workspaces) == 0:
		out.Workspaces = append([]string(nil), token.Workspaces...)
	case len(token.Workspaces) == 0:
		out.Workspaces = append([]string(nil), grant.Workspaces...)
	default:
		seen := map[string]bool{}
		add := func(p string) {
			if !seen[p] {
				out.Workspaces = append(out.Workspaces, p)
				seen[p] = true
			}
		}
		for _, p := range grant.Workspaces {
			if token.AllowsWorkspace(p) {
				add(p)
			}
		}
		for _, p := range token.Workspaces {
			if grant.AllowsWorkspace(p) {
				add(p)
			}
		}
		if len(out.Workspaces) == 0 {
			out.Workspaces = []string{scopeNonePathSentinel}
		}
	}
	return out
}

// scopeNoneSentinel / scopeNonePathSentinel 是「交集为空」哨兵：不匹配任何真实 agent / 路径 → 全拒（fail-closed）。
const (
	scopeNoneSentinel     = "\x00__kite_none__"
	scopeNonePathSentinel = "\x00__kite_none__/"
)

// ─────────────────────────── 工具 ───────────────────────────

// newShareToken 生成邀请明文 token（32 字节 CSPRNG，base64url 无填充，不可猜）。
func newShareToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("kite: 无法生成分享 token: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// hashShareToken 求明文 token 的 sha256 hex（DB 只存 hash，泄库不可反推）。
func hashShareToken(plain string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
	return hex.EncodeToString(sum[:])
}

// newShareID / 不可预测的 grant id。
func newShareID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "shr_" + hex.EncodeToString(b[:])
}

// maskPhone 脱敏手机号：11 位 → 139****8888；其余长度尽量保留首尾。空 → ""。
func maskPhone(p string) string {
	p = strings.TrimSpace(p)
	r := []rune(p)
	if len(r) <= 4 {
		return p
	}
	if len(r) == 11 {
		return string(r[:3]) + "****" + string(r[7:])
	}
	keepHead := 3
	keepTail := 2
	if len(r) < keepHead+keepTail+1 {
		keepHead, keepTail = 1, 1
	}
	return string(r[:keepHead]) + strings.Repeat("*", 4) + string(r[len(r)-keepTail:])
}

// normalizePhone 归一手机号（去空白 / 去 +86 前缀 / 去分隔符），便于承接时按号匹配。
func normalizePhone(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, " ", "")
	p = strings.ReplaceAll(p, "-", "")
	p = strings.TrimPrefix(p, "+86")
	p = strings.TrimPrefix(p, "86")
	return p
}

// isLikelyMobile 粗校手机号格式（11 位数字，1 开头）。前端已校，relay 二次兜底。
func isLikelyMobile(p string) bool {
	if len(p) != 11 || p[0] != '1' {
		return false
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (a *App) activeShareGrant(actor, machine string) (ShareGrant, bool, error) {
	if a.shares == nil {
		return ShareGrant{}, false, nil
	}
	grant, found := a.shares.ActiveGrant(actor, machine)
	if !found {
		return grant, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	allowed, err := a.teamPolicy().ShareGrantAllowed(ctx, machine, grant.SharerAccount, grant.GranteeAccount)
	return grant, allowed, err
}
