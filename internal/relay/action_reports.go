package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

const (
	WorkReportSchemaV1 = "kite.work-report.v1"

	WorkReportDone    = "done"
	WorkReportPartial = "partial"
	WorkReportBlocked = "blocked"

	// 评审结论：这一步的产出是**对别人的活下的判断**时填它。
	//
	// 🔴 与 completion_state 是两件事，别混：completion_state 说的是「我这一步做完没有」，
	// 一个审查节点把该审的都审完了，它的 completion_state 就是 done——2026-08-29 生产实况
	// 正是如此，而它的结论是「不整体放行」。那句结论此前只存在于 summary 正文里，
	// 要经「审查写进正文 → 领队读懂 → 领队填 redo」两次人工传递才变得成行为，第二次断了整条链就断。
	WorkReportReviewAccept  = "accept"
	WorkReportReviewChanges = "changes"

	InboxWorkReportSubmitted = "work_report_submitted"
	InboxDecisionRequested   = "decision_requested"
	InboxWorkerNeedsReview   = "worker_needs_review"
	InboxWorkReportAccepted  = "work_report_accepted"
	InboxChangesRequested    = "changes_requested"

	// 执行智能体的兜底完成信号。
	//
	// 🔴 worker 跑完一轮却没调提交报告工具（跑偏了、忘了、卡在原生提示上）时，relay 此前一个事件
	// 都不产生：领队只能干等到超时，用户看到的是「一个工单永远在跑」。这两类事件把「它这一轮停了」
	// 与「它卡住在等人」如实告诉领队，让它能去看一眼而不是空等。
	InboxWorkerTurnIdle = "worker_turn_idle"
	InboxWorkerBlocked  = "worker_blocked"

	// InboxWorkerFailed 是「这一步真的失败了」。
	//
	// 🔴 无人值守那条路此前把失败**只写进工单状态**：工单 failed、节点 failed、claim 归还，
	// 一条事件都不产生。而界面上「这一步为什么没成」只有一个来源——收件箱里挂在这张工单上的
	// 那条原因（inboxReasonByOrder）。于是 2026-08-28 生产实拍：ui_handoff 撞满 30 分钟
	// 被收割，时间线停在「派给 ubuntu · claude: ⑤ …」之后一片空白，顶部徽标还写着「执行中」、
	// 进展写着「已完成 3 / 7」。用户看到的是一切正常，真相是链条 52 分钟前就断了。
	//
	// 它必须在把工单落成 failed **之前**写：workerSignalWorthReporting 会把已进终态的工单
	// 上的信号当噪音挡掉（那条规则本身是对的——被围栏杀掉的 PTY 收尾时确实没有新信息）。
	InboxWorkerFailed = "worker_failed"

	// InboxUserMessage 是用户中途对一场行动说的一句话。
	//
	// 🔴 此前用户只有「被问到时」才有一个说话的口子。想中途说「先别动那个仓库」「第 3 步不用做了」，
	// 没有任何地方可说——只能暂停、取消、重开一场。
	//
	// 它落在**同一条收件箱序列**上，这就是它的持久化：不新造第二条投递通道。领队没有常驻会话，
	// 话不会"送"给谁，只会在下一次评估被唤起时读到；读到之后这条事件被结清，
	// 界面据此把「还没读到」翻成「已交给领队」。
	InboxUserMessage = "user_message"

	WorkReportDecisionAccept         = "accepted"
	WorkReportDecisionRequestChanges = "changes_requested"

	maxWorkReportJSONBytes = 48 << 10
	// maxWorkReportSummaryFullRunes 是全文留存的上限。
	//
	// 🔴 它**不计入** maxWorkReportJSONBytes。那个上限管的是摘录与结构化字段；全文单独算——
	// 不然一份 1.3 万字的中文报告（全文 40KB + 摘录 24KB）会在仓储门口被整个拒掉，
	// 执行体明明做完了，用户看到的却是「结果没能收下」。这个坑是用 ASCII 表格造的长报告
	// 用例测不出来的（一个字一个字节），中文一个字三个字节。落库字段是 MEDIUMTEXT（16MB），
	// 262144 个字最多 1MB。
	maxWorkReportSummaryFullRunes = 262144
	// maxWorkReportSummaryRunes 是一份报告正文的上限。
	//
	// 提成常量是为了让**上游产出那一节**能引用它：独立审查的合同是
	// 「拿着上一步的报告逐条核对」，那它的正文预算就该保证一份完整的报告放得下——
	// 两个数之间的关系写下来，才不会在某一天有人调大这个上限时悄悄失效。
	maxWorkReportSummaryRunes = 8192
	// maxSubmitWorkReportArgumentBytes 是提交报告工具单次入参的防御上限。它比落库上限宽，
	// 因为入参里可能内联携带一份尚未转存对象存储的结构化 result。
	maxSubmitWorkReportArgumentBytes = 320 << 10
	maxInboxCallerIdempotencyRunes   = 160
	// maxInboxAckBatch 是一次结清多少条收件箱事件的上限。调用方按它切批——
	// 整批递进去会被判无效，于是一条都清不掉。
	maxInboxAckBatch = 128
)

type WorkReportChange = ext.WorkReportChange

// StructuredResultRef is the only representation of a generic result retained in SQL.
// The body itself remains in object storage; delegate responses deliberately project this
// reference without StorageRef so callers never receive a storage URL or internal key.
type StructuredResultRef struct {
	Schema     string `json:"schema"`
	StorageRef string `json:"storageRef"`
	SHA256     string `json:"sha256"`
	SizeBytes  int64  `json:"sizeBytes"`
}

func decodeStructuredResultRef(raw json.RawMessage) (StructuredResultRef, bool) {
	var ref StructuredResultRef
	if len(raw) == 0 || json.Unmarshal(raw, &ref) != nil {
		return StructuredResultRef{}, false
	}
	if !ids.ValidOpaqueID(ref.Schema, 128) ||
		!strings.HasPrefix(ref.StorageRef, "archive://") ||
		!validActionText(ref.StorageRef, 1024, true) || ref.SizeBytes <= 0 {
		return StructuredResultRef{}, false
	}
	digest, err := hex.DecodeString(ref.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return StructuredResultRef{}, false
	}
	return ref, true
}

type WorkReport = ext.WorkReport

type DecisionInboxPayload = ext.DecisionInboxPayload

type DecisionInboxEvent = ext.DecisionInboxEvent

type WorkReportDecision = ext.WorkReportDecision

type ActionDecisionRequest = ext.ActionDecisionRequest

// ActionUserMessage 是用户中途对一场行动说的一句话。
//
// 它**不触发任何取消**、不改工单状态：暂停的意思是「不再派新的活」，插话的意思是
// 「领队下一次评估时把这句话一起读进去」。两者都不会伸手去掐一个正在干活的智能体。
type ActionUserMessage = ext.ActionUserMessage

// PendingActionDecisionCount 是一场行动里还没答复的提问条数。
type PendingActionDecisionCount = ext.PendingActionDecisionCount

func normalizeActionUserMessage(message *ActionUserMessage) {
	message.Owner = strings.TrimSpace(message.Owner)
	message.ProjectID = strings.TrimSpace(message.ProjectID)
	message.Text = strings.TrimSpace(message.Text)
}

func validActionUserMessage(message ActionUserMessage) bool {
	return ids.ValidOpaqueID(message.Owner, 191) &&
		ids.ValidOpaqueID(message.ProjectID, 64) &&
		validActionText(message.Text, maxActionUserMessageRunes, true) &&
		!message.Now.IsZero()
}

// maxActionUserMessageRunes 与用户答复待决策同一个上限：这两件事在服务端是同一条投递通道，
// 长度上限不该因为「从哪个输入框发出来」而不同。
const maxActionUserMessageRunes = 4096

// actionUserMessageEventKey 是这句话的幂等键。
//
// 同一秒内的同一句话折成一条（那就是双击发送），跨秒的重复视为用户真的又说了一遍——
// 把人为重复吞掉会让他以为没发出去。
func actionUserMessageEventKey(owner, projectID, text string, now time.Time) string {
	digest := sha256.Sum256([]byte(owner + "\x00" + projectID + "\x00" + text))
	return "user-message:" + hex.EncodeToString(digest[:12]) + ":" +
		strconv.FormatInt(now.Unix(), 10)
}

// actionUserMessageDisposition 是「这一刻这句话怎么处理」。
//
// 🔴 上一版这里是二值的「收 / 不收」：在跑时拒收，要说话先手动暂停。理由是「领队的评估是
// 一次性调用，话说在它已经开始之后这一轮读不到」——那是一条**实现约束被原样翻译成了用户
// 动作**。用户想说一句「先别动那个仓」，要先找到暂停、按下、等它停、再说话。本版推翻它：
// 照收，排队，本轮结束时连同这一轮的进展一起交给领队。
//
// 判定仍然在服务端（前端把按钮换个位置只是同一条规则的表达；判据留在这里，否则多开一个
// 标签页就绕过去了），换的只是结论的值域。
type actionUserMessageDisposition int

const (
	// actionUserMessageReject：终态。收下一句没人会读的话，比拒收更糟。
	//
	// 🔴 零值必须是拒收：以后加了新状态而忘了在这里登记时，它会被挡在门外而不是悄悄放行。
	actionUserMessageReject actionUserMessageDisposition = iota
	// actionUserMessageAnswer：正等着人拍板，这句话就是最早那条待答提问的答复，立即投递。
	actionUserMessageAnswer
	// actionUserMessageHold：还没开工或已暂停，收下待领——领队下一次被唤起时读到。
	actionUserMessageHold
	// actionUserMessageQueue：正在跑或在等名额，排队——本轮结束时连同进展一起带上去。
	actionUserMessageQueue
)

// actionUserMessageDispositionOf 只看状态，因为状态就是判据本身。
//
// 这条规则没错，错的是**写进状态的那个值**。
//
// 2026-08-28 生产实拍（行动 ap_128d2ea4）：n2 因动作面带 production 被硬拒——那是「要人拍板」，
// 可它被记成了 `waiting_resource`（等资源）。于是这里如实地按「在等名额」把用户那句话排了队，
// 而队要靠领队下一轮才读得走，领队下一轮又要等 n2 派发成功——n2 永远派不出去。
// 用户 04:44:03 发出的那句话 acked_at 一直是 NULL，领队调用数纹丝不动。
//
// 修的地方在 RequestDecision（见 actionDecisionTakesOverProject）：真的在等人拍板时，
// 状态就要写成 waiting_decision。**状态名不只是排查时的措辞，它实际决定了系统行为。**
func actionUserMessageDispositionOf(state string) actionUserMessageDisposition {
	switch state {
	case ActionProjectWaitingDecision:
		return actionUserMessageAnswer
	case ActionProjectRunning, ActionProjectWaitingResource:
		return actionUserMessageQueue
	case ActionProjectPaused, ActionProjectDraft:
		return actionUserMessageHold
	default:
		return actionUserMessageReject
	}
}

// actionUserMessageAcceptable 报告这一刻这句话落不落得进收件箱。
//
// 它不再是判据本身（判据是上面那个三值的 disposition），只是仓储层「要不要写」的薄封装：
// 除终态外都收。三层各自判一次是刻意的——HTTP 那层判「怎么处理」，两套仓储在**同一个事务 /
// 同一把锁**里再判一次「这一刻还收不收」，否则一次并发的取消就能让一句话落在已经结束的行动上。
func actionUserMessageAcceptable(state string) bool {
	return actionUserMessageDispositionOf(state) != actionUserMessageReject
}

// WorkerSignal 是执行智能体的兜底完成信号。它**不改工单状态**——「一轮停了」不等于「做完了」，
// 也不等于「要转人工」；它只是让领队知道该去看一眼。状态迁移仍由报告 / 决策 / 转评审那几条路负责。
type WorkerSignal = ext.WorkerSignal

func normalizeWorkerSignal(signal *WorkerSignal) {
	signal.Owner = strings.TrimSpace(signal.Owner)
	signal.ProjectID = strings.TrimSpace(signal.ProjectID)
	signal.WorkOrderID = strings.TrimSpace(signal.WorkOrderID)
	signal.SessionID = strings.TrimSpace(signal.SessionID)
	signal.Type = strings.TrimSpace(signal.Type)
	signal.Reason = strings.TrimSpace(signal.Reason)
	signal.IdempotencyKey = strings.TrimSpace(signal.IdempotencyKey)
}

func validWorkerSignal(signal WorkerSignal) bool {
	switch signal.Type {
	case InboxWorkerTurnIdle, InboxWorkerBlocked, InboxWorkerFailed:
	default:
		return false
	}
	return ids.ValidOpaqueID(signal.Owner, 191) &&
		ids.ValidOpaqueID(signal.ProjectID, 64) &&
		ids.ValidOpaqueID(signal.WorkOrderID, 64) &&
		signal.Attempt > 0 &&
		ids.ValidOpaqueID(signal.SessionID, 64) &&
		validActionText(signal.Reason, 2048, false) &&
		ids.ValidOpaqueID(signal.IdempotencyKey, maxInboxCallerIdempotencyRunes) &&
		!signal.Now.IsZero()
}

func actionWorkerSignalEventKey(signalType, key string) string {
	return signalType + ":" + key
}

// workerSignalWorthReporting：工单已经有结论了就别再报「它停了」——那只是被围栏杀掉的 PTY
// 在收尾，对领队没有任何新信息，只会把收件箱刷成噪音。
func workerSignalWorthReporting(state string) bool {
	return !actionWorkOrderSettled(state)
}

// actionWorkOrderSettled 报告一张工单是不是已经有了最终结论。
//
// changes_requested / needs_review / blocked **不算**：它们都还等着谁做点什么。
// 只有验收通过、失败、被取消这三种才是「这一步已经结束了」。
func actionWorkOrderSettled(state string) bool {
	switch state {
	case WorkOrderAccepted, WorkOrderFailed, WorkOrderCancelled:
		return true
	default:
		return false
	}
}

type WorkOrderReviewMark = ext.WorkOrderReviewMark

func actionReportIndex(workOrderID string, attempt uint32) string {
	return workOrderID + "\x00" + uint32String(attempt)
}

func actionReportIdempotencyIndex(owner, workOrderID string, attempt uint32, key string) string {
	return owner + "\x00" + actionReportIndex(workOrderID, attempt) + "\x00" + key
}

func actionInboxIdempotencyIndex(owner, projectID, key string) string {
	return owner + "\x00" + projectID + "\x00" + key
}

func actionInboxEventID(owner, projectID, key string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + projectID + "\x00" + key))
	return "in_" + hex.EncodeToString(sum[:16])
}

func actionReportDecisionEventKey(key string) string {
	return "report-decision:" + key
}

func actionDecisionRequestEventKey(key string) string {
	return "decision-request:" + key
}

func actionNeedsReviewEventKey(key string) string {
	return "needs-review:" + key
}

func uint32String(value uint32) string {
	if value == 0 {
		return "0"
	}
	var buf [10]byte
	pos := len(buf)
	for value > 0 {
		pos--
		buf[pos] = byte('0' + value%10)
		value /= 10
	}
	return string(buf[pos:])
}

func uint64String(value uint64) string {
	if value == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for value > 0 {
		pos--
		buf[pos] = byte('0' + value%10)
		value /= 10
	}
	return string(buf[pos:])
}

func normalizeWorkReport(report *WorkReport) bool {
	report.Owner = strings.TrimSpace(report.Owner)
	report.ProjectID = strings.TrimSpace(report.ProjectID)
	report.WorkOrderID = strings.TrimSpace(report.WorkOrderID)
	report.SessionID = strings.TrimSpace(report.SessionID)
	report.Schema = strings.TrimSpace(report.Schema)
	report.CompletionState = strings.TrimSpace(report.CompletionState)
	report.ReviewDecision = strings.ToLower(strings.TrimSpace(report.ReviewDecision))
	report.Summary = strings.TrimSpace(report.Summary)
	report.IdempotencyKey = strings.TrimSpace(report.IdempotencyKey)
	for i := range report.Changes {
		report.Changes[i].Repo = strings.TrimSpace(report.Changes[i].Repo)
		report.Changes[i].Ref = strings.TrimSpace(report.Changes[i].Ref)
		report.Changes[i].Summary = strings.TrimSpace(report.Changes[i].Summary)
	}
	// 辅助字段超限**截断留痕**，不整份拒收；重复去重而不是拒。
	fitWorkReportCollections(report)
	return true
}

// 报告里各集合的条数上限。超出的部分不丢：移进全文附录，集合末尾留一条「另有 N 条见全文」。
const (
	maxWorkReportEvidenceRefs     = 64
	maxWorkReportEvidenceRunes    = 1024
	maxWorkReportDecisionRequests = 16
	maxWorkReportFollowUps        = 32
	maxWorkReportListItemRunes    = 2048
	maxWorkReportChanges          = 32
)

// fitWorkReportCollections 把 evidence_refs / decision_requests / follow_ups / changes 收进上限之内。
//
// 🔴 2026-09-06 实际运行验证（J1）：执行体把 14 条目标 × 删前删后 × 四仓快照逐条列成 85 条证据引用，
// 超过 64 条，整份 done 报告被仓储拒收，抢救路硬编码成 partial + 空证据引用——一步事实上 100% 完成、
// 证据最齐的报告，进入状态机时变成「只做了一部分」且一条证据都没有。任务书从没告诉过它这个上限。
//
// 用户口径：规范性问题不能把整体结果做成假阴。所以这里做的是：
//  1. 逐条清洗（去首尾空白、剥控制字符、按单条字数截）、去重（保留先出现的那条）；
//  2. 超过条数上限的，以及让整份报告超出字节预算的，从末尾起移进全文附录；
//  3. 集合末尾留一条「另有 N 条见全文附录」，全文（summary_full）尾部追加附录原文；
//  4. completion_state 一个字不碰——那是执行体自己的声明。
func fitWorkReportCollections(report *WorkReport) {
	if report == nil {
		return
	}
	evidence, evidenceOver := clampStringSet(report.EvidenceRefs, maxWorkReportEvidenceRefs, maxWorkReportEvidenceRunes)
	decisions, decisionsOver := clampStringSet(report.DecisionRequests, maxWorkReportDecisionRequests, maxWorkReportListItemRunes)
	followUps, followUpsOver := clampStringSet(report.FollowUps, maxWorkReportFollowUps, maxWorkReportListItemRunes)
	changes, changesOver := clampWorkReportChanges(report.Changes, maxWorkReportChanges)
	report.EvidenceRefs, report.DecisionRequests, report.FollowUps, report.Changes = evidence, decisions, followUps, changes
	// 字节预算：仓储只量摘录与结构化字段（validWorkReport）。超了就从最大的那个集合末尾往附录里挪，
	// 挪到装得下为止；集合都空了还超，那是正文本身的事，交给 validWorkReport 如实拒。
	for guard := 0; guard < 1024 && workReportOverBudget(*report); guard++ {
		switch largest := largestWorkReportCollection(*report); largest {
		case "evidence":
			evidenceOver = append([]string{report.EvidenceRefs[len(report.EvidenceRefs)-1]}, evidenceOver...)
			report.EvidenceRefs = report.EvidenceRefs[:len(report.EvidenceRefs)-1]
		case "decisions":
			decisionsOver = append([]string{report.DecisionRequests[len(report.DecisionRequests)-1]}, decisionsOver...)
			report.DecisionRequests = report.DecisionRequests[:len(report.DecisionRequests)-1]
		case "followUps":
			followUpsOver = append([]string{report.FollowUps[len(report.FollowUps)-1]}, followUpsOver...)
			report.FollowUps = report.FollowUps[:len(report.FollowUps)-1]
		case "changes":
			changesOver = append([]WorkReportChange{report.Changes[len(report.Changes)-1]}, changesOver...)
			report.Changes = report.Changes[:len(report.Changes)-1]
		default:
			guard = 1024
		}
	}
	var appendix strings.Builder
	writeOverflowSection(&appendix, "evidence_refs", evidenceOver)
	writeOverflowSection(&appendix, "decision_requests", decisionsOver)
	writeOverflowSection(&appendix, "follow_ups", followUpsOver)
	if len(changesOver) > 0 {
		lines := make([]string, 0, len(changesOver))
		for _, change := range changesOver {
			lines = append(lines, strings.TrimSpace(change.Repo+" "+change.Ref+" "+change.Summary))
		}
		writeOverflowSection(&appendix, "changes", lines)
	}
	if appendix.Len() == 0 {
		return
	}
	if len(evidenceOver) > 0 {
		report.EvidenceRefs = append(report.EvidenceRefs, overflowMarker(len(evidenceOver)))
	}
	if len(decisionsOver) > 0 {
		report.DecisionRequests = append(report.DecisionRequests, overflowMarker(len(decisionsOver)))
	}
	if len(followUpsOver) > 0 {
		report.FollowUps = append(report.FollowUps, overflowMarker(len(followUpsOver)))
	}
	if len(changesOver) > 0 {
		report.Changes = append(report.Changes, WorkReportChange{
			Repo: "kite", Ref: "appendix", Summary: overflowMarker(len(changesOver)),
		})
	}
	full := report.SummaryFull
	if strings.TrimSpace(full) == "" {
		full = report.Summary
	}
	full = strings.TrimRight(full, "\n") + "\n\n## 附录：超出条数上限的条目（云鸢代为移入，原文未改）\n" + appendix.String()
	if utf8.RuneCountInString(full) > maxWorkReportSummaryFullRunes {
		full = truncateRunes(full, maxWorkReportSummaryFullRunes-64) + "\n\n（附录超出全文上限，其余略）"
	}
	report.SummaryFull = full
}

func overflowMarker(count int) string {
	return "（另有 " + strconv.Itoa(count) + " 条见报告全文附录）"
}

func writeOverflowSection(builder *strings.Builder, name string, items []string) {
	if len(items) == 0 {
		return
	}
	builder.WriteString("### " + name + "（另有 " + strconv.Itoa(len(items)) + " 条）\n")
	for _, item := range items {
		builder.WriteString("- " + item + "\n")
	}
}

// clampStringSet 清洗、去重、按条数上限切分：返回留下的与溢出的（溢出保持原序）。
func clampStringSet(values []string, maxItems, maxRunes int) (kept, overflow []string) {
	seen := make(map[string]struct{}, len(values))
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		value = sanitizeActionText(value, maxRunes)
		if value == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		cleaned = append(cleaned, value)
	}
	if len(cleaned) <= maxItems {
		return cleaned, nil
	}
	// 留一个位置给「另有 N 条」那条标记。
	keep := maxItems - 1
	if keep < 0 {
		keep = 0
	}
	return cleaned[:keep], cleaned[keep:]
}

func clampWorkReportChanges(changes []WorkReportChange, maxItems int) (kept, overflow []WorkReportChange) {
	cleaned := make([]WorkReportChange, 0, len(changes))
	for _, change := range changes {
		change.Repo = sanitizeActionText(change.Repo, 191)
		change.Ref = sanitizeActionText(change.Ref, 512)
		change.Summary = sanitizeActionText(change.Summary, 2048)
		if change.Repo == "" && change.Ref == "" && change.Summary == "" {
			continue
		}
		cleaned = append(cleaned, change)
	}
	if len(cleaned) <= maxItems {
		return cleaned, nil
	}
	keep := maxItems - 1
	if keep < 0 {
		keep = 0
	}
	return cleaned[:keep], cleaned[keep:]
}

// sanitizeActionText 把一段自由文本收进 validActionText 能接受的形状：去首尾空白、剥掉控制字符、按字数截。
// 剥不干净（非法 UTF-8）就返回空串，由调用方丢掉。
func sanitizeActionText(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) {
		return ""
	}
	var builder strings.Builder
	for _, r := range value {
		if r == 0 || (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			continue
		}
		builder.WriteRune(r)
	}
	value = strings.TrimSpace(builder.String())
	if utf8.RuneCountInString(value) > maxRunes {
		value = strings.TrimSpace(truncateRunes(value, maxRunes-1)) + "…"
	}
	return value
}

func workReportOverBudget(report WorkReport) bool {
	sized := report
	sized.SummaryFull = ""
	raw, err := json.Marshal(sized)
	if err != nil {
		return false
	}
	return len(raw) > maxWorkReportJSONBytes
}

func largestWorkReportCollection(report WorkReport) string {
	sizes := map[string]int{}
	sizes["evidence"] = jsonBytesOf(report.EvidenceRefs)
	sizes["decisions"] = jsonBytesOf(report.DecisionRequests)
	sizes["followUps"] = jsonBytesOf(report.FollowUps)
	sizes["changes"] = jsonBytesOf(report.Changes)
	largest, best := "", 0
	for _, name := range []string{"evidence", "changes", "followUps", "decisions"} {
		if sizes[name] > best && collectionLen(report, name) > 0 {
			largest, best = name, sizes[name]
		}
	}
	return largest
}

func collectionLen(report WorkReport, name string) int {
	switch name {
	case "evidence":
		return len(report.EvidenceRefs)
	case "decisions":
		return len(report.DecisionRequests)
	case "followUps":
		return len(report.FollowUps)
	case "changes":
		return len(report.Changes)
	}
	return 0
}

func jsonBytesOf(value any) int {
	raw, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(raw)
}

func cloneWorkReportInput(report WorkReport) WorkReport {
	report.Result = append(json.RawMessage(nil), report.Result...)
	report.Changes = cloneActionSlice(report.Changes)
	report.EvidenceRefs = cloneActionSlice(report.EvidenceRefs)
	report.DecisionRequests = cloneActionSlice(report.DecisionRequests)
	report.FollowUps = cloneActionSlice(report.FollowUps)
	return report
}

func cloneActionSlice[T any](values []T) []T {
	if values == nil {
		return nil
	}
	out := make([]T, len(values))
	copy(out, values)
	return out
}

func workReportCollectionsPresent(report WorkReport) bool {
	return report.Changes != nil &&
		report.EvidenceRefs != nil &&
		report.DecisionRequests != nil &&
		report.FollowUps != nil
}

func validWorkReport(report WorkReport) bool {
	if !ids.ValidOpaqueID(report.Owner, 191) ||
		!ids.ValidOpaqueID(report.ProjectID, 64) ||
		!ids.ValidOpaqueID(report.WorkOrderID, 64) ||
		report.Attempt == 0 ||
		!ids.ValidOpaqueID(report.SessionID, 64) ||
		!validActionText(report.Summary, maxWorkReportSummaryRunes, true) ||
		!ids.ValidOpaqueID(report.IdempotencyKey, 191) ||
		!workReportCollectionsPresent(report) ||
		len(report.Changes) > maxWorkReportChanges {
		return false
	}
	switch report.CompletionState {
	case WorkReportDone, WorkReportPartial, WorkReportBlocked:
	default:
		return false
	}
	// 评审结论可以不填（不是评审节点、老数据）；填了就必须是那两个值之一。
	switch report.ReviewDecision {
	case "", WorkReportReviewAccept, WorkReportReviewChanges:
	default:
		return false
	}
	for _, change := range report.Changes {
		if !ids.ValidOpaqueID(change.Repo, 191) ||
			!validActionText(change.Ref, 512, true) ||
			!validActionText(change.Summary, 2048, true) {
			return false
		}
	}
	if report.SummaryFull != "" &&
		!validActionText(report.SummaryFull, maxWorkReportSummaryFullRunes, false) {
		return false
	}
	// 字节上限只量摘录与结构化字段；全文另有自己的上限（见 maxWorkReportSummaryFullRunes）。
	sized := report
	sized.SummaryFull = ""
	raw, err := json.Marshal(sized)
	if err != nil {
		return false
	}
	// Generic results are always persisted as a typed storage reference. Recognize
	// that shape before applying legacy schema-literal compatibility, so an explicit
	// declaration named like either old schema cannot be hijacked by the old path.
	if len(report.Result) > 0 {
		if ref, ok := decodeStructuredResultRef(report.Result); ok {
			return ref.Schema == report.Schema && len(raw) <= maxWorkReportJSONBytes
		}
	}
	// 到这里说明 result 不是结构化结果引用：任何 schema 都只能提交空 result。
	// 结果体一律走对象存储 + 引用，落库行里不再内联任何产品自定义 JSON。
	return len(report.Result) == 0 && len(raw) <= maxWorkReportJSONBytes
}

func workReportIntentEqual(left, right WorkReport) bool {
	if !workReportResultEqual(left.Result, right.Result) {
		return false
	}
	left.Result, right.Result = nil, nil
	left.Revision, right.Revision = 0, 0
	left.CreatedAt, right.CreatedAt = time.Time{}, time.Time{}
	left.UpdatedAt, right.UpdatedAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(left, right)
}

func workReportResultEqual(left, right json.RawMessage) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == 0 && len(right) == 0
	}
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil ||
		json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

func normalizeDecisionRequest(request *ActionDecisionRequest) bool {
	request.Owner = strings.TrimSpace(request.Owner)
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.WorkOrderID = strings.TrimSpace(request.WorkOrderID)
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.Question = strings.TrimSpace(request.Question)
	request.QuestionCode = strings.TrimSpace(request.QuestionCode)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	var ok bool
	if request.Options, ok = normalizeStringSet(request.Options, 16, 512); !ok {
		return false
	}
	if request.OptionCodes, ok = normalizeStringSet(request.OptionCodes, 16, 512); !ok {
		return false
	}
	// 🔴 空切片与 nil 在这里不是一回事：payload 落库要过一次 JSON 往返，
	// omitempty 会把空切片写没，读回来就成了 nil。幂等重放靠 reflect.DeepEqual 比 payload，
	// 一边空切片一边 nil 就会被判成「同一个幂等键、不同的内容」而冲突。
	// 归一化到 nil，两次调用才真的相等。
	if len(request.Options) == 0 {
		request.Options = nil
	}
	if len(request.OptionCodes) == 0 {
		request.OptionCodes = nil
	}
	if len(request.QuestionParams) == 0 {
		request.QuestionParams = nil
	}
	return true
}

// validDecisionAsk 判定这条问话「有没有话可说」。
//
// 云鸢自己发问时**只给码**，Question 正文是空的——那不是漏填。
// 此前这里一律要求 Question 非空，改成回码之后问话会被这道校验直接挡掉：
// 行动静静停在等人，用户收不到任何提醒。领队/执行体自己写的问话仍走正文，那条不放宽。
func validDecisionAsk(request ActionDecisionRequest) bool {
	if request.QuestionCode != "" {
		return validActionText(request.QuestionCode, 128, true) &&
			validActionText(request.Question, 4096, false)
	}
	return validActionText(request.Question, 4096, true)
}

func validDecisionRequest(request ActionDecisionRequest) bool {
	return ids.ValidOpaqueID(request.Owner, 191) &&
		ids.ValidOpaqueID(request.ProjectID, 64) &&
		(request.WorkOrderID == "" || ids.ValidOpaqueID(request.WorkOrderID, 64)) &&
		(request.WorkOrderID == "" || request.Attempt > 0) &&
		validDecisionSessionID(request) &&
		validDecisionAsk(request) &&
		ids.ValidOpaqueID(request.IdempotencyKey, maxInboxCallerIdempotencyRunes) &&
		!request.Now.IsZero()
}

// validDecisionSessionID 判定问话该不该指名一个会话。
//
// 🔴 领队不再占一把 PTY 之后，**行动级**的问话没有会话可依附——空会话号在这里是合法的，
// 不是漏填。此前这里一律要求非空，等于把「等待名额」「下一步定不下来」这类问话全部挡在门外：
// 行动会静静地停在那里，用户既收不到提醒，也无从知道它在等自己。
//
// 工单级的问话不放宽：它必须指名挂在哪一次执行上，否则答复无处可去。
// validWorkReportDecisionSession 判定裁决该不该指名一个领队会话。
//
// 🔴 与 validDecisionSessionID 同一个道理，而且这一条更要命：领队不再占 PTY 之后
// 它的会话号本来就是空的，而**每一条裁决都要经过这道校验**。此前一律要求非空，
// 结果是 harness 的裁决**一条都落不了账**——节点交了报告就永远停在等验收上，
// 整场行动卡在第一批，而且日志上只有一行 Warn。
//
// 仓储侧仍然比对 project.OrchestratorSessionID 与这里给的值（空对空也算相等），
// 所以放宽的只是「必须非空」这个形状要求，不是归属校验。
func validWorkReportDecisionSession(decision WorkReportDecision) bool {
	if decision.OrchestratorSessionID == "" {
		return true
	}
	return ids.ValidOpaqueID(decision.OrchestratorSessionID, 64)
}

func validDecisionSessionID(request ActionDecisionRequest) bool {
	if request.WorkOrderID == "" && request.SessionID == "" {
		return true
	}
	// 无人值守执行体同样没有会话可依附。
	//
	// 上面那句「否则答复无处可去」对 PTY 执行体成立——答复靠会话注入。但一次性调用不是：
	// 它阻塞在 request_review 上，答复顺着 reviewReqId 走 review.response 回去
	// （见 deliverReviewAnswerFromAction）。有回程就不该被这道门挡住。
	//
	// 这是同一条约束第三次撞上「headless 没有会话」：先是领队不再占 PTY，
	// 再是行动级问话（上面那一段），现在是无人值守执行体。判据始终该是
	// 「答复有没有地方去」，而不是「有没有会话」。
	if request.ReviewReqID != "" && request.SessionID == "" {
		return ids.ValidOpaqueID(request.ReviewReqID, 191)
	}
	return ids.ValidOpaqueID(request.SessionID, 64)
}

func normalizeWorkOrderReviewMark(mark *WorkOrderReviewMark) {
	mark.Owner = strings.TrimSpace(mark.Owner)
	mark.ProjectID = strings.TrimSpace(mark.ProjectID)
	mark.WorkOrderID = strings.TrimSpace(mark.WorkOrderID)
	mark.SessionID = strings.TrimSpace(mark.SessionID)
	mark.Reason = strings.TrimSpace(mark.Reason)
	mark.IdempotencyKey = strings.TrimSpace(mark.IdempotencyKey)
}

func validWorkOrderReviewMark(mark WorkOrderReviewMark) bool {
	return ids.ValidOpaqueID(mark.Owner, 191) &&
		ids.ValidOpaqueID(mark.ProjectID, 64) &&
		ids.ValidOpaqueID(mark.WorkOrderID, 64) &&
		mark.Attempt > 0 &&
		ids.ValidOpaqueID(mark.SessionID, 64) &&
		validActionText(mark.Reason, 2048, true) &&
		ids.ValidOpaqueID(mark.IdempotencyKey, maxInboxCallerIdempotencyRunes) &&
		!mark.Now.IsZero()
}

func newInboxEvent(
	owner, projectID, workOrderID string,
	attempt uint32,
	eventType string,
	payload DecisionInboxPayload,
	idempotencyKey string,
	now time.Time,
) DecisionInboxEvent {
	return DecisionInboxEvent{
		ID:    actionInboxEventID(owner, projectID, idempotencyKey),
		Owner: owner, ProjectID: projectID, WorkOrderID: workOrderID, Attempt: attempt,
		Type: eventType, Payload: payload, IdempotencyKey: idempotencyKey, CreatedAt: now.UTC(),
	}
}

func (r *memActionRuntimeRepo) appendInboxLocked(event DecisionInboxEvent) (DecisionInboxEvent, bool, error) {
	index := actionInboxIdempotencyIndex(event.Owner, event.ProjectID, event.IdempotencyKey)
	if seq := r.inboxIdempotency[index]; seq != 0 {
		existing := r.inboxEvents[seq]
		if existing.ID != event.ID || existing.WorkOrderID != event.WorkOrderID ||
			existing.Attempt != event.Attempt || existing.Type != event.Type ||
			!reflect.DeepEqual(existing.Payload, event.Payload) {
			return DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		return cloneJSON(existing), false, nil
	}
	r.nextInboxSeq++
	event.Seq = r.nextInboxSeq
	r.inboxEvents[event.Seq] = cloneJSON(event)
	r.inboxIdempotency[index] = event.Seq
	return cloneJSON(event), true, nil
}

func (r *memActionRuntimeRepo) SubmitWorkReport(
	_ context.Context,
	report WorkReport,
	expectedWorkOrderRevision, expectedReportRevision uint64,
) (WorkReport, DecisionInboxEvent, bool, error) {
	report = cloneWorkReportInput(report)
	if !workReportCollectionsPresent(report) ||
		!normalizeWorkReport(&report) || report.Revision != 0 ||
		expectedWorkOrderRevision == 0 || !validWorkReport(report) {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idemIndex := actionReportIdempotencyIndex(
		report.Owner, report.WorkOrderID, report.Attempt, report.IdempotencyKey,
	)
	if existing, found := r.reportIdempotency[idemIndex]; found {
		if !workReportIntentEqual(existing, report) {
			return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		eventSeq := r.inboxIdempotency[actionInboxIdempotencyIndex(
			report.Owner, report.ProjectID,
			"report:"+report.WorkOrderID+":"+uint32String(report.Attempt)+":"+uint64String(existing.Revision),
		)]
		if eventSeq == 0 {
			return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		return cloneJSON(existing), cloneJSON(r.inboxEvents[eventSeq]), false, nil
	}
	order, found := r.workOrders[report.WorkOrderID]
	if !found || order.Owner != report.Owner {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if order.ProjectID != report.ProjectID || order.SessionID != report.SessionID ||
		order.Attempt != report.Attempt || order.ResultSchema != report.Schema ||
		order.Revision != expectedWorkOrderRevision {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	switch order.State {
	case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested:
	default:
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	reportIndex := actionReportIndex(report.WorkOrderID, report.Attempt)
	reports := r.workReports[reportIndex]
	var currentRevision uint64
	if len(reports) > 0 {
		currentRevision = reports[len(reports)-1].Revision
	}
	if currentRevision != expectedReportRevision {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	now := time.Now().UTC()
	report.Revision = currentRevision + 1
	report.CreatedAt = now
	report.UpdatedAt = now
	r.workReports[reportIndex] = append(reports, cloneJSON(report))
	r.reportIdempotency[idemIndex] = cloneJSON(report)
	order.State = WorkOrderReported
	order.Revision++
	order.UpdatedAt = now
	r.workOrders[order.ID] = cloneJSON(order)
	r.syncBoundPlanNodeLocked(order, now)
	eventKey := "report:" + report.WorkOrderID + ":" + uint32String(report.Attempt) +
		":" + uint64String(report.Revision)
	event, _, err := r.appendInboxLocked(newInboxEvent(
		report.Owner, report.ProjectID, report.WorkOrderID, report.Attempt,
		InboxWorkReportSubmitted,
		DecisionInboxPayload{
			ReportRevision: report.Revision, CompletionState: report.CompletionState,
			Summary: report.Summary, DecisionRequests: report.DecisionRequests,
		},
		eventKey, now,
	))
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	return cloneJSON(report), event, true, nil
}

func (r *memActionRuntimeRepo) GetLatestWorkReport(
	_ context.Context,
	owner, workOrderID string,
	attempt uint32,
) (WorkReport, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	reports := r.workReports[actionReportIndex(workOrderID, attempt)]
	if len(reports) == 0 || reports[len(reports)-1].Owner != owner {
		return WorkReport{}, false, nil
	}
	return cloneJSON(reports[len(reports)-1]), true, nil
}

func (r *memActionRuntimeRepo) DecideWorkReport(
	_ context.Context,
	decision WorkReportDecision,
) (WorkOrder, DecisionInboxEvent, bool, error) {
	decision.Owner = strings.TrimSpace(decision.Owner)
	decision.ProjectID = strings.TrimSpace(decision.ProjectID)
	decision.WorkOrderID = strings.TrimSpace(decision.WorkOrderID)
	decision.OrchestratorSessionID = strings.TrimSpace(decision.OrchestratorSessionID)
	decision.Decision = strings.TrimSpace(decision.Decision)
	decision.Reason = strings.TrimSpace(decision.Reason)
	decision.IdempotencyKey = strings.TrimSpace(decision.IdempotencyKey)
	if !ids.ValidOpaqueID(decision.Owner, 191) ||
		!ids.ValidOpaqueID(decision.ProjectID, 64) ||
		!ids.ValidOpaqueID(decision.WorkOrderID, 64) ||
		!validWorkReportDecisionSession(decision) ||
		!validActionText(decision.Reason, 2048, decision.Decision == WorkReportDecisionRequestChanges) ||
		!ids.ValidOpaqueID(decision.IdempotencyKey, maxInboxCallerIdempotencyRunes) ||
		decision.ReportRevision == 0 || decision.ExpectedWorkOrderRevision == 0 ||
		decision.Now.IsZero() ||
		(decision.Decision != WorkReportDecisionAccept &&
			decision.Decision != WorkReportDecisionRequestChanges) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	eventKey := actionReportDecisionEventKey(decision.IdempotencyKey)
	eventIndex := actionInboxIdempotencyIndex(
		decision.Owner, decision.ProjectID, eventKey,
	)
	if seq := r.inboxIdempotency[eventIndex]; seq != 0 {
		event := r.inboxEvents[seq]
		wantType := InboxWorkReportAccepted
		if decision.Decision == WorkReportDecisionRequestChanges {
			wantType = InboxChangesRequested
		}
		if event.Type != wantType || event.WorkOrderID != decision.WorkOrderID ||
			event.Payload.ReportRevision != decision.ReportRevision ||
			event.Payload.Reason != decision.Reason {
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		order, found := r.workOrders[decision.WorkOrderID]
		if !found || order.Owner != decision.Owner {
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
		}
		return cloneJSON(order), cloneJSON(event), false, nil
	}
	order, found := r.workOrders[decision.WorkOrderID]
	if !found || order.Owner != decision.Owner {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	project := r.projects[decision.ProjectID]
	if order.ProjectID != decision.ProjectID ||
		project.Owner != decision.Owner ||
		project.OrchestratorSessionID != decision.OrchestratorSessionID ||
		order.State != WorkOrderReported ||
		order.Revision != decision.ExpectedWorkOrderRevision {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	reports := r.workReports[actionReportIndex(order.ID, order.Attempt)]
	if len(reports) == 0 || reports[len(reports)-1].Revision != decision.ReportRevision {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	eventType := InboxWorkReportAccepted
	order.State = WorkOrderAccepted
	if decision.Decision == WorkReportDecisionRequestChanges {
		eventType = InboxChangesRequested
		order.State = WorkOrderChangesRequested
	}
	order.Revision++
	order.UpdatedAt = decision.Now.UTC()
	r.workOrders[order.ID] = cloneJSON(order)
	r.syncBoundPlanNodeLocked(order, order.UpdatedAt)
	ackedAt := decision.Now.UTC()
	event := newInboxEvent(
		decision.Owner, decision.ProjectID, decision.WorkOrderID, order.Attempt,
		eventType,
		DecisionInboxPayload{ReportRevision: decision.ReportRevision, Reason: decision.Reason},
		eventKey, decision.Now,
	)
	event.AckedAt = &ackedAt
	event.AckedBySessionID = decision.OrchestratorSessionID
	event, _, err := r.appendInboxLocked(event)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	return cloneJSON(order), event, true, nil
}

func (r *memActionRuntimeRepo) RequestDecision(
	_ context.Context,
	request ActionDecisionRequest,
) (ActionProject, DecisionInboxEvent, bool, error) {
	// 问话要么给文本选项（领队/执行体自己写的），
	// 要么给选项码（云鸢自己发的问，句子在界面那边）。两个都没有才是真的没给出路。
	if request.Options == nil && request.OptionCodes == nil {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	request.Options = append([]string(nil), request.Options...)
	request.OptionCodes = append([]string(nil), request.OptionCodes...)
	if !normalizeDecisionRequest(&request) || !validDecisionRequest(request) {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	eventKey := actionDecisionRequestEventKey(request.IdempotencyKey)
	event := newInboxEvent(
		request.Owner, request.ProjectID, request.WorkOrderID, request.Attempt,
		InboxDecisionRequested,
		DecisionInboxPayload{
			Question: request.Question, Options: request.Options, AnswerKind: request.AnswerKind,
			QuestionCode: request.QuestionCode, QuestionParams: request.QuestionParams,
			OptionCodes: request.OptionCodes, ReviewReqID: request.ReviewReqID,
			ExpiresAt: request.ExpiresAt,
		},
		eventKey, request.Now,
	)
	if seq := r.inboxIdempotency[actionInboxIdempotencyIndex(
		request.Owner, request.ProjectID, eventKey,
	)]; seq != 0 {
		existing := r.inboxEvents[seq]
		if existing.ID != event.ID || existing.WorkOrderID != event.WorkOrderID ||
			existing.Attempt != event.Attempt || !reflect.DeepEqual(existing.Payload, event.Payload) {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		project, found := r.projects[request.ProjectID]
		if !found || project.Owner != request.Owner {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
		}
		return cloneJSON(project), cloneJSON(existing), false, nil
	}
	project, found := r.projects[request.ProjectID]
	if !found || project.Owner != request.Owner {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	// 等名额时也可能需要问人（「继续等 / 提高上限 / 结束」），所以这道门认全部活跃状态，
	// 只拒暂停与终态。
	if !actionProjectDispatchable(project.State) && project.State != ActionProjectWaitingDecision {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	if request.WorkOrderID == "" {
		if project.OrchestratorSessionID != request.SessionID || request.Attempt != 0 {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
	} else {
		order, found := r.workOrders[request.WorkOrderID]
		if !found || order.Owner != request.Owner || order.ProjectID != request.ProjectID ||
			order.SessionID != request.SessionID || order.Attempt != request.Attempt {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		switch order.State {
		case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested:
		default:
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
		}
	}
	if actionDecisionTakesOverProject(project) {
		project.State = ActionProjectWaitingDecision
		project.Revision++
		project.UpdatedAt = request.Now.UTC()
		r.projects[project.ID] = cloneJSON(project)
	}
	event, _, err := r.appendInboxLocked(event)
	if err != nil {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	return cloneJSON(project), event, true, nil
}

func (r *memActionRuntimeRepo) MarkWorkOrderNeedsReview(
	_ context.Context,
	mark WorkOrderReviewMark,
) (WorkOrder, DecisionInboxEvent, bool, error) {
	normalizeWorkOrderReviewMark(&mark)
	if !validWorkOrderReviewMark(mark) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	eventKey := actionNeedsReviewEventKey(mark.IdempotencyKey)
	event := newInboxEvent(
		mark.Owner, mark.ProjectID, mark.WorkOrderID, mark.Attempt,
		InboxWorkerNeedsReview, DecisionInboxPayload{Reason: mark.Reason},
		eventKey, mark.Now,
	)
	if seq := r.inboxIdempotency[actionInboxIdempotencyIndex(
		mark.Owner, mark.ProjectID, eventKey,
	)]; seq != 0 {
		existing := r.inboxEvents[seq]
		order, found := r.workOrders[mark.WorkOrderID]
		if !found || order.Owner != mark.Owner {
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
		}
		if existing.ID != event.ID || existing.WorkOrderID != event.WorkOrderID ||
			existing.Attempt != event.Attempt || !reflect.DeepEqual(existing.Payload, event.Payload) {
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		return cloneJSON(order), cloneJSON(existing), false, nil
	}
	order, found := r.workOrders[mark.WorkOrderID]
	if !found || order.Owner != mark.Owner {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if order.ProjectID != mark.ProjectID || order.Attempt != mark.Attempt ||
		order.SessionID != mark.SessionID {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	switch order.State {
	case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested:
		order.State = WorkOrderNeedsReview
		order.Revision++
		order.UpdatedAt = mark.Now.UTC()
		r.workOrders[order.ID] = cloneJSON(order)
		r.syncBoundPlanNodeLocked(order, order.UpdatedAt)
	case WorkOrderNeedsReview:
	default:
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	event, _, err := r.appendInboxLocked(event)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	return cloneJSON(order), event, true, nil
}

func (r *memActionRuntimeRepo) AppendWorkerSignal(
	_ context.Context,
	signal WorkerSignal,
) (DecisionInboxEvent, bool, error) {
	normalizeWorkerSignal(&signal)
	if !validWorkerSignal(signal) {
		return DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	order, found := r.workOrders[signal.WorkOrderID]
	if !found || order.Owner != signal.Owner {
		return DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if order.ProjectID != signal.ProjectID || order.Attempt != signal.Attempt ||
		order.SessionID != signal.SessionID {
		return DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	if !workerSignalWorthReporting(order.State) {
		return DecisionInboxEvent{}, false, nil
	}
	return r.appendInboxLocked(newInboxEvent(
		signal.Owner, signal.ProjectID, signal.WorkOrderID, signal.Attempt,
		signal.Type, DecisionInboxPayload{Reason: signal.Reason},
		actionWorkerSignalEventKey(signal.Type, signal.IdempotencyKey), signal.Now,
	))
}

// actionProjectHasMessageLead does not use a PTY session id: managed leads run headless.
// direct, route and legacy-single graphs have no lead to consume queued words.
func actionProjectHasMessageLead(project ActionProject) bool {
	switch project.DelegateMode {
	case "", DelegateModeManaged:
		return true
	default:
		return false
	}
}

func (r *memActionRuntimeRepo) AppendUserMessage(
	_ context.Context,
	message ActionUserMessage,
) (DecisionInboxEvent, bool, error) {
	normalizeActionUserMessage(&message)
	if !validActionUserMessage(message) {
		return DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	project, found := r.projects[message.ProjectID]
	if !found || project.Owner != message.Owner {
		return DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if !actionProjectHasMessageLead(project) {
		return DecisionInboxEvent{}, false, errActionRuntimeNoLead
	}
	if !actionUserMessageAcceptable(project.State) {
		return DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	return r.appendInboxLocked(newInboxEvent(
		message.Owner, message.ProjectID, "", 0,
		InboxUserMessage, DecisionInboxPayload{Text: message.Text},
		actionUserMessageEventKey(message.Owner, message.ProjectID, message.Text, message.Now),
		message.Now,
	))
}

func (r *memActionRuntimeRepo) CountPendingActionDecisions(
	_ context.Context,
	owner string,
	limit int,
) ([]PendingActionDecisionCount, error) {
	if !ids.ValidOpaqueID(owner, 191) {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	pending := make(map[string]int)
	for _, event := range r.inboxEvents {
		if event.Owner != owner || event.Type != InboxDecisionRequested || event.AckedAt != nil {
			continue
		}
		// 提问所属的工单已经进终态：那条问题已经没有意义了，不该继续挡着红点。
		// 它会在下一次重算里被结清（见 reconcileActionProjectWaitingDecision），
		// 但红点不必等那一轮——「等你」的口径和「还能答」的口径必须是同一条。
		if event.WorkOrderID != "" {
			if order, found := r.workOrders[event.WorkOrderID]; found &&
				actionWorkOrderSettled(order.State) {
				continue
			}
		}
		pending[event.ProjectID]++
	}
	out := make([]PendingActionDecisionCount, 0, len(pending))
	for projectID, count := range pending {
		project, found := r.projects[projectID]
		if !found || project.Owner != owner {
			continue
		}
		// 与 MySQL 同一口径：已结束与用户自己按停的行动在这一层就滤掉，
		// 别让它们占着 limit 把真正在等人的那场挤出去。
		if actionProjectTerminal(project.State) || project.State == ActionProjectPaused {
			continue
		}
		out = append(out, PendingActionDecisionCount{
			ProjectID: projectID, State: project.State, Pending: count,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProjectID < out[j].ProjectID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memActionRuntimeRepo) ListDecisionInbox(
	_ context.Context,
	owner, projectID string,
	afterSeq uint64,
	includeAcked bool,
	limit int,
) ([]DecisionInboxEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]DecisionInboxEvent, 0)
	for _, event := range r.inboxEvents {
		if event.Owner != owner || event.ProjectID != projectID || event.Seq <= afterSeq ||
			(!includeAcked && event.AckedAt != nil) {
			continue
		}
		out = append(out, cloneJSON(event))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memActionRuntimeRepo) ListDecisionInboxByType(
	_ context.Context,
	owner, projectID, eventType string,
	includeAcked bool,
	limit int,
) ([]DecisionInboxEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]DecisionInboxEvent, 0)
	for _, event := range r.inboxEvents {
		if event.Owner != owner || event.ProjectID != projectID || event.Type != eventType ||
			(!includeAcked && event.AckedAt != nil) {
			continue
		}
		out = append(out, cloneJSON(event))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memActionRuntimeRepo) GetDecisionInboxEvent(
	_ context.Context,
	owner, projectID string,
	seq uint64,
) (DecisionInboxEvent, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	event, found := r.inboxEvents[seq]
	if !found || event.Owner != owner || event.ProjectID != projectID {
		return DecisionInboxEvent{}, false, nil
	}
	return cloneJSON(event), true, nil
}

func (r *memActionRuntimeRepo) LatestDecisionInboxSeq(
	_ context.Context,
	owner, projectID string,
) (uint64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var latest uint64
	for seq, event := range r.inboxEvents {
		if event.Owner != owner || event.ProjectID != projectID || seq <= latest {
			continue
		}
		latest = seq
	}
	return latest, nil
}

func (r *memActionRuntimeRepo) AckDecisionInbox(
	_ context.Context,
	owner, projectID, sessionID string,
	seqs []uint64,
	answer string,
	now time.Time,
) (int, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) ||
		!ids.ValidOpaqueID(sessionID, 64) || len(seqs) == 0 || len(seqs) > maxInboxAckBatch ||
		now.IsZero() {
		return 0, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[uint64]struct{}, len(seqs))
	for _, seq := range seqs {
		if seq == 0 {
			return 0, errActionRuntimeInvalid
		}
		if _, duplicate := seen[seq]; duplicate {
			return 0, errActionRuntimeInvalid
		}
		seen[seq] = struct{}{}
		event, found := r.inboxEvents[seq]
		if !found || event.Owner != owner || event.ProjectID != projectID {
			return 0, errActionRuntimeNotFound
		}
	}
	acked := 0
	for _, seq := range seqs {
		event := r.inboxEvents[seq]
		if event.AckedAt == nil {
			ackedAt := now.UTC()
			event.AckedAt = &ackedAt
			event.AckedBySessionID = sessionID
			if answer != "" {
				event.Payload.Answer = answer
			}
			r.inboxEvents[seq] = cloneJSON(event)
			acked++
		}
	}
	return acked, nil
}

func (r *memActionRuntimeRepo) SupersedeDecisionInbox(
	_ context.Context,
	owner, projectID string,
	questionCodes []string,
	now time.Time,
) ([]string, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) ||
		len(questionCodes) == 0 || now.IsZero() {
		return nil, errActionRuntimeInvalid
	}
	wanted := make(map[string]struct{}, len(questionCodes))
	for _, code := range questionCodes {
		if code == "" {
			return nil, errActionRuntimeInvalid
		}
		wanted[code] = struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	superseded := []string{}
	for seq, event := range r.inboxEvents {
		if event.Owner != owner || event.ProjectID != projectID || event.AckedAt != nil {
			continue
		}
		if event.Type != InboxDecisionRequested {
			continue
		}
		if _, hit := wanted[event.Payload.QuestionCode]; !hit {
			continue
		}
		ackedAt := now.UTC()
		event.AckedAt = &ackedAt
		event.Payload.Superseded = true
		r.inboxEvents[seq] = cloneJSON(event)
		superseded = append(superseded, event.ID)
	}
	sort.Strings(superseded)
	return superseded, nil
}

func (r *memActionRuntimeRepo) VoidDecisionInboxEvents(
	_ context.Context,
	owner, projectID string,
	seqs []uint64,
	reason string,
	now time.Time,
) (int, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) ||
		len(seqs) == 0 || len(seqs) > maxInboxAckBatch || strings.TrimSpace(reason) == "" || now.IsZero() {
		return 0, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	voided := 0
	for _, seq := range seqs {
		event, found := r.inboxEvents[seq]
		if !found || event.Owner != owner || event.ProjectID != projectID {
			return 0, errActionRuntimeNotFound
		}
		if event.AckedAt != nil || event.Type != InboxDecisionRequested {
			continue
		}
		ackedAt := now.UTC()
		event.AckedAt = &ackedAt
		event.AckedBySessionID = actionDecisionVoidedBySystem
		event.Payload.Superseded = true
		event.Payload.Reason = reason
		r.inboxEvents[seq] = cloneJSON(event)
		voided++
	}
	return voided, nil
}

func (r *memActionRuntimeRepo) ListDecisionInboxClaims(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]DecisionInboxEvent, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]DecisionInboxEvent, 0)
	for _, event := range r.inboxEvents {
		if event.Owner == owner && event.ProjectID == projectID && event.Type == InboxDecisionRequested &&
			actionDecisionClaimInFlight(event) {
			out = append(out, cloneJSON(event))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memActionRuntimeRepo) FinishDecisionInboxClaim(
	_ context.Context,
	owner, projectID string,
	seq uint64,
	claim, settledBy string,
	release bool,
) (bool, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) || seq == 0 ||
		!actionDecisionClaimToken(claim) || (!release && !ids.ValidOpaqueID(settledBy, 64)) {
		return false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	event, found := r.inboxEvents[seq]
	if !found || event.Owner != owner || event.ProjectID != projectID {
		return false, errActionRuntimeNotFound
	}
	if event.AckedAt == nil || event.AckedBySessionID != claim {
		return false, nil
	}
	if release {
		event.AckedAt = nil
		event.AckedBySessionID = ""
		event.Payload.Answer = ""
	} else {
		event.AckedBySessionID = settledBy
	}
	r.inboxEvents[seq] = cloneJSON(event)
	return true, nil
}
