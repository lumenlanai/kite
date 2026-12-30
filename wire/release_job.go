package wire

import "regexp"

// 定义可续查的发布任务的 wire 协议。
//
// 发布机上的 daemon 以独立受限单元执行产品发布脚本，任务目录保存 stdout、事件 JSONL 与退出码，
// daemon 重启后仍可按任务号查到。三个帧都只走「relay ↔ 发布机 daemon」，不透传 web。
//
//   - job.start  relay → daemon：按任务号起一个任务（幂等：同一任务号重复下发返回已有任务，不重跑）。
//   - job.status 双向同型：relay → daemon 为查询（ReqID + JobID + EventsFrom），daemon → relay 为回执
//     或状态变化主动上报（主动上报 ReqID 为空）；daemon 每次重连后会把未结束的任务各报一次。
//   - job.cancel relay → daemon：请求取消；回执是一条 job.status。
//
// 安全红线：帧里**没有任何自由命令字段**。可执行入口只能是 daemon 本机配置里登记过的名字（Entry），
// 路径永远来自本机配置而非 relay；脚本内容必须与 ScriptSHA256（验收应用登记的摘要）一致才执行；
// 参数只有封闭集合（模式、版本、候选、回退点、灰度段、观察分钟）。relay 失陷也只能在
// 「已登记入口 × 已登记摘要」里调度。
const (
	TypeJobStart  Type = "job.start"  // relay → daemon
	TypeJobStatus Type = "job.status" // 双向同型，见上
	TypeJobCancel Type = "job.cancel" // relay → daemon
)

// CapReleaseJobV1 是「本 daemon 能执行可续查发布任务」的能力标识：仅在 Linux 且有 systemd 用户单元
// 可用、并登记了至少一个入口时声明。relay 据此选发布机，不声明的机器不会收到 job.* 帧。
const CapReleaseJobV1 = "release-job.v1"

// 发布脚本合同 v1 的模式（与 1.20.15「脚本合同」一致）。
const (
	JobModeProbe     = "probe"
	JobModeRehearse  = "rehearse"
	JobModePreflight = "preflight"
	JobModeDeploy    = "deploy"
	JobModeObserve   = "observe"
	JobModeRollback  = "rollback"
)

// JobObserveMaxMinutes 是观察时长上限：单元运行时限 6h 减去 30 分钟余量。
const JobObserveMaxMinutes = 330

// 灰度段（仅 deploy 可带）。
const (
	JobStageCanary = "canary"
	JobStageFull   = "full"
)

// 任务状态。running 之外都是终态（rejected 仅在内存里短暂保留，不落盘）；unknown 只在查询一个本机没有的任务号时返回。
const (
	JobStateRunning   = "running"
	JobStateSucceeded = "succeeded" // 退出码 0
	JobStateFailed    = "failed"    // 退出码非 0，见 ExitCode
	JobStateCancelled = "cancelled" // 已按 job.cancel 停止
	JobStateRejected  = "rejected"  // 起任务前被拒（摘要不符、入口未登记、参数不合法、忙…），脚本一行没跑
	JobStateLost      = "lost"      // 单元已不在且没有退出码（机器重启、被外部强杀）：按「需要人处理」对待
	JobStateTimedOut  = "timed_out" // 超过运行时限被系统终止（与 lost 区分：原因明确，不是失踪）
	JobStateUnknown   = "unknown"
)

// 拒绝原因码（JobStatus.RejectCode）。relay 只回码不回文案，界面按码查文案。
const (
	JobRejectUnsupported   = "unsupported"    // 本机不能跑发布任务
	JobRejectBadRequest    = "bad_request"    // 任务号 / 模式 / 参数不在封闭集合内
	JobRejectUnknownEntry  = "unknown_entry"  // 入口名未在本机登记
	JobRejectScriptMissing = "script_missing" // 登记路径上没有可执行的常规文件
	JobRejectDigest        = "digest_mismatch"
	JobRejectTreeMismatch  = "tree_mismatch"    // 入口所在工作树的 HEAD 与 sourceCommit 不符，或工作树不干净
	JobRejectUntrusted     = "script_untrusted" // 入口属主 / 权限 / 父目录链不可信，或不在专用发布 checkout 内
	JobRejectBusy          = "busy"             // 该入口已有另一个任务在跑
	JobRejectStartFailed   = "start_failed"

	// 发布 checkout 同步（汇流 RL-1）：HEAD 不是本次提交时，daemon 在专用发布 checkout 里自己 fetch、
	// 按 RC 标签解析并核对后才切过去。下面这些拒绝都发生在切换之前，工作树原样未动。
	JobRejectCheckoutDirty = "checkout_dirty"     // 工作树不干净，不做 stash / reset / clean
	JobRejectNotRC         = "not_rc"             // 没给 RC 标签名，或标签名与版本不符：只允许切到 RC 指向的提交
	JobRejectRCNotFound    = "rc_not_found"       // origin 上没有这个 RC 标签
	JobRejectRCMismatch    = "rc_mismatch"        // RC 标签指向的提交与期望提交不符
	JobRejectUnreachable   = "commit_unreachable" // 期望提交不在 origin 的 main 或任何 release/* 上
	// JobRejectRollbackTagNotFound: the previous version to roll back to has no tag on origin.
	JobRejectRollbackTagNotFound = "rollback_tag_not_found"
)

// 任务号 / 入口名 / 版本等的封闭格式。校验同时在 relay 与 daemon 两侧做（daemon 终判）。
var (
	jobIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,95}$`)
	jobEntryPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	jobVersionRegexp = regexp.MustCompile(`^v\d{1,4}\.\d{1,4}\.\d{1,4}$`)
	jobRCRegexp      = regexp.MustCompile(`^v\d{1,4}\.\d{1,4}\.\d{1,4}-rc\d{1,3}$`)
	jobSHA256Regexp  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	jobCommitRegexp  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// JobStart 是 relay 下发的起任务指令（下行）。
type JobStart struct {
	ReqID string `json:"reqId,omitempty"`
	// JobID 由 relay 从幂等键 release:<runId>:<stage>:<attempt> 派生；同一任务号只会跑一次。
	JobID string `json:"jobId"`
	// Entry 是本机已登记的入口名，路径来自 daemon 本机配置，帧里不带路径。
	Entry string `json:"entry"`
	Mode  string `json:"mode"`
	// ScriptSHA256 是验收应用登记的入口脚本摘要（小写十六进制）。daemon 执行前对登记路径上的文件现算核对。
	ScriptSHA256 string `json:"scriptSha256"`
	// SourceCommit 是本次发布脚本应来自的提交（40 位小写十六进制）。daemon 执行前核对入口所在 git 工作树的
	// HEAD 等于它、且 `git status --porcelain --untracked-files=all` 为空（含未跟踪文件），否则
	// rejected/tree_mismatch。入口必须位于发布机专用的发布 checkout 内（KITE_DAEMON_RELEASE_CHECKOUT_ROOT）。
	SourceCommit string `json:"sourceCommit"`

	Version string `json:"version"`
	RC      string `json:"rc,omitempty"`
	To      string `json:"to,omitempty"`
	// Stage 仅 deploy 可带（canary / full）；空 = 脚本自行决定。
	Stage string `json:"stage,omitempty"`
	// ObserveMinutes 仅 observe 可带，1~330（运行时限上限 6h 减去 30 分钟余量；daemon 同样终判）。
	ObserveMinutes int `json:"observeMinutes,omitempty"`

	// MemoryMaxMB 单元内存上限，缺省与上下限由 daemon 终判（默认 8192，范围 512~16384）。
	MemoryMaxMB int `json:"memoryMaxMb,omitempty"`
	// TimeoutSeconds 单元最长运行时间，缺省与上下限由 daemon 终判（默认 7200，范围 60~21600）。
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// JobCancel 是 relay 下发的取消指令（下行）。
type JobCancel struct {
	ReqID string `json:"reqId,omitempty"`
	JobID string `json:"jobId"`
}

// JobEventsPage 限额：单次回执最多带 JobEventsMaxLines 行事件，relay 按 EventsTotal 翻页续取。
const (
	JobEventsMaxLines = 200
	JobTailMaxBytes   = 4096
)

// JobStatus 是任务状态（双向同型）。
//
// 下行（relay → daemon，查询）只用 ReqID / JobID / EventsFrom；上行（回执 / 主动上报）填其余字段。
type JobStatus struct {
	ReqID string `json:"reqId,omitempty"`
	JobID string `json:"jobId"`
	// Seq 是该任务状态的单调序号（每次落盘 +1，重启后延续）。relay 收到乱序 / 重复的上报时按 Seq 取最大者；
	// 终态粘性：一旦见过终态，后到的较小 Seq 一律忽略。unknown / 未落盘的拒绝回执 Seq 为 0 或 1。
	Seq int64 `json:"seq,omitempty"`

	// EventsFrom（下行）是想从第几行事件开始取（0 起）；上行 EventsFrom 回显实际起点。
	EventsFrom int `json:"eventsFrom,omitempty"`

	State      string `json:"state,omitempty"`
	RejectCode string `json:"rejectCode,omitempty"`
	Message    string `json:"message,omitempty"` // 人读的一句话原因（已脱敏，不含路径外的内部细节）

	Entry   string `json:"entry,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Version string `json:"version,omitempty"`

	StartedAtUnixMs  int64 `json:"startedAtUnixMs,omitempty"`
	FinishedAtUnixMs int64 `json:"finishedAtUnixMs,omitempty"`
	// ExitCode 仅终态 succeeded / failed 有意义；用指针区分「退出码 0」与「还没有」。
	ExitCode *int `json:"exitCode,omitempty"`

	// Events 是 events.jsonl 里从 EventsFrom 起的原始行（每行一个 JSON 对象，脚本合同保证不含秘密值，
	// daemon 仍会脱敏一遍）；EventsTotal 是当前总行数。
	Events      []string `json:"events,omitempty"`
	EventsTotal int      `json:"eventsTotal,omitempty"`
	// StdoutTail 是合并输出的末尾片段，供排错展示（已脱敏）。
	StdoutTail string `json:"stdoutTail,omitempty"`

	// CheckoutSync：起这个任务前 daemon 把发布 checkout 从哪个提交切到了哪个提交（按哪个 RC 标签）。
	// 没切（HEAD 本来就是本次提交）时为空。relay 据此写时间线与审计。
	CheckoutSync *JobCheckoutSync `json:"checkoutSync,omitempty"`

	// MachineBusy 是本机此刻是否有发布任务在跑（同时决定排空式自更新是否跳过）；RunningJobs 是在跑的任务号。
	MachineBusy bool     `json:"machineBusy"`
	RunningJobs []string `json:"runningJobs,omitempty"`
}

// JobCheckoutSync 是一次发布 checkout 切换的记录。
type JobCheckoutSync struct {
	FromCommit string `json:"fromCommit"`
	ToCommit   string `json:"toCommit"`
	RC         string `json:"rc"`
	AtUnixMs   int64  `json:"atUnixMs"`
}

// ValidJobRC 判 RC 标签名是否合规。
func ValidJobRC(rc string) bool { return jobRCRegexp.MatchString(rc) }

// 任务终态判定。
func JobStateTerminal(state string) bool {
	switch state {
	case JobStateSucceeded, JobStateFailed, JobStateCancelled, JobStateRejected, JobStateLost, JobStateTimedOut:
		return true
	}
	return false
}

// ValidJobEntryName 判入口名是否合规（daemon 解析本机登记入口时用）。
func ValidJobEntryName(name string) bool { return jobEntryPattern.MatchString(name) }

// ValidJobMode 判模式是否在封闭集合内。
func ValidJobMode(mode string) bool {
	switch mode {
	case JobModeProbe, JobModeRehearse, JobModePreflight,
		JobModeDeploy, JobModeObserve, JobModeRollback:
		return true
	}
	return false
}

// ValidateJobStart 校验起任务指令是否落在封闭集合内；返回拒绝原因码与一句话说明，合法返回 ("", "")。
// relay 下发前与 daemon 执行前各调一次——daemon 的结果才是终判。
func ValidateJobStart(s JobStart) (code, msg string) {
	bad := func(m string) (string, string) { return JobRejectBadRequest, m }
	if !jobIDPattern.MatchString(s.JobID) {
		return bad("任务号格式不合法")
	}
	if !jobEntryPattern.MatchString(s.Entry) {
		return bad("入口名格式不合法")
	}
	if !ValidJobMode(s.Mode) {
		return bad("模式不在允许范围内")
	}
	if !jobSHA256Regexp.MatchString(s.ScriptSHA256) {
		return bad("脚本摘要格式不合法")
	}
	if !jobVersionRegexp.MatchString(s.Version) {
		return bad("版本号格式不合法")
	}
	if !jobCommitRegexp.MatchString(s.SourceCommit) {
		return bad("来源提交格式不合法")
	}
	if s.RC != "" && !jobRCRegexp.MatchString(s.RC) {
		return bad("候选版本格式不合法")
	}
	if s.To != "" && !jobVersionRegexp.MatchString(s.To) {
		return bad("回退点格式不合法")
	}
	if s.Mode == JobModeRollback && s.To == "" {
		return bad("退回需要指定回退点")
	}
	if s.Stage != "" {
		if s.Mode != JobModeDeploy {
			return bad("只有上线可以指定分段")
		}
		if s.Stage != JobStageCanary && s.Stage != JobStageFull {
			return bad("分段不在允许范围内")
		}
	}
	if s.ObserveMinutes != 0 {
		if s.Mode != JobModeObserve {
			return bad("只有观察可以指定时长")
		}
		if s.ObserveMinutes < 1 || s.ObserveMinutes > JobObserveMaxMinutes {
			return bad("观察时长不在允许范围内")
		}
	}
	return "", ""
}
