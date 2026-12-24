package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) pendingFinalizationHandoff(key string) (terminalFinalizationIntent, bool) {
	a.terminalFinalizationHandoffMu.Lock()
	defer a.terminalFinalizationHandoffMu.Unlock()
	intent, ok := a.terminalFinalizationHandoffs[key]
	return intent, ok
}

func (a *App) rememberFinalizationHandoff(intent terminalFinalizationIntent) {
	a.terminalFinalizationHandoffMu.Lock()
	a.terminalFinalizationHandoffs[intent.Key] = intent
	a.terminalFinalizationHandoffMu.Unlock()
}

func (a *App) retryFinalizationHandoff(ctx context.Context, key string) error {
	// Serialize one key across inbox apply and the periodic reconciler.  In particular,
	// a foreign payload mismatch must restore a quarantined tail exactly once.
	a.terminalFinalizationHandoffMu.Lock()
	intent, ok := a.terminalFinalizationHandoffs[key]
	if !ok {
		a.terminalFinalizationHandoffMu.Unlock()
		return nil
	}
	result, err := a.terminalFinalizationOutbox.Put(ctx, intent)
	if err != nil {
		// Keep the exact payload (including detached traffic) in quarantine.  Even a
		// later readback-confirmed absence retries this same intent; it must never fall
		// through to a traffic=nil intent or the periodic traffic flush.
		a.terminalFinalizationHandoffMu.Unlock()
		return err
	}
	delete(a.terminalFinalizationHandoffs, key)
	a.terminalFinalizationHandoffMu.Unlock()
	if !result.ownsExactIntent() && intent.Traffic != nil {
		// Another relay won this lifecycle key with a different payload, so its row does
		// not prove ownership of our detached tail.  Return the addendum to the existing
		// periodic meter path.  This preserves the pre-existing minute-flush durability
		// contract without double-restoring on later reconciliation passes.
		a.traffic.Restore(TrafficRow{
			SessionID: intent.Traffic.Row.SessionID,
			MachineID: intent.Traffic.Row.MachineID,
			Down:      intent.Traffic.Row.Down,
			Up:        intent.Traffic.Row.Up,
		})
	}
	a.kickSA("terminal.finalization")
	select {
	case a.terminalFinalizationKick <- struct{}{}:
	default:
	}
	return nil
}

// finalizationNotice 决定这次终结收口是否给会话主人发「会话已结束」通知。
//
// 收口本身还有流量结账、shell 审计、运营埋点三件必须做的事，它们与「要不要打扰用户」无关。
// 用命名常量而非裸 bool，是为了让调用点一眼可读：silentFinalization 出现在哪里、为什么。
type finalizationNotice bool

const (
	// notifySessionOwner —— 会话是**这一刻**才结束的，主人有权知道（正常终结路径一律用它）。
	notifySessionOwner finalizationNotice = true
	// silentFinalization —— 会话早就结束了，本次只是补一遍收口账。补账不该产生通知：
	// 对一台攒了几百条历史会话的机器，那会在移除的瞬间给用户灌几百条「会话已结束」。
	silentFinalization finalizationNotice = false
)

// ensureSessionFinalization is called after the session state has a durable EndedAt and
// before a reliable terminal inbox item may become applied.  It captures the remaining
// traffic delta without consuming it, durably records the once-only effects, then drops
// the in-memory meter tail.
func (a *App) ensureSessionFinalization(ctx context.Context, sess Session, code string,
	notice finalizationNotice,
) error {
	if a.terminalFinalizationOutbox == nil || sess.EndedAt == nil || reconcileAbsentRecoverable(sess, a.sessions.now()) {
		return nil
	}
	key := terminalSessionFinalizationKey(sess.ID, *sess.EndedAt)
	unlockFinalization := a.lockTerminalFinalization(key)
	defer unlockFinalization()
	if _, pending := a.pendingFinalizationHandoff(key); pending {
		return a.retryFinalizationHandoff(ctx, key)
	}
	shellAudit, err := a.newTerminalShellAudit(sess, code)
	if err != nil {
		return err
	}
	now := time.Now()
	var notification *terminalSessionNotification
	if notice == notifySessionOwner {
		notification, err = a.newTerminalSessionNotification(sess, key, now)
		if err != nil {
			return err
		}
	}
	var traffic *terminalTrafficFinalization
	// Atomically detach the meter delta before any periodic DrainDelta can observe it.
	// On Put failure restore the exact bytes; on success ownership has moved to MySQL.
	detached, detachedOK := a.traffic.TakeForget(sess.ID)
	if detachedOK {
		row := detached
		usage, usageErr := a.trafficUsageRowsChecked([]TrafficRow{row})
		if usageErr != nil {
			// Ownership lookup is tri-state.  A backend outage is not evidence that the
			// machine is unowned; restore the exact detached delta and retry instead of
			// freezing a permanently misattributed finalization payload.
			a.traffic.Restore(detached)
			return fmt.Errorf("resolve terminal traffic owner: %w", usageErr)
		}
		if len(usage) == 1 {
			// Finalization may be retried after a month boundary.  Attribute the tail to
			// the lifecycle's durable EndedAt month, matching the daily ledger key below,
			// rather than whichever month the retry finally reaches this process.
			usage[0].Period = sess.EndedAt.UTC().Format("2006-01")
			traffic = &terminalTrafficFinalization{Row: usage[0], Day: dayKeyUTC(*sess.EndedAt), RecordedAt: sess.EndedAt.UTC()}
		}
	}
	intent, err := newTerminalFinalizationIntent(sess, code, traffic, shellAudit, notification, now)
	if err != nil {
		if detachedOK {
			a.traffic.Restore(detached)
		}
		return err
	}
	result, err := a.terminalFinalizationOutbox.Put(ctx, intent)
	if err != nil {
		if errors.Is(err, errTerminalFinalizationOwnershipUnknown) {
			// Ownership is undecidable, so preserve the exact intent in a quarantined
			// handoff map.  Reconciliation retries this payload before consulting the
			// now-empty traffic meter.  Restoring it would risk counting the same bytes twice if MySQL
			// actually committed.
			a.rememberFinalizationHandoff(intent)
		} else if detachedOK {
			a.traffic.Restore(detached)
		}
		return err
	}
	if !result.ownsExactIntent() && detachedOK {
		// Existing lifecycle intent already owns its original tail.  A newly observed
		// addendum must stay in the regular meter/DrainDelta path, never disappear.
		a.traffic.Restore(detached)
	}
	a.kickSA("terminal.finalization")
	select {
	case a.terminalFinalizationKick <- struct{}{}:
	default:
	}
	return nil
}

func (a *App) newTerminalSessionNotification(sess Session, finalizationKey string,
	createdAt time.Time,
) (*terminalSessionNotification, error) {
	recipient, allowed, err := a.sessionNotificationRecipient(sess)
	if err != nil {
		return nil, err
	}
	if !allowed || strings.TrimSpace(recipient) == "" || isDevEscapeActor(recipient) {
		return nil, nil
	}
	label := strings.TrimSpace(a.sessionDisplayTitle(sess))
	if label == "" {
		label = strings.TrimSpace(sess.Agent)
	}
	body := "对话已经结束。"
	if label != "" {
		body = "「" + textx.TruncForAudit(label) + "」已经结束。"
	}
	push := sessionDonePushEvent(recipient, sess.ID, finalizationKey)
	push.TS = createdAt.Unix()
	return &terminalSessionNotification{
		Recipient: recipient,
		Type:      notify.TypeSessionDone,
		Category:  string(notify.CategorySession),
		Title:     "对话已结束",
		Body:      body,
		Payload:   jsonx.Must(map[string]string{"sessionId": sess.ID, "machineId": sess.MachineID}),
		Push:      push,
	}, nil
}

// persistTerminalSessionNotification consumes only the immutable 0044 payload.  It is
// deliberately independent of sessions.Get: deleting a finished session or starting a
// new lifecycle with the same ID before this worker runs cannot suppress or redirect
// either station notification or mobile push. Final account deletion is the explicit
// exception: its durable fence suppresses all later user-visible side effects.
func (a *App) persistTerminalSessionNotification(ctx context.Context,
	intent terminalFinalizationIntent,
) error {
	n := intent.Notification
	if n == nil {
		return nil
	}
	ctx, finish, err := a.operationHooks().Admit(ctx, n.Recipient)
	if errors.Is(err, ErrWebTokenInvalid) {
		return nil
	}
	if err != nil {
		return err
	}
	defer finish()
	if strings.TrimSpace(n.Recipient) == "" || isDevEscapeActor(n.Recipient) ||
		n.Type != notify.TypeSessionDone || (notify.Category(n.Category) != notify.CategorySystem && notify.Category(n.Category) != notify.CategorySession) ||
		n.Push.UserID != n.Recipient || n.Push.ThreadID != intent.SessionID ||
		n.Push.DedupeKey != sessionDoneDedupeKey(intent.SessionID, intent.Key) {
		return errors.New("terminal session notification durable payload is invalid")
	}
	if a.notifyEnabled() {
		notifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _, err := a.notify.Emit(notifyCtx, notify.EmitInput{
			AccountID: n.Recipient,
			Type:      n.Type,
			Category:  notify.CategorySession,
			Title:     n.Title,
			Body:      n.Body,
			Payload:   n.Payload,
			DedupeKey: sessionDoneDedupeKey(intent.SessionID, intent.Key),
			// 用户此刻正开着云鸢网页（多半就是他自己关的会话，或看着它结束）：条目照留，未读不加。
			Read: a.hub != nil && a.hub.HasWebActor(n.Recipient),
		})
		cancel()
		if err != nil {
			return err
		}
	}
	return a.enqueueTerminalPush(ctx, n.Push, intent.CreatedAt)
}

func (a *App) newTerminalShellAudit(sess Session, code string) (*terminalShellAudit, error) {
	if sess.Kind != wire.SessionKindShell {
		return nil, nil
	}
	if sess.EndedAt == nil {
		return nil, errors.New("shell.close requires durable EndedAt")
	}
	actor := strings.TrimSpace(sess.StartedBy)
	if isDevEscapeActor(actor) {
		// Legacy shell sessions may predate StartedBy.  Resolve owner exactly once and
		// persist the snapshot in 0044; later machine transfer cannot change the audit.
		owner, owned, err := lookupMachineOwner(a.authn, sess.MachineID)
		if err != nil {
			return nil, err
		}
		if owned && strings.TrimSpace(owner) != "" {
			actor = strings.TrimSpace(owner)
		} else {
			actor = "system"
		}
	}
	return &terminalShellAudit{
		Actor: actor, At: sess.EndedAt.UTC().Truncate(time.Microsecond), Detail: "shell closed: " + code,
	}, nil
}

func terminalSessionDoneMessage(code string) string {
	switch code {
	case "machine_offline":
		return "客户机长时间离线，对话已结束"
	case "daemon_restart":
		return "接入程序重启，未续上的对话已结束"
	case "ended_no_resume":
		return "对话已结束（接入端无法续接上下文）"
	case "machine_removed":
		return "机器已移除，对话已结束"
	case "account_removed":
		return "账号已注销，对话已结束"
	case wire.SessionEndCloseForced:
		return agenttext.T(agenttext.ZH, "session.done.close_forced", nil)
	default:
		return "对话已经结束"
	}
}

// convergeEndedSession 是对话结束当场的收尾：撤掉没答的换权限申请卡，再收敛。
func (a *App) convergeEndedSession(sess Session, message string) error {
	if !a.isPermissionSwitching(sess.ID) {
		go a.withdrawPermissionAsks(sess.ID, "")
	}
	return a.reconvergeEndedSession(sess, message)
}

// reconvergeEndedSession closes the crash window after DoneDurable but before the
// terminal history/cleanup side effects.  A deterministic delivery ID derived from the
// finalization key makes the synthetic history insert restart-safe.  Real reliable done
// already has a row after the latest start, so it only runs the idempotent cleanup.
func (a *App) reconvergeEndedSession(sess Session, message string) error {
	if reconcileAbsentRecoverable(sess, a.sessions.now()) {
		return nil // Inferred absence must not destroy pending questions, session members or notices.
	}
	if sess.EndedAt == nil {
		return errors.New("cannot converge session without durable EndedAt")
	}
	// 每条结束路径（可靠 done、直通 done、僵尸清扫、用户删会话）都经过这里：代号行动的主对话没了，
	// 行动当场进「没人主持」，不等 20 秒一轮的清扫。可靠 done 路径曾漏掉这一步（换承载时没带过来），
	// 起不来的主会话要 17 秒后才被承认；挂在收敛入口上，再换承载也不会丢。
	switching := a.isPermissionSwitching(sess.ID)
	if !switching {
		// 排着的换权限随对话结束收掉；写库在各把锁之外。
		if a.permissionSwitchOf(sess.ID) != nil {
			go a.permissionSessionEnded(sess.ID)
		}
		a.reconcileTaskOfSession(sess)
	}
	hasDone, err := a.sessions.HasSessionDoneInCurrentLifecycle(sess.ID)
	if err != nil {
		return fmt.Errorf("check current lifecycle terminal history: %w", err)
	}
	if !hasDone {
		if sess.Code == reconcileAbsentCode {
			// The reversible inference window has elapsed. Complete deferred lightweight
			// action settlement through the same session repository write boundary.
			if err := a.sessions.saveSession(sess); err != nil {
				return fmt.Errorf("settle confirmed absent session: %w", err)
			}
		}
		if message = strings.TrimSpace(message); message == "" {
			message = terminalSessionDoneMessage(sess.Code)
		}
		event := wire.SessionDone{
			SessionID: sess.ID, Code: sess.Code, Message: message, Resumable: sess.Resumable,
		}
		frame, frameErr := wire.NewFrame(wire.TypeSessionDone, event)
		if frameErr != nil {
			return frameErr
		}
		frame.MachineID = sess.MachineID
		frame.DeliveryID = terminalSessionFinalizationKey(sess.ID, *sess.EndedAt)
		seq, inserted, appendErr := a.sessions.AppendDurable(sess.ID, frame, frame.DeliveryID)
		if appendErr != nil {
			return fmt.Errorf("persist recovered session.done history: %w", appendErr)
		}
		if inserted {
			frame.Seq = seq
			a.broadcastSessionEvent(sess.ID, frame)
			a.broadcastFleet()
		}
	}

	if switching {
		return nil
	}
	// 记忆治理会话的回程：这一场聊完了，把它记成一次整理。
	//
	// 🔴 挂在**收敛**这一步而不是某一条具体路径上：真结束、僵尸清扫、daemon 明说结束、
	// 用户删会话——每一条都要经过这里。挂在其中一条上，另外几条就又没有人认领了。
	// 它自己幂等（按结束时刻判，重试不会重复记账），失败也不该拦住这条收尾链。
	if owner, _, err := lookupMachineOwner(a.authn, sess.MachineID); err == nil {
		go a.purgeSessionFiles(sess.ID, owner)
	}
	a.handleMemoryGovernSessionEnded(sess)
	a.forgetSessionTurnGenerations(sess.ID)
	a.viewers.forget(sess.ID)
	a.closeAttachesForSession(sess.ID)
	for _, pending := range a.reviews.DropSession(sess.ID) {
		a.streamToWeb(sess.ID, wire.TypeReviewResolved, wire.ReviewResolved{
			ReqID: pending.Req.ReqID, SessionID: sess.ID, Status: wire.ReviewStatusCancelled,
		})
	}
	// Action workers settle only through their durable report/needs-review state. Never let the
	// legacy attended sidecar turn session.done into DelegationDone, even when the action repo is
	// temporarily unavailable during finalization.
	actionDelegation := sess.ActionRole == wire.ActionRoleWorker &&
		sess.ActionWorkOrderID != ""
	if a.delegations != nil && !actionDelegation {
		wasRunning := false
		if task, updated, updateErr := a.delegations.UpdateBySessionID(sess.ID, func(task *DelegatedTask) {
			if task.Status == DelegationRunning {
				wasRunning = true
				task.Status = DelegationDone
			}
		}); updateErr != nil {
			return fmt.Errorf("finish delegated task for ended session: %w", updateErr)
		} else if updated && wasRunning && task.SessionID != "" {
			a.notifyDelegationUpdate(task.Owner, task)
			a.dispatchDelegationOutcome(task.Owner, task)
		}
	}
	return nil
}

// finalizeAndConvergeEndedSessionLocked closes the complete DoneDurable crash window:
// first transfer all once-only effects into the durable finalization outbox, then make
// terminal history and local cleanup converge.  The caller must hold the session's
// lifecycle stripe across its preceding Done/lookup and this call; keeping the helper
// lock-free avoids recursive locking while still making Done→finalize→publish atomic
// with respect to Start/Delete/Reopen paths.
func (a *App) finalizeAndConvergeEndedSessionLocked(ctx context.Context, sessionID, code, message string,
	notice finalizationNotice,
) error {
	sess, ok := a.sessions.Get(sessionID)
	if !ok || sess.EndedAt == nil {
		return errors.New("durably ended session is missing")
	}
	if code == "" {
		code = sess.Code
	}
	if a.isPermissionSwitching(sessionID) {
		return a.convergeEndedSession(sess, message)
	}
	if err := a.ensureSessionFinalization(ctx, sess, code, notice); err != nil {
		return fmt.Errorf("persist terminal finalization intent: %w", err)
	}
	if err := a.convergeEndedSession(sess, message); err != nil {
		return fmt.Errorf("converge terminal history and cleanup: %w", err)
	}
	return nil
}

func (a *App) ensureSessionFinalizationBestEffort(sessionID, code string) bool {
	sess, ok := a.sessions.Get(sessionID)
	if !ok || sess.EndedAt == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.ensureSessionFinalization(ctx, sess, code, notifySessionOwner); err != nil {
		// A periodic reconciliation pass may safely retry from the durable session row;
		// keep the meter tail intact until Put succeeds.
		a.log.Error("relay: persist synthetic session finalization intent 失败",
			zap.String("session", sessionID), zap.String("code", code), zap.Error(err))
		return false
	}
	return true
}

func (a *App) runTerminalFinalizationOutbox(ctx context.Context) {
	a.startSAJobs(ctx, "terminal.finalization", "terminal.finalization.reconcile")
}

// Reconcile only sessions ended after migration activation.  This closes the synthetic
// Done -> outbox Put crash window without replaying every historical session_end when
// 0044 is first deployed.
func (a *App) reconcileTerminalFinalizations(ctx context.Context) error {
	var failures []error
	a.terminalFinalizationHandoffMu.Lock()
	pendingKeys := make([]string, 0, len(a.terminalFinalizationHandoffs))
	for key := range a.terminalFinalizationHandoffs {
		pendingKeys = append(pendingKeys, key)
	}
	a.terminalFinalizationHandoffMu.Unlock()
	pendingThisPass := make(map[string]struct{}, len(pendingKeys))
	for _, key := range pendingKeys {
		pendingThisPass[key] = struct{}{}
		if err := a.retryFinalizationHandoff(ctx, key); err != nil {
			failures = append(failures, err)
			a.log.Warn("relay: retry ambiguous terminal finalization handoff 失败",
				zap.String("key", key), zap.Error(err))
		}
	}
	cutoff, err := a.terminalFinalizationOutbox.ActivationTime(ctx)
	if err != nil {
		a.log.Warn("relay: read terminal finalization activation time 失败", zap.Error(err))
		return errors.Join(append(failures, err)...)
	}
	for _, candidate := range a.sessions.List() {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		unlockLifecycle := a.lockSessionLifecycle(candidate.ID)
		sess, exists := a.sessions.Get(candidate.ID)
		if !exists {
			unlockLifecycle()
			continue
		}
		if sess.EndedAt == nil || sess.EndedAt.Before(cutoff) {
			unlockLifecycle()
			continue
		}
		if _, handled := pendingThisPass[terminalSessionFinalizationKey(sess.ID, *sess.EndedAt)]; handled {
			unlockLifecycle()
			continue
		}
		if err := a.ensureSessionFinalization(ctx, sess, sess.Code, notifySessionOwner); err != nil {
			failures = append(failures, err)
			unlockLifecycle()
			a.log.Warn("relay: reconcile terminal finalization intent 失败",
				zap.String("session", sess.ID), zap.Error(err))
			continue
		}
		// 补做收尾：不逐个对话查卡，启动时已一次撤过。
		if err := a.reconvergeEndedSession(sess, ""); err != nil {
			failures = append(failures, err)
			a.log.Warn("relay: reconcile ended session history/cleanup 失败",
				zap.String("session", sess.ID), zap.Error(err))
		}
		unlockLifecycle()
	}
	return errors.Join(failures...)
}

func (a *App) drainTerminalFinalizationOutbox(ctx context.Context, limit int) int {
	if a.terminalFinalizationOutbox == nil || limit <= 0 {
		return 0
	}
	processed := 0
	for processed < limit && ctx.Err() == nil {
		intent, err := a.terminalFinalizationOutbox.Claim(ctx,
			terminalLeaseClaimOwner(a.terminalFinalizationWorkerID),
			time.Now(), terminalFinalizationLease)
		if err != nil {
			a.log.Warn("relay: claim terminal finalization 失败", zap.Error(err))
			break
		}
		if intent == nil {
			break
		}
		processed++
		applyCtx, applyCancel := context.WithCancel(ctx)
		leaseResult := make(chan error, 1)
		go a.renewTerminalFinalizationLease(applyCtx, applyCancel, *intent, leaseResult)

		// Every effect owns an independent idempotency key/marker.  Attempt all of
		// them on every lease instead of serially gating user notifications on traffic
		// or optional ops telemetry health.  The first failure controls Release; effects
		// that already succeeded converge through their own marker/dedupe on retry.
		var applyErr error
		recordErr := func(stage string, err error) {
			if err != nil && applyErr == nil {
				applyErr = fmt.Errorf("%s: %w", stage, err)
			}
		}
		recordErr("apply traffic", a.terminalFinalizationOutbox.ApplyTraffic(applyCtx, intent.Key,
			intent.LeaseOwner, time.Now()))
		if intent.OpsAppliedAt == nil {
			if a.dispatchOps == nil {
				// Ops telemetry is optional by product contract.  Disabled is an explicit
				// no-op, not an outage that should retain/retry rows forever.
				recordErr("mark disabled ops applied", a.terminalFinalizationOutbox.MarkOpsApplied(applyCtx, intent.Key,
					intent.LeaseOwner, time.Now()))
			} else if err := a.dispatchOps(applyCtx, intent.Ops); err != nil {
				recordErr("dispatch ops", err)
			} else {
				recordErr("mark ops applied", a.terminalFinalizationOutbox.MarkOpsApplied(applyCtx, intent.Key,
					intent.LeaseOwner, time.Now()))
			}
		}
		recordErr("persist shell.close audit", a.ensureShellCloseAudit(*intent))
		recordErr("persist station notification and mobile push handoff",
			a.persistTerminalSessionNotification(applyCtx, *intent))
		if applyErr == nil {
			applyErr = a.terminalFinalizationOutbox.MarkApplied(applyCtx, intent.Key,
				intent.LeaseOwner, time.Now())
		}
		applyCancel()
		leaseErr := <-leaseResult
		if leaseErr != nil {
			a.log.Warn("relay: terminal finalization lease 丢失，等待新 owner 收敛",
				zap.String("key", intent.Key), zap.Error(leaseErr))
			continue
		}
		if applyErr != nil {
			retryAt := time.Now().Add(terminalInboxRetryDelay(intent.Attempts))
			if releaseErr := a.terminalFinalizationOutbox.Release(ctx, intent.Key,
				intent.LeaseOwner, ext.TruncateTerminalInboxLog(applyErr.Error()), retryAt); releaseErr != nil && !errors.Is(releaseErr, errTerminalFinalizationLease) {
				a.log.Warn("relay: release terminal finalization 失败", zap.String("key", intent.Key), zap.Error(releaseErr))
			}
			a.log.Warn("relay: session finalization 副作用等待重试",
				zap.String("session", intent.SessionID), zap.Int("attempt", intent.Attempts), zap.Error(applyErr))
		}
	}
	return processed
}

func (a *App) renewTerminalFinalizationLease(ctx context.Context, cancel context.CancelFunc,
	intent terminalFinalizationIntent, result chan<- error) {
	err := saRenewUntil(ctx, "terminal.finalization.renew", terminalFinalizationLease, func(renewCtx context.Context) error {
		return a.terminalFinalizationOutbox.Renew(renewCtx, intent.Key,
			intent.LeaseOwner, time.Now(), terminalFinalizationLease)
	})
	if err != nil {
		cancel()
	}
	result <- err
}
