package wire

import "encoding/json"

// 本文件是「远程重启 daemon」（机器右键菜单）的 wire 协议定义。
// 单独成文件（不并入 daemon_upgrade.go）——重启无版本/下载语义，只是「优雅退出交由服务管理器拉起」。

// TypeDaemonRestart —— relay 通知 daemon 优雅自重启（下行 relay→daemon，不透传 web）。
//
// daemon 收到后：drain 归档运行中会话 → 同步组杀会话进程（闭合孤儿窗口，复用自更新两原语）→
// os.Exit(0)，由服务管理器（systemd Restart=always / launchd KeepAlive / Windows launcher 循环）
// 重新拉起后自动回连。不写 update-pending 标记 → launcher decideRollback 走稳态直接放行，不触发回滚计数。
//
// 旧 daemon 不认本帧 → dispatch switch 无匹配静默忽略（向后兼容）；relay 侧据 hello.Caps 的
// CapDaemonRestartPlan 预判，不支持的机器直接 409、不下发（诚实：不假装已触发）。
const TypeDaemonRestart Type = "daemon.restart"

// Requires a frozen affected-session set and supports drain mode.
const CapDaemonRestartPlan = "daemon.restart.plan.v2"

// DaemonRestart 是 relay 下发的重启指令 payload（下行）。
type DaemonRestart struct {
	DispatchSeq      uint64   `json:"dispatchSeq"`
	RemoteCommandIDs []string `json:"remoteCommandIds"`
	TargetRequestID  string   `json:"targetRequestId,omitempty"`
	Mode             string   `json:"mode,omitempty"`
	SessionIDs       []string `json:"sessionIds"` // nil is invalid; [] explicitly freezes an empty set.
	RequestID        string   `json:"requestId,omitempty"`
	// Reason 触发缘由（审计/日志用，如 "user-menu"）。
	Reason string `json:"reason,omitempty"`
}

// DaemonRestartResult is correlated to the authorized dispatch, never broadcast.
const TypeDaemonRestartResult Type = "daemon.restart.result"

type DaemonRestartResult struct {
	StartedAt string `json:"startedAt"`
	RequestID string `json:"requestId"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

// Remote command metadata contains no argv, prompt, environment, or workspace.
const TypeDaemonRemoteWork Type = "daemon.remote.work"
const RemoteWorkShellSummary = "Remote shell command"
const RemoteWorkAgentSummary = "Remote agent task"

type ActiveRemoteCommand struct {
	ID        string `json:"id"`
	Summary   string `json:"summary"`
	StartedAt string `json:"startedAt"`
}
type DaemonRemoteWork struct {
	StartedAt string              `json:"startedAt"`
	Sequence  uint64              `json:"sequence"`
	Command   ActiveRemoteCommand `json:"command"`
	Ended     bool                `json:"ended"`
}

const TypeDaemonRemoteWorkSnapshot Type = "daemon.remote.work.snapshot"

type DaemonRemoteWorkSnapshot struct {
	StartedAt            string                `json:"startedAt"`
	Sequence             uint64                `json:"sequence"`
	ActiveRemoteCommands []ActiveRemoteCommand `json:"activeRemoteCommands"`
}

// Current attempt is a reconnect snapshot, not permission to invent a request.
// Only one cancel can be admitted while the current attempt is canceling.
const RestartAttemptMaxCancelRequests = 1

type DaemonRestartAttempt struct {
	CancelRequestIDs []string `json:"cancelRequestIds"`
	RequestID        string   `json:"requestId"`
	Phase            string   `json:"phase"`
}

// Reliable restart receipts share the daemon P0 journal; legacy socket writes never ACK them.
const CapDaemonRestartReceipts = "daemon.restart.receipts.v1"
const TypeDaemonRestartOutbox Type = "daemon.restart.outbox"
const RestartOutboxMaxPending = 1024

type RestartOutboxPending struct {
	RequestID string `json:"requestId"`
	StartedAt string `json:"startedAt"`
}

// A nil list, missing Known, or an oversized list is unknown, never proof of absence.
type DaemonRestartOutbox struct {
	RestartAttemptKnown  bool                   `json:"restartAttemptKnown"`
	RestartAttempt       *DaemonRestartAttempt  `json:"restartAttempt"`
	RestartSeenThrough   uint64                 `json:"restartSeenThrough"`
	RestartOutboxKnown   bool                   `json:"restartOutboxKnown"`
	RestartOutboxPending []RestartOutboxPending `json:"restartOutboxPending"`
}

// Presence matters: Known=true alone cannot bless an omitted half of the proof.
func completeRestartProofFields(raw map[string]json.RawMessage) bool {
	for _, key := range []string{"restartOutboxKnown", "restartOutboxPending", "restartAttemptKnown", "restartAttempt"} {
		if _, ok := raw[key]; !ok {
			return false
		}
	}
	return true
}
func (p *DaemonRestartOutbox) UnmarshalJSON(data []byte) error {
	type plain DaemonRestartOutbox
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = DaemonRestartOutbox(v)
	if !completeRestartProofFields(raw) {
		p.RestartOutboxKnown = false
		p.RestartAttemptKnown = false
	}
	return nil
}
func (h *Hello) UnmarshalJSON(data []byte) error {
	type plain Hello
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*h = Hello(v)
	if !completeRestartProofFields(raw) {
		h.RestartOutboxKnown = false
		h.RestartAttemptKnown = false
	}
	return nil
}

// Explicit authenticated receipt refusal is the only negative ACK that permits
// deleting a restart journal entry. Handshake failures never imply this decision.
const RestartReceiptUnacceptable = "restart_receipt_unacceptable"
const RestartAuthorizationExpired = "restart_authorization_expired"
const RestartTerminalConflict = "restart_terminal_conflict"
