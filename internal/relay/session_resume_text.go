package relay

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// resume_session 带 text：恢复后把正文持久为会话事件，固定唤醒由 daemon 等空闲后送。
//
// 为什么不能“resume 返回就立刻打字”：恢复要重起智能体进程、重载上下文，首屏落定之前写进终端的
// 字节会被启动绘制清掉，会话看着一切正常、输入框却是空的，等的人白等（PENDING 171，10-13 实撞 4 次）。
// 为什么异步：一次工具调用只给 40 秒，而重载大会话可能更久；调用先回“已发出恢复、文字待送达”，
// 结果落在会话详情的 resumeText，并作为一条事件唤醒派发者。失败一定有结果，不会静默丢。

// resumeText 各阶段的时限与节奏；测试里替换。
var (
	resumeTextStartTimeout   = 60 * time.Second // 等恢复完成（会话重新跑起来）
	resumeTextReadyTimeout   = 30 * time.Second // 等屏幕落定到可以接话
	resumeTextConfirmTimeout = 10 * time.Second // 送出后等智能体开始处理
	resumeTextKeepStatus     = 30 * time.Minute
)

const (
	resumeTextPending     = "pending"     // 恢复已发出，文字还没送
	resumeTextDelivered   = "delivered"   // 正文已在事件通道可读，不代表模型开始处理
	resumeTextWaiting     = "waiting"     // 话已排进该会话的送达队列，等它就绪后自动送出（code 说明在等什么），不要重发
	resumeTextUnconfirmed = "unconfirmed" // 兼容历史结果：提交后未能确认，先核对
	resumeTextFailed      = "failed"      // 没送成，code 说明原因；重试保留原幂等键
)

// relayBootID 每次进程启动换一个：只用来给去重键加一段，让重启后重来的尝试编号不会撞上上一个进程留下的事件。
var relayBootID = uuid.NewString()

type resumeTextStatus struct {
	State  string `json:"state"`
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
	At     string `json:"at,omitempty"`
	// Retried 为 true 表示第一次回车后没见到反应，又补发过一次回车。
	Retried bool `json:"enterRetried,omitempty"`

	key      string
	attempt  int
	finished time.Time
}

type resumeTextTracker struct {
	mu   sync.Mutex
	m    map[string]*resumeTextStatus
	next int
}

func (t *resumeTextTracker) get(sid string) (resumeTextStatus, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.m[sid]
	if !ok {
		return resumeTextStatus{}, false
	}
	if !st.finished.IsZero() && time.Since(st.finished) > resumeTextKeepStatus {
		delete(t.m, sid)
		return resumeTextStatus{}, false
	}
	return *st, true
}

// begin 登记一次待送文字，返回这次尝试的编号；同一会话已有一段话还在等就返回 false（调用方要明确拒绝，不能悄悄丢掉后来的）。
func (t *resumeTextTracker) begin(sid, key string) (int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]*resumeTextStatus{}
	}
	if st, ok := t.m[sid]; ok && st.State == resumeTextPending {
		return 0, false
	}
	t.next++
	t.m[sid] = &resumeTextStatus{State: resumeTextPending, At: time.Now().UTC().Format(time.RFC3339), attempt: t.next, key: key}
	return t.next, true
}

// abort 撤销一次还没真正开始的登记（恢复请求本身被拒了）。
func (t *resumeTextTracker) abort(sid string, attempt int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, ok := t.m[sid]; ok && st.attempt == attempt && st.State == resumeTextPending {
		delete(t.m, sid)
	}
}

// clearFinished：重新恢复（不带话）时丢掉上一次已经收尾的结果，免得会话详情里还挂着旧的送达状态。
func (t *resumeTextTracker) clearFinished(sid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, ok := t.m[sid]; ok && st.State != resumeTextPending {
		delete(t.m, sid)
	}
}

func (t *resumeTextTracker) finish(sid string, attempt int, state, code, detail string, retried bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, ok := t.m[sid]; ok && st.attempt == attempt {
		st.State, st.Code, st.Detail, st.Retried, st.finished = state, code, detail, retried, time.Now()
	}
}

// validateResumeText 在恢复之前就判定这段话能不能送：判不过就整件事不做，免得恢复了却没人说话。
func (a *App) validateResumeText(ctx context.Context, s Session, text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("text_required")
	}
	// 与 send_session_input 同一条规则：正文不许夹控制序列。
	if strings.ContainsAny(text, "\x00\x1b\r") {
		return errors.New("invalid_text")
	}
	if s.Kind == wire.SessionKindShell {
		return errors.New("shell_requires_user")
	}
	if !s.TUI {
		return errors.New("not_terminal_session")
	}
	if !a.memberControlAllowed(ctx, s) {
		return errors.New("not_dispatcher")
	}
	return nil
}

// startResumeTextDelivery 在恢复请求已发出后接手“把话送进去”。ctx 只借它的身份与来源，不跟随请求结束。
// attempt 是 reserveResumeText 登记时拿到的编号。
func (a *App) startResumeTextDelivery(ctx context.Context, owner, sid, text, auditExtra, idempotencyKey string, attempt int) map[string]any {
	bg := context.WithoutCancel(ctx)
	// Admission is synchronous with resume acceptance. Only waiting for the receipt is detached.
	delivery, err := a.deliverResumeText(bg, owner, sid, text, idempotencyKey)
	go a.runResumeTextDelivery(bg, owner, sid, auditExtra, attempt, delivery, err)
	return map[string]any{"state": resumeTextPending}
}

func (a *App) runResumeTextDelivery(ctx context.Context, owner, sid, auditExtra string, attempt int, delivery sessionDelivery, queueErr error) {
	state, code, detail, retried := resumeTextFailed, "", "", false
	if queueErr != nil {
		code = queueErr.Error()
	} else {
		delivery = a.awaitDeliverySettled(ctx, delivery, resumeTextStartTimeout+resumeTextReadyTimeout+resumeTextConfirmTimeout)
		state, code = resumeTextUnconfirmed, delivery.Reason
		switch receiptOf(delivery) {
		case "committed", "delivered", "queued":
			state, code = resumeTextDelivered, "direct"
		case "failed":
			state, code = resumeTextFailed, firstNonEmpty(delivery.Reason, "not_delivered")
		case "waiting":
			state, code = resumeTextWaiting, firstNonEmpty(delivery.Reason, wire.WaitStart)
		}
	}
	if code == "resume_not_started" {
		if s, ok := a.sessions.Get(sid); ok {
			detail = s.ResumeFailure
		}
	}
	a.resumeTexts.finish(sid, attempt, state, code, detail, retried)
	s, ok := a.sessions.Get(sid)
	auditDetail := strings.TrimSpace("resume-text state=" + state + " code=" + code + " " + auditExtra)
	if state == resumeTextFailed {
		a.log.Warn("relay: 恢复后文字没能送进会话", zap.String("session", sid), zap.String("code", code))
	}
	machine := ""
	if ok {
		machine = s.MachineID
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: machine, SessionID: sid, Actor: owner, Result: state, Detail: auditDetail})
	if !ok {
		return
	}
	// 失败与“没能确认”要叫醒派发者；送达只是例行。
	class, severity := sessiontools.ClassRoutine, sessiontools.SeverityInfo
	if state != resumeTextDelivered {
		class, severity = sessiontools.ClassOutcome, sessiontools.SeverityAlert
	}
	// 事件去重键带上本次进程的启动标识和尝试编号：同一会话第二次带话恢复、又得到同样的结果时不能被当成重复丢掉；
	// 尝试编号只在内存里，relay 重启后会从 1 重来，不带启动标识就会撞上 agent_events 的 UNIQUE(owner, dedupe_key)。
	a.emitLoopEvent(owner, sessiontools.EventSessionNotice, &s, "", "",
		map[string]any{"noticeKind": "resume_text", "state": state, "code": code, "detail": detail, "class": class, "severity": severity},
		resumeTextEventKey(sid, attempt, state))
}

func (a *App) deliverResumeText(ctx context.Context, owner, sid, text, idempotencyKey string) (sessionDelivery, error) {
	id := "resume:" + sessionCommandID(owner, sid+":"+idempotencyKey)
	return a.queueSessionDelivery(ctx, owner, sid, id, text, "resume", nil, deliveryOpts{})
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// resumeTextEventKey 是 resume_text 事件的去重键：带本次进程的启动标识和尝试编号。
func resumeTextEventKey(sid string, attempt int, state string) string {
	return "resume-text:" + sid + ":" + relayBootID + ":" + strconv.Itoa(attempt) + ":" + state
}

// resumeTextNoticeLine 是送进主持终端的那一句：恢复时带的话送到哪一步了、下一步该做什么。
func resumeTextNoticeLine(loc agenttext.Locale, state, code string) string {
	switch state {
	case resumeTextDelivered:
		return agenttext.T(loc, "notice.resume.delivered", nil)
	case resumeTextUnconfirmed:
		return agenttext.T(loc, "notice.resume.unconfirmed", nil)
	case resumeTextWaiting:
		whyKey := map[string]string{
			wire.WaitStart:    "notice.resume.wait_reason.start",
			wire.WaitTerminal: "notice.resume.wait_reason.terminal",
			wire.WaitAnswer:   "notice.resume.wait_reason.answer",
			wire.WaitDraft:    "notice.resume.wait_reason.draft",
		}[code]
		if whyKey == "" {
			whyKey = "notice.resume.wait_reason.unknown"
		}
		return agenttext.T(loc, "notice.resume.waiting", agenttext.P{"reason": agenttext.T(loc, whyKey, nil)})
	}
	reasonKey := ""
	switch code {
	case "resume_not_started", "session_waiting", "session_gone", "session_unavailable",
		"execution_denied", "input_not_delivered", "draft_in_input", "enter_write_failed", "submit_queue_full",
		"submit_busy", "ended", "timeout", "session_closed", "permission_revoked", "invalid_text",
		"ledger_unavailable", "ledger_full", "not_delivered":
		reasonKey = "notice.resume.reason." + code
	}
	if reasonKey == "" {
		reasonKey = "notice.resume.reason.unknown"
	}
	why := agenttext.T(loc, reasonKey, nil)
	switch code {
	case "session_closed":
		// 会话已关，原样重发必失败：先把它恢复起来（恢复时可以再带话）。
		return agenttext.T(loc, "notice.resume.failed_closed", agenttext.P{"reason": why})
	case "permission_revoked":
		return agenttext.T(loc, "notice.resume.failed_revoked", agenttext.P{"reason": why})
	case "invalid_text":
		return agenttext.T(loc, "notice.resume.failed_invalid_text", agenttext.P{"reason": why})
	}
	return agenttext.T(loc, "notice.resume.failed", agenttext.P{"reason": why})
}
