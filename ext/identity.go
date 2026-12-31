package ext

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// Router exposes route registration without engine configuration.
type Router interface {
	Group(string, ...gin.HandlerFunc) *gin.RouterGroup
	GET(string, ...gin.HandlerFunc) gin.IRoutes
	POST(string, ...gin.HandlerFunc) gin.IRoutes
	PUT(string, ...gin.HandlerFunc) gin.IRoutes
	PATCH(string, ...gin.HandlerFunc) gin.IRoutes
	DELETE(string, ...gin.HandlerFunc) gin.IRoutes
	OPTIONS(string, ...gin.HandlerFunc) gin.IRoutes
	HEAD(string, ...gin.HandlerFunc) gin.IRoutes
}

// CredentialKind distinguishes the authority of an authenticated caller.
type CredentialKind string

const (
	CredentialWeb       CredentialKind = "web"
	CredentialDevice    CredentialKind = "device"
	CredentialAgent     CredentialKind = "agent"
	CredentialDelegated CredentialKind = "delegated"
)

// Principal is the verified caller. Issuer carries private, verified claims
// for the issuing plugin and follows the principal through HTTP and WS.
type Principal struct {
	Actor      string
	Kind       CredentialKind
	Scopes     []string
	SessionKey string
	ExpiresAt  time.Time
	Issuer     any `json:"-"`
	// WebEntry：这张票来自「从应用打开网页就已登录」的受限会话。需要本人拍板的几类事一律先拒。
	WebEntry bool
}

func (p Principal) IsDelegated() bool { return p.Kind == CredentialDelegated }

// IdentityCaps describes the identity provider's capabilities. StepUp reports
// whether the identity provider handles recent-login verification.
type IdentityCaps struct {
	MultiUser bool
	StepUp    bool
}

type Identity interface {
	VerifyIdentity(ctx context.Context, bearer string) (Principal, error)
	Enabled() bool
	MountAuth(r Router)
	Caps() IdentityCaps
}

// IdentityRejectReasonProvider supplies a stable rejection reason for a failed token lookup.
type IdentityRejectReasonProvider interface {
	IdentityRejectReason(string) (string, error)
}

// IdentityHost is the relay identity service supplied to plugins. Identity is
// the separate contract implemented by an authentication provider.
type IdentityHost interface {
	DisabledWebAuthn() Identity
	IsRelayAdmin(actor string) bool
	EnsureConfiguration(IdentityConfiguration)
	InstallDelegatedPolicy(DelegatedRequestPolicy)
	InstallLocalAdmin(actor string, identity Identity, installEnvironment map[string]string)
	GrantOpPasswordSession(*gin.Context, string)
	ListOnceGrants(owner string) []OnceGrantView
	ListCommandRules(owner string) []CommandRule
	GetFleetUnlock(owner string) (FleetUnlock, bool)
	RevokeOnceGrant(owner, origin, target, action, command string) bool
	RevokeCommandRule(owner, origin, target, action, command string) bool
	LoginLockout() LoginLockout
	OperationPIN() OperationPINReset
	SealBound(aad, plaintext string) ([]byte, error)
	OpenBound(encrypted []byte, aad string) (plaintext string, legacy, ok bool)
	OwnerPurge() OwnerPurge
	RequireSession(actor, sessionKey string) bool
	SealTaskMemberEventsAfterEnd(AgentTask)
	MemberQuietUnderHost(sessionID, taskID, taskRole string) bool
	Authn() Authn
	LookupMachineOwner(authn Authn, machineID string) (string, bool, error)
	LookupMachineTokens(authn Authn) ([]MachineToken, error)
	RemoveMachineTokens(authn Authn, machineID string) (bool, error)
	RevokeMachineTokens(authn Authn, machineID string) (bool, error)
	RateLimitByActor(RateLimit) gin.HandlerFunc
	RateLimitByIP(RateLimit) gin.HandlerFunc
	RateLimitByIPWith(allow RateLimit, key func(string) string, reject func(*gin.Context, time.Duration)) gin.HandlerFunc
	Expired(expiry, now time.Time) bool
	ValidPIN(pin string) bool
	Zero(b []byte)
	Install(Identity, StepUpVerifier)
	Provider() Identity
	WebActor(*gin.Context) string
	WebBearerToken(*gin.Context) string
	HasScope(scopes []string, want string) bool
	IsDevEscapeActor(actor string) bool
	TeamAuthError(c *gin.Context, status int, code string)
	WithIdentityLock(fn func())
	AccountHTTP() *http.Client
	AccountInternal() AccountInternal
	AccountAgentLocale(owner string) string
	FetchAccountIdentity(ctx context.Context, bearer string) (AccountProfile, error)
	FetchAccountProfile(ctx context.Context, bearer string) *AccountProfile
	GetAuthzAttachLinks(*gin.Context)
	GetAuthzDelegations(*gin.Context)
	GetAuthzFleetUnlock(*gin.Context)
	ListDelegations(owner string) []Delegation
	AddDelegation(Delegation)
	AddAttachDelegation(Delegation, string)
	RevokeDelegation(owner, controller, target string) bool
	SetFleetUnlock(FleetUnlock)
	ClearFleetUnlock(owner string) bool
	HasRole(actor string, role Role) bool
	OwnsMachine(actor, machineID string) bool
	RequireOpPassword(c *gin.Context, actor string) bool
	RequireOpPasswordWith(c *gin.Context, actor string, passes func() bool) bool
	RequireRole(role Role) gin.HandlerFunc
}

type LoginLockout interface {
	Locked(string) (bool, time.Duration)
	Fail(string) bool
	Reset(string)
}

type OnceGrantView struct {
	OriginMachine, TargetMachine, Action, Command string
	CreatedAt, Expiry                             time.Time
}

type OperationPINReset interface {
	ResetPIN(context.Context, string, string) error
	GrantSession(actor, sessionKey string)
	FreshUntil(actor string) time.Time
}

// RateLimit decides whether a key may proceed and how long to wait if denied.
type RateLimit func(key string) (allowed bool, retryAfter time.Duration)

type AccountProfile struct {
	UserID string
	Phone  string
}

type AccountIdentityConfig struct {
	BaseURL             string
	JWKSURL             string
	Issuer              string
	Audience            string
	DelegatedAudience   string
	WebAudiences        []string
	AcceptLegacyTickets bool
}

type StepUpTicket struct {
	Subject   string
	JTI       string
	DeviceID  string
	ExpiresAt time.Time
	AMR       string
}

type StepUpVerifier interface {
	Verify(ctx context.Context, token, actor string) (*StepUpTicket, error)
}

var (
	ErrUnauthenticated     = errors.New("unauthenticated")
	ErrTokenExpired        = errors.New("token expired")
	ErrIdentityUnavailable = errors.New("identity unavailable")
)

// ErrWebTokenInvalid 表示凭证不可用：缺失 / 验签失败 / aud 不匹配 / 会话已撤销或失效等。
//
// ErrWebTokenInvalid 与 ErrWebTokenExpired 可以各自独立匹配，消费方按需分别用 errors.Is 判定，
// 不要假定其中一个必然伴随另一个：公网实现对已过期的票同时返回两者（errors.Join），团队实现对
// JWT 过期只返回 ErrWebTokenExpired。只判 ErrWebTokenInvalid 会漏掉后一种过期。
var ErrWebTokenInvalid = errors.New("kite: account JWT 无效")

// ErrWebTokenExpired 表示 token 验签通过、只是 exp 已到，与上面的 ErrWebTokenInvalid
// 分开判定。access token 只活 15 分钟，过期是每个登录用户每一刻钟必经的正常事件，调用方据此让端上
// 正常过期应触发续期。计入失败次数会让闲置页面触发锁定。
var ErrWebTokenExpired = errors.New("kite: account JWT 已过期")
