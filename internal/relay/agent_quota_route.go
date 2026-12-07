package relay

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const (
	// maxAgentQuotaReqIDLen 收窄 web 可控的关联键。浏览器使用 UUID；160 bytes 已远高于正常值，
	// 同时避免超长 reqId 长时间占住 pending map / 日志字段。
	maxAgentQuotaReqIDLen = 160
	// agentQuotaReqTTL 覆盖 daemon 的 25s 探针硬顶并与 web 30s 请求预算对齐。到期响应不再代表
	// 当前激活会话的那次刷新，必须丢弃。
	agentQuotaReqTTL = 30 * time.Second
	// maxAgentQuotaPending 是 relay 单实例在途额度读取的硬上界。正常每个激活会话五分钟一笔；
	// 上界只作异常流量下的内存保险丝，满时拒绝新请求，不能逐出已下发请求的合法关联。
	maxAgentQuotaPending = 8192
	// 真实 web 请求还要按连接 / owner / 目标机器收窄。否则一个已登录用户可瞬间塞满全局
	// pending，并让 daemon 为同一 provider 的 singleflight 派生数千个等待 goroutine。
	// 正常 UI 同一激活会话只有一笔五分钟轮询，手动刷新也远低于这些上限。
	maxAgentQuotaPendingPerOrigin  = 16
	maxAgentQuotaPendingPerOwner   = 64
	maxAgentQuotaPendingPerMachine = 128

	// daemon 是独立升级的信任域，不能假定它永远和 relay 的 wire 语义同步。额度响应只允许
	// 很小的展示白名单；这些上界也保证一个 response 远小于全局 4MiB WS 读限额。
	maxAgentQuotaBuckets          = 32
	maxAgentQuotaWindowsPerBucket = 8
	maxAgentQuotaLabelRunes       = 128
	maxAgentQuotaLabelBytes       = 512
	maxAgentQuotaMessageRunes     = 256
	maxAgentQuotaMessageBytes     = 1024
	maxAgentQuotaErrorCodeBytes   = 96
	maxAgentQuotaResponseBytes    = 64 << 10

	// 窗口时长允许到十年，足够覆盖按月、按年或更长的额度窗口，同时拒绝 int64 漂移值。
	maxAgentQuotaWindowDurationMins = int64(10 * 366 * 24 * 60)
	minAgentQuotaUnixSeconds        = int64(946684800)  // 2000-01-01
	maxAgentQuotaUnixSeconds        = int64(4102444800) // 2100-01-01
)

const agentQuotaClockSkew = 24 * time.Hour

// agentQuotaPending 是一次已经通过 session + strict owner 守门、且真实入 daemon 发送队列的
// web 请求锚。响应必须逐字段命中这份不可变快照才能被消费。
type agentQuotaPending struct {
	owner     string
	machineID string
	sessionID string
	agent     string
	vendor    string
	origin    *wsConn
	reply     chan wire.AgentQuotaResponse
	expiresAt time.Time
}

// agentQuotaReqRouter 为 quota response 提供有界、一次性关联：错误来源/错误身份不消费，正确响应
// 原子 take；web/daemon 断连即时清，TTL + 硬上界兜底 relay 重启或遗漏清理。
type agentQuotaReqRouter struct {
	mu  sync.Mutex
	m   map[string]agentQuotaPending
	ttl time.Duration
	now func() time.Time
}

func newAgentQuotaReqRouter() *agentQuotaReqRouter {
	return &agentQuotaReqRouter{
		m:   make(map[string]agentQuotaPending),
		ttl: agentQuotaReqTTL,
		now: time.Now,
	}
}

// record 在下发 daemon 前登记请求。同一个未过期 reqId 不允许覆盖，即使 owner 相同也拒绝：
// 否则旧响应可能被误配给后一笔刷新。
func (r *agentQuotaReqRouter) record(reqID string, pending agentQuotaPending) bool {
	if r == nil || reqID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneLocked(now)
	if _, exists := r.m[reqID]; exists {
		return false
	}
	if len(r.m) >= maxAgentQuotaPending {
		return false
	}
	// origin=nil 只用于内部兼容与单测；真实 WS 路径总带已登记连接。对真实请求同时限制
	// 单 tab、多 tab 和单 daemon 三个放大维度，避免任何一个租户/机器占满全局资源。
	if pending.origin != nil || pending.reply != nil {
		var sameOrigin, sameOwner, sameMachine int
		for _, current := range r.m {
			if pending.origin != nil && current.origin == pending.origin {
				sameOrigin++
			}
			if current.owner == pending.owner {
				sameOwner++
			}
			if current.machineID == pending.machineID {
				sameMachine++
			}
			if sameOrigin >= maxAgentQuotaPendingPerOrigin ||
				sameOwner >= maxAgentQuotaPendingPerOwner ||
				sameMachine >= maxAgentQuotaPendingPerMachine {
				return false
			}
		}
	}
	pending.expiresAt = now.Add(r.ttl)
	r.m[reqID] = pending
	return true
}

// cancel 撤销一笔尚未真正送达 daemon 的登记。逐字段复核避免未来调用方误删同 reqId 的新请求。
func (r *agentQuotaReqRouter) cancel(reqID string, pending agentQuotaPending) {
	if r == nil || reqID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.m[reqID]
	if ok && current.sameIdentity(pending) && current.origin == pending.origin && current.reply == pending.reply {
		delete(r.m, reqID)
	}
}

// consumeResponse 原子执行「存在 + 未过期 + 来源 machine + payload 全身份匹配 + 首次消费」。
// 任一字段不符时保留 pending，让随后真正的 daemon 响应仍有机会兑现。
func (r *agentQuotaReqRouter) consumeResponse(responder string, response wire.AgentQuotaResponse) (agentQuotaPending, bool) {
	if r == nil || response.ReqID == "" {
		return agentQuotaPending{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	pending, ok := r.m[response.ReqID]
	if !ok {
		return agentQuotaPending{}, false
	}
	if !r.now().Before(pending.expiresAt) {
		delete(r.m, response.ReqID)
		return agentQuotaPending{}, false
	}
	if responder != pending.machineID ||
		response.MachineID != pending.machineID ||
		response.SessionID != pending.sessionID ||
		response.Agent != pending.agent ||
		response.Vendor != pending.vendor {
		return agentQuotaPending{}, false
	}
	delete(r.m, response.ReqID)
	return pending, true
}

func (r *agentQuotaReqRouter) dropConn(conn *wsConn) {
	if r == nil || conn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for reqID, pending := range r.m {
		if pending.origin == conn {
			delete(r.m, reqID)
		}
	}
}

func (r *agentQuotaReqRouter) dropMachine(machineID string) {
	if r == nil || machineID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for reqID, pending := range r.m {
		if pending.machineID == machineID {
			delete(r.m, reqID)
		}
	}
}

func (r *agentQuotaReqRouter) pruneLocked(now time.Time) {
	for reqID, pending := range r.m {
		if !now.Before(pending.expiresAt) {
			delete(r.m, reqID)
		}
	}
}

func (p agentQuotaPending) sameIdentity(other agentQuotaPending) bool {
	return p.owner == other.owner &&
		p.machineID == other.machineID &&
		p.sessionID == other.sessionID &&
		p.agent == other.agent &&
		p.vendor == other.vendor
}

// handleAgentQuotaRequest 处理账户级额度读取。客户端唯一权威寻址字段是 sessionId；机器、
// agent、vendor 全部由 relay 会话登记态覆写。额度包含 provider 账户元数据，因此权限严于普通
// session/git 读取：必须是 authn.OwnerOf(machine)==actor，分享 grantee 即使可访问会话也拒绝。
func (a *App) handleAgentQuotaRequest(actor string, origin *wsConn, frame wire.Frame) {
	var request wire.AgentQuotaRequest
	if frame.Decode(&request) != nil {
		return
	}
	actor = strings.TrimSpace(actor)
	// 真实 WS 路径的 actor 来自已验签连接。再次绑定 origin.actor，防未来内部调用错把
	// A 的身份与 B 的连接拼在一起并留下无法正确按断连回收的 pending。
	if origin != nil && strings.TrimSpace(origin.actor) != actor {
		return
	}
	trimmedReqID := strings.TrimSpace(request.ReqID)
	trimmedSessionID := strings.TrimSpace(request.SessionID)
	if len(request.ReqID) > maxAgentQuotaReqIDLen ||
		trimmedReqID == "" || trimmedReqID != request.ReqID ||
		trimmedSessionID == "" || trimmedSessionID != request.SessionID {
		return
	}
	session, ok := a.sessions.Get(request.SessionID)
	if !ok {
		return // 未知 session 无法安全确定 owner，fail-close 且不泄漏其存在性
	}
	agent := strings.TrimSpace(session.Agent)
	vendor := wire.VendorOf(strings.TrimSpace(session.Vendor))
	if vendor == "" {
		vendor = wire.VendorOf(agent)
	}
	owner, owned, ownerErr := lookupMachineOwner(a.authn, session.MachineID)
	if ownerErr != nil {
		a.sendAgentQuotaToRequester(origin, actor, wire.AgentQuotaResponse{
			ReqID: request.ReqID, SessionID: session.ID, MachineID: session.MachineID,
			Agent: agent, Vendor: vendor, Status: wire.AgentQuotaStatusUnavailable,
			ErrorCode: "auth_unavailable", Message: "机器归属校验暂不可用，请稍后重试",
		})
		return
	}
	owner = strings.TrimSpace(owner)
	if !owned || owner == "" || owner != actor {
		a.denyCrossTenant(actor, session.MachineID, session.ID, "agent.quota")
		return
	}

	request.SessionID = session.ID
	request.MachineID = session.MachineID
	request.Agent = agent
	request.Vendor = vendor
	if request.Trigger != "user" {
		request.Trigger = ""
	}

	if !a.hub.DaemonOnline(session.MachineID) {
		a.sendAgentQuotaToRequester(origin, owner, wire.AgentQuotaResponse{
			ReqID: request.ReqID, SessionID: session.ID, MachineID: session.MachineID,
			Agent: agent, Vendor: vendor, Status: wire.AgentQuotaStatusUnavailable,
			ErrorCode: "daemon_offline", Message: "目标机器离线，暂时无法读取智能体额度",
		})
		return
	}
	if !a.hub.DaemonSupportsAgentQuota(session.MachineID) {
		a.sendAgentQuotaToRequester(origin, owner, wire.AgentQuotaResponse{
			ReqID: request.ReqID, SessionID: session.ID, MachineID: session.MachineID,
			Agent: agent, Vendor: vendor, Status: wire.AgentQuotaStatusUnsupported,
			ErrorCode: "daemon_upgrade_required", Message: "该机器上的 Kite daemon 版本尚不支持额度读取，请先升级",
		})
		return
	}

	routed, err := wire.NewFrame(wire.TypeAgentQuotaRequest, request)
	if err != nil {
		return
	}
	routed.MachineID = session.MachineID
	pending := agentQuotaPending{
		owner: owner, machineID: session.MachineID, sessionID: session.ID,
		agent: agent, vendor: vendor, origin: origin,
	}
	if !a.agentQuotaReqs.record(request.ReqID, pending) {
		// 同 reqId 尚在途或全局 pending 已达硬上界：fail-close，不下发第二笔；同时给
		// web 一个白名单终态，避免静默等满 30s。既有 pending 不消费、不覆盖。
		a.sendAgentQuotaToRequester(origin, owner, wire.AgentQuotaResponse{
			ReqID: request.ReqID, SessionID: session.ID, MachineID: session.MachineID,
			Agent: agent, Vendor: vendor, Status: wire.AgentQuotaStatusUnavailable,
			ErrorCode: "relay_busy", Message: "额度请求正在处理中，请稍后重试",
		})
		return
	}
	if isDSHVendor(vendor) {
		go func() {
			response := a.deepSeekQuota(context.Background(), owner, session.MachineID, request.Force && request.Trigger == "user")
			response.ReqID, response.SessionID = request.ReqID, request.SessionID
			response.Agent, response.Vendor = agent, vendor
			reply, err := wire.NewFrame(wire.TypeAgentQuotaResponse, response)
			if err == nil {
				a.handleAgentQuotaResponse(session.MachineID, reply)
			} else {
				a.agentQuotaReqs.cancel(request.ReqID, pending)
			}
		}()
		return
	}
	if !a.hub.SendToDaemon(session.MachineID, routed) {
		a.agentQuotaReqs.cancel(request.ReqID, pending)
		// capability 检查与 enqueue 间可能恰好断线；不能留给 web 等超时后猜原因。
		a.sendAgentQuotaToRequester(origin, owner, wire.AgentQuotaResponse{
			ReqID: request.ReqID, SessionID: session.ID, MachineID: session.MachineID,
			Agent: agent, Vendor: vendor, Status: wire.AgentQuotaStatusUnavailable,
			ErrorCode: "daemon_offline", Message: "目标机器已离线，额度请求未送达",
		})
	}
}

// handleAgentQuotaResponse 只接受命中 pending 的首个全身份匹配响应。Decode 到严格结构体再重编码
// 会剥掉 daemon/provider 私自附加的原始字段。命中后仍要检查数量、文本与窗口语义：daemon 可能比
// relay 新/旧或已受损，不能把它的结构体当作已信任输入。身份正确但 payload 非法时消费该 pending
// 并只回一个安全 unavailable 终态，避免网页等满 30s 或 daemon 重复灌入超大包。
// 响应只投请求时记录的已验签 web 连接（无连接上下文的内部调用才回落 owner），不进入
// session history、不会被其它 tab、grantee、unsolicited frame 或 replay 看到。
func (a *App) handleAgentQuotaResponse(machineID string, frame wire.Frame) {
	var response wire.AgentQuotaResponse
	if frame.Decode(&response) != nil || len(response.ReqID) > maxAgentQuotaReqIDLen {
		return
	}
	if a.actionQuotaReqs != nil {
		if pending, actionResponse := a.actionQuotaReqs.consume(machineID, response); actionResponse {
			if reason := validateAgentQuotaResponse(response, time.Now()); reason != "" {
				response = wire.AgentQuotaResponse{
					ReqID: response.ReqID, SessionID: pending.sessionID,
					MachineID: pending.key.machineID, Agent: pending.key.agent,
					Vendor: pending.key.vendor, Status: wire.AgentQuotaStatusUnavailable,
					ErrorCode: "malformed_response", Message: "额度响应格式异常，请稍后重试",
				}
			}
			pending.response <- response
			return
		}
	}
	pending, ok := a.agentQuotaReqs.consumeResponse(machineID, response)
	if !ok {
		a.log.Debug("relay: 丢弃未关联、身份不匹配、重复或过期的额度响应",
			zap.String("sourceMachine", machineID), zap.Int("reqIdLen", len(response.ReqID)))
		return
	}
	if reason := validateAgentQuotaResponse(response, a.agentQuotaReqs.now()); reason != "" {
		a.log.Debug("relay: 拒绝非法的 daemon 额度响应",
			zap.String("sourceMachine", machineID), zap.String("reason", reason))
		response = wire.AgentQuotaResponse{
			ReqID: response.ReqID, Status: wire.AgentQuotaStatusUnavailable,
			ErrorCode: "malformed_response", Message: "额度响应格式异常，请稍后重试",
		}
	}

	// pending 是请求时的权威快照；响应到达时再次核对 session 与 owner，挡住在途转移/删除竞态。
	session, sessionOK := a.sessions.Get(pending.sessionID)
	if !sessionOK || session.MachineID != pending.machineID ||
		strings.TrimSpace(session.Agent) != pending.agent {
		return
	}
	currentVendor := wire.VendorOf(strings.TrimSpace(session.Vendor))
	if currentVendor == "" {
		currentVendor = wire.VendorOf(strings.TrimSpace(session.Agent))
	}
	owner, owned, ownerErr := lookupMachineOwner(a.authn, pending.machineID)
	if ownerErr != nil {
		response = wire.AgentQuotaResponse{
			ReqID: response.ReqID, SessionID: pending.sessionID, MachineID: pending.machineID,
			Agent: pending.agent, Vendor: pending.vendor, Status: wire.AgentQuotaStatusUnavailable,
			ErrorCode: "auth_unavailable", Message: "机器归属校验暂不可用，请稍后重试",
		}
		if pending.reply != nil {
			pending.reply <- response
		} else {
			a.sendAgentQuotaToRequester(pending.origin, pending.owner, response)
		}
		return
	}
	if !owned || strings.TrimSpace(owner) != pending.owner || currentVendor != pending.vendor {
		return // 账户级数据无严格、稳定 owner/session 身份时 fail-close
	}
	if window, found := preferredAgentSayHiWindow(response); found && !sessionOnlyProviderQuota(pending.vendor, pending.agent) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := a.agentSayHi.ObserveWindow(ctx, pending.owner, AgentSayHiWindow{
			Vendor:        pending.vendor,
			ResetAt:       time.Unix(window.ResetsAt, 0).UTC(),
			WindowMinutes: window.WindowDurationMins,
			ObservedAt:    time.UnixMilli(response.FetchedAtMs).UTC(),
		})
		cancel()
		if err != nil {
			a.log.Warn("relay: 保存 provider Say Hi 调度窗口失败",
				zap.String("sourceMachine", pending.machineID),
				zap.String("vendor", pending.vendor), zap.Error(err))
		}
	}
	response.SessionID = pending.sessionID
	response.MachineID = pending.machineID
	response.Agent = pending.agent
	response.Vendor = pending.vendor
	if pending.reply != nil {
		pending.reply <- response
		return
	}
	a.sendAgentQuotaToRequester(pending.origin, pending.owner, response)
}

func (a *App) readSessionAgentQuota(ctx context.Context, owner, vendor string, s Session) wire.AgentQuotaResponse {
	unavailable := wire.AgentQuotaResponse{Status: wire.AgentQuotaStatusUnavailable, ErrorCode: "probe_failed"}
	request := wire.AgentQuotaRequest{
		ReqID: "session_quota_" + uuid.NewString(), SessionID: s.ID, MachineID: s.MachineID,
		Vendor: vendor, Agent: strings.TrimSpace(s.Agent),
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
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	select {
	case response := <-pending.reply:
		return response
	case <-waitCtx.Done():
		return unavailable
	}
}

// preferredAgentSayHiWindow 只接受已经通过 validateAgentQuotaResponse 的成功真值。
// 多窗口取最短可信周期，让 Kimi 等滚动窗口按真实 resetAt 每个周期独立调度；不限量、
// 缺失 reset/duration 的展示窗口不能被误当作调用计划。
func preferredAgentSayHiWindow(response wire.AgentQuotaResponse) (wire.AgentQuotaWindow, bool) {
	if response.Status != wire.AgentQuotaStatusOK || response.Stale || response.FetchedAtMs <= 0 {
		return wire.AgentQuotaWindow{}, false
	}
	var selected wire.AgentQuotaWindow
	for _, bucket := range response.Buckets {
		for _, window := range bucket.Windows {
			if window.Unlimited || window.ResetsAt <= 0 || window.WindowDurationMins <= 0 {
				continue
			}
			if selected.WindowDurationMins == 0 || window.WindowDurationMins < selected.WindowDurationMins ||
				(window.WindowDurationMins == selected.WindowDurationMins && window.ResetsAt < selected.ResetsAt) {
				selected = window
			}
		}
	}
	return selected, selected.WindowDurationMins > 0
}

// validateAgentQuotaResponse 只返回稳定原因码，不回传也不记录 daemon 的文本。
// 它在 pending 精确消费后运行：身份不匹配的帧不能借非法 payload 抢掉合法请求。
var (
	agentQuotaCurrency = regexp.MustCompile(`^[A-Z]{3}$`)
	agentQuotaAmount   = regexp.MustCompile(`^-?\d{1,15}(\.\d{1,8})?$`)
)

func validateAgentQuotaResponse(response wire.AgentQuotaResponse, now time.Time) string {
	if !response.Status.Valid() {
		return "invalid_status"
	}
	if !validAgentQuotaErrorCode(response.ErrorCode) {
		return "invalid_error_code"
	}
	if !validAgentQuotaText(response.Message, maxAgentQuotaMessageRunes, maxAgentQuotaMessageBytes) {
		return "invalid_message"
	}
	if len(response.Buckets) > maxAgentQuotaBuckets {
		return "too_many_buckets"
	}
	if len(response.Balances) > 4 {
		return "too_many_balances"
	}
	for _, balance := range response.Balances {
		if !agentQuotaCurrency.MatchString(balance.Currency) || !agentQuotaAmount.MatchString(balance.Amount) {
			return "invalid_balance"
		}
	}

	hasBuckets := len(response.Buckets) > 0
	hasReadings := hasBuckets || len(response.Balances) > 0
	if response.AccountFingerprint != "" && !validAgentAccountFingerprint(response.AccountFingerprint) {
		return "invalid_account_fingerprint"
	}
	if !validAgentQuotaText(response.AccountLabel, maxAgentQuotaLabelRunes, maxAgentQuotaLabelBytes) {
		return "invalid_account_label"
	}
	if response.AccountLabel != "" && response.AccountFingerprint == "" {
		return "orphan_account_label"
	}
	if !hasBuckets && (response.AccountFingerprint != "" || response.AccountLabel != "") {
		return "orphan_account_fingerprint"
	}
	if response.Status == wire.AgentQuotaStatusOK {
		if !hasReadings || response.Stale || response.ErrorCode != "" || response.Message != "" {
			return "invalid_ok_semantics"
		}
	} else {
		if response.ErrorCode == "" || response.Message == "" {
			return "missing_failure_detail"
		}
		if response.Status == wire.AgentQuotaStatusNotLoggedIn && (response.Stale || hasReadings || response.FetchedAtMs != 0) {
			return "invalid_logout_semantics"
		}
		if response.Stale != hasReadings {
			return "invalid_stale_semantics"
		}
	}

	if hasReadings {
		if response.FetchedAtMs <= 0 || !plausibleAgentQuotaFetchTime(response.FetchedAtMs, now) {
			return "invalid_fetched_at"
		}
	} else if response.FetchedAtMs != 0 {
		return "orphan_fetched_at"
	}

	for _, bucket := range response.Buckets {
		if !validAgentQuotaText(bucket.ID, maxAgentQuotaLabelRunes, maxAgentQuotaLabelBytes) ||
			!validAgentQuotaText(bucket.Name, maxAgentQuotaLabelRunes, maxAgentQuotaLabelBytes) {
			return "invalid_bucket_label"
		}
		if len(bucket.Windows) == 0 || len(bucket.Windows) > maxAgentQuotaWindowsPerBucket {
			return "invalid_window_count"
		}
		for _, window := range bucket.Windows {
			if !validAgentQuotaText(window.Source, maxAgentQuotaLabelRunes, maxAgentQuotaLabelBytes) {
				return "invalid_window_source"
			}
			if window.WindowDurationMins < 0 || window.WindowDurationMins > maxAgentQuotaWindowDurationMins {
				return "invalid_window_duration"
			}
			if math.IsNaN(window.UsedPercent) || math.IsInf(window.UsedPercent, 0) ||
				window.UsedPercent < 0 || window.UsedPercent > 100 ||
				(window.Unlimited && window.UsedPercent != 0) {
				return "invalid_used_percent"
			}
			if !plausibleAgentQuotaReset(response.FetchedAtMs, window) {
				return "invalid_reset_at"
			}
		}
	}

	encoded, err := json.Marshal(response)
	if err != nil || len(encoded) > maxAgentQuotaResponseBytes {
		return "response_too_large"
	}
	return ""
}

func validAgentAccountFingerprint(value string) bool {
	if len(value) != 67 || !strings.HasPrefix(value, "v1_") {
		return false
	}
	for _, c := range []byte(value[3:]) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validAgentQuotaText(value string, maxRunes, maxBytes int) bool {
	if len(value) > maxBytes || !utf8.ValidString(value) || strings.TrimSpace(value) != value ||
		utf8.RuneCountInString(value) > maxRunes {
		return false
	}
	for _, r := range value {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validAgentQuotaErrorCode(value string) bool {
	if len(value) > maxAgentQuotaErrorCodeBytes {
		return false
	}
	for _, c := range []byte(value) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func plausibleAgentQuotaFetchTime(fetchedAtMs int64, now time.Time) bool {
	if fetchedAtMs < minAgentQuotaUnixSeconds*1000 || fetchedAtMs > maxAgentQuotaUnixSeconds*1000 {
		return false
	}
	delta := time.UnixMilli(fetchedAtMs).Sub(now)
	return delta >= -agentQuotaClockSkew && delta <= agentQuotaClockSkew
}

func plausibleAgentQuotaReset(fetchedAtMs int64, window wire.AgentQuotaWindow) bool {
	if window.ResetsAt == 0 {
		return true
	}
	if window.ResetsAt < minAgentQuotaUnixSeconds || window.ResetsAt > maxAgentQuotaUnixSeconds || fetchedAtMs <= 0 {
		return false
	}
	duration := maxAgentQuotaWindowDurationMins
	if window.WindowDurationMins > 0 {
		duration = window.WindowDurationMins
	}
	resetAt := time.Unix(window.ResetsAt, 0)
	fetchedAt := time.UnixMilli(fetchedAtMs)
	return !resetAt.Before(fetchedAt.Add(-agentQuotaClockSkew)) &&
		!resetAt.After(fetchedAt.Add(time.Duration(duration)*time.Minute+agentQuotaClockSkew))
}

func (a *App) sendAgentQuotaToRequester(origin *wsConn, owner string, response wire.AgentQuotaResponse) {
	if origin == nil {
		a.sendAgentQuotaToOwner(owner, response) // 内部/旧单测调用无连接上下文时的兼容回落
		return
	}
	frame, err := wire.NewFrame(wire.TypeAgentQuotaResponse, response)
	if err != nil || len(frame.Payload) > maxAgentQuotaResponseBytes {
		return
	}
	// quota reply 是一笔请求自己的终态，绝不能 owner 广播：不同 tab 的 reqId/pending 空间彼此
	// 独立，广播会让同 reqId 的其它 tab 误收终态。连接若已断则诚实丢弃，不回退广播。
	a.hub.sendToWebConn(origin, frame)
}

func (a *App) sendAgentQuotaToOwner(owner string, response wire.AgentQuotaResponse) {
	frame, err := wire.NewFrame(wire.TypeAgentQuotaResponse, response)
	if err != nil || len(frame.Payload) > maxAgentQuotaResponseBytes {
		return
	}
	owner = strings.TrimSpace(owner)
	a.hub.BroadcastFiltered(frame, func(actor string) bool {
		return owner != "" && strings.TrimSpace(actor) == owner
	})
}
