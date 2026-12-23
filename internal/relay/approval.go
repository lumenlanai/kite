package relay

import (
	"sort"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// PendingApproval 是审批 Inbox 里一条待决请求（映射原型 approval.html 的 .card）。
type PendingApproval = ext.PendingApproval

// ResolvedApproval 是一条已落定的审批（映射右栏「今日已处理」.log-row）。
type ResolvedApproval struct {
	ReqID     string        `json:"reqId"`
	MachineID string        `json:"machineId"`
	Agent     string        `json:"agent"`
	Command   string        `json:"command"`
	Decision  wire.Decision `json:"decision"`
	At        time.Time     `json:"at"`
}

// Allowed 报告这条已处理审批是否放行（右栏 .lr.y / .lr.n）。
func (r ResolvedApproval) Allowed() bool { return r.Decision.Allowed() }

// ApprovalStore 聚合跨会话 / 机器的审批 Inbox（[architecture ]）。
// repo 非 nil（接 MySQL）时 Add/Resolve/DropMachine 写穿落库，relay 重启后 Hydrate 回填——
// 根治「重启丢待决审批 + 卡审批会话被误 reconcile 成 Done → 子进程悬挂」。
type ApprovalStore struct {
	common              *App
	commonCacheMu       sync.Mutex
	commonPendingCache  []PendingApproval
	commonResolvedCache []ResolvedApproval
	mu                  sync.RWMutex
	pending             map[string]*PendingApproval // reqId -> 待决
	resolved            []ResolvedApproval          // 已处理流水（capped）
	resolvedCap         int
	now                 func() time.Time
	repo                ApprovalRepo // nil → 纯内存（重启即丢）
}

// NewApprovalStore 构建审批存储（纯内存，重启即丢——本地 / 单测）。
func NewApprovalStore(resolvedCap int) *ApprovalStore {
	return NewApprovalStoreWithRepo(resolvedCap, nil)
}

// NewApprovalStoreWithRepo 构建带持久层的审批存储；repo 非 nil 时写穿 + 可 Hydrate 回填。
func NewApprovalStoreWithRepo(resolvedCap int, repo ApprovalRepo) *ApprovalStore {
	if resolvedCap <= 0 {
		resolvedCap = 200
	}
	return &ApprovalStore{
		pending:     make(map[string]*PendingApproval),
		resolvedCap: resolvedCap,
		now:         time.Now,
		repo:        repo,
	}
}

// Hydrate 从持久层回填待决 + 已处理流水（relay 启动调一次，仿 SessionStore.Hydrate）。
// 必须**先于** SessionStore.Hydrate 跑，使其 reconcile 能据 PendingSessionIDs 排除卡审批会话。
func (s *ApprovalStore) Hydrate() error {
	if s.common != nil {
		pending, err := s.common.loadCommonPendingPermissions()
		if err != nil {
			return err
		}
		s.commonCacheMu.Lock()
		s.commonPendingCache = append([]PendingApproval(nil), pending...)
		s.commonCacheMu.Unlock()
	}
	if s.repo == nil {
		return nil
	}
	pending, err := s.repo.LoadPending()
	if err != nil {
		return err
	}
	resolved, err := s.repo.LoadResolved(s.resolvedCap)
	if err != nil {
		return err
	}
	dshSessions := make(map[string]bool)
	if s.common != nil {
		sessions, err := s.common.sessions.repo.LoadSessions()
		if err != nil {
			return err
		}
		for _, session := range sessions {
			if isACPSession(session) {
				dshSessions[session.ID] = true
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range pending {
		p := pending[i]
		if s.common != nil && (p.Req.Vendor == "deepseek-harness" || dshSessions[p.Req.SessionID]) {
			continue
		}
		s.pending[p.Req.ReqID] = &p
	}
	// LoadResolved 按时间倒序，存量按时间正序追加（与运行期 append 一致，Resolved() 再倒序）。
	for i := len(resolved) - 1; i >= 0; i-- {
		s.resolved = append(s.resolved, resolved[i])
	}
	if len(s.resolved) > s.resolvedCap {
		s.resolved = s.resolved[len(s.resolved)-s.resolvedCap:]
	}
	return nil
}

// PendingSessionIDs 派生「有待决审批的会话」集合（供 SessionStore.Hydrate reconcile 排除——
// 卡审批会话不该被误判幽灵 Done，否则 daemon 子进程悬挂等审批永不回）。
func (s *ApprovalStore) PendingSessionIDs() map[string]bool {
	out := make(map[string]bool)
	for _, p := range s.Pending() {
		if sid := p.Req.SessionID; sid != "" {
			out[sid] = true
		}
	}
	return out
}

// Add 登记一条权限请求进 Inbox（KITE-AC-F3-01）。repo 非 nil 时写穿（写库成功才发布）。
func (s *ApprovalStore) Add(req wire.PermissionRequest, agent string) error {
	pa := PendingApproval{
		Req:       req,
		MachineID: req.MachineID,
		Agent:     agent,
		At:        s.now(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repo != nil {
		if err := s.repo.SavePending(pa); err != nil {
			return err
		}
	}
	s.pending[req.ReqID] = &pa
	return nil
}

// Resolve 落定一条审批，从 Inbox 移除并记入流水；返回该请求的机器（命令路由用）。
// repo 非 nil 时写穿（删 pending + 落 resolved，同一事务）。
func (s *ApprovalStore) Resolve(reqID string, decision wire.Decision) (machineID string, ok bool, err error) {
	if s.common != nil {
		if p, found := s.findCommonPermission(reqID); found {
			machine, ok, err := s.common.resolveCommonPermission(p, "answered", decision)
			if err != nil || !ok {
				return machine, ok, err
			}
			return machine, true, nil
		}
	}
	s.mu.Lock()
	p, found := s.pending[reqID]
	if !found {
		s.mu.Unlock()
		return "", false, nil
	}
	rv := ResolvedApproval{
		ReqID:     reqID,
		MachineID: p.MachineID,
		Agent:     p.Agent,
		Command:   p.Req.Command,
		Decision:  decision,
		At:        s.now(),
	}
	if s.repo != nil {
		if err := s.repo.ResolvePending(rv); err != nil {
			s.mu.Unlock()
			return "", false, err
		}
	}
	delete(s.pending, reqID)
	s.resolved = append(s.resolved, rv)
	if len(s.resolved) > s.resolvedCap {
		s.resolved = s.resolved[len(s.resolved)-s.resolvedCap:]
	}
	mid := p.MachineID
	s.mu.Unlock()
	return mid, true, nil
}

// MachineOf 反查某待决审批归属的机器（不改状态，供多租守门在 Resolve 前校 owner）。
func (s *ApprovalStore) MachineOf(reqID string) (machineID string, ok bool) {
	if p, found := s.Peek(reqID); found {
		return p.MachineID, true
	}
	return "", false
}

// Peek returns a pending approval without resolving it. Authorization and active
// credential gates must run against this immutable snapshot before an allow decision
// is removed from the inbox or routed to a daemon.
func (s *ApprovalStore) Peek(reqID string) (PendingApproval, bool) {
	if s.common != nil {
		if p, ok := s.findCommonPermission(reqID); ok {
			return p, true
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, found := s.pending[reqID]
	if !found {
		return PendingApproval{}, false
	}
	return *p, true
}

// DropSession 清掉一个对话的全部待决（换权限停掉了发问的进程）；dropped 表示清掉过。
func (s *ApprovalStore) DropSession(sessionID string) (dropped bool, err error) {
	if s.common != nil {
		for _, p := range s.commonPending() {
			if p.Req.SessionID != sessionID {
				continue
			}
			if _, ok, err := s.common.resolveCommonPermission(p, wire.ConvAnswerCancelled, ""); err != nil {
				return dropped, err
			} else if ok {
				dropped = true
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.pending {
		if p.Req.SessionID != sessionID {
			continue
		}
		if s.repo != nil {
			if err := s.repo.DeletePending(id); err != nil {
				return dropped, err
			}
		}
		delete(s.pending, id)
		dropped = true
	}
	return dropped, nil
}

// DropMachine 清掉某机的全部待决（机器离线时，悬空审批不该继续亮在 Inbox）。
// repo 非 nil 时把删掉的待决一并从库里删（失败保留待决）。
func (s *ApprovalStore) DropMachine(machineID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.pending {
		if p.MachineID == machineID {
			if s.repo != nil {
				if err := s.repo.DeletePending(id); err != nil {
					return err
				}
			}
			delete(s.pending, id)
		}
	}
	return nil
}

// Pending 返回全部待决，按时间倒序（新的在上，映射 Inbox 大卡排序）。
func (s *ApprovalStore) Pending() []PendingApproval {
	s.mu.RLock()
	out := make([]PendingApproval, 0, len(s.pending))
	for _, p := range s.pending {
		out = append(out, *p)
	}
	s.mu.RUnlock()
	if s.common != nil {
		out = append(out, s.commonPending()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// PendingCount 返回全局待审批计数（顶栏 ⚑ K）。
func (s *ApprovalStore) PendingCount() int {
	return len(s.Pending())
}

// PendingByMachine 返回每机待审批计数（机群卡 ⚑ 角标）。
func (s *ApprovalStore) PendingByMachine() map[string]int {
	out := make(map[string]int)
	for _, p := range s.Pending() {
		out[p.MachineID]++
	}
	return out
}

// Resolved 返回已处理流水，按时间倒序。
func (s *ApprovalStore) Resolved() []ResolvedApproval {
	s.mu.RLock()
	out := append([]ResolvedApproval(nil), s.resolved...)
	s.mu.RUnlock()
	if s.common != nil {
		out = append(out, s.commonResolved()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if len(out) > s.resolvedCap {
		out = out[:s.resolvedCap]
	}
	return out
}
