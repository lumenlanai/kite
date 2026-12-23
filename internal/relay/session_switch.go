package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 对话中途换模型 / 思考深度的切换槽（C33，设计 D-INPUT v7）。
//
// 每个对话一个槽，同时最多一个非终态请求（Pending：queued / applying）；结束的请求转进 Last 保留到下一个请求开始。
// 状态机在这里，daemon 只回「这一次事务的结果」。网页（HTTP）与 MCP 两个入口都只经 requestSessionSwitch /
// cancelSessionSwitch，读到的是同一份槽、同一套权限。槽落在 session_events 的 payload 里（同 runtime_options，不加列）。

const (
	// switchSlotEvent 是槽快照的事件类型：只留最新一条，旧的由 PruneSwitchSlotSnapshots 压掉；PruneEvents 不碰它。
	switchSlotEvent wire.Type = "session.switch_slot"

	// switchApplyingTimeout 是 applying 的 relay 侧超时：daemon 事务上限 + 15 s 的帧往返余量。
	// 与 wire.SwitchTxMax 配对，外层必须大于里层 + 10 s（单测钉住）。
	switchApplyingTimeout = wire.SwitchTxMax + 15*time.Second
)

// 请求状态。
const (
	switchQueued      = "queued"
	switchApplying    = "applying"
	switchApplied     = "applied"
	switchPartial     = "partial"
	switchFailed      = "failed"
	switchUnconfirmed = "unconfirmed"
	switchCanceled    = "canceled"
)

// 写入前拒绝码（MCP 经 beforeToolEffect 返回，网页接口原样当错误码）。
const (
	errSwitchUnsupported     = "switch_unsupported"
	errSwitchModelNotListed  = "model_not_listed"
	errSwitchEffortNotListed = "effort_not_listed"
	errSwitchAckRequired     = "acknowledgement_required"
	errSwitchSessionEnded    = "session_ended"
	errSwitchMachineOffline  = "machine.offline"
	errSwitchInProgress      = "switch_in_progress"
	errSwitchNotCancelable   = "not_cancelable"
)

// switchValues 是模型与深度的一组取值；空 = 不变 / 未知。
type switchValues struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// switchNotes 是不算失败的附加提示。
type switchNotes struct {
	EffortSkipped      bool `json:"effortSkipped,omitempty"`
	ApprovalDowngraded bool `json:"approvalDowngraded,omitempty"`
	PersistedReverted  bool `json:"persistedReverted,omitempty"`
}

func (n switchNotes) any() bool {
	return n.EffortSkipped || n.ApprovalDowngraded || n.PersistedReverted
}

// switchRequest 是槽里存的一个请求（落库形态）。
type switchRequest struct {
	RequestID string       `json:"requestId"`
	State     string       `json:"state"`
	Target    switchValues `json:"target"`
	Before    switchValues `json:"before"`
	Reason    string       `json:"reason,omitempty"`
	Notes     *switchNotes `json:"notes,omitempty"`
	At        time.Time    `json:"at"`
	// Actor 是提这个请求的账号：排队的请求等到一轮结束才下发，那时要按它的工作区策略放行。
	Actor string `json:"actor,omitempty"`
	// ApplyingAt 是进入 applying 的时刻（超时从这里起算）。
	ApplyingAt time.Time `json:"applyingAt,omitempty"`
}

// switchSlot 是一个对话的切换槽。
type switchSlot struct {
	Pending *switchRequest `json:"pending,omitempty"`
	Last    *switchRequest `json:"last,omitempty"`
}

// switchSlotRecord 是槽快照事件的 payload。
type switchSlotRecord struct {
	SessionID string      `json:"sessionId"`
	Slot      *switchSlot `json:"slot"`
	// Permission 是换权限记录，与 Slot 并列；旧服务端忽略这个键。
	Permission *permissionRecord `json:"permission,omitempty"`
}

// switchView 是对外（网页 fleet 快照 / MCP 读回）的请求形状：不带 Actor 与内部时刻。
type switchView struct {
	RequestID string       `json:"requestId"`
	State     string       `json:"state"`
	Target    switchValues `json:"target"`
	Before    switchValues `json:"before,omitempty"`
	Reason    string       `json:"reason,omitempty"`
	Notes     *switchNotes `json:"notes,omitempty"`
	At        time.Time    `json:"at"`
}

// switchModelView 是会话视图里的 switchModel{available, blocked?}。
type switchModelView struct {
	// Available reports whether the session can switch using its ACP choices or verified vendor catalogue.
	Available bool `json:"available"`
	// Blocked：Available 但此刻不能点——machine_offline / session_ended；有未结束的请求时不给（界面看状态条）。
	Blocked string `json:"blocked,omitempty"`
}

func viewOfSwitch(r *switchRequest) *switchView {
	if r == nil {
		return nil
	}
	v := &switchView{RequestID: r.RequestID, State: r.State, Target: r.Target, Before: r.Before, Reason: r.Reason, At: r.At}
	if r.Notes != nil && r.Notes.any() {
		n := *r.Notes
		v.Notes = &n
	}
	return v
}

func copySwitchRequest(r *switchRequest) *switchRequest {
	if r == nil {
		return nil
	}
	c := *r
	if r.Notes != nil {
		n := *r.Notes
		c.Notes = &n
	}
	return &c
}

// switchManager 串行化槽的读改写，并持有 applying 的超时定时器与「被切换挡住的暂存出队」。
type switchManager struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
	// held 是一轮结束时因为切换槽还没到终态而先扣下的暂存操作，按到达顺序；槽到终态后依次放行（S5）。
	held map[string][]stagedq.Op
	now  func() time.Time
	// after 起定时器；测试里替换成不真等的版本。
	after func(d time.Duration, f func()) *time.Timer
	// beforeLock 只给测试用：requestSessionSwitch 做完拿锁前的读取、真正拿锁之前调一次，
	// 让用例把「读了旧快照 → 别的请求插进来 → 再拿锁」这个窗口钉死，而不靠碰运气。
	beforeLock func()
}

func newSwitchManager() *switchManager {
	return &switchManager{timers: map[string]*time.Timer{}, held: map[string][]stagedq.Op{}, now: time.Now,
		// poll-ok: daemon 回的切换结果帧是主信号；这里只是「应用中」超过上限仍无结果时收口成「没能确认」。
		after: func(d time.Duration, f func()) *time.Timer { return time.AfterFunc(d, f) }}
}

func (m *switchManager) stopTimerLocked(sid string) {
	if t := m.timers[sid]; t != nil {
		t.Stop()
		delete(m.timers, sid)
	}
}

// ── 存取 ──────────────────────────────────────────────────────────────

func decodeSwitchSlot(raw []byte, sessionID string) (*switchSlot, *permissionRecord) {
	if len(raw) == 0 {
		return nil, nil
	}
	var frame wire.Frame
	var rec switchSlotRecord
	if json.Unmarshal(raw, &frame) != nil || frame.Type != switchSlotEvent || frame.Decode(&rec) != nil || rec.SessionID != sessionID {
		return nil, nil
	}
	return rec.Slot, rec.Permission
}

func (s *SessionStore) persistSwitchSlot(sessionID string, slot *switchSlot, permission *permissionRecord) error {
	frame, err := wire.NewFrame(switchSlotEvent, switchSlotRecord{SessionID: sessionID, Slot: slot, Permission: permission})
	if err != nil {
		return err
	}
	event := StoredEvent{SessionID: sessionID, Seq: s.nextSeq(), Type: frame.Type, Frame: frame, At: s.now()}
	saved, err := s.repo.SaveEvent(event)
	if err != nil {
		return err
	}
	if !saved {
		return errActionRuntimeInvalid
	}
	if pruner, ok := s.repo.(interface{ PruneSwitchSlotSnapshots(string, int64) error }); ok {
		if err := pruner.PruneSwitchSlotSnapshots(sessionID, event.Seq); err != nil {
			s.log.Warn("session switch slot compaction failed", zap.String("session", sessionID), zap.Error(err))
		}
	}
	return nil
}

// PruneSwitchSlotSnapshots 只留最新一条槽快照；走现有的 (session_id,type,seq) 索引，不扫全表。
func (r *mysqlSessionRepo) PruneSwitchSlotSnapshots(sessionID string, keepSeq int64) error {
	for {
		ctx, cancel := r.queryCtx()
		result, err := r.pg.db.ExecContext(ctx, `DELETE FROM session_events
			WHERE session_id=? AND type='session.switch_slot' AND seq<? LIMIT ?`, sessionID, keepSeq, pruneBatchLimit)
		cancel()
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count < pruneBatchLimit {
			return nil
		}
	}
}

// SetSwitchSlot 把槽写穿并换进内存。调用方（switchManager）已串行化同一会话的读改写。
func (s *SessionStore) SetSwitchSlot(sessionID string, slot *switchSlot) error {
	lock := s.sessionWriteLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	held, ok := s.Get(sessionID)
	if !ok {
		return errors.New("not_found")
	}
	if err := s.persistSwitchSlot(sessionID, slot, held.PermissionRecord); err != nil {
		return err
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		current.SwitchSlot = slot
	}
	s.mu.Unlock()
	return nil
}

// ── 视图 ──────────────────────────────────────────────────────────────

func (a *App) usesSessionSwitchChoices(s Session) bool {
	vendor := wire.VendorOf(s.Vendor)
	if vendor == "" {
		vendor = wire.VendorOf(s.Agent)
	}
	return wire.ACPSwitchVerifiedVendor(vendor) && isACPSession(s) && s.Kind != wire.SessionKindShell &&
		!(isDSHVendor(s.Agent) && a.teamPolicy().TeamWorkspaceMachine(s.MachineID)) &&
		a.hub != nil && a.hub.DaemonSupportsACPSwitch(s.MachineID)
}

// switchCapability uses the session's reported choices for ACP and the machine catalogue for TUI.
func (a *App) switchCapability(ctx context.Context, s Session) bool {
	if a.usesSessionSwitchChoices(s) {
		return s.RuntimeOptions != nil && s.RuntimeOptions.Choices != nil &&
			(len(s.RuntimeOptions.Choices.Models) > 0 || len(s.RuntimeOptions.Choices.Efforts) > 0)
	}
	if dshACPSession(s) {
		return a.machineDeclaresDSHACP(s.MachineID) && a.hub.DaemonSupportsSwitchModel(s.MachineID) &&
			(a.teamPolicy().TeamWorkspaceMachine(s.MachineID) || len(a.reportedAgentModels(ctx, s.MachineID, s.Agent)) > 0)
	}
	if s.TUI && s.Kind != wire.SessionKindShell && (wire.VendorOf(s.Vendor) == "opencode" || wire.VendorOf(s.Agent) == "opencode") {
		// OpenCode 2.x 不走选择器：经插件桥换，只看 daemon 有没有声明 opencode.switch-model.v1。
		if len(a.reportedAgentModels(ctx, s.MachineID, s.Agent)) == 0 {
			return false
		}
		return a.hub != nil && a.hub.DaemonSupportsOpenCodeSwitch(s.MachineID)
	}
	if !s.TUI || s.Kind == wire.SessionKindShell || !wire.SwitchSupportedVendor(s.Vendor) && !wire.SwitchSupportedVendor(s.Agent) {
		return false
	}
	if len(a.reportedAgentModels(ctx, s.MachineID, s.Agent)) == 0 {
		return false
	}
	if a.hub != nil && a.hub.DaemonOnline(s.MachineID) && !a.hub.DaemonSupportsSwitchModel(s.MachineID) {
		return false
	}
	return true
}

// decorateSessionSwitch 把槽与能力现算成视图字段。
func (a *App) decorateSessionSwitch(s Session) Session {
	s.SwitchModel, s.PendingSwitch, s.LastSwitch = nil, nil, nil
	if dshACPSession(s) && s.RuntimeOptions != nil && s.RuntimeOptions.Choices != nil &&
		a.teamPolicy().TeamWorkspaceMachine(s.MachineID) {
		options := *s.RuntimeOptions
		options.Choices = nil
		s.RuntimeOptions = &options
	}
	if !acceptsDelivery(s) || s.Kind == wire.SessionKindShell {
		return s
	}
	// 视图路径只读已有的核实结果（机群快照在 daemon 读循环里同步组装，不能在这里等任何机器回话）。
	view := &switchModelView{Available: a.switchCapability(withReadinessCacheOnly(context.Background()), s)}
	if s.SwitchSlot != nil {
		s.PendingSwitch = viewOfSwitch(s.SwitchSlot.Pending)
		s.LastSwitch = viewOfSwitch(s.SwitchSlot.Last)
	}
	if view.Available && s.PendingSwitch == nil {
		switch {
		case s.EndedAt != nil:
			view.Blocked = "session_ended"
		case !s.Running || a.hub == nil || !a.hub.DaemonOnline(s.MachineID):
			view.Blocked = "machine_offline"
		}
	}
	s.SwitchModel = view
	return s
}

// ── 请求 ──────────────────────────────────────────────────────────────

type switchInput struct {
	Model, Effort string
	Acknowledged  bool
}

// switchRejection 是写入前就拒绝的结果：什么都没记。
type switchRejection struct{ code string }

func (e switchRejection) Error() string { return e.code }

func newSwitchRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "sw_" + hex.EncodeToString(b[:])
}

func teamSwitchModel(value string) string {
	var pair []string
	if json.Unmarshal([]byte(value), &pair) != nil {
		return value
	}
	if len(pair) != 2 || pair[1] == "" {
		return ""
	}
	if pair[0] == "deepseek-official" {
		return "deepseek/" + pair[1]
	}
	if route, ok := strings.CutPrefix(pair[0], "kite-"); ok && route != "" {
		return route + "/" + pair[1]
	}
	return ""
}

func currentSwitchValues(s Session) switchValues {
	if s.RuntimeOptions == nil {
		return switchValues{}
	}
	return switchValues{Model: s.RuntimeOptions.Model, Effort: s.RuntimeOptions.Effort}
}

// requestSessionSwitch 是网页与 MCP 唯一的提请入口。actor 是调用的账号。
// 返回受理后的请求视图与 merged（并进了排队中的那一个）。被拒回 switchRejection（写入前，什么都没记）。
func (a *App) requestSessionSwitch(ctx context.Context, actor, sessionID string, in switchInput) (*switchView, bool, error) {
	in.Model, in.Effort = strings.TrimSpace(in.Model), strings.TrimSpace(in.Effort)
	if in.Model == "" && in.Effort == "" || len(in.Effort) > 40 {
		return nil, false, switchRejection{"invalid_arguments"}
	}
	if _, code := a.guardTermInput(actor, sessionID); code != "" {
		return nil, false, switchRejection{code}
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok {
		return nil, false, switchRejection{"not_found"}
	}
	if in.Model != "" && !wire.DSRModelValueValid(s.Agent, in.Model) {
		return nil, false, switchRejection{"invalid_arguments"}
	}
	if isDSHVendor(s.Agent) && !a.machineDeclaresDSHACP(s.MachineID) {
		if a.hub == nil || !a.hub.DaemonOnline(s.MachineID) {
			return nil, false, switchRejection{errSwitchMachineOffline}
		}
		return nil, false, switchRejection{wire.DSHUpdateRequired}
	}
	if !a.switchCapability(ctx, s) {
		return nil, false, switchRejection{errSwitchUnsupported}
	}
	if s.EndedAt != nil {
		return nil, false, switchRejection{errSwitchSessionEnded}
	}
	if !s.Running || !a.hub.DaemonOnline(s.MachineID) {
		return nil, false, switchRejection{errSwitchMachineOffline}
	}
	if !a.hub.DaemonSupportsSwitchModel(s.MachineID) {
		return nil, false, switchRejection{errSwitchUnsupported}
	}
	teamWorkspace := a.teamPolicy().TeamWorkspaceMachine(s.MachineID) && isDSHVendor(s.Agent)
	before := currentSwitchValues(s)
	if teamWorkspace {
		target := in.Model
		if target == "" {
			target = before.Model
		}
		choice := teamSwitchModel(target)
		if choice == "" || a.teamPolicy().CheckTeamWorkspaceModel(ctx, s.MachineID, s.Agent, choice, "", "interactive") != nil {
			return nil, false, switchRejection{errSwitchModelNotListed}
		}
		if in.Effort != "" && a.teamPolicy().CheckTeamWorkspaceModel(ctx, s.MachineID, s.Agent, choice, in.Effort, "interactive") != nil {
			return nil, false, switchRejection{errSwitchEffortNotListed}
		}
		if in.Model != "" {
			route, id, _ := strings.Cut(choice, "/")
			provider := "kite-" + route
			if route == "deepseek" {
				provider = "deepseek-official"
			}
			pair, _ := json.Marshal([]string{provider, id})
			in.Model = string(pair)
		}
	} else if a.usesSessionSwitchChoices(s) {
		if s.RuntimeOptions == nil || s.RuntimeOptions.Choices == nil {
			return nil, false, switchRejection{errSwitchUnsupported}
		}
		choices := s.RuntimeOptions.Choices
		if in.Model != "" && !slices.ContainsFunc(choices.Models, func(choice wire.RuntimeChoice) bool { return choice.Value == in.Model }) {
			return nil, false, switchRejection{errSwitchModelNotListed}
		}
		if in.Model == "" && in.Effort != "" && !slices.ContainsFunc(choices.Efforts, func(choice wire.RuntimeChoice) bool { return choice.Value == in.Effort }) {
			return nil, false, switchRejection{errSwitchEffortNotListed}
		}
	} else {
		if in.Model != "" && !slices.Contains(a.reportedAgentModels(ctx, s.MachineID, s.Agent), in.Model) {
			return nil, false, switchRejection{errSwitchModelNotListed}
		}
		if in.Effort != "" {
			allowed := a.reportedAgentEfforts(ctx, s.MachineID, s.Agent)
			// DeepSeek 的深度按模型给：换到的（或不换时当前的）模型在表里，就以它自己的档位为准。
			target := in.Model
			if target == "" {
				target = before.Model
			}
			if list, perModel := a.dshEffortsForModel(ctx, s.MachineID, s.Agent, target); perModel {
				allowed = list
			}
			if !slices.Contains(allowed, in.Effort) {
				return nil, false, switchRejection{errSwitchEffortNotListed}
			}
		}
	}
	if in.Model != "" && in.Model != before.Model && !in.Acknowledged {
		return nil, false, switchRejection{errSwitchAckRequired}
	}
	policy, policyOK, policyErr := a.sessionWorkspacePolicy(actor, s)
	if policyErr != nil || !policyOK {
		a.log.Warn("relay: switch-model canonical workspace policy 不可用，fail-close",
			zap.String("machine", s.MachineID), zap.String("session", s.ID), zap.Error(policyErr))
		return nil, false, switchRejection{"execution_denied"}
	}

	m := a.switches
	if m.beforeLock != nil {
		m.beforeLock()
	}
	m.mu.Lock()
	// 评审必改 1：上面那份会话快照是拿锁之前读的，并发时槽可能已经变了（别的请求受理了、被撤销了、一轮结束了、对话结束了）。
	// 拿到锁之后重新读会话与槽，生命周期与确认要求按此刻的值再校验一遍，再往下写——否则旧的 queued 会把
	// 已撤销的请求复活、把 applying 覆盖掉、重复下发。
	fresh, ok := a.sessions.Get(sessionID)
	if !ok {
		m.mu.Unlock()
		return nil, false, switchRejection{"not_found"}
	}
	s = fresh
	switch {
	case a.permissionSwitchOf(sessionID) != nil: // 换权限（含密钥卡）占着位
		m.mu.Unlock()
		return nil, false, switchRejection{errSwitchInProgress}
	case s.EndedAt != nil:
		m.mu.Unlock()
		return nil, false, switchRejection{errSwitchSessionEnded}
	case !s.Running || !a.hub.DaemonOnline(s.MachineID):
		m.mu.Unlock()
		return nil, false, switchRejection{errSwitchMachineOffline}
	}
	before = currentSwitchValues(s)
	if in.Model != "" && in.Model != before.Model && !in.Acknowledged {
		m.mu.Unlock()
		return nil, false, switchRejection{errSwitchAckRequired}
	}
	slot := switchSlot{}
	if s.SwitchSlot != nil {
		slot = *s.SwitchSlot
	}
	now := m.now().UTC()
	var req *switchRequest
	merged := false
	switch {
	case slot.Pending != nil && slot.Pending.State == switchApplying:
		m.mu.Unlock()
		return nil, false, switchRejection{errSwitchInProgress}
	case slot.Pending != nil:
		// queued：合并成同一个请求（requestId 不变）。新请求自己换了模型，上面已经要过它自己的确认。
		req = copySwitchRequest(slot.Pending)
		if in.Model != "" {
			req.Target.Model = in.Model
		}
		if in.Effort != "" {
			req.Target.Effort = in.Effort
		}
		req.At, req.Actor = now, actor
		merged = true
	default:
		req = &switchRequest{RequestID: newSwitchRequestID(), State: switchQueued, Target: switchValues{Model: in.Model, Effort: in.Effort}, Before: before, At: now, Actor: actor}
	}
	busy := a.switchTurnBusy(ctx, s)
	if !busy {
		req.State, req.ApplyingAt = switchApplying, now
	}
	slot.Pending = req
	if err := a.sessions.SetSwitchSlot(sessionID, &slot); err != nil {
		m.mu.Unlock()
		a.log.Warn("relay: 切换槽写入失败", zap.String("session", sessionID), zap.Error(err))
		return nil, false, errors.New("persistence_unavailable")
	}
	var timerArmed bool
	if req.State == switchApplying {
		m.armTimerLocked(a, sessionID, req.RequestID)
		timerArmed = true
	}
	m.mu.Unlock()

	a.audit.Log(AuditEntry{Kind: AuditSessionSwitchModel, MachineID: s.MachineID, SessionID: sessionID, Actor: actor,
		Result: req.State, Detail: switchAuditDetail(req, merged)})
	a.afterSwitchChange(sessionID, req)
	if timerArmed {
		a.sendSwitchFrame(sessionID, s.MachineID, req, policy)
	}
	return viewOfSwitch(req), merged, nil
}

func switchAuditDetail(r *switchRequest, merged bool) string {
	d := "request=" + r.RequestID
	if r.Target.Model != "" {
		d += " model=" + r.Target.Model
	}
	if r.Target.Effort != "" {
		d += " effort=" + r.Target.Effort
	}
	if merged {
		d += " merged=1"
	}
	return d
}

// switchTurnBusy：智能体此刻在回答这一轮，或停在等人回答的选项 / 审批上。排队的请求等这一轮结束再下发。
func (a *App) switchTurnBusy(_ context.Context, s Session) bool {
	if s.Blocked {
		return true
	}
	if turnStartBlockedReason(s, false) == turnStartBlockedRunning {
		return true // 与排队条同一个判据：会话阶段在跑一轮
	}
	_, waiting := a.currentSessionMenu(s.ID)
	return waiting
}

// sendSwitchFrame 把 applying 的请求交给 daemon。发不出去（掉线竞态）：还没碰过那台电脑，可以确定没换上。
func (a *App) sendSwitchFrame(sessionID, machineID string, req *switchRequest, policy *wire.WorkspacePolicy) {
	f, err := wire.NewFrame(wire.TypeSessionSwitchModel, wire.SessionSwitchModel{
		SessionID: sessionID, RequestID: req.RequestID, Model: req.Target.Model, Effort: req.Target.Effort, WorkspacePolicy: policy,
	})
	if err == nil {
		err = a.hub.SendToDaemonChecked(machineID, f)
	}
	if err == nil {
		return
	}
	a.switchSettle(sessionID, req.RequestID, []string{switchApplying}, switchFailed, func(r *switchRequest) { r.Reason = err.Error() })
}

func (m *switchManager) armTimerLocked(a *App, sid, requestID string) {
	m.stopTimerLocked(sid)
	// poll-ok: 切换结果没有可订阅的事件能保证到来，超时只能自己叫醒
	m.timers[sid] = m.after(switchApplyingTimeout, func() { a.switchApplyTimeout(sid, requestID) })
}

// switchApplyTimeout：applying 超过 45 s 没有结果 → unconfirmed（S9）。
// 评审必改 5：收尾写库失败时不能就此撒手（定时器已经触发过，没人再叫醒它，槽会永远停在 applying、
// 新请求一律 switch_in_progress）——退避重试，直到写成功或槽里已经不是这个 applying 请求。
func (a *App) switchApplyTimeout(sid, requestID string) {
	a.switchApplyTimeoutAttempt(sid, requestID, 0)
}

const (
	switchSettleRetryBase = time.Second
	switchSettleRetryMax  = 30 * time.Second
)

func (a *App) switchApplyTimeoutAttempt(sid, requestID string, attempt int) {
	a.switchSettleAttempt(sid, requestID, switchApplying, switchUnconfirmed, nil, attempt)
}

// switchSettleAttempt 共用落库失败的退避；queued 重连收口与 applying 超时均不会因一次写失败失去唤醒。
func (a *App) switchSettleAttempt(sid, requestID, from, to string, mutate func(*switchRequest), attempt int) {
	_, err := a.switchTrySettle(sid, requestID, []string{from}, to, mutate)
	if err == nil {
		return
	}
	delay := switchSettleRetryMax
	if attempt < 5 {
		delay = switchSettleRetryBase << attempt
	}
	m := a.switches
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := a.sessions.Get(sid)
	if !ok || s.SwitchSlot == nil || s.SwitchSlot.Pending == nil || s.SwitchSlot.Pending.RequestID != requestID || s.SwitchSlot.Pending.State != from {
		return
	}
	// poll-ok: 写库失败没有可订阅的恢复信号，只能退避重试
	m.timers[sid] = m.after(delay, func() { a.switchSettleAttempt(sid, requestID, from, to, mutate, attempt+1) })
}

// cancelSessionSwitch 撤销 queued 的请求。已在 applying 或已结束的回 not_cancelable 与当前状态。
func (a *App) cancelSessionSwitch(actor, sessionID, requestID string) (*switchView, error) {
	if _, code := a.guardTermInput(actor, sessionID); code != "" {
		return nil, switchRejection{code}
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok {
		return nil, switchRejection{"not_found"}
	}
	if s.SwitchSlot == nil || s.SwitchSlot.Pending == nil && s.SwitchSlot.Last == nil {
		return nil, switchRejection{"not_found"}
	}
	if a.switchSettle(sessionID, requestID, []string{switchQueued}, switchCanceled, nil) {
		a.audit.Log(AuditEntry{Kind: AuditSessionSwitchModel, MachineID: s.MachineID, SessionID: sessionID, Actor: actor, Result: switchCanceled, Detail: "request=" + requestID})
		cur, _ := a.sessions.Get(sessionID)
		return viewOfSwitch(cur.SwitchSlot.Last), nil
	}
	cur, _ := a.sessions.Get(sessionID)
	if cur.SwitchSlot != nil {
		if p := cur.SwitchSlot.Pending; p != nil && p.RequestID == requestID {
			return viewOfSwitch(p), switchRejection{errSwitchNotCancelable}
		}
		if l := cur.SwitchSlot.Last; l != nil && l.RequestID == requestID {
			return viewOfSwitch(l), switchRejection{errSwitchNotCancelable}
		}
	}
	return nil, switchRejection{"not_found"}
}

// ── 状态迁移 ──────────────────────────────────────────────────────────

// switchSettle 把 Pending 里 requestID 对得上、状态在 from 里的请求迁到终态 to（进 Last）。
// 迁成功后：停定时器、推 fleet、发事件、放行被它挡住的暂存出队。返回是否真的迁了。
func (a *App) switchSettle(sid, requestID string, from []string, to string, mutate func(*switchRequest)) bool {
	ok, _ := a.switchTrySettle(sid, requestID, from, to, mutate)
	return ok
}

// switchTrySettle 同 switchSettle，另把写库错误交回：(false, nil) = 槽里对不上，不必再试；(false, err) = 对得上但没写成。
func (a *App) switchTrySettle(sid, requestID string, from []string, to string, mutate func(*switchRequest)) (bool, error) {
	m := a.switches
	m.mu.Lock()
	s, ok := a.sessions.Get(sid)
	if !ok || s.SwitchSlot == nil || s.SwitchSlot.Pending == nil {
		m.mu.Unlock()
		return false, nil
	}
	p := s.SwitchSlot.Pending
	if p.RequestID != requestID || !slices.Contains(from, p.State) {
		m.mu.Unlock()
		return false, nil
	}
	done := copySwitchRequest(p)
	done.State, done.At = to, m.now().UTC()
	if mutate != nil {
		mutate(done)
	}
	if err := a.sessions.SetSwitchSlot(sid, &switchSlot{Last: done}); err != nil {
		m.mu.Unlock()
		a.log.Warn("relay: 切换槽写入失败", zap.String("session", sid), zap.String("to", to), zap.Error(err))
		return false, err
	}
	m.stopTimerLocked(sid)
	m.mu.Unlock()
	a.afterSwitchChange(sid, done)
	a.releaseHeldStaged(sid)
	return true, nil
}

// afterSwitchChange：推 fleet、发 wait_events 的事件。
func (a *App) afterSwitchChange(sid string, r *switchRequest) {
	a.broadcastFleet()
	s, ok := a.sessions.Get(sid)
	if !ok {
		return
	}
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return
	}
	detail := map[string]any{"requestId": r.RequestID, "state": r.State, "target": r.Target}
	if r.Reason != "" {
		detail["reason"] = r.Reason
	}
	if r.Notes != nil && r.Notes.any() {
		detail["notes"] = r.Notes
	}
	a.emitLoopEvent(owner, sessiontools.EventSessionModelSwitch, &s, "", "", detail, "switch:"+r.RequestID+":"+r.State)
}

// handleSwitchResult 接 daemon 回的 session.switch-result。
func (a *App) handleSwitchResult(machineID string, f wire.Frame) {
	var res wire.SessionSwitchResult
	if f.Decode(&res) != nil || !wire.SwitchOutcomeValid(res.Outcome) {
		return
	}
	s, ok := a.daemonSessionForLateFrame(machineID, res.SessionID, f.Type)
	if !ok {
		return
	}
	if res.ApprovalDowngraded {
		a.switchRecordApprovalDowngrade(s.ID, res.RequestID)
	}
	notes := &switchNotes{ApprovalDowngraded: res.ApprovalDowngraded, PersistedReverted: res.PersistedReverted}
	set := func(r *switchRequest) {
		if notes.any() {
			r.Notes = notes
		}
	}
	from := []string{switchApplying}
	switch res.Outcome {
	case wire.SwitchOutcomeApplied:
		a.switchSettleOrLate(s, res.RequestID, from, switchApplied, set)
	case wire.SwitchOutcomePartial:
		notes.EffortSkipped = true
		a.switchSettleOrLate(s, res.RequestID, from, switchPartial, set)
	case wire.SwitchOutcomeNotApplied:
		reason := res.Reason
		if reason == "" {
			reason = wire.SwitchReasonNotApplied
		}
		a.switchSettleOrLate(s, res.RequestID, from, switchFailed, func(r *switchRequest) { r.Reason = reason; set(r) })
	case wire.SwitchOutcomeUnconfirmed:
		a.switchSettle(res.SessionID, res.RequestID, from, switchUnconfirmed, set)
	}
}

// switchSettleOrLate：结果帧对得上 applying 就按常规落；对不上但槽里同一个请求已经是 unconfirmed（超时先到、
// 结果帧后到），按这次结果原地改写——daemon 的话比「不知道」更确凿。
func (a *App) switchSettleOrLate(s Session, requestID string, from []string, to string, mutate func(*switchRequest)) {
	if a.switchSettle(s.ID, requestID, from, to, mutate) {
		return
	}
	a.switchRewriteUnconfirmed(s.ID, requestID, to, mutate)
}

// switchRewriteUnconfirmed 把 Last 里同一个 unconfirmed 的请求原地改成确凿的结果（requestId 不变，事件再发一次）。
func (a *App) switchRewriteUnconfirmed(sid, requestID, to string, mutate func(*switchRequest)) bool {
	return a.switchRewriteUnconfirmedIf(sid, requestID, to, mutate, nil)
}

// switchRewriteUnconfirmedIf 的 guard 在锁内、拿最新的会话再判一次（回显与槽各读一次快照会彼此错开）。
func (a *App) switchRewriteUnconfirmedIf(sid, requestID, to string, mutate func(*switchRequest), guard func(Session) bool) bool {
	m := a.switches
	m.mu.Lock()
	s, ok := a.sessions.Get(sid)
	if !ok || s.SwitchSlot == nil || s.SwitchSlot.Last == nil || s.SwitchSlot.Last.RequestID != requestID || s.SwitchSlot.Last.State != switchUnconfirmed ||
		guard != nil && !guard(s) {
		m.mu.Unlock()
		return false
	}
	last := copySwitchRequest(s.SwitchSlot.Last)
	last.State, last.At = to, m.now().UTC()
	if mutate != nil {
		mutate(last)
	}
	slot := *s.SwitchSlot
	slot.Last = last
	if err := a.sessions.SetSwitchSlot(sid, &slot); err != nil {
		m.mu.Unlock()
		a.log.Warn("relay: 切换槽写入失败", zap.String("session", sid), zap.Error(err))
		return false
	}
	m.mu.Unlock()
	a.afterSwitchChange(sid, last)
	return true
}

// switchOnUserSwitchSnapshot：迟到的 user_switch 回显。槽里最近一次是 unconfirmed，而快照里的取值与目标一致
// （目标里没写的那一项不比）→ applied，原地改写。其余回显不改槽：标签本来就只读快照。
func (a *App) switchOnUserSwitchSnapshot(sid string) {
	s, ok := a.sessions.Get(sid)
	if !ok {
		return
	}
	// 先在外面粗判一次免得白抢锁，真正落笔前在锁内按最新的会话再判。
	if !switchTargetReached(s) {
		return
	}
	a.switchRewriteUnconfirmedIf(sid, s.SwitchSlot.Last.RequestID, switchApplied, nil, switchTargetReached)
}

// switchTargetReached：槽里最近一次是 unconfirmed，而快照里的取值已经等于它的目标（目标里没写的那一项不比）。
func switchTargetReached(s Session) bool {
	if s.SwitchSlot == nil || s.SwitchSlot.Last == nil || s.SwitchSlot.Last.State != switchUnconfirmed || s.RuntimeOptions == nil {
		return false
	}
	t, cur := s.SwitchSlot.Last.Target, s.RuntimeOptions
	return (t.Model == "" || cur.Model == t.Model) && (t.Effort == "" || cur.Effort == t.Effort)
}

// ── 一轮结束 / 掉线 / 结束 / 启动 ─────────────────────────────────────

// switchOnTurnEnd 在暂存出队之前先看切换槽（S5）。一轮结束（含中断）时：排队的请求进 applying 并下发；
// 此时暂存的这次出队操作被扣下，等槽到终态再放。返回 true = 操作被扣下，调用方不要再执行它。
func (a *App) switchOnTurnEnd(sid string, op stagedq.Op) bool {
	if op.Kind != stagedq.OpTurnEnded && op.Kind != stagedq.OpTurnInterrupt {
		// 其余操作：已有被扣下的就排在它们后面，保持先后。
		return a.holdIfPending(sid, op)
	}
	m := a.switches
	m.mu.Lock()
	s, ok := a.sessions.Get(sid)
	if !ok || s.SwitchSlot == nil || s.SwitchSlot.Pending == nil {
		held := len(m.held[sid]) > 0
		if held {
			m.held[sid] = append(m.held[sid], op)
		}
		m.mu.Unlock()
		return held
	}
	p := s.SwitchSlot.Pending
	if p.State == switchApplying {
		m.held[sid] = append(m.held[sid], op)
		m.mu.Unlock()
		return true
	}
	// queued → applying
	next := copySwitchRequest(p)
	now := m.now().UTC()
	next.State, next.ApplyingAt, next.At = switchApplying, now, now
	if err := a.sessions.SetSwitchSlot(sid, &switchSlot{Pending: next, Last: s.SwitchSlot.Last}); err != nil {
		m.mu.Unlock()
		a.log.Warn("relay: 切换槽写入失败", zap.String("session", sid), zap.Error(err))
		return false
	}
	m.held[sid] = append(m.held[sid], op)
	m.armTimerLocked(a, sid, next.RequestID)
	m.mu.Unlock()
	a.audit.Log(AuditEntry{Kind: AuditSessionSwitchModel, MachineID: s.MachineID, SessionID: sid, Actor: next.Actor, Result: switchApplying, Detail: "request=" + next.RequestID + " turn_end=1"})
	a.afterSwitchChange(sid, next)
	policy, policyOK, err := a.sessionWorkspacePolicy(next.Actor, s)
	if err != nil || !policyOK {
		a.switchSettle(sid, next.RequestID, []string{switchApplying}, switchFailed, func(r *switchRequest) { r.Reason = wire.SwitchReasonNotApplied })
		return true
	}
	a.sendSwitchFrame(sid, s.MachineID, next, policy)
	return true
}

func (a *App) holdIfPending(sid string, op stagedq.Op) bool {
	m := a.switches
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.held[sid]) == 0 {
		return false
	}
	m.held[sid] = append(m.held[sid], op)
	return true
}

// releaseHeldStaged：槽到终态了，把被扣下的暂存操作按到达顺序放行。
func (a *App) releaseHeldStaged(sid string) {
	m := a.switches
	m.mu.Lock()
	ops := m.held[sid]
	delete(m.held, sid)
	m.mu.Unlock()
	if len(ops) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, op := range ops {
		_, _ = a.stagedDo(ctx, sid, op, nil)
	}
}

// switchMachineOffline：一台电脑掉线。排队的 → failed(machine_offline)（还没碰过那台电脑，可以确定没换）；
// applying 的 → unconfirmed（碰过了，不知道换没换上）。
func (a *App) switchMachineOffline(machineID string) {
	for _, s := range a.sessions.List() {
		if s.MachineID != machineID || s.SwitchSlot == nil || s.SwitchSlot.Pending == nil {
			continue
		}
		p := s.SwitchSlot.Pending
		switch p.State {
		case switchQueued:
			a.switchSettle(s.ID, p.RequestID, []string{switchQueued}, switchFailed, func(r *switchRequest) { r.Reason = wire.SwitchReasonMachineOffline })
		case switchApplying:
			a.switchSettle(s.ID, p.RequestID, []string{switchApplying}, switchUnconfirmed, nil)
		}
	}
}

// switchMachineReconnected：一台电脑（重新）接入。排队的请求是在上一次连接里记的，它在等的「这一轮结束」信号可能在
// 断线 / relay 重启期间丢了——不知道这一轮是不是早就结束了，留着就会一直显示「这一轮结束后换」而没人再来下发。
// 还没碰过那台电脑，可以确定没换：如实收成 failed(machine_offline)，用户可以再提请一次。
func (a *App) switchMachineReconnected(machineID string) {
	for _, s := range a.sessions.List() {
		if s.MachineID != machineID || s.SwitchSlot == nil || s.SwitchSlot.Pending == nil || s.SwitchSlot.Pending.State != switchQueued {
			continue
		}
		a.switchSettleAttempt(s.ID, s.SwitchSlot.Pending.RequestID, switchQueued, switchFailed, func(r *switchRequest) { r.Reason = wire.SwitchReasonMachineOffline }, 0)
	}
}

// switchSessionEnded：对话结束。排队的 → failed(session_ended)；applying 的 → unconfirmed。
func (a *App) switchSessionEnded(sid string) {
	s, ok := a.sessions.Get(sid)
	if !ok || s.SwitchSlot == nil || s.SwitchSlot.Pending == nil {
		return
	}
	p := s.SwitchSlot.Pending
	switch p.State {
	case switchQueued:
		a.switchSettle(sid, p.RequestID, []string{switchQueued}, switchFailed, func(r *switchRequest) { r.Reason = wire.SwitchReasonSessionEnded })
	case switchApplying:
		a.switchSettle(sid, p.RequestID, []string{switchApplying}, switchUnconfirmed, nil)
	}
}

// switchSessionRemoved：对话被移除，清定时器与扣下的出队。
func (a *App) switchSessionRemoved(sid string) {
	m := a.switches
	m.mu.Lock()
	m.stopTimerLocked(sid)
	delete(m.held, sid)
	m.mu.Unlock()
}

// startSwitchSlots 在 relay 启动、会话回填之后扫一遍槽：applying → unconfirmed（碰过那台电脑，不知道换没换上）；
// queued 保留在槽里（那台电脑还没被碰过）；但它等的「这一轮结束」信号可能在 relay 离线期间丢了，
// 所以那台电脑重新接入时（switchMachineReconnected）还没下发的 queued 会如实收成 failed(machine_offline)。
func (a *App) startSwitchSlots() {
	for _, s := range a.sessions.List() {
		if s.SwitchSlot != nil && s.SwitchSlot.Pending != nil && s.SwitchSlot.Pending.State == switchApplying {
			a.switchSettle(s.ID, s.SwitchSlot.Pending.RequestID, []string{switchApplying}, switchUnconfirmed, nil)
		}
	}
}

// 草稿归还时底栏才落定也可补提示；只合并同一个已结束请求的事实，不改变终态或覆盖其余提示。
func (a *App) switchRecordApprovalDowngrade(sid, requestID string) {
	m := a.switches
	m.mu.Lock()
	s, ok := a.sessions.Get(sid)
	if !ok || s.SwitchSlot == nil || s.SwitchSlot.Last == nil || s.SwitchSlot.Last.RequestID != requestID {
		m.mu.Unlock()
		return
	}
	last := copySwitchRequest(s.SwitchSlot.Last)
	if last.Notes == nil {
		last.Notes = &switchNotes{}
	}
	if last.Notes.ApprovalDowngraded {
		m.mu.Unlock()
		return
	}
	last.Notes.ApprovalDowngraded = true
	slot := *s.SwitchSlot
	slot.Last = last
	if err := a.sessions.SetSwitchSlot(sid, &slot); err != nil {
		m.mu.Unlock()
		a.log.Warn("relay: 切换降级提示写入失败", zap.String("session", sid), zap.Error(err))
		return
	}
	m.mu.Unlock()
	a.afterSwitchChange(sid, last)
}
