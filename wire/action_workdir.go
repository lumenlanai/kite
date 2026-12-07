package wire

import (
	"fmt"
	"regexp"
	"strings"
)

// ── 受控工作流行动的工作目录──────────────────────────────────
//
// 一场行动 = 一台机器 × 一个仓库 × 一个独立 worktree（里程碑 D2/D3）。这里的每一步——
// 建 worktree、落任务书、复位、跑验收命令、提交、推送、开 PR、收尾——都在那台机器上
// 按**固定 argv** 完成，relay 只说「做哪一步」，路径由 daemon 按 repo + 行动号自己算：
//
//	<repo>/.kite/worktrees/<runId>/                 行动的独立 worktree（集成分支 kite/<runId>）
//	<repo>/.kite/cache/action/<runId>/plan.md       任务书
//	<repo>/.kite/cache/action/<runId>/tasks/task-NN.md
//
// 🔴 为什么不复用通用 remote.exec：那条通道受每机 ALLOW_SHELL 物理闸，而这几步是行动自己的
// 簿记（建目录、提交、推送），不是「替用户在远端跑一条命令」。把它们做成固定 argv 的专用帧，
// 模型与 relay 都指定不了任意路径或任意 git 参数；唯一的「任意命令」是计划里的验收命令，
// 它与执行体本来就能跑的命令同一个信任级别（执行体拿的是 workspaceWrite 档），且只在该 worktree 里跑。
//
// 🔴 relay 不下发任何凭据：推送与开 PR 用的是那台机器上已经配好的 git / gh 身份。
// 没有 origin 或 gh 不可用时如实回「跳过了」，不算失败（D8）。

const (
	TypeActionWorkdirRequest  Type = "action.workdir.request"
	TypeActionWorkdirResponse Type = "action.workdir.response"
)

// CapActionWorkdirV1 表示 daemon 会执行 action.workdir.* 这一组请求。
// 旧 daemon 不声明它：relay 当场回「这台机器需要升级」，一帧都不发（旧 daemon 会静默丢掉不认识的帧）。
const CapActionWorkdirV1 = "action.workdir.v1"

const (
	ActionWorkdirPrepare   = "prepare"
	ActionWorkdirWrite     = "write"
	ActionWorkdirTaskBegin = "task_begin"
	ActionWorkdirVerify    = "verify"
	ActionWorkdirCommit    = "commit"
	ActionWorkdirPublish   = "publish"
	ActionWorkdirFinalize  = "finalize"
	ActionWorkdirCleanup   = "cleanup"
)

// 失败码。界面按码查文案，服务端不回文案。
const (
	// ActionWorkdirErrInvalid —— 请求本身不合法（未知操作、行动号 / 文件名 / 任务号形态不对）。
	ActionWorkdirErrInvalid = "workdir_invalid_request"
	// ActionWorkdirErrRepoRejected —— 仓库不在这台机器允许的工作区范围内，或不可访问。
	ActionWorkdirErrRepoRejected = "workdir_repo_rejected"
	// ActionWorkdirErrNotGit —— 选的目录不是 git 仓库。
	ActionWorkdirErrNotGit = "workdir_not_git"
	// ActionWorkdirErrNoCommit —— 仓库还没有任何提交，切不出行动分支。
	ActionWorkdirErrNoCommit = "workdir_no_commit"
	// ActionWorkdirErrNotPrepared —— worktree 不在（被人删了，或 prepare 没成功过）。
	ActionWorkdirErrNotPrepared = "workdir_not_prepared"
	// ActionWorkdirErrGitFailed —— git 自己失败了。Message 带最后一行输出。
	ActionWorkdirErrGitFailed = "workdir_git_failed"
	// ActionWorkdirErrTimeout —— 超过这一步的时间上限。
	ActionWorkdirErrTimeout = "workdir_timeout"
	// ActionWorkdirErrUnsupported —— 这台 daemon 还不会（旧版本）。relay 侧据能力位直接给出，不发帧。
	ActionWorkdirErrUnsupported = "workdir_unsupported"
)

// PR 相关的「跳过了」说明码（不是失败）。界面按码说人话。
const (
	ActionWorkdirPRSkippedNoOrigin = "pr_skipped_no_origin"
	ActionWorkdirPRSkippedNoGH     = "pr_skipped_no_gh"
	ActionWorkdirPRSkippedNoBase   = "pr_skipped_no_base"
	ActionWorkdirPRFailed          = "pr_failed"
	ActionWorkdirPushFailed        = "push_failed"
)

// 上限。它们同时约束 relay 渲染的内容与 daemon 收到的请求。
const (
	// ActionWorkdirMaxFileBytes 是单个任务书 / 报告文件的上限。控制面帧上限 4 MB，留足余量。
	ActionWorkdirMaxFileBytes = 512 << 10
	// ActionWorkdirMaxVerifyCommands 是单个任务验收命令条数上限。
	ActionWorkdirMaxVerifyCommands = 10
	// ActionWorkdirMaxCommandBytes 是单条验收命令的长度上限。
	ActionWorkdirMaxCommandBytes = 2000
	// ActionWorkdirDefaultCommandSeconds / ActionWorkdirMaxCommandSeconds：单条验收命令的时限。
	ActionWorkdirDefaultCommandSeconds = 600
	ActionWorkdirMaxCommandSeconds     = 1800
	// ActionWorkdirOutputTailBytes 是每条验收命令回传的输出尾部上限。
	ActionWorkdirOutputTailBytes = 16 << 10
	// ActionWorkdirGitSeconds 是单条 git / gh 命令的时限（推送与开 PR 走网络，给宽一点）。
	ActionWorkdirGitSeconds = 180
	// ActionWorkdirMaxPRBodyBytes 是 PR 正文上限（gh 自己也有上限，这里先收住）。
	ActionWorkdirMaxPRBodyBytes = 60 << 10
)

// ActionWorkdirRequest —— relay 让目标机对某场行动的工作目录做一步。
type ActionWorkdirRequest struct {
	ReqID string `json:"reqId"`
	Op    string `json:"op"`
	// Repo 是用户选的仓库（源工作树）。daemon 规范化并过工作区闸之后才用。
	Repo  string `json:"repo"`
	RunID string `json:"runId"`
	// WorkspacePolicy 与其它工作区动作同一把闸：缺了就拒。
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`

	// write：File 只能是 plan.md 或 tasks/task-NN.md。
	File    string `json:"file,omitempty"`
	Content string `json:"content,omitempty"`

	// task_begin / commit / publish：任务序号（从 1 起）。
	TaskSeq int `json:"taskSeq,omitempty"`
	// PerTaskBranch：每个任务在自己的分支 kite/<runId>-tNN 上提交，publish 时合进集成分支。
	PerTaskBranch bool   `json:"perTaskBranch,omitempty"`
	CommitMessage string `json:"commitMessage,omitempty"`

	// verify
	Commands       []string `json:"commands,omitempty"`
	CommandSeconds int      `json:"commandSeconds,omitempty"`

	// publish / finalize
	PRTitle string `json:"prTitle,omitempty"`
	PRBody  string `json:"prBody,omitempty"`
	// OpenPR：publish 时要不要给这个任务开 PR（PR 方式为 per_task 时为真）。
	OpenPR bool `json:"openPr,omitempty"`
	// BaseBranch：finalize 时集成 PR 的目标分支（prepare 时探到的基线分支）。
	BaseBranch string `json:"baseBranch,omitempty"`
}

// ActionVerifyResult 是一条验收命令的结果。
type ActionVerifyResult struct {
	Command    string `json:"command"`
	ExitCode   int    `json:"exitCode"`
	TimedOut   bool   `json:"timedOut,omitempty"`
	DurationMs int64  `json:"durationMs"`
	// OutputTail 是合并输出的尾部（至多 ActionWorkdirOutputTailBytes）。
	OutputTail string `json:"outputTail,omitempty"`
}

// ActionWorkdirResponse —— 目标机的回答。
type ActionWorkdirResponse struct {
	ReqID     string `json:"reqId"`
	Op        string `json:"op"`
	ErrorCode string `json:"errorCode,omitempty"`
	Message   string `json:"message,omitempty"`

	// prepare
	Worktree          string `json:"worktree,omitempty"`
	ActionDir         string `json:"actionDir,omitempty"`
	BaseBranch        string `json:"baseBranch,omitempty"`
	BaseCommit        string `json:"baseCommit,omitempty"`
	IntegrationBranch string `json:"integrationBranch,omitempty"`
	HasOrigin         bool   `json:"hasOrigin,omitempty"`
	// AlreadyPrepared：worktree 本来就在（续跑）。结果一样可用。
	AlreadyPrepared bool `json:"alreadyPrepared,omitempty"`

	// task_begin
	Branch      string `json:"branch,omitempty"`
	StartCommit string `json:"startCommit,omitempty"`

	// verify
	Passed  bool                 `json:"passed,omitempty"`
	Results []ActionVerifyResult `json:"results,omitempty"`

	// commit
	Commit       string `json:"commit,omitempty"`
	NoChanges    bool   `json:"noChanges,omitempty"`
	ChangedFiles int    `json:"changedFiles,omitempty"`

	// publish / finalize / prepare（推送）
	Pushed bool   `json:"pushed,omitempty"`
	Merged bool   `json:"merged,omitempty"`
	PRURL  string `json:"prUrl,omitempty"`
	// Note 是「跳过了什么」的说明码（ActionWorkdirPR* / ActionWorkdirPushFailed），不是失败。
	Note string `json:"note,omitempty"`
}

var (
	actionRunIDPattern    = regexp.MustCompile(`^wf_[a-z0-9]{8,40}$`)
	actionTaskFilePattern = regexp.MustCompile(`^tasks/task-[0-9]{2,3}\.md$`)
)

// ValidActionRunID 报告行动号的形态是否可以拼进路径与分支名。
func ValidActionRunID(runID string) bool { return actionRunIDPattern.MatchString(runID) }

// ValidActionWorkdirFile 报告 write 的目标是否是允许的那几种文件。
func ValidActionWorkdirFile(name string) bool {
	return name == "plan.md" || actionTaskFilePattern.MatchString(name)
}

// ActionIntegrationBranch 是行动的集成分支名。
func ActionIntegrationBranch(runID string) string { return "kite/" + runID }

// ActionTaskBranch 是第 seq 个任务的分支名。
//
// 🔴 不能写成 kite/<runId>/tNN：git 的引用是文件路径，refs/heads/kite/<runId> 已经是一个文件，
// 就不能再是目录——那样第一次建任务分支就会失败。
func ActionTaskBranch(runID string, seq int) string {
	return fmt.Sprintf("kite/%s-t%02d", runID, seq)
}

// ValidateActionWorkdirRequest 做两端共用的形态校验（relay 发之前、daemon 收到后各跑一次）。
func ValidateActionWorkdirRequest(req ActionWorkdirRequest) error {
	if strings.TrimSpace(req.ReqID) == "" {
		return fmt.Errorf("缺少请求号")
	}
	if strings.TrimSpace(req.Repo) == "" {
		return fmt.Errorf("缺少仓库")
	}
	if !ValidActionRunID(req.RunID) {
		return fmt.Errorf("行动号形态不对")
	}
	switch req.Op {
	case ActionWorkdirPrepare, ActionWorkdirFinalize, ActionWorkdirCleanup:
	case ActionWorkdirWrite:
		if !ValidActionWorkdirFile(req.File) {
			return fmt.Errorf("文件名不在允许范围内")
		}
		if len(req.Content) > ActionWorkdirMaxFileBytes {
			return fmt.Errorf("文件超出上限")
		}
	case ActionWorkdirTaskBegin, ActionWorkdirCommit, ActionWorkdirPublish:
		if req.TaskSeq < 1 || req.TaskSeq > 999 {
			return fmt.Errorf("任务序号不对")
		}
	case ActionWorkdirVerify:
		if len(req.Commands) == 0 || len(req.Commands) > ActionWorkdirMaxVerifyCommands {
			return fmt.Errorf("验收命令条数不对")
		}
		for _, command := range req.Commands {
			if strings.TrimSpace(command) == "" || len(command) > ActionWorkdirMaxCommandBytes {
				return fmt.Errorf("验收命令为空或过长")
			}
		}
		if req.CommandSeconds < 0 || req.CommandSeconds > ActionWorkdirMaxCommandSeconds {
			return fmt.Errorf("验收命令时限不对")
		}
	default:
		return fmt.Errorf("未知操作")
	}
	if len(req.PRBody) > ActionWorkdirMaxPRBodyBytes {
		return fmt.Errorf("PR 正文超出上限")
	}
	return nil
}

// ActionWorkdirServeSeconds 是 daemon 做完这一步的最长用时；relay 等待要严格长于它。
func ActionWorkdirServeSeconds(req ActionWorkdirRequest) int {
	switch req.Op {
	case ActionWorkdirVerify:
		per := req.CommandSeconds
		if per <= 0 {
			per = ActionWorkdirDefaultCommandSeconds
		}
		return per*len(req.Commands) + 30
	case ActionWorkdirPrepare:
		// worktree add + 推送集成分支。
		return ActionWorkdirGitSeconds*3 + 30
	case ActionWorkdirPublish, ActionWorkdirFinalize:
		// 推送 + 开 PR（或查已有 PR）+ 合并 + 再推送。
		return ActionWorkdirGitSeconds*5 + 30
	default:
		return ActionWorkdirGitSeconds*2 + 30
	}
}

// ── 受控工作流行动的网页推送──────────────────────────────

// TypeWorkflowUpdated：某场工作流行动刚落过库。只带标识与状态，网页据此回源取详情
// （详情里有目标、机器与报告，不该塞进广播帧）。只推给 owner。
const TypeWorkflowUpdated Type = "workflow.updated"

type WorkflowUpdated struct {
	RunID   string `json:"runId"`
	Status  string `json:"status"`
	Version uint64 `json:"version"`
}
