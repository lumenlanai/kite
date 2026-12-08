package ext

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// 下面八组接口由插件实现、核心持有：核心在今天反调插件的位置改为调这些接口。方法名取现有方法的
// 导出形式，参数与返回值照原样。没装插件时核心用各自的缺省（放行 / 单用户 / 无生态读源）。

// RequestAuthorization applies issuer-specific request policy after account admission.
type RequestAuthorization interface {
	AuthorizeRequest(*gin.Context, Principal) bool
	AddAuditSource(*gin.Context, Principal)
}

// OperationHooks guards account operations for an installed identity provider.
type OperationHooks interface {
	// Admit 放行一次操作：返回的 ctx 在账号进入注销收口时被取消，release 由调用方在操作结束时调用。
	// err 非空表示拒绝，此时 release 为 nil。
	Admit(ctx context.Context, owner string) (context.Context, func(), error)
	// Allowed 只判断不登记。
	Allowed(ctx context.Context, owner string) error
	Fenced(ctx context.Context, owner string) (bool, error)
	AccountFenceWriter
}

// AccountFenceWriter orders repository commits against an account fence on the same transaction.
type AccountFenceWriter interface {
	Wrap(context.Context, func(context.Context) error) error
	FencedTx(context.Context, *sql.Tx, string) (bool, error)
}

const (
	GateSessionStart    = "session.start"
	GateTunnelOpen      = "tunnel.open"
	GateSessionInput    = "session.input"
	GateMachineEnroll   = "machine.enroll"
	GateRemoteControl   = "remote.control"
	GateShareCreate     = "share.create"
	GateShareKeep       = "share.keep"
	GateDispatchPreview = "dispatch.preview"
	GateDispatchCommit  = "dispatch.commit"
)

// Gate audit text preserves each installed provider's existing log and audit vocabulary.
type GateAuditText struct {
	DeniedKind         AuditKind
	Suspended, Resumed string
}

// The request identity is forwarded only by HTTP callers, after their existing authentication.
type gateIdentityKey struct{}

func GateBearer(ctx context.Context) string {
	bearer, _ := ctx.Value(gateIdentityKey{}).(string)
	return bearer
}

func WithGateBearer(ctx context.Context, bearer string) context.Context {
	return context.WithValue(ctx, gateIdentityKey{}, bearer)
}

// GateProvider evaluates the optional operation policy of the installed edition.
// A nil denial admits the operation. A limit of -1 is unlimited; zero is a real limit.
type GateProvider interface {
	Check(ctx context.Context, op, actor, machine, session string) *Denial
	Concurrency(ctx context.Context, actor, op string) (limit int, limitCode string, denied *Denial)
}

type Denial struct {
	Code        string
	Message     string
	HTTPStatus  int
	Body        any
	AuditDetail string
	Reason      string
	Limit       *QuotaLimit
	Upgradable  bool
}

type QuotaLimit struct {
	Max     int
	Current int
}

// SessionObserver 在会话与机器的关键时刻收到通知；核心在原位置、按登记顺序调用。
type SessionObserver interface {
	SessionHooks
	OnHostedResponse(ctx context.Context, machine string, response wire.RemoteAgentResponse) bool
}

// SessionHooks 承接核心业务的会话与机器观察点。
type SessionHooks interface {
	TeamSessionObserver

	EmitOps(event string, props map[string]any)
	SecretOnDaemonConnected(machineID string)
	NoteCloudMachineOnline(ctx context.Context, owner, machineID string)
	ScheduleCloudMachineOffline(machineID string)
	AppRunMachinePresence(machine string, online bool)
	FinishAppRun(ctx context.Context, run AppRun, state, code string, images []wire.AppRunImage, site ...map[string]string) bool
}

// DelegatedActionReader serves action reads on the delegated MCP surface.
type DelegatedActionReader interface {
	AppActionToolRead(ctx context.Context, id Principal, method string, raw json.RawMessage) (any, error)
}

// SecretDecisionTools projects secret requests into the shared decision tools.
type SecretDecisionTools interface {
	SecretDecisionToolPage(ctx context.Context, c AgentCaller, pending bool, limit int, cursor string) (map[string]any, error)
	SecretToolGet(ctx context.Context, c AgentCaller, id string) (any, error)
	SecretToolList(ctx context.Context, c AgentCaller, pendingOnly bool, limit int, explicit bool, cursor string) ([]map[string]any, error)
}

// SessionAppProvider adds connected apps to a session on behalf of its owner.
type SessionAppProvider interface {
	AppMCPForSession(ctx context.Context, owner, kind string) (*wire.AppMCPAccess, map[string]string)
	SessionApps(ctx context.Context, owner, kind string) (*wire.AppMCPAccess, map[string]string, bool)
}

type MCPScopePolicy interface {
	MCPScope(ctx context.Context, member string) (MCPScope, error)
	// 能否改条目本身
	MCPAdmin(ctx context.Context, actor string, scope MCPScopeKind, scopeID string) bool
	// MCPMemberAdmin checks permission to manage one member's access.
	MCPMemberAdmin(ctx context.Context, actor, serviceID, member string) bool
	PreviewMCPScopeChange(ctx context.Context, actor string, change MCPScopeChange) (json.RawMessage, error)
	ApplyMCPScopeChange(ctx context.Context, actor string, change MCPScopeChange) error
}

// MCPTeamDirectory 由团队插件可选实现；未实现时核心按 v4 行为。
type MCPTeamDirectory interface {
	// MCPTeamServices 回团队 teamID 的成员可见的组织层服务 id（发布给该团队或全组织）。
	// 核心只在登记团队层服务、查撞名时调用。
	MCPTeamServices(ctx context.Context, teamID string) ([]string, error)
	// MCPEntryWithdrawn 在核心撤回组织/团队层服务或 Skill 并提交后调用一次；
	// 插件删掉该条目的发布、授权、启用行。返回的错误核心只记日志。
	MCPEntryWithdrawn(ctx context.Context, entry MCPEntryRef) error
}

// MCPScopeReader 由团队插件可选实现：能否只读查看某层的管理列表。未实现时等同 false。
type MCPScopeReader interface {
	MCPRead(ctx context.Context, actor string, scope MCPScopeKind, scopeID string) bool
}

type TeamMemoryProposalProvider interface {
	CallTeamMemoryProposal(ctx context.Context, actor, sessionID string, raw json.RawMessage, defaultVia string) (any, error)
}

// DecisionProvider 承接核心待决项页面里插件那几类待决项。
type DecisionProvider interface {
	DecisionRoute(id string) string
	AnswerPluginDecision(c *gin.Context, owner, id, answer string)
	DismissPluginDecision(c *gin.Context, owner, id string)
	AnswerContainerDecision(c *gin.Context, owner, id, answer string)
	AnswerCreateConfirmDecision(c *gin.Context, owner, id string)
	AnswerMediaQuoteDecision(c *gin.Context, owner, id string)
	DismissReleaseDecision(c *gin.Context, actor, id string)
	GetSecretDecisionPage(c *gin.Context, owner string, pending bool, limit int)
}

// DecisionProjection carries a plugin's rendered decision and the fields the
// host needs to order and paginate it.
type DecisionProjection struct {
	ID        string
	CreatedAt time.Time
	Payload   json.RawMessage
}

func (view DecisionProjection) MarshalJSON() ([]byte, error) { return json.Marshal(view.Payload) }

type RelayDecisions interface {
	DecisionProvider
	WithdrawSecretTool() (any, error)
	ListMediaQuotes(ctx context.Context, owner, bearer string) ([]DecisionProjection, error)
	ListReleaseDecisions(ctx context.Context, owner string, limit int) ([]DecisionProjection, error)
	ListSecretDecisions(c *gin.Context, owner string, pendingOnly bool, limit int, cursor string) ([]DecisionProjection, error)
	ResolveContainerDecision(ctx context.Context, owner, id, status, answer, by, via string) (AgentDecision, bool, error)
	SettleServerAccessDecision(ctx context.Context, decision AgentDecision)
}

type RelayDecisionProvider interface {
	RelayDecisions() RelayDecisions
}

// TeamPolicy 是团队语义：派发分档、团队记忆、团队角色与分享。没装时核心按单用户语义走。
type TeamPolicy interface {
	TeamManagementError(c *gin.Context, err error)
	TeamWorkspaceError(c *gin.Context, err error)
	TeamStorageReadiness(gatewayCtx, requestCtx context.Context) (gateway, storage string)
	TeamFileXferAvailable() bool
	LockMemberDeviceEnrollment(context.Context) (func(), error)
	ShareGrantAllowed(ctx context.Context, machine, sharer, grantee string) (bool, error)
	TeamDispatchPolicyView(ctx context.Context, teamID string) (DispatchPolicyView, error)
	TeamMemoryAccess(ctx context.Context, actor string, ref TeamMemoryLayerRef) (TeamMemoryScope, error)
	TeamMemoryOverviewIndex(ctx context.Context, scope TeamMemoryScope) (TeamMemoryOverviewLayer, error)
	TeamNormsLaneRepo(ctx context.Context, owner, machineID, workspace string) (string, error)
	TeamNormsSnapshot(ctx context.Context, actor string) ([]MemoryEntry, error)
	ValidateTeamDispatchPolicy(ctx context.Context, teamID string, policy DispatchPolicy) error
	EditionJobHidden(name string) bool
	TeamToolHidden(name string) bool
	TeamTunnelDisabled() bool
	TeamComputerEnrollEnabled(ctx context.Context, owner string) (bool, error)
	TeamMemberComputerMachine(ctx context.Context, machine string) (bool, error)
	ListGroupedTeamAudit(c *gin.Context, q AuditQuery)
	AuditExportGate() gin.HandlerFunc
	TeamWorkspaceMachine(machine string) bool
	TeamReadinessItems(ctx context.Context, owner string, result *wire.AgentReadiness)
	TeamDigestWorkspace(ctx context.Context, member string) (TeamDigestWorkspace, error)
	TeamModelOptions(ctx context.Context, actor string) TeamModelOptions
	TeamWorkspaceDisk(ctx context.Context, id string) *wire.ContainerDisk
	CheckTeamWorkspaceModel(ctx context.Context, machineID, agent, model, effort, scene string) error
	ResolveTeamDispatch(ctx context.Context, owner string, req DispatchRequest) (DispatchEffective, error)
	SearchTeamMemory(ctx context.Context, actor string, args MemorySearchArgs) (any, error)
	TeamAuditOwnerQuery(owner string) (AuditQuery, error)
	TeamDispatchScope(ctx context.Context, actor, requested string, write bool) (string, error)
	TeamFileXferURL(method, key, contentType string, audience TeamFileAudience) (string, error)
	TeamMemberActive(ctx context.Context, actor string) bool
	TeamTokenAuditDetail(err error) string
	TeamRole(actor string, role Role) bool
	TeamShareReason(ctx context.Context, owner, grantee string) (TeamShareSuspendedReason, error)
}

// ReleaseGate 是发布推进的开关与可见性。
type ReleaseGate interface {
	RolloutOpen() bool
	WebLiveVersion() string
	ReleaseAccess
}

// ReleaseAccess reports whether the configured release service is available to an owner.
type ReleaseAccess interface {
	OfferedTo(actor string) bool
	ReleaseEnabled() bool
	ReleaseToolsOffered(ctx context.Context, owner string) bool
}

// EcoSources 是生态读源是否就绪。没装时核心按「无生态读源」走。
type EcoSources interface {
	SecretsEnabled() bool
	CreatorOwnsMachine(owner, id string) bool
}

type TeamSessionObserver interface {
	OnTeamModelUsage(machineID, memberID string, frame wire.Frame)
	TeamAttentionMail(owner string)
	PersistTeamDigestDrafts(ctx context.Context, owner string, pending []SessionArchive, proposals []DigestTeamProposal)
}

type TeamToolFilter interface {
	TeamIntakeTool(raw json.RawMessage, call func(json.RawMessage) (any, error)) (any, error)
	TeamMemoryReadCall(ctx context.Context, owner, name string, raw json.RawMessage) (any, error)
}
