package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_grant.go —— 行动内派任务对话只授权一次（牵线 H-3）。
//
// 一条行动的当前主对话每开一个成员（start_session）要不要先问用户，是这条行动的「审批方式」：
// 「逐个问我」（默认）或「不逐个问」。「不逐个问」就是用户对这条行动签的一张授权票（范围：机器 / 智能体 / 分档）。
//
// 授权票**只回答「要不要先问用户」，不带数字**：同时最多几路是另一个设置（action_concurrency.go），
// 两种审批方式下都生效。票里存量的 MaxMembers / Used 不再参与任何判定（保留列只为回滚兼容）。
//
// 边界（relay 权威，调用方自报的不作数）：
//   - 只认**行动当前的主对话**（按调用身份 callerSessionOf 取，交接后随主对话转移）：成员派成员不算，
//     不在行动里的会话与远程凭据（包括派出这条行动的协调者）保持原来的预览 / 确认流程，本路不动；
//   - 授权随行动失效：行动一结束就不再生效；收回立即生效（每次都读库，不缓存）；
//   - 需要问用户时**不发主对话能自己确认的凭据**，改成「等你决定」里一条给用户的决定（action_approval.go）；
//   - 授权只管「开成员」和「收起本行动已交报告 / 已结束的成员」，不管结束行动、不管额度与计费。

const actionGrantMaxList = 50

// 授权范围外的原因码（范围外的开成员转给用户决定）。
const (
	grantReasonMachine = "machine_not_covered"
	grantReasonAgent   = "agent_not_covered"
	grantReasonTier    = "tier_not_covered"
)

// 授权方式（审计与界面）。
const (
	grantViaWeb       = "web"             // 网页新建行动 / 行动页上授权，用户本人操作
	grantViaCompanion = "companion_start" // start_companion 预览里带了 memberGrant，用户同意那一次就一并授权
	grantViaAgent     = "agent_confirm"   // grant_action_dispatch 预览后用户同意
)

// actionGrantSpec 是一张票的范围。Machines 空 = 授权时账号下已在线的机器；Agents / Tiers 空 = 不限。
// MaxMembers 是旧参数：兼容地接收、完全忽略（同时最多几路见 action_concurrency.go）。
type actionGrantSpec struct {
	MaxMembers int      `json:"maxMembers,omitempty"`
	Machines   []string `json:"machines,omitempty"`
	Agents     []string `json:"agents,omitempty"`
	Tiers      []string `json:"tiers,omitempty"`
}

// actionDispatchGrant 是落库的一张票。
type actionDispatchGrant struct {
	ID     string `json:"id"`
	TaskID string `json:"taskId"`
	Owner  string `json:"-"`
	// MaxMembers / Used 是 早期版本的计数，不再参与判定，只为回滚到旧镜像时旧逻辑仍有合理的值。
	MaxMembers int        `json:"maxMembers"`
	Used       int        `json:"used"`
	Machines   []string   `json:"machines"`
	Agents     []string   `json:"agents"`
	Tiers      []string   `json:"tiers"`
	GrantedBy  string     `json:"grantedBy"`
	Via        string     `json:"via"`
	CreatedAt  time.Time  `json:"createdAt"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	RevokedBy  string     `json:"-"`
}

// actionDispatcher 是一条行动的派发者记录：会话里的智能体 → 那个会话；远程凭据 → 那枚凭据。两个都空 = 用户本人（网页）。
type actionDispatcher struct {
	BySession    string
	ByCredential string
}

func (d actionDispatcher) empty() bool { return d.BySession == "" && d.ByCredential == "" }

// actionGrantStore 存派发者与授权票：有库落库，没有库用内存（dev / 测试）。
type actionGrantStore struct {
	ca2ApprovalBinding
	mu          sync.Mutex
	grants      map[string]actionDispatchGrant // taskID → 票
	dispatchers map[string]actionDispatcher
	limits      map[string]int            // taskID → 最多同时几路（action_concurrency.go）
	approvals   map[string]actionApproval // 决定号 → 待用户决定的操作（action_approval.go）
	defaults    map[string]actionDefaults // 账号 → 行动默认设置（action_defaults.go）
	// reservations：没有库时的占位（有库时在 action_member_reservations 表里，action_reservations.go）。
	reservations map[string]memberReservation
	// sweepAt / sweepID：审批清扫的分页游标。
	sweepAt time.Time
	sweepID string
	db      *sql.DB
	// defaultsFault：测试的注入口，套账号默认的某一步（"limit" 写路数 / "scope" 算授权范围）返回它给的错误；生产恒为 nil。
	defaultsFault func(step string) error
}

// errActionGrantChanged：写票时发现这条行动的票已经不是调用方读到的那一张（别处刚签 / 刚收回 / 刚换），
// 本次不写，让调用方重新读、重新预览——智能体的写入绝不能把用户刚做的收回撤销。
var errActionGrantChanged = hintedError{code: "grant_changed", hint: "这个会话的授权刚被改过或收回了，请重新读取现状、重新预览，并把新的情况告诉用户。"}

func newActionGrantID() string {
	token, err := ids.Random("")
	if err != nil {
		return fmt.Sprintf("ag_%d", time.Now().UnixNano())
	}
	return "ag_" + token[:24]
}

func marshalList(list []string) []byte {
	if list == nil {
		list = []string{}
	}
	data, _ := json.Marshal(list)
	return data
}

func unmarshalList(data []byte) []string {
	out := []string{}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// setDispatcher 记下派发者（只写一次：INSERT IGNORE，重试同一个任务号不会改写）。
func (s *actionGrantStore) setDispatcher(ctx context.Context, taskID, owner string, d actionDispatcher) error {
	if s == nil || d.empty() {
		return nil
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `INSERT IGNORE INTO agent_task_dispatchers(task_id, owner, by_session, by_credential, created_at) VALUES(?,?,?,?,?)`,
			taskID, owner, d.BySession, d.ByCredential, time.Now().UTC())
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dispatchers == nil {
		s.dispatchers = map[string]actionDispatcher{}
	}
	if _, ok := s.dispatchers[taskID]; !ok {
		s.dispatchers[taskID] = d
	}
	return nil
}

func (s *actionGrantStore) dispatcher(ctx context.Context, taskID string) (actionDispatcher, error) {
	if s == nil {
		return actionDispatcher{}, nil
	}
	if s.db != nil {
		var d actionDispatcher
		err := s.db.QueryRowContext(ctx, `SELECT by_session, by_credential FROM agent_task_dispatchers WHERE task_id=?`, taskID).Scan(&d.BySession, &d.ByCredential)
		if errors.Is(err, sql.ErrNoRows) {
			return actionDispatcher{}, nil
		}
		return d, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatchers[taskID], nil
}

// get 读一条行动的票（含已收回的）。found=false：从没签过。
func (s *actionGrantStore) get(ctx context.Context, taskID string) (actionDispatchGrant, bool, error) {
	if s == nil {
		return actionDispatchGrant{}, false, nil
	}
	if s.db != nil {
		var (
			g                       actionDispatchGrant
			machines, agents, tiers []byte
			revoked                 sql.NullTime
		)
		err := s.db.QueryRowContext(ctx, `SELECT grant_id, task_id, owner, max_members, used_members, machines_json, agents_json, tiers_json, granted_by, via, created_at, revoked_at, revoked_by
			FROM agent_task_dispatch_grants WHERE task_id=?`, taskID).
			Scan(&g.ID, &g.TaskID, &g.Owner, &g.MaxMembers, &g.Used, &machines, &agents, &tiers, &g.GrantedBy, &g.Via, &g.CreatedAt, &revoked, &g.RevokedBy)
		if errors.Is(err, sql.ErrNoRows) {
			return actionDispatchGrant{}, false, nil
		}
		if err != nil {
			return actionDispatchGrant{}, false, err
		}
		if err := json.Unmarshal(machines, &g.Machines); err != nil || g.Machines == nil {
			return actionDispatchGrant{}, false, grantInvalid(agenttext.T(agenttext.ZH, "grant.bad_machines", nil))
		}
		g.Agents, g.Tiers = unmarshalList(agents), unmarshalList(tiers)
		g.CreatedAt = g.CreatedAt.UTC()
		if revoked.Valid {
			at := revoked.Time.UTC()
			g.RevokedAt = &at
		}
		return upgradeSnapshotGrant(g), true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[taskID]
	return upgradeSnapshotGrant(g), ok, nil
}

// 兼容 K6：账号默认与网页签的旧票只可能是机器留空签下的在线快照（X6=A），读出时按「本账号自有的电脑」处理，不回写库。
func upgradeSnapshotGrant(g actionDispatchGrant) actionDispatchGrant {
	if g.Via == grantViaDefaults || g.Via == grantViaWeb {
		g.Machines = nil
	}
	return g
}

// listTierGrants 读取账号未收回的授权票中的档位引用，不漏掉没有启动设定的行动。
func (s *actionGrantStore) listTierGrants(ctx context.Context, owner string) ([]actionDispatchGrant, error) {
	out := []actionDispatchGrant{}
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT grant_id, task_id, tiers_json FROM agent_task_dispatch_grants WHERE owner=? AND revoked_at IS NULL`, owner)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			g := actionDispatchGrant{Owner: owner}
			var tiers []byte
			if err := rows.Scan(&g.ID, &g.TaskID, &tiers); err != nil {
				return nil, err
			}
			g.Tiers = unmarshalList(tiers)
			out = append(out, g)
		}
		return out, rows.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.grants {
		if g.Owner == owner && g.RevokedAt == nil {
			out = append(out, g)
		}
	}
	return out, nil
}

// insert 首次签：纯 INSERT，这条行动已经有一行（哪怕是收回了的）就冲突，不覆盖。
func (s *actionGrantStore) insert(ctx context.Context, g actionDispatchGrant) error {
	g.RevokedAt, g.RevokedBy = nil, ""
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `INSERT INTO agent_task_dispatch_grants(task_id, owner, grant_id, max_members, used_members, machines_json, agents_json, tiers_json, granted_by, via, created_at, revoked_at, revoked_by)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,NULL,'')`,
			g.TaskID, g.Owner, g.ID, g.MaxMembers, g.Used, marshalList(g.Machines), marshalList(g.Agents), marshalList(g.Tiers), g.GrantedBy, g.Via, g.CreatedAt.UTC())
		var me *mysql.MySQLError
		if errors.As(err, &me) && me.Number == 1062 {
			return errActionGrantChanged
		}
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grants == nil {
		s.grants = map[string]actionDispatchGrant{}
	}
	if _, exists := s.grants[g.TaskID]; exists {
		return errActionGrantChanged
	}
	s.grants[g.TaskID] = g
	return nil
}

// resign 智能体重签：带条件的 UPDATE——旧票号对得上、且没被收回才成；已用个数**保留库里当前的值**（不写调用方读到的）。
func (s *actionGrantStore) resign(ctx context.Context, g actionDispatchGrant, priorID string) error {
	if s.db != nil {
		res, err := s.db.ExecContext(ctx, `UPDATE agent_task_dispatch_grants SET grant_id=?, max_members=?, machines_json=?, agents_json=?, tiers_json=?, granted_by=?, via=?, created_at=?
			WHERE task_id=? AND grant_id=? AND revoked_at IS NULL`,
			g.ID, g.MaxMembers, marshalList(g.Machines), marshalList(g.Agents), marshalList(g.Tiers), g.GrantedBy, g.Via, g.CreatedAt.UTC(), g.TaskID, priorID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errActionGrantChanged
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.grants[g.TaskID]
	if !ok || cur.ID != priorID || cur.RevokedAt != nil {
		return errActionGrantChanged
	}
	g.Used, g.RevokedAt, g.RevokedBy = cur.Used, nil, ""
	s.grants[g.TaskID] = g
	return nil
}

// put 签（或重签）一张票：覆盖旧票（含已收回的），用量取 g.Used——只有用户在网页上重签才走这里（传 0 清零放宽）。
func (s *actionGrantStore) put(ctx context.Context, g actionDispatchGrant) error {
	g.RevokedAt, g.RevokedBy = nil, ""
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `INSERT INTO agent_task_dispatch_grants(task_id, owner, grant_id, max_members, used_members, machines_json, agents_json, tiers_json, granted_by, via, created_at, revoked_at, revoked_by)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,NULL,'')
			ON DUPLICATE KEY UPDATE owner=VALUES(owner), grant_id=VALUES(grant_id), max_members=VALUES(max_members), used_members=VALUES(used_members),
			 machines_json=VALUES(machines_json), agents_json=VALUES(agents_json), tiers_json=VALUES(tiers_json),
			 granted_by=VALUES(granted_by), via=VALUES(via), created_at=VALUES(created_at), revoked_at=NULL, revoked_by=''`,
			g.TaskID, g.Owner, g.ID, g.MaxMembers, g.Used, marshalList(g.Machines), marshalList(g.Agents), marshalList(g.Tiers), g.GrantedBy, g.Via, g.CreatedAt.UTC())
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grants == nil {
		s.grants = map[string]actionDispatchGrant{}
	}
	s.grants[g.TaskID] = g
	return nil
}

// revoke 收回票（立即生效）。changed=false：没有有效的票可收。
func (s *actionGrantStore) revoke(ctx context.Context, taskID, by string) (bool, error) {
	now := time.Now().UTC()
	if s.db != nil {
		res, err := s.db.ExecContext(ctx, `UPDATE agent_task_dispatch_grants SET revoked_at=?, revoked_by=? WHERE task_id=? AND revoked_at IS NULL`, now, by, taskID)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n == 1, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[taskID]
	if !ok || g.RevokedAt != nil {
		return false, nil
	}
	g.RevokedAt, g.RevokedBy = &now, by
	s.grants[taskID] = g
	return true, nil
}

// ── 范围的清洗与校验 ─────────────────────────────────────────────────────────

func grantInvalid(hint string) error { return hintedError{code: "invalid_grant", hint: hint} }

// normalizeGrantSpec 清洗并校验一张票的范围。c 为空 = 用户本人在网页上操作；非空 = 经智能体（机器范围再受那枚凭据限制）。
// 机器留空 = 授权这一刻账号下已在线的机器（默认只含已在线）。
func (a *App) normalizeGrantSpec(owner string, c *agentCredential, in actionGrantSpec) (actionGrantSpec, error) {
	out := actionGrantSpec{} // 旧参数 maxMembers 直接忽略
	if c != nil && c.MachineMode == machineModeExhausted {
		return out, errors.New("machine_denied")
	}
	allowed := func(id string) bool {
		if c != nil {
			return a.agentMachineAllowed(*c, id)
		}
		return a.ownsMachine(owner, id)
	}
	seen := map[string]bool{}
	for _, id := range in.Machines {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		if len(id) > 160 || len(out.Machines) >= actionGrantMaxList {
			return out, grantInvalid(agenttext.T(agenttext.ZH, "grant.bad_machines", nil))
		}
		if _, registered := a.registry.Get(id); !registered || !allowed(id) {
			return out, errors.New("machine_denied")
		}
		seen[id] = true
		out.Machines = append(out.Machines, id)
	}
	if len(in.Machines) > 0 && len(out.Machines) == 0 {
		return out, grantInvalid(agenttext.T(agenttext.ZH, "grant.bad_machines", nil))
	}
	if len(out.Machines) == 0 && c != nil && len(c.Machines) > 0 {
		for _, id := range c.Machines {
			_, registered := a.registry.Get(id)
			owned, err := a.ownsMachineStrictChecked(owner, id)
			if registered && err == nil && owned && !seen[id] {
				out.Machines = append(out.Machines, id)
				seen[id] = true
			}
		}
		if len(out.Machines) == 0 {
			return out, errors.New("machine_denied")
		}
	}
	sort.Strings(out.Machines)
	seen = map[string]bool{}
	for _, agent := range in.Agents {
		agent = strings.TrimSpace(agent)
		if agent == "" || seen[agent] {
			continue
		}
		if len(agent) > 64 || strings.ContainsAny(agent, " \x00\x1b\r\n\t") || len(out.Agents) >= 16 {
			return out, grantInvalid("智能体写法不对。")
		}
		seen[agent] = true
		out.Agents = append(out.Agents, agent)
	}
	seen = map[string]bool{}
	for _, selector := range in.Tiers {
		if strings.TrimSpace(selector) == "" {
			continue
		}
		tier, err := a.canonicalDispatchTier(context.Background(), owner, selector)
		if err != nil {
			return out, err
		}
		if seen[tier] {
			continue
		}
		if len(out.Tiers) >= dispatchTierMaxCount {
			return out, grantInvalid("最多选择 20 个档位。")
		}
		seen[tier] = true
		out.Tiers = append(out.Tiers, tier)
	}
	return out, nil
}

// ── 谁能凭票、谁能签票 ───────────────────────────────────────────────────────

// actionMainCaller 回答「这次调用是不是某条还在进行的行动**此刻的主对话**」：调用方必须是**会话里的智能体**。
// 远程凭据、成员、已交接的前主对话、不在行动里的会话一律 ok=false（它们保持原来的预览 / 确认流程）。
//
// 已知这个会话属于一条行动、却读不到那条行动（库抖动 / 超时）时返回 err，**不是 ok=false**：
// 调用方必须据此拒绝（fail closed），不能降级成「不在行动里」去走旧的、主对话能自己确认的 token 流程。
func (a *App) actionMainCaller(ctx context.Context, c agentCredential) (AgentTask, bool, error) {
	caller := callerSessionOf(c)
	if caller == "" || a.tasks == nil || a.actionGrants == nil {
		return AgentTask{}, false, nil
	}
	s, ok := a.sessions.Get(caller)
	if !ok || s.TaskID == "" || s.TaskRole == taskRoleFormer {
		return AgentTask{}, false, nil
	}
	// 任务以库为准（缓存里的主对话可能刚被交接改掉）。
	t, found, err := a.tasks.GetTask(ctx, s.TaskID)
	if err != nil {
		return AgentTask{}, false, errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner || t.EndedAt != nil || t.MainSessionID != caller {
		return AgentTask{}, false, nil
	}
	return t, true, nil
}

// activeGrantOf 读一条行动当前有效的「不逐个问」授权；没有（从没签、已收回）返回 ok=false。
func (a *App) activeGrantOf(ctx context.Context, t AgentTask) (actionDispatchGrant, bool) {
	g, found, err := a.actionGrants.get(ctx, t.ID)
	if err != nil || !found || g.Owner != t.Owner || g.RevokedAt != nil {
		return actionDispatchGrant{}, false
	}
	return g, true
}

// grantForCaller：行动主对话 + 这条行动有未收回的授权（收起已交报告成员用）。
func (a *App) grantForCaller(ctx context.Context, c agentCredential) (AgentTask, actionDispatchGrant, bool) {
	t, ok, err := a.actionMainCaller(ctx, c)
	if err != nil || !ok {
		return AgentTask{}, actionDispatchGrant{}, false // 读不到就当没有授权：收起要回到用户确认（更保守）
	}
	g, ok := a.activeGrantOf(ctx, t)
	if !ok {
		return AgentTask{}, actionDispatchGrant{}, false
	}
	return t, g, true
}

// grantCoversStart 判断一次派发是否落在「不逐个问」的范围内；返回空串 = 在范围内，否则是范围外的原因码。个数不在这里判（见 action_concurrency.go）。orig 是调用方原本写的分档 / 智能体 / 模型 / 深度。
func grantCoversStart(g actionDispatchGrant, machineID string, owned bool, eff dispatchEffective, orig dispatchRequest) string {
	if !grantCoversMachine(g, machineID, owned) {
		return grantReasonMachine
	}
	if len(g.Agents) > 0 {
		covered := false
		for _, agent := range g.Agents {
			covered = covered || sameDispatchAgent(agent, eff.Agent)
		}
		if !covered {
			return grantReasonAgent
		}
	}
	if len(g.Tiers) > 0 {
		// 票按任务类型限定：必须点名一个票内的分档、且不自己改写任何取值（改写就不再是那一档了）。
		tier := eff.Tier
		if strings.TrimSpace(eff.Agent) == "" || strings.TrimSpace(orig.Tier) == "" || tier == "" || !grantListHas(g.Tiers, tier) ||
			strings.TrimSpace(orig.Agent) != "" || strings.TrimSpace(orig.Model) != "" || strings.TrimSpace(orig.Effort) != "" {
			return grantReasonTier
		}
	}
	return ""
}

func grantCoversMachine(g actionDispatchGrant, machineID string, owned bool) bool {
	if len(g.Machines) == 0 {
		return owned
	}
	return grantListHas(g.Machines, machineID)
}

func (a *App) grantMachineOwned(owner, machineID string) bool {
	owned, err := a.ownsMachineStrictChecked(owner, machineID)
	return err == nil && owned
}

func grantListHas(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// mayManageGrant：智能体能不能替用户给这条行动签 / 重签票——只有 relay 记下的派发者，且它**不属于这条行动**
// （主对话、成员、已交接的前主对话都不行）。主对话自己给自己放行，等于被注入的主对话能自己解除确认，所以必须由
// 用户在网页上签、或在 start_companion 预览里同意那一次、或由派出这条行动的外部协调者（会话 / 凭据）签。
func (a *App) mayManageGrant(ctx context.Context, c agentCredential, t AgentTask) bool {
	if caller := callerSessionOf(c); caller != "" {
		if t.MainSessionID == caller {
			return false
		}
		if cs, ok := a.sessions.Get(caller); ok && cs.TaskID == t.ID {
			return false
		}
	}
	return a.isActionDispatcher(ctx, c, t)
}

// grantNarrowing 为智能体重签定范围并核对「只能收紧」：没写的项沿用旧票；收回过的票智能体不能再签；
// 机器 / 智能体 / 任务类型只能是旧范围的子集（旧票不限的项可以收窄成限定）。没有旧票 = 第一次签，不受限。
func (a *App) grantNarrowing(ctx context.Context, taskID string, in actionGrantSpec) (actionGrantSpec, *actionDispatchGrant, error) {
	prior, found, err := a.actionGrants.get(ctx, taskID)
	if err != nil {
		return in, nil, errors.New("request_unavailable")
	}
	if !found {
		return in, nil, nil
	}
	if prior.RevokedAt != nil {
		return in, &prior, hintedError{code: "grant_revoked", hint: "这个会话的「不逐个问」已经被收回了，智能体不能再重新设置；请用户在云鸢的会话页头自己重新设置。"}
	}
	if in.Machines == nil {
		in.Machines = prior.Machines
	}
	if in.Agents == nil {
		in.Agents = prior.Agents
	}
	if in.Tiers == nil {
		in.Tiers = prior.Tiers
	}
	return in, &prior, nil
}

// checkGrantNarrower 在 normalize 之后核对新范围没有比旧票宽。
func checkGrantNarrower(prior actionDispatchGrant, next actionGrantSpec) error {
	widen := func(what string) error {
		return hintedError{code: "grant_cannot_widen", hint: "智能体重签只能收紧范围，不能放宽（" + what + "）；要放宽请用户在云鸢的会话页头自己重新设置。"}
	}
	subset := func(list, of []string) bool {
		for _, v := range list {
			if !grantListHas(of, v) {
				return false
			}
		}
		return true
	}
	if len(prior.Machines) > 0 && (len(next.Machines) == 0 || !subset(next.Machines, prior.Machines)) {
		return widen("机器")
	}
	if len(prior.Agents) > 0 && (len(next.Agents) == 0 || !subset(next.Agents, prior.Agents)) {
		return widen("智能体")
	}
	if len(prior.Tiers) > 0 && (len(next.Tiers) == 0 || !subset(next.Tiers, prior.Tiers)) {
		return widen("任务类型")
	}
	return nil
}

// isActionDispatcher：调用方是不是 relay 记下的这条行动的派发者（会话里的智能体按会话号，远程凭据按凭据号）。
func (a *App) isActionDispatcher(ctx context.Context, c agentCredential, t AgentTask) bool {
	if a.actionGrants == nil {
		return false
	}
	d, err := a.actionGrants.dispatcher(ctx, t.ID)
	if err != nil || d.empty() {
		return false
	}
	if caller := callerSessionOf(c); caller != "" {
		return d.BySession != "" && d.BySession == caller
	}
	return d.ByCredential != "" && d.ByCredential == c.ID
}

// dispatcherOf 是调用身份对应的派发者记录。
func dispatcherOf(c agentCredential) actionDispatcher {
	if sid := callerSessionOf(c); sid != "" {
		return actionDispatcher{BySession: sid}
	}
	return actionDispatcher{ByCredential: c.ID}
}

// mayEndAction：谁能结束这条行动——当前主对话、记下的派发者，或用户本人（网页，不走这里）。
// 行动自己的其它成员（含已交接的前主对话）不行；远程凭据只有当它就是派发这条行动的那一枚才行。
func (a *App) mayEndAction(ctx context.Context, c agentCredential, t AgentTask) bool {
	if c.App != nil && t.Owner == c.Owner {
		return true
	}
	caller := callerSessionOf(c)
	if caller != "" && t.MainSessionID == caller {
		return true
	}
	if caller != "" {
		if cs, ok := a.sessions.Get(caller); ok && cs.TaskID == t.ID {
			return false
		}
	}
	return a.isActionDispatcher(ctx, c, t)
}

// ── 视图 ─────────────────────────────────────────────────────────────────────

type actionGrantMachineView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
}

// actionGrantView 是网页与 MCP 共用的「不逐个问」视图。ExpiresWith 恒为 action_end：随行动结束失效。
// MaxMembers / Used / Remaining 是旧网页还在读的字段，保留并换了含义：上限 N、在跑数、N − 在跑数。
type actionGrantView struct {
	ID          string                   `json:"id"`
	MaxMembers  int                      `json:"maxMembers"`
	Used        int                      `json:"used"`
	Remaining   int                      `json:"remaining"`
	Machines    []actionGrantMachineView `json:"machines"`
	MachinesAll bool                     `json:"machinesAll"`
	Agents      []string                 `json:"agents"`
	Tiers       []string                 `json:"tiers"`
	GrantedBy   string                   `json:"grantedBy"`
	Via         string                   `json:"via"`
	CreatedAt   time.Time                `json:"createdAt"`
	ExpiresWith string                   `json:"expiresWith"`
}

func (a *App) actionGrantViewOf(ctx context.Context, g actionDispatchGrant) actionGrantView {
	view := actionGrantView{
		ID: g.ID, MaxMembers: actionConcurrencyDefault,
		Machines: a.grantMachineViews(g.Owner, g.Machines), MachinesAll: len(g.Machines) == 0,
		Agents: g.Agents, Tiers: g.Tiers, GrantedBy: g.GrantedBy, Via: g.Via, CreatedAt: g.CreatedAt, ExpiresWith: "action_end",
	}
	if t, ok := a.taskOf(g.TaskID); ok {
		c := a.actionConcurrencyViewOf(ctx, t)
		view.MaxMembers, view.Used, view.Remaining = c.MaxConcurrent, c.Running, c.Remaining
	}
	return view
}

// activeGrantViewFor 读一条行动当前有效的票的视图；没有（或已收回、行动已结束）返回 nil。
func (a *App) activeGrantViewFor(ctx context.Context, t AgentTask) *actionGrantView {
	if a.actionGrants == nil || t.EndedAt != nil {
		return nil
	}
	g, ok, err := a.actionGrants.get(ctx, t.ID)
	if err != nil || !ok || g.RevokedAt != nil || g.Owner != t.Owner {
		return nil
	}
	v := a.actionGrantViewOf(ctx, g)
	return &v
}

// ── 签票与收回 ───────────────────────────────────────────────────────────────

// grantWrite 说明这次怎么写票：replace = 用户在网页上签 / 重签（覆盖、可清零放宽）；first = 首次签（纯 INSERT）；
// resign = 智能体重签（带条件 UPDATE，旧票号对得上且没收回、已用个数保留库里当前值）。
type grantWrite struct {
	kind    int
	priorID string
}

const (
	grantWriteReplace = iota
	grantWriteFirst
	grantWriteResign
)

var (
	writeGrantReplace = grantWrite{kind: grantWriteReplace}
	writeGrantFirst   = grantWrite{kind: grantWriteFirst}
)

func writeGrantResign(priorID string) grantWrite {
	return grantWrite{kind: grantWriteResign, priorID: priorID}
}

// createActionGrant 对一条行动签票（覆盖旧票）。spec 须先过 normalizeGrantSpec。grantedBy 记签票人的调用身份
// （会话号 session:<id> / 凭据号 / 网页账号），不是账号号；used 是沿用的已用个数（网页重签传 0）。
func (a *App) createActionGrant(ctx context.Context, t AgentTask, spec actionGrantSpec, grantedBy, via string, how grantWrite) (actionDispatchGrant, error) {
	unlock := a.dispatchPolicies.lockOwner(t.Owner)
	defer unlock()
	// 预览与执行之间档位可能被删除，持锁复查后才落票。
	for _, tier := range spec.Tiers {
		if _, err := a.canonicalDispatchTier(ctx, t.Owner, tier); err != nil {
			return actionDispatchGrant{}, err
		}
	}

	if a.actionGrants == nil {
		return actionDispatchGrant{}, errors.New("request_unavailable")
	}
	g := actionDispatchGrant{
		// MaxMembers 只是留给回滚到旧镜像的值：取这条行动此刻的同时上限，不参与任何判定。
		ID: newActionGrantID(), TaskID: t.ID, Owner: t.Owner, MaxMembers: a.actionMaxConcurrent(ctx, t.ID),
		Machines: spec.Machines, Agents: spec.Agents, Tiers: spec.Tiers, GrantedBy: grantedBy, Via: via, CreatedAt: time.Now().UTC(),
	}
	var err error
	switch how.kind {
	case grantWriteFirst:
		err = a.actionGrants.insert(ctx, g)
	case grantWriteResign:
		err = a.actionGrants.resign(ctx, g, how.priorID)
	default:
		err = a.actionGrants.put(ctx, g)
	}
	if errors.Is(err, errActionGrantChanged) {
		return actionDispatchGrant{}, err
	}
	if err != nil {
		return actionDispatchGrant{}, errors.New("request_unavailable")
	}
	if how.kind == grantWriteResign {
		// 已用个数以库里此刻的值为准（重签不写调用方读到的）。
		if cur, ok, getErr := a.actionGrants.get(ctx, t.ID); getErr == nil && ok {
			g.Used = cur.Used
		}
	}
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: t.Owner, SessionID: t.MainSessionID, Result: "granted",
		Detail: fmt.Sprintf("task=%s grant=%s via=%s by=%s machines=%d agents=%d tiers=%d", t.ID, g.ID, via, grantedBy, len(g.Machines), len(g.Agents), len(g.Tiers))})
	return g, nil
}

// revokeActionGrant 收回一条行动的票（立即生效，幂等）。返回 revoked=false 表示本来就没有有效的票。
func (a *App) revokeActionGrant(ctx context.Context, t AgentTask, by string) (bool, error) {
	if a.actionGrants == nil {
		return false, errors.New("request_unavailable")
	}
	prev, _, _ := a.actionGrants.get(ctx, t.ID)
	changed, err := a.actionGrants.revoke(ctx, t.ID, by)
	if err != nil {
		return false, errors.New("request_unavailable")
	}
	if changed {
		a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: t.Owner, SessionID: t.MainSessionID, Result: "revoked",
			Detail: fmt.Sprintf("task=%s grant=%s by=%s", t.ID, prev.ID, by)})
	}
	return changed, nil
}

// ── 凭票派发 ─────────────────────────────────────────────────────────────────

// grantedStartKey 是凭票派发用的幂等键：由调用方的会话号与它自己给的幂等键派生，同一个键重放回同一个结果、不重复扣名额。
func grantedStartKey(caller, clientKey string) string {
	return "agent-start-grant:" + sessionCommandID(caller, clientKey)
}

// agentStartInAction 处理「行动主对话想开一个成员」。先判上限，再判审批，**从不发主对话能自己确认的凭据**：
//
//   - 在跑数 ≥ 上限：拒绝（action_concurrency_full，附 running / max），不生成任何放行决定；
//   - 未满，且「不逐个问」覆盖这台机器 / 智能体 / 分档：直接起；
//   - 未满，但「逐个问我」或不在范围内：在用户的「等你决定」里生成一条决定，工具返回待用户决定的状态和 decisionId，
//     用户同意才执行一次（执行那一刻重新判上限）。
//
// 键由统一归一层提供；业务日志或审批决定消费它，同一个键不再起第二个成员。
func (a *App) agentStartInAction(ctx context.Context, c agentCredential, t AgentTask, p sessionToolArgs, eff dispatchEffective, orig dispatchRequest) (any, error) {
	if strings.TrimSpace(p.Key) == "" {
		return nil, errors.New("idempotency_key_required")
	}
	res, err := a.agentStartInActionKeyed(ctx, c, t, p, eff, orig)
	if err == nil {
		res = a.withMachineUpdateNotice(res, p.MachineID)
	}
	return res, err
}

func (a *App) agentStartInActionKeyed(ctx context.Context, c agentCredential, t AgentTask, p sessionToolArgs, eff dispatchEffective, orig dispatchRequest) (any, error) {
	caller := callerSessionOf(c)
	key := grantedStartKey(caller, p.Key)
	run := p
	run.Key = key
	// 重放一：这个键已经开过成员，回原来的结果（哪怕此刻已满 / 授权已收回）。
	if a.sessionCommands.finished(ctx, c.Owner, key) {
		res, runErr := a.sessionCommands.run(ctx, c.Owner, sessiontools.Start, run, func() (any, error) { return nil, errors.New("request_unavailable") })
		return res, runErr
	}
	// 重放二：这个键已经转成一条给用户的决定，回同一条（不再生成第二条）。
	if existing, found, err := a.decisions.GetDecision(ctx, c.Owner, approvalDecisionID(c.Owner, caller, p.Key)); err == nil && found {
		markToolReplay(ctx, existing.CreatedAt)
		return a.approvalToolResult(t, existing, approvalWaitHint), nil
	}
	// 先判上限（只读的预判；真正的判定在起成员前的锁里再做一遍）。
	// 读不到上限或占用就拒绝（不放行）；兜底默认值只用于展示。
	max, _, limErr := a.actionGrants.limitOf(ctx, t.ID)
	if limErr != nil || !validActionConcurrency(max) {
		return nil, errors.New("request_unavailable")
	}
	load, loadErr := a.actionLoad(ctx, t, "")
	if loadErr != nil {
		return nil, loadErr
	}
	if load.Total() >= max {
		return nil, actionConcurrencyFullError(load.Total(), max)
	}
	// 再判审批方式。
	if g, ok := a.activeGrantOf(ctx, t); (p.ContainerID == "" || p.MachineID != "") && ok &&
		grantCoversStart(g, p.MachineID, a.grantMachineOwned(t.Owner, p.MachineID), eff, orig) == "" {
		res, runErr := a.sessionCommands.run(withDispatchEffective(withDispatchResolved(ctx), eff), c.Owner, sessiontools.Start, run, func() (any, error) {
			return a.startMemberUnderLimit(withDispatchEffective(withDispatchResolved(ctx), eff), t, run, caller, "auto")
		})
		return res, runErr
	}
	return a.requestStartApproval(ctx, c, t, run, p.Key, load.Total(), max)
}

// Standalone starts share approval and account quota, without reserving a member.
func (a *App) agentStartStandaloneFromHost(ctx context.Context, c agentCredential, t AgentTask, p sessionToolArgs, eff dispatchEffective, orig dispatchRequest) (any, error) {
	if strings.TrimSpace(p.Key) == "" {
		return nil, errors.New("idempotency_key_required")
	}
	caller := callerSessionOf(c)
	run := p
	run.Key = grantedStartKey(caller, p.Key)
	if a.sessionCommands.finished(ctx, c.Owner, run.Key) {
		return a.sessionCommands.run(ctx, c.Owner, sessiontools.Start, run, func() (any, error) { return nil, errors.New("request_unavailable") })
	}
	if existing, found, err := a.decisions.GetDecision(ctx, c.Owner, approvalDecisionID(c.Owner, caller, p.Key)); err == nil && found {
		markToolReplay(ctx, existing.CreatedAt)
		return a.approvalToolResult(t, existing, approvalWaitHint), nil
	}
	if g, ok := a.activeGrantOf(ctx, t); ok &&
		grantCoversStart(g, p.MachineID, a.grantMachineOwned(t.Owner, p.MachineID), eff, orig) == "" {
		runCtx := withDispatchEffective(withDispatchResolved(ctx), eff)
		return a.sessionCommands.run(runCtx, c.Owner, sessiontools.Start, run, func() (any, error) {
			return a.executeSessionToolWrite(runCtx, c.Owner, sessiontools.Start, run)
		})
	}
	return a.requestStartApproval(ctx, c, t, run, p.Key, 0, 0)
}

// finished 回答「这个键的命令是不是已经有过结果」（凭票派发的重放判断；只读，不认领）。
func (j *sessionCommandJournal) finished(ctx context.Context, owner, key string) bool {
	id := sessionCommandID(owner, key)
	if j.pg != nil {
		var n int
		if err := j.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_tool_commands WHERE command_id=?`, id).Scan(&n); err != nil {
			return false
		}
		return n > 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.records[id]
	return ok
}

// ── 收起已交报告的成员 ───────────────────────────────────────────────────────

// grantCoversTidy：票是否覆盖「关闭 / 移除」这个会话——它必须属于这条行动、不是主对话本身、所在机器在票内，
// 并且已经结束，或者交过**仍然有效**的报告：经 report_status 声明完成 / 已交付 / 失败，报告晚于它最后一次收到的输入，
// 并且此刻没有一轮在跑（新输入、新一轮开始就清掉之前的报告，见 declaredStatuses.noteInput）。
func (a *App) grantCoversTidy(t AgentTask, g actionDispatchGrant, s Session, owned bool) bool {
	if s.TaskID != t.ID || s.ID == t.MainSessionID || s.TaskRole == taskRoleMain || s.TaskRole == taskRoleFormer {
		return false
	}
	if !grantCoversMachine(g, s.MachineID, owned) {
		return false
	}
	if !s.Running {
		return true
	}
	if s.Blocked {
		return false
	}
	st := a.lastStatusOf(s.ID)
	if st == nil || !a.declared.reportIsCurrent(s.ID, st.At) || a.turnInFlight(s.ID) {
		return false
	}
	switch st.State {
	case sessiontools.StatusDone, sessiontools.StatusDelivered, sessiontools.StatusFailed:
		return true
	}
	return false
}

func (s *actionGrantStore) deleteDispatcher(ctx context.Context, owner, taskID string) error {
	if s == nil {
		return nil
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, "DELETE FROM agent_task_dispatchers WHERE owner=? AND task_id=?", owner, taskID)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dispatchers, taskID)
	return nil
}
