package relay

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// 对话中换权限：记录、谁能换、提请与取消、对外接口。
//
// 记录和换模型的槽并列存在同一条 session.switch_slot 快照里，但互不相干。内存里另有一处占位
// （session_permission_switch.go），与密钥卡换档共用。

// permissionModeDefault 是「默认」档在请求与记录里的写法。
const permissionModeDefault wire.PermissionMode = "default"

const (
	permissionAckInterrupt  = "interrupt"
	permissionAckBackground = "background"
	permissionAckQueued     = "queued"
)

// permissionRecord 是一个对话换权限的落库记录。值按不可变处理：改它一律换一份新的。
type permissionRecord struct {
	Pending *permissionRequest `json:"pending,omitempty"`
	Last    *permissionRequest `json:"last,omitempty"`
	// Approved 是换成过的档；空 = 没换过，由启动记录推出。
	Approved wire.PermissionMode `json:"approved,omitempty"`
}

type permissionRequest struct {
	wire.SessionPermissionRequest
	Actor     string `json:"actor,omitempty"`
	BaseRunID string `json:"baseRunId,omitempty"`
	Stage     string `json:"stage,omitempty"` // target / original
	// FromNative：批准过的档是明确选的原生默认（见 approvedNativeDefault）。回滚时下发字面量 default。
	FromNative bool `json:"fromNative,omitempty"`
	// Card：这次请求是哪张申请卡提的。请求编号每次现发（同一张卡重提时结局不会混），两者靠这一项对应。
	Card string `json:"card,omitempty"`
}

// SetPermissionRecord 写换权限记录；同一把会话写锁内带上换模型的槽。
func (s *SessionStore) SetPermissionRecord(sessionID string, record *permissionRecord) error {
	lock := s.sessionWriteLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	current, ok := s.Get(sessionID)
	if !ok {
		return errors.New("not_found")
	}
	if err := s.persistSwitchSlot(sessionID, current.SwitchSlot, record); err != nil {
		return err
	}
	s.mu.Lock()
	if live := s.sessions[sessionID]; live != nil {
		live.PermissionRecord = record
	}
	s.mu.Unlock()
	return nil
}

// approvedPermission 是这个对话批准过的档：换成过就用记录里的，否则由启动时落库的档与来由推出。
func approvedPermission(s Session) wire.PermissionMode {
	if s.PermissionRecord != nil && s.PermissionRecord.Approved != "" {
		return s.PermissionRecord.Approved
	}
	mode := wire.PermissionMode(s.PermissionMode)
	if o := s.RuntimeOptions; o != nil {
		switch o.PermissionSource {
		case wire.RuntimePermissionFactory, wire.RuntimePermissionAgentDefault, wire.RuntimePermissionFallback:
			return permissionModeDefault
		}
		if o.Permission != "" {
			mode = wire.PermissionMode(o.Permission)
		}
	}
	if mode == "" {
		return permissionModeDefault
	}
	return mode
}

// approvedNativeDefault：批准过的 default 是明确选的原生默认（实际逐条确认），不是「没指定」。
// 两者对外都写 default；回滚到前者要下发字面量 default，不能换成电脑设置或空串。
func approvedNativeDefault(s Session) bool {
	if r := s.PermissionRecord; r != nil && r.Approved != "" {
		// 没换成时写回的批准档仍是原来那个原生默认，凭最后一次请求认出来。
		return r.Approved == permissionModeDefault && r.Last != nil && r.Last.FromNative && r.Last.State != wire.PermissionRequestApplied
	}
	o := s.RuntimeOptions
	return o != nil && o.Permission == string(permissionModeDefault) && o.PermissionSource == wire.RuntimePermissionMachine
}

// permissionUnchanged：目标就是批准过的档，并且读回值证实进程还在启动时那一档。
func permissionUnchanged(s Session, target wire.PermissionMode) bool {
	// 目标 default 表示「没指定」，与明确选的原生默认不是同一档。
	if target != approvedPermission(s) || target == permissionModeDefault && approvedNativeDefault(s) {
		return false
	}
	if r := s.PermissionRecord; r != nil && r.Last != nil && r.Last.State == wire.PermissionRequestUnconfirmed {
		return false
	}
	o := s.RuntimeOptions
	return o != nil && o.PermissionTracked != nil && *o.PermissionTracked && o.PermissionLive == o.Permission
}

// resumePermission 定一次续接用的档，以及要不要让电脑端按它解析。调用方没指定档时，沿用用户最后换成的那一档，
// 这时 chosen 为真：续接确认成功之后要把批准档同步成它。
func (a *App) resumePermission(s Session, auditExtra string, mode wire.PermissionMode) (_ wire.PermissionMode, resolve, chosen bool) {
	if mode == "" {
		if last := a.lastChosenPermission(s); last != "" {
			return last, true, true
		}
	}
	return mode, a.permissionResumeResolves(s.MachineID, auditExtra), false
}

// lastChosenPermission 是续接一个已结束的对话时要改用的档（只限登记了 ResumeLastPermission 的智能体）：用户最后在终端里换成、与启动时不同的那一档。
// 空 = 沿用启动时的档。比启动时更宽的，只在机主自己开的对话里、不超出这台电脑设的档时才用，与智能体申请换档同一把尺。
func (a *App) lastChosenPermission(s Session) wire.PermissionMode {
	o := s.RuntimeOptions
	spec, known := wire.VendorSpecByName(s.Agent)
	if !known || !spec.ResumeLastPermission || o == nil || o.PermissionTracked == nil || !*o.PermissionTracked ||
		o.PermissionLive == "" || o.PermissionLive == o.Permission {
		return ""
	}
	if r := s.PermissionRecord; r != nil && (r.Pending != nil || r.Last != nil && r.Last.State == wire.PermissionRequestUnconfirmed) {
		return ""
	}
	conn, online := a.hub.DaemonConn(s.MachineID)
	caps := a.reportedDispatchCaps(s.MachineID, s.Agent)
	if !online || !conn.sessionResumeModeV2Cap || caps == nil || !slices.Contains(caps.PermissionModes, o.PermissionLive) {
		return ""
	}
	last := wire.PermissionMode(o.PermissionLive)
	if wire.PermissionModeNoWider(s.Vendor, o.PermissionLive, o.Permission) {
		return last
	}
	if owner, err := a.ownsMachineStrictChecked(s.StartedBy, s.MachineID); err != nil || !owner {
		return ""
	}
	scope, active, err := a.effectiveScope(s.StartedBy, s.MachineID)
	if err != nil || !active {
		return ""
	}
	limit := permissionModeFromScope(scope, s.Agent, false)
	if limit == "" || limit == permissionModeDefault {
		limit = wire.PermissionMode(wire.PermissionModeDefaultReference(s.Vendor))
	}
	if !wire.PermissionModeNoWider(s.Vendor, o.PermissionLive, string(limit)) {
		return ""
	}
	return last
}

// notePermissionResume 记下这次续接沿用了用户最后换成的档；别的续接清掉上一次没用上的记号。调用方持会话生命周期锁。
func (a *App) notePermissionResume(sid, runID string, chosen bool) {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	if !chosen {
		delete(a.permissionResumes, sid)
		return
	}
	if a.permissionResumes == nil {
		a.permissionResumes = make(map[string]string)
	}
	a.permissionResumes[sid] = runID
}

// confirmPermissionResume 在一次续接起好之后，把批准档同步成电脑端回报的这次实际用的档；没起好、换了一次运行，
// 或正在换档时都不写。要拿 permissionRequestMu，调用方不得持任何生命周期锁。
func (a *App) confirmPermissionResume(sid string) {
	a.permissionSwitchMu.Lock()
	runID, noted := a.permissionResumes[sid]
	a.permissionSwitchMu.Unlock()
	if !noted {
		return
	}
	a.permissionRequestMu.Lock()
	defer a.permissionRequestMu.Unlock()
	s, ok := a.sessions.Get(sid)
	current := ok && s.RunID == runID && s.EndedAt == nil
	if current && s.Phase == wire.PhasePreparing {
		return // 只登记了、还没起好
	}
	a.permissionSwitchMu.Lock()
	if a.permissionResumes[sid] == runID {
		delete(a.permissionResumes, sid)
	}
	a.permissionSwitchMu.Unlock()
	if !current || s.RuntimeOptions == nil || s.RuntimeOptions.Permission == "" {
		return
	}
	actual, r := wire.PermissionMode(s.RuntimeOptions.Permission), s.PermissionRecord
	if r == nil || r.Pending != nil || r.Approved == "" || r.Approved == actual {
		return
	}
	record := *r
	record.Approved = actual
	if err := a.sessions.SetPermissionRecord(sid, &record); err != nil {
		a.log.Warn("续接后更新权限记录失败", zap.String("session", sid), zap.Error(err))
	}
}

// canSwitchPermission 是「谁能换」的唯一判定：本人网页登录，且这个账号换得了这个对话。查归属出错按不能换。
func (a *App) canSwitchPermission(identity Identity, session Session) bool {
	if !a.isUserWebIdentity(identity) {
		return false
	}
	owner, err := a.mayOwnPermissionSwitch(identity.Actor, session)
	return err == nil && owner
}

// mayOwnPermissionSwitch：非演示账号、对话是自己开的、严格机主。提请、答卡、智能体申请共用这一口径。
func (a *App) mayOwnPermissionSwitch(actor string, session Session) (bool, error) {
	if a.isDemoActor(actor) || session.StartedBy != actor {
		return false, nil
	}
	return a.ownsMachineStrictChecked(actor, session.MachineID)
}

// permissionSwitchable：这个对话本身能不能换权限（能续接、有人值守）。
func (a *App) permissionSwitchable(s Session) bool {
	if !attendedSession(s) || s.Purpose == wire.SessionPurposeAutomation || strings.HasPrefix(s.Agent, "custom:") {
		return false
	}
	caps := a.reportedDispatchCaps(s.MachineID, s.Agent)
	return caps != nil && caps.Resume
}

// permissionControlView 是会话视图里的 permissionControl。
func (a *App) permissionControlView(s Session) *wire.SessionPermissionControl {
	if !attendedSession(s) {
		return nil
	}
	view := &wire.SessionPermissionControl{Approved: string(approvedPermission(s))}
	if r := s.PermissionRecord; r != nil {
		if r.Pending != nil {
			pending := r.Pending.SessionPermissionRequest
			view.Pending = &pending
		}
		if r.Last != nil {
			last := r.Last.SessionPermissionRequest
			view.Last = &last
		}
	}
	view.Available = a.permissionSwitchable(s)
	// 智能体自带的定时没关掉时，换档重启进程后它们不一定还在。
	view.OwnTimers = view.Available && wire.HasNativeTimers(s.Agent) &&
		(s.DispatchedBySession == "" && s.DispatchedByCredential == "" || a.nativeTimersFor(s.MachineID) == "")
	if !view.Available || view.Pending != nil {
		return view
	}
	conn, online := a.hub.DaemonConn(s.MachineID)
	switch {
	case s.EndedAt != nil:
		view.Blocked = "session_ended"
	case !s.Running || !online:
		view.Blocked = "machine_offline"
	case !conn.sessionResumeModeV2Cap:
		view.Blocked = "machine_outdated"
	case a.permissionSwitchOf(s.ID) != nil || s.SwitchSlot != nil && s.SwitchSlot.Pending != nil:
		view.Blocked = errSwitchInProgress
	}
	return view
}

type permissionNeed struct {
	Kind  string `json:"kind"`
	Count int    `json:"count,omitempty"`
}

// permissionNeeds 现算「现在就换」会打断或丢掉什么。
func (a *App) permissionNeeds(ctx context.Context, s Session) ([]permissionNeed, error) {
	var needs []permissionNeed
	busy := a.switchTurnBusy(ctx, s)
	if busy {
		needs = append(needs, permissionNeed{Kind: permissionAckInterrupt})
	}
	if conn, online := a.hub.DaemonConn(s.MachineID); online && conn.sessionShellsCap && s.BackgroundShells > 0 {
		needs = append(needs, permissionNeed{Kind: permissionAckBackground, Count: s.BackgroundShells})
	}
	if !busy {
		return needs, nil
	}
	queued, err := a.permissionQueuedInTurn(ctx, s)
	if err != nil {
		return nil, err
	}
	if queued > 0 {
		needs = append(needs, permissionNeed{Kind: permissionAckQueued, Count: queued})
	}
	return needs, nil
}

// permissionQueuedInTurn 数智能体自己排着的消息：本轮里写给它、它还没开始处理的。一轮结束它就自己取走了。
func (a *App) permissionQueuedInTurn(ctx context.Context, s Session) (int, error) {
	if s.PhaseGeneration == "" {
		return 0, nil
	}
	rows, err := a.deliveries.list(ctx, "", s.ID, false)
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, d := range rows {
		if d.Generation == s.PhaseGeneration && d.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(d.Reason) {
			queued++
		}
	}
	return queued, nil
}

func newPermissionRequestID() string {
	return "pr_" + strings.TrimPrefix(newSwitchRequestID(), "sw_")
}

type permissionInput struct {
	Mode        wire.PermissionMode `json:"mode"`
	When        string              `json:"when"`
	Acknowledge []string            `json:"acknowledge"`
	card        string              // 提这次请求的申请卡
	grant       permissionGrant     // 应用里本人验过票的同意
}

// permissionGrant 是应用里本人对一张申请卡的同意，只认这张卡、这个人、这段对话。
type permissionGrant struct{ card, actor, session string }

// permissionRejection 是什么都没记下的拒绝。
type permissionRejection struct {
	code  string
	needs []permissionNeed
}

func (e *permissionRejection) Error() string { return e.code }

func rejectPermission(code string) error { return &permissionRejection{code: code} }

// permissionTarget 读会话并过「看得到、能换」两道判定。
func (a *App) permissionTarget(identity Identity, sid, card string, grant permissionGrant) (Session, error) {
	s, ok := a.sessions.Get(sid)
	if !ok || !a.sessionAccessibleTo(identity.Actor, sid) {
		return Session{}, rejectPermission("session_not_found")
	}
	allowed := a.canSwitchPermission(identity, s)
	if !allowed && card != "" && grant == (permissionGrant{card: card, actor: identity.Actor, session: s.ID}) {
		may, err := a.mayOwnPermissionSwitch(identity.Actor, s)
		allowed = err == nil && may
	}
	if !allowed {
		return Session{}, rejectPermission("not_owner")
	}
	return s, nil
}

// requestPermissionSwitch 是提请换权限的唯一入口。同目标同时机重复提请回同一个请求（merged）。
func (a *App) requestPermissionSwitch(ctx context.Context, identity Identity, sid string, in permissionInput) (*wire.SessionPermissionRequest, bool, error) {
	a.permissionRequestMu.Lock()
	request, merged, start, err := a.recordPermissionRequest(ctx, identity, sid, in)
	a.permissionRequestMu.Unlock()
	if err != nil {
		return nil, false, err
	}
	a.broadcastFleet()
	// 启动放在所有锁外面。
	if !start {
		a.kickPermissionSwitch(sid) // 记下之前这一轮可能刚好结束
		return request, merged, nil
	}
	if a.permissionLaunch != nil {
		if err := a.permissionLaunch(sid, request.RequestID); err != nil {
			if in.When == wire.PermissionWhenNow {
				return nil, false, err
			}
			request.State = wire.PermissionRequestQueued
		}
	}
	return request, merged, nil
}

// checkPermissionTarget 判目标档此刻能不能提。
func (a *App) checkPermissionTarget(s Session, mode wire.PermissionMode, when string) error {
	if when != wire.PermissionWhenAfterTurn && when != wire.PermissionWhenNow || mode == "" {
		return rejectPermission("permission_mode_invalid")
	}
	if mode != permissionModeDefault {
		caps := a.reportedDispatchCaps(s.MachineID, s.Agent)
		if _, code := requestedPermissionMode(MachineScope{}, caps, s.Agent, mode, authorityOwnerWeb); code != "" {
			return rejectPermission(code)
		}
	}
	if s.EndedAt != nil {
		return rejectPermission(errSwitchSessionEnded)
	}
	conn, online := a.hub.DaemonConn(s.MachineID)
	switch {
	case !s.Running || !online:
		return rejectPermission("machine_offline")
	case !a.permissionSwitchable(s):
		return rejectPermission("resume_unsupported")
	case !conn.sessionResumeModeV2Cap:
		return rejectPermission("machine_outdated")
	case permissionUnchanged(s, mode):
		return rejectPermission("permission_unchanged")
	}
	return nil
}

// recordPermissionRequest 校验并记下请求；start 表示这一次要立刻开始换。调用方持 permissionRequestMu。
func (a *App) recordPermissionRequest(ctx context.Context, identity Identity, sid string, in permissionInput) (*wire.SessionPermissionRequest, bool, bool, error) {
	fail := func(err error) (*wire.SessionPermissionRequest, bool, bool, error) { return nil, false, false, err }
	s, err := a.permissionTarget(identity, sid, in.card, in.grant)
	if err != nil {
		return fail(err)
	}
	if err := a.checkPermissionTarget(s, in.Mode, in.When); err != nil {
		var rejected *permissionRejection
		// 「已经是这一档」要等确认过没有别的请求在换才回。
		if !errors.As(err, &rejected) || rejected.code != "permission_unchanged" || s.PermissionRecord == nil ||
			s.PermissionRecord.Pending == nil || s.PermissionRecord.Pending.State == wire.PermissionRequestQueued {
			return fail(err)
		}
	}
	record := permissionRecord{}
	if s.PermissionRecord != nil {
		record = *s.PermissionRecord
	}
	pending := record.Pending
	if pending != nil && pending.State != wire.PermissionRequestQueued {
		if pending.Mode == in.Mode && pending.When == in.When {
			request := pending.SessionPermissionRequest
			return &request, true, false, nil
		}
		return fail(rejectPermission(errSwitchInProgress))
	}
	needs, err := a.permissionNeeds(ctx, s)
	if err != nil {
		return fail(err)
	}
	if in.When == wire.PermissionWhenNow && slices.ContainsFunc(needs, func(n permissionNeed) bool { return !slices.Contains(in.Acknowledge, n.Kind) }) {
		return fail(&permissionRejection{code: errSwitchAckRequired, needs: needs})
	}
	if pending != nil && pending.Mode == in.Mode && pending.When == in.When {
		request := pending.SessionPermissionRequest
		return &request, true, false, nil
	}
	// 「答完再换」遇到还在回答、还有后台任务时先排着。
	start := in.When == wire.PermissionWhenNow || len(needs) == 0
	next := &permissionRequest{Actor: identity.Actor, Card: in.card, FromNative: approvedNativeDefault(s), SessionPermissionRequest: wire.SessionPermissionRequest{
		RequestID: newPermissionRequestID(), Mode: in.Mode, From: approvedPermission(s),
		When: in.When, State: wire.PermissionRequestQueued, At: a.sessions.now().UTC(),
	}}
	merged := pending != nil
	if merged {
		next.RequestID, next.From, next.FromNative = pending.RequestID, pending.From, pending.FromNative
	}
	step := permissionStepQueued
	if start {
		next.State, next.BaseRunID, step = wire.PermissionRequestApplying, s.RunID, permissionStepHolding
	}
	hold := newPermissionHold(sid, next, step)
	hold.ack = slices.Clone(in.Acknowledge)
	previous, ok := a.holdPermissionSwitch(sid, hold)
	if !ok {
		return fail(rejectPermission(errSwitchInProgress))
	}
	record.Pending = next
	if err := a.sessions.SetPermissionRecord(sid, &record); err != nil {
		a.restorePermissionHold(sid, previous)
		return fail(err)
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: s.MachineID, SessionID: sid, Actor: identity.Actor,
		Result: next.State, Detail: "permission_request mode=" + string(next.Mode) + " request=" + next.RequestID})
	request := next.SessionPermissionRequest
	return &request, merged, start, nil
}

// cancelPermissionSwitch 只取消还排着的请求。
func (a *App) cancelPermissionSwitch(identity Identity, sid, requestID string) (*wire.SessionPermissionRequest, error) {
	a.permissionRequestMu.Lock()
	done, held, err := a.recordPermissionCancel(identity, sid, requestID)
	a.permissionRequestMu.Unlock()
	if err != nil {
		return nil, err
	}
	if held != nil {
		a.releasePermissionSwitch(held, nil)
	}
	a.broadcastFleet()
	return done, nil
}

// recordPermissionCancel 记下取消。调用方持 permissionRequestMu；held 是要在锁外放行的占位。
func (a *App) recordPermissionCancel(identity Identity, sid, requestID string) (*wire.SessionPermissionRequest, *permissionSwitch, error) {
	s, err := a.permissionTarget(identity, sid, "", permissionGrant{})
	if err != nil {
		return nil, nil, err
	}
	record := s.PermissionRecord
	if record == nil || record.Pending == nil || record.Pending.RequestID != requestID || record.Pending.State != wire.PermissionRequestQueued {
		return nil, nil, rejectPermission(errSwitchInProgress)
	}
	ph := a.permissionSwitchOf(sid)
	if ph != nil {
		if step, _, _ := a.ownsPermissionHold(ph); step >= permissionStepStopping {
			return nil, nil, rejectPermission(errSwitchInProgress)
		}
	}
	done := *record.Pending
	done.State, done.At = wire.PermissionRequestCancelled, a.sessions.now().UTC()
	next := *record
	next.Pending, next.Last = nil, &done
	if err := a.sessions.SetPermissionRecord(sid, &next); err != nil {
		return nil, nil, err
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: s.MachineID, SessionID: sid, Actor: identity.Actor,
		Result: done.State, Detail: "permission_request request=" + requestID})
	return &done.SessionPermissionRequest, ph, nil
}

// settlePermissionSwitch 是写结局的唯一入口：编号对不上或已有结局就不写。写库失败先让调用方放行，后台继续写。
// 在所有锁外调用。
func (a *App) settlePermissionSwitch(sid, requestID, state, reason string) {
	at := a.sessions.now().UTC()
	write := func() error {
		if a.permissionShuttingDown() {
			return nil
		}
		a.permissionRequestMu.Lock()
		defer a.permissionRequestMu.Unlock()
		s, ok := a.sessions.Get(sid)
		if !ok || s.PermissionRecord == nil || s.PermissionRecord.Pending == nil || s.PermissionRecord.Pending.RequestID != requestID {
			return nil
		}
		record := *s.PermissionRecord
		done := *record.Pending
		done.State, done.Reason, done.At = state, reason, at
		record.Pending, record.Last = nil, &done
		// 没换成也写回原档：续接可能已改写启动记录，批准档不能再从那里推。
		record.Approved = done.From
		if state == wire.PermissionRequestApplied {
			record.Approved = done.Mode
		}
		if err := a.sessions.SetPermissionRecord(sid, &record); err != nil {
			return err
		}
		detail := "permission_request mode=" + string(done.Mode) + " request=" + requestID
		if reason != "" {
			detail += " reason=" + reason
		}
		a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: s.MachineID, SessionID: sid, Actor: done.Actor,
			Result: state, Detail: detail})
		if state == wire.PermissionRequestApplied {
			// 另起协程：撤卡要等正在答卡的那次调用放开。
			go a.withdrawPermissionAsks(sid, done.Mode)
		}
		return nil
	}
	a.persistPermission(sid, write)
}

// persistPermission 写换权限记录：先试 3 次，仍不成就让调用方接着走，后台退避重试。write 自己核对请求编号。
func (a *App) persistPermission(sid string, write func() error) {
	var err error
	for range 3 {
		if err = write(); err == nil {
			return
		}
	}
	a.log.Warn("换权限记录落库失败，后台继续写", zap.String("session", sid), zap.Error(err))
	go func() {
		// 写库失败没有可订阅的恢复事件，退避重试。
		policy := schedule.RetryPolicy{Budget: 24 * time.Hour, InitialInterval: time.Second, Multiplier: 2, MaxInterval: time.Minute}
		if retryConditionPolicySB(a.backgroundParent(), "sb.permission.settle", policy, func(context.Context) bool { return write() == nil }) == nil {
			a.broadcastFleet()
		}
	}()
}

// kickPermissionSwitch：排着的请求在对话空闲、没有后台任务时开始换。
func (a *App) kickPermissionSwitch(sid string) {
	ph := a.permissionSwitchOf(sid)
	s, ok := a.sessions.Get(sid)
	if ph == nil || !ok || !s.Running || s.EndedAt != nil || !phaseCanStartTurn(s) || s.BackgroundShells > 0 || a.permissionLaunch == nil {
		return
	}
	if step, _, owned := a.ownsPermissionHold(ph); !owned || step != permissionStepQueued {
		return
	}
	go func() { _ = a.permissionLaunch(sid, ph.requestID) }()
}

// permissionTurnEnding 在一轮结束的状态迁移之前把排着的占位转成「消息先存着」，迁移后的唤醒与新消息就进不了旧进程。
func (a *App) permissionTurnEnding(sid string) *permissionSwitch {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	ph := a.permissionSwitching[sid]
	if ph == nil || ph.step != permissionStepQueued || ph.closing {
		return nil
	}
	ph.step, ph.busy, ph.busyKnown = permissionStepHolding, true, true
	return ph
}

// permissionTurnEnded：迁移失败退回；成功就开始换。
func (a *App) permissionTurnEnded(ph *permissionSwitch, err error) {
	if ph == nil {
		return
	}
	if err != nil {
		a.permissionSwitchMu.Lock()
		if !ph.launching {
			ph.step, ph.busy, ph.busyKnown = permissionStepQueued, false, false
		}
		a.permissionSwitchMu.Unlock()
		return
	}
	if a.permissionLaunch != nil {
		go func() { _ = a.permissionLaunch(ph.sid, ph.requestID) }()
	}
}

// permissionSessionEnded / permissionMachineOffline 只收还排着的请求，换到一半的由流程自己收。
func (a *App) permissionSessionEnded(sid string) {
	a.failQueuedPermission(func(ph *permissionSwitch) bool { return ph.sid == sid }, errSwitchSessionEnded)
}

func (a *App) permissionMachineOffline(machineID string) {
	a.failQueuedPermission(func(ph *permissionSwitch) bool { return ph.machineID == machineID }, "machine_offline")
}

func (a *App) failQueuedPermission(match func(*permissionSwitch) bool, reason string) {
	for _, ph := range a.permissionHolds(match) {
		if step, _, owned := a.ownsPermissionHold(ph); owned && step == permissionStepQueued {
			a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, reason)
		}
	}
}

func (a *App) permissionHolds(match func(*permissionSwitch) bool) []*permissionSwitch {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	var out []*permissionSwitch
	for _, ph := range a.permissionSwitching {
		if match(ph) {
			out = append(out, ph)
		}
	}
	return out
}

// permissionReconciled 在一台电脑对完账后叫醒等它的流程，并重核排着的请求。只做内存操作，可在机器锁内调用。
func (a *App) permissionReconciled(machineID string) {
	for _, ph := range a.permissionHolds(func(ph *permissionSwitch) bool { return ph.machineID == machineID }) {
		select {
		case ph.reconciled <- struct{}{}:
		default:
		}
		go a.kickPermissionSwitch(ph.sid)
	}
}

// restorePermissionSwitches 在服务端启动、会话回填之后按 pending 重建占位。换到一半的不再发停止或续接指令，
// 等电脑对完账按结果判。
func (a *App) restorePermissionSwitches() {
	for _, s := range a.sessions.List() {
		if s.PermissionRecord == nil || s.PermissionRecord.Pending == nil {
			continue
		}
		pending, step := *s.PermissionRecord.Pending, permissionStepQueued
		switch {
		case pending.State != wire.PermissionRequestApplying:
		case pending.Stage == "":
			step = permissionStepStopping
		default:
			step = permissionStepResuming
		}
		// 不重建占位的几种记录当场收口，不能留着没人管。
		switch {
		case step == permissionStepQueued && s.EndedAt != nil:
			a.settlePermissionSwitch(s.ID, pending.RequestID, wire.PermissionRequestFailed, errSwitchSessionEnded)
			continue
		case step != permissionStepQueued && a.sessions.now().Sub(pending.At) > permissionSwitchStaleAfter:
			a.settlePermissionSwitch(s.ID, pending.RequestID, wire.PermissionRequestUnconfirmed, "")
			continue
		}
		ph := newPermissionHold(s.ID, &pending, step)
		if step != permissionStepQueued {
			ph.busy, ph.busyKnown = a.hasAutoStaged(context.Background(), s.ID), true
			ph.ctx, ph.cancel = context.WithCancelCause(a.backgroundParent())
		}
		if _, ok := a.holdPermissionSwitch(s.ID, ph); !ok {
			a.log.Warn("换权限占位重建失败", zap.String("session", s.ID))
			a.settlePermissionSwitch(s.ID, pending.RequestID, wire.PermissionRequestUnconfirmed, "")
			continue
		}
		if step != permissionStepQueued {
			ctx, cancel := a.withPermissionSwitchTimeout(ph.ctx, permissionSwitchOnlineBudget)
			go func() {
				defer cancel()
				a.judgeRestoredPermission(ctx, ph, pending)
			}()
		}
	}
}

// judgeRestoredPermission 按对账后的会话判重启前换到一半的请求。
func (a *App) judgeRestoredPermission(ctx context.Context, ph *permissionSwitch, pending permissionRequest) {
	defer ph.cancel(nil)
	unconfirmed := func() { a.concludePermissionSwitch(ph, wire.PermissionRequestUnconfirmed, "") }
	failed := func(reason string) { a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, reason) }
	var grace <-chan struct{} // 旧进程还在跑：再等停止指令落地
	graceOver := false
	for {
		select {
		case <-ph.reconciled:
		case <-grace:
			graceOver, grace = true, nil
		case <-ctx.Done():
			if a.permissionShuttingDown() {
				return
			}
			if errors.Is(context.Cause(ph.ctx), errPermissionClosed) {
				failed(errSwitchSessionEnded)
				return
			}
			if grace == nil {
				if s, ok := a.sessions.Get(ph.sid); !ok || s.EndedAt != nil {
					failed("switch_failed_ended")
					return
				}
				unconfirmed()
				return
			}
			ctx = ph.ctx // 已经连上，接着等那 45 秒
			continue
		}
		s, ok := a.sessions.Get(ph.sid)
		switch {
		case !ok || s.EndedAt != nil:
			failed("switch_failed_ended")
		case s.PhaseLegacy || s.RunID == "" || pending.BaseRunID == "":
			unconfirmed()
		// 新运行挂起时等对账或总时限。旧运行挂起不拦：宽限期到点后再没有别的事会叫醒这里。
		case s.Phase == wire.PhasePreparing || !s.Running || s.SuspendedAt != nil && s.RunID != pending.BaseRunID:
			continue
		case s.RunID != pending.BaseRunID:
			// 从确认新运行在跑起观察；重启后不补做退回，结束了只如实记失败。
			switch state := a.settlePermissionRun(ph); {
			case errors.Is(context.Cause(ph.ctx), errPermissionClosed):
				failed(errSwitchSessionEnded)
			case state == permissionRunUnseen:
				unconfirmed()
			case state == resumeRunTerminal:
				failed("switch_failed_ended")
			case pending.Stage == "original":
				failed("switch_reverted")
			default:
				a.concludePermissionSwitch(ph, wire.PermissionRequestApplied, "")
			}
		case graceOver:
			failed("switch_timeout")
		case grace == nil:
			wait, cancel := a.withPermissionSwitchTimeout(ph.ctx, permissionSwitchStopBudget)
			defer cancel()
			grace = wait.Done()
			continue
		default:
			continue
		}
		return
	}
}

func (a *App) registerPermissionSwitchRoutes(web *gin.RouterGroup) {
	web.POST("/sessions/:id/permission-switch", a.postPermissionSwitch)
	web.POST("/sessions/:id/permission-switch/:rid/cancel", a.postPermissionSwitchCancel)
}

// permissionIdentity 是这次 HTTP 请求里「用户本人」的身份；不是本人网页登录回空身份。
func (a *App) permissionIdentity(c *gin.Context) Identity {
	id, ok := webIdentityOf(c)
	if !a.isUserWebSession(c) {
		return Identity{Actor: webActor(c)}
	}
	if !ok {
		id = Identity{Actor: webActor(c), Kind: credentialWeb}
	}
	return id
}

func permissionHTTPError(c *gin.Context, err error) {
	var rejected *permissionRejection
	if !errors.As(err, &rejected) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	status := http.StatusConflict
	switch rejected.code {
	case "session_not_found":
		status = http.StatusNotFound
	case "not_owner":
		status = http.StatusForbidden
	case "permission_mode_invalid":
		status = http.StatusBadRequest
	}
	body := gin.H{"error": rejected.code}
	if rejected.needs != nil {
		body["needs"] = rejected.needs
	}
	c.JSON(status, body)
}

func (a *App) postPermissionSwitch(c *gin.Context) {
	var in permissionInput
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	if c.ShouldBindJSON(&in) != nil {
		permissionHTTPError(c, rejectPermission("permission_mode_invalid"))
		return
	}
	request, merged, err := a.requestPermissionSwitch(c.Request.Context(), a.permissionIdentity(c), c.Param("id"), in)
	if err != nil {
		permissionHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"request": request, "merged": merged})
}

func (a *App) postPermissionSwitchCancel(c *gin.Context) {
	request, err := a.cancelPermissionSwitch(a.permissionIdentity(c), c.Param("id"), c.Param("rid"))
	if err != nil {
		permissionHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"request": request})
}
