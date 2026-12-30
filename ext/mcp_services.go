package ext

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"

	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// MCPUpstreamDialer lets an edition connect to an MCP upstream from a relay
// without direct egress. The relay checks the target against its private scope
// and allowlist before dialing. ErrMCPEgressNotAllowed indicates a deployment denial.
type MCPUpstreamDialer interface {
	DialMCPUpstream(ctx context.Context, target netip.AddrPort) (net.Conn, error)
	// MCPEgressGuidance returns steps for the administrator in the requested
	// language (en selects English), or an empty string when unavailable.
	MCPEgressGuidance(target netip.AddrPort, en bool) string
}

var ErrMCPEgressNotAllowed = errors.New("mcp_egress_not_allowed")

type MCPScopeKind string // "user" | "team" | "org"
type MCPScope struct {
	Active         bool
	TeamID         string
	Services       []string            // 对该成员可见的组织/团队层服务 id
	Grants         map[string][]string // 服务 id → 已单独获准的工具
	Revoked        map[string][]string // 服务 id → 授权已撤销的工具（只用于显示）
	Skills         []string            // 生效的组织/团队层 Skill id
	OptionalSkills []string            // 已发布为 optional、本团队未启用的组织 Skill id
	// TeamLayer 为真时，TeamID 层登记的全部服务与 Skill 对该成员可见，不必列进 Services / Skills。
	TeamLayer bool
	// EnabledOptionalSkills 是 Skills 中「组织层 optional、本团队已启用」的 id，只决定 Skill 索引顺序；不在 Skills 里的 id 被忽略。
	EnabledOptionalSkills []string
}

// MCPEntryRef 指向核心刚撤回的组织/团队层条目。
type MCPEntryRef struct {
	Kind    string // "service" | "skill"
	ID      string
	Scope   MCPScopeKind // "team" | "org"
	ScopeID string
}

type MCPScopeChange struct {
	Op        string   `json:"op"` // publish | grant_tool | revoke_tool | revoke_member | restore_member | skill_publish | skill_team_enable | skill_team_disable
	ServiceID string   `json:"serviceId,omitempty"`
	SkillID   string   `json:"skillId,omitempty"`
	TeamIDs   []string `json:"teamIds,omitempty"` // publish：["*"] 为全组织
	// MemberIDs：publish / skill_publish 的指定成员（成员 id，≤200）。与 TeamIDs 同为整组替换。
	MemberIDs []string `json:"memberIds,omitempty"`
	Tool      string   `json:"tool,omitempty"`
	MemberID  string   `json:"memberId,omitempty"`
	Mode      string   `json:"mode,omitempty"` // required | optional
}

type MCPHost interface {
	RevokeMemberAccess(ctx context.Context, serviceID, member, by string) error
	RestoreMemberAccess(ctx context.Context, serviceID, member string) error
	ServicesChanged(ctx context.Context, members []string)
	ServiceRecord(ctx context.Context, id string) (MCPServiceRecord, bool, error)
	SkillRecord(ctx context.Context, id string) (SkillRecord, bool, error)
	// ServiceRecordsNamed 列出团队层名为 name 的服务；teamIDs 为空表示全部团队，至多 200 个。
	// 记录的 Tools 恒为空（要工具清单用 ServiceRecord）；按 ScopeID、ID 升序。不判操作者权限。
	ServiceRecordsNamed(ctx context.Context, name string, teamIDs []string) ([]MCPServiceRecord, error)
	// MemberAccess 回 members 中每个成员在该服务上的访问状态，值为
	// available | unbound | pending | authorized | expired | revoked，每个请求的成员都在结果里。
	// members 至多 200 个；不含凭据；不判操作者权限。
	MemberAccess(ctx context.Context, serviceID string, members []string) (map[string]string, error)
	Ops() OpsInternal
	OpsEnabled() bool
}

// MCPServiceRecord is the credential-free catalog record available to edition policy.
type MCPServiceRecord struct {
	ID          string
	Scope       MCPScopeKind
	ScopeID     string
	Name        string
	DisplayName string
	State       string
	CatalogID   string
	ServerKey   *OpsServerKey
	Tools       []MCPToolRecord
}

type MCPToolRecord struct {
	Name     string
	Access   string
	ReadOnly bool
}

// SkillRecord contains the publication fields available to edition policy.
type SkillRecord struct {
	ID      string
	Scope   MCPScopeKind
	ScopeID string
	Name    string
	Title   string
	State   string
}

type MCPCredentialVault interface {
	// UseMCPCredential verifies ownership. Missing, withdrawn or foreign
	// references return ErrMCPCredentialGone.
	UseMCPCredential(ctx context.Context, member, ref, serviceID string) ([]byte, error)
}

var ErrMCPCredentialGone = errors.New("mcp_credential_gone")

// MCPCredentialLookup is an optional part of an edition's key custody: which of
// a member's keys is bound to a service, so they can be taken to it. Without it
// the answer is that this cannot be looked up.
type MCPCredentialLookup interface {
	// BoundMCPCredential reports the key member bound to serviceID, found false
	// when there is none. It asks by member and service, so it still answers
	// after the key was refused, and it returns no value. A custody version that
	// cannot answer returns ErrMCPCredentialLookupUnsupported.
	BoundMCPCredential(ctx context.Context, member, serviceID string) (key MCPBoundCredential, found bool, err error)
}

// MCPBoundCredential names a key. NeedsAllow is true when the binding does not
// cover the key's current value until the member allows it again.
type MCPBoundCredential struct {
	ID, Name   string
	NeedsAllow bool
}

var ErrMCPCredentialLookupUnsupported = errors.New("mcp_credential_lookup_unsupported")

// OpsCredentialChooser 是运维接入「先选已有凭据」的读取面：按服务列出密钥保管应用里已有凭据的编号、名称和适用程度，
// 不带任何值。它与 MCPCredentialVault 各管各的：通用 MCP 入口不动，运维另开这一条。
// 没有安装它（个人版等）时，调用方一律按「不支持」处理。
type OpsCredentialChooser interface {
	ListOpsCredentials(ctx context.Context, member string, q OpsCredentialQuery) (OpsCredentialPage, error)
}

// OpsCredentialSupport is an optional part of an edition's key custody: whether
// its own form can take a key of credentialType for a service (the manifest's
// site id). known is false when it cannot tell, for example because it is an
// older version. Without it, or with known false, the form is offered as before.
type OpsCredentialSupport interface {
	TakesOpsCredential(ctx context.Context, service, credentialType string) (taken, known bool)
}

// OpsCredentialQuery 三种请求模式：计数（Limit=0，无 ID、无 Cursor）、计数加单条（Limit=0，带 ID）、分页（Limit 1–50，Cursor 可选）。
type OpsCredentialQuery struct {
	Service        string // the manifest's connect site id
	CredentialType string // the shape the chosen connection method takes
	ID             string
	Cursor         string
	Limit          int
}

type OpsCredentialPage struct {
	Counts OpsCredentialCounts
	Items  []OpsCredentialChoice
	// Item 只在「计数加单条」时有意义：HasItem 为真且 Item 为 nil 表示查不到（别人的、个人空间的、不适用的、已删除的统一一个结果）。
	Item       *OpsCredentialChoice
	HasItem    bool
	NextCursor string
}

type OpsCredentialCounts struct {
	Matched  int `json:"matched"`
	Untagged int `json:"untagged"`
}

// OpsCredentialChoice 只有编号、名称和适用程度（matched 已标为该平台 / untagged 没写平台）。
type OpsCredentialChoice struct {
	Ref  string `json:"id"`
	Name string `json:"name"`
	Fit  string `json:"fit"`
}

var (
	// ErrOpsVaultNotConnected：云鸢还没连上密钥保管应用。
	ErrOpsVaultNotConnected = errors.New("ops_vault_not_connected")
	// ErrOpsCredentialsUnsupported：当前版本、或对端不支持按服务列出凭据。
	ErrOpsCredentialsUnsupported = errors.New("ops_credentials_unsupported")
)

var ErrOpsNeedsPresence = errors.New("ops_needs_presence")

// OpsCredential owns the decoded fields for one upstream invocation.
type OpsCredential struct {
	opsSecrets
}

// opsSecrets keeps the locked-memory holders out of the exported surface.
type opsSecrets struct {
	pool   *secretmem.Pool
	fields map[string]*secretmem.Buf
}

func NewOpsCredential(fields map[string][]byte) (*OpsCredential, error) {
	var size int
	for _, value := range fields {
		size += secretmem.RoundUp(len(value))
	}
	credential := &OpsCredential{opsSecrets{fields: make(map[string]*secretmem.Buf, len(fields))}}
	if size == 0 {
		return credential, nil
	}
	pool, err := secretmem.New(size)
	if err != nil {
		return nil, err
	}
	credential.pool = pool
	for key, value := range fields {
		if len(value) == 0 {
			continue
		}
		buf, err := pool.Copy(value)
		if err != nil {
			credential.Close()
			return nil, err
		}
		credential.fields[key] = buf
	}
	return credential, nil
}

// Bytes lends a field until Close. The caller must not mutate it.
func (c *OpsCredential) Bytes(key string) []byte {
	if c == nil || c.fields[key] == nil {
		return nil
	}
	return c.fields[key].Bytes()
}

// Visit lends each field to f for the duration of the call.
func (c *OpsCredential) Visit(f func([]byte)) {
	if c == nil {
		return
	}
	for _, field := range c.fields {
		f(field.Bytes())
	}
}

func (c *OpsCredential) Close() {
	if c == nil {
		return
	}
	for _, field := range c.fields {
		field.Free()
	}
	clear(c.fields)
	if c.pool != nil {
		_ = c.pool.Close()
		c.pool = nil
	}
}

const hiddenOpsCredential = "[已隐藏]"

func (OpsCredential) String() string   { return hiddenOpsCredential }
func (OpsCredential) GoString() string { return hiddenOpsCredential }
func (OpsCredential) MarshalJSON() ([]byte, error) {
	return []byte(`"` + hiddenOpsCredential + `"`), nil
}
func (OpsCredential) LogValue() slog.Value { return slog.StringValue(hiddenOpsCredential) }

type OpsEdition interface {
	CatalogOverlay(base []OpsCatalogEntry) []OpsCatalogEntry
	HasSharedCredential(ctx context.Context, serviceID string) (bool, error)
	SharedCredential(ctx context.Context, serviceID string) (*OpsCredential, error)
	Approvers(ctx context.Context, serviceID, initiator string) ([]string, error)
	PutSharedCredentialTx(ctx context.Context, tx *sql.Tx, serviceID, actor string, fields map[string][]byte, expiresAtMS *int64) error
}

// AddonEdition supplies edition-managed packages and exact first-party MCP hosts.
type AddonEdition interface {
	DefaultAddons() []string
	FirstPartyHosts() []string
}

// AddonPolicy supplies installation policy for a scope.
type AddonPolicy interface {
	SelfInstall(ctx context.Context, scope wire.MCPSource, scopeID, initiator string) string
	ThirdPartyAllowed(ctx context.Context, scope wire.MCPSource, scopeID, initiator string) bool
	InstallApprovers(ctx context.Context, scope wire.MCPSource, scopeID, initiator string) ([]string, error)
}

// OpsServerLinker fills terminal information for the actor after resources are read.
type OpsServerLinker interface {
	LinkServers(ctx context.Context, actor, serviceID string, rows []wire.OpsResource) error
}

// OpsServerLookup checks visibility and supplies the name for a browser terminal link.
type OpsServerLookup interface {
	OpsServerName(ctx context.Context, actor, serverID string) (name string, found bool, err error)
}

type OpsInternal interface {
	Open(ctx context.Context, in OpsInternalCall) (OpsCallOutcome, error)
	Confirm(ctx context.Context, owner, callID, actor, previewHash string) (OpsCallOutcome, error)
	Reject(ctx context.Context, owner, callID, actor string) (OpsCallOutcome, error)
}

// OpsInternalHooks let the cloud edition prepare and finish server operations
// after the core has claimed the approval and revalidated its frozen preview.
type OpsInternalHooks interface {
	PrepareOpsInternal(ctx context.Context, callID string, call OpsInternalCall) (json.RawMessage, error)
	SettleOpsInternal(ctx context.Context, callID string, call OpsInternalCall, upstream json.RawMessage) (json.RawMessage, error)
}

type OpsInternalCall struct {
	Owner, Member, ServiceID, Tool string
	Args                           json.RawMessage
	Via                            string
	SessionID, ActionID, Reason    string
	IdempotencyKey                 string
	ServerQuote                    *OpsServerQuote
	Agent                          bool
	// PolicyOnly rechecks whether an agent can read a previously stored result.
	PolicyOnly bool
}

type OpsServerOptions struct {
	Spot               *OpsSpotOptions   `json:"spot,omitempty"`
	SystemDiskCategory string            `json:"systemDiskCategory,omitempty"`
	PublicIP           string            `json:"publicIp,omitempty"`
	Ingress            string            `json:"ingress,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
	MetadataTokens     string            `json:"metadataTokens,omitempty"`
}

type OpsSpotOptions struct {
	Strategy      string      `json:"strategy"`
	PriceLimit    json.Number `json:"priceLimit,omitempty"`
	DurationHours *int        `json:"durationHours"`
	Interruption  string      `json:"interruption"`
}

type OpsCloudflareRanges struct {
	IPv4   []string `json:"ipv4"`
	ETag   string   `json:"etag"`
	SHA256 string   `json:"sha256"`
}

type OpsServerSpec struct {
	OpsServerOptions
	InstanceID    string               `json:"instanceId,omitempty"`
	EIPID         string               `json:"eipId,omitempty"`
	Region        string               `json:"region"`
	Zone          string               `json:"zone"`
	Image         string               `json:"image"`
	InstanceType  string               `json:"instanceType"`
	Name          string               `json:"name,omitempty"`
	DiskGiB       int                  `json:"diskGiB"`
	BandwidthMbps int                  `json:"bandwidthMbps"`
	SSHCIDRs      []string             `json:"sshCidrs,omitempty"`
	Cloudflare    *OpsCloudflareRanges `json:"cloudflare,omitempty"`
}

type OpsServerPrices struct {
	Currency         string      `json:"currency"`
	ComputePerHour   json.Number `json:"computePerHour"`
	DiskPerHour      json.Number `json:"diskPerHour"`
	OnDemandPerHour  json.Number `json:"onDemandPerHour"`
	EIPBoundPerHour  json.Number `json:"eipBoundPerHour,omitempty"`
	EIPIdlePerHour   json.Number `json:"eipIdlePerHour,omitempty"`
	EIPTrafficPerGB  json.Number `json:"eipTrafficPerGB,omitempty"`
	InterruptionRate *float64    `json:"interruptionRate,omitempty"`
}

type OpsServerQuote struct {
	Spec         OpsServerSpec   `json:"spec"`
	Prices       OpsServerPrices `json:"prices"`
	PriceCeiling json.Number     `json:"priceCeiling,omitempty"`
}

type OpsCallOutcome struct {
	CallID, Status, Code string
	DecisionIDs          []string
	Result               json.RawMessage
}

func OpsPreviewHash(tool string, args, fields []byte) string {
	hash := sha256.New()
	for _, value := range [][]byte{[]byte(tool), args, fields} {
		fmt.Fprintf(hash, "%d:", len(value))
		_, _ = hash.Write(value)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

type OpsServerKey struct {
	TargetID  string `json:"targetId"`
	PublicKey string `json:"publicKey,omitempty"`
}

type OpsCredentialSpec struct {
	Type   string
	Fields map[string]string
}

type OpsNeedsYou struct{ Reason string }

func (OpsNeedsYou) Error() string { return "ops_needs_you" }

var ErrOpsCredentialUnusable = errors.New("ops_credential_unusable")

type opsContextKey struct{}

type OpsCredentialUse struct {
	CallID string
	Spec   OpsCredentialSpec
}

func WithOpsCredentialUse(ctx context.Context, use OpsCredentialUse) context.Context {
	return context.WithValue(ctx, opsContextKey{}, use)
}

func OpsCredentialUseOf(ctx context.Context) (OpsCredentialUse, bool) {
	use, ok := ctx.Value(opsContextKey{}).(OpsCredentialUse)
	return use, ok
}

// OpsVaultBinding handles the lifecycle metadata for the cloud edition.
type OpsVaultBinding interface {
	VerifyOpsBinding(ctx context.Context, member, serviceID, bindingID string, spec OpsCredentialSpec, serverKey *OpsServerKey) (expiresAtMS int64, err error)
	UnbindOps(ctx context.Context, member, serviceID string, serverKey *OpsServerKey) error
}

type OpsCatalogEntry struct {
	ID       string            `json:"id"`
	Name     wire.LocalText    `json:"name"`
	Blurb    wire.LocalText    `json:"blurb"`
	Source   string            `json:"source"`
	Endpoint string            `json:"endpoint"`
	Hosts    []string          `json:"hosts"`
	Auth     OpsCatalogAuth    `json:"auth"`
	Provides []string          `json:"provides"`
	Probe    string            `json:"probeTool"`
	Standard map[string]string `json:"standard"`
	Tools    []OpsCatalogTool  `json:"tools"`
	TopUpURL string            `json:"topUpUrl"`
}

type OpsCatalogAuth struct {
	Kind           string            `json:"kind"`
	CredentialType string            `json:"credentialType"`
	Fields         []OpsCatalogField `json:"fields"`
	Header         *OpsTokenHeader   `json:"header"`
	Help           wire.LocalText    `json:"help"`
	PolicyHint     []string          `json:"policyHint"`
}

type OpsCatalogField struct {
	wire.OpsCredField
	VaultField string `json:"vaultField"`
}

type OpsTokenHeader struct {
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
}

type OpsCatalogTool struct {
	Name         string          `json:"name"`
	Description  wire.LocalText  `json:"description,omitempty"`
	Label        wire.LocalText  `json:"label"`
	Risk         string          `json:"risk"`
	PreviewTool  string          `json:"previewTool"`
	ConfirmWrite bool            `json:"confirmWrite,omitempty"`
	Internal     bool            `json:"internal"`
	Reconcilable bool            `json:"reconcilable"`
	InputSchema  json.RawMessage `json:"inputSchema"`
}
