package wire

import (
	"regexp"
	"strings"
)

// 托管观察（watch）与定时器的线协议。命名统一用 watch.* / session.watchlist，
// 与已有的 session.waits（待答快照）不重名。relay 对这些帧只做落库和转发，从不执行（W0）。
const (
	TypeWatchStart       Type = "watch.start"       // relay → daemon
	TypeWatchState       Type = "watch.state"       // daemon → relay
	TypeWatchStep        Type = "watch.step"        // daemon → relay
	TypeWatchProgress    Type = "watch.progress"    // daemon → relay
	TypeWatchCancel      Type = "watch.cancel"      // relay → daemon
	TypeWatchResume      Type = "watch.resume"      // relay → daemon
	TypeWatchSnapshot    Type = "watch.snapshot"    // daemon → relay
	TypeWatchAck         Type = "watch.ack"         // relay → daemon
	TypeSessionWatchlist Type = "session.watchlist" // relay → web

	// CapWatchV1：daemon 在 Hello 里声明，同时带上 Hello.WatchShells。
	CapWatchV1 = "watch.v1"
	// CapSessionWatchlistV1：relay 在 HelloAck 里声明。双方都声明才启用新帧和新工具。
	CapSessionWatchlistV1 = "session.watchlist.v1"
	// CapHelloStartingRunsV1：daemon 在 Hello 声明 StartingRuns 为空即没有启动中的对话（T-04）。
	CapHelloStartingRunsV1 = "hello.starting-runs.v1"

	// NativeTimersOff 是 SessionStart / SessionResume 的 NativeTimers 取值：关掉 Claude 自带的定时工具。
	NativeTimersOff = "off"
)

// 观察与定时器的数量、大小、时长上限，relay 与 daemon 共用同一份。
const (
	WatchMaxCommandBytes      = 4096
	WatchMaxLabelRunes        = 60
	WatchMinTimeoutSeconds    = 60
	WatchMaxTimeoutSeconds    = 21600
	WatchDefaultTimeoutSecond = 1800
	WatchMaxSteps             = 10
	WatchMaxCheckpoints       = 5
	WatchMaxPerSession        = 3
	WatchMaxPerMachine        = 16
	WatchTailMaxBytes         = 64 << 10
	WatchStepTailMaxBytes     = 4 << 10
	WatchProgressMaxBytes     = 200
	WatchProgressMinInterval  = 10 // 秒
	WatchWakeTailLines        = 40
	WatchWakeTailMaxBytes     = 4 << 10
	WatchGetTailMaxLines      = 400
	WatchLogMaxBytes          = 64 << 20
	WatchStartConfirmSeconds  = 60 // notAfter 与 start_unconfirmed 共用
	WatchDeadlineGraceSeconds = 120
	WatchPauseMaxSeconds      = 30 * 60
	WatchDrainMaxSeconds      = 10 * 60
	WatchPendingResultMax     = 50 // daemon 本机日志里未确认结局的上限
	WatchRetainDays           = 7

	TimerMaxWakes          = 6
	TimerMaxActive         = 2
	TimerMinDelaySeconds   = 60
	TimerMaxDelaySeconds   = 21600
	TimerMinEverySeconds   = 300
	TimerMaxEverySeconds   = 21600
	TimerNoteMaxRunes      = 300
	WatchStepsResultMaxLen = WatchMaxSteps
)

// WatchState 是观察的状态名。终态见 IsTerminal。
type WatchState string

const (
	WatchStarting         WatchState = "starting"
	WatchRunning          WatchState = "running"
	WatchPaused           WatchState = "paused"
	WatchSucceeded        WatchState = "succeeded"
	WatchFailed           WatchState = "failed"
	WatchTimedOut         WatchState = "timed_out"
	WatchCancelled        WatchState = "cancelled"
	WatchInterrupted      WatchState = "interrupted"
	WatchStartUnconfirmed WatchState = "start_unconfirmed"
	WatchLost             WatchState = "lost"
)

func (s WatchState) IsTerminal() bool {
	switch s {
	case WatchSucceeded, WatchFailed, WatchTimedOut, WatchCancelled, WatchInterrupted, WatchStartUnconfirmed, WatchLost:
		return true
	}
	return false
}

// Valid 只认 daemon 可以回报的状态：starting / start_unconfirmed / lost 由 relay 自己判定。
func (s WatchState) ValidFromDaemon() bool {
	switch s {
	case WatchRunning, WatchPaused, WatchSucceeded, WatchFailed, WatchTimedOut, WatchCancelled, WatchInterrupted:
		return true
	}
	return false
}

// 观察的 reason 取值。
const (
	WatchReasonExitNonzero         = "exit_nonzero"
	WatchReasonSpawnFailed         = "spawn_failed"
	WatchReasonTimeout             = "timeout"
	WatchReasonNoResult            = "no_result"
	WatchReasonByMember            = "by_member"
	WatchReasonByHost              = "by_host"
	WatchReasonByUser              = "by_user"
	WatchReasonPauseTimeout        = "pause_timeout"
	WatchReasonSessionEnded        = "session_ended"
	WatchReasonDaemonRestarted     = "daemon_restarted"
	WatchReasonDaemonRestarting    = "daemon_restarting"
	WatchReasonMachineOffline      = "machine_offline"
	WatchReasonPermissionChanged   = "permission_changed"
	WatchReasonRunChanged          = "run_changed"
	WatchReasonStartExpired        = "start_expired"
	WatchReasonWorkdirOutside      = "workdir_outside_session"
	WatchReasonMachineWatchLimit   = "machine_watch_limit"
	WatchReasonShellUnavailable    = "shell_unavailable"
	WatchPermissionKindRemoteShell = "remote_shell"
)

// WatchNotExecuted 判断 reason 是否属于「daemon 能证明命令没有执行」的情形。
// daemon_restarting 只在关门之后受理时才是；此时 daemon 自己会带 NotExecuted，relay 以回报为准。
func WatchNotExecutedReason(reason string) bool {
	switch reason {
	case WatchReasonSpawnFailed, WatchReasonPermissionChanged, WatchReasonRunChanged, WatchReasonStartExpired,
		WatchReasonWorkdirOutside, WatchReasonMachineWatchLimit, WatchReasonShellUnavailable:
		return true
	}
	return false
}

// 分步观察检查点动作。
const (
	WatchOnSuccessContinue = "continue"
	WatchOnSuccessNotify   = "notify"
	WatchOnSuccessPause    = "pause"
	WatchOnFailureStop     = "stop"
	WatchOnFailureContinue = "continue"
)

var (
	watchIDPattern  = regexp.MustCompile(`^w_[A-Za-z0-9_-]{22}$`)
	timerIDPattern  = regexp.MustCompile(`^tm_[A-Za-z0-9_-]{22}$`)
	watchShellNames = map[string]bool{"auto": true, "bash": true, "sh": true, "zsh": true, "pwsh": true, "powershell": true, "cmd": true}
)

func ValidWatchID(id string) bool { return watchIDPattern.MatchString(id) }
func ValidTimerID(id string) bool { return timerIDPattern.MatchString(id) }

// ValidWatchShell 只认设计里列出的写法；daemon 与 relay 共用。
func ValidWatchShell(shell string) bool { return watchShellNames[strings.TrimSpace(shell)] }

// WatchStepSpec 是 steps 里的一步。command 与 file 二选一。
type WatchStepSpec struct {
	Label     string `json:"label"`
	Command   string `json:"command,omitempty"`
	File      string `json:"file,omitempty"`
	Shell     string `json:"shell,omitempty"`
	TimeoutMs int64  `json:"timeoutMs,omitempty"`
	OnSuccess string `json:"onSuccess"`
	OnFailure string `json:"onFailure"`
}

// WatchStart：relay → daemon。DeadlineAt / NotAfter 是毫秒时间戳（受理时刻定死的绝对值）。
type WatchStart struct {
	WatchID    string          `json:"watchId"`
	SessionID  string          `json:"sessionId"`
	RunID      string          `json:"runId"`
	Shell      string          `json:"shell"`
	Command    string          `json:"command,omitempty"`
	Steps      []WatchStepSpec `json:"steps,omitempty"`
	Workdir    string          `json:"workdir,omitempty"`
	LogPath    string          `json:"logPath,omitempty"`
	DeadlineAt int64           `json:"deadlineAt"`
	NotAfter   int64           `json:"notAfter"`
	// compat: PermissionKind 恒为 WatchPermissionKindRemoteShell，只为尚未按档位类别判断的旧 daemon：
	// 它们只在值为 allow_all 时再按自己的名单核档位，发别的值即可不更新照常执行。只读与计划档由 relay
	// 先拦下，现行 daemon 不读它。删除版本与前提见过渡台账。
	PermissionKind  string           `json:"permissionKind"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// WatchStepResult 是结局里每一步的结果。
type WatchStepResult struct {
	K          int    `json:"k"`
	State      string `json:"state"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

// WatchStateFrame：daemon → relay。Seq 对同一条观察单调递增；relay 提交入库后回 watch.ack{watchId, seq}。
type WatchStateFrame struct {
	WatchID       string            `json:"watchId"`
	RunID         string            `json:"runId"`
	Seq           int64             `json:"seq"`
	State         WatchState        `json:"state"`
	Reason        string            `json:"reason,omitempty"`
	NotExecuted   bool              `json:"notExecuted,omitempty"`
	ExitCode      *int              `json:"exitCode,omitempty"`
	StartedAt     int64             `json:"startedAt,omitempty"`
	EndedAt       int64             `json:"endedAt,omitempty"`
	Tail          string            `json:"tail,omitempty"`
	TailBytes     int               `json:"tailBytes,omitempty"`
	TailTruncated bool              `json:"tailTruncated,omitempty"`
	LogTruncated  bool              `json:"logTruncated,omitempty"`
	Steps         []WatchStepResult `json:"steps,omitempty"`
}

// WatchStepFrame：daemon → relay，检查点（notify / pause）。每个步骤编号只发一次，尾部 ≤ 4 KiB。
type WatchStepFrame struct {
	WatchID  string `json:"watchId"`
	RunID    string `json:"runId"`
	K        int    `json:"k"`
	State    string `json:"state"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Action   string `json:"action"`
	Tail     string `json:"tail,omitempty"`
}

// WatchProgressFrame：daemon → relay，只用于显示，不叫醒成员。
type WatchProgressFrame struct {
	WatchID string `json:"watchId"`
	Line    string `json:"line"`
	At      int64  `json:"at"`
}

// WatchCancel / WatchResume：relay → daemon。
type WatchCancel struct {
	WatchID string `json:"watchId"`
	Reason  string `json:"reason"`
}
type WatchResume struct {
	WatchID string `json:"watchId"`
	K       int    `json:"k"`
}

// WatchSnapshotItem 只带编号和状态。
type WatchSnapshotItem struct {
	WatchID string     `json:"watchId"`
	RunID   string     `json:"runId"`
	State   WatchState `json:"state"`
	Seq     int64      `json:"seq"`
}

// WatchSnapshot：daemon → relay，每次重连后发一次。
type WatchSnapshot struct {
	BootID string              `json:"bootId"`
	Items  []WatchSnapshotItem `json:"items"`
}

// WatchAck：relay → daemon，结局提交入库后回。
type WatchAck struct {
	WatchID string `json:"watchId"`
	Seq     int64  `json:"seq"`
}

// SessionWatchlist：relay → web，也是 Session 视图里的 watchlist 字段。
// 契约文件 contracts/watchlist-wire-v1.json 与 web/src/wire/events.ts 逐字段对照。
type SessionWatchlist struct {
	SessionID    string           `json:"sessionId"`
	Rev          int64            `json:"rev"`
	Watches      []WatchlistWatch `json:"watches"`
	Timers       []WatchlistTimer `json:"timers"`
	PendingWakes int              `json:"pendingWakes"`
}

type WatchlistWatch struct {
	ID         string         `json:"id"`
	Label      string         `json:"label"`
	State      string         `json:"state"`
	DeadlineAt int64          `json:"deadlineAt"`
	StartedAt  int64          `json:"startedAt,omitempty"`
	Step       *WatchlistStep `json:"step,omitempty"`
	Progress   string         `json:"progress,omitempty"`
	Paused     bool           `json:"paused,omitempty"`
}

type WatchlistStep struct {
	K     int    `json:"k"`
	N     int    `json:"n"`
	Label string `json:"label"`
}

type WatchlistTimer struct {
	ID       string `json:"id"`
	Note     string `json:"note"`
	NextAt   int64  `json:"nextAt"`
	MaxWakes int    `json:"maxWakes"`
	Fired    int    `json:"fired"`
}

// WatchFrames 供契约测试枚举新增的帧；不参与路由。
func WatchFrames() map[Type]any {
	return map[Type]any{
		TypeWatchStart: WatchStart{}, TypeWatchState: WatchStateFrame{}, TypeWatchStep: WatchStepFrame{},
		TypeWatchProgress: WatchProgressFrame{}, TypeWatchCancel: WatchCancel{}, TypeWatchResume: WatchResume{},
		TypeWatchSnapshot: WatchSnapshot{}, TypeWatchAck: WatchAck{}, TypeSessionWatchlist: SessionWatchlist{},
	}
}

// WatchBlockedByPermissionKind 是托管观察唯一的档位条件：档位声明的类别是只读或计划时拒绝，
// 其余（含取不到类别）放行，能不能调用由智能体自己的档位规则管。relay 与 daemon 共用。
func WatchBlockedByPermissionKind(kind string) bool {
	return kind == PermissionKindReadOnly || kind == PermissionKindPlan
}
