package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// action_approval.go —— 行动主对话想做、但必须由用户本人点头才执行的两件事：
//
//   - 在这条行动里开一个成员（审批方式是「逐个问我」，或这次不在「不逐个问」的范围内）；
//   - 把「最多同时几路」调高。
//
// 以前这里发一个 confirmationToken 让主对话「去问用户」，服务端分不清带 token 回来的是不是用户同意的，
// 主对话自己带 token 再调一次就能起。现在**不发任何主对话能自己确认的凭据**：改成在用户的「等你决定」里生成一条决定，
// 说清哪条行动、想做什么、现在在跑几路 / 上限几路；只有用户本人答复（网页 / 用户通道，智能体不能替用户答复）才执行，
// 且只执行一次（待决项的 CAS + 命令幂等键）；拒绝、撤下、到期都不执行。执行那一刻重新判上限，满了就不起并如实告诉用户。

const (
	approvalStartMember    = "start_member"
	approvalRaiseLimit     = "raise_concurrency"
	approvalGroupAddMember = "group_add_member"
	// approvalDefaultsWiden：智能体申请放宽账号的新行动默认——改成「不逐个问」和 / 或调高同时路数（action_defaults.go），
	// 不属于某一条行动。整份申请要么用户同意后一起写，要么一项都不写。
	approvalDefaultsWiden = "defaults_widen"

	approvalIDPrefix = "ap_"
	// approvalTTL：用户多久不答复就当作没同意（到期不是拒绝，也不会执行）。
	approvalTTL = 2 * time.Hour
	// approvalSweepAfter：同意了却没执行完（relay 在中间重启）的决定，超过这个时间由清扫补做；之内认为正在执行。
	approvalSweepAfter = 2 * time.Minute
)

// actionApprovalPayload 是这条决定同意后要做的事（落库，relay 重启后照样能做）。
type actionApprovalPayload struct {
	Fingerprint string                     `json:"fingerprint,omitempty"`
	Initiator   *approvalInitiator         `json:"initiator,omitempty"`
	Frozen      json.RawMessage            `json:"frozen,omitempty"`
	MachineIDs  []string                   `json:"machineIds,omitempty"`
	Subject     string                     `json:"subject,omitempty"`
	UploadID    string                     `json:"uploadId,omitempty"`
	Variant     string                     `json:"variant,omitempty"`
	Facts       []ext.DecisionApprovalFact `json:"facts,omitempty"`
	Group       *groupApprovalPayload      `json:"group,omitempty"`
	Kind        string                     `json:"kind"`
	TaskID      string                     `json:"taskId"`
	ActionTitle string                     `json:"actionTitle,omitempty"`
	// App is filled from the application bridge credential by createConsent,
	// for app_action cards and for a tool's own card alike.
	App          *approvalApp `json:"app,omitempty"`
	Irreversible bool         `json:"irreversible,omitempty"`
	// Host：提出请求的主对话会话号；开出的成员记作它派的。
	Host string `json:"host,omitempty"`
	// start_member
	Start         *sessionToolArgs `json:"start,omitempty"`
	MachineName   string           `json:"machineName,omitempty"`
	ContainerName string           `json:"containerName,omitempty"`
	// raise_concurrency；defaults_widen 也用 To 表示申请的同时路数（0 = 不改）
	From int `json:"from,omitempty"`
	To   int `json:"to,omitempty"`
	// defaults_widen：申请的审批方式（空 = 不改）
	Mode             string  `json:"mode,omitempty"`
	DefaultsRevision *uint64 `json:"defaultsRevision,omitempty"`
	// 请求那一刻读到的数，给用户看。
	Running int `json:"running"`
	Max     int `json:"max"`
}

type approvalInitiator struct {
	Kind       string   `json:"kind"`
	ID         string   `json:"id"`
	Credential string   `json:"credential,omitempty"`
	Machines   []string `json:"machines,omitempty"`
	ClientID   string   `json:"clientId,omitempty"`
}

// approvalApp identifies the installed application behind an application card
// or one of its tool's own consent cards.
type approvalApp struct {
	InstallID  string `json:"installId"`
	Permission string `json:"permission"`
	Tool       string `json:"tool"`
	Title      string `json:"title"`
	ThirdParty bool   `json:"thirdParty,omitempty"`
}

// actionApprovalOutcome 是同意（或不同意）之后实际发生了什么。
type actionApprovalOutcome = ext.ActionApprovalOutcome

type actionApproval struct {
	DecisionID string
	Owner      string
	TaskID     string
	Kind       string
	Payload    actionApprovalPayload
	Outcome    *actionApprovalOutcome
	CreatedAt  time.Time
	SettledAt  *time.Time
}

// ── 存取（挂在 actionGrantStore 上，同一份 db / 内存）─────────────────────────

func (s *actionGrantStore) putApproval(ctx context.Context, ap actionApproval) error {
	return s.putApprovalCA2(ctx, ap)
}

func (s *actionGrantStore) getApproval(ctx context.Context, id string) (actionApproval, bool, error) {
	if s != nil && s.approvalEntity != nil {
		return s.approvalEntity.Get(ctx, id)
	}
	return s.rawGetApprovalCA2(ctx, id)
}

// settleApproval 记下结果（只记第一次）。changed=false：早就记过了。
func (s *actionGrantStore) settleApproval(ctx context.Context, id string, o actionApprovalOutcome) (bool, error) {
	return s.settleApprovalCA2(ctx, id, o)
}

// unsettledApprovals 按（创建时间, 决定号）分页列出创建超过 olderThan、还没记下结果的决定（清扫补做用）。
// 调用方带着游标往后翻，前面的记录不管是什么状态都不会把后面的挡住。
func (s *actionGrantStore) unsettledApprovals(ctx context.Context, olderThan, afterAt time.Time, afterID string, limit int) ([]actionApproval, error) {
	return s.scanApprovalsCA2(ctx, olderThan, afterAt, afterID, limit)
}

// ── 视图（网页「等你决定」的卡片据此按语言出话，不靠服务端文案）───────────────────

type decisionApprovalView = ext.DecisionApprovalView

func isApprovalRef(id string) bool { return strings.HasPrefix(id, approvalIDPrefix) }

// approvalOf 取一条决定背后的待办；不是这类决定（或读不到）返回 false。
func (a *App) approvalOf(id string) (actionApproval, bool) {
	if !isApprovalRef(id) || a.actionGrants == nil {
		return actionApproval{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ap, found, err := a.actionGrants.getApproval(ctx, id)
	if err == nil && found {
		return ap, true
	}
	// 存量卡：早期版本审批号是 ap_ + 64 位 hex（67 字符），被 VARCHAR(64) 截断后
	// 精确查不到。按截断后的 64 字符再查一次，只为了给它记结局（不补执行）。
	if len(id) > 64 {
		_, found, err = a.actionGrants.getApproval(ctx, id[:64])
		if err == nil && found {
			return actionApproval{}, false // the stored decision identity does not match; never execute it
		}
	}
	return actionApproval{}, false
}

func (a *App) approvalViewOf(id string) *decisionApprovalView {
	ap, ok := a.approvalOf(id)
	if !ok {
		return nil
	}
	v := &decisionApprovalView{
		Subject: ap.Payload.Subject, Variant: ap.Payload.Variant, Facts: ap.Payload.Facts,
		Kind: ap.Kind, ActionID: ap.TaskID, ActionTitle: ap.Payload.ActionTitle, Machine: ap.Payload.MachineName, ContainerName: ap.Payload.ContainerName,
		Running: ap.Payload.Running, Max: ap.Payload.Max, To: ap.Payload.To, Mode: ap.Payload.Mode, Outcome: ap.Outcome,
		Irreversible: ap.Payload.Irreversible,
	}
	if app := ap.Payload.App; app != nil {
		v.App = &ext.DecisionApprovalApp{Title: app.Title, ThirdParty: app.ThirdParty}
	}
	if v.Outcome != nil && v.Outcome.Receipt != nil {
		outcome := *v.Outcome
		outcome.Receipt = nil
		v.Outcome = &outcome
	}
	if ap.Kind == approvalBotWrite {
		if frozen, err := decodeFrozenApproval[frozenBotWrite](ap); err == nil {
			v.Agent, v.Brief, v.Triggers = frozen.Config.Agent, frozen.Config.Brief, frozen.Config.Triggers
		}
	}
	if st := ap.Payload.Start; st != nil {
		v.Agent, v.Goal = st.Agent, cleanGoal(st.Goal)
		if st.ContainerID != "" {
			if spec, ok := wire.VendorSpecByName(st.Agent); ok {
				v.Agent = spec.Name
			}
		}
	}
	return v
}

// approvalNote 是附在送回主对话那条输入后面的一句话：说清同意之后实际发生了什么。
// 开出的成员（编号）放在 Refs 里，不写进正文；失败的内部码换成人话，查不到就只说这次没能执行。
func (a *App) approvalNote(loc agenttext.Locale, d AgentDecision) noticeText {
	ap, ok := a.approvalOf(d.ID)
	if !ok || ap.Outcome == nil {
		return noticeText{}
	}
	o := ap.Outcome
	switch o.Status {
	case "started":
		title := ""
		if s, found := a.sessions.Get(o.SessionID); found {
			title = noticeLabel(firstNonEmptyStr(s.Title, cleanGoal(approvalStartGoal(ap))))
		}
		ref := wire.NoticeRef{Kind: wire.NoticeRefSession, ID: o.SessionID, Label: title}
		if title == "" {
			return noticeText{Body: agenttext.T(loc, "answer.approval.started", nil), Refs: []wire.NoticeRef{ref}}
		}
		return noticeText{Body: agenttext.T(loc, "answer.approval.started_named", agenttext.P{"title": title}), Refs: []wire.NoticeRef{ref}}
	case "applied":
		if ap.Kind == approvalGroupAddMember {
			if ap.Payload.Group != nil && ap.Payload.Group.GroupID == "" {
				return noticeText{Body: agenttext.T(loc, "group.approval.created", nil)}
			}
			return noticeText{Body: agenttext.T(loc, "group.approval.applied", nil)}
		}
		if ap.Kind == approvalBotWrite {
			return noticeText{Body: agenttext.T(loc, "answer.approval.bot_write", agenttext.P{"name": ap.Payload.Subject})}
		}
		if ap.Kind == approvalDefaultsWiden {
			return noticeText{Body: agenttext.T(loc, "answer.approval.defaults", agenttext.P{"words": defaultsWidenWords(loc, ap.Payload)})}
		}
		return noticeText{Body: agenttext.T(loc, "answer.approval.raised", agenttext.P{"to": ap.Payload.To})}
	case "declined":
		return noticeText{Body: agenttext.T(loc, "answer.approval.declined", nil)}
	case "failed":
		if o.Code == codeActionConcurrencyFull {
			return noticeText{Body: agenttext.T(loc, "answer.approval.full", agenttext.P{"running": o.Running, "max": o.Max})}
		}
		if why := approvalFailureWords(loc, o.Code); why != "" {
			return noticeText{Body: agenttext.T(loc, "answer.approval.failed_reason", agenttext.P{"reason": why})}
		}
		return noticeText{Body: agenttext.T(loc, "answer.approval.failed", nil)}
	}
	return noticeText{}
}

// approvalStartGoal 取开成员这条审批里请求的目的，当对话还没有标题时拿来给开出的成员起个名字。
func approvalStartGoal(ap actionApproval) string {
	if st := ap.Payload.Start; st != nil {
		return st.Goal
	}
	return ""
}

// approvalFailureWords 把执行失败的内部码换成用户能懂的话；查不到返回空，调用方只说「这次没能执行」。
func approvalFailureWords(loc agenttext.Locale, code string) string {
	key := ""
	switch code {
	case "request_unavailable":
		key = "answer.approval.fail.request_unavailable"
	case "action_has_no_host":
		key = "answer.approval.fail.action_has_no_host"
	case "session_ended":
		key = "answer.approval.fail.session_ended"
	case "dispatch_not_started":
		key = "answer.approval.fail.dispatch_not_started"
	case "unknown_approval", "orphan", "invalid_approval":
		key = "answer.approval.fail.invalid"
	case "invalid_concurrency":
		key = "answer.approval.fail.invalid_concurrency"
	}
	if key == "" {
		return ""
	}
	return agenttext.T(loc, key, nil)
}

// ── 生成一条给用户的决定 ──────────────────────────────────────────────────────

func approvalDecisionID(owner, caller, key string) string {
	sum := sha256.Sum256([]byte("approval\x00" + owner + "\x00" + caller + "\x00" + key))
	return approvalIDPrefix + hex.EncodeToString(sum[:])[:30]
}

// createApprovalDecision 落库并推给用户：待办 + 「等你决定」里的一条（幂等：同一个号已经有就回已有的那条）。
func (a *App) createApprovalDecision(ctx context.Context, owner string, host Session, id string, ap actionApproval, question, detail string) (AgentDecision, error) {
	if a.decisions == nil || a.actionGrants == nil {
		return AgentDecision{}, errors.New("request_unavailable")
	}
	ap.DecisionID, ap.Owner, ap.CreatedAt = id, owner, time.Now().UTC()
	req := wire.ReviewRequest{
		ReqID: id, MachineID: host.MachineID, SessionID: host.ID, Question: question, Context: detail,
		Options: relayChoiceLabels("approval"), Persistent: true, ExpireAfterMs: approvalTTL.Milliseconds(),
	}
	now := ap.CreatedAt
	req.CreatedAt = &now
	expires := now.Add(approvalTTL)
	d := AgentDecision{
		ID: id, Owner: owner, MachineID: req.MachineID, SessionID: host.ID, Question: question,
		Context: detail, Options: req.Options, Persistent: true, CreatedAt: now, ExpiresAt: &expires,
		Status: decisionPending, TaskID: ap.TaskID,
	}
	if ap.Payload.Initiator != nil && ap.Payload.Initiator.Kind != "session" {
		d.AskerCredential = ap.Payload.Initiator.ID
	}
	d, inserted, err := a.createApprovalRows(ctx, d, ap)
	if err != nil {
		if err.Error() == "idempotency_key_reused" {
			return AgentDecision{}, err
		}
		return AgentDecision{}, errors.New("request_unavailable")
	}
	a.actionGrants.invalidateApprovalCA2(id)
	a.broadcastDecision(owner, d)
	a.emitDecisionEvent(owner, d, sessiontools.EventDecisionRequested)
	if !inserted {
		markToolReplay(ctx, d.CreatedAt)
		return d, nil
	}
	if ap.Payload.UploadID != "" {
		a.pinDocUpload(owner, ap.Payload.UploadID, expires)
	}
	a.reviews.Add(req, host.Agent)
	if host.ID != "" {
		a.streamToWeb(host.ID, wire.TypeReviewRequest, req)
	}
	a.emitAttention(attentionEmission{accountID: owner, session: host, kind: AttentionReview, notifType: "review.request", eventID: id})
	a.broadcastFleet()
	a.audit.Log(AuditEntry{Kind: AuditReviewRequest, Actor: owner, MachineID: host.MachineID, SessionID: host.ID, Target: id, Result: "pending", Detail: "approval=" + ap.Kind + " task=" + ap.TaskID})
	return d, nil
}

func (a *App) createApprovalRows(ctx context.Context, d AgentDecision, ap actionApproval) (AgentDecision, bool, error) {
	store := a.actionGrants
	switch decisions := a.decisions.(type) {
	case *memAgentDecisionStore:
		decisions.mu.Lock()
		defer decisions.mu.Unlock()
		store.mu.Lock()
		defer store.mu.Unlock()
		if existing, ok := decisions.rows[d.ID]; ok {
			prior, found := store.approvals[d.ID]
			return cloneDecision(existing), false, checkApprovalReplay(d.Owner, ap, prior, found)
		}
		if store.approvals == nil {
			store.approvals = make(map[string]actionApproval)
		}
		store.approvals[d.ID] = ap
		decisions.rows[d.ID] = cloneDecision(d)
		return d, true, nil
	case *mysqlAgentDecisionStore:
		if store.db == nil || store.db != decisions.pg.db {
			return AgentDecision{}, false, errors.New("request_unavailable")
		}
		return store.insertApprovalDecision(ctx, d, ap)
	default:
		return AgentDecision{}, false, errors.New("request_unavailable")
	}
}

func checkApprovalReplay(owner string, requested, prior actionApproval, found bool) error {
	if !found || prior.Owner != owner {
		return errors.New("request_unavailable")
	}
	if prior.Kind != requested.Kind || prior.Payload.Fingerprint != requested.Payload.Fingerprint {
		return errors.New("idempotency_key_reused")
	}
	return nil
}

// approvalToolResult 是交给智能体的返回：待用户决定 / 已有结果。
func (a *App) approvalToolResult(t AgentTask, d AgentDecision, hint string) map[string]any {
	out := map[string]any{
		"status": "user_decision_required", "decisionId": d.ID, "actionId": t.ID, "decisionStatus": d.Status, "hint": hint,
	}
	if d.ExpiresAt != nil {
		out["expiresAt"] = d.ExpiresAt
	}
	if ap, ok := a.approvalOf(d.ID); ok {
		out["running"], out["maxConcurrent"] = ap.Payload.Running, ap.Payload.Max
		if ap.Outcome != nil {
			out["outcome"] = ap.Outcome
			if approvalCanRetry(ap.Outcome) {
				out["hint"] = approvalRetryHint()
			}
			switch ap.Outcome.Status {
			case "started":
				out["status"] = "started"
				out["sessionId"] = ap.Outcome.SessionID
			case "applied", "declined", "failed", "expired", "withdrawn":
				out["status"] = ap.Outcome.Status
			}
		} else if d.Status != decisionPending {
			out["status"] = "settling"
		}
	}
	return out
}

// approvalRetryHint：用户已经同意、执行却因为可以重试的原因没成的卡，告诉发起方凭原卡重试，不必再请用户批一次。
func approvalRetryHint() string { return agenttext.T(agenttext.ZH, "approval.retry_hint", nil) }

var approvalWaitHint = agenttext.T(agenttext.ZH, "approval.tool.wait_hint", nil)

// requestRaiseApproval：智能体想把上限调高，生成给用户的决定（同一件事已经在等就回同一条）。
func (a *App) requestRaiseApproval(ctx context.Context, c agentCredential, t AgentTask, id string, input consentInput, from, to int) (any, error) {
	if _, ok := a.sessions.Get(t.MainSessionID); !ok {
		return nil, hintedError{code: "action_has_no_host", hint: "这个会话现在没有主持的对话，没法把请求转给用户；让用户在云鸢会话页直接调整。"}
	}
	load, loadErr := a.actionLoad(ctx, t, "")
	if loadErr != nil {
		return nil, loadErr
	}
	running := load.Total()
	ap := actionApproval{TaskID: t.ID, Kind: approvalRaiseLimit, Payload: actionApprovalPayload{
		Kind: approvalRaiseLimit, TaskID: t.ID, ActionTitle: t.Title, Host: callerSessionOf(c), From: from, To: to, Running: running, Max: from,
	}}
	question := fmt.Sprintf("会话「%s」想把同时在跑的成员上限从 %d 个成员调到 %d 个成员（现在在跑 %d 个成员）。同意吗？", trimLine(t.Title), from, to, running)
	preview := map[string]any{"actionId": t.ID, "running": running, "from": from, "to": to}
	return a.createConsent(ctx, c, id, input, ap, nil, preview, question, "")
}

// requestStartApproval：行动主对话想开成员，但需要用户逐个决定。
func (a *App) requestStartApproval(ctx context.Context, c agentCredential, t AgentTask, run sessionToolArgs, clientKey string, running, max int) (any, error) {
	caller := callerSessionOf(c)
	host, ok := a.sessions.Get(caller)
	if !ok {
		return nil, errors.New("not_found")
	}
	id := approvalDecisionID(t.Owner, caller, clientKey)
	machineName := run.MachineID
	if m, found := a.registry.Get(run.MachineID); found {
		machineName = machineLabel(m)
	}
	containerName := ""
	if run.ContainerID != "" {
		v, err := a.Operations().store.get(ctx, c.Owner, run.ContainerID)
		if err != nil {
			return nil, err
		}
		containerName = v.Name
		machineName = ""
	}
	stored := run
	stored.Key = "" // 执行时按决定号另派幂等键
	ap := actionApproval{TaskID: t.ID, Kind: approvalStartMember, Payload: actionApprovalPayload{
		Kind: approvalStartMember, TaskID: t.ID, ActionTitle: t.Title, Host: caller, Start: &stored, MachineName: machineName, ContainerName: containerName,
		Running: running, Max: max,
	}}
	goal := cleanGoal(run.Goal)
	targetName := machineName
	if containerName != "" {
		targetName = containerName
	}
	question := fmt.Sprintf("会话「%s」想在「%s」上开一个 %s 成员", trimLine(t.Title), targetName, run.Agent)
	if run.Standalone {
		question = agenttext.T(agenttext.ZH, "approval.start.standalone", agenttext.P{"action": trimLine(t.Title), "machine": targetName, "agent": run.Agent})
	}
	if goal != "" {
		question += "：" + goal
	}
	if run.Standalone {
		question += agenttext.T(agenttext.ZH, "approval.start.standalone_consent", nil)
	} else {
		question += fmt.Sprintf("。现在在跑 %d 个成员，上限 %d 个成员。同意吗？", running, max)
	}
	detail := fmt.Sprintf("目录：%s", run.Workspace)
	if run.Model != "" {
		detail += "\n模型：" + a.shownModel(ctx, t.Owner, run.MachineID, run.Agent, run.Model)
	}
	if run.Effort != "" {
		detail += "\n思考深度：" + run.Effort
	}
	if consent, ok := ctx.Value(startConsentKey{}).(startConsent); ok {
		defaults, err := a.actionGrants.getDefaults(ctx, t.Owner)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		ap.Payload.DefaultsRevision = &defaults.Revision
		ap.Payload.MachineIDs = []string{run.MachineID}
		ap.Payload.Subject = t.Title
		preview := map[string]any{"actionId": t.ID, "running": running, "maxConcurrent": max, "agent": run.Agent, "machineId": run.MachineID}
		return a.createConsent(ctx, c, consent.id, consent.input, ap, stored, preview, question, detail)
	}
	d, err := a.createApprovalDecision(ctx, t.Owner, host, id, ap, question, detail)
	if err != nil {
		return nil, err
	}
	return a.approvalToolResult(t, d, approvalWaitHint), nil
}

// ── 用户答复之后 ──────────────────────────────────────────────────────────────

// settleApprovalDecision 在一条决定结束（答复 / 撤下 / 到期）时调用：只有用户本人同意才执行，其余只记下结果。
// 待决项的结束和审批认领各用一次 CAS。
func (a *App) settleApprovalDecision(ctx context.Context, d AgentDecision) {
	if !isApprovalRef(d.ID) || a.actionGrants == nil {
		return
	}
	ap, ok := a.approvalOf(d.ID)
	if !ok {
		// 查不到记录也必须告诉用户「同意过、但没执行」：不再静默 return（EF §E1 缺陷 1）。
		a.settleMissingApproval(ctx, d)
		return
	}
	if ap.SettledAt != nil {
		return
	}
	// 起成员最多要等 daemon 回执十来秒：不能用答复请求那条只有几秒的上下文，否则命令日志写不回去。
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
	defer cancel()
	a.runApproval(runCtx, d, ap, false)
}

// settleMissingApproval 给「用户同意了、但审批记录查不到」的卡记下失败结局。
// 号长 ≤ 64 才新建一行（列就是 VARCHAR(64)）；更长的连行都写不了，只记日志与审计，不让用户继续等一个不会发生的结果。
func (a *App) settleMissingApproval(ctx context.Context, d AgentDecision) {
	outcome := actionApprovalOutcome{At: time.Now().UTC()}
	switch {
	case d.Status == decisionExpired:
		outcome.Status = "expired"
	case d.Status == decisionWithdrawn:
		outcome.Status = "withdrawn"
	case d.Status == decisionAnswered && d.ResolvedBy == decisionByUser && relayChoiceIs(d, "approval.approve"):
		outcome.Status, outcome.Code = "failed", "approval_missing"
	default:
		outcome.Status = "declined"
	}
	if len(d.ID) <= 64 {
		ap := actionApproval{DecisionID: d.ID, Owner: d.Owner, TaskID: d.TaskID, Kind: "missing", CreatedAt: time.Now().UTC()}
		if err := a.actionGrants.putApproval(ctx, ap); err == nil {
			_, _ = a.actionGrants.settleApproval(ctx, d.ID, outcome)
		}
	}
	a.log.Warn("relay: 审批记录缺失，按用户实际结局记下未执行",
		zap.String("decision", d.ID), zap.Int("idLen", len(d.ID)), zap.String("owner", d.Owner))
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: d.Owner, SessionID: d.SessionID, Target: d.ID,
		Result: outcome.Status, Detail: "task=" + d.TaskID + " kind=unknown code=approval_missing len=" + fmt.Sprintf("%d", len(d.ID))})
}

// approvalRetryable 按结局码判断能不能重试：权限 / 校验 / 找不到记录一类是确定性失败，重试只会再失败一次。
func approvalRetryable(code string) bool {
	switch code {
	case "machine_offline", "machine_upgrading", "storage_unavailable", "relay_busy":
		return true
	}
	return false
}

func (a *App) runApproval(ctx context.Context, d AgentDecision, ap actionApproval, sweep bool) {
	outcome := actionApprovalOutcome{At: time.Now().UTC()}
	switch {
	case d.Status == decisionExpired:
		outcome.Status = "expired"
	case d.Status == decisionWithdrawn:
		outcome.Status = "withdrawn"
	case d.Status != decisionAnswered || d.ResolvedBy != decisionByUser || !relayChoiceIs(d, "approval.approve"):
		outcome.Status = "declined"
	default:
		if ap.Outcome == nil {
			claimed, err := a.actionGrants.claimApprovalAttempt(ctx, d.ID, 1, false)
			if err != nil || !claimed {
				return
			}
			ap.Outcome = &actionApprovalOutcome{Status: "applying", Attempt: 1}
			sweep = false
		} else {
			// The normal answer path may execute only after winning the first
			// execution claim (CAS above). If an outcome already exists another
			// path (the sweep or an earlier answer) owns it; return without
			// calling the tool again. Retry and reconcile have their own paths.
			if !sweep {
				return
			}
			claimed, err := a.actionGrants.claimApprovalReconcile(ctx, ap)
			if err != nil || !claimed {
				return
			}
			if !approvalDefinition(ap.Kind).Idempotent || ap.Kind == approvalMachineUpdate && ap.Payload.Variant == "skip" {
				outcome.Status, outcome.Retryable = "unknown", true
				a.finishApprovalOutcome(ctx, d, ap, outcome, true)
				return
			}
		}
		var settle bool
		outcome, settle = a.executeConsent(ctx, d, ap, sweep)
		if !settle {
			return
		}
	}
	a.finishApprovalOutcome(ctx, d, ap, outcome, sweep)
}

type approvalKindDef struct {
	Idempotent bool
	Run        func(*App, context.Context, AgentDecision, actionApproval) (actionApprovalOutcome, bool)
	Reconcile  func(*App, context.Context, AgentDecision, actionApproval) (actionApprovalOutcome, bool)
}

func approvalDefinition(kind string) approvalKindDef {
	switch kind {
	case approvalRaiseLimit:
		return approvalKindDef{Run: knownApprovalResult((*App).executeRaiseApproval), Reconcile: (*App).reconcileRaiseApproval}
	case approvalDefaultsWiden:
		return approvalKindDef{Run: knownApprovalResult((*App).executeDefaultsApproval), Reconcile: (*App).reconcileDefaultsApproval}
	case approvalGroupAddMember:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).groupApprovalExecute), Reconcile: (*App).reconcileGroupApproval}
	case approvalDispatchGrant:
		return approvalKindDef{Run: knownApprovalResult((*App).executeDispatchGrantApproval), Reconcile: (*App).reconcileDispatchGrantApproval}
	case approvalActionLaunch:
		return approvalKindDef{Idempotent: true, Run: (*App).executeActionStartApproval, Reconcile: (*App).reconcileActionStartApproval}
	case approvalActionResume:
		return approvalKindDef{Idempotent: true, Run: (*App).executeActionStartApproval, Reconcile: (*App).reconcileActionStartApproval}
	case approvalMachineRestart:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).executeRestartApproval), Reconcile: (*App).reconcileRestartApproval}
	case approvalMachineUpdate:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).executeMachineUpdateApproval), Reconcile: (*App).reconcileMachineUpdateApproval}
	case approvalMachineSettings:
		return approvalKindDef{Run: knownApprovalResult((*App).executeMachineSettingsApproval), Reconcile: (*App).reconcileMachineSettingsApproval}
	case approvalAgentInstall:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).executeAgentInstallApproval), Reconcile: (*App).reconcileAgentInstallApproval}
	case approvalDispatchPolicy:
		return approvalKindDef{Run: knownApprovalResult((*App).executeDispatchPolicyApproval), Reconcile: (*App).reconcileDispatchPolicyApproval}
	case approvalCompanionStart:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).executeCompanionStartApproval), Reconcile: (*App).reconcileCompanionStartApproval}
	case approvalActionEnd:
		return approvalKindDef{Run: knownApprovalResult((*App).executeActionEndApproval), Reconcile: (*App).reconcileActionEndApproval}
	case approvalActionHandoff:
		return approvalKindDef{Idempotent: true, Run: (*App).executeHandoffApproval, Reconcile: (*App).reconcileHandoffApproval}
	case approvalSessionStart:
		return approvalKindDef{Idempotent: true, Run: (*App).executeSessionStartApproval, Reconcile: (*App).reconcileSessionStartApproval}
	case approvalSessionClose:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).executeSessionControlApproval), Reconcile: (*App).reconcileSessionControlApproval}
	case approvalSessionRemove:
		return approvalKindDef{Idempotent: true, Run: knownApprovalResult((*App).executeSessionControlApproval), Reconcile: (*App).reconcileSessionControlApproval}
	case approvalActionAdopt:
		return approvalKindDef{Run: knownApprovalResult((*App).executeActionAdoptApproval), Reconcile: (*App).reconcileActionAdoptApproval}
	case approvalBotDelete:
		return approvalKindDef{Run: knownApprovalResult((*App).executeBotDeleteApproval), Reconcile: (*App).reconcileBotDeleteApproval}
	case approvalBotWrite:
		return approvalKindDef{Run: knownApprovalResult((*App).executeBotWriteApproval), Reconcile: (*App).reconcileBotWriteApproval}
	case approvalSSHServer:
		return approvalKindDef{Run: knownApprovalResult((*App).executeSSHServerApproval), Reconcile: (*App).reconcileSSHServerApproval}
	case approvalDossierChange:
		return approvalKindDef{Run: knownApprovalResult((*App).executeDossierChangeApproval), Reconcile: (*App).reconcileDossierChangeApproval}
	case approvalAuthzRevoke:
		return approvalKindDef{Run: knownApprovalResult((*App).executeAuthzRevokeApproval), Reconcile: (*App).reconcileAuthzRevokeApproval}
	case approvalMachinePurpose:
		return approvalKindDef{Run: knownApprovalResult((*App).executeMachinePurposeApproval), Reconcile: (*App).reconcileMachinePurposeApproval}
	case approvalAppAction:
		// Not idempotent: if the process exits mid-execution the sweep records
		// unknown and never runs it again.
		return approvalKindDef{Run: knownApprovalResult((*App).executeAppActionApproval)}
	case approvalStartMember:
		return approvalKindDef{
			Idempotent: true,
			Run: func(a *App, ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
				return a.executeStartApproval(ctx, d, ap, false)
			},
			Reconcile: func(a *App, ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
				if ap.Payload.Start == nil {
					return actionApprovalOutcome{Status: "failed", Code: "invalid_approval"}, true
				}
				run := *ap.Payload.Start
				run.Key = "approval-start:" + d.ID
				return a.reconcileStartApproval(ctx, d, ap, run)
			},
		}
	}
	return approvalKindDef{}
}

func knownApprovalResult(run func(*App, context.Context, AgentDecision, actionApproval) actionApprovalOutcome) func(*App, context.Context, AgentDecision, actionApproval) (actionApprovalOutcome, bool) {
	return func(a *App, ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
		return run(a, ctx, d, ap), true
	}
}

func (a *App) executeConsent(ctx context.Context, d AgentDecision, ap actionApproval, reconcile bool) (actionApprovalOutcome, bool) {
	def := approvalDefinition(ap.Kind)
	if def.Run == nil {
		return actionApprovalOutcome{Status: "failed", Code: "unknown_approval"}, true
	}
	if reconcile {
		if def.Reconcile == nil {
			return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
		}
		return def.Reconcile(a, ctx, d, ap)
	}
	if ap.Payload.App != nil {
		ctx = withSessionToolAgent(ctx, approvalCaller(d, ap))
	}
	if err := a.checkApprovalInitiator(ctx, ap); err != nil {
		return approvalFailure(err), true
	}
	return def.Run(a, ctx, d, ap)
}

type frozenAppAction struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
	Key  string          `json:"key,omitempty"`
}

// appActionExecutionKey marks the context of an approved application card
// while its frozen write runs. Tools must not create another consent card
// there: any new card would be an orphan after the outer card is marked stale.
type appActionExecutionKey struct{}

func (a *App) executeAppActionApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	out := actionApprovalOutcome{At: time.Now().UTC()}
	frozen, err := decodeFrozenApproval[frozenAppAction](ap)
	if err != nil {
		return approvalFailure(err)
	}
	info := ap.Payload.App
	if info == nil || info.InstallID == "" {
		out.Status, out.Code = "failed", "invalid_approval"
		return out
	}
	install, err := a.addons.getInstall(ctx, info.InstallID)
	if err != nil {
		out.Status, out.Code = "failed", wire.AppErrUnavailable
		return out
	}
	entry, ok := appWriteTable[frozen.Tool]
	if !ok || entry.run == nil {
		out.Status, out.Code = "failed", wire.AppErrToolUndeclared
		return out
	}
	identity := appIdentityOf(install)
	call := appWriteCall{actor: d.Owner, app: identity, tool: frozen.Tool, args: frozen.Args, key: frozen.Key}
	ctx = context.WithValue(ctx, appActionExecutionKey{}, true)
	result, err := a.callAppWriteRun(ctx, d.Owner, identity, info.Permission, info.Title, info.ThirdParty, entry, call, false)
	if errors.Is(err, errAppMustAsk) {
		out.Status, out.Code = "failed", "preview_stale"
		return out
	}
	if err != nil {
		return approvalFailure(errors.New(appCallErrorCode(err)))
	}
	if ownID, needsOwn := appOwnCardDecisionID(result); needsOwn {
		if ownID != "" && ownID != d.ID {
			_, _, _ = a.finishDecision(context.WithoutCancel(ctx), d.Owner, ownID, decisionWithdrawn, "", decisionByAsker, "relay")
		}
		out.Status, out.Code = "failed", "preview_stale"
		return out
	}
	out.Status, out.Receipt = "applied", map[string]string{}
	return out
}

func appApprovalDoneReply(d AgentDecision, o actionApprovalOutcome) wire.AppCallReply {
	receipt := o.Receipt
	if receipt == nil {
		receipt = map[string]string{}
	}
	result, _ := json.Marshal(map[string]any{"decisionId": d.ID, "receipt": receipt})
	return wire.AppCallReply{Status: "done", Result: result}
}

func (a *App) appApprovalReply(d AgentDecision, ap actionApproval) wire.AppCallReply {
	if ap.Outcome != nil {
		o := *ap.Outcome
		switch o.Status {
		case "applied", "started":
			return appApprovalDoneReply(d, o)
		case "applying":
			return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallInProgress}
		case "declined", "withdrawn":
			return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallRejected}
		case "expired":
			return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallExpired}
		case "unknown":
			return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallUnknown}
		case "failed":
			code := o.Code
			if code == "" {
				code = "mcp_tool_failed"
			}
			reply := wire.AppCallReply{Status: "failed", Code: code}
			if code == wire.AppErrPermissionRequired && ap.Payload.App != nil {
				reply.Result = appFailureResult(addonProblem{Code: code, Permission: ap.Payload.App.Permission})
			}
			return reply
		}
	}
	switch d.Status {
	case decisionPending:
		return appNeedsConfirmationReply(d.ID)
	case decisionWithdrawn:
		return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallRejected}
	case decisionExpired:
		return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallExpired}
	case decisionAnswered:
		if d.ResolvedBy == decisionByUser && relayChoiceIs(d, "approval.approve") {
			return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallInProgress}
		}
		return wire.AppCallReply{Status: "failed", Code: wire.AppErrCallRejected}
	}
	return wire.AppCallReply{Status: "failed", Code: "mcp_tool_failed"}
}

func (a *App) finishApprovalOutcome(ctx context.Context, d AgentDecision, ap actionApproval, outcome actionApprovalOutcome, sweep bool) {
	if outcome.At.IsZero() {
		outcome.At = time.Now().UTC()
	}
	if outcome.SessionID != "" && outcome.Receipt == nil {
		outcome.Receipt = map[string]string{"sessionId": outcome.SessionID}
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var changed bool
	var err error
	if ap.Outcome != nil && ap.Outcome.Status == "applying" {
		outcome.Attempt = ap.Outcome.Attempt
		changed, err = a.actionGrants.replaceApprovalOutcome(persistCtx, ap.DecisionID, outcome)
	} else {
		changed, err = a.actionGrants.settleApproval(persistCtx, d.ID, outcome)
	}
	if err != nil {
		a.log.Warn("relay: 记下待用户决定的操作结果失败", zap.String("decision", d.ID), zap.Error(err))
		return
	}
	if !changed {
		return
	}
	if ap.Payload.UploadID != "" && !approvalCanRetry(&outcome) {
		a.dropDocUpload(d.Owner, ap.Payload.UploadID)
	}
	a.auditApprovalAppWrite(ap, outcome)
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: d.Owner, SessionID: d.SessionID, Target: d.ID, Result: "approval_" + outcome.Status,
		Detail: fmt.Sprintf("task=%s kind=%s code=%s session=%s", ap.TaskID, ap.Kind, outcome.Code, outcome.SessionID)})
	a.broadcastDecision(d.Owner, d)
	if !d.selfWithdrawn() {
		a.emitDecisionEvent(d.Owner, d, sessiontools.EventDecisionSettled, outcome)
	}
	if sweep {
		a.deliverDecisionDirect(d)
	}
}

func (a *App) executeRaiseApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	out := actionApprovalOutcome{At: time.Now().UTC()}
	t, err := a.liveOwnedTask(ctx, d.Owner, ap.TaskID)
	if err != nil {
		out.Status, out.Code = "failed", approvalErrCode(err)
		return out
	}
	if !validActionConcurrency(ap.Payload.To) {
		out.Status, out.Code = "failed", "invalid_concurrency"
		return out
	}
	if err := a.setActionConcurrency(ctx, t, ap.Payload.To, "user:decision:"+d.ID, ap.Payload.From); err != nil {
		out.Status, out.Code = "failed", approvalErrCode(err)
		return out
	}
	out.Status, out.Max = "applied", ap.Payload.To
	return out
}

func (a *App) reconcileRaiseApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	current, _, err := a.actionGrants.limitOf(ctx, ap.TaskID)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if current == ap.Payload.To {
		return actionApprovalOutcome{Status: "applied", Max: current}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

func (a *App) reconcileDefaultsApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	current, err := a.actionGrants.getDefaults(ctx, d.Owner)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if (ap.Payload.Mode == "" || ap.Payload.Mode == current.ApprovalMode) &&
		(ap.Payload.To == 0 || ap.Payload.To == current.MaxConcurrent) {
		return actionApprovalOutcome{Status: "applied", Max: current.MaxConcurrent}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

// executeStartApproval 执行「用户同意开成员」。settle=false：结果还不确定，不记结果、留给对账。
func (a *App) executeStartApproval(ctx context.Context, d AgentDecision, ap actionApproval, sweep bool) (actionApprovalOutcome, bool) {
	out := actionApprovalOutcome{At: time.Now().UTC()}
	if ap.Payload.Start == nil {
		out.Status, out.Code = "failed", "invalid_approval"
		return out, true
	}
	if ap.Payload.DefaultsRevision != nil {
		defaults, err := a.actionGrants.getDefaults(ctx, d.Owner)
		if err != nil {
			return approvalFailure(errors.New("storage_unavailable")), true
		}
		if defaults.Revision != *ap.Payload.DefaultsRevision {
			return approvalFailure(errors.New("preview_stale")), true
		}
		ctx = context.WithValue(ctx, approvalDefaultsKey{}, defaults)
	}
	t, err := a.liveOwnedTask(ctx, d.Owner, ap.TaskID)
	if err != nil {
		out.Status, out.Code = "failed", approvalErrCode(err)
		return out, true
	}
	run := *ap.Payload.Start
	run.Key = "approval-start:" + d.ID
	// 记作哪个会话派的：提出请求的主对话；它已经不在这条行动里了（结束、被移除、交接后成了前任）就记此刻的主对话，
	// 不能让开出来的成员因为找不到派发者而游离在行动之外。
	host := ap.Payload.Host
	if hs, found := a.sessions.Get(host); !found || hs.TaskID != t.ID || hs.TaskRole == taskRoleFormer {
		host = t.MainSessionID
	}
	if _, found := a.sessions.Get(host); !found {
		out.Status, out.Code = "failed", "action_has_no_host"
		return out, true
	}
	cred := agentCredential{ID: "session:" + host, Owner: d.Owner}
	runCtx := withDispatchResolved(withSessionToolAgent(ctx, cred))
	res, err := a.sessionCommands.run(runCtx, d.Owner, sessiontools.Start, run, func() (any, error) {
		if run.Standalone {
			return a.executeSessionToolWrite(runCtx, d.Owner, sessiontools.Start, run)
		}
		return a.startMemberUnderLimit(runCtx, t, run, host, "user_decision")
	})
	// A processing claim has no outcome yet; only a sweep may reconcile it.
	if err != nil && approvalErrCode(err) != codeCommandInProgress {
		out = approvalFailure(err)
		var full hintedError
		if errors.As(err, &full) && full.code == codeActionConcurrencyFull {
			load, _ := a.actionLoad(ctx, t, "")
			out.Running, out.Max = load.Total(), a.actionMaxConcurrent(ctx, t.ID)
		}
		return out, true
	}
	m := decodeJournalResult(res)
	if starting, _ := m["containerStarting"].(bool); starting {
		out.Status = "applied"
		return out, true
	}
	sid, _ := m["sessionId"].(string)
	switch status, _ := m["status"].(string); status {
	case "started":
		if sid != "" {
			out.Status, out.SessionID = "started", sid
			return out, true
		}
	case "ended":
		out.Status, out.Code = "failed", "session_ended"
		return out, true
	}
	// command_in_progress 认领、dispatch_unconfirmed 等未知结果：第一次不下结论；清扫时按数据库对账。
	if !sweep {
		return out, false
	}
	return a.reconcileStartApproval(ctx, d, ap, run)
}

func (s *actionGrantStore) claimApprovalReconcile(ctx context.Context, ap actionApproval) (bool, error) {
	var won bool
	write := func(ctx context.Context) error {
		now := time.Now().UTC()
		if s.db != nil {
			result, err := s.db.ExecContext(ctx, `UPDATE action_approvals
				SET outcome_json=JSON_SET(outcome_json,'$.at',?)
				WHERE decision_id=? AND JSON_UNQUOTE(JSON_EXTRACT(outcome_json,'$.status'))='applying'
				  AND COALESCE(JSON_EXTRACT(outcome_json,'$.attempt')+0,0)=?
				  AND JSON_UNQUOTE(JSON_EXTRACT(outcome_json,'$.at'))=?`,
				now.Format(time.RFC3339Nano), ap.DecisionID, ap.Outcome.Attempt, ap.Outcome.At.UTC().Format(time.RFC3339Nano))
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			won = count == 1
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		current, exists := s.approvals[ap.DecisionID]
		if exists && current.Outcome != nil && current.Outcome.Status == "applying" &&
			current.Outcome.Attempt == ap.Outcome.Attempt && current.Outcome.At.Equal(ap.Outcome.At) {
			next := *current.Outcome
			next.At = now
			current.Outcome = &next
			s.approvals[ap.DecisionID] = current
			won = true
		}
		return nil
	}
	if s.approvalEntity != nil {
		err := s.approvalEntity.Write(ctx, ap.DecisionID, write)
		return won, err
	}
	err := write(ctx)
	return won, err
}

// reconcileStartApproval 对账一个「同意了、但派发结果不确定」的开成员：按稳定的会话号看数据库——
// 会话在跑 → started；会话已结束 → 失败；占位已围栏 → 确认没起来（失败，并撤掉命令认领）；
// 占位还在等回执 → 继续等；既没有会话也没有占位（认领之后、派发之前进程就退出了）且已过了宽限 → 撤掉认领重新执行一次。
func (a *App) reconcileStartApproval(ctx context.Context, d AgentDecision, ap actionApproval, run sessionToolArgs) (actionApprovalOutcome, bool) {
	out := actionApprovalOutcome{At: time.Now().UTC()}
	sid := sessionCommandSessionID(d.Owner, run.Key)
	if exists, running := a.sessionRowState(ctx, sid); exists {
		if running {
			out.Status, out.SessionID = "started", sid
		} else {
			out.Status, out.Code = "failed", "session_ended"
		}
		return out, true
	}
	r, found, err := a.actionGrants.reservationOf(ctx, sid)
	if err != nil {
		return out, false
	}
	switch {
	case found && r.State == reservationFenced:
		_ = a.sessionCommands.forget(ctx, sessionCommandID(d.Owner, run.Key))
		out.Status, out.Code = "failed", "dispatch_not_started"
		return out, true
	case found:
		return out, false
	}
	// 没有占位：认领了命令、却没走到占位——派发根本没发生。宽限之后撤掉认领，重新执行（会话号稳定，不会双起）。
	if time.Since(ap.CreatedAt) < 2*approvalSweepAfter {
		return out, false
	}
	if err := a.checkApprovalInitiator(ctx, ap); err != nil {
		return approvalFailure(err), true
	}
	if err := a.sessionCommands.forget(ctx, sessionCommandID(d.Owner, run.Key)); err != nil {
		return actionApprovalOutcome{}, false
	}
	return a.executeStartApproval(ctx, d, ap, false)
}

// sessionRowState：这个会话号在会话表里存不存在、是不是在跑（有库读库，没库读内存）。
func (a *App) sessionRowState(ctx context.Context, sid string) (exists, running bool) {
	return a.sessionRowStateCA2(ctx, sid)
}

// decodeJournalResult 把命令日志 / 执行返回的结果统一解成 map（journal 重放回的是 json.RawMessage，正常执行回 map）。
func decodeJournalResult(res any) map[string]any {
	switch v := res.(type) {
	case map[string]any:
		return v
	case json.RawMessage:
		var m map[string]any
		if json.Unmarshal(v, &m) == nil {
			return m
		}
	case []byte:
		var m map[string]any
		if json.Unmarshal(v, &m) == nil {
			return m
		}
	}
	return map[string]any{}
}

func approvalErrCode(err error) string {
	var h hintedError
	if errors.As(err, &h) {
		return h.code
	}
	return err.Error()
}

// 清扫的分页大小、一轮最多翻几页，以及「没有对应决定」的审批多久之后判为孤儿。
const approvalOrphanAfter = 10 * time.Minute

var (
	approvalSweepPage  = 100
	approvalSweepPages = 5
)

// sweepApprovals 补做「用户已答复、结果没记下」的决定，并对账不确定的开成员；命令幂等键保证仍只起一次。
// 按（创建时间, 决定号）游标分页往后翻：前面还在等用户答复的、没有决定的孤儿，都不会把后面已批准的挡住；
// 孤儿（审批已落库、决定没建出来，建立两步不在同一个事务里）超过宽限就收掉。
func (a *App) sweepApprovals(ctx context.Context) {
	if a.actionGrants == nil || a.decisions == nil {
		return
	}
	st := a.actionGrants
	for page := 0; page < approvalSweepPages; page++ {
		st.mu.Lock()
		afterAt, afterID := st.sweepAt, st.sweepID
		st.mu.Unlock()
		list, err := st.unsettledApprovals(ctx, time.Now().Add(-approvalSweepAfter), afterAt, afterID, approvalSweepPage)
		if err != nil {
			return
		}
		for _, ap := range list {
			if ap.Outcome != nil && ap.Outcome.Status == "applying" && time.Since(ap.Outcome.At) < 2*time.Minute {
				continue
			}
			d, found, err := a.decisions.GetDecision(ctx, ap.Owner, ap.DecisionID)
			switch {
			case err != nil:
			case !found:
				if time.Since(ap.CreatedAt) > approvalOrphanAfter {
					orphan := actionApprovalOutcome{Status: "failed", Code: "orphan", At: time.Now().UTC()}
					if changed, serr := st.settleApproval(ctx, ap.DecisionID, orphan); serr == nil && changed {
						a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: ap.Owner, Target: ap.DecisionID, Result: "approval_orphan", Detail: "task=" + ap.TaskID + " kind=" + ap.Kind})
					}
				}
			case d.pending():
			case ap.SettledAt != nil && ap.Outcome != nil && ap.Outcome.Status != "applying":
				if !d.selfWithdrawn() {
					a.emitDecisionEvent(d.Owner, d, decisionEventKind(d.Status))
					a.emitDecisionEvent(d.Owner, d, sessiontools.EventDecisionSettled, *ap.Outcome)
				}
			default:
				a.runApproval(ctx, d, ap, true)
			}
		}
		st.mu.Lock()
		if len(list) < approvalSweepPage {
			st.sweepAt, st.sweepID = time.Time{}, "" // 翻到头了，下一轮从头来
			st.mu.Unlock()
			return
		}
		last := list[len(list)-1]
		st.sweepAt, st.sweepID = last.CreatedAt, last.DecisionID
		st.mu.Unlock()
	}
}

// ── 起成员：占位 + 起 ─────────────────────────────────────────────────────────

// startMemberUnderLimit 在行动里真正起一个成员：先在锁里只读数据库数 + 写占位（满了就拒绝，不起任何东西），再走原来的起会话。
// run.Key 是已经派生好的幂等键；起失败（会话还没产生）要把占位还回去；回执没等到（dispatch_unconfirmed）占位继续占着，由对账收敛。
func (a *App) startMemberUnderLimit(ctx context.Context, t AgentTask, run sessionToolArgs, host, via string) (any, error) {
	if run.ContainerID == "" || run.MachineID != "" {
		var onlineErr error
		ctx, onlineErr = a.checkStartOnline(ctx, run.MachineID)
		if onlineErr != nil {
			return nil, onlineErr
		}
	}
	plannedID := sessionCommandSessionID(t.Owner, run.Key)
	// 设备用途：环境机 / 生产机不开新会话。占名额、写路的派出记录之前先拒绝；
	// 批准是后来才发生的，目标电脑的用途在预览和批准之间可能已经被改了。
	if code, msg := a.denyMachinePurpose(t.Owner, run.MachineID); (run.ContainerID == "" || run.MachineID != "") && code != "" {
		return nil, hintedError{code: code, hint: msg}
	}
	var ruleInfo laneRuleDispatchInfo
	load, max, attempt, ok, err := a.reserveMemberSlot(ctx, t, plannedID, run.MachineID, reservationKindStart, sessionDispatch{
		LaneSnapshot: run.LaneSnapshot, LaneOverrideReason: run.OverrideReason, BySession: host, Ref: strings.TrimSpace(run.Ref), Goal: cleanGoal(run.Goal), TaskID: t.ID, TaskRole: taskRoleMember, TaskLane: strings.TrimSpace(run.Lane),
	}, &ruleInfo)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, actionConcurrencyFullError(load.Total(), max)
	}
	if ruleInfo.Snapshot != nil {
		run.LaneSnapshot = ruleInfo.Snapshot
	}
	if snapshot := run.LaneSnapshot; snapshot != nil && snapshot.BriefVersion > 0 && snapshot.BriefPath != "" {
		run.Text = laneOpeningLine(t.ID, snapshot.BriefPath, snapshot.BriefVersion) + "\n" + run.Text
	} else if run.Lane != "" && t.Codename != "" {
		lane, found, e := a.dossier.GetLane(ctx, t.Owner, t.ID, run.Lane)
		if e != nil {
			if releaseErr := a.actionGrants.releaseReservation(ctx, plannedID, attempt); releaseErr != nil {
				return nil, releaseErr
			}
			return nil, e
		}
		if found && lane.Contract != nil && lane.Contract.BriefVersion > 0 && lane.BriefDoc != "" {
			run.Text = laneOpeningLine(t.ID, lane.BriefDoc, lane.Contract.BriefVersion) + "\n" + run.Text
		}
	}
	if run.ContainerID != "" {
		member := &ext.ContainerMemberStart{TaskOwner: t.Owner, TaskID: t.ID, Host: host, Lane: run.Lane, SessionID: plannedID, Attempt: attempt}
		ctx = context.WithValue(ctx, ext.ContainerMemberContextKey{}, member)
		r, found, e := a.actionGrants.reservationOf(ctx, plannedID)
		if e != nil || !found {
			a.containerSessions.QueueContainerMemberRelease(member)
			return nil, errors.New("request_unavailable")
		}
		r.Dispatch.ContainerID = run.ContainerID
		if e = a.actionGrants.updateReservationDispatch(ctx, plannedID, attempt, r.Dispatch); e != nil {
			a.containerSessions.QueueContainerMemberRelease(member)
			return nil, e
		}
	}
	run.dshAutoApproval = via == "auto"
	result, execErr := a.executeSessionToolWrite(ctx, t.Owner, sessiontools.Start, run)
	if execErr != nil {
		// Reservation/lane state was persisted above. An inner preflight proof
		// cannot certify that this entire command had no side effects.
		var unwritten unwrittenToolError
		if errors.As(execErr, &unwritten) {
			execErr = unwritten.cause
		}
		releaseErr := a.actionGrants.releaseReservation(ctx, plannedID, attempt)
		a.sessions.ForgetDispatch(plannedID)
		if releaseErr != nil && run.ContainerID != "" {
			member, _ := ctx.Value(ext.ContainerMemberContextKey{}).(*ext.ContainerMemberStart)
			a.containerSessions.QueueContainerMemberRelease(member)
			return nil, errors.Join(execErr, releaseErr)
		}
		if run.ContainerID != "" && releaseErr == nil {
			a.revertLaneDispatch(ctx, t, run.Lane, plannedID)
		}
		if isMachinePurposeError(execErr) {
			// 最终准入时用途被收紧：占位还回去（还不回去要如实报），路上记的「已派出」也撤回。
			if releaseErr != nil {
				a.log.Error("relay: 用途被收紧后还回成员占位失败", zap.String("session", plannedID), zap.Error(releaseErr))
				return nil, errors.Join(execErr, releaseErr)
			}
			a.revertLaneDispatch(ctx, t, run.Lane, plannedID)
		}
		return nil, execErr
	}
	sid := ""
	if m, isMap := result.(map[string]any); isMap {
		sid, _ = m["sessionId"].(string)
		m["approval"] = via
		running, starting := load.Running, load.Starting
		switch m["status"] {
		case "started":
			running++
		case "dispatch_unconfirmed":
			starting++
		}
		m["running"], m["starting"], m["maxConcurrent"] = running, starting, max
		if len(ruleInfo.Warnings) > 0 {
			existing, _ := m["warnings"].([]string)
			m["warnings"] = append(existing, ruleInfo.Warnings...)
		}
	}
	if m, ok := result.(map[string]any); ok && (m["status"] == "started" || m["status"] == "dispatch_unconfirmed") {
		if sid == "" {
			sid = plannedID
		}
		if err := a.recordRuleInjections(ctx, t, "lane:"+run.Lane, sid, ruleInfo.Block, ruleInfo.Snapshot); err != nil {
			a.log.Warn("rule injection event unavailable", zap.Error(err))
			existing, _ := m["warnings"].([]string)
			m["warnings"] = append(existing, "rules_event_unavailable")
		}
	}
	a.noteLaneProjectLinks(ctx, t, run, result)
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: t.Owner, SessionID: sid, MachineID: run.MachineID, Result: "used",
		Detail: fmt.Sprintf("task=%s via=%s caller=%s agent=%s load=%d max=%d", t.ID, via, host, run.Agent, load.Total()+1, max)})
	return result, nil
}

func laneOpeningLine(taskID, path string, version int) string {
	return agenttext.T(agenttext.ZH, "rules.lane_opening", agenttext.P{"action": taskID, "path": path, "version": version})
}

// trimLine 把一句话收成一行。
func trimLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// ── 重试（EF §E1）：只对 failed ∧ retryable 的审批重跑执行，CAS 保证并发只生效一次 ──────────────

func (s *actionGrantStore) claimApprovalAttempt(ctx context.Context, id string, attempt int, retry bool) (bool, error) {
	if s == nil || attempt < 1 {
		return false, errors.New("request_unavailable")
	}
	var claimed bool
	write := func(ctx context.Context) error {
		var err error
		claimed, err = s.rawClaimApprovalAttemptCA2(ctx, id, attempt, retry)
		return err
	}
	if s.approvalEntity != nil {
		err := s.approvalEntity.Write(ctx, id, write)
		return claimed, err
	}
	err := write(ctx)
	return claimed, err
}

func approvalCanRetry(outcome *actionApprovalOutcome) bool {
	return outcome != nil && outcome.Retryable && (outcome.Status == "failed" || outcome.Status == "unknown")
}

func (s *actionGrantStore) rawClaimApprovalAttemptCA2(ctx context.Context, id string, attempt int, retry bool) (bool, error) {
	outcome := actionApprovalOutcome{Status: "applying", Attempt: attempt, At: time.Now().UTC()}
	if s.db != nil {
		raw, _ := json.Marshal(outcome)
		res, err := s.db.ExecContext(ctx, `UPDATE action_approvals SET outcome_json=?, settled_at=NULL
			WHERE decision_id=? AND COALESCE(JSON_EXTRACT(outcome_json,'$.attempt')+0,0)=?
			  AND ((?=FALSE AND outcome_json IS NULL AND settled_at IS NULL)
			    OR (?=TRUE AND JSON_UNQUOTE(JSON_EXTRACT(outcome_json,'$.status')) IN ('failed','unknown')
			      AND JSON_EXTRACT(outcome_json,'$.retryable')=CAST('true' AS JSON)))`,
			raw, id, attempt-1, retry, retry)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ap, ok := s.approvals[id]
	if !ok {
		return false, nil
	}
	if retry {
		if !approvalCanRetry(ap.Outcome) || ap.Outcome.Attempt != attempt-1 {
			return false, nil
		}
	} else if attempt != 1 || ap.Outcome != nil || ap.SettledAt != nil {
		return false, nil
	}
	ap.Outcome, ap.SettledAt = &outcome, nil
	s.approvals[id] = ap
	return true, nil
}

func (s *actionGrantStore) replaceApprovalOutcome(ctx context.Context, id string, o actionApprovalOutcome) (bool, error) {
	var changed bool
	write := func(ctx context.Context) error {
		var err error
		changed, err = s.rawReplaceApprovalOutcomeCA2(ctx, id, o)
		return err
	}
	if s.approvalEntity != nil {
		err := s.approvalEntity.Write(ctx, id, write)
		return changed, err
	}
	err := write(ctx)
	return changed, err
}

func (s *actionGrantStore) rawReplaceApprovalOutcomeCA2(ctx context.Context, id string, o actionApprovalOutcome) (bool, error) {
	o.At = o.At.UTC()
	var settled any = o.At
	if o.Status == "applying" {
		settled = nil
	}
	if s.db != nil {
		raw, _ := json.Marshal(o)
		res, err := s.db.ExecContext(ctx, `UPDATE action_approvals SET outcome_json=?, settled_at=?
			WHERE decision_id=? AND JSON_UNQUOTE(JSON_EXTRACT(outcome_json,'$.status'))='applying'
			  AND COALESCE(JSON_EXTRACT(outcome_json,'$.attempt')+0,0)=?`, raw, settled, id, o.Attempt)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ap, ok := s.approvals[id]
	if !ok || ap.Outcome == nil || ap.Outcome.Status != "applying" || ap.Outcome.Attempt != o.Attempt {
		return false, nil
	}
	ap.Outcome, ap.SettledAt = &o, &o.At
	if o.Status == "applying" {
		ap.SettledAt = nil
	}
	s.approvals[id] = ap
	return true, nil
}

func (a *App) retryApproval(ctx context.Context, c agentCredential, decisionID string) (any, error) {
	if decisionID == "" || len(decisionID) > 160 {
		return nil, errInvalidArguments
	}
	d, found, err := a.decisions.GetDecision(ctx, c.Owner, decisionID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || !a.decisionMachineAllowed(c, d) {
		return nil, errors.New("decision_not_found")
	}
	ap, ok := a.approvalOf(d.ID)
	if !ok || !approvalCanRetry(ap.Outcome) || d.Status != decisionAnswered ||
		d.ResolvedBy != decisionByUser || !relayChoiceIs(d, "approval.approve") {
		return nil, errors.New("decision_not_retryable")
	}
	attempt := ap.Outcome.Attempt + 1
	claimed, err := a.actionGrants.claimApprovalAttempt(ctx, d.ID, attempt, true)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !claimed {
		return nil, errors.New("decision_not_retryable")
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
	defer cancel()
	unknown := ap.Outcome.Status == "unknown"
	ap.Outcome = &actionApprovalOutcome{Status: "applying", Attempt: attempt}
	outcome, settle := a.executeConsent(runCtx, d, ap, unknown)
	if unknown && settle && outcome.Status == "unknown" && approvalDefinition(ap.Kind).Reconcile != nil {
		outcome, settle = a.executeConsent(runCtx, d, ap, false)
	}
	if settle {
		a.finishApprovalOutcome(runCtx, d, ap, outcome, false)
	}
	return map[string]any{"decision": a.decisionViewOf(d)}, nil
}

// retryDecisionMCP 是 MCP 工具 retry_decision 的入口。
func (a *App) retryDecisionMCP(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		DecisionID string `json:"decisionId"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	return a.retryApproval(ctx, c, p.DecisionID)
}
