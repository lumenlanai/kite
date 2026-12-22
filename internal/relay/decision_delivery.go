package relay

import (
	"context"
	"errors"
	"strconv"
	"time"

	"go.uber.org/zap"
)

// decision_delivery.go —— 答复补送的上限。
//
// 事实记在答复自己身上（agent_decisions.delivery_attempts / delivery_next_at / undeliverable），清扫只拣
// 到期且没被记成「不再送了」的。三种结果：送到了（MarkDecisionDelivered）、永久拒绝（一次就停）、
// 暂时失败（退避，最多 decisionRetryMax 次或 decisionRetryWindow，先到者为准）。

const (
	// decisionUndeliverableUpdate：对方电脑接入程序太旧，收不到消息；电脑以新版本重新连上后续送一次。
	decisionUndeliverableUpdate = "update_required"
	// decisionUndeliverableGaveUp：暂时失败用尽了次数 / 期限，或遇到了永远送不进去的会话。
	decisionUndeliverableGaveUp = "gave_up"

	decisionRetryMax    = 12
	decisionRetryWindow = 24 * time.Hour
	decisionRetryFirst  = time.Minute
	decisionRetryCap    = 30 * time.Minute

	// 运行记录里这类终态用 ref 标出码，网页按码查文案；body 是中文兜底，旧客户端和读 list_action_log 的智能体照样看得懂。
	decisionLogCodePrefix = "code:decision_undeliverable."
)

// errDecisionMainAsking：主对话正停在一个提问上，先不往里塞字。算一次暂时失败，下一轮（退避后）再试。
var errDecisionMainAsking = errors.New("main_asking")

// decisionLastErrorMainAsking 是 delivery_last_error 里记「最近一次失败是因为主对话停在提问上」的简码。
// 因它而 gave_up 的答复，在提问结束（主对话重新能收消息）时放回补送一次，见 rearmMainAskingDecisions。
const decisionLastErrorMainAsking = "main_asking"

// decisionDeliveryState 是一次记账要落库的内容。
type decisionDeliveryState struct {
	Attempts      int
	NextAt        *time.Time
	Undeliverable string
	// MachineID：记成「需更新」时被拒收的电脑（只在 update_required 时有值）。
	MachineID string
	// LastError：这次失败的简码，目前只区分 decisionLastErrorMainAsking。
	LastError string
}

func (st decisionDeliveryState) valid() bool {
	if st.Attempts < 0 {
		return false
	}
	switch st.Undeliverable {
	case "", decisionUndeliverableUpdate, decisionUndeliverableGaveUp:
		return true
	}
	return false
}

// permanentDeliveryRefusal：这个错误是「再送也不会成」的永久拒绝时，返回要记的终态；否则返回空串（暂时失败）。
// 「这台电脑需更新」用 delivery_unsupported（queueSessionDelivery 拒绝太旧的接入程序时的码）。
func permanentDeliveryRefusal(err error) string {
	if err == nil {
		return ""
	}
	switch err.Error() {
	case "delivery_unsupported":
		return decisionUndeliverableUpdate
	case "not_terminal_session", "shell_requires_user", "unsupported_session":
		return decisionUndeliverableGaveUp
	}
	return ""
}

// decisionRetryDelay 是第 attempts 次失败之后要等多久再试：1、2、4、8、16 分钟，之后每 30 分钟一次。
func decisionRetryDelay(attempts int) time.Duration {
	d := decisionRetryFirst
	for i := 1; i < attempts && d < decisionRetryCap; i++ {
		d *= 2
	}
	if d > decisionRetryCap {
		d = decisionRetryCap
	}
	return d
}

// planDecisionRetry 算一次失败之后的账：永久拒绝一次就停；暂时失败累加次数并退避，满次数或超期记 gave_up。
// machineID 是这次被拒收的目标电脑，记成「需更新」时一并落库。
func planDecisionRetry(d AgentDecision, machineID string, err error, now time.Time) decisionDeliveryState {
	if reason := permanentDeliveryRefusal(err); reason != "" {
		st := decisionDeliveryState{Attempts: d.DeliveryAttempts + 1, Undeliverable: reason}
		if reason == decisionUndeliverableUpdate {
			st.MachineID = machineID
		}
		return st
	}
	st := decisionDeliveryState{Attempts: d.DeliveryAttempts + 1}
	if errors.Is(err, errDecisionMainAsking) {
		st.LastError = decisionLastErrorMainAsking
	}
	if st.Attempts >= decisionRetryMax || d.ResolvedAt != nil && now.Sub(*d.ResolvedAt) >= decisionRetryWindow {
		st.Undeliverable = decisionUndeliverableGaveUp
		return st
	}
	next := now.Add(decisionRetryDelay(st.Attempts)).UTC()
	st.NextAt = &next
	return st
}

func (a *App) decisionNow() time.Time {
	if a.decisionClock != nil {
		return a.decisionClock()
	}
	return time.Now()
}

// noteDecisionDeliveryAttempt 记一次补送失败。machineID 是这次送往的电脑。每次先读最新的账再落（CAS）；
// 撞上别处的改动就重读重算，它已经送到 / 已记终态就停。读不到、写不进只记 Warn 并如实返回，不假装记上了。
func (a *App) noteDecisionDeliveryAttempt(d AgentDecision, machineID string, err error) {
	if err == nil || a.decisions == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		cur, found, getErr := a.decisions.GetDecision(ctx, d.Owner, d.ID)
		if getErr != nil || !found {
			a.log.Warn("relay: 答复补送失败的记账读不到该答复", zap.String("decision", d.ID), zap.Error(getErr))
			return
		}
		if cur.DeliveredVia != "" || cur.Undeliverable != "" {
			return
		}
		st := planDecisionRetry(cur, machineID, err, a.decisionNow())
		applied, putErr := a.decisions.NoteDecisionDeliveryAttempt(ctx, cur.Owner, cur.ID, cur.DeliveryAttempts, st)
		if putErr != nil {
			a.log.Warn("relay: 答复补送失败的记账写入失败", zap.String("decision", d.ID), zap.Error(putErr))
			return
		}
		if applied {
			if st.Undeliverable != "" {
				cur.DeliveryAttempts, cur.Undeliverable, cur.DeliveryNextAt = st.Attempts, st.Undeliverable, nil
				cur.DeliveryMachineID, cur.DeliveryLastError = st.MachineID, st.LastError
				a.onDecisionUndeliverable(ctx, cur, err)
			}
			return
		}
	}
	a.log.Warn("relay: 答复补送失败的记账连续撞上并发改动，本次没有记上", zap.String("decision", d.ID))
}

// onDecisionUndeliverable 在一条答复进入「不再送了」时做一次性的收尾：审计、行动运行记录、推给网页。
func (a *App) onDecisionUndeliverable(ctx context.Context, d AgentDecision, cause error) {
	a.log.Info("relay: 答复不再补送", zap.String("decision", d.ID), zap.String("reason", d.Undeliverable), zap.Int("attempts", d.DeliveryAttempts), zap.Error(cause))
	a.audit.Log(AuditEntry{
		Kind: AuditReviewResolve, Actor: d.Owner, MachineID: d.MachineID, SessionID: d.SessionID, Target: d.ID,
		Result: "undeliverable", Detail: "reason=" + d.Undeliverable + " attempts=" + strconv.Itoa(d.DeliveryAttempts),
	})
	if t, ok := a.taskOf(d.TaskID); ok && t.Owner == d.Owner && t.hasCodename() {
		body := "多次没能送到主持，已停止重试。答复已经保存，主持可以随时读到。"
		refs := []string{decisionLogCodePrefix + d.Undeliverable, "decision:" + d.ID}
		if d.Undeliverable == decisionUndeliverableUpdate {
			name := a.undeliverableMachineName(d)
			body = "答复没能送到主持：" + name + "需要更新后才能收到，更新后会自动补送。"
			refs = append(refs, "machine:"+name)
		}
		if _, err := a.appendDossierLog(ctx, t, logKindDecision, body, "relay", refs); err != nil {
			// 这条运行记录是界面说明「为什么没送到」的唯一来源，写不进去要留痕。
			a.log.Warn("relay: 答复不再补送的运行记录没能写入", zap.String("decision", d.ID), zap.String("task", t.ID), zap.Error(err))
		}
	}
	a.broadcastDecision(d.Owner, d)
}

func (a *App) undeliverableMachineName(d AgentDecision) string {
	if name := a.machineNameOnly(d.DeliveryMachineID); name != "" {
		return name
	}
	return "这台电脑"
}

// rearmUpdateRequiredDecisions：一台电脑以带收消息能力的版本重新连上时，把送去它的「需更新」答复重新放回补送，
// 立即各送一次（事件驱动，不靠轮询）。仍然失败就按平常的账重新记。
func (a *App) rearmUpdateRequiredDecisions(machineID string) {
	if a.decisions == nil || a.hub == nil || !a.hub.DaemonSupportsTermDeliver(machineID) {
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil || !owned {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// 被拒收的电脑落在答复自己身上，查询里直接按它过滤；放回去的离开名单，所以一轮一轮取到取空为止。
	seen := map[string]bool{} // 放回去又被拒收回来的不再重复放，免得空转
	for round := 0; round < 20; round++ {
		list, err := a.decisions.ListUndeliverableDecisions(ctx, owner, undeliverableFilter{Reason: decisionUndeliverableUpdate, MachineID: machineID}, 200)
		if err != nil {
			a.log.Warn("relay: 查询需更新的答复失败", zap.String("machine", machineID), zap.Error(err))
			return
		}
		rearmedAny := false
		for _, d := range list {
			if seen[d.ID] {
				continue
			}
			seen[d.ID] = true
			if a.rearmAndRedeliver(ctx, owner, d, decisionUndeliverableUpdate) {
				rearmedAny = true
			}
		}
		if !rearmedAny {
			return
		}
	}
}

// rearmMainAskingDecisions：主对话从提问里出来了（回到可收消息），把这条行动里因它停在提问上而 gave_up 的答复
// 放回补送一次。只在主对话此刻在线且没停在提问上时做；放回后若仍失败，照平常的账重新记。
func (a *App) rearmMainAskingDecisions(ctx context.Context, t AgentTask, main Session) {
	if a.decisions == nil {
		return
	}
	if _, waiting := a.currentSessionQuestions(main.ID); waiting {
		return
	}
	list, err := a.decisions.ListUndeliverableDecisions(ctx, t.Owner,
		undeliverableFilter{Reason: decisionUndeliverableGaveUp, TaskID: t.ID, LastError: decisionLastErrorMainAsking}, 200)
	if err != nil {
		a.log.Warn("relay: 查询因主对话停在提问上而放弃补送的答复失败", zap.String("task", t.ID), zap.Error(err))
		return
	}
	for _, d := range list {
		a.rearmAndRedeliver(ctx, t.Owner, d, decisionUndeliverableGaveUp)
	}
}

// rearmAndRedeliver 把一条终态为 reason 的答复放回补送并立即送一次；返回是否真的放回了。
func (a *App) rearmAndRedeliver(ctx context.Context, owner string, d AgentDecision, reason string) bool {
	rearmed, err := a.decisions.RearmUndeliverableDecision(ctx, owner, d.ID, reason)
	if err != nil {
		a.log.Warn("relay: 答复重新放回补送失败", zap.String("decision", d.ID), zap.String("reason", reason), zap.Error(err))
		return false
	}
	if !rearmed {
		return false
	}
	d.Undeliverable, d.DeliveryAttempts, d.DeliveryNextAt, d.DeliveryMachineID, d.DeliveryLastError = "", 0, nil, "", ""
	a.broadcastDecision(owner, d)
	a.redeliverDecisionOnce(ctx, d)
	return true
}

// redeliverDecisionOnce 把一条答复按它此刻该走的路径送一次（补送清扫与升级后续送共用）：
// 代号行动送给此刻的主对话（发问的就是它则原路送回），其余原路送回发问会话。
func (a *App) redeliverDecisionOnce(ctx context.Context, d AgentDecision) {
	t, ok := a.taskOf(d.TaskID)
	if !ok || !t.hasCodename() || t.Owner != d.Owner {
		a.deliverDecisionDirect(d)
		return
	}
	if t.codenameState() == actionStateEnded {
		return
	}
	if main, live := a.mainLive(t); live {
		a.redeliverDecisionToMain(t, main, d)
	}
}

func (a *App) redeliverDecisionToMain(t AgentTask, main Session, d AgentDecision) {
	if d.SessionID == main.ID || a.askedByMember(t, d) { // 发问的是此刻的主对话或本行动的成员：走原路送回它自己
		a.deliverDecisionDirect(d)
		return
	}
	a.forwardDecisionToMain(t, main, d)
}
