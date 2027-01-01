package wire

import "encoding/json"

// 应用底座契约：界面文件、一次性票、应用调用、私有存储与顶栏偏好。

// TypeAppEvent announces that something an application reads has changed.
// The frame carries no business content; the application reads it again.
const TypeAppEvent Type = "app.event"

// TypeAppsChanged tells the web console that the installed apps changed.
// The payload is an empty object; pages read the app list again.
const TypeAppsChanged Type = "apps.changed"

// CapAppEventsV1 is declared by a web connection that receives app.event.
const CapAppEventsV1 = "app.events.v1"

// AppEvent says which topic changed. Installs names the installs that may know
// about it; ID is empty when the whole topic should be read again.
type AppEvent struct {
	Topic    string   `json:"topic"`              // debug | container | action | decision | fleet
	ID       string   `json:"id,omitempty"`       // the one that changed; empty means read the whole topic
	Installs []string `json:"installs,omitempty"` // installs allowed to know about this change
	Missed   bool     `json:"missed,omitempty"`   // a change was missed; read every topic again
}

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
	// Detail says why a call failed, in the words of whoever refused it.
	Detail *AppCallDetail `json:"detail,omitempty"`
}

// AppCallDetail is plain text, redacted, at most 500 characters.
type AppCallDetail struct {
	Source     string `json:"source"` // plugin | kite
	Message    string `json:"message"`
	Field      string `json:"field,omitempty"`
	Reason     string `json:"reason,omitempty"`
	VendorCode string `json:"vendorCode,omitempty"`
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
	// LinkKeys names the keys of the association table; Links is the one asked for.
	LinkKeys []string  `json:"linkKeys,omitempty"`
	Links    *AppLinks `json:"links,omitempty"`
}

// AppLinks is one key of the association table: the sessions, actions and pull
// requests put there for an application. Roles and covers are opaque text.
type AppLinks struct {
	Sessions []AppLinkedSession `json:"sessions,omitempty"`
	Actions  []AppLinkedAction  `json:"actions,omitempty"`
	Pulls    []AppLinkedPull    `json:"pulls,omitempty"`
}

type AppLinkedSession struct {
	ID     string   `json:"id"`
	Roles  []string `json:"roles,omitempty"`
	Covers []string `json:"covers,omitempty"`
}

type AppLinkedAction struct {
	ID    string              `json:"id"`
	Lanes map[string][]string `json:"lanes,omitempty"`
}

type AppLinkedPull struct {
	Repo   string   `json:"repo"`
	Number int      `json:"number"`
	Covers []string `json:"covers,omitempty"`
}

// AppLinksChange adds to and removes from one key.
type AppLinksChange struct {
	Key    string   `json:"key"`
	Add    AppLinks `json:"add"`
	Remove AppLinks `json:"remove"`
}

// LinkedWork is what an application may know about the work linked under one key.
type LinkedWork struct {
	Counts             LinkedCounts      `json:"counts"`
	UnmatchedByRole    map[string]int    `json:"unmatchedByRole"`
	Attention          []LinkedAttention `json:"attention"`
	AttentionTotal     int               `json:"attentionTotal"`
	AttentionMore      bool              `json:"attentionMore"`
	UnavailableSources []string          `json:"unavailableSources"`
	ObservedAt         string            `json:"observedAt"`
	Sessions           []LinkedSession   `json:"sessions,omitempty"`
	NextAfter          string            `json:"nextAfter,omitempty"`
	Covers             []LinkedCover     `json:"covers,omitempty"`
	Lanes              []LinkedLane      `json:"lanes,omitempty"`
	Pulls              []LinkedPull      `json:"pulls,omitempty"`
}

type LinkedCounts struct {
	Running      int `json:"running"`
	Waiting      int `json:"waiting"`
	Stalled      int `json:"stalled"`
	Offline      int `json:"offline"`
	Inactive     int `json:"inactive"`
	BlockedLanes int `json:"blockedLanes"`
}

type LinkedAttention struct {
	Kind       string `json:"kind"` // decision | waiting | todo
	Title      string `json:"title"`
	At         string `json:"at"`
	DecisionID string `json:"decisionId,omitempty"`
	SessionID  string `json:"sessionId,omitempty"`
	ActionID   string `json:"actionId,omitempty"`
}

type LinkedSession struct {
	SessionID     string          `json:"sessionId"`
	Title         string          `json:"title,omitempty"`
	Agent         string          `json:"agent,omitempty"`
	MachineName   string          `json:"machineName,omitempty"`
	Roles         []string        `json:"roles,omitempty"`
	Covers        []string        `json:"covers,omitempty"`
	Lane          *LinkedLaneInfo `json:"lane,omitempty"`
	State         string          `json:"state"` // unavailable | ended | offline | waiting | running | stalled | idle
	WaitingReason string          `json:"waitingReason,omitempty"`
	Since         string          `json:"since,omitempty"`
	Summary       string          `json:"summary,omitempty"`
}

type LinkedLaneInfo struct {
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
}

type LinkedCover struct {
	Cover        string `json:"cover"`
	Waiting      int    `json:"waiting"`
	Running      int    `json:"running"`
	Stopped      int    `json:"stopped"`
	LanesPlanned int    `json:"lanesPlanned"`
	LanesOther   int    `json:"lanesOther"`
	Pulls        int    `json:"pulls"`
}

type LinkedLane struct {
	ActionID  string `json:"actionId"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status"`
	ReportDoc string `json:"reportDoc,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

type LinkedPull struct {
	Repo   string   `json:"repo"`
	Number int      `json:"number"`
	URL    string   `json:"url,omitempty"`
	Covers []string `json:"covers,omitempty"`
}

// AppConversation is the recent part of a linked session as an application sees it.
type AppConversation struct {
	SessionID string                `json:"sessionId"`
	Items     []AppConversationItem `json:"items"`
	OlderSeq  int64                 `json:"olderSeq,omitempty"`
	LastSeq   int64                 `json:"lastSeq"`
}

type AppConversationItem struct {
	ID      string                  `json:"id"`
	Seq     int64                   `json:"seq"`
	Kind    string                  `json:"kind"`
	Text    string                  `json:"text,omitempty"`
	Tool    string                  `json:"tool,omitempty"`
	Summary *AppConversationSummary `json:"summary,omitempty"`
	State   string                  `json:"state,omitempty"`
	At      int64                   `json:"at,omitempty"`
}

// AppConversationSummary says what a step was about without its command or files.
type AppConversationSummary struct {
	Desc   string `json:"desc,omitempty"`
	Server string `json:"server,omitempty"`
	Tool   string `json:"tool,omitempty"`
}

// AppFileLayer is one folder of a linked action's files: names, sizes and times.
type AppFileLayer struct {
	Folders   []AppFolder `json:"folders"`
	Files     []AppFile   `json:"files"`
	NextAfter string      `json:"nextAfter,omitempty"`
}

type AppFolder struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

type AppFile struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	Version   int    `json:"version"`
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
	AppErrCallUnknown           = "app_call_unknown"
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
	AppMethodBack              = "kite/back"
	AppMethodHostOpen          = "kite/host.open"
	AppMethodPort              = "kite/port"
)
