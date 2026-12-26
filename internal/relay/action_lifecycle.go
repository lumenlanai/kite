package relay

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 代号行动的生命周期：没人主持、回到进行中和 24 小时提醒。
//
// 带代号的行动：主对话结束、被关闭或被移除、并且没有交接给别人时，进入 unhosted（没人主持），不进入 ended，
// 也不被空行动扫描结束。成员照常跑；期间本该注入主对话的提醒挂到 task:<行动号> 名下，等新主对话起来以后改投。

const (
	// holdRecipientPrefix：没人主持期间，成员提醒的接收者写成 task:<行动号>（不是任何会话）。
	holdRecipientPrefix = "task:"
	// unhostedSuspendGrace：主对话所在机器离线、会话被判为挂起，超过这个时间才算没人主持。
	unhostedSuspendGrace = 10 * time.Minute
	// heldNoticeMaxAge / heldNoticeMaxRows：挂在行动名下的提醒最长留 7 天、每个行动最多留这么多条。
	heldNoticeMaxAge  = 7 * 24 * time.Hour
	heldNoticeMaxRows = 200
	// unhostedReminderAfter：没人主持满这么久，再提醒用户一次，之后不再催。
	unhostedReminderAfter = 24 * time.Hour
)

func holdRecipient(taskID string) string { return holdRecipientPrefix + taskID }

func isHoldRecipient(r string) bool { return strings.HasPrefix(r, holdRecipientPrefix) }

// sessionHosts：这个会话此刻算不算在主持——在跑，或者所在机器暂时掉线、挂起还没超过宽限。
func sessionHosts(s Session) bool {
	if s.EndedAt == nil && s.SuspendedAt != nil {
		return time.Since(*s.SuspendedAt) <= unhostedSuspendGrace
	}
	if s.Running {
		return true
	}
	return false
}

// awaitingUpgradeResume：电脑更新关掉了这个对话，它在关停名单上、还等着接回。
// 时限只看落库的名单记录和时刻；过了时限就不再算数。relay 重启后可续接标记要等电脑对账才知道，
// 对账前按还能接回算，对账说接不回来就不算了。
func (a *App) awaitingUpgradeResume(s Session, now time.Time) bool {
	r := s.AutoUpgradeResume
	if r == nil || r.ListKey == "" {
		return false
	}
	// 已结束的只认更新造成的结束：用户自己结束的、接不回来的不在此列。
	if s.EndedAt != nil && (!s.Resumable && !s.resumableUnconfirmed || s.Code != wire.DSRErrorDaemonUpgrading && s.Code != "daemon_restart") {
		return false
	}
	switch r.Result {
	case upgradeResumePlanned: // 等电脑更新完
		return now.Sub(r.DecidedAt) <= fleetUpdatePolicy.ResumeTTL
	case upgradeResumePending: // 已发出接回，等对话起来
		return now.Sub(r.At) <= a.upgradeActionResumeConfirm
	}
	return false
}

// mainHosted：行动此刻有没有主对话在主持。
func (a *App) mainHosted(t AgentTask) bool {
	if t.MainSessionID == "" {
		return false
	}
	s, ok := a.sessions.Get(t.MainSessionID)
	if !ok {
		// 刚派出去、daemon 还没回 session.started：算主持中，别抢在它前面判没人主持。
		return a.sessions.HasPendingTaskDispatch(t.ID)
	}
	now := a.sessions.now()
	return sessionHosts(s) || reconcileAbsentRecoverable(s, now) || a.awaitingUpgradeResume(s, now)
}

// mainLive：主对话此刻能收输入（在跑），用于决定提醒 / 答复往哪投。
func (a *App) mainLive(t AgentTask) (Session, bool) {
	if t.MainSessionID == "" {
		return Session{}, false
	}
	s, ok := a.sessions.Get(t.MainSessionID)
	if !ok || !s.Running || s.SuspendedAt != nil || a.hub == nil || !a.hub.DaemonOnline(s.MachineID) {
		return Session{}, false
	}
	return s, true
}

// codenameTaskOfSession：会话所在的代号行动（没有、已结束、已删除都返回 false）。
func (a *App) codenameTaskOfSession(s Session) (AgentTask, bool) {
	if s.TaskID == "" {
		return AgentTask{}, false
	}
	t, ok := a.taskOf(s.TaskID)
	if !ok || !t.hasCodename() || t.codenameState() == actionStateEnded || t.DeletedAt != nil {
		return AgentTask{}, false
	}
	return t, true
}

// reconcileTaskOfSession 会话刚结束 / 被移除时，顺手看一眼它所属的代号行动还有没有人主持。
func (a *App) reconcileTaskOfSession(s Session) {
	t, ok := a.codenameTaskOfSession(s)
	if !ok || t.MainSessionID != s.ID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.reconcileCodenameTask(ctx, t)
}

// reconcileCodenameTask 让带代号的行动的状态跟上主对话的实际情况；幂等，可以随时调。
func (a *App) reconcileCodenameTask(ctx context.Context, t AgentTask) {
	if a.tasks == nil || !t.hasCodename() {
		return
	}
	switch t.codenameState() {
	case actionStateActive:
		if a.mainHosted(t) {
			a.redeliverTaskDecisions(ctx, t) // 送不进去的答复，下一轮清扫再试
			return
		}
		a.enterUnhosted(ctx, t)
	case actionStateUnhosted:
		if a.mainHosted(t) {
			a.leaveUnhosted(ctx, t)
			return
		}
		a.remindUnhosted(ctx, t)
	}
}

// eventHead 是账号事件日志此刻的末尾游标（取不到返回 0）。
func (a *App) eventHead(ctx context.Context, owner string) uint64 {
	if a.agentEvents == nil {
		return 0
	}
	_, head, err := a.agentEvents.AgentEventBounds(ctx, owner)
	if err != nil {
		return 0
	}
	return head
}

// pinNoticeCursor：主持换人 / 没人主持的这一刻，若还没有成员事件游标，就钉在事件日志此刻的末尾——
// 之后新主对话第一次不带游标等事件，从这里起，一条不漏。
func (a *App) pinNoticeCursor(ctx context.Context, t AgentTask) AgentTask {
	if t.NoticeCursor > 0 {
		return t
	}
	head := a.eventHead(ctx, t.Owner)
	if head == 0 {
		return t
	}
	if err := a.tasks.AdvanceNoticeCursor(ctx, t.Owner, t.ID, head); err != nil {
		a.log.Warn("relay: 钉住行动事件游标失败", zap.String("task", t.ID), zap.Error(err))
		return t
	}
	t.NoticeCursor = head
	a.cacheTask(t)
	return t
}

func (a *App) enterUnhosted(ctx context.Context, t AgentTask) {
	now := time.Now().UTC()
	main := t.MainSessionID
	cur, changed, err := a.tasks.TransitionTask(ctx, t.Owner, t.ID, TaskTransition{From: []string{actionStateActive}, To: actionStateUnhosted, ExpectedMain: &main, At: now})
	if err != nil || !changed {
		return
	}
	a.cacheTask(cur)
	cur = a.pinNoticeCursor(ctx, cur)
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: cur.Owner, SessionID: main, Result: "unhosted", Detail: "task=" + cur.ID})
	_, _ = a.appendDossierLog(ctx, cur, logKindState, "主持的对话结束了，会话进入「没人主持」；成员照常运行", "relay", nil)
	a.notifyActionUnhosted(cur, false)
	a.broadcastFleet()
}

func (a *App) leaveUnhosted(ctx context.Context, t AgentTask) {
	main := t.MainSessionID
	cur, changed, err := a.tasks.TransitionTask(ctx, t.Owner, t.ID, TaskTransition{From: []string{actionStateUnhosted}, To: actionStateActive, ExpectedMain: &main, At: time.Now().UTC()})
	if err != nil || !changed {
		return
	}
	a.cacheTask(cur)
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: cur.Owner, SessionID: main, Result: "rehosted", Detail: "task=" + cur.ID})
	_, _ = a.appendDossierLog(ctx, cur, logKindState, "原来的主持回来了，会话回到进行中", "relay", nil)
	a.redeliverTaskDecisions(ctx, cur)
	a.broadcastFleet()
}

func (a *App) remindUnhosted(ctx context.Context, t AgentTask) {
	if t.UnhostedAt == nil || time.Since(*t.UnhostedAt) < unhostedReminderAfter || t.UnhostedRemindedAt != nil {
		return
	}
	first, err := a.tasks.MarkUnhostedReminded(ctx, t.Owner, t.ID, time.Now().UTC())
	if err != nil || !first {
		return
	}
	t.UnhostedRemindedAt = &[]time.Time{time.Now().UTC()}[0]
	a.cacheTask(t)
	a.notifyActionUnhosted(t, true)
}

// notifyActionUnhosted 告诉用户行动没人主持了。文案只写用户能感知的事实。
func (a *App) notifyActionUnhosted(t AgentTask, reminder bool) {
	if isDevEscapeActor(t.Owner) {
		return
	}
	name := textx.SanitizeForNotify(t.Codename, 24)
	title := fmt.Sprintf("「%s」暂时没人主持了", name)
	body := "点「继续」，选一台电脑接着做"
	suffix := ":first"
	if reminder {
		title = fmt.Sprintf("「%s」还没有人主持", name)
		body = "成员还在运行，点「继续」选一台电脑接着做"
		suffix = ":reminder"
	}
	// 去重按行动、按 24 小时一段，而不是按「进入这一刻」：合盖开盖反复进出，同一段 24 小时内最多打扰一次。
	if !reminder {
		if last, ok := a.unhostedNotified.Load(t.ID); ok && time.Since(last.(time.Time)) < unhostedReminderAfter {
			return
		}
		a.unhostedNotified.Store(t.ID, time.Now())
	}
	bucket := strconv.FormatInt(time.Now().Unix()/int64(unhostedReminderAfter/time.Second), 10)
	dedupe := "kite:action.unhosted:" + t.ID + ":" + bucket + suffix
	payload := map[string]string{"noticeKind": "action_unhosted", "actionId": t.ID, "codename": t.Codename}
	now := time.Now().UTC()
	if a.notifyEnabled() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, _, err := a.notify.Emit(ctx, notify.EmitInput{
			AccountID: t.Owner, Type: notify.TypeAgentNotice, Category: notify.CategorySession,
			Title: title, Body: body, Payload: jsonx.Must(payload), DedupeKey: dedupe,
		}); err != nil {
			a.log.Warn("relay: 行动没人主持通知写入通知中心失败", zap.String("task", t.ID), zap.Error(err))
		}
	}
	if a.pushNotifier != nil {
		a.pushNotifier.Dispatch(pushEvent{
			UserID: t.Owner, Product: "kite", NotifType: notify.TypeAgentNotice, Title: title, Body: body,
			Deeplink: kiteActionDeeplink(t.ID), DedupeKey: dedupe, ThreadID: "action:" + t.ID, TS: now.Unix(),
		})
	}
}

// advanceNoticeCursorForCaller：主对话收到了游标之前的提醒，行动的 notice_cursor 跟着走。
func (a *App) advanceNoticeCursorForCaller(callerSession string, cursor uint64) {
	if callerSession == "" || cursor == 0 || a.tasks == nil {
		return
	}
	s, ok := a.sessions.Get(callerSession)
	if !ok {
		return
	}
	t, ok := a.codenameTaskOfSession(s)
	if !ok || t.MainSessionID != callerSession || cursor <= t.NoticeCursor {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.tasks.AdvanceNoticeCursor(ctx, t.Owner, t.ID, cursor); err == nil {
		t.NoticeCursor = cursor
		a.cacheTask(t)
	}
}

// advanceNoticeCursorFor：提醒已经送进主对话终端，对应的事件算交给主对话了。
func (a *App) advanceNoticeCursorFor(target Session, rows []memberNoticeRow) {
	var max uint64
	for _, row := range rows {
		if row.Event.Cursor > max {
			max = row.Event.Cursor
		}
	}
	a.advanceNoticeCursorForCaller(target.ID, max)
}
