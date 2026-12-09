package relay

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

const (
	maxActionQuotaPending    = 1024
	maxActionQuotaCache      = ext.MaxActionQuotaCache
	actionQuotaCacheTTL      = 24 * time.Hour
	actionQuotaMaxFutureSkew = 2 * time.Minute
)

type actionQuotaKey struct {
	owner, machineID, agent, vendor string
}

type actionQuotaPending struct {
	key       actionQuotaKey
	sessionID string
	response  chan wire.AgentQuotaResponse
}

type actionQuotaReqRouter struct {
	mu            sync.Mutex
	pending       map[string]actionQuotaPending
	factsSB       *cache.External[quotaExternalKeySB, wire.AgentQuotaResponse]
	versionsSB    map[actionQuotaKey]quotaVersionSB
	nextVersionSB uint64
}

func newActionQuotaReqRouter() *actionQuotaReqRouter {
	return &actionQuotaReqRouter{
		pending:    make(map[string]actionQuotaPending),
		versionsSB: make(map[actionQuotaKey]quotaVersionSB),
	}
}

func (r *actionQuotaReqRouter) register(
	reqID string,
	pending actionQuotaPending,
) (chan wire.AgentQuotaResponse, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) >= maxActionQuotaPending {
		return nil, false
	}
	if _, exists := r.pending[reqID]; exists {
		return nil, false
	}
	ch := make(chan wire.AgentQuotaResponse, 1)
	pending.response = ch
	r.pending[reqID] = pending
	return ch, true
}

func (r *actionQuotaReqRouter) cancel(reqID string) {
	r.mu.Lock()
	delete(r.pending, reqID)
	r.mu.Unlock()
}

func (r *actionQuotaReqRouter) consume(
	machineID string,
	response wire.AgentQuotaResponse,
) (actionQuotaPending, bool) {
	r.mu.Lock()
	pending, found := r.pending[response.ReqID]
	if !found ||
		pending.key.machineID != machineID ||
		response.MachineID != pending.key.machineID ||
		response.SessionID != pending.sessionID ||
		response.Agent != pending.key.agent ||
		response.Vendor != pending.key.vendor {
		r.mu.Unlock()
		return actionQuotaPending{}, false
	}
	delete(r.pending, response.ReqID)
	r.mu.Unlock()
	return pending, true
}

// cachedEntry 除了缓存值还回「脏不脏」。派发路径据此决定要不要先刷新；界面路径不看这一位。
func (r *actionQuotaReqRouter) cachedEntry(key actionQuotaKey) (wire.AgentQuotaResponse, bool, bool) {
	return r.cachedEntrySB(key)
}

func (r *actionQuotaReqRouter) store(key actionQuotaKey, response wire.AgentQuotaResponse) {
	r.storeSB(key, response)
}

// markDirty retains only refresh metadata; the response lives in External.
func (r *actionQuotaReqRouter) markDirty(key actionQuotaKey) {
	r.markDirtySB(key)
}

func (r *actionQuotaReqRouter) dueForRefresh(now time.Time, refreshAfter time.Duration, limit int) []actionQuotaKey {
	return r.dueForRefreshSB(now, refreshAfter, limit)
}

// actionQuotaMode 决定这一次读额度**能不能触发探测**。
//
// 实测「点开领队加载很久」：资源快照对每个目标并行起一次
// 探测，单次超时 22 秒，缓存过期判定默认只有 120 秒——隔两分钟再打开就重探一轮，有台机器慢或
// 离线就等满超时。谁先打开谁承担那 22 秒。
//
// 现在把「谁能触发探测」写成显式模式：**界面永远只读**，读到旧数据就如实标注数据截至何时；
// 只有真正要消耗额度的派发路径才在必要时刷新。
type actionQuotaMode int

const (
	// actionQuotaReadOnly：只读池子，任何情况下不发探测、不等待。
	actionQuotaReadOnly actionQuotaMode = iota
	// actionQuotaEnsureFresh：真的要消耗额度了。脏的或超过刷新节奏的先刷新一次。
	actionQuotaEnsureFresh
)

// lookupActionQuota 是**只读**读法：给界面用，永不触发探测、永不等待。
func (a *App) lookupActionQuota(
	owner string,
	target ActionResourceTargetSnapshot,
	staleAfter time.Duration,
) ActionResourceTargetSnapshot {
	if sessionOnlyQuotaVendor(target.Vendor, target.Agent) {
		target.QuotaStatus = ActionQuotaUnsupported
		target.AccountDiscoveryStatus = ActionAccountUnsupported
		return target
	}
	if !target.Online {
		target.QuotaStatus = ActionQuotaUnavailable
		target.AccountDiscoveryStatus = ActionAccountUnavailable
		return target
	}
	if !a.hub.DaemonSupportsAgentQuota(target.MachineID) {
		target.QuotaStatus = ActionQuotaUnsupported
		target.AccountDiscoveryStatus = ActionAccountUnsupported
		return target
	}
	key := actionQuotaKey{
		owner: owner, machineID: target.MachineID, agent: target.Agent, vendor: target.Vendor,
	}
	cached, _, found := a.actionQuotaReqs.cachedEntry(key)
	// 这家本来就不导出额度：说「这家不报额度」，别说成「额度不可用」——
	// 后者会让用户以为是自己的订阅或登录出了问题，去查一件根本没坏的事。
	if found && cached.Status == wire.AgentQuotaStatusUnsupported {
		target.QuotaStatus = ActionQuotaUnsupported
		target.AccountDiscoveryStatus = ActionAccountUnsupported
		return target
	}
	if !found || len(cached.Buckets) == 0 {
		target.QuotaStatus = ActionQuotaUnavailable
		target.AccountDiscoveryStatus = ActionAccountUnavailable
		return target
	}
	status := ActionQuotaStale
	if cached.Status == wire.AgentQuotaStatusOK && cached.FetchedAtMs > 0 && !cached.Stale {
		now := time.Now().UTC()
		fetched := time.UnixMilli(cached.FetchedAtMs).UTC()
		if !fetched.After(now.Add(actionQuotaMaxFutureSkew)) && now.Sub(fetched) <= staleAfter {
			status = ActionQuotaFresh
		}
	}
	// 读到旧数据就如实标注（QuotaFetchedAt 由 projectActionQuota 填），不为了一个数字把整页卡住。
	return projectActionQuota(target, cached, status)
}

func (a *App) queryActionQuota(
	ctx context.Context,
	owner, sessionID string,
	target ActionResourceTargetSnapshot,
	staleAfter time.Duration,
) ActionResourceTargetSnapshot {
	return a.queryActionQuotaWithRefresh(ctx, owner, sessionID, target, staleAfter, staleAfter)
}

// queryActionQuotaWithRefresh 是消耗路径的读法：脏的、或**旧到不能用来派活的**，先真去探一次。
//
// refreshAfter 管性能（隔多久主动刷新），staleAfter 管安全（多旧算陈旧、触发 onUnavailable）。
// 两者此前是同一个数，于是「不每两分钟重探，数据就会被判陈旧进而拒绝派发」——
// 单纯把它改大等于放松陈旧判定，拿超额派发换加载速度。
//
// 但拆开之后必须有一条不变量把它们绑住，否则 staleAfter 与 refreshAfter
// 之间会张开一个必卡区间。这条界收敛在 actionQuotaCacheHorizon 里——去读那儿的注释。
// **这个函数返回的 target 不会再带 ActionQuotaStale**：要么缓存够新（Fresh），
// 要么已经真去探过一次（探测结果自己说了算，问不到才 fallback 成 stale）。
func (a *App) queryActionQuotaWithRefresh(
	ctx context.Context,
	owner, sessionID string,
	target ActionResourceTargetSnapshot,
	staleAfter, refreshAfter time.Duration,
) ActionResourceTargetSnapshot {
	if sessionOnlyQuotaVendor(target.Vendor, target.Agent) {
		target.QuotaStatus = ActionQuotaUnsupported
		target.AccountDiscoveryStatus = ActionAccountUnsupported
		return target
	}
	if !target.Online {
		target.QuotaStatus = ActionQuotaUnavailable
		target.AccountDiscoveryStatus = ActionAccountUnavailable
		return target
	}
	if !a.hub.DaemonSupportsAgentQuota(target.MachineID) {
		target.QuotaStatus = ActionQuotaUnsupported
		target.AccountDiscoveryStatus = ActionAccountUnsupported
		return target
	}
	key := actionQuotaKey{
		owner: owner, machineID: target.MachineID, agent: target.Agent, vendor: target.Vendor,
	}
	cached, dirty, cachedFound := a.actionQuotaReqs.cachedEntry(key)
	if !dirty && cachedFound && cached.Status == wire.AgentQuotaStatusOK && cached.FetchedAtMs > 0 {
		now := time.Now().UTC()
		fetched := time.UnixMilli(cached.FetchedAtMs).UTC()
		if !fetched.After(now.Add(actionQuotaMaxFutureSkew)) &&
			now.Sub(fetched) <= actionQuotaCacheHorizon(staleAfter, refreshAfter) {
			return projectActionQuota(target, cached, ActionQuotaFresh)
		}
	}
	reqID := "action_quota_" + uuid.NewString()
	request := wire.AgentQuotaRequest{
		ReqID: reqID, SessionID: sessionID, MachineID: target.MachineID,
		Agent: target.Agent, Vendor: target.Vendor, Force: true,
	}
	ch, ok := a.actionQuotaReqs.register(reqID, actionQuotaPending{
		key: key, sessionID: sessionID,
	})
	if !ok {
		return actionQuotaFallback(target, cached, cachedFound)
	}
	defer a.actionQuotaReqs.cancel(reqID)
	frame, err := wire.NewFrame(wire.TypeAgentQuotaRequest, request)
	if err != nil || !a.hub.SendToDaemon(target.MachineID, frame) {
		return actionQuotaFallback(target, cached, cachedFound)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	select {
	case response := <-ch:
		currentOwner, owned, ownerErr := lookupMachineOwner(a.authn, target.MachineID)
		if ownerErr != nil || !owned || currentOwner != owner {
			return actionQuotaFallback(target, cached, cachedFound)
		}
		if response.Status == wire.AgentQuotaStatusOK && response.FetchedAtMs > 0 {
			now := time.Now().UTC()
			fetched := time.UnixMilli(response.FetchedAtMs).UTC()
			if fetched.After(now.Add(actionQuotaMaxFutureSkew)) {
				return actionQuotaFallback(target, cached, cachedFound)
			}
			status := ActionQuotaFresh
			if response.Stale || now.Sub(fetched) > staleAfter {
				status = ActionQuotaStale
			}
			a.actionQuotaReqs.store(key, response)
			return projectActionQuota(target, response, status)
		}
		if response.Stale && len(response.Buckets) > 0 {
			a.actionQuotaReqs.store(key, response)
			return projectActionQuota(target, response, ActionQuotaStale)
		}
		switch response.Status {
		case wire.AgentQuotaStatusUnsupported:
			// 记下来：这家不导出额度是**稳定事实**，不是这一次没读到。
			// 不缓存的话，只读路径（界面）每次都读成「不可用」。
			a.actionQuotaReqs.store(key, response)
			target.QuotaStatus = ActionQuotaUnsupported
			target.AccountDiscoveryStatus = ActionAccountUnsupported
		case wire.AgentQuotaStatusNotLoggedIn:
			target.QuotaStatus = ActionQuotaUnavailable
			target.AccountDiscoveryStatus = ActionAccountNotLoggedIn
		default:
			target.QuotaStatus = ActionQuotaUnavailable
			target.AccountDiscoveryStatus = ActionAccountUnavailable
		}
		return target
	case <-waitCtx.Done():
		return actionQuotaFallback(target, cached, cachedFound)
	}
}

var sessionOnlyQuotaVendors = map[string]struct{}{
	"antigravity": {}, "deepseek-harness": {},
}

func sessionOnlyQuotaVendor(vendor, agent string) bool {
	canonical := wire.VendorOf(vendor)
	if canonical == "" {
		canonical = wire.VendorOf(agent)
	}
	_, onlySession := sessionOnlyQuotaVendors[canonical]
	return onlySession
}

func (a *App) querySessionAgentQuota(ctx context.Context, owner string, s Session, target ActionResourceTargetSnapshot, refresh bool) wire.AgentQuotaResponse {
	vendor := target.Vendor
	unavailable := wire.AgentQuotaResponse{Status: wire.AgentQuotaStatusUnavailable, ErrorCode: "probe_failed"}
	request := wire.AgentQuotaRequest{
		ReqID: "session_quota_" + uuid.NewString(), SessionID: s.ID, MachineID: s.MachineID,
		Vendor: vendor, Agent: strings.TrimSpace(s.Agent), Force: refresh,
	}
	if refresh {
		request.Trigger = "user"
	}
	pending := agentQuotaPending{
		owner: owner, machineID: s.MachineID, sessionID: s.ID, vendor: vendor, agent: request.Agent,
		reply: make(chan wire.AgentQuotaResponse, 1),
	}
	frame, err := wire.NewFrame(wire.TypeAgentQuotaRequest, request)
	if err != nil || !a.agentQuotaReqs.record(request.ReqID, pending) {
		return unavailable
	}
	defer a.agentQuotaReqs.cancel(request.ReqID, pending)
	if !a.hub.SendToDaemon(s.MachineID, frame) {
		return unavailable
	}
	waitCtx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	select {
	case response := <-pending.reply:
		return response
	case <-waitCtx.Done():
		return unavailable
	}
}

func actionQuotaFallback(
	target ActionResourceTargetSnapshot,
	cached wire.AgentQuotaResponse,
	found bool,
) ActionResourceTargetSnapshot {
	if found && len(cached.Buckets) > 0 {
		return projectActionQuota(target, cached, ActionQuotaStale)
	}
	target.QuotaStatus = ActionQuotaUnavailable
	target.AccountDiscoveryStatus = ActionAccountUnavailable
	return target
}

func projectActionQuota(
	target ActionResourceTargetSnapshot,
	response wire.AgentQuotaResponse,
	status string,
) ActionResourceTargetSnapshot {
	target.QuotaStatus = status
	target.QuotaBuckets = append([]wire.AgentQuotaBucket(nil), response.Buckets...)
	if validAgentAccountFingerprint(response.AccountFingerprint) {
		target.AccountID = response.AccountFingerprint
		target.AccountLabel = strings.TrimSpace(response.AccountLabel)
		if target.AccountLabel == "" {
			target.AccountLabel = "自动识别账号"
		}
		target.QuotaScopeConfidence = "verified"
		target.AccountDiscoveryStatus = ActionAccountDetected
	} else {
		target.AccountDiscoveryStatus = ActionAccountUnsupported
	}
	if response.FetchedAtMs > 0 {
		target.QuotaFetchedAt = time.UnixMilli(response.FetchedAtMs).UTC()
	}
	return target
}

// actionQuotaStaleAfter 管**安全**：多旧算陈旧，陈旧即触发 onUnavailable。
func actionQuotaStaleAfter(
	policy OrchestratorDispatchPolicy,
	machineID, agent string,
) time.Duration {
	seconds := defaultOrchestratorQuotaStaleAfterSeconds
	if rule, found := orchestratorAgentRule(policy, machineID, agent); found &&
		rule.Quota.StaleAfterSeconds > 0 {
		seconds = rule.Quota.StaleAfterSeconds
	}
	return time.Duration(seconds) * time.Second
}

// actionQuotaCacheHorizon 是**消耗路径**能吃多旧的缓存——两个阈值里更短的那个。
//
// 这里就是两个数打架的地方，2026-08-27 生产实测代价是**每场行动
// 白等 11 分 18 秒**（行动 `ap_c82cb510`：15:24:42 计划出炉进等待 → 15:36:00 才派出）。
//
// 拆成两个数本身是对的：`refreshAfter` 管性能（隔多久主动重探一次），
// `staleAfter` 管安全（多旧算陈旧、触发 onUnavailable）。漏掉的是**把它们绑在一起的那条
// 不变量**：默认值 refreshAfter=900s > staleAfter=120s，于是 120s–900s 成了必卡区间——
// 这份数据「旧到不可用」（派发门按 staleAfter 判 stale + 默认档 deny 直接拒），
// 却「没旧到该刷新」（吃缓存不重探）。谁也不会去把它变新，只能干等到第 900 秒。
//
// 而额度是领队起动那一刻刷新的，**领队规划本身要 7–9 分钟**：计划一出炉，
// 那份数字必然已经超过 120 秒。所以这不是偶发，是**每场行动必现**。
//
// 修法不是把 staleAfter 调大（那等于放松陈旧判定，拿超额派发换加载速度），
// 而是让消耗路径认这条界：**旧到不能用来派活，就必须去探一次**。
// 探不到自会 fallback 成 stale 并如实上报——那时的 stale 是真的问不到，不是懒得问。
//
// 只读路径（界面）不受影响：它走 lookupActionQuota，一个往返都不发。
func actionQuotaCacheHorizon(staleAfter, refreshAfter time.Duration) time.Duration {
	if staleAfter > 0 && staleAfter < refreshAfter {
		return staleAfter
	}
	return refreshAfter
}

// actionQuotaRefreshAfter 管**性能**：隔多久主动刷新一次。它只兜住云鸢看不见的那类消耗，
// 云鸢自己派出去的消耗走「跑完即标脏」。
func actionQuotaRefreshAfter(
	policy OrchestratorDispatchPolicy,
	machineID, agent string,
) time.Duration {
	seconds := defaultOrchestratorQuotaRefreshAfterSeconds
	if rule, found := orchestratorAgentRule(policy, machineID, agent); found &&
		rule.Quota.RefreshAfterSeconds > 0 {
		seconds = rule.Quota.RefreshAfterSeconds
	}
	return time.Duration(seconds) * time.Second
}

// markActionQuotaConsumed 在执行智能体走到终态时把这一份额度标脏。
//
// 这是「事件驱动刷新」的产生端：真正消耗时必然刷新，数据在要用的那一刻反而更新鲜；
// 对已知的消耗用轮询去猜纯属浪费。
func (a *App) markActionQuotaConsumed(owner, machineID, agent, vendor string) {
	if a == nil || a.actionQuotaReqs == nil || owner == "" || machineID == "" || agent == "" {
		return
	}
	a.actionQuotaReqs.markDirty(actionQuotaKey{
		owner: owner, machineID: machineID, agent: agent, vendor: vendor,
	})
	// vendor 由快照回填，调用点未必知道；两种写法都标一遍，成本只是一次 map 查找。
	if vendor != "" {
		a.actionQuotaReqs.markDirty(actionQuotaKey{
			owner: owner, machineID: machineID, agent: agent, vendor: wire.VendorOf(agent),
		})
	}
}
