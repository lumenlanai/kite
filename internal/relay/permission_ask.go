package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 智能体申请换权限的卡。智能体只能申请；只有对话主人本人的网页登录能同意，同意之后走与网页提请同一个入口，
// 以卡编号作请求编号。卡是普通的待决项，服务端重启后照样能答。

const (
	decisionKindPermissionSwitch = "permission_switch"
	permissionAskPrefix          = "ps_"
	permissionAskReasonMax       = 500
)

func isPermissionAskRef(id string) bool { return strings.HasPrefix(id, permissionAskPrefix) }

// permissionAsk 是卡的 Context，网页按这几项写卡。Snapshot 是前四项的摘要，答复必须带回。
type permissionAsk struct {
	From     wire.PermissionMode `json:"from"`
	Mode     wire.PermissionMode `json:"mode"`
	When     string              `json:"when"`
	Needs    []permissionNeed    `json:"needs"`
	Reason   string              `json:"reason,omitempty"`
	Snapshot string              `json:"snapshot"`
}

func permissionAskFrom(d AgentDecision) (permissionAsk, bool) {
	var ask permissionAsk
	ok := isPermissionAskRef(d.ID) && json.Unmarshal([]byte(d.Context), &ask) == nil && ask.Mode != ""
	return ask, ok
}

// permissionAskNow 按此刻的对话现算卡上的内容。「答完再换」不打断任何事，没有要确认的后果。
func (a *App) permissionAskNow(ctx context.Context, s Session, mode wire.PermissionMode, when, reason string) (permissionAsk, error) {
	ask := permissionAsk{From: approvedPermission(s), Mode: mode, When: when, Needs: []permissionNeed{}, Reason: reason}
	if when == wire.PermissionWhenNow {
		needs, err := a.permissionNeeds(ctx, s)
		if err != nil {
			return ask, err
		}
		ask.Needs = append(ask.Needs, needs...)
	}
	digest, err := json.Marshal([]any{ask.From, ask.Mode, ask.When, ask.Needs})
	if err != nil {
		return ask, err
	}
	sum := sha256.Sum256(digest)
	ask.Snapshot = hex.EncodeToString(sum[:12])
	return ask, nil
}

// permissionAskState 是给智能体看的卡状态。
func permissionAskState(d AgentDecision) string {
	switch d.Status {
	case decisionAnswered:
		if relayChoiceIs(d, "permission_switch.approve") {
			return "approved"
		}
		return "declined"
	default:
		return d.Status
	}
}

func permissionAskReceipt(d AgentDecision) map[string]any {
	return map[string]any{"decisionId": d.ID, "state": permissionAskState(d)}
}

// requestPermissionAsk 是 kite_request_permission_switch：只记一张卡，不换任何东西。
// 同一对话同一目标已有没答的卡就回那张。
func (a *App) requestPermissionAsk(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	reason := strings.TrimSpace(p.Reason)
	when := orDefault(p.When, wire.PermissionWhenAfterTurn)
	if reason == "" || len([]rune(reason)) > permissionAskReasonMax {
		return nil, beforeToolEffect(errors.New("invalid_arguments"))
	}
	caller, _ := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	id := permissionAskPrefix + strings.ToLower(rand.Text())
	if key := strings.TrimSpace(p.Key); key != "" {
		sum := sha256.Sum256([]byte(owner + "\x00" + s.ID + "\x00" + caller.ID + "\x00" + key))
		id = permissionAskPrefix + hex.EncodeToString(sum[:16])
	}

	d, created, err := a.createPermissionAsk(ctx, owner, s.ID, id, reason, when, caller, p)
	if err != nil {
		return nil, err
	}
	if created {
		a.emitDecisionNotice(d)
		a.broadcastFleet()
	}
	return permissionAskReceipt(d), nil
}

// createPermissionAsk 是建申请卡要拿锁的那一段；通知与广播由调用方在锁外做。
func (a *App) createPermissionAsk(ctx context.Context, owner, sid, id, reason, when string, caller agentCredential, p sessionToolArgs) (AgentDecision, bool, error) {
	unlock := a.permissionAskGate(sid)
	defer unlock()
	// 锁内重读对话：之后才结束的，撤卡会排在建卡后面。
	s, ok := a.sessions.Get(sid)
	if !ok {
		return AgentDecision{}, false, beforeToolEffect(errors.New("not_found"))
	}
	if existing, found, err := a.decisions.GetDecision(ctx, owner, id); err != nil {
		return AgentDecision{}, false, errors.New("request_unavailable")
	} else if found {
		if ask, ok := permissionAskFrom(existing); !ok || ask.Mode != p.Mode {
			return AgentDecision{}, false, a.permissionAskRejection(ctx, owner, "idempotency_conflict")
		}
		return existing, false, nil
	}
	// 建出来得有人能答：与答卡同一口径。
	if may, err := a.mayOwnPermissionSwitch(owner, s); err != nil {
		return AgentDecision{}, false, errors.New("request_unavailable")
	} else if !may {
		return AgentDecision{}, false, a.permissionAskRejection(ctx, owner, "not_owner")
	}
	// 与网页提请同一套校验。
	if err := a.checkPermissionTarget(s, p.Mode, when); err != nil {
		return AgentDecision{}, false, a.permissionAskRejection(ctx, owner, err.Error())
	}
	pending, err := a.pendingPermissionAsks(ctx, owner, s.ID)
	if err != nil {
		return AgentDecision{}, false, errors.New("request_unavailable")
	}
	for _, d := range pending {
		if ask, ok := permissionAskFrom(d); ok && ask.Mode == p.Mode {
			return d, false, nil
		}
	}
	ask, err := a.permissionAskNow(ctx, s, p.Mode, when, reason)
	if err != nil {
		return AgentDecision{}, false, errors.New("request_unavailable")
	}
	encoded, err := json.Marshal(ask)
	if err != nil {
		return AgentDecision{}, false, errors.New("request_unavailable")
	}
	review := wire.ReviewRequest{
		ReqID: id, MachineID: s.MachineID, SessionID: s.ID, Persistent: true, Context: string(encoded),
		Question: agenttext.T(a.accountAgentLocaleCtx(ctx, owner), "permission_switch.question", nil),
		Options:  relayChoiceLabels(decisionKindPermissionSwitch),
	}
	// 对话里的智能体给自己申请：答复照常送回它。别处发起的（别的对话、远程凭据、用户身份的调用）：
	// 不往那个对话里塞话，申请方自己查。
	asker, name := orDefault(caller.ID, "user:"+owner), caller.Name
	if callerSessionOf(caller) == s.ID {
		asker, name = "", attentionSessionLabel(a.withDisplayTitle(s))
	}
	d, created, err := a.recordReviewDecision(ctx, owner, review, asker, name)
	if err != nil {
		return AgentDecision{}, false, errors.New("request_unavailable")
	}
	return d, created, nil
}

// permissionAskRejection 是给智能体看的拒绝：码后面跟一句下一步。
func (a *App) permissionAskRejection(ctx context.Context, owner, code string) error {
	err := errors.New(code)
	switch code {
	case "not_owner", "machine_offline", "machine_outdated", "resume_unsupported", "permission_unchanged", "idempotency_conflict":
		err = hintedError{code: code, hint: agenttext.T(a.accountAgentLocaleCtx(ctx, owner), "tool.request_permission_switch.refused."+code, nil)}
	}
	return beforeToolEffect(err)
}

// permissionAskGate 取这个对话申请卡的锁。
func (a *App) permissionAskGate(sid string) func() {
	l := &a.permissionAskGates[stableLockStripe(sid)]
	l.Lock()
	return l.Unlock
}

// restorePermissionAsks 在服务端启动、会话回填之后撤下已结束对话的卡：一次读出全部未答项，不逐个对话查库。
func (a *App) restorePermissionAsks(ctx context.Context) {
	if a.decisions == nil {
		return
	}
	list, err := a.decisions.ListPendingDecisions(ctx, 10000)
	if err != nil {
		a.log.Warn("启动时读换权限申请卡失败", zap.Error(err))
		return
	}
	ended := map[string]bool{}
	for _, d := range list {
		if s, ok := a.sessions.Get(d.SessionID); ok && isPermissionAskRef(d.ID) && s.EndedAt != nil && !reconcileAbsentRecoverable(s, a.sessions.now()) {
			ended[s.ID] = true
		}
	}
	for sid := range ended {
		go a.withdrawPermissionAsks(sid, "")
	}
}

// pendingPermissionAsks 列这个对话还没答的申请卡。
func (a *App) pendingPermissionAsks(ctx context.Context, owner, sid string) ([]AgentDecision, error) {
	list, err := a.decisions.ListDecisions(ctx, owner, true, 0)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(d AgentDecision) bool { return d.SessionID != sid || !isPermissionAskRef(d.ID) }), nil
}

// withdrawPermissionAsks 在对话结束、或已经换成了目标档时撤下没答的卡。mode 空 = 这个对话的全部。
func (a *App) withdrawPermissionAsks(sid string, mode wire.PermissionMode) {
	unlock := a.permissionAskGate(sid)
	defer unlock()
	s, ok := a.sessions.Get(sid)
	if !ok || a.decisions == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 5*time.Second)
	defer cancel()
	// 卡挂在提请人账上，对话结束后电脑归属可能已经读不到，按开对话的人找。
	pending, err := a.pendingPermissionAsks(ctx, s.StartedBy, sid)
	if err != nil {
		a.log.Warn("撤换权限申请卡时读取失败", zap.String("session", sid), zap.Error(err))
		return
	}
	for _, d := range pending {
		if ask, ok := permissionAskFrom(d); !ok || mode != "" && ask.Mode != mode {
			continue
		}
		if _, _, err := a.finishDecision(ctx, d.Owner, d.ID, decisionWithdrawn, "", decisionByRelay, "permission_switch"); err != nil {
			a.log.Warn("撤换权限申请卡失败", zap.String("decision", d.ID), zap.Error(err))
		}
	}
}

// answerPermissionAsk 是申请卡唯一的答复入口：对话主人本人的网页登录，或应用里验过票的本人。
func (a *App) answerPermissionAsk(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	id := c.Param("id")
	app := a.appCardAnswering(c)
	var raw []byte
	if app {
		if a.denyDemoCard(c, actor, id) {
			return
		}
		var ok bool
		if raw, ok = readCardBody(c, 4<<10); !ok {
			return
		}
	}
	var req struct {
		Answer   string `json:"answer"`
		Snapshot string `json:"snapshot"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Answer) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "answer_required"})
		return
	}
	ctx := c.Request.Context()
	set, _ := relayChoiceSetByFamily(decisionKindPermissionSwitch)
	var approval *appApproval
	if app {
		if stored, err := normalizeChoiceInSet(set, req.Answer); err == nil {
			if code, _ := choiceCodeOf(set, stored); code == "permission_switch.approve" {
				var ok bool
				if approval, ok = a.appCardApproval(c, actor, id, raw); !ok {
					return
				}
			}
		}
	}
	d, found, err := a.decisions.GetDecision(ctx, actor, id)
	if err == nil && found {
		// 按对话上锁，锁内重读卡。
		unlock := a.permissionAskGate(d.SessionID)
		defer unlock()
		d, found, err = a.decisions.GetDecision(ctx, actor, id)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	ask, ok := permissionAskFrom(d)
	if !found || !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	identity := a.permissionIdentity(c)
	s, known := a.sessions.Get(d.SessionID)
	allowed := known && a.canSwitchPermission(identity, s)
	if app && known {
		if allowed, err = a.mayOwnPermissionSwitch(actor, s); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
			return
		}
	}
	if !allowed {
		c.JSON(http.StatusForbidden, gin.H{"error": "not_owner"})
		return
	}
	reply := func(status int, code string, card AgentDecision) {
		view := a.decisionViewOf(card)
		if app && a.wantsDeviceConfirm(c) {
			a.attachAppAnswer(ctx, actor, &view)
		}
		body := gin.H{"decision": view}
		if code != "" {
			body["error"] = code
		}
		c.JSON(status, body)
	}
	if !d.pending() {
		reply(http.StatusConflict, "decision_not_pending", d)
		return
	}
	stored, err := normalizeChoiceInSet(set, req.Answer)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errDecisionChoiceInvalid})
		return
	}
	finish := func(status, answer, by string) (AgentDecision, bool) {
		done, _, err := a.finishDecision(context.WithoutCancel(ctx), actor, id, status, answer, by, a.decisionViaOfRequest(c))
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
			return d, false
		}
		return done, true
	}
	// 提请过而卡没结上（中途重启）时只补结卡，不再换一次。只有还在进行的、或已经换上的算提请过；
	// 上次没换成、退回或没能确认的，再同意就重新提请。
	requested := false
	if r := s.PermissionRecord; r != nil {
		switch {
		case r.Pending != nil && r.Pending.Card == id:
			// 记录还在但没有占位：结局还没写进库，此刻说不清换没换，卡留着。
			if a.permissionSwitchOf(s.ID) == nil {
				reply(http.StatusConflict, errSwitchInProgress, d)
				return
			}
			requested = true
		case r.Last != nil && r.Last.Card == id:
			requested = r.Last.State == wire.PermissionRequestApplied
		}
	}
	if code, _ := choiceCodeOf(set, stored); code == "permission_switch.approve" && !requested {
		if approval != nil && req.Snapshot == "" {
			a.replyPreview(c, approval, "", a.decisionViewOf(d))
			return
		}
		if !a.applyPermissionAsk(c, identity, s, d, ask, req.Snapshot, approval, reply, finish) {
			return
		}
	}
	if done, ok := finish(decisionAnswered, stored, decisionByUser); ok {
		reply(http.StatusOK, "", done)
	}
}

// applyPermissionAsk 按此刻的后果核对用户看到的那一份，再走网页提请的入口。返回 false 表示已经回过响应、卡不按同意结。
func (a *App) applyPermissionAsk(c *gin.Context, identity Identity, s Session, d AgentDecision, ask permissionAsk, snapshot string,
	approval *appApproval, reply func(int, string, AgentDecision), finish func(string, string, string) (AgentDecision, bool),
) bool {
	ctx := c.Request.Context()
	// 对话结束或已经是目标档：没有可同意的事了，撤下并说明。
	retire := func(code string) bool {
		if done, ok := finish(decisionWithdrawn, "", decisionByRelay); ok {
			reply(http.StatusConflict, code, done)
		}
		return false
	}
	stale := func() bool {
		now, err := a.permissionAskNow(ctx, s, ask.Mode, ask.When, ask.Reason)
		var encoded []byte
		if err == nil {
			encoded, err = json.Marshal(now)
		}
		if err == nil {
			_, err = a.decisions.UpdatePending(ctx, d.Owner, d.ID, string(encoded), d.Options)
		}
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
			return false
		}
		d.Context = string(encoded)
		a.broadcastDecision(d.Owner, d)
		code := errSwitchAckRequired
		if approval != nil {
			code = codePreviewStale
			a.auditConfirm(c, approval.actor, approval.op, approval.proof.KeyID, "denied", code)
		}
		reply(http.StatusConflict, code, d)
		return false
	}
	switch {
	case s.EndedAt != nil:
		return retire(errSwitchSessionEnded)
	case permissionUnchanged(s, ask.Mode):
		return retire("permission_unchanged")
	}
	current, err := a.permissionAskNow(ctx, s, ask.Mode, ask.When, ask.Reason)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return false
	}
	if current.Snapshot != snapshot {
		return stale()
	}
	in := permissionInput{Mode: ask.Mode, When: ask.When, card: d.ID}
	for _, need := range current.Needs {
		in.Acknowledge = append(in.Acknowledge, need.Kind)
	}
	if approval != nil {
		if !a.consumeConfirm(c, approval.proof) {
			return false
		}
		in.grant = permissionGrant{card: d.ID, actor: identity.Actor, session: s.ID}
	}
	_, _, err = a.requestPermissionSwitch(ctx, identity, s.ID, in)
	if approval != nil {
		outcome := ""
		if err != nil {
			outcome = "request_unavailable"
			if refused, ok := errors.AsType[*permissionRejection](err); ok {
				outcome = refused.code
			}
		}
		a.auditAppResult(c, approval, outcome)
	}
	if err == nil {
		return true
	}
	var rejected *permissionRejection
	switch {
	case !errors.As(err, &rejected):
		reply(http.StatusServiceUnavailable, "request_unavailable", d)
	case rejected.code == errSwitchAckRequired:
		s, _ = a.sessions.Get(s.ID)
		return stale()
	case rejected.code == errSwitchSessionEnded || rejected.code == "permission_unchanged":
		return retire(rejected.code)
	default:
		// 没换成：卡留着，网页按码说原因。
		reply(http.StatusConflict, rejected.code, d)
	}
	return false
}

// permissionToolView 是 kite_get_session 的 permission。调用账号换不了的，不引着它去申请。
func (a *App) permissionToolView(owner string, s Session) map[string]any {
	control := a.permissionControlView(s)
	if control == nil {
		return nil
	}
	if may, err := a.mayOwnPermissionSwitch(owner, s); err != nil {
		control.Available, control.Blocked = false, "request_unavailable"
	} else if !may {
		control.Available, control.Blocked = false, "not_owner"
	}
	current, tracked := control.Approved, false
	o := s.RuntimeOptions
	unconfirmed := control.Last != nil && control.Last.State == wire.PermissionRequestUnconfirmed
	if o != nil && o.PermissionTracked != nil && *o.PermissionTracked && !unconfirmed {
		tracked = true
		if o.PermissionLive != o.Permission {
			current = o.PermissionLive
		}
	}
	modes := []string{}
	if control.Available {
		caps := a.reportedDispatchCaps(s.MachineID, s.Agent)
		modes = append(modes, string(permissionModeDefault))
		for _, mode := range caps.PermissionModes {
			if _, code := requestedPermissionMode(MachineScope{}, caps, s.Agent, wire.PermissionMode(mode), authorityOwnerWeb); code == "" && mode != string(permissionModeDefault) {
				modes = append(modes, mode)
			}
		}
	}
	return map[string]any{"approved": control.Approved, "current": current, "tracked": tracked, "modes": modes,
		"available": control.Available, "blocked": control.Blocked, "pending": control.Pending, "last": control.Last}
}
