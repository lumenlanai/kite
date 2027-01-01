package wire

import (
	"encoding/json"
	"time"
)

type PluginSource string // "official" | "builtin" | "third_party" | "custom"
type PluginKind string   // "package" | "custom_tools" | "custom_guide"

type PluginRunOn struct {
	Kind        string `json:"kind"` // "remote" | "cloud" | "machine"
	MachineID   string `json:"machineId,omitempty"`
	MachineName string `json:"machineName,omitempty"`
	// MachineIDs and AllMachines ask a file handler to run on several
	// computers: the named ones, or every one the account owns now and later.
	MachineIDs  []string `json:"machineIds,omitempty"`
	AllMachines bool     `json:"allMachines,omitempty"`
	// Targets reports each of those computers; it is never read on input.
	Targets []PluginRunTarget `json:"targets,omitempty"`
}

// PluginRunTarget is one computer of a file handler.
type PluginRunTarget struct {
	MachineID      string `json:"machineId"`
	MachineName    string `json:"machineName,omitempty"`
	State          string `json:"state"` // waiting|installing|active|disabled|revoked|broken|failed
	Code           string `json:"code,omitempty"`
	PendingVersion string `json:"pendingVersion,omitempty"`
}

type PluginTool struct {
	Name         string    `json:"name"` // 暴露名
	Label        LocalText `json:"label"`
	Risk         string    `json:"risk"` // read|write|cost|delete|unrated
	ConfirmWrite bool      `json:"confirmWrite,omitempty"`
}

type PluginPermissions struct {
	Tools       []PluginTool       `json:"tools"` // 不含 internal
	Credentials *PluginCredentials `json:"credentials,omitempty"`
	Hosts       []string           `json:"hosts"`
	RunOptions  []string           `json:"runOptions"`
	// MultiMachine marks a file handler that may run on several computers.
	MultiMachine bool `json:"multiMachine,omitempty"`
	// ConnectSite and Connect appear only when the plugin connects an account.
	ConnectSite *LocalText            `json:"connectSite,omitempty"`
	Connect     []PluginConnectMethod `json:"connect,omitempty"`
	// App and Reach appear only when an app asks to see something of the user's.
	App   []PluginAppPermission `json:"app,omitempty"`
	Reach []PluginReach         `json:"reach,omitempty"`
}

// PluginAppPermission is one thing an app asks to see or do, and the member's choice.
type PluginAppPermission struct {
	ID     string    `json:"id"`
	Name   LocalText `json:"name"`
	Detail LocalText `json:"detail"`
	State  string    `json:"state"` // pending|allowed|denied
	// FromUpgrade marks what the upgrade allowed so that nothing stopped
	// working; the member's own choice clears it.
	FromUpgrade bool `json:"fromUpgrade,omitempty"`
}

const (
	PluginPermissionPending = "pending"
	PluginPermissionAllowed = "allowed"
	PluginPermissionDenied  = "denied"
)

// PluginReach is one place what an app sees could end up.
type PluginReach struct {
	Kind string `json:"kind"` // host|program|plugin
	// Host is set for kind host, Name for kind plugin.
	Host string     `json:"host,omitempty"`
	Name *LocalText `json:"name,omitempty"`
}

const (
	PluginReachHost    = "host"    // an address on the network
	PluginReachProgram = "program" // a program of the app's own
	PluginReachPlugin  = "plugin"  // another plugin it uses
)

// PluginPermissionAsk says, after an agent's install, where the choices stand.
type PluginPermissionAsk struct {
	Status     string `json:"status"` // needs_user|denied
	DecisionID string `json:"decisionId,omitempty"`
	Message    string `json:"message,omitempty"`
}

type PluginCredentials struct {
	Fields []OpsCredField `json:"fields"`
	Help   LocalText      `json:"help"`
}

type PluginRiskChange struct {
	Tool  string `json:"tool"`
	Field string `json:"field"` // risk|confirmWrite|previewTool|subject|argumentNames|internal|server
	From  string `json:"from"`
	To    string `json:"to"`
}

type PluginDiff struct {
	Added              []PluginTool       `json:"added"`
	Removed            []PluginTool       `json:"removed"`
	Changed            []PluginRiskChange `json:"changed"`
	CredentialsChanged bool               `json:"credentialsChanged"`
	NotifyChanged      bool               `json:"notifyChanged,omitempty"`
	HostsChanged       []string           `json:"hostsChanged"`
	ServersChanged     bool               `json:"serversChanged"`
	Widens             bool               `json:"widens"`
	// ConnectChanged: the account has to be connected again after the upgrade.
	ConnectChanged bool `json:"connectChanged,omitempty"`
	// ForwardsChanged and CreatesChanged name the affected tools.
	ForwardsChanged     []LocalText        `json:"forwardsChanged,omitempty"`
	CreatesChanged      []LocalText        `json:"createsChanged,omitempty"`
	DependenciesAdded   []PluginDependency `json:"dependenciesAdded,omitempty"`
	DependenciesChanged []PluginDependency `json:"dependenciesChanged,omitempty"`
	DependenciesRemoved []LocalText        `json:"dependenciesRemoved,omitempty"`
	// PermissionsAdded and PermissionsRemoved name what an app newly asks to see
	// or no longer does. Neither widens: an upgrade allows nothing by itself.
	PermissionsAdded   []LocalText `json:"permissionsAdded,omitempty"`
	PermissionsRemoved []LocalText `json:"permissionsRemoved,omitempty"`
	// FileHandlersAdded and FileHandlersRemoved say what an app opens or
	// extracts now that it did not before.
	FileHandlersAdded   []PluginFileHandler `json:"fileHandlersAdded,omitempty"`
	FileHandlersRemoved []PluginFileHandler `json:"fileHandlersRemoved,omitempty"`
	// AffectedApps are the asker's apps that would lose a tool to this update.
	AffectedApps []PluginAffectedApp `json:"affectedApps,omitempty"`
}

// PluginDependency is another plugin an app uses, and where it stands.
type PluginDependency struct {
	Plugin     string    `json:"plugin"`
	Name       LocalText `json:"name"`
	MinVersion string    `json:"minVersion"`
	Optional   bool      `json:"optional"`
	// not_in_catalog|missing|untrusted|preparing|outdated|failed|disabled|machine_offline|not_connected|tools_missing|ready
	State        string      `json:"state"`
	InstallID    string      `json:"installId,omitempty"`
	Version      string      `json:"version,omitempty"`
	MachineName  string      `json:"machineName,omitempty"`
	MissingTools []LocalText `json:"missingTools,omitempty"`
	Purpose      LocalText   `json:"purpose"`
}

// PluginRemoved answers an uninstall. KeptPlugins names the plugins the app
// used that stay installed.
type PluginRemoved struct {
	InstallID   string      `json:"installId"`
	Removed     bool        `json:"removed"`
	KeptPlugins []LocalText `json:"keptPlugins,omitempty"`
}

// PluginDependencyRef is a dependency as the directory lists it.
type PluginDependencyRef struct {
	Plugin   string    `json:"plugin"`
	Name     LocalText `json:"name"`
	Optional bool      `json:"optional"`
}

// PluginAffectedApp is an app that loses something with a plugin.
type PluginAffectedApp struct {
	InstallID string      `json:"installId"`
	Name      LocalText   `json:"name"`
	Effect    string      `json:"effect"` // blocked|limited
	LostTools []LocalText `json:"lostTools,omitempty"`
}

// PluginPlanStep is one thing installing an app would have done for it.
type PluginPlanStep struct {
	Plugin   string `json:"plugin"`
	Action   string `json:"action"` // install|upgrade|update_first|enable|connect
	Optional bool   `json:"optional"`
}

// PluginStep is how one plugin of an app install ended.
type PluginStep struct {
	Plugin string `json:"plugin"`
	Status string `json:"status"` // done|skipped|failed|pending
	Code   string `json:"code,omitempty"`
}

type PluginCard struct {
	ID       string    `json:"id"`
	Position string    `json:"position"` // plugin_detail | ops_connection
	Kind     string    `json:"kind"`     // status | metric | list | actions
	Title    LocalText `json:"title"`
}

type PluginView struct {
	InstallID        string       `json:"installId"` // package: ad_…；custom_tools: mcp_…；custom_guide: skill_…
	Kind             PluginKind   `json:"kind"`
	Name             string       `json:"name"`
	IconSHA256       string       `json:"iconSha256,omitempty"`
	ToolPrefix       string       `json:"toolPrefix,omitempty"` // 仅 package
	DisplayName      LocalText    `json:"displayName"`
	Description      LocalText    `json:"description"`
	Category         string       `json:"category"`          // custom_* 固定为 "custom"
	Version          string       `json:"version,omitempty"` // 仅 package
	Source           PluginSource `json:"source"`
	Publisher        string       `json:"publisher,omitempty"`
	Scope            MCPSource    `json:"scope"`
	State            string       `json:"state"`
	Code             string       `json:"code,omitempty"`
	RunOn            PluginRunOn  `json:"runOn"`                   // custom_tools: kind="remote"，有访问来源电脑时带 machineId
	FromMachineID    string       `json:"fromMachineId,omitempty"` // installed from a folder on this computer, the only one that has its files
	ServiceID        string       `json:"serviceId,omitempty"`
	SkillID          string       `json:"skillId,omitempty"` // custom_guide
	CredentialState  string       `json:"credentialState"`
	CredentialLabel  *LocalText   `json:"credentialLabel,omitempty"`
	Policy           *OpsPolicy   `json:"policy,omitempty"`
	AvailableVersion string       `json:"availableVersion,omitempty"`
	AvailableDiff    *PluginDiff  `json:"availableDiff,omitempty"`
	// AvailablePreviewHash confirms the update a check just found;
	// only the check's own reply carries it.
	AvailablePreviewHash string            `json:"availablePreviewHash,omitempty"`
	Upgrading            bool              `json:"upgrading,omitempty"` // an update is being prepared
	MissingTools         []string          `json:"missingTools,omitempty"`
	Permissions          PluginPermissions `json:"permissions"` // custom_tools: 工具与生效档位来自工具行；custom_guide: 空
	Cards                []PluginCard      `json:"cards"`
	LastUse              *PluginLastUse    `json:"lastUse,omitempty"`
	Custom               *PluginCustom     `json:"custom,omitempty"`
	Editable             bool              `json:"editable"`
	Retryable            bool              `json:"retryable,omitempty"`   // failed / broken with a recoverable code
	AutoRetryAt          string            `json:"autoRetryAt,omitempty"` // RFC 3339; next automatic retry, omitted while waiting for the computer
	App                  *PluginApp        `json:"app,omitempty"`
	CreatedAtMS          int64             `json:"createdAtMs,omitempty"`
	Notify               *PluginNotify     `json:"notify,omitempty"`
	Connection           *PluginConnection `json:"connection,omitempty"`
	// Dependencies and AppState appear on apps, UsedBy on plugins apps use.
	Dependencies []PluginDependency  `json:"dependencies,omitempty"`
	AppState     string              `json:"appState,omitempty"` // ready|limited|blocked
	UsedBy       []PluginAffectedApp `json:"usedBy,omitempty"`
}

// PluginListItem is one installed plugin in an agent's list: PluginView's basic
// facts and state, with the number of tools in place of the table.
type PluginListItem struct {
	InstallID        string            `json:"installId"`
	Kind             PluginKind        `json:"kind"`
	Name             string            `json:"name"`
	DisplayName      LocalText         `json:"displayName"`
	Description      LocalText         `json:"description"`
	Category         string            `json:"category"`
	Version          string            `json:"version,omitempty"`
	Source           PluginSource      `json:"source"`
	Scope            MCPSource         `json:"scope"`
	State            string            `json:"state"`
	Code             string            `json:"code,omitempty"`
	RunOn            PluginRunOn       `json:"runOn"`
	ServiceID        string            `json:"serviceId,omitempty"`
	SkillID          string            `json:"skillId,omitempty"`
	CredentialState  string            `json:"credentialState"`
	Connection       *PluginConnection `json:"connection,omitempty"`
	AvailableVersion string            `json:"availableVersion,omitempty"`
	AppState         string            `json:"appState,omitempty"`
	App              *PluginApp        `json:"app,omitempty"`
	ToolCount        int               `json:"toolCount"`
	Editable         bool              `json:"editable"`
}

type PluginApp struct {
	Views        []PluginAppView `json:"views"`
	Entry        string          `json:"entry"`
	NavDefault   string          `json:"navDefault"`             // shown | hidden
	Uses         []string        `json:"uses"`                   // 展开前的选择器，原样
	Opens        string          `json:"opens"`                  // "/apps/<name>"，网页直接用
	CanOpen      []string        `json:"canOpen,omitempty"`      // 清单 app.opens：这个应用能打开的其它应用
	NeedsMachine string          `json:"needsMachine,omitempty"` // 本机来源：运行所在电脑的名字
	// Layout and Placement come from manifest app.layout / app.placement (1.6).
	Layout    string   `json:"layout,omitempty"`    // standard | workspace
	Placement []string `json:"placement,omitempty"` // ["actions"]
	// FileHandlers are the file types the app's views open.
	FileHandlers []PluginFileHandler `json:"fileHandlers,omitempty"`
	// SelectedExtensions are the file types the member chose this app for.
	SelectedExtensions []string `json:"selectedExtensions,omitempty"`
}

// PluginFileHandler names the view that opens files with these extensions.
type PluginFileHandler struct {
	View        string   `json:"view"`
	Extensions  []string `json:"extensions"`
	MaxBytes    int64    `json:"maxBytes"`
	ExtractTool string   `json:"extractTool,omitempty"` // 清单里的局部名
}

// PluginNotify says a plugin can deliver notifications; tool names are the
// manifest's own.
type PluginNotify struct {
	SendTool string   `json:"sendTool"`
	TestTool string   `json:"testTool"`
	Events   []string `json:"events"` // authz_pending|delegation_done|delegation_failed|machine_offline
}

// NotifyChannelView is one installed plugin that can deliver notifications,
// and the member's subscription to it.
type NotifyChannelView struct {
	InstallID              string     `json:"installId"`
	PluginName             string     `json:"pluginName"`
	Title                  LocalText  `json:"title"`
	IconURL                string     `json:"iconUrl,omitempty"`
	PluginState            string     `json:"pluginState"`
	Connected              bool       `json:"connected"`
	ConnectionLabel        *LocalText `json:"connectionLabel,omitempty"`
	SupportedEvents        []string   `json:"supportedEvents"`
	Enabled                bool       `json:"enabled"`
	Events                 []string   `json:"events"`
	LastDeliveredAt        string     `json:"lastDeliveredAt,omitempty"` // RFC 3339
	LastErrorCode          string     `json:"lastErrorCode,omitempty"`
	LastErrorAt            string     `json:"lastErrorAt,omitempty"` // RFC 3339
	SkippedTotal           int64      `json:"skippedTotal,omitempty"`
	LastSkippedAt          string     `json:"lastSkippedAt,omitempty"` // RFC 3339
	PendingMigration       bool       `json:"pendingMigration,omitempty"`
	PendingMigrationReason string     `json:"pendingMigrationReason,omitempty"`
}

// NotifyChannelList answers GET /v1/notify/channels.
type NotifyChannelList struct {
	Channels []NotifyChannelView `json:"channels"`
	// SkippedDuplicates counts the older channels that were not carried over.
	SkippedDuplicates int  `json:"skippedDuplicates"`
	CatalogHasNotify  bool `json:"catalogHasNotify"`
}

type PluginAppView struct {
	Name  string    `json:"name"`
	Title LocalText `json:"title"`
}

type PluginLastUse struct {
	At         string    `json:"at"`
	Tool       LocalText `json:"tool"`
	CountToday int       `json:"countToday"`
}

type PluginCustom struct {
	EndpointHost string          `json:"endpointHost,omitempty"`
	AuthKind     string          `json:"authKind,omitempty"` // none|token|oauth
	Egress       *OpsEgress      `json:"egress,omitempty"`
	Audience     PluginAudience  `json:"audience"`
	When         string          `json:"when,omitempty"`
	Body         string          `json:"body,omitempty"`
	ToolRefs     []PluginToolRef `json:"toolRefs,omitempty"`
}

type PluginAudience struct {
	Scope   string `json:"scope"` // user|team
	Name    string `json:"name,omitempty"`
	Members int    `json:"members,omitempty"`
}

type PluginToolRef struct {
	Plugin LocalText `json:"plugin"`
	Tool   LocalText `json:"tool"`
	Name   string    `json:"name"`
	Ref    string    `json:"ref"`
}

type PluginListing struct {
	Name        string       `json:"name"`
	IconSHA256  string       `json:"iconSha256,omitempty"`
	DisplayName LocalText    `json:"displayName"`
	Description LocalText    `json:"description"`
	Category    string       `json:"category"`
	Version     string       `json:"version"`
	Source      PluginSource `json:"source"`
	InstallID   string       `json:"installId,omitempty"`
	App         bool         `json:"app,omitempty"`
	// Connects says whether an account has to be connected; nil when unknown.
	Connects *bool `json:"connects,omitempty"`
	// FileExtensions and NotifyEvents say what the plugin can open and report.
	FileExtensions []string `json:"fileExtensions,omitempty"`
	NotifyEvents   []string `json:"notifyEvents,omitempty"`

	Dependencies []PluginDependencyRef `json:"dependencies,omitempty"`
}

type PluginInstallPreview struct {
	InspectID   string            `json:"inspectId"`
	Listing     PluginListing     `json:"listing"`
	Permissions PluginPermissions `json:"permissions"`
	Signed      bool              `json:"signed"`
	SHA256      string            `json:"sha256"`
	PreviewHash string            `json:"previewHash"`
	// PlanHash covers what installing would do to dependencies; empty without any.
	PlanHash string `json:"planHash,omitempty"`

	Dependencies []PluginDependency `json:"dependencies,omitempty"`
	Plan         []PluginPlanStep   `json:"plan,omitempty"`
	// AffectedApps are apps that would lose a tool to the updates in the plan.
	AffectedApps []PluginAffectedApp `json:"affectedApps,omitempty"`
}

type PluginCardData struct {
	ID     string          `json:"id"`
	Status string          `json:"status"` // ok|empty|unreachable|permission_denied|unsupported
	Data   json.RawMessage `json:"data,omitempty"`
	At     time.Time       `json:"at"`
}

type PluginInstallResult struct {
	Status      string      `json:"status"` // installed|needs_confirmation|already_installed|upgraded|incomplete
	Plugin      *PluginView `json:"plugin,omitempty"`
	CallID      string      `json:"callId,omitempty"`
	DecisionIDs []string    `json:"decisionIds,omitempty"`
	Preview     *OpsPreview `json:"preview,omitempty"`
	ConnectCard string      `json:"connectCard,omitempty"`
	// Permissions is set when the app's permissions still need the user.
	Permissions *PluginPermissionAsk `json:"permissions,omitempty"`

	// IdempotencyKey comes back with needs_confirmation; retrying with it
	// reuses the same pending install and service id.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`

	// Steps say how each plugin of an app install ended.
	Steps []PluginStep `json:"steps,omitempty"`
	// Dependencies and Plan come with needs_confirmation for an app.
	Dependencies []PluginDependency `json:"dependencies,omitempty"`
	Plan         []PluginPlanStep   `json:"plan,omitempty"`
	// AffectedApps come with a change to a plugin apps use.
	AffectedApps []PluginAffectedApp `json:"affectedApps,omitempty"`
}

type PluginCatalogPage struct {
	Items      []PluginListing `json:"items"`
	NextCursor string          `json:"nextCursor,omitempty"`
	// Unconfigured: this server has no plugin directory address, so there is
	// nothing to list.
	Unconfigured bool `json:"unconfigured,omitempty"`
}

const (
	CapAddonHost  = "addon.host.v1"
	CapAddonLocal = "addon.local.v1"
	CapAddonApp   = "addon.app.v1"
	// CapAddonFetch: the host sends a plugin's requests with the account token
	// itself, so the plugin never sees it.
	CapAddonFetch = "addon.fetch.v1"
	// CapAddonFile: the host can hand a plugin a file to read.
	CapAddonFile = "addon.file.v1"
)

// The cloud runner declares the same ability on its /healthz reply.
const (
	AddonRunnerCapsHeader = "X-Kite-Runner-Caps"
	AddonRunnerCapFetch   = "fetch.v1"
	AddonRunnerCapFile    = "file.v1"
)

const (
	TypeAddonPrepare   Type = "addon.prepare"
	TypeAddonReady     Type = "addon.ready"
	TypeAddonFailed    Type = "addon.failed"
	TypeAddonInvoke    Type = "addon.invoke"
	TypeAddonResult    Type = "addon.result"
	TypeAddonStop      Type = "addon.stop"
	TypeAddonPack      Type = "addon.pack"
	TypeAddonPacked    Type = "addon.packed"
	TypeAddonViewGet   Type = "addon.view.get"
	TypeAddonView      Type = "addon.view"
	TypeAddonLocalKeep Type = "addon.local.keep"

	TypeAddonInventory Type = "addon.inventory"
)

type AddonHostHello struct {
	Platform    string `json:"platform"`
	RecipientPK string `json:"recipientPk"`
}

type AddonArtifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

type AddonPrepare struct {
	InstallID      string        `json:"installId"`
	PrepareID      string        `json:"prepareId"`
	Name           string        `json:"name"`
	Version        string        `json:"version"`
	ManifestSHA256 string        `json:"manifestSha256"`
	Artifact       AddonArtifact `json:"artifact"`
	Signed         bool          `json:"signed"`
}

type AddonReady struct {
	InstallID     string                     `json:"installId"`
	PrepareID     string                     `json:"prepareId"`
	Version       string                     `json:"version"`
	PackageSha256 string                     `json:"packageSha256,omitempty"`
	Tools         map[string]json.RawMessage `json:"tools"`
}

type AddonFailed struct {
	InstallID     string `json:"installId"`
	PrepareID     string `json:"prepareId"`
	Version       string `json:"version"`
	PackageSha256 string `json:"packageSha256,omitempty"`
	Code          string `json:"code"`
	RetryAfterSec int    `json:"retryAfterSec,omitempty"`
}

type AddonSealedCredentials struct {
	Suite string `json:"suite"`
	Enc   string `json:"enc"`
	Ct    string `json:"ct"`
}

type AddonInvoke struct {
	ReqID             string                  `json:"reqId"`
	InstallID         string                  `json:"installId"`
	Version           string                  `json:"version"`
	PackageSha256     string                  `json:"packageSha256,omitempty"`
	Server            string                  `json:"server"`
	Tool              string                  `json:"tool"`
	Arguments         json.RawMessage         `json:"arguments"`
	Meta              json.RawMessage         `json:"meta"`
	SealedCredentials *AddonSealedCredentials `json:"sealedCredentials,omitempty"`
	// Fetch carries a token for the host to use. SealedCredentials is empty
	// whenever it is set.
	Fetch *AddonFetch `json:"fetch,omitempty"`
	// File is the one file this call may read.
	File      *AddonFile `json:"file,omitempty"`
	TimeoutMs int        `json:"timeoutMs"`
	// BudgetMs is how long after receipt the host may still start the call
	// and answer before the relay settles it (1..60000, relative).
	BudgetMs int `json:"budgetMs"`
}

type AddonResult struct {
	ReqID         string          `json:"reqId"`
	Result        json.RawMessage `json:"result,omitempty"`
	Code          string          `json:"code,omitempty"`
	RetryAfterSec int             `json:"retryAfterSec,omitempty"` // with plugin_unavailable: seconds until a retry can succeed
	// CredentialRejected: the service answered 401 to a request the host sent.
	CredentialRejected bool `json:"credentialRejected,omitempty"`
	// FileSize is the staged input file's size when the call carried one.
	FileSize int64 `json:"fileSize,omitempty"`
}

type AddonStop struct {
	InstallID     string `json:"installId"`
	Version       string `json:"version,omitempty"`
	PackageSha256 string `json:"packageSha256,omitempty"`
	Remove        bool   `json:"remove"`
}

// AddonHeld is one package a host has prepared in memory.
type AddonHeld struct {
	InstallID     string `json:"installId"`
	Version       string `json:"version"`
	PackageSha256 string `json:"packageSha256,omitempty"`
}

// AddonInventory is what a host reports after it (re)connects: prepared
// packages and the install ids that own a data directory. Each list is capped
// at 1024 entries.
type AddonInventory struct {
	Held []AddonHeld `json:"held"`
	Data []string    `json:"data"`
}

type AddonPack struct {
	ReqID string `json:"reqId"`
	Path  string `json:"path"`
}

type AddonPacked struct {
	ReqID      string            `json:"reqId"`
	Code       string            `json:"code,omitempty"`
	Sha256     string            `json:"sha256,omitempty"`
	Size       int64             `json:"size,omitempty"`
	PluginJSON string            `json:"pluginJson,omitempty"`
	MCPJSON    string            `json:"mcpJson,omitempty"`
	Skill      string            `json:"skill,omitempty"`
	Icons      map[string]string `json:"icons,omitempty"`
	Views      []AddonPackedView `json:"views,omitempty"`
}

type AddonViewGet struct {
	ReqID     string `json:"reqId"`
	PkgSha256 string `json:"pkgSha256"`
	File      string `json:"file"`
	Sha256    string `json:"sha256"`
}

type AddonView struct {
	ReqID   string `json:"reqId"`
	Ok      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	BodyB64 string `json:"bodyB64,omitempty"`
}

type AddonLocalKeep struct {
	Packages []string `json:"packages"`
}

// AddonFetchSealInfo is the HPKE purpose of AddonFetch.Sealed, whose plaintext
// is the token itself. The additional data matches delivered credentials.
const AddonFetchSealInfo = "kite-addon-fetch/v1"

// AddonFetch names where a host may send the token and how. Sealed uses its own
// HPKE purpose, so it cannot be opened as delivered credentials.
type AddonFetch struct {
	Hosts  []string               `json:"hosts"`
	Header string                 `json:"header"`
	Prefix string                 `json:"prefix"`
	Sealed AddonSealedCredentials `json:"sealed"`
}

// AddonFile says where a host gets the file of a call: a short-lived download
// address, or a file already staged on the host.
type AddonFile struct {
	GetURL       string `json:"getUrl,omitempty"`
	StagedFileID string `json:"stagedFileId,omitempty"`
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	MaxBytes     int64  `json:"maxBytes"`
	SHA256       string `json:"sha256"`
	Token        string `json:"token,omitempty"`
	// Local staging for same-machine extraction: the daemon validates the
	// workspace and works from its own copy without a network hop.
	Root            string           `json:"root,omitempty"`
	RelPath         string           `json:"relPath,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// AddonFileMetaKey is the _meta key under which the host names the staged input file.
const AddonFileMetaKey = "com.lumenlan.kite/file"

// PluginConnectMethod is one way to connect an account. Recipients say who
// receives the token or key: kind is kite_signs, kite_signs_third_party,
// plugin_per_call or service.
type PluginConnectMethod struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"` // oauth | secret
	Label       LocalText         `json:"label"`
	Help        *LocalText        `json:"help,omitempty"`
	Guide       *ConnectGuide     `json:"guide,omitempty"`
	Scopes      []PluginScope     `json:"scopes,omitempty"`
	Recipients  []PluginRecipient `json:"recipients"`
	Fields      []OpsCredField    `json:"fields,omitempty"`
	VaultType   string            `json:"vaultType,omitempty"` // site id + "/" + credential type; secret only
	Checked     bool              `json:"checked,omitempty"`   // secret: tried before it is saved
	App         *PluginConnectApp `json:"app,omitempty"`
	Unavailable string            `json:"unavailable,omitempty"` // connect_method_unavailable | connect_host_update_required
}

type PluginScope struct {
	Label LocalText `json:"label"`
}

type PluginRecipient struct {
	Kind  string   `json:"kind"`
	Hosts []string `json:"hosts"`
}

type ConnectGuide struct {
	Ways []GuideWay `json:"ways"`
}

type GuideWay struct {
	Title LocalText   `json:"title"`
	Steps []GuideStep `json:"steps"`
}

type GuideStep struct {
	Text LocalText  `json:"text"`
	Link *GuideLink `json:"link,omitempty"`
	Code *LocalText `json:"code,omitempty"`
}

type GuideLink struct {
	Label LocalText `json:"label"`
	URL   string    `json:"url"`
}

// PluginConnectApp is the app registration an authorization method needs.
// Everything below CanManage is sent only to those who can manage it.
type PluginConnectApp struct {
	Ready       bool        `json:"ready"`
	CanManage   bool        `json:"canManage"`
	RedirectURI string      `json:"redirectUri,omitempty"`
	ConsoleURL  string      `json:"consoleUrl,omitempty"`
	Steps       []LocalText `json:"steps,omitempty"`
	ClientID    string      `json:"clientId,omitempty"`
	InstallPage *LocalText  `json:"installPage,omitempty"`
}

type PluginConnection struct {
	Status      string      `json:"status"` // not_connected | authorizing | connected | expiring | expired | revoked
	MethodID    string      `json:"methodId,omitempty"`
	FlowID      string      `json:"flowId,omitempty"` // only while authorizing; sent back to cancel
	Account     string      `json:"account,omitempty"`
	VaultItem   *VaultRef   `json:"vaultItem,omitempty"`
	ConnectedAt string      `json:"connectedAt,omitempty"`
	ExpiresAt   string      `json:"expiresAt,omitempty"`
	LastOutcome string      `json:"lastOutcome,omitempty"` // canceled | failed | timeout | scope_short | rejected | renew_unknown
	InstallPage *PluginLink `json:"installPage,omitempty"`
}

type PluginLink struct {
	Label LocalText `json:"label"`
	URL   string    `json:"url"`
}

// FileHandlerPreference is the installation a member chose for one extension.
type FileHandlerPreference struct {
	Extension string `json:"extension"`
	InstallID string `json:"installId"`
}
