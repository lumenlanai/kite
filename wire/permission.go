package wire

import "time"

// 对话中换权限。随帧收发的结构仍在 events.go（网页字段比对只看它）。

// CapSessionResumeModeV2：电脑端认 SessionKill / SessionResume 的 PermissionResolve 与 FallbackMode。
const CapSessionResumeModeV2 = "session.resume-mode.v2"

// 密钥卡换模式进度帧（SessionPermissionSwitch）的 State。
const (
	PermissionSwitchSwitching = "switching"
	PermissionSwitchSwitched  = "switched"
	PermissionSwitchFailed    = "failed"
)

// SessionPermissionControl 是会话视图里的 permissionControl：对话中换权限的现状。
type SessionPermissionControl struct {
	// Approved 是批准过的档；"default" = 默认。
	Approved string `json:"approved"`
	// Available：这个对话能不能换权限。
	Available bool `json:"available"`
	// Blocked：Available 但此刻换不了的原因码。
	Blocked string `json:"blocked,omitempty"`
	// OwnTimers：智能体自己设的定时换档后可能不再触发。
	OwnTimers bool                      `json:"ownTimers,omitempty"`
	Pending   *SessionPermissionRequest `json:"pending,omitempty"`
	Last      *SessionPermissionRequest `json:"last,omitempty"`
}

// SessionPermissionRequest 是一次换权限请求（pending 或最近一次结束的 last）。
type SessionPermissionRequest struct {
	RequestID string         `json:"requestId"`
	Mode      PermissionMode `json:"mode"`
	From      PermissionMode `json:"from"`
	When      string         `json:"when"`
	State     string         `json:"state"`
	Reason    string         `json:"reason,omitempty"`
	At        time.Time      `json:"at"`
}

const (
	PermissionWhenAfterTurn = "after_turn"
	PermissionWhenNow       = "now"

	PermissionRequestQueued      = "queued"
	PermissionRequestApplying    = "applying"
	PermissionRequestApplied     = "applied"
	PermissionRequestFailed      = "failed"
	PermissionRequestCancelled   = "cancelled"
	PermissionRequestUnconfirmed = "unconfirmed"
)

// HasNativeTimers：这家智能体自带定时工具，重启进程后之前设的不一定还在。
func HasNativeTimers(agent string) bool { return VendorOf(agent) == "claude-code" }
