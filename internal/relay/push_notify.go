package relay

import (
	"context"
	"encoding/json"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

const pushDispatchContractVersion = ext.PushDispatchContractVersion
const pushReadinessDisabled = ext.PushReadinessDisabled

type pushEvent = ext.PushEvent

// ── relay 事件 → push 发射映射（proposal 发射点清单）。全部 nil-safe、fire-and-forget。──

// kiteSessionDeeplink 使用 notify.Target.AppRoute 生成手机应用打开指定会话时消费的链接。
func kiteSessionDeeplink(sessionID string) string {
	return (notify.Target{Kind: "session", SessionID: sessionID}).AppRoute()
}

// kiteActionDeeplink 落到行动中心的那一个项目上（壳深链矩阵）。行动待办不能复用会话深链：
// 点开只看到一个终端，用户还得自己找回是哪个项目在等他拍板。
func kiteActionDeeplink(actionProjectID string) string {
	return (notify.Target{Kind: "action", ActionProjectID: actionProjectID}).AppRoute()
}

type pushAttentionInput struct {
	owner           string
	sessionID       string
	agent           string
	kind            AttentionKind
	notifType       string
	dedupeKey       string
	actionProjectID string
	target          attentionTarget
	decisionID      string
}

func (a *App) pushAttentionTo(in pushAttentionInput) {
	if a.pushNotifier == nil || in.owner == "" || isDevEscapeActor(in.owner) {
		return
	}
	notifType := in.notifType
	if notifType == "" {
		notifType = notify.TypeSessionBlocked
	}
	title, body := attentionNotificationCopy(in.kind, in.agent, in.target)
	// 说不清「哪个会话」就不推送（与 turnDoneWorthNotifying 同一条原则）：
	// 锁屏上一条没有对象的「会话需要处理」，用户既判断不了要不要马上看，也找不到该去哪。
	if title == "" {
		return
	}
	deeplink, threadID := kiteSessionDeeplink(in.sessionID), in.sessionID
	if in.actionProjectID != "" {
		deeplink, threadID = kiteActionDeeplink(in.actionProjectID), "action:"+in.actionProjectID
	}
	var target wire.NotificationTarget
	if in.decisionID != "" {
		card := notify.Target{Kind: "decision", DecisionID: in.decisionID, SessionID: in.sessionID}
		deeplink, target = card.AppRoute(), wire.NotificationTarget(card)
	}
	a.pushNotifier.Dispatch(pushEvent{
		UserID: in.owner, Product: "kite", NotifType: notifType, Target: target,
		Title: title, Body: body,
		Deeplink: deeplink, DedupeKey: in.dedupeKey,
		ThreadID: threadID, BadgeDelta: 1, TS: time.Now().Unix(),
	})
}

// pushTurnDone 发「一轮完成」（turn.done：threadId=sid 负责设备通知分组、不计角标——信息非待办）。
// generation 非空时用逐轮键去重；不能退回固定 session key，否则 platform 的默认 TTL 会吞同一
// 长命 TUI 会话内后续正常轮。legacy 空 generation 继续空键。message 为 agent 本轮收尾摘要（可空）。
func (a *App) pushTurnDone(owner, sessionID, generation, message string) {
	if a.pushNotifier == nil || owner == "" || isDevEscapeActor(owner) || !turnDoneWorthNotifying(message) {
		return
	}
	a.pushNotifier.Dispatch(turnDonePushEvent(owner, sessionID, generation, "", message))
}

// turnDoneWorthNotifying 判定这一轮值不值得打扰用户：agent 给出了可读收尾摘要才算。没有摘要时，
// 通知只能退化成「一轮已完成 · 有新的进展」——不解释任何事，而主任务通常还没到阶段性成果
// （用户 2026-07-24 反馈）。站内条目与锁屏推送同守此闸，两边不许各说各话。
func turnDoneWorthNotifying(message string) bool {
	return textx.SanitizeForNotify(message, notifySummaryRunes) != ""
}

// pushTurnDoneReliable 供 durable inbox 重试：generation 为空时以 deliveryId 生成稳定键；
// worker 每次未 applied 的 apply 都可安全重新调度，platform push-gateway 按该键抑重。
func turnDonePushEvent(owner, sessionID, generation, deliveryID, message string) pushEvent {
	body := textx.SanitizeForNotify(message, pushSummaryRunes)
	if body == "" {
		body = "云鸢里有新的进展。"
	}
	return pushEvent{
		UserID: owner, Product: "kite", NotifType: "turn.done",
		Title: "一轮已完成", Body: body,
		Deeplink: kiteSessionDeeplink(sessionID), DedupeKey: turnDoneDedupeKeyWithDelivery(sessionID, generation, deliveryID),
		ThreadID: sessionID, BadgeDelta: 0, TS: time.Now().Unix(),
	}
}

func sessionDonePushEvent(owner, sessionID, deliveryID string) pushEvent {
	return pushEvent{
		UserID: owner, Product: "kite", NotifType: "session.done",
		Title: "对话已结束", Body: "云鸢对话已经结束。",
		Deeplink: kiteSessionDeeplink(sessionID), DedupeKey: sessionDoneDedupeKey(sessionID, deliveryID),
		ThreadID: sessionID, BadgeDelta: 0, TS: time.Now().Unix(),
	}
}

// Two minutes cover daemon restarts and tens-of-seconds network interruptions.
const machineOfflineNotifyGrace = 2 * time.Minute

type machineOfflineNotifyResult uint8

const (
	machineOfflineDeferred machineOfflineNotifyResult = iota
	machineOfflineRetained
	machineOfflineCreated
)

func (a *App) pushMachineOffline(owner, machineID, label string, since ...time.Time) machineOfflineNotifyResult {
	if owner == "" || isDevEscapeActor(owner) {
		return machineOfflineDeferred
	}
	if label == "" {
		label = machineID
	}
	offlineSince := time.Now().UTC()
	if len(since) > 0 && !since[0].IsZero() {
		offlineSince = since[0]
	}
	key := "kite:machine.offline:" + machineID + ":" + offlineSince.UTC().Format(time.RFC3339Nano)
	body := "「" + label + "」已离线，正在尝试重连。"
	if a.notify != nil {
		ctx, cancel := context.WithTimeout(a.backgroundParent(), 5*time.Second)
		defer cancel()
		// A retained outage already exists after a relay restart: keep that one
		// until recovery rather than making another headline for the same machine.
		if existing, err := a.hasMachineOfflineNotification(ctx, owner, machineID); err != nil {
			a.log.Warn("machine offline notification deferred", zap.Error(err))
			return machineOfflineDeferred
		} else if existing {
			return machineOfflineRetained
		}
		payload, _ := json.Marshal(map[string]any{"machineId": machineID, "machineLabel": label, "offlineSince": offlineSince})
		_, inserted, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: owner, Type: "machine.offline", Category: notify.CategorySession, Title: "一台机器掉线了", Body: body, Payload: payload, DedupeKey: key})
		if err != nil {
			a.log.Warn("machine offline notification deferred", zap.Error(err))
			return machineOfflineDeferred
		}
		if !inserted {
			return machineOfflineRetained
		}
		if a.registry != nil {
			m, known := a.registry.Get(machineID)
			if !known || m.Online || (len(since) > 0 && !m.OfflineSince.Equal(offlineSince)) {
				a.queueMachineOfflineRecovery(owner, machineID, !known)
				return machineOfflineRetained
			}
		}
	}
	if a.pushNotifier != nil {
		a.pushNotifier.Dispatch(pushEvent{
			UserID: owner, Product: "kite", NotifType: "machine.offline",
			Title: "一台机器掉线了", Body: body, MachineID: machineID,
			Deeplink:  (notify.Target{Kind: "machine", MachineID: machineID}).AppRoute(),
			DedupeKey: key, BadgeDelta: 0, TS: time.Now().Unix(),
		})
	}
	return machineOfflineCreated
}
