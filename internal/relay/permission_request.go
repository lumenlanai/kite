package relay

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 对话中换权限：记录、谁能换、提请与取消、对外接口。
//
// 记录和换模型的槽并列存在同一条 session.switch_slot 快照里，但互不相干。内存里另有一处占位
// （session_permission_switch.go），与密钥卡换档共用。

// permissionSwitchOpen 是入口开关：停止与续接的流程接上之前一直关着，用例里打开。
var permissionSwitchOpen atomic.Bool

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
	if s.PermissionRecord != nil && s.PermissionRecord.Approved != "" {
		return false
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

// canSwitchPermission 是「谁能换」的唯一判定：本人网页登录、非演示账号、严格机主、对话是自己开的。
// 查归属出错按不能换。
func (a *App) canSwitchPermission(identity Identity, session Session) bool {
	if !a.isUserWebIdentity(identity) || a.isDemoActor(identity.Actor) || session.StartedBy != identity.Actor {
		return false
	}
	owner, err := a.ownsMachineStrictChecked(identity.Actor, session.MachineID)
	return err == nil && owner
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
	view.Available = permissionSwitchOpen.Load() && a.permissionSwitchable(s)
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
	// 智能体自己排着的消息：本轮里写给它、它还没开始处理的。一轮结束它就自己取走了。
	if !busy || s.PhaseGeneration == "" {
		return needs, nil
	}
	rows, err := a.deliveries.list(ctx, "", s.ID, false)
	if err != nil {
		return nil, err
	}
	queued := 0
	for _, d := range rows {
		if d.Generation == s.PhaseGeneration && d.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(d.Reason) {
			queued++
		}
	}
	if queued > 0 {
		needs = append(needs, permissionNeed{Kind: permissionAckQueued, Count: queued})
	}
	return needs, nil
}

type permissionInput struct {
	Mode        wire.PermissionMode `json:"mode"`
	When        string              `json:"when"`
	Acknowledge []string            `json:"acknowledge"`
}

// permissionRejection 是什么都没记下的拒绝。
type permissionRejection struct {
	code  string
	needs []permissionNeed
}

func (e *permissionRejection) Error() string { return e.code }

func rejectPermission(code string) error { return &permissionRejection{code: code} }

// permissionTarget 读会话并过「看得到、能换」两道判定。
func (a *App) permissionTarget(identity Identity, sid string) (Session, error) {
	s, ok := a.sessions.Get(sid)
	if !ok || !a.sessionAccessibleTo(identity.Actor, sid) {
		return Session{}, rejectPermission("session_not_found")
	}
	if !a.canSwitchPermission(identity, s) {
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
	if start && a.permissionLaunch != nil {
		a.permissionLaunch(sid, request.RequestID)
	}
	return request, merged, nil
}

// recordPermissionRequest 校验并记下请求；start 表示这一次要立刻开始换。调用方持 permissionRequestMu。
func (a *App) recordPermissionRequest(ctx context.Context, identity Identity, sid string, in permissionInput) (*wire.SessionPermissionRequest, bool, bool, error) {
	fail := func(err error) (*wire.SessionPermissionRequest, bool, bool, error) { return nil, false, false, err }
	s, err := a.permissionTarget(identity, sid)
	if err != nil {
		return fail(err)
	}
	if in.When != wire.PermissionWhenAfterTurn && in.When != wire.PermissionWhenNow || in.Mode == "" {
		return fail(rejectPermission("permission_mode_invalid"))
	}
	if in.Mode != permissionModeDefault {
		caps := a.reportedDispatchCaps(s.MachineID, s.Agent)
		if _, code := requestedPermissionMode(MachineScope{}, caps, s.Agent, in.Mode, authorityOwnerWeb); code != "" {
			return fail(rejectPermission(code))
		}
	}
	if s.EndedAt != nil {
		return fail(rejectPermission(errSwitchSessionEnded))
	}
	conn, online := a.hub.DaemonConn(s.MachineID)
	switch {
	case !s.Running || !online:
		return fail(rejectPermission("machine_offline"))
	case !a.permissionSwitchable(s):
		return fail(rejectPermission("resume_unsupported"))
	case !permissionSwitchOpen.Load() || !conn.sessionResumeModeV2Cap:
		return fail(rejectPermission("machine_outdated"))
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
	if permissionUnchanged(s, in.Mode) {
		return fail(rejectPermission("permission_unchanged"))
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
	next := &permissionRequest{Actor: identity.Actor, FromNative: approvedNativeDefault(s), SessionPermissionRequest: wire.SessionPermissionRequest{
		RequestID: "pr_" + strings.TrimPrefix(newSwitchRequestID(), "sw_"), Mode: in.Mode, From: approvedPermission(s),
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
	previous, ok := a.holdPermissionSwitch(sid, next, step)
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
	defer a.permissionRequestMu.Unlock()
	s, err := a.permissionTarget(identity, sid)
	if err != nil {
		return nil, err
	}
	record := s.PermissionRecord
	if record == nil || record.Pending == nil || record.Pending.RequestID != requestID || record.Pending.State != wire.PermissionRequestQueued {
		return nil, rejectPermission(errSwitchInProgress)
	}
	done := *record.Pending
	done.State, done.At = wire.PermissionRequestCancelled, a.sessions.now().UTC()
	next := *record
	next.Pending, next.Last = nil, &done
	if err := a.sessions.SetPermissionRecord(sid, &next); err != nil {
		return nil, err
	}
	a.dropPermissionHold(sid, requestID)
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: s.MachineID, SessionID: sid, Actor: identity.Actor,
		Result: done.State, Detail: "permission_request request=" + requestID})
	defer a.broadcastFleet()
	return &done.SessionPermissionRequest, nil
}

// restorePermissionSwitches 在服务端启动、会话回填之后按 pending 重建占位。
func (a *App) restorePermissionSwitches() {
	for _, s := range a.sessions.List() {
		if s.PermissionRecord == nil || s.PermissionRecord.Pending == nil {
			continue
		}
		pending, step := s.PermissionRecord.Pending, permissionStepQueued
		switch {
		case pending.State != wire.PermissionRequestApplying:
		case pending.Stage == "":
			step = permissionStepStopping
		default:
			step = permissionStepResuming
		}
		if _, ok := a.holdPermissionSwitch(s.ID, pending, step); !ok {
			a.log.Warn("换权限占位重建失败", zap.String("session", s.ID))
		}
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
