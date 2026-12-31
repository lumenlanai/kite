package ext

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	mcptools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// Host 是核心交给插件的服务面：插件在 RelayPlugin.Start 里拿到它。每个服务接口只放插件今天
// 真正读到的方法，签名取核心现有函数的原样（方法名导出），新增方法只加不改。
type Host interface {
	Identity() IdentityHost
	Runtime() Runtime
	Store() Store
	Audit() Audit
	Sessions() Sessions
	Machines() Machines
	Web() Web
	Notify() Notify
	Decisions() Decisions
	Jobs() Jobs
	Blobs() Blobs
	Agents() Agents
	Actions() Actions
	DispatchPolicy() DispatchPolicyHost
	Metrics() prometheus.Registerer
	Containers() Containers
	Memory() Memory
	Journey() Journey
	DB() DB
	Tools() ToolHost
	HostedTerminals() HostedTerminalHost
	MCP() MCPHost
}

// Runtime 是进程级运行时事实。
type Runtime interface {
	FlushTimestampsCA1(ctx context.Context, db *sql.DB, prefix, idColumn, valueColumn string, values map[Ca1OwnerID]int64) error
	Version() string
	InstallWritebackWorker(func(context.Context) int)
	InstallToolPresentation(skill func(mcptools.ProductSkill) mcptools.ProductSkill, schema func(mcptools.Tool) mcptools.Tool)
	InstallTextOverlay(o mcptools.TextOverlay)
	InstallDaemonEnrollment(environment map[string]string, codeEnabled func() bool)
	MailFetchStaleAfter() time.Duration
	SetFeatureMetadata(machineTokenSweep time.Duration, mediaQuotes bool, filing *PlatformModelFiling)
	RegisterSecretFrames(func(string, wire.Frame))
	EnableSecretDelivery()
	RegisterLifecycleStart(phase string, prepare func(context.Context, func(string, LifecycleHandler)))
	RegisterAppRunCall(AppRunCall) bool
	CancelAppRunCall(runID string)
	NoteAppRunProgress(runID, phase string, at time.Time)
	PublicWebSettings() PublicWebSettings
	StorageListenerSettings() StorageInternalConfig
	DeploymentSettings() DeploymentSettings
	InstallTeamRuntime(readiness func(context.Context, string, string, string) (string, bool), skill func(mcptools.ProductSkill) mcptools.ProductSkill)
	OwnsHeadlessCall(id, owner, kind string) bool
	RunIdempotentCommand(ctx context.Context, owner, name, key, text string, run func() (any, error)) (any, error)
	TunnelEnabled() bool
	BindAppRunStore(AppRunDetailsReader, func(context.Context, string, string) bool) AppRunStore
	PurposeBindingCA2() Ca2PurposeBinding
	AttentionSessionLabel(Session) string
	EnsureShellCloseAudit(ShellCloseAuditIntent) error
	OnTrafficSample() func([]TrafficUsageRow)
	ParseCursorPageQuery(c *gin.Context, defLimit, maxLimit int, cursorParam ...string) (limit int, after *CursorPos, ok bool)
	WritebackWorker() func(context.Context) int
	SsotSync() WritebackRepository
	ConfigKeys(plugin string) []string
	LoadConfig(edition Edition) (*CoreEnv, error)
	Has(set map[string]struct{}, agent string) bool
	KeyAccount(a AgentKeyAnswer) wire.AgentKeyAccount
	RelayEdition() Edition
	SanitizeReasonCode(code string) string
	TeamPolicy() TeamPolicy
	ValidMachineID(s string) bool
	InstallReporters(Reporters)
	PushNew(accountID string, notice *wire.NotificationRecord)
	WithTrafficStageLock(fn func())
	ObserveActiveAccount(owner string)
	ObserveCacheRequest(entity, result string)
	NoticeRules() []NoticeRule
	AmendToolContract() func(mcptools.Tool) mcptools.Tool
	ExtraSkill() func(mcptools.ProductSkill) mcptools.ProductSkill
	FirstActivityAt() func(context.Context, string) time.Time
	FirstEnrollHook() func(context.Context, string)
	FirstParty() FirstPartyTickets
	FlushAudit() func(context.Context) bool
	MediaQuotesConfigured() bool
	Plugins() []RelayPlugin
	ReadinessKeyGapSource() func(ctx context.Context, owner, machine, agent string) (code string, handled bool)
	AllowHTTP(c *gin.Context, op, actor, machine string) bool
	BroadcastFleet()
	DenyCrossTenant(actor, machineID, sessionID, op string)
	DenyDemo(op string) gin.HandlerFunc
	ForgetSessionTurnGenerations(sessionID string)
	HasTeamPolicy() bool
	IsDemoActor(actor string) bool
	KickSA(name string)
	LockMachineLifecycle(machineID string) func()
	LockSessionLifecycle(sessionID string) func()
	OnAccessPendingCreated(owner, id string)
	PublishAgentKeyState(owner string)
	SelectTermMenuAs(actor string, cmd wire.TermMenuSelect) string
	StartSAJobs(ctx context.Context, names ...string)
	WriteAuthorizationCA1(ctx context.Context, owner string, fn func(context.Context) error) error
	Logger() *zap.Logger
	// Background 是不挂在任何一次请求上的后台推进根 ctx。
	Background() context.Context
	// Env 是核心已规范化、插件也要读的少量配置，值拷贝。
	Env() CoreEnv
}

// Ca2PurposeBinding preserves the scope of owner-purpose invalidation across a write.
type Ca2PurposeBinding interface {
	WritePurposeCA2(ctx context.Context, owner string, fn func(context.Context) error) error
}

// CoreEnv 是核心规范化过的配置事实。S6 起字段只增不减。
type CoreEnv struct {
	GroupHumans            GroupHumanPort
	Edition                string
	Prod                   bool
	WebAppBaseURL          string
	InstallBaseURL         string
	DaemonVersion          string
	DaemonReleaseBase      string
	ASR                    ASRConfig
	OSSArchive             OSSArchiveConfig
	IdentityConfig         IdentityConfiguration
	ConnectApps            ConnectionRegistry
	DatabaseConfigured     bool
	EncryptionConfigured   bool
	RetentionSweepInterval time.Duration
}

func (env CoreEnv) IdentityConfiguration() IdentityConfiguration { return env.IdentityConfig }

func (env CoreEnv) SecretServiceConfig() SecretServiceConfig {
	if source, ok := env.IdentityConfig.(SecretServiceConfigSource); ok {
		return source.SecretServiceConfig()
	}
	return SecretServiceConfig{}
}

// Store 是核心存储的读侧辅助。
type Store interface {
	// ReadOnceAny 在同一请求内对同一张表的读只做一次（接口方法不能带类型参数，泛型走 ReadOnce）。
	ReadOnceAny(ctx context.Context, table string, load func(context.Context) (any, error)) (any, error)
}

// ReadOnce 是 Store.ReadOnceAny 的泛型薄包装。
func ReadOnce[T any](s Store, ctx context.Context, table string, load func(context.Context) (T, error)) (T, error) {
	v, err := s.ReadOnceAny(ctx, table, func(ctx context.Context) (any, error) { return load(ctx) })
	if err != nil {
		var zero T
		return zero, err
	}
	out, _ := v.(T)
	return out, nil
}

// Audit 是审计落库。
type Audit interface {
	Alerter() AuditAlerter
	LogChecked(AuditEntry) error
	ScanAuditRow(row RowScanner) (AuditEntry, error)
	AuditFrom(c *gin.Context) (ip, ua string)
	AuditReadError(c *gin.Context, err error)
	WithTransaction(ctx context.Context, entry AuditEntry, mutate func(*sql.Tx) error) error
	AuditContext() gin.HandlerFunc
	LogAudit(c *gin.Context, e AuditEntry)
	QueryChecked(AuditQuery) ([]AuditEntry, error)
	QueryContext(context.Context, AuditQuery) ([]AuditEntry, error)
	Log(e AuditEntry)
	// LogRequest 从请求上下文补来源地址、客户端标识与默认结果后落审计。
	LogRequest(c *gin.Context, e AuditEntry)
}

// RowScanner is the scan operation shared by SQL rows and row iterators.
type RowScanner = interface {
	Scan(dest ...any) error
}

// ErrPermissionAlreadySet：要换到的档位就是对话现在的档位。
var ErrPermissionAlreadySet = errors.New("permission_already_set")

// Sessions 是会话侧服务。
type Sessions interface {
	SessionReader
	// SwitchPermission 受理一次换模式即返回：nil 表示槽位已占、停止指令已送到 daemon 连接，
	// 不表示已切换成功。结论由 relay 在后台得出，经 session.permission_switch 帧与对话状态体现；
	// 同步返回的错误只有受理前的拒绝：session_not_found / machine_offline / resume_unsupported /
	// mode_not_receivable / switch_in_progress，以及 ErrPermissionAlreadySet：对话已在目标档位、
	// 又没有换档在进行时回它，什么都没做。
	SwitchPermission(ctx context.Context, owner, sessionID string, mode wire.PermissionMode) error
	// CardPermissionSwitch 查某张卡提的那次换档；对话里的记录已被后来的换档盖掉时回 false。
	CardPermissionSwitch(sessionID, cardID string) (CardSwitch, bool)
	DecisionKinds() []string
	MachineOf(sessionID string) (string, bool)
	DoneDurable(sessionID, code string, resumable bool) (transitioned, refined bool, err error)
	DeleteDurable(sessionID string) (bool, error)
	SessionRuns() SessionRunRepo
	SessionDisplayTitle(SessionTitleInput) string
	SessionPendingIndexFor(owner string) SessionPendingIndex
	SessionToolViewOf(sessionID string, pending SessionPendingIndex) (SessionToolView, bool)
	FinalizeAndConvergeEndedSessionLocked(ctx context.Context, sessionID, code, message string, notice FinalizationNotice) error
	DeleteSessionWaitsTx(ctx context.Context, tx *sql.Tx, sid string) error
	PurgeTerminalInboxMachine(ctx context.Context, tx *sql.Tx, machine string) error
	RecordKeyOf(row SessionArchive) string
	RecordObjectKeys(ctx context.Context, row SessionArchive) ([]string, error)
	SessionCommandSessionID(owner, key string) string
	TruncateTerminalInboxLog(value string) string
	WarnNonNumericLimit(log *zap.Logger, key string)
	WebIdentityOf(c *gin.Context) (Principal, bool)
	CurrentSessionMenu(sessionID string) (wire.TermMenu, bool)
	PublishCurrentPhase(sessionID string) error
	ResolveSessionPermission(actor string, f wire.Frame) (bool, error)
	ResolveSessionReview(actor string, f wire.Frame, via string) bool
	SessionKeyOf(c *gin.Context) string
	SessionLedBy(sessionID, caller string) bool
	SessionLocaleResolver(owner string) string
	// VisibleTo checks whether the session's machine is visible to the actor.
	VisibleTo(actor, sessionID string) bool
	AccessibleTo(actor, sessionID string) bool
	RunningCount(actor string) (int, error)
	// LockLifecycle 按固定顺序锁住一组会话的生命周期，返回解锁函数。
	LockLifecycle(sessionIDs ...string) (unlock func())
}

// Machines 是机器侧服务。
type Machines interface {
	EnsureRestartReceiptAudit(ctx context.Context, row *RestartReceipt) error
	RemoveOfflineMachine(ctx context.Context, request MachineRemovalRequest) (MachineRemovalOutcome, error)
	Daemons() map[string]WebConn
	ChangedCA1Presence(a, b Ca1Presence) bool
	IsRestartTool(name string) bool
	PurposeCtx() (context.Context, context.CancelFunc)
	ProjectCloudServer(previous, current, serverID string)
	MachineTokenSweepInterval() time.Duration
	ActiveOwnedMachineIDsChecked(actor string) (map[string]struct{}, error)
	DenyMachinePurpose(actor, machineID string) (code, message string)
	MachineIDsOwnedByChecked(actor string) (set map[string]struct{}, ok bool, err error)
	MachineLabel(machineID string) string
	OwnedMachineName(owner, machineID string) string
	MachineNameOnly(machineID string) string
	MachineOwnerExempt(actor, machineID string) bool
	SendHeadlessFrame(owner, machineID string, frame wire.Frame) error
	LockIdentity() (unlock func())
	Owner(machineID string) (owner string, ok bool, err error)
	Owns(actor, machineID string) bool
	OwnsStrict(actor, machineID string) (bool, error)
	VisibleTo(actor, machineID string) (bool, error)
	OwnedIDs(actor string) (map[string]struct{}, error)
	ActiveOwnedIDs(actor string) (map[string]struct{}, error)
	// Send 把一帧发给机器上的 daemon；对方不在线时返回 false。
	Send(machineID string, f wire.Frame) bool
	// DisconnectDaemon 主动关闭某机器当前的 daemon 连接，只断连接、不吊销凭据。
	// 内部会获取 identityMu；调用方不得在持有 LockIdentity() 时调用（会死锁）。
	DisconnectDaemon(machineID string) bool
	Online(machineID string) bool
	BroadcastFleet()
	LockLifecycle(machineIDs ...string) (unlock func())
}

// Web 是网页连接与网页请求侧服务。
type AgentDeviceFlowProvider interface {
	MountAgentDeviceFlow(Host, *gin.RouterGroup, *gin.RouterGroup)
}

type Web interface {
	DaemonSupportsSecretDelivery(machine string) bool
	DaemonSupportsSecretEligible(machine string) bool
	DaemonSupportsSessionResumeMode(machine string) bool
	SendToDaemon(machine string, frame wire.Frame) bool
	FleetReader
	AttachClock() time.Time
	NewAttachID() string
	PruneExpiredAttachments() []AttachSession
	SettleAttachDelegation(owner, origin, target string)
	OpenAttach(session AttachSession) AttachSession
	GetAttach(attachID string) (AttachSession, bool)
	BindAttachMirror(attachID, sessionID string) (AttachSession, bool)
	SetAttachInputOwner(attachID, owner string) (AttachSession, bool)
	TakeAttachRequest(id, status string, once bool) (AttachRequestPending, bool)
	CloseAttach(attachID string) (AttachSession, bool)
	TeardownAttach(AttachSession, string) string
	ListVisibleAttachments(actor string) []AttachSession
	ListOwnedAttachments(owner string) []AttachSession
	AttachRequestStatus(owner, id string) (AttachRequestLifecycle, bool)
	AddRequest(AttachRequestPending) (AttachRequestPending, bool)
	ListRequests(owner string) []AttachRequestPending
	AttachReqSummary(AttachRequestPending) string
	AttachReqToWire(AttachRequestPending) wire.AttachPendingReq
	SendToDaemonCheckedGen(machineID string, frame wire.Frame, generation uint64) (uint64, error)
	SetCloudServerProjection(machineID, serverID, clearIf string) bool
	SetContainerMachineState(machineID, containerID, name, power, channel string) bool
	Remove(id string) bool
	Disconnect(id string)
	BroadcastFiltered(wire.Frame, func(WebConn) bool)
	SnapshotWebs() []WebConn
	Webs() map[WebConn]struct{}
	BearerToken(r *http.Request) string
	BindTeamJSON(c *gin.Context, dst any) bool
	ReclaimAttach(att AttachSession, killMirror bool, reason string) string
	ResolveWebIdentityWithToken(c *gin.Context, token string) (Principal, error)
	TeamAuthError(c *gin.Context, status int, code string)
	ValidAttachKind(k string) bool
	ValidAttachMode(m string) bool
	WebActor(c *gin.Context) string
	WebBearerToken(c *gin.Context) string
	CheckWebOrigin(r *http.Request) bool
	GetNeutralSubscription(*gin.Context)
	Cors() gin.HandlerFunc
	GetAudit(c *gin.Context)
	Readyz(c *gin.Context)
	ResolveWebActor(c *gin.Context) (string, error)
	WebAuth() gin.HandlerFunc
	// Broadcast 把一帧推给 allow 放行的网页连接。
	Broadcast(f wire.Frame, allow func(actor string) bool)
	ResolveActor(c *gin.Context) (string, error)
	IsUserSession(c *gin.Context) bool
	RequireOpPassword(c *gin.Context, actor string) bool
}

// Notify 是站内通知侧服务。
type Notify interface {
	OutboundConfig() OutboundServiceConfig
	InstallNotificationCenter(HostedNotificationCenter)
	InstallNotificationQueue(NotificationQueue)
	InstallPushDispatcher(PushDispatcher)
	AnnouncementStoreReady() bool
	MarkAnnouncementRead(ctx context.Context, owner, id string) error
	PublishAnnouncement(context.Context, AnnouncementPublication) (string, error)
	ResolveNotifyCategory(category, kind string) string
	RefreshUnreadForOnlineWebs(context.Context)
	MarkReadByDedupe(ctx context.Context, owner, key string) (bool, error)
	Emit(context.Context, NoticeInput) (*wire.NotificationRecord, bool, error)
	ListByTypeSince(ctx context.Context, owner, kind string, since time.Time, limit int) ([]wire.NotificationRecord, error)
	HasStreamConsumers(owner string) bool
	PublicTarget(kind, id string, payload json.RawMessage) (wire.NotificationTarget, json.RawMessage)
	NotificationLog() NotificationStreamLog
	PushAttachPending(owner string, request AttachRequestPending)
	NotificationBackfillWait(ctx context.Context, delay time.Duration) error
	NotificationUnreadView(u wire.NotificationUnread, sessionCategory bool) wire.NotificationUnread
	NotifyTransactionRetry(err error) bool
	NotifyUnavailable() error
	WantsSessionNotifications(c *gin.Context) bool
	Queue() NotificationQueue
	NotifyStore() NoticeStore
	AudienceMatches(accountID string, audience NoticeAudience) bool
	MatchedAnnouncements(ctx context.Context, accountID string) ([]NoticeAnnouncement, error)
	NormalizeNotifyCategory(value string) string
	NotificationQueryCategory(*gin.Context) string
	PresentLegacyShare(*wire.NotificationRecord)
	NormalizeHistoricalBlockedNotification(*wire.NotificationRecord)
	NotifyCenter() HostedNotificationCenter
	PushNotifier() PushDispatcher
	GetNotifications(c *gin.Context)
	LegacyShareAction(c *gin.Context, actor string, raw json.RawMessage)
	LockNotificationStream(owner string) func()
	NotifyEnabled() bool
	PushAttachRequestResolved(owner, id, reason string)
	PushNotificationReadState(ctx context.Context, accountID string, state wire.NotificationReadState)
	RecordNotificationStream(ctx context.Context, owner string, frameType wire.Type, dedupeKey string, payload any) error
	Enabled() bool
	RefreshUnread(ctx context.Context, accountID string)
}

// Decisions 是待决项侧服务。
type Decisions interface {
	DecisionViewOf(AgentDecision) (DecisionProjection, error)
	NormalizeRelayChoice(d AgentDecision, raw string, extensions ...DecisionFamily) (string, error)
	LookupReviewDecision(ctx context.Context, owner, id string) (AgentDecision, bool, error)
	UpdatePending(ctx context.Context, owner, id, body string, options []string) (bool, error)
	// UpdatePendingIf 只在卡仍待答且内容仍等于 oldBody 时改写；false 表示没改（别处已改或已结）。
	UpdatePendingIf(ctx context.Context, owner, id, oldBody, body string, options []string) (bool, error)
	SettleReview(ctx context.Context, owner, id, status, answer, by, via string, audit *AuditEntry, apply func(*sql.Tx, AgentDecision) error) (AgentDecision, bool, error)
	PendingOwnerDecisions(ctx context.Context, owner string) ([]AgentDecision, error)
	DecisionViaOfRequest(c *gin.Context) string
	// User 报告这次请求是否由用户本人发起，能对 scope 这一类待决项作答。
	User(c *gin.Context, scope string) bool
}

// Jobs 是后台作业侧服务。
type Jobs interface {
	StartLoops(context.Context, LoopPhase)
	SaExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error)
	SbExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error)
	ScheduleReadinessCheck(machine string)
	StartSBJob(ctx context.Context, name string, wake <-chan struct{})
	WakeNotifyAnnouncements()
	WakeSAAt(name string, at time.Time)
	// Start 在 ctx 结束前按名字跑一个已登记的作业；wake 用来提前唤醒。
	Start(ctx context.Context, name string, wake <-chan struct{})
	Kick(name string)
	WakeAt(name string, at time.Time)
}

// Blobs 是会话归档对象存储侧服务。
type Blobs interface {
	StorageUtilities
	TrafficSourcesInWindow(ctx context.Context, owner string, start, end time.Time, inScope func(string) bool) (TrafficSourcesView, error)
	TrafficSourceName(owner string, row TrafficUsageRow) TrafficSourceView
	PurgeAppRunToken(owner, id string)
	ArchiveRepo() ArchiveRepo
	ArchiveRescrub() ArchiveRescrubAccess
	GetStorageCleanupJob(ctx context.Context, owner, id string) (ticketID string, job *StorageCleanupJob, err error)
	QueryTrafficByOwner(ctx context.Context, period, owner string) ([]TrafficUsageRow, error)
	JsonlToMarkdown(jsonl []byte, sessionID string, redacted bool, rawBytes int) (md []byte, meta ArchiveMeta)
	StorageOperation(ctx context.Context, owner, actorKind, actorID, method string, in StorageArgs) (any, error)
	FileXferKey(userID, nonce string) string
	IsCodexSyntheticUser(text string) bool
	ItoaSmall(n int) string
	RawString(raw json.RawMessage) string
	StorageErr(code string, fields ...map[string]any) error
	StorageHash(v any) string
	StorageLinks(text string) []string
	StorageWriteError(c *gin.Context, err error)
	TitleTextOf(text string) string
	TruncateOneLine(s string, n int) string
	ValidFileXferObjectKey(key, ref string) bool
	ActorRateLimit() gin.HandlerFunc
	ArchiveStore() ArchiveStore
	AnswerStorageDecision(c *gin.Context)
	OwnsMachineStrictChecked(actor, machineID string) (bool, error)
	PrepareSessionsForPurgeLocked(ctx context.Context, machineID, code string) error
	StorageReady() error
	UserKey(owner string) string
}

type TrafficWindowReader interface {
	UsageInWindow(ctx context.Context, owner string, start, end time.Time) (int64, error)
}

// TrafficWindowTxBinder binds a usage read to a transaction on the same database.
type TrafficWindowTxBinder interface {
	BindTrafficWindowTx(db *sql.DB, tx *sql.Tx) (TrafficWindowReader, bool)
}

// Agents 是智能体凭据侧服务。
type Agents interface {
	DeviceClock() time.Time
	CreateDevice(context.Context, AgentDevice) error
	ChangeDevice(ctx context.Context, key string, byUser bool, update func(*AgentDevice, func(AgentCredential) error) (any, error)) (any, error)
	ToolAllowed(caller AgentCaller, name string) bool
	AgentEvents() AgentEventLog
	AgentSayHi() AgentSayHiRepo
	MachineHasInstalledAgent(machine Machine, agent string) bool
	EmitLoopEvent(owner, kind string, session *SessionEventSource, decisionID, askerCredential string, detail map[string]any, dedupe string)
	NoteTaskSessionRemoved(RemovedTaskSession) error
	LoadAgentPreview(ctx context.Context, key string) (AgentStartPreview, error)
	StoreAgentPreview(ctx context.Context, key string, preview AgentStartPreview) error
	CommitLaunchPreview(ctx context.Context, caller AgentCaller, alias, token string, preview, replay AgentStartPreview, retention time.Time) error
	ConfirmAgentPreviewOnce(ctx context.Context, caller AgentCaller, token, tool string, run func(key string, preview AgentStartPreview) (any, error)) (any, error)
	RequestAgentInstall(ctx context.Context, actor, machineID, agent string, origin AuditOrigin, target *AgentInstallTarget) AgentInstallResult
	TaskMemberState(TaskMemberView) string
	TaskMemberViews(ctx context.Context, task AgentTask) ([]TaskMemberView, error)
	SayHiWindowForVendor(windows []AgentSayHiWindow, vendor string) (AgentSayHiWindow, bool)
	SortAgentSayHiPolicies(policies []AgentSayHiPolicy)
	ValidateAgentGrant(owner string, r *AgentGrant) error
	CacheTask(AgentTask)
	FinishDecision(ctx context.Context, owner, id, status, answer, by, via string) (AgentDecision, bool, error)
	RecordReviewDecision(ctx context.Context, owner string, request wire.ReviewRequest, askerCredential, askerName string) (AgentDecision, bool, error)
	AgentDecode(c *gin.Context, v any) bool
	AgentErr(c *gin.Context, e error)
	ValidAgentName(s string) bool
	ValidDecisionStatus(status string) bool
	RuntimeKeyVault() RuntimeKeyVault
	AgentAudit(c *gin.Context, kind, owner, name, source, id string)
	AgentAuthOwner(c *gin.Context) (string, bool)
	GetAgentKeySupport(c *gin.Context)
	InvalidateReadiness(machine string)
	PostAgentKeyStop(c *gin.Context)
	ValidGrantScopes(scopes []string) bool
	Locale(actor string) string
	MachineAllowed(cred AgentCaller, machineID string) bool
	// CallerSession 是凭据所属的会话编号（不是会话凭据时为空）。
	CallerSession(cred AgentCaller) string
}

type RuntimeKeyVault interface {
	Close(ctx context.Context, owner, bindingID, releaseID string) error
}

// Actions 是行动侧服务。
type Actions interface {
	DelegatedTaskHistory() DelegatedTaskHistory
	RetryFlickerLinks(owner string)
	AppStores() AppActionStores
	ListTasksPage(ctx context.Context, owner string, query AgentTaskPageQuery) ([]AgentTask, error)
	EndTask(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error)
	GovernanceOf(task AgentTask) (ActionGovernance, error)
	GetGrant(id string) (ShareGrant, bool)
	LiveGrantsSnapshot() []ShareGrant
	GetInviteByHash(ctx context.Context, hash string) (*ShareInvite, bool, error)
	TryClaimInvite(ctx context.Context, hash, claimer string, now time.Time) (bool, error)
	ClaimGrant(ctx context.Context, id, claimer string, now time.Time) (ShareGrant, bool, error)
	MintInvite(ctx context.Context, grant ShareGrant) (ShareInviteLinkResp, error)
	CreateActionDraft(ctx context.Context, owner string, actor DossierActor, input CreateDraftInput) (ActionHeadView, error)
	PlanActionStart(ctx context.Context, owner string, actor DossierActor, start ActionStartParams) (ActionStartPlan, error)
	EffectiveScope(actor, machineID string) (MachineScope, bool, error)
	ExecuteActionStart(ctx context.Context, owner string, actor DossierActor, start ActionStartParams) (map[string]any, error)
	ReadBindingMilestones(ctx context.Context, task AgentTask, binding ActionBinding, allowMissing bool) ([]ProjectMilestone, error)
	AppLaunchCarrier(p ActionStartParams) (ActionStartParams, []string, error)
	LoadCodenameTask(ctx context.Context, owner, taskID string) (AgentTask, error)
	GetTaskForClient(ctx context.Context, owner, client, taskID string) (AgentTask, bool, error)
	ListTasksForClient(ctx context.Context, owner, client, state string, limit int) ([]AgentTask, error)
	DecodeLaunch(raw string) ActionLaunchSpec
	ActionRuntimeDuplicate(err error) bool
	BinaryDocSlice(doc ActionDoc, offset, limit int) (DocSlice, error)
	DiscardConn(conn *sql.Conn)
	HashShareToken(plain string) string
	MaskPhone(p string) string
	NormalizeCodename(raw string) (display, key string, err error)
	NormalizePhone(p string) string
	Nosniff() gin.HandlerFunc
	ParseActionFileLink(raw string) (taskID, file string, version int, err error)
	ReleaseProfileKey(owner, product string) string
	ValidDocPath(p string) bool
	ValidReleaseScriptPath(path string) bool
	ShareRateLimit() gin.HandlerFunc
	InstallProjectDocuments(ProjectDocuments)
	BackgroundParent() context.Context
	DeleteShare(c *gin.Context)
	DenyDemoCode(op string) gin.HandlerFunc
	DossierErrorCode(err error) string
	EnsureFlickerLinks(ctx context.Context, owner, taskID string) error
	PostCreateShare(c *gin.Context)
	ReleaseHooks() ReleaseGate
	RevokeInvitesForShare(ctx context.Context, shareID string) error
	StartKeyLock(taskID, key string) func()
	WriteDossierError(c *gin.Context, err error)
	// ReadDoc 分段读一个行动档案文件；version 为 0 取最新版本，offset / limit 按字符算。
	ReadDoc(ctx context.Context, owner, taskID, path string, version, offset, limit int) (DocSlice, error)
}

type AgentTaskEnd struct {
	At     time.Time
	Reason string
	Note   string
	By     string
	Record string
}

type ProjectDocuments interface {
	ProjectMaterials
	ProjectUpdates
}
