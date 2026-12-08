package wire

// 对话页「变更小条」与文件小卡的数据帧（打磨 N5）。
//
// 三组请求都是 web / MCP → relay → daemon → 发起方的一问一答，relay 不落库、不缓存：
//   - file.stat：批量判断路径在不在会话允许的目录里（只回存在与否和类型，不回内容）；
//   - session.changes：这个会话的工作目录自会话开始以来改了哪些文件（对比 daemon 会话开始时记下的基线）；
//   - session.file-diff：其中一个文件的差异原文。
//
// 基线（HEAD + 开始时已脏文件的副本）只存在会话所在那台电脑上，不上传；帧里只有路径与行数，
// 差异原文按单个文件另行请求。

const (
	TypeFileStatRequest         Type = "file.stat.request"
	TypeFileStatResponse        Type = "file.stat.response"
	TypeSessionChangesRequest   Type = "session.changes.request"
	TypeSessionChangesResponse  Type = "session.changes.response"
	TypeSessionFileDiffRequest  Type = "session.file-diff.request"
	TypeSessionFileDiffResponse Type = "session.file-diff.response"
)

// MaxFileStatPaths 是一次 file.stat 最多问的路径条数；relay 与 daemon 共用这一个上限。
const MaxFileStatPaths = 50

// MaxFileStatPathLen 是单个路径的字节上限（超过的一律按「不在」处理）。
const MaxFileStatPathLen = 4096

// 路径类型（file.stat 的 Kind）。
const (
	FileStatKindFile = "file"
	FileStatKindDir  = "dir"
)

// FileStatRequest 批量问：这些路径在不在、是什么。web→relay→daemon。
// Paths 是对话正文里出现的原文（绝对路径、~/ 路径、相对 Root 的路径）。
type FileStatRequest struct {
	ReqID     string   `json:"reqId"`
	MachineID string   `json:"machineId"`
	Root      string   `json:"root"`
	Paths     []string `json:"paths"`
	// 对话页带上，表示也认这场对话的智能体自己的文件夹；relay 核过才转发，否则清空。
	SessionID       string           `json:"sessionId,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// FileStatEntry 与请求里的 Paths 逐条对应（同序、同原文）。不在、没权限、读不到都是 Exists=false，
// 不区分原因，也不回任何内容。
type FileStatEntry struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Kind   string `json:"kind,omitempty"` // file | dir，仅 Exists 时有
	// RelPath 是该路径相对 Root 的写法（正斜杠），仅 Exists 时有：~/ 路径与绝对路径网页自己换不出，
	// 点开文件预览要的正是它；与文件页的相对路径同一种写法。
	RelPath string `json:"relPath,omitempty"`
	// 仅当该路径落在会话智能体自己的文件夹时有：RelPath 相对它，打开预览用它作根。
	Root string `json:"root,omitempty"`
	// Reason 只在 Exists=false 时有（FileStatReason*）；旧 daemon 不给，网页与 MCP 按「没问到」处理。
	Reason string `json:"reason,omitempty"`
	// Size 是文件的字节数，只在 Exists && Kind=file 时有。旧电脑端不给：网页按「大小未知」处理（不自动取视频首帧）。
	Size int64 `json:"size,omitempty"`
}

// FileStatEntry.Reason 的取值。
const (
	FileStatReasonMissing = "missing"  // 不存在
	FileStatReasonOutside = "outside"  // 不在会话工作目录内，或被沙箱拒
	FileStatReasonDenied  = "denied"   // 没有权限读
	FileStatReasonNotFile = "not_file" // 既不是普通文件也不是目录的特殊文件
)

// FileStatResponse daemon→relay→发起方。
type FileStatResponse struct {
	ReqID     string          `json:"reqId"`
	MachineID string          `json:"machineId,omitempty"`
	Status    string          `json:"status"` // ok | error
	Error     string          `json:"error,omitempty"`
	Entries   []FileStatEntry `json:"entries,omitempty"`
}

// 变更状态（SessionChangesResponse.State）。unavailable 时网页不显示小条、不给估算数。
const (
	SessionChangesOK          = "ok"
	SessionChangesUnavailable = "unavailable"
)

// SessionChangesUnavailable 的原因码（Reason）。只是给日志与智能体看的码，网页不显示。
const (
	SessionChangesNotGit     = "not_git"     // 工作目录不在 git 仓库里
	SessionChangesNoCommit   = "no_commit"   // 仓库还没有任何提交，没有可对比的 HEAD
	SessionChangesOverLimit  = "over_limit"  // 开始时已改动的文件超过基线上限，没有记基线
	SessionChangesTooMany    = "too_many"    // 现在改动的文件多到列不全
	SessionChangesTimeout    = "timeout"     // 读取超时
	SessionChangesNoBaseline = "no_baseline" // 这个会话没有基线（旧会话 / 记基线失败 / 已清理）
	SessionChangesReadFailed = "read_failed" // git 读取失败
)

// 单个文件的变更状态。
const (
	SessionChangeAdded    = "added"
	SessionChangeModified = "modified"
	SessionChangeDeleted  = "deleted"
)

// SessionChangesRequest 问一个会话自开始以来的改动。web / MCP→relay→daemon。
// relay 校验调用者能看这个会话后补 MachineID / Root（会话的工作目录）与 WorkspacePolicy 再转给 daemon。
type SessionChangesRequest struct {
	ReqID           string           `json:"reqId"`
	SessionID       string           `json:"sessionId"`
	MachineID       string           `json:"machineId,omitempty"`
	Root            string           `json:"root,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// SessionChangeFile 一个改动的文件：Path 相对会话工作目录，正斜杠。
// 二进制 / 太大没法逐行比的文件 Binary=true，不写行数。
type SessionChangeFile struct {
	Path    string `json:"path"`
	Status  string `json:"status"` // added | modified | deleted
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	Binary  bool   `json:"binary,omitempty"`
}

// SessionChangesResponse daemon→relay→发起方。
// Files 的 Added / Removed 与 `git diff --numstat <基线>`（已跟踪）加未跟踪文件行数逐文件一致；
// 开始时就已经脏的文件扣掉开始时那一份。Foreign 由 relay 补：同一台电脑同一个目录这段时间里
// 还有别的云鸢会话在跑，网页据此加一句「含这个目录里其它来源的改动」。
type SessionChangesResponse struct {
	ReqID     string              `json:"reqId"`
	SessionID string              `json:"sessionId"`
	State     string              `json:"state"` // ok | unavailable
	Reason    string              `json:"reason,omitempty"`
	Files     []SessionChangeFile `json:"files,omitempty"`
	Added     int                 `json:"added,omitempty"`   // 各文件 Added 之和
	Removed   int                 `json:"removed,omitempty"` // 各文件 Removed 之和
	Foreign   bool                `json:"foreign,omitempty"`
	BaseAtMs  int64               `json:"baseAtMs,omitempty"` // 基线记下的时刻（Unix 毫秒）
}

// SessionFileDiffRequest 问一个文件相对基线的差异原文。
type SessionFileDiffRequest struct {
	ReqID           string           `json:"reqId"`
	SessionID       string           `json:"sessionId"`
	Path            string           `json:"path"` // 相对会话工作目录
	MachineID       string           `json:"machineId,omitempty"`
	Root            string           `json:"root,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// MaxSessionFileDiffBytes 是单个文件差异原文的字节上限；超了截断并标 Truncated，不静默丢。
const MaxSessionFileDiffBytes = 1 << 20

// SessionFileDiffResponse daemon→relay→发起方。Diff 是 unified diff 原文（`a/<path>` `b/<path>` 头）；
// Binary=true 时 Diff 为空。Status 沿用文件帧的 ok | error；error 时 Error 是码（not_changed、
// invalid_path、no_baseline、timeout、read_failed）。
type SessionFileDiffResponse struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Diff      string `json:"diff,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	FileState string `json:"fileState,omitempty"` // added | modified | deleted
	Added     int    `json:"added,omitempty"`
	Removed   int    `json:"removed,omitempty"`
}
