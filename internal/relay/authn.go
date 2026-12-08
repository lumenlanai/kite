package relay

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/workspacepath"
	"github.com/lumenlanai/kite/wire"
)

// per-machine token：relay = RCE 级信任边界，token 是接入凭证（D7]、[architecture ]）。
// 每枚 token 绑定一台机器 + scope（允许的 agent / 工作区前缀），可按机器吊销。
//
// Phase 0 用内存实现 + 接口分层（便于后续换 RDS 落库，[architecture ]）。

var (
	// ErrTokenInvalid 表示 token 不存在 / 已吊销 / 不匹配 —— **凭证本身的确定性否定判断**。
	// 只有它才该让 daemon 收 401 去清凭证重新授权。
	ErrTokenInvalid = errors.New("kite: token 无效或已吊销")

	// ErrAuthUnavailable 表示**校验后端不可用**（DB 查询失败 / 密文解不开 …）：我们答不出这枚
	// token 到底有没有效，**绝不是**「token 无效」。调用方须回 503（可重试），不得回 401。
	//
	// 为什么单列（2026-07-17 dev-pc-01 事故根因）：原实现把「查不到」与「查询失败」一律归成
	// ErrTokenInvalid（注释写「不存在 / 查询失败一律按无效（不泄露存在性）」）→ 一次瞬时 DB 抖动
	// 就让 relay 对着**完全有效**的 token 回 401 → daemon 收 401 即清本机凭证（不可逆）→ 无 refresh
	// 时回落交互式设备授权 → 凌晨无人点批准 → device_code 每 10 分钟过期一轮，机器永久搁浅。
	// 事后查库：该机 token revoked=0/removed=0 始终有效，relay 侧从未吊销过——纯属误判。
	//
	// 不泄露存在性的初衷仍成立，但它只该管「查得到 vs 查不到」这一对；把**后端故障**也塞进同一个
	// 答案，等于用一次数据库抖动换一台机器永久离线，代价与收益完全不成比例。
	ErrAuthUnavailable = ext.ErrAuthUnavailable
)

// MachineScope 限定一枚 token 能驱动哪些 agent、碰哪些工作区前缀。
type MachineScope ext.MachineScope

// AllowsAgent 检查可驱动的智能体。终端和自定义智能体由各入口检查归属、
// 本机终端状态，以及智能体发起时所需的终端授权。
func (s MachineScope) AllowsAgent(agent string) bool {
	if agent == wire.SessionKindShell || strings.HasPrefix(agent, "custom:") {
		return true
	}
	if len(s.Agents) == 0 {
		return true
	}
	for _, a := range s.Agents {
		if strings.EqualFold(a, wire.SessionKindShell) || strings.EqualFold(a, wire.ScopeAgentShell) {
			continue
		}
		if strings.EqualFold(a, agent) {
			return true
		}
	}
	return false
}

// AgentShellAllowed requires an explicit grant on this machine's scope.
func (s MachineScope) AgentShellAllowed() bool {
	return slices.Contains(s.Agents, wire.ScopeAgentShell)
}

// AllowsWorkspace 报告 scope 是否允许该工作区路径（词法清理后的目录边界匹配）。
// 跨平台归一：Unix / Windows 盘符 / UNC 都须是绝对路径；反斜杠→正斜杠；Windows 大小写不敏感；
// path.Clean 吃掉 . / .. 后再比较，防 `/allowed/../sibling` 借原始字符串前缀越权。
//
// 传入 ws 为空串**显式拒**（旧 HasPrefix("") 永真会放行空工作区，
// 让 daemon 落到错默认）。注意这与 scope.Workspaces 为空=「不限目录」的开放语义正交——
// 后者是 scope 级开放，仅在传入 ws 非空时生效；传入空 ws 一律拒，两件事不混。
func (s MachineScope) AllowsWorkspace(ws string) bool {
	return ext.MachineScope(s).AllowsWorkspace(ws)
}

// cleanPortableWorkspacePath 做不依赖 relay 宿主 OS 的路径词法规范化。它只接受三类绝对路径：
// Unix `/x`、Windows `C:/x`、UNC `//server/share/x`；盘符相对路径 `C:x` 与普通相对路径一律拒。
func cleanPortableWorkspacePath(raw string) (string, bool) {
	return workspacepath.Clean(raw)
}

// cleanWorkspacePathKeepingCase 做上面那套清理，但**保留原来的大小写**，并说明这条路径
// 所在的文件系统区不区分大小写。
//
// 拆出来是因为有两个用途，它们对大小写的要求正好相反：
// 判「这条路径在不在授权范围内」必须归一（Windows 不区分大小写，不归一就能靠改大小写绕过），
// 而「把这条路径拿去建目录、显示给用户」必须保留原样——把用户的 `D:\Works\Kite`
// 变成 `d:/works/kite` 发回他自己的机器，是在替他重命名。
func cleanWorkspacePathKeepingCase(raw string) (clean string, caseSensitive, ok bool) {
	return workspacepath.CleanKeepingCase(raw)
}

func portableWorkspaceContains(root, candidate string) bool {
	return workspacepath.Contains(root, candidate)
}

// MachineToken 是一枚已签发的接入凭证。
type MachineToken struct {
	Token     string
	MachineID string
	Owner     string // 入册该机的 account 用户 ID（device flow 入册时绑定；bootstrap / onboard API 可空）
	Scope     MachineScope
	IssuedAt  time.Time
	Revoked   bool
	Removed   bool // 永久移除标记：与 Revoked 正交；置位则 daemon 401 收 reason=removed 停服不复活
}

// Authn 是 per-machine token 的签发 / 校验 / 吊销接口（便于 mock 与换 RDS 实现）。
type Authn interface {
	Issue(machineID string, scope MachineScope) MachineToken
	// Verify 校验明文 token，返回其绑定的机器与 scope；无效返回 ErrTokenInvalid。
	Verify(token string) (MachineToken, error)
	// ScopeOf 返回某机已签发（未吊销）token 的 scope；用于下行命令的 agent/workspace 约束。
	// 该机无有效 token 时返回空 scope（不限）+ false。
	ScopeOf(machineID string) (MachineScope, bool)
	// UpdateScope 改某机有效（未吊销）token 的 scope（免重装放开 agent）。
	// 原 token 不变（不重签），daemon 无需重 enroll；返回是否命中可改的 token（无有效 token → false）。
	// owner 守门在 API 层（patchMachine 复用 guardMachineOwner），此处只负责持久化 scope。
	UpdateScope(machineID string, scope MachineScope) bool
	// BindOwner 把某机的有效 token 绑定到入册它的 account 用户（device flow 入册时调用）。
	// 不转移所有权：已属他人的 token 不被改绑（防夺取，纵深防御）。
	BindOwner(machineID, owner string)
	// OwnerOf 返回某机有效 token 已绑定的 account owner；无主（bootstrap / 未绑定）返回 ""+false。
	// 用于入册 / onboard / 吊销前的所有权守门，防越权操作他人机器。
	OwnerOf(machineID string) (string, bool)
	// Revoke 吊销某机全部有效 token（轮换 / 临时禁用语义）——daemon 下次 401 后可重 enroll 自愈。
	Revoke(machineID string) bool
	// Remove 永久移除某机：吊销其全部 token **并**打 removed 标记。
	// 与 Revoke 的区别在 removed 标记——daemon 重连被 401 时 relay 据此回 reason=removed，
	// daemon 收到后停服不再自动 device flow（不自己复活）。返回是否有 token 被移除。
	Remove(machineID string) bool
	// IsRemovedToken 凭 daemon 出示的（可能已吊销的）token 反查其机器是否被永久移除。
	// 用于接入拒绝时区分 reason（removed vs rotate）；token 不存在 / 未移除均返回 false。
	IsRemovedToken(token string) bool
	List() []MachineToken
	// MachineIDsForOwnerChecked reads only candidate IDs for this owner or bootstrap.
	// Callers still verify durable ownership/grants; revoked ownership remains retained.
	MachineIDsForOwnerChecked(owner string) ([]string, error)
}

// checkedOwnerAuthn is the tri-state owner lookup used at authorization and durable
// notification boundaries.  Authn.OwnerOf is retained for compatibility with older
// low-risk call sites, but it cannot distinguish a truly unowned machine from an
// unavailable database.  Security-sensitive code must use lookupMachineOwner.
type checkedOwnerAuthn interface {
	OwnerOfChecked(machineID string) (owner string, owned bool, err error)
}

type checkedScopeAuthn interface {
	ScopeOfChecked(machineID string) (scope MachineScope, found bool, err error)
}

type checkedScopeUpdater interface {
	UpdateScopeChecked(machineID string, scope MachineScope) (updated bool, err error)
}

type checkedListAuthn interface {
	ListChecked() ([]MachineToken, error)
}

type checkedRevokerAuthn interface {
	RevokeChecked(machineID string) (revoked bool, err error)
}

type checkedRemoverAuthn interface {
	RemoveChecked(machineID string) (removed bool, err error)
}

type checkedOwnedIssuerAuthn interface {
	IssueOwnedChecked(machineID, owner string, scope MachineScope) (MachineToken, error)
}

type checkedOwnerBinderAuthn interface {
	BindOwnerChecked(machineID, owner string) (bound bool, err error)
}

func lookupMachineOwner(authn Authn, machineID string) (string, bool, error) {
	if checked, ok := authn.(checkedOwnerAuthn); ok {
		return checked.OwnerOfChecked(machineID)
	}
	owner, owned := authn.OwnerOf(machineID)
	return owner, owned, nil
}

func lookupMachineScope(authn Authn, machineID string) (MachineScope, bool, error) {
	if checked, ok := authn.(checkedScopeAuthn); ok {
		return checked.ScopeOfChecked(machineID)
	}
	scope, found := authn.ScopeOf(machineID)
	return scope, found, nil
}

// updateMachineScope preserves the difference between a confirmed missing/revoked
// token and an unavailable write backend. Older in-memory/test Authn implementations
// remain source-compatible through the legacy bool fallback.
func updateMachineScope(authn Authn, machineID string, scope MachineScope) (bool, error) {
	if checked, ok := authn.(checkedScopeUpdater); ok {
		return checked.UpdateScopeChecked(machineID, scope)
	}
	return authn.UpdateScope(machineID, scope), nil
}

func lookupMachineTokens(authn Authn) ([]MachineToken, error) {
	if checked, ok := authn.(checkedListAuthn); ok {
		return checked.ListChecked()
	}
	return authn.List(), nil
}

func revokeMachineTokens(authn Authn, machineID string) (bool, error) {
	if checked, ok := authn.(checkedRevokerAuthn); ok {
		return checked.RevokeChecked(machineID)
	}
	return authn.Revoke(machineID), nil
}

func removeMachineTokens(authn Authn, machineID string) (bool, error) {
	if checked, ok := authn.(checkedRemoverAuthn); ok {
		return checked.RemoveChecked(machineID)
	}
	return authn.Remove(machineID), nil
}

// issueOwnedMachineToken atomically persists the credential and its account binding
// when the backend supports it. Production mem/mysql/cache implementations all do;
// the fallback only preserves compatibility with narrow test doubles.
func issueOwnedMachineToken(authn Authn, machineID, owner string, scope MachineScope) (MachineToken, error) {
	if checked, ok := authn.(checkedOwnedIssuerAuthn); ok {
		return checked.IssueOwnedChecked(machineID, owner, scope)
	}
	mt := authn.Issue(machineID, scope)
	authn.BindOwner(machineID, owner)
	return mt, nil
}

func bindMachineOwner(authn Authn, machineID, owner string) (bool, error) {
	if checked, ok := authn.(checkedOwnerBinderAuthn); ok {
		return checked.BindOwnerChecked(machineID, owner)
	}
	authn.BindOwner(machineID, owner)
	boundOwner, bound, err := lookupMachineOwner(authn, machineID)
	return bound && boundOwner == strings.TrimSpace(owner), err
}

// memAuthn 是 Authn 的内存实现。
type memAuthn struct {
	mu     sync.RWMutex
	byTok  map[string]*MachineToken
	now    func() time.Time
	newTok func() string
}

// NewMemAuthn 构建内存 token 库；seed 非空时预置一枚（便于本地拉起 daemon）。
func NewMemAuthn(seedToken, seedMachine string, seedScope MachineScope) *memAuthn {
	a := &memAuthn{
		byTok:  make(map[string]*MachineToken),
		now:    time.Now,
		newTok: newRandomToken,
	}
	if strings.TrimSpace(seedToken) != "" && strings.TrimSpace(seedMachine) != "" {
		a.byTok[seedToken] = &MachineToken{
			Token:     seedToken,
			MachineID: seedMachine,
			Scope:     seedScope,
			IssuedAt:  a.now(),
		}
	}
	return a
}

func (a *memAuthn) Issue(machineID string, scope MachineScope) MachineToken {
	mt, _ := a.IssueOwnedChecked(machineID, "", scope)
	return mt
}

func (a *memAuthn) IssueOwnedChecked(machineID, owner string, scope MachineScope) (MachineToken, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tok := a.newTok()
	mt := &MachineToken{
		Token:     tok,
		MachineID: machineID,
		Owner:     strings.TrimSpace(owner),
		Scope:     scope,
		IssuedAt:  a.now(),
	}
	a.byTok[tok] = mt
	return *mt, nil
}

func (a *memAuthn) Verify(token string) (MachineToken, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return MachineToken{}, ErrTokenInvalid
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	// 常量时间比较防 timing 旁路：先按 key 取，再 subtle 比对。
	mt, ok := a.byTok[token]
	if !ok || mt.Revoked {
		return MachineToken{}, ErrTokenInvalid
	}
	if subtle.ConstantTimeCompare([]byte(mt.Token), []byte(token)) != 1 {
		return MachineToken{}, ErrTokenInvalid
	}
	return *mt, nil
}

func (a *memAuthn) BindOwner(machineID, owner string) {
	_, _ = a.BindOwnerChecked(machineID, owner)
}

func (a *memAuthn) BindOwnerChecked(machineID, owner string) (bool, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return false, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bound := false
	for _, mt := range a.byTok {
		// 不转移所有权：只在未绑定 / 本人时写 owner，已属他人的 token 不被改绑（防夺取）。
		if mt.MachineID == machineID && !mt.Revoked && (mt.Owner == "" || mt.Owner == owner) {
			mt.Owner = owner
			bound = true
		}
	}
	return bound, nil
}

func (a *memAuthn) OwnerOf(machineID string) (string, bool) {
	owner, owned, _ := a.OwnerOfChecked(machineID)
	return owner, owned
}

func (a *memAuthn) OwnerOfChecked(machineID string) (string, bool, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	// Ownership is durable machine identity, not credential liveness.  Revoking or
	// removing the last token must not turn a still-projected machine/session into an
	// open bootstrap machine while cleanup is pending (or its commit result is
	// ambiguous).  Scope/Verify deliberately remain active-token-only.
	var latest *MachineToken
	for _, mt := range a.byTok {
		if mt.MachineID != machineID || mt.Owner == "" {
			continue
		}
		if latest == nil || mt.IssuedAt.After(latest.IssuedAt) {
			latest = mt
		}
	}
	if latest != nil {
		return latest.Owner, true, nil
	}
	return "", false, nil
}

func (a *memAuthn) ScopeOf(machineID string) (MachineScope, bool) {
	scope, found, _ := a.ScopeOfChecked(machineID)
	return scope, found
}

func (a *memAuthn) ScopeOfChecked(machineID string) (MachineScope, bool, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, mt := range a.byTok {
		if mt.MachineID == machineID && !mt.Revoked {
			return mt.Scope, true, nil
		}
	}
	return MachineScope{}, false, nil
}

func (a *memAuthn) UpdateScope(machineID string, scope MachineScope) bool {
	updated, _ := a.UpdateScopeChecked(machineID, scope)
	return updated
}

func (a *memAuthn) UpdateScopeChecked(machineID string, scope MachineScope) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	updated := false
	for _, mt := range a.byTok {
		if mt.MachineID == machineID && !mt.Revoked {
			mt.Scope = scope
			updated = true
		}
	}
	return updated, nil
}

func (a *memAuthn) Revoke(machineID string) bool {
	revoked, _ := a.RevokeChecked(machineID)
	return revoked
}

func (a *memAuthn) RevokeChecked(machineID string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	revoked := false
	for _, mt := range a.byTok {
		if mt.MachineID == machineID && !mt.Revoked {
			mt.Revoked = true
			revoked = true
		}
	}
	return revoked, nil
}

// Remove 永久移除：吊销该机全部 token（含已吊销的也补打 removed 标，覆盖「先 revoke 再 remove」）
// 并打 removed 标记。返回是否命中该机任一 token（用于 API 区分「机器存在」）。
func (a *memAuthn) Remove(machineID string) bool {
	removed, _ := a.RemoveChecked(machineID)
	return removed
}

func (a *memAuthn) RemoveChecked(machineID string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	hit := false
	for _, mt := range a.byTok {
		if mt.MachineID == machineID {
			mt.Revoked = true
			mt.Removed = true
			hit = true
		}
	}
	return hit, nil
}

// IsRemovedToken 凭（可能已吊销的）token 反查机器是否被永久移除。
func (a *memAuthn) IsRemovedToken(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	mt, ok := a.byTok[token]
	return ok && mt.Removed
}

func (a *memAuthn) List() []MachineToken {
	list, _ := a.ListChecked()
	return list
}

func (a *memAuthn) ListChecked() ([]MachineToken, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]MachineToken, 0, len(a.byTok))
	for _, mt := range a.byTok {
		out = append(out, *mt)
	}
	return out, nil
}

// newRandomToken 生成 `kite_` 前缀的随机 token。
func newRandomToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand 失败极罕见；退回时间熵也比 panic 好，但这里直接 panic 更安全（启动期）。
		panic("kite: 无法生成随机 token: " + err.Error())
	}
	return "kite_" + hex.EncodeToString(b[:])
}

func (a *memAuthn) MachineIDsForOwnerChecked(owner string) ([]string, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	seen := map[string]struct{}{}
	for _, token := range a.byTok {
		if token.Owner == owner || token.Owner == "" {
			seen[token.MachineID] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids, nil
}
