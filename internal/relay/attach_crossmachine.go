package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// attach_crossmachine.go —— 「接入其他机」接管会话 registry。
//
// 场景：当前会话的 agent 不迁移，经 kite 接管另一台**自有**机器的 shell/agent 做验证。两条接入路
// （用户显式二选一）：
//   - 注入执行工具（tool）：给当前会话 agent 注入 run_remote_shell/agent（已注入），自有机接入
//     即装一个 blanket grant（③点对点委派，controller=发起机▶target）→ 后续调用 Decide 自动放行、不逐条问。
//   - 接管观察（observe）：起一个真 shell/agent PTY 会话（复用 SessionKindShell / attended 主路），PiP 只读
//     镜像 term.output；「接手↔交还」双向切换控制权（inputOwner=user 时放行 web 按键、agent 时丢弃 = 只读）。
//
// R3（红线 · 用户 2026-07-05 拍板「分享机禁裸 shell」）：
//   - 自有机（machineOwnerExempt=true）：任意 (mode,kind)；接入即装 blanket grant 自动放行；起始 cwd=授权根
//     （daemon 侧护栏），危险命令仍走既有审批/操作密码门。
//   - 分享机（ownsMachine 但非 owner）：**禁接管裸 shell**（kind=shell 一律拒，web 也隐藏该目标）；只允许
//     kind=agent（受目标机 ALLOW_SHELL 物理闸 + effectiveScope 收窄）；**不装 blanket grant**（每条 remote_agent
//     仍过四粒度门），授权目录须落 effectiveScope.Workspaces 内。
//
// 本 registry 只存**接入会话的 relay 侧记录**（授权窗 + 镜像会话绑定 + 接手态 + 待审批请求）。授权判定
// 复用 CrossMachineAuthz（③ Delegation）；owner 强校验复用 ownsMachine/machineOwnerExempt；op_password 门
// 复用 requireOpPassword——本层不重造安全，只做记录 + input 门控查询。

// AttachSession —— 一次「接入」的 relay 侧记录。
type AttachSession = ext.AttachSession

// 接手态常量（inputOwner）。
const (
	attachInputUser = ext.AttachInputUser // 接手期：用户驱动，web 按键放行
)

// AttachRequestPending —— agent 主动请求接入的待审批记录。
// 用户在控制台批准后按此建立接入（等价一次 web 接入弹框提交）；拒绝即作废。
type AttachRequestPending ext.AttachRequestPending

// attachRequestLifecycle 是接入请求的 owner 级生命周期现态，也是 A 类卡的有界终态记录（[汇流 DC-5b · V2-3]）：
// 只留最小元数据——不留理由与目录。
type attachRequestLifecycle = ext.AttachRequestLifecycle

// Expired 报告待审批接入请求在 now 是否已过期（TTL<=0 视作不过期）。
func (r AttachRequestPending) Expired(now time.Time) bool {
	if r.TTL <= 0 {
		return false
	}
	return !now.Before(r.CreatedAt.Add(r.TTL)) // 到期判定统一为 now>=expiresAt（与 B 类同口径）
}

// ExpiresAtTime 返回该请求的到期时刻（= CreatedAt+TTL）；ok=false 表示 TTL<=0 永不过期。
// web 据此显倒计时 + 到期自判失效（透出到 wire.AttachPendingReq.ExpiresAt）。
func (r AttachRequestPending) ExpiresAtTime() (time.Time, bool) {
	if r.TTL <= 0 {
		return time.Time{}, false
	}
	return r.CreatedAt.Add(r.TTL), true
}

// defaultAttachRequestTTL —— agent 主动请求接入的待审批默认存活窗口（过期作废）。
const defaultAttachRequestTTL = 30 * time.Minute

const (
	attachRequestLifecycleRetention = 24 * time.Hour
	attachRequestLifecycleMax       = 4096
)

// attachRegistry —— 接入会话 + 待审批请求的内存 registry（sync.Mutex 保护，clock 可注入便于测试控时）。
type attachRegistry struct {
	mu        sync.Mutex
	sessions  map[string]*AttachSession         // attachId → 接入会话
	byMirror  map[string]string                 // mirrorSessionId → attachId（input 门控 O(1) 反查）
	requests  map[string]*AttachRequestPending  // requestId → 待审批请求
	lifecycle map[string]attachRequestLifecycle // requestId → owner-scoped 生命周期现态
	// outbox 是待在锁外投递的终态转换（[汇流 DC-5b · V2-3]）；sink 启动时装一次。
	outbox       []attachRequestLifecycle
	sink         func(context.Context, []attachRequestLifecycle)
	now          func() time.Time
	newID        func() string
	reqTTL       time.Duration
	expiryHandle *schedule.Handle
}

func newAttachRegistry() *attachRegistry {
	return &attachRegistry{
		sessions:  map[string]*AttachSession{},
		byMirror:  map[string]string{},
		requests:  map[string]*AttachRequestPending{},
		lifecycle: map[string]attachRequestLifecycle{},
		now:       time.Now,
		newID:     newRandomToken,
		reqTTL:    defaultAttachRequestTTL,
	}
}

// mirrorInputOwner 反查某镜像会话的接手态：ok=false 表示该会话不是接入镜像（不门控，照常路由）。
// ok=true + owner=agent → 只读期，relay 丢弃 web 按键（防插手，input 门控服务器侧权威）。
func (r *attachRegistry) mirrorInputOwner(sessionID string) (owner string, isMirror bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	attachID, ok := r.byMirror[sessionID]
	if !ok {
		return "", false
	}
	s, ok := r.sessions[attachID]
	if !ok || expired(s.ExpiresAt, r.now()) {
		return "", false
	}
	return s.InputOwner, true
}

// takeBySession 移除并返回与 sessionID 关联（发起会话或镜像会话）的全部接入会话。
// 会话真终结时的反向联动入口：调用方据「关联身份是发起还是镜像」决定收尾动作（撤 grant / 是否回杀镜像）。
func (r *attachRegistry) takeBySession(sessionID string) []AttachSession {
	if sessionID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []AttachSession
	for id, s := range r.sessions {
		if s.OriginSessionID == sessionID || s.MirrorSessionID == sessionID {
			out = append(out, *s)
			delete(r.sessions, id)
			if s.MirrorSessionID != "" {
				delete(r.byMirror, s.MirrorSessionID)
			}
		}
	}
	return out
}

// mirrorSessionIDs 列当前全部未过期接入的镜像会话 id（fleet 快照据此给会话打
// attachControlled「被控中」标——web 列表置灰/徽标的数据源）。
func (r *attachRegistry) mirrorSessionIDs() map[string]struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make(map[string]struct{}, len(r.byMirror))
	for sid, attachID := range r.byMirror {
		if s, ok := r.sessions[attachID]; ok && !expired(s.ExpiresAt, now) {
			out[sid] = struct{}{}
		}
	}
	return out
}

// ── 待审批接入请求（agent 主动请求接入）──

// addRequest 登记一条待审批接入请求（owner 强校验 / R3 由调用方前置）。同一
// (owner, origin, target) 路由的未过期请求原子复用，避免并发/网络重试生成多卡。
// 返回请求副本和 created（true=本次新建，false=命中既有）。
func (r *attachRegistry) addRequest(req AttachRequestPending) (AttachRequestPending, bool) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.pruneLifecycleLocked(now)
	r.pruneRequestsLocked(now)
	for _, existing := range r.requests {
		if existing.Owner == req.Owner && existing.OriginMachine == req.OriginMachine &&
			existing.TargetMachine == req.TargetMachine {
			return *existing, false
		}
	}
	if req.ID == "" {
		req.ID = "ar_" + r.newID()
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	}
	if req.TTL <= 0 {
		req.TTL = r.reqTTL
	}
	cp := req
	r.requests[req.ID] = &cp
	lc := attachRequestLifecycle{
		ID: req.ID, Owner: req.Owner, Status: AttachReqStatePending, OriginMachine: req.OriginMachine,
		TargetMachine: req.TargetMachine, Mode: req.Mode, Kind: req.Kind, CreatedAt: req.CreatedAt,
	}
	if exp, ok := req.ExpiresAtTime(); ok {
		lc.ExpiresAt = exp
	}
	r.lifecycle[req.ID] = lc
	if r.expiryHandle != nil {
		if exp, ok := req.ExpiresAtTime(); ok {
			r.expiryHandle.WakeAt(exp)
		}
		r.expiryHandle.Kick()
	}
	return cp, true
}

// resolveRequestLocked 是接入请求离开 pending 的唯一一处状态转换（调用方持锁）：只认 pending → 终态一次，
// 每次转换都放进待投递队列，惰性的过期分支（prune、requestStatus、takeRequest）也就都会推帧。
func (r *attachRegistry) resolveRequestLocked(id, status string, resolvedAt time.Time) {
	r.resolveRequestOnceLocked(id, status, false, resolvedAt)
}

func (r *attachRegistry) resolveRequestOnceLocked(id, status string, once bool, resolvedAt time.Time) {
	lc, ok := r.lifecycle[id]
	if !ok || lc.Status != AttachReqStatePending {
		return
	}
	lc.Status = status
	lc.ResolvedAt = resolvedAt
	lc.Once = once && status == AttachReqStateApproved
	r.lifecycle[id] = lc
	r.outbox = append(r.outbox, lc)
	r.pruneLifecycleLocked(lc.ResolvedAt)
}

// unlockAndDeliver 解锁，然后把这段临界区里产出的终态转换交给 sink（锁外调用，sink 可以回头读 registry）。
func (r *attachRegistry) unlockAndDeliver() { r.unlockAndDeliverContext(context.Background()) }

func (r *attachRegistry) unlockAndDeliverContext(ctx context.Context) {
	out, sink := r.outbox, r.sink
	r.outbox = nil
	r.mu.Unlock()
	if len(out) > 0 && sink != nil {
		sink(ctx, out)
	}
}

// setRequestSink 装终态投递函数（启动时装一次）。
func (r *attachRegistry) setRequestSinkContext(sink func(context.Context, []attachRequestLifecycle)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sink = sink
}

// requestRecord 按编号查接入请求现态（投影用，纯读）：仍在等时回请求本身（pending=true；已过期未清扫的也在此列，
// 调用方按到期时刻呈现为过期），已结清回 lifecycle。非本人的请求视作不存在。不就地结清——投影在分段锁里读它。
func (r *attachRegistry) requestRecord(owner, id string) (req AttachRequestPending, lc attachRequestLifecycle, pending, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, exists := r.requests[id]; exists && p.Owner == owner {
		return *p, r.lifecycle[id], true, true
	}
	lc, ok = r.lifecycle[id]
	if !ok || lc.Owner != owner || lc.Status == AttachReqStatePending {
		return AttachRequestPending{}, attachRequestLifecycle{}, false, false
	}
	return AttachRequestPending{}, lc, false, true
}

// listLifecycles 列 owner 名下仍保留着的已结清接入请求。
func (r *attachRegistry) listLifecycles(owner string) []attachRequestLifecycle {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.pruneRequestsLocked(now)
	r.pruneLifecycleLocked(now)
	var out []attachRequestLifecycle
	for _, lc := range r.lifecycle {
		if lc.Owner == owner && lc.Status != AttachReqStatePending {
			out = append(out, lc)
		}
	}
	return out
}

func (r *attachRegistry) pruneLifecycleLocked(now time.Time) {
	for id, lc := range r.lifecycle {
		if lc.Status != AttachReqStatePending && !lc.ResolvedAt.IsZero() && now.Sub(lc.ResolvedAt) > attachRequestLifecycleRetention {
			delete(r.lifecycle, id)
		}
	}
	for len(r.lifecycle) > attachRequestLifecycleMax {
		oldestID := ""
		var oldest time.Time
		for id, lc := range r.lifecycle {
			if lc.Status == AttachReqStatePending || lc.ResolvedAt.IsZero() {
				continue
			}
			if oldestID == "" || lc.ResolvedAt.Before(oldest) {
				oldestID, oldest = id, lc.ResolvedAt
			}
		}
		if oldestID == "" {
			break // 不为压内存误删活跃 pending；pending 另受 30min TTL 管理。
		}
		delete(r.lifecycle, oldestID)
	}
}

// listRequests 列某 owner 未过期待审批接入请求（红点 + 列表）。
func (r *attachRegistry) listRequests(owner string) []AttachRequestPending {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.pruneRequestsLocked(now)
	var out []AttachRequestPending
	for _, req := range r.requests {
		if req.Owner == owner {
			out = append(out, *req)
		}
	}
	return out
}

func (r *attachRegistry) pruneRequestsLocked(now time.Time) {
	for id, req := range r.requests {
		if req.Expired(now) {
			r.resolveRequestLocked(id, AttachReqStateExpired, now)
			delete(r.requests, id)
		}
	}
}

// takeExpiredRequests 移除并返回全部已过期待审批请求（后台 sweeper 调：据此定向推
// attach.request.resolved{reason:expired} 让 owner 各端弹卡 + 列表即时出队）。惰性 pruneRequestsLocked
// 只删不返回，故另立此法返回被清列表。
func (r *attachRegistry) takeExpiredRequestsContext(ctx context.Context) []AttachRequestPending {
	r.mu.Lock()
	defer r.unlockAndDeliverContext(ctx)
	now := r.now()
	var out []AttachRequestPending
	for id, req := range r.requests {
		if req.Expired(now) {
			out = append(out, *req)
			r.resolveRequestLocked(id, AttachReqStateExpired, now)
			delete(r.requests, id)
		}
	}
	return out
}

// listAllVisible 列 registry 里 target 机对 actor 可控的接入会话（owner 强校验按目标机可控性，
// dev 逃生看全部）。
func (r *attachRegistry) listAllVisible(actor string, a *App) []ext.AttachSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var out []ext.AttachSession
	for _, s := range r.sessions {
		if expired(s.ExpiresAt, now) {
			continue
		}
		if a.Identity().OwnsMachine(actor, s.TargetMachine) {
			out = append(out, *s)
		}
	}
	return out
}

// newAttachID 预生成一个接入会话 id：装 attach-linked 委派需先知道持有者 id，
// 且必须**先登记持有、后 open 入册**——反序会留「已入册可被联动 reclaim、持有者却未登记」的窗口，
// 竞态下解除到不存在的持有者、留下孤儿 grant。
func (r *attachRegistry) newAttachID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return "at_" + r.newID()
}

// open 登记一次接入会话（授权 / 门控由调用方 attach_api.go 前置，本层只存）。返回该会话副本。
func (r *attachRegistry) open(s ext.AttachSession) ext.AttachSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.ID == "" {
		s.ID = "at_" + r.newID()
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = r.now()
	}
	if s.Mode == wire.AttachModeObserve && s.InputOwner == "" {
		s.InputOwner = "agent" // 观察路默认只读（agent 驱动）
	}
	cp := s
	r.sessions[s.ID] = &cp
	if s.MirrorSessionID != "" {
		r.byMirror[s.MirrorSessionID] = s.ID
	}
	return cp
}

// bindMirror 把一个已起的镜像会话绑到接入会话（observe 路：web 起会话拿到 sessionId 后回绑，供 input 门控）。
func (r *attachRegistry) bindMirror(attachID, sessionID string) (ext.AttachSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[attachID]
	if !ok || sessionID == "" {
		return ext.AttachSession{}, false
	}
	if s.MirrorSessionID != "" && s.MirrorSessionID != sessionID {
		delete(r.byMirror, s.MirrorSessionID)
	}
	s.MirrorSessionID = sessionID
	r.byMirror[sessionID] = attachID
	return *s, true
}

// setInputOwner 切接手态（接手 user / 交还 agent）。返回更新后的会话副本。
func (r *attachRegistry) setInputOwner(attachID, owner string) (ext.AttachSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[attachID]
	if !ok {
		return ext.AttachSession{}, false
	}
	s.InputOwner = owner
	return *s, true
}

// get 取一次接入会话（未过期）。过期即视作不存在（惰性清理留给 pruneExpired）。
func (r *attachRegistry) get(attachID string) (ext.AttachSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[attachID]
	if !ok || expired(s.ExpiresAt, r.now()) {
		return ext.AttachSession{}, false
	}
	return *s, true
}

// close 收回一次接入会话（撤 grant / 杀镜像由调用方前置），返回被移除的会话副本供审计 + 推 attach.closed。
func (r *attachRegistry) close(attachID string) (ext.AttachSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[attachID]
	if !ok {
		return ext.AttachSession{}, false
	}
	delete(r.sessions, attachID)
	if s.MirrorSessionID != "" {
		delete(r.byMirror, s.MirrorSessionID)
	}
	return *s, true
}

// list 列某 owner 名下未过期接入会话（授权可见性由调用方按 owner 过滤后传入；本层再滤过期）。
func (r *attachRegistry) list(owner string) []ext.AttachSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var out []ext.AttachSession
	for _, s := range r.sessions {
		if s.Owner == owner && !expired(s.ExpiresAt, now) {
			out = append(out, *s)
		}
	}
	return out
}

// pruneExpired 清授权窗到期的接入会话，返回被清列表（调用方据此杀镜像会话 + 推 attach.closed，TTL 到期即断）。
func (r *attachRegistry) pruneExpired() []ext.AttachSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var out []ext.AttachSession
	for id, s := range r.sessions {
		if expired(s.ExpiresAt, now) {
			out = append(out, *s)
			delete(r.sessions, id)
			if s.MirrorSessionID != "" {
				delete(r.byMirror, s.MirrorSessionID)
			}
		}
	}
	return out
}

func (r *attachRegistry) requestStatus(owner, id string) (ext.AttachRequestLifecycle, bool) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.pruneLifecycleLocked(now)
	lc, ok := r.lifecycle[id]
	if !ok || lc.Owner != owner {
		return ext.AttachRequestLifecycle{}, false
	}
	if req, exists := r.requests[id]; exists && req.Expired(now) {
		delete(r.requests, id)
		r.resolveRequestLocked(id, ext.AttachReqStateExpired, now)
		lc = r.lifecycle[id]
	}
	return lc, true
}

// takeRequestAs 在同一把锁里取走一条待审批接入请求并定下终态 status（批准 / 拒绝；[汇流 DC-5b]）：
// 不会出现「请求已取走、生命周期却还是 pending」的中间态。status 为空时只取走。已过期的就地按过期结清。
func (r *attachRegistry) takeRequestAs(id, status string, once bool) (AttachRequestPending, bool) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	req, ok := r.requests[id]
	if !ok || req.Expired(now) {
		if ok {
			r.resolveRequestLocked(id, ext.AttachReqStateExpired, now)
		}
		delete(r.requests, id)
		return AttachRequestPending{}, false
	}
	delete(r.requests, id)
	if status != "" {
		r.resolveRequestOnceLocked(id, status, once, now)
	}
	return *req, true
}
