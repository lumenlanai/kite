package wire

// 本批进度看板：协理一眼看全自己这一批各路的最新提交、合入请求、检查结论与是否已进批次。
// 数据来自 relay 的 lane.git.poll 观测（agent_lane_git），读时不现场打 GitHub（refresh 除外）。
// HTTP `GET /v1/actions/{id}/batch-board` 与 MCP 工具 `get_batch_board` 共用同一份结构与同一个服务函数。
//
// TS 侧镜像见 apps/kite-web/src/wire/events.ts（BatchBoard 及其子结构）。
type BatchBoard struct {
	ActionID    string                 `json:"actionId"`
	Coordinator *BatchBoardCoordinator `json:"coordinator,omitempty"`
	Lanes       []BatchBoardLane       `json:"lanes"`
	ReadAt      int64                  `json:"readAt"`
	Stale       bool                   `json:"stale"` // 任一路观测早于 60 秒前
}

// BatchBoardCoordinator 是协理自己那一路：分支、批次头、合入请求与检查。
type BatchBoardCoordinator struct {
	LaneKey   string        `json:"laneKey"`
	SessionID string        `json:"sessionId,omitempty"`
	Branch    string        `json:"branch,omitempty"`
	Head      string        `json:"head,omitempty"`
	PR        *BatchBoardPR `json:"pr"`
	CI        *BatchBoardCI `json:"ci,omitempty"`
}

// BatchBoardLane 是一路成员（或协理本身）的观测结果。
type BatchBoardLane struct {
	LaneKey   string `json:"laneKey"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status"` // 路状态：queued / dispatched / running / delivered / in_review / done / blocked / rework …
	SessionID string `json:"sessionId,omitempty"`
	// SessionState：running / waiting / ended / none（没有过对话或对话已被移除）。
	SessionState string `json:"sessionState"`
	Repo         string `json:"repo,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Head         string `json:"head,omitempty"`
	HeadAt       int64  `json:"headAt,omitempty"`
	// PushedSinceDispatch：这次派出之后有过推送（头在派出后变过）。
	PushedSinceDispatch bool          `json:"pushedSinceDispatch"`
	PR                  *BatchBoardPR `json:"pr"`
	CI                  *BatchBoardCI `json:"ci,omitempty"`
	// InBatch：yes / no / unknown / na（无协理，或本身就是协理路）。
	InBatch     string `json:"inBatch"`
	RevertCheck bool   `json:"revertCheck"`
	// ReadyToMerge：有头 ∧ 非回退验证的推送 ∧ inBatch≠yes ∧ 路状态 ∈ {delivered, in_review, done}。
	ReadyToMerge bool  `json:"readyToMerge"`
	PolledAt     int64 `json:"polledAt,omitempty"`
	// Error 是最近一次轮询的错误码：github_rate_limited / repo_unreadable / branch_missing / github_unavailable。
	Error string `json:"error,omitempty"`
}

// BatchBoardPR 是这一路对应的合入请求。
type BatchBoardPR struct {
	Number int    `json:"number"`
	State  string `json:"state"` // open / draft / merged / closed
	URL    string `json:"url,omitempty"`
}

// BatchBoardCI 是头提交上的检查结论汇总。
type BatchBoardCI struct {
	State string `json:"state"` // none / pending / success / failure / cancelled
	Head  string `json:"head,omitempty"`
	// Checks 逐个检查的结论；failed 只放没通过的检查名，省前端再筛一遍。
	Checks []BatchBoardCheck `json:"checks,omitempty"`
	Failed []string          `json:"failed,omitempty"`
}

type BatchBoardCheck struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"` // success / failure / cancelled / neutral / skipped / pending
	URL        string `json:"url,omitempty"`
}

// 看板的取值词表（网页按码查文案，认不出的码走兜底）。
const (
	BatchInBatchYes     = "yes"
	BatchInBatchNo      = "no"
	BatchInBatchUnknown = "unknown"
	BatchInBatchNA      = "na"

	BatchSessionRunning = "running"
	BatchSessionWaiting = "waiting"
	BatchSessionEnded   = "ended"
	BatchSessionNone    = "none"

	BatchCIStateNone      = "none"
	BatchCIStatePending   = "pending"
	BatchCIStateSuccess   = "success"
	BatchCIStateFailure   = "failure"
	BatchCIStateCancelled = "cancelled"

	BatchPRStateOpen   = "open"
	BatchPRStateDraft  = "draft"
	BatchPRStateMerged = "merged"
	BatchPRStateClosed = "closed"

	// 轮询错误码（BatchBoardLane.Error 与 agent_lane_git.last_error 同一批）。
	LaneGitErrorRateLimited    = "github_rate_limited"
	LaneGitErrorRepoUnreadable = "repo_unreadable"
	LaneGitErrorBranchMissing  = "branch_missing"
	LaneGitErrorUnavailable    = "github_unavailable"
)

// 看板的错误码。
const (
	BatchBoardErrNotFound            = "not_found"
	BatchBoardErrNotHost             = "not_action_host"
	BatchBoardErrCoordinatorNotFound = "coordinator_not_found"
)
