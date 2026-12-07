package wire

// ── 把项目取到目标机上─────────────────────────────────────────
//
// 换机器就一并换工作目录：目标机上已有该仓的工作树就用它，账号记忆里有就确认它，
// 都没有才把仓库取过来。取仓库这一步落在 daemon 上，因为路径与 git 凭据都只在那台机器上。
//
// 🔴 relay **不下发任何凭据**。clone 用的是目标机上已经配好的那套 git 凭据
// （credential helper / SSH key / 已登录的 gh）。把凭据经 relay 送到别的机器上，
// 等于让中继持有并转发用户的 git 身份——那是另一个量级的授权，本版不做。
//
// 🔴 remote 由 relay 按账号已知的指纹校验过才会下来（`code_projects` 里有这个指纹）。
// daemon 这一侧仍然独立再校一遍传输形态：它是最后一道，而且它是那个真正会执行 git 的人。

const (
	TypeWorkspaceCloneRequest  Type = "workspace.clone.request"
	TypeWorkspaceCloneResponse Type = "workspace.clone.response"
)

// WorkspaceCloneRequest —— relay 让目标机把一个仓库取到本地。
type WorkspaceCloneRequest struct {
	ReqID string `json:"reqId"`
	// Remote 是原样 remote（用户认得的那一串）。relay 已确认它的归一化指纹在该账号的
	// 项目里存在；daemon 仍会独立校验传输形态。
	Remote string `json:"remote"`
	// Ref 是可选的基线分支/tag。给了就 `--branch <ref>`；给不出来时按远端默认分支。
	Ref string `json:"ref,omitempty"`
	// ParentDir 是落点的**父目录**：最终目录是 ParentDir/<Name>。
	//
	// 空 = relay 也推断不出来，由 daemon 按本机默认根决定（路径事实的权威在目标机，
	// 不在 relay——relay 猜一个不存在的父目录只会换来一次干净失败）。
	ParentDir string `json:"parentDir,omitempty"`
	// Name 是目录名。空则由 daemon 从 remote 末段取。
	Name            string           `json:"name,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// WorkspaceCloneResponse —— 目标机的回答。
//
// 成功时 CanonicalWorkspace 是那台机器认可的规范路径（EvalSymlinks 之后），
// 之后所有 exec 与文件操作都用它，不用请求里那个拼写。
type WorkspaceCloneResponse struct {
	ReqID              string `json:"reqId"`
	CanonicalWorkspace string `json:"canonicalWorkspace,omitempty"`
	Remote             string `json:"remote,omitempty"`
	// AlreadyPresent 说明落点上本来就有这个仓（并发解析、或上一次已经取过）：
	// 没有重新 clone，但结果一样可用。它是事实，不是错误。
	AlreadyPresent bool   `json:"alreadyPresent,omitempty"`
	ErrorCode      string `json:"errorCode,omitempty"`
	Message        string `json:"message,omitempty"`
}

// clone 的失败码。界面按码查文案，服务端不回文案。
const (
	// WorkspaceCloneErrRemoteRejected —— 这个 remote 的传输形态不被接受
	// （`ext::` 能执行任意命令、`file://` 不是远端、`-` 开头会被 git 当成选项）。
	WorkspaceCloneErrRemoteRejected = "clone_remote_rejected"
	// WorkspaceCloneErrDestOccupied —— 落点已被别的东西占着（存在但不是这个仓的工作树）。
	WorkspaceCloneErrDestOccupied = "clone_dest_occupied"
	// WorkspaceCloneErrDestRejected —— 落点不在这台机器允许的工作区范围内。
	WorkspaceCloneErrDestRejected = "clone_dest_rejected"
	// WorkspaceCloneErrFailed —— git 自己失败了（网络、鉴权、ref 不存在）。
	WorkspaceCloneErrFailed = "clone_failed"
	// WorkspaceCloneErrTimeout —— 超过这台机器给一次 clone 的时间上限。
	WorkspaceCloneErrTimeout = "clone_timeout"
	// WorkspaceCloneErrUnsupported —— 这台 daemon 还不会取仓库（旧版本）。
	WorkspaceCloneErrUnsupported = "clone_unsupported"
)

// WorkspaceCloneMaxServeSeconds 是 daemon 给一次 clone 的时间上限，也是这条链上的公共锚。
//
// 🔴 与 DirListMaxServeMillis 同一条纪律，而这条链上有**三层**：
//
//	daemon 硬顶（这个常量） < relay 等一次 clone（workspaceCloneWait） < 一条委托的整体时限
//
// 里面那层比外面那层先放弃才是对的。反过来——外层先到期而目标机还在把仓库往下拉——
// 用户得到「取不到」，磁盘上却多出一个半成品目录，下一次解析还会撞在它上面。
//
// 取 300 秒不是拍脑袋：一条委托的整体时限是 10 分钟（delegateDispatchTimeout），
// 解析之后还要真的把活派出去，所以 clone 最多只能占其中一半。两条不等式各有一条断言守着
// （TestWorkspaceCloneWaitOutlastsDaemonServeCap / TestDelegateDispatchOutlastsWorkspaceClone），
// 单独改小任何一个都会有人变红。
const WorkspaceCloneMaxServeSeconds = 300
