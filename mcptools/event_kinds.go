package sessiontools

import "strings"

// 派发事件协议 v1 的类型表。
// 每个 kind 在这里登记它的语义层（class）与严重度（severity）；没登记的按 routine / info 处理，
// 消费方只入流、不打扰。等待、命令行、推送、网页共用这一张表。

const (
	EventSchema  = "kite.events/1"
	EventVersion = 1

	EventSessionBackground   = "session.background"   // 这一轮结束了，但后台命令 / 子代理仍在跑
	EventSessionModelSwitch  = "session.model_switch" // 对话中途换模型 / 思考深度的请求状态变了（C33）
	EventSessionStatus       = "session.status"
	EventAgentInstall        = "agent.install"        // 安装态任意变化；事件仅提醒，随后读 get_machine_settings。
	EventSubmissionRequested = "submission.requested" // 交审已持久保存，需要主持处理
	// EventSubmissionDecided：主持对一条交审给出了裁定（kind=ruling 时带 choice），提交者据此续接。
	EventMemberWaitingHost = "action.member_waiting"
	EventSubmissionDecided = "submission.decided"

	// EventActionUserUpdate：用户（或替用户的智能体）在行动概览里处理了待办、回复了主持、改了达成条件；
	// 接收方是该行动此刻的主持。主持自己的写入不产生它。
	EventActionUserUpdate = "action.user_update"

	// EventSecretRequestUpdated：这个会话发起的一条密钥请求状态变了（汇流 KY）。只叫醒发起请求的会话本身，
	// 不叫醒它的派发者；detail 带 requestId / status / available / closeReason / envVar，不带值。
	EventSecretRequestUpdated = "secret_request.updated"

	EventSessionDelivery = "session.delivery"

	// EventLanePushed：某一路的分支头变了。收件人是该路的协理（在跑）/ 主持，
	// 30 秒内到；detail 带 taskId / laneKey / repo / branch / head / previousHead / committedAt /
	// revertCheck / pr / inBatch / sourceEventId。头没再变就不重复发。
	EventLanePushed = "lane.pushed"
	// EventLaneCI：某一路的头提交检查出了结论（pending → success / failure / cancelled）。
	// 收件人同 EventLanePushed；detail 另带 conclusion / checks / failed。
	EventLaneCI = "lane.ci"

	ClassDelivery   = "delivery"
	ClassDispatcher = "dispatcher" // 需要派发者：不处理就停着
	ClassOutcome    = "outcome"    // 一段工作有了结论
	ClassRoutine    = "routine"    // 例行：只入流，默认不叫醒、不推送

	SeverityInfo  = "info"
	SeverityWarn  = "warn"
	SeverityAlert = "alert"

	ReportStatus = "kite_report_status"

	StatusProgress      = "progress"
	StatusNeedsInput    = "needs_input"
	StatusNeedsApproval = "needs_approval"
	StatusDelivered     = "delivered"
	StatusDone          = "done"
	StatusFailed        = "failed"
	StatusBlocked       = "blocked"
)

// StatusStates 是 report_status 的 state 闭词表。
var StatusStates = []string{StatusProgress, StatusNeedsInput, StatusNeedsApproval, StatusDelivered, StatusDone, StatusFailed, StatusBlocked}

// DefaultEventClasses 是等待与推送默认订阅的语义层。
var DefaultEventClasses = []string{ClassDispatcher, ClassOutcome, ClassDelivery}

// AllEventClasses 按严重程度从高到低。
var AllEventClasses = []string{ClassDispatcher, ClassOutcome, ClassRoutine, ClassDelivery}

// ClassifyEvent 给一条事件定语义层与严重度。detail 是事件自带的结构化字段（可为 nil）；
// 事件落库时已写进 detail 的 class / severity 优先（一轮结束的判定只有落库那一刻知道全貌）。
func ClassifyEvent(kind string, detail map[string]any) (class, severity string) {
	if kind == EventSessionStalledByModel {
		if auto, ok := detail["autoContinue"].(map[string]any); ok && auto["state"] == "scheduled" {
			return ClassRoutine, SeverityInfo
		}
		return ClassOutcome, SeverityWarn
	}
	if detail != nil {
		c, _ := detail["class"].(string)
		s, _ := detail["severity"].(string)
		if validClass(c) {
			if !validSeverity(s) {
				s = SeverityInfo
			}
			return c, s
		}
	}
	str := func(key string) string {
		if detail == nil {
			return ""
		}
		v, _ := detail[key].(string)
		return v
	}
	switch kind {
	case EventSessionWaiting, EventSubmissionRequested, EventMemberWaitingHost:
		return ClassDispatcher, SeverityWarn
	case EventLanePushed:
		// 有新推送：协理要接手看（不处理就停着），但这不是出错，用 info。
		return ClassDispatcher, SeverityInfo
	case EventLaneCI:
		// 检查有结论：通过只是进展；没过 / 被取消要让协理知道，用 warn。
		switch str("conclusion") {
		case "failure", "cancelled":
			return ClassDispatcher, SeverityWarn
		}
		return ClassDispatcher, SeverityInfo
	case EventSessionStatus:
		return StatusClass(str("state"))
	case EventReviewShots, EventSessionIdle, EventActionUserUpdate, EventAgentInstall, EventSubmissionDecided:
		return ClassOutcome, SeverityInfo
	case EventSessionBackground, EventSessionResumed, EventDecisionRequested:
		return ClassRoutine, SeverityInfo
	case EventSessionStalled, EventSessionStalledByModel:
		return ClassOutcome, SeverityWarn
	case EventSessionEnded:
		return ClassOutcome, SeverityInfo
	case EventSessionNotice:
		switch str("noticeKind") {
		case NotifyKindDone:
			return ClassOutcome, SeverityInfo
		case NotifyKindBlocked:
			return ClassDispatcher, SeverityWarn
		}
		return ClassRoutine, SeverityInfo
	case EventDecisionAnswered, EventDecisionExpired, EventDecisionWithdrawn, EventDecisionSettled, EventAgentKeyDecision, EventAgentKeyState:
		return ClassOutcome, SeverityInfo
	case EventSessionModelSwitch:
		// 换上了（含只换上模型）：有结论；没换成与没能确认：有结论、要如实告诉用户；排队 / 生效中 / 撤销只入流。
		switch str("state") {
		case "applied", "partial":
			return ClassOutcome, SeverityInfo
		case "failed", "unconfirmed":
			return ClassOutcome, SeverityWarn
		}
		return ClassRoutine, SeverityInfo
	case EventSecretRequestUpdated:
		// 值交到了：有结论；没交成或被收回：有结论、要如实告诉用户；中间状态只入流。
		switch str("status") {
		case "delivered", "done":
			return ClassOutcome, SeverityInfo
		case "declined", "expired", "cancelled", "revoked", "closed":
			return ClassOutcome, SeverityWarn
		}
		return ClassRoutine, SeverityInfo
	}
	return ClassRoutine, SeverityInfo
}

// StatusClass 是 report_status 各状态的语义层与严重度。
func StatusClass(state string) (string, string) {
	switch state {
	case StatusNeedsInput, StatusNeedsApproval:
		return ClassDispatcher, SeverityWarn
	case StatusBlocked:
		return ClassDispatcher, SeverityAlert
	case StatusDelivered, StatusDone:
		return ClassOutcome, SeverityInfo
	case StatusFailed:
		return ClassOutcome, SeverityAlert
	}
	return ClassRoutine, SeverityInfo
}

func validClass(c string) bool {
	return c == ClassDispatcher || c == ClassOutcome || c == ClassRoutine || c == ClassDelivery
}

func validSeverity(s string) bool {
	return s == SeverityInfo || s == SeverityWarn || s == SeverityAlert
}

// SeverityRank 越大越严重；不认识的按 info。
func SeverityRank(s string) int {
	switch s {
	case SeverityAlert:
		return 2
	case SeverityWarn:
		return 1
	}
	return 0
}

// EventFilter 是等待、命令行、推送共用的过滤器（零值 = 默认：dispatcher + outcome，全部类型，info 起）。
type EventFilter struct {
	Kinds       []string // 精确 kind，或以 ".*" 结尾的命名空间前缀；空 = 全部
	Classes     []string // 空 = DefaultEventClasses
	MinSeverity string   // 空 = info
}

// Valid 校验过滤器参数：类型最多 20 条、每条 ≤48 字节；语义层与严重度只认闭词表。
func (f EventFilter) Valid() bool {
	if len(f.Kinds) > 20 || len(f.Classes) > 4 {
		return false
	}
	for _, k := range f.Kinds {
		if k == "" || len(k) > 48 || strings.ContainsAny(k, " \t\r\n") {
			return false
		}
	}
	for _, c := range f.Classes {
		if !validClass(c) {
			return false
		}
	}
	return f.MinSeverity == "" || validSeverity(f.MinSeverity)
}

// Match 判断一条事件是否命中过滤器。
func (f EventFilter) Match(kind string, detail map[string]any) bool {
	class, severity := ClassifyEvent(kind, detail)
	classes := f.Classes
	if len(classes) == 0 {
		classes = DefaultEventClasses
	}
	ok := false
	for _, c := range classes {
		if c == class {
			ok = true
			break
		}
	}
	if !ok || SeverityRank(severity) < SeverityRank(f.MinSeverity) {
		return false
	}
	if len(f.Kinds) == 0 {
		return true
	}
	for _, k := range f.Kinds {
		if k == kind || (strings.HasSuffix(k, ".*") && strings.HasPrefix(kind, strings.TrimSuffix(k, "*"))) {
			return true
		}
	}
	return false
}
