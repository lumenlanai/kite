package wire

import "encoding/json"

// 应用底座契约：界面文件、一次性票、应用调用、私有存储与顶栏偏好。

type AppViewTicket struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt"`
	Sha256    string `json:"sha256"`
	Version   string `json:"version"`
}

type AppCallRequest struct {
	View           string          `json:"view"`
	Name           string          `json:"name"`
	Arguments      json.RawMessage `json:"arguments"`
	IdempotencyKey string          `json:"idempotencyKey"`
}

type AppCallReply struct {
	Status   string                `json:"status"` // done | needs_confirmation | failed
	Result   json.RawMessage       `json:"result,omitempty"`
	CallID   string                `json:"callId,omitempty"`
	Decision *OpsNeedsConfirmation `json:"decision,omitempty"`
	Code     string                `json:"code,omitempty"`
}

type AppStateView struct {
	State    json.RawMessage `json:"state"`
	MaxBytes int             `json:"maxBytes"`
}

// AppData is what an application and the member's agents share: its settings,
// with the version a write is conditional on.
type AppData struct {
	App     string                     `json:"app"`
	Values  map[string]json.RawMessage `json:"values"`
	Version int64                      `json:"version"`
}

// AddonPackedView is one view file's metadata reported by a local pack.
type AddonPackedView struct {
	File   string `json:"file"`
	Sha256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

type AppNavPrefs struct {
	Order  []string `json:"order"`
	Hidden []string `json:"hidden"`
	Home   string   `json:"home"`
}

// 应用错误码（JSON-RPC error.data.code 及 HTTP / AppCallReply 共用）。
const (
	AppErrCallRejected          = "ops_call_rejected"
	AppErrDecisionDeferred      = "decision_deferred"
	AppErrToolUndeclared        = "app_tool_undeclared"
	AppErrPermissionRequired    = "app_permission_required"
	AppErrNotAllowed            = "app_not_allowed"
	AppErrOpsNotAllowed         = "ops_not_allowed"
	AppErrUnavailable           = "app_unavailable"
	AppErrBusy                  = "app_busy"
	AppErrCallExpired           = "ops_call_expired"
	AppErrToolFailed            = "mcp_tool_failed"
	AppErrCallInProgress        = "app_call_in_progress"
	AppErrRateLimited           = "app_rate_limited"
	AppErrNotFound              = "app_not_found"
	AppErrDisabled              = "app_disabled"
	AppErrViewUnavailable       = "app_view_unavailable"
	AppErrMachineOffline        = "app_machine_offline"
	AppErrMachineUpdateRequired = "app_machine_update_required"
	AppErrPackageMissing        = "app_package_missing"
	AppErrStateTooLarge         = "app_state_too_large"
	AppErrStateRateLimited      = "app_state_rate_limited"
	AppErrCallNotFound          = "app_call_not_found"
	AppErrStoreDown             = "app_store_down"
	AppErrLeft                  = "app_left"
	AppErrNoResponse            = "app_no_response"
	AppErrDataConflict          = "app_data_conflict"
	AppErrDataTooLarge          = "app_data_too_large"
	AppErrDataReserved          = "app_data_reserved"
	AppErrSecretContent         = "secret_like_content"
)

// 应用 JSON-RPC 错误码。
const (
	AppRPCCallRejected   = -32001
	AppRPCDeferred       = -32002
	AppRPCToolUndeclared = -32003
	AppRPCNotAllowed     = -32004
	AppRPCUnavailable    = -32005
	AppRPCBusy           = -32006
	AppRPCCallExpired    = -32007
	AppRPCToolFailed     = -32008
	AppRPCCallInProgress = -32009
	AppRPCRateLimited    = -32010
)

// 端口通道与消息协议的方法名。
const (
	AppMethodInitialize        = "ui/initialize"
	AppNotificationInitialized = "ui/notifications/initialized"
	AppMethodToolsCall         = "tools/call"
	AppMethodToolsList         = "tools/list"
	AppNotificationSizeChanged = "ui/notifications/size-changed"
	AppNotificationHostContext = "ui/notifications/host-context-changed"
	AppMethodOpenLink          = "ui/open-link"
	AppMethodSetViewState      = "ui/set-view-state"
	AppMethodLogMessage        = "notifications/message"
	AppMethodNavigate          = "kite/navigate"
	AppMethodHostOpen          = "kite/host.open"
	AppMethodPort              = "kite/port"
)
