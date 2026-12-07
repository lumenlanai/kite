package wire

// State belongs to the child, independently of the outer tool action.
type ConvSubtask struct {
	Title      string            `json:"title"`
	Role       string            `json:"role,omitempty"`
	State      string            `json:"state"`
	Background bool              `json:"background,omitempty"`
	StartedAt  int64             `json:"startedAt"`
	EndedAt    int64             `json:"endedAt,omitempty"`
	Rounds     int               `json:"rounds,omitempty"`
	Tokens     int64             `json:"tokens,omitempty"`
	TokenBasis string            `json:"tokenBasis,omitempty"`
	Steps      int               `json:"steps,omitempty"`
	Recent     []ConvSubtaskStep `json:"recent,omitempty"`
	Result     string            `json:"result,omitempty"`
	Failure    string            `json:"failure,omitempty"`
	// Model / Effort：子任务实际用的模型与思考深度原值，只取它自己的记录（Claude 另认派出回执的 resolvedModel）；
	// 模型与深度成对取最新一条；缺就不发，网页不显示、不拿主对话的补。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type ConvSubtaskStep struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
}

type ConvSubtaskSummary struct {
	SessionID           string `json:"sessionId"`
	Running             int    `json:"running"`
	Done                int    `json:"done"`
	Failed              int    `json:"failed"`
	Stopped             int    `json:"stopped"`
	LongestRunningSince int64  `json:"longestRunningSince,omitempty"`
}

const (
	ConvSubtaskRunning            = "running"
	ConvSubtaskDone               = "done"
	ConvSubtaskFailed             = "failed"
	ConvSubtaskStopped            = "stopped"
	ConvTokenBasisClaude          = "claude"
	ConvTokenBasisCodexCumulative = "codex_cumulative"
	ConvSubtaskFailInterrupted    = "interrupted"
	ConvSubtaskFailKilled         = "killed"
	ConvSubtaskFailSessionEnded   = "session_ended"
	ConvSubtaskFailThreadLimit    = "thread_limit"
)

// CapConvSubtaskProcessV1：daemon 认 conv.subtask.request，并对每一条都回 conv.subtask.process。
// 旧 daemon 不声明，relay 对它直接回 outdated。
const CapConvSubtaskProcessV1 = "conv.subtask.process.v1"

// ConvSubtaskRequest 取一个子任务自己的过程。BeforeSeq 与 SinceRev 互斥；都不填 = 最新一窗。
// 只读请求，无副作用，没有幂等键（RequestID 只用于配对回包）。
type ConvSubtaskRequest struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	// ActionID 是派出它的那条动作（带 subtask 的 ConvItem）的编号。
	ActionID  string `json:"actionId"`
	BeforeSeq int64  `json:"beforeSeq,omitempty"`
	SinceRev  int64  `json:"sinceRev,omitempty"`
	Epoch     string `json:"epoch,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// ConvSubtaskProcess 是 ConvSubtaskRequest 的回包；Items 在子任务自己的 seq 空间里，
// 不并入主对话的条目。语义同 ConvSnapshot（Epoch / Rev / Delta / Retracted）。
type ConvSubtaskProcess struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	ActionID  string `json:"actionId"`
	OK        bool   `json:"ok"`
	// Reason 是码不是文案，见 ConvSubtaskProcess* 常量。
	Reason    string     `json:"reason,omitempty"`
	Epoch     string     `json:"epoch,omitempty"`
	Rev       int64      `json:"rev,omitempty"`
	LastSeq   int64      `json:"lastSeq,omitempty"`
	OlderSeq  int64      `json:"olderSeq,omitempty"`
	Items     []ConvItem `json:"items,omitempty"`
	Delta     bool       `json:"delta,omitempty"`
	Retracted []string   `json:"retracted,omitempty"`
	// HeadOmitted：原生记录太大，最前面一段没有读。
	HeadOmitted bool `json:"headOmitted,omitempty"`
}

// 子任务过程取不到的原因码（ConvSubtaskProcess.Reason）。
const (
	// ConvSubtaskProcessNotFound：这个对话里没有这条子任务动作，或找不到它的原生记录。
	ConvSubtaskProcessNotFound = "not_found"
	// ConvSubtaskProcessUnavailable：电脑离线、在途请求过多、读取超时、这个对话此刻读不了记录。
	ConvSubtaskProcessUnavailable = "unavailable"
	// ConvSubtaskProcessOutdated：这台电脑的接入程序没有声明 CapConvSubtaskProcessV1。
	ConvSubtaskProcessOutdated = "outdated"
	// ConvSubtaskProcessEnded：对话不在进行（已结束、已挂起、daemon 上没有这个对话）。
	ConvSubtaskProcessEnded = "ended"
)
