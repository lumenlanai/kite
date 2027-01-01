package daemon

import (
	"context"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

// 用户可见文案：只说「接没接上」与后果，不出现 MCP / 插件 / 服务等词。
const (
	opencodeToolsNotAttachedCode    = "tools_not_attached"
	opencodeToolsNotAttachedMessage = "云鸢的工具没有接上，这个会话里暂时用不了云鸢提供的能力。"
)

// adoptNativeSessionID 把 OpenCode 2.x 插件交回的根会话 id 记成这个云鸢会话的 resumeKey。
// 返回值表示这条记录是否改动了状态。
func (p *ProcSupervisor) adoptNativeSessionID(sessionID, vendor, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || p.state == nil {
		return false
	}
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	alive := p.sessions[sessionID] != nil
	p.mu.Unlock()
	if !ok || !alive || meta.kind == wire.SessionKindShell || wire.VendorOf(meta.vendor) != wire.VendorOf(vendor) {
		return false
	}
	if rec, found := p.state.get(sessionID); found && rec.ResumeKey == id {
		return false
	}
	p.persistNativeSessionID(sessionID, meta.vendor, id)
	return true
}

// noteInjectedMCPState 记下插件读回的注入 server 状态；云鸢自己的桥该有却没连上，就如实告诉用户。
// 只有 daemon 确实装了桥（kiteToolsInjected）才会提醒：没装的会话本来就没有这项能力，不算故障。
func (p *ProcSupervisor) noteInjectedMCPState(sessionID, vendor string, states map[string]string) bool {
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	if !ok || p.sessions[sessionID] == nil || meta.kind == wire.SessionKindShell ||
		wire.VendorOf(meta.vendor) != wire.VendorOf(vendor) {
		p.mu.Unlock()
		return false
	}
	meta.mcpState = states
	p.sessMeta[sessionID] = meta
	injected := meta.kiteToolsInjected
	p.mu.Unlock()

	kiteState := states[mcpServerName]
	if kiteState == "" {
		kiteState = states[legacyMCPServerName]
	}
	names := make([]string, 0, len(states))
	for name := range states {
		names = append(names, name)
	}
	sort.Strings(names)
	if p.log != nil {
		p.log.Info("OpenCode 注入的 MCP 读回", zap.String("session", sessionID),
			zap.String("kite", kiteState), zap.Strings("servers", names))
	}
	if injected && kiteState != "connected" {
		p.emitSessionError(sessionID, opencodeToolsNotAttachedCode, opencodeToolsNotAttachedMessage, "")
	}
	// 把插件读回的事实交给 relay / MCP（Kite 桥接上没有只对「装了桥」的会话有结论）。
	var attached *bool
	if injected {
		value := kiteState == "connected"
		attached = &value
	}
	p.emitSessionMCPState(sessionID, attached, states)
	return true
}

// emitSessionMCPState 把工具面读回（或「限期内没读回」）交给 relay / MCP。nil 的 toolsAttached =
// 这一家没装桥，没有「接没接上」这回事。
func (p *ProcSupervisor) emitSessionMCPState(sessionID string, attached *bool, states map[string]string) {
	if frame, err := wire.NewFrame(wire.TypeSessionMCPState, wire.SessionMCPState{
		SessionID: sessionID, ToolsAttached: attached, MCP: states,
	}); err == nil {
		p.emit(frame)
	}
}

// noteOpencodeEffortState 记下 OpenCode 2.x 插件对启动深度的确认，并把实际生效的档位并进
// 会话运行快照（source=opencode_readback），再单独回一帧给 relay / MCP。
//
// 状态语义只讲事实：requested = 已请求、还没拿到插件回执；confirmed = 实际档位等于所选；
// rejected = 这个模型没有这一档（或实际档位与所选不同）。rejected 也会把实际档位如实带上。
func (p *ProcSupervisor) noteOpencodeEffortState(sessionID, vendor string, record tuiCompletionRecord) bool {
	state := strings.TrimSpace(record.EffortState)
	if state != effortStateRequested && state != effortStateConfirmed && state != effortStateRejected {
		return false
	}
	p.opencodeEffortMu.Lock()
	nativeID := strings.TrimSpace(record.NativeSessionID)
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	if !ok || p.sessions[sessionID] == nil || meta.kind == wire.SessionKindShell || wire.VendorOf(meta.vendor) != "opencode" || wire.VendorOf(meta.vendor) != wire.VendorOf(vendor) ||
		nativeID == "" || strings.TrimSpace(meta.archiveID) != nativeID {
		p.mu.Unlock()
		p.opencodeEffortMu.Unlock()
		return false
	}
	meta.effortState, meta.effortStateSource = state, opencodeEffortSourcePlugin
	if state != effortStateRequested {
		meta.effortEffective = strings.TrimSpace(record.EffortEffective)
	}
	effective := meta.effortEffective
	requested := strings.TrimSpace(record.EffortRequested)
	p.sessMeta[sessionID] = meta
	p.mu.Unlock()

	var frames []wire.Frame
	if state != effortStateRequested {
		// Actual snapshot calculation stays ordered; publishing must not hold either mutex.
		if options := p.readbackOpencodeEffort(sessionID, effective, time.Now().UTC()); options != nil {
			if f, err := wire.NewFrame(wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: sessionID, Options: p.runtimeOptionsOut(vendor, *options)}); err == nil {
				frames = append(frames, f)
			}
		}
	}
	if f, err := wire.NewFrame(wire.TypeSessionEffortState, wire.SessionEffortState{
		SessionID: sessionID, Requested: requested, Effective: effective, State: state,
	}); err == nil {
		frames = append(frames, f)
	}
	drain := p.queueOpencodeEffortFramesLocked(sessionID, frames)
	p.opencodeEffortMu.Unlock()
	if p.log != nil {
		p.log.Info("OpenCode 深度读回", zap.String("session", sessionID),
			zap.String("state", state), zap.String("requested", requested), zap.String("effective", effective))
	}
	p.drainOpencodeEffortFrames(sessionID, drain)
	return true
}

// sessionToolsAttached 从已读回的 MCP 状态给出「云鸢工具接没接上」；没装桥或还没读回时 nil。
func sessionToolsAttached(meta sessionMeta) *bool {
	if meta.kiteToolsState != nil {
		value := *meta.kiteToolsState
		return &value
	}
	if !meta.kiteToolsInjected || meta.mcpState == nil {
		return nil
	}
	value := meta.mcpState[mcpServerName] == "connected"
	if !value {
		value = meta.mcpState[legacyMCPServerName] == "connected"
	}
	return &value
}

func cloneMCPState(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// noteKiteToolsAttached 记下云鸢工具连接状态的变化。已列出工具的身份忽略迟到的「没接上」判断。
// session.mcp_state 上报的是发送时的当前值，可以重复发。
func (p *ProcSupervisor) noteKiteToolsAttached(sessionID string, ident *mcpIdentity, attached bool) {
	if ident == nil {
		return
	}
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	if !ok || meta.mcpIdentity != ident || (!attached && ident.toolsListedAt.Load() != 0) ||
		(meta.kiteToolsState != nil && *meta.kiteToolsState == attached) {
		p.mu.Unlock()
		return
	}
	meta.kiteToolsState = &attached
	p.sessMeta[sessionID] = meta
	report := kiteToolsReport{session: p.sessions[sessionID], identity: ident}
	p.mu.Unlock()
	p.reportKiteToolsState(sessionID, report)
}

type kiteToolsReport struct {
	session  adapter.Session
	identity *mcpIdentity
}

// Only one sender per session reads and emits at a time. A concurrent request
// leaves a pending report so the sender reads the latest value again after emitting.
func (p *ProcSupervisor) reportKiteToolsState(sessionID string, report kiteToolsReport) {
	p.mu.Lock()
	attached := p.kiteToolsStateForReportLocked(sessionID, report)
	if attached == nil {
		p.mu.Unlock()
		return
	}
	if _, sending := p.pendingKiteToolsReports[sessionID]; sending {
		p.pendingKiteToolsReports[sessionID] = report
		p.mu.Unlock()
		return
	}
	if p.pendingKiteToolsReports == nil {
		p.pendingKiteToolsReports = make(map[string]kiteToolsReport)
	}
	for attached != nil {
		p.pendingKiteToolsReports[sessionID] = kiteToolsReport{}
		p.mu.Unlock()
		p.emitSessionMCPState(sessionID, attached, nil)
		p.mu.Lock()
		attached = p.kiteToolsStateForReportLocked(sessionID, p.pendingKiteToolsReports[sessionID])
	}
	delete(p.pendingKiteToolsReports, sessionID)
	p.mu.Unlock()
}

func (p *ProcSupervisor) kiteToolsStateForReportLocked(sessionID string, report kiteToolsReport) *bool {
	meta := p.sessMeta[sessionID]
	if report.session == nil || report.session != p.sessions[sessionID] || report.identity != meta.mcpIdentity {
		return nil
	}
	if ended, ok := report.session.(runtimeEndedProbe); ok && ended.runtimeEnded() {
		return nil
	}
	return meta.kiteToolsState
}

// resendKiteToolsStates covers changes between the hello snapshot and the ordinary send queue becoming available.
func (p *ProcSupervisor) resendKiteToolsStates() {
	p.mu.Lock()
	reports := make(map[string]kiteToolsReport)
	for id, session := range p.sessions {
		meta := p.sessMeta[id]
		if meta.kiteToolsState != nil {
			reports[id] = kiteToolsReport{session: session, identity: meta.mcpIdentity}
		}
	}
	p.mu.Unlock()

	for id, report := range reports {
		p.reportKiteToolsState(id, report)
	}
}

// liveSessionStates 重报存活会话的插件读回事实：relay 重启后内存态丢失时靠 hello 收敛。
func (p *ProcSupervisor) liveSessionStates() []wire.SessionLiveState {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]wire.SessionLiveState, 0, len(p.sessMeta))
	for id, meta := range p.sessMeta {
		if p.sessions[id] == nil {
			continue
		}
		state := wire.SessionLiveState{
			SessionID:        id,
			SyncState:        meta.syncState,
			SyncObservedAtMs: meta.syncObservedAtMs,
			EffortState:      meta.effortState,
			ToolsAttached:    sessionToolsAttached(meta),
			MCPState:         cloneMCPState(meta.mcpState),
		}
		// 服务端不持久化这三项，重启后靠这里补回；取值与 session.started 同一来源。
		if meta.kind != wire.SessionKindShell {
			eligible := meta.mcpIdentity.isSecretEligible()
			state.SecretEligible = &eligible
			state.SecretReason = meta.mcpIdentity.SecretIneligibleReason()
			state.PermissionMode = string(meta.permissionMode)
		}
		if ps, ok := p.sessions[id].(*ptySession); ok && !ps.runtimeEnded() {
			state.LastCommand = ps.lastCommand.Load()
		}
		for _, shape := range meta.convShapes {
			state.ConvShapes = append(state.ConvShapes, shape)
		}
		sort.Slice(state.ConvShapes, func(i, j int) bool {
			a, b := state.ConvShapes[i], state.ConvShapes[j]
			if a.RecordType == b.RecordType {
				return a.Field < b.Field
			}
			return a.RecordType < b.RecordType
		})
		if state.SyncState == "" && state.EffortState == "" && state.ToolsAttached == nil && len(state.MCPState) == 0 && len(state.ConvShapes) == 0 && state.LastCommand == nil &&
			state.SecretEligible == nil && state.SecretReason == "" && state.PermissionMode == "" {
			continue
		}
		out = append(out, state)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// opencodeMCPReadbackDeadline 是 2.x 会话装了桥之后，等插件把 MCP 读回交上来的最长时间。
// 插件根本没加载（目录形态不对、被配置覆盖……）时，读回永远不会来——没有这一条，那种故障是静默的。
const opencodeReadbackTimeout = 30 * time.Second

const (
	opencodeEffortSourcePlugin   = "opencode_plugin"
	opencodeEffortSourceDeadline = "daemon_timeout"
)

var opencodeMCPReadbackDeadline = opencodeReadbackTimeout

// armOpencodeMCPReadbackDeadline 在 2.x 会话装了桥之后起一个一次性看门狗：到点仍没收到读回
// （mcpState 还是空）且会话还活着，就按「工具没接上」报，文案沿用既有那一句。
func (p *ProcSupervisor) armOpencodeMCPReadbackDeadline(sessionID string) {
	// poll-ok: 插件的 mcp 信号（noteInjectedMCPState）是主信号；这里只是「迟迟收不到读回」的兜底期限，不轮询。
	time.AfterFunc(opencodeMCPReadbackDeadline, func() {
		p.mu.Lock()
		meta, ok := p.sessMeta[sessionID]
		alive := p.sessions[sessionID] != nil
		silent := ok && meta.mcpState == nil && meta.kiteToolsInjected
		p.mu.Unlock()
		if !alive || !silent {
			return
		}
		if p.log != nil {
			p.log.Warn("OpenCode 装了云鸢的桥，但限期内没收到插件的 MCP 读回，按工具没接上处理",
				zap.String("session", sessionID), zap.Duration("deadline", opencodeMCPReadbackDeadline))
		}
		attached := false
		p.emitSessionMCPState(sessionID, &attached, nil)
		p.emitSessionError(sessionID, opencodeToolsNotAttachedCode, opencodeToolsNotAttachedMessage, "")
	})
}

// sweepTempLeftovers 回收上次异常退出留在临时目录里的云鸢文件（规则见 tmp_recycle_unix.go）。
// 只记删除条数；删不掉的静默跳过，下一轮再来，不阻断 daemon。
func (l *RelayLink) sweepTempLeftovers() {
	if n := sweepKiteTempDirs(kiteTempBases(), mcpStaleConfigAge, time.Now()); n > 0 {
		l.log.Info("清掉了上次异常退出留下的临时文件", zap.Int("entries", n))
	}
}

func (l *RelayLink) sweepTempLeftoversEvery(ctx context.Context) {
	ticker := time.NewTicker(tmpRecycleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.sweepTempLeftovers()
		}
	}
}

// readbackOpencodeEffort accepts actual plugin evidence even for a resumed process.
// Only its caller's root OpenCode session readback may clear the effort snapshot.
func (p *ProcSupervisor) readbackOpencodeEffort(sessionID, effort string, at time.Time) *wire.RuntimeOptions {
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	state := p.runtimeOptions[sessionID]
	if state == nil || at.IsZero() {
		return nil
	}
	if !wire.ConcreteEffortValue(effort) {
		effort = ""
	}
	options := state.options
	if options.Source == "opencode_readback" && options.Effort == effort {
		return nil
	}
	options.Effort, options.Source, options.At = effort, "opencode_readback", at
	state.options, state.initialChecked = options, true
	return &options
}

// poll-ok: OpenCode effort 插件回执是主信号；首个 prompt 后回执缺失才触发兜底，不轮询。
var opencodeEffortReadbackAfter = func(f func()) { time.AfterFunc(opencodeReadbackTimeout, f) }

// 只接受当前进程的首个成功提交输入，或该根会话 prompt hook 的 armed 信号；先到者挂期限。
func (p *ProcSupervisor) armOpencodeEffortReadbackDeadline(sessionID string, expected adapter.Session) {
	p.opencodeEffortMu.Lock()
	p.mu.Lock()
	meta := p.sessMeta[sessionID]
	process := p.sessions[sessionID]
	requested := expected != nil && process == expected && meta.ocStandalone && wire.VendorOf(meta.vendor) == "opencode" &&
		meta.effortState == effortStateRequested && !meta.effortDeadlineArmed
	if requested {
		meta.effortDeadlineArmed = true
		p.sessMeta[sessionID] = meta
	}
	p.mu.Unlock()
	p.opencodeEffortMu.Unlock()
	if !requested {
		return
	}
	opencodeEffortReadbackAfter(func() {
		p.opencodeEffortMu.Lock()
		p.mu.Lock()
		meta, ok := p.sessMeta[sessionID]
		if !ok || p.sessions[sessionID] != process || meta.effortState != effortStateRequested {
			p.mu.Unlock()
			p.opencodeEffortMu.Unlock()
			return
		}
		meta.effortState, meta.effortEffective, meta.effortStateSource = effortStateRejected, "", opencodeEffortSourceDeadline
		p.sessMeta[sessionID] = meta
		p.mu.Unlock()
		var frames []wire.Frame
		if f, err := wire.NewFrame(wire.TypeSessionEffortState, wire.SessionEffortState{
			SessionID: sessionID, Requested: meta.effort, State: effortStateRejected,
		}); err == nil {
			frames = append(frames, f)
		}
		drain := p.queueOpencodeEffortFramesLocked(sessionID, frames)
		p.opencodeEffortMu.Unlock()
		p.drainOpencodeEffortFrames(sessionID, drain)
	})
}

func (p *ProcSupervisor) noteOpencodeEffortArmed(sessionID, vendor string, record tuiCompletionRecord) bool {
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	process := p.sessions[sessionID]
	root := ok && process != nil && meta.kind != wire.SessionKindShell && wire.VendorOf(vendor) == "opencode" &&
		wire.VendorOf(meta.vendor) == "opencode" && record.NativeSessionID != "" && meta.archiveID == record.NativeSessionID
	p.mu.Unlock()
	if !root {
		return false
	}
	p.armOpencodeEffortReadbackDeadline(sessionID, process)
	return true
}

// Every session has one drain. State and frame order are computed under opencodeEffortMu;
// the emitter runs with no state mutex held, so one blocked outbox cannot stall other sessions.
type opencodeEffortEmission struct{ frames []wire.Frame }

func (p *ProcSupervisor) queueOpencodeEffortFramesLocked(sessionID string, frames []wire.Frame) *opencodeEffortEmission {
	if len(frames) == 0 {
		return nil
	}
	if p.opencodeEffortEmits == nil {
		p.opencodeEffortEmits = make(map[string]*opencodeEffortEmission)
	}
	if q := p.opencodeEffortEmits[sessionID]; q != nil {
		q.frames = append(q.frames, frames...)
		return nil
	}
	q := &opencodeEffortEmission{frames: frames}
	p.opencodeEffortEmits[sessionID] = q
	return q
}

func (p *ProcSupervisor) drainOpencodeEffortFrames(sessionID string, q *opencodeEffortEmission) {
	if q == nil {
		return
	}
	for {
		p.opencodeEffortMu.Lock()
		if len(q.frames) == 0 {
			delete(p.opencodeEffortEmits, sessionID)
			p.opencodeEffortMu.Unlock()
			return
		}
		f := q.frames[0]
		q.frames[0] = wire.Frame{}
		q.frames = q.frames[1:]
		p.opencodeEffortMu.Unlock()
		if p.emit != nil {
			p.emit(f)
		}
	}
}
