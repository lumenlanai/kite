package daemon

// 给新智能体登记能力时，以 wire.SupportedVendors 的 Vendor 值为行键。
//   - self 描述自管目录、启动锁、启动准备和安装态。plan 描述服务端提供的密钥、运行选项和就绪态。
//   - acpUpgradeNotice 和 startBudget 控制不受支持的承载提示及启动时限。HostedRun 由 wire 表声明。
//   - models 登记自动读取、版本目录、help、列表命令、终端探针、按模型的深度和默认选项。effortEnv 是深度覆盖变量。
//   - 通用 ACP 行统一走握手探测。副作用无法控制时关闭该行的 acpHandshake。每家共享同一套读取逻辑。
//   - userConfig 描述探针和切换事务看护的配置目录与文件。
//   - account 登记账号探针、额度探针或不支持错误码、探针环境白名单以及问候入口。
//   - stops 按原生错误归类停机并识别账号不支持的模型。processOrigin 给无人值守进程标来源。
//   - archive 描述原生记录如何定位、是否按启动时间回扫。bin.windowsUserDir 登记用户级 Windows 安装落点。
//   - conv 描述原生对话投影、初始化、打断、恢复、压缩状态及原生子任务记录。
//   - tty.askPanel、tty.panel 和 tty.switchSpec 分别描述提问、等待面板和终端切换。
//   - tty.login 登记登录提示、登录证据和账号状态上报。
//   - headless.image 和 headless.features 描述无人值守的图片传递及版本相关启动行为。
// 属性的零值用于未声明该能力的智能体。含回调的属性在 init 中绑定。

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"

	"go.uber.org/zap"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

type carrierKind uint8

const (
	carrierUnset carrierKind = iota
	carrierPTY
	carrierClaudeTx
	carrierCodexProto
	carrierOpenCode2
	carrierACP
)

type agentFeatures struct {
	opencode opencodeFeatures
}

type verificationLevel uint8

const (
	verifyDocumented verificationLevel = iota + 1
	verifyReal
	verifyViaRepresentative
)

type verifyNote struct {
	capability, form, source string
	representative           string
	level                    verificationLevel
}

// secretCheckRecord 是一条「智能体 × 系统 × 权限档 × 最低版本」的密钥交付真机核对记录。
// 只有命中了记录的组合才允许把密钥保管应用里的密钥交给对话；新加的智能体默认没有记录，即不开放。
// evidence 必须是本仓真机用例名（T1–T4 / T6 的核对出处），level 必须是 verifyReal。
type secretCheckRecord struct {
	os              string            // runtime.GOOS：linux / darwin
	permissionModes []string          // 该行声明的权限档；空表示该行全部档位
	minVersion      string            // 最低版本（如 OpenCode 2.x 的 "2.0.0"）；空表示不设下限
	evidence        string            // 真机用例名
	level           verificationLevel // 只认 verifyReal
}

// secretRecordsFor 返回当前系统上的核对记录；新加的行没有记录，列表为空。
func (r agentRow) secretRecordsFor(osName string) []secretCheckRecord {
	out := make([]secretCheckRecord, 0, len(r.secretDelivery))
	for _, rec := range r.secretDelivery {
		if rec.os == osName {
			out = append(out, rec)
		}
	}
	return out
}

// secretDeliveryOpen 报告这个系统上是否存在任何一条核对记录（AgentCaps 的粗粒度能力位）。
func (r agentRow) secretDeliveryOpen(osName string) bool {
	return len(r.secretRecordsFor(osName)) > 0
}

func (r agentRow) secretModesFor(vendor, osName, version string) []string {
	if !r.secretDeliveryOpen(osName) {
		return nil
	}
	candidates := append(wire.PermissionModeVocabulary(vendor), "default", "attended")
	var modes []string
	for _, mode := range r.tty.factoryPermissionChain {
		if slices.Contains(candidates, mode) && r.secretDeliveryVerdict(osName, mode, version) == "" {
			modes = append(modes, mode)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, knownA := wire.PermissionModeRank(vendor, candidates[i])
		b, knownB := wire.PermissionModeRank(vendor, candidates[j])
		return knownA && (!knownB || a < b)
	})
	for _, mode := range candidates {
		if !slices.Contains(modes, mode) && r.secretDeliveryVerdict(osName, mode, version) == "" {
			modes = append(modes, mode)
		}
	}
	return modes
}

// secretDeliveryVerdict 返回密钥投递未命中的原因，空串表示可投递。仅在插件确认本系统有核对记录时调用。
func (r agentRow) secretDeliveryVerdict(osName, permissionMode, version string) string {
	if permissionMode == "" {
		// 空 = 没带权限档参数，CLI 走它自己的出厂默认；记录里统一写作 default。
		permissionMode = "default"
	}
	modeHit := false
	for _, rec := range r.secretRecordsFor(osName) {
		if !secretRecordModeHit(rec, permissionMode) {
			continue
		}
		modeHit = true
		if rec.minVersion != "" && (version == "" || semver.Compare("v"+version, "v"+rec.minVersion) < 0) {
			continue
		}
		return ""
	}
	if modeHit {
		return daemonext.SecretIneligibleVersion
	}
	return daemonext.SecretIneligiblePermissionMode
}

// secretRecordModeHit：记录没写档位表示该行全部档位；写了就按档位名精确命中。
func secretRecordModeHit(rec secretCheckRecord, permissionMode string) bool {
	if len(rec.permissionModes) == 0 {
		return true
	}
	for _, mode := range rec.permissionModes {
		if mode == permissionMode {
			return true
		}
	}
	return false
}

// secretDeliveryVersion 返回本次会话已探测到的 CLI 版本，供核对记录比对。
// OpenCode 的版本在起会话前已按二进制探测（ocFeatures）；其余家还没有起会话前的版本证据，
// 按空处理——记录设了最低版本而版本未知时按不命中（宁可不开放，不猜版本）。
func secretDeliveryVersion(vendor string, oc opencodeFeatures) string {
	if vendor == "opencode" {
		return oc.Version
	}
	return ""
}

// markSecretDelivery 在凭据签发后、进程启动前定下密钥投递资格。mode 必须原样传入会话的权限档。
func markSecretDelivery(ident *mcpIdentity, profile bool, row agentRow, osName string, mode wire.PermissionMode, version string) {
	if ident == nil {
		return
	}
	reason := daemonext.SecretIneligibleAgent
	if profile {
		reason = row.secretDeliveryVerdict(osName, string(mode), version)
	}
	if reason != "" {
		ident.markSecretIneligible(reason)
	} else {
		ident.markSecretEligible()
	}
}

type agentRow struct {
	self             *selfRuntime
	plan             relayPlanSpec
	acpUpgradeNotice bool
	startBudget      time.Duration
	models           modelsSpec
	userConfig       *userConfigForm
	account          accountSpec
	loginCommand     *wire.AgentLogin
	stops            modelStopSpec
	processOrigin    func(env []string, origin string) []string
	archive          *nativeArchive
	conv             *convSpec
	filesDir         func(home, nativeID string) string

	flagGates           []flagGate
	verified            []verifyNote
	acp                 *acpProfile
	imageGenerate       bool
	secretDelivery      []secretCheckRecord
	readOnlyWork        bool
	perModelEfforts     bool
	carrier             carrierKind
	carrierSelect       func(agentFeatures) carrierKind
	tty                 ttySpec
	headless            *headlessSpec
	ttyOnly             bool
	oneShotTask         bool
	bin                 agentBinProfile
	acpPermissions      map[string]permissionMode
	nativeApproval      nativeApprovalKind
	direction           map[string]permissionDirection
	nativeDelivery      wire.DeliveredOn
	reportChannelByLock bool
}

type selfRuntime struct {
	dirName      string
	lockPath     func() (string, bool)
	prepare      func()
	installState func(*wire.AgentInfo) bool
}

type relayPlanSpec struct {
	key        bool
	runOptions bool
	readiness  bool
}

type modelsSpec struct {
	autoRead     bool
	acpHandshake bool
	catalog      func(string) ([]string, bool)
	help         *helpListPatterns
	list         *agentListCommand
	tty          *runOptionsTTYContract
	modelEfforts *modelEffortsForm
	defaults     func(home string, workspace ...string) (model, effort string)
	effortEnv    string
}

type modelEffortsForm struct {
	onProbe   func(context.Context, string, *wire.AgentInfo)
	onRefresh func(context.Context, string, *zap.Logger, *wire.AgentRunOptionsResponse)
}

type userConfigForm struct {
	dir  func(string) string
	like func(string) bool
}

type accountSpec struct {
	probe            func(context.Context, AgentSpec) agentAccountResult
	quota            agentQuotaProvider
	quotaUnsupported string
	quotaReason      string
	sayHiReason      string
	quotaReadPolicy  quotaReadPolicy
	quotaProcessEnv  []string
	quotaTTYEnv      []string
	quotaTTYAliases  []string // Historical TTY probe spellings outside the shared vendor aliases.
	sayHi            sayHiProvider
}

type modelStopSpec struct {
	rules       []modelStopRule
	unavailable func(string) (string, bool)
}

type nativeArchive struct {
	rolloutScan bool
	locate      func(workspace, archiveID string) (string, error)
}

type convSpec struct {
	projection       string
	configure        func(*ptySession, string)
	ingestVersion    func(string) bool
	interruptPrefix  string
	resumeHistoryGap bool
	compactScreen    func(string) convproj.CompactScreen
	subtaskPath      func(*ptySession, string) (string, int64, bool)
	subtaskTail      nativeTailForm
}

type nativeTailForm struct {
	limits  nativeLimits
	ordinal bool
}

const acpProjectionVendor = convproj.VendorDSH

func selfRuntimeDir() string {
	for _, row := range agentRows {
		if row.self != nil {
			return row.self.dirName
		}
	}
	return ""
}

func (r agentRow) carrierFor(features agentFeatures) carrierKind {
	if r.carrierSelect != nil {
		return r.carrierSelect(features)
	}
	return r.carrier
}

func rowFor(vendor string) (agentRow, bool) {
	row, ok := agentRows[wire.VendorOf(vendor)]
	return row, ok
}

func carrierFor(vendor string) carrierKind {
	row, _ := rowFor(vendor)
	if kind := row.carrierFor(agentFeatures{}); kind != carrierUnset {
		return kind
	}
	return carrierPTY
}

func newACPAgentRow(profile acpProfile, reference string, verified ...verifyNote) agentRow {
	notes := append([]verifyNote{
		{capability: "transport", form: "acp-stdio", source: reference, level: verifyDocumented},
	}, verified...)
	for _, note := range verified {
		if note.capability == "report" && (note.level == verifyReal || note.level == verifyViaRepresentative) {
			profile.reportChannelVerified = true
		}
	}
	return agentRow{acp: &profile, carrier: carrierACP, tty: defaultTTYSpec(), ttyOnly: true,
		nativeDelivery: wire.DeliveredOnResponse, verified: notes,
		account: accountSpec{quotaUnsupported: "acp_account_quota_not_exported"},
		models:  modelsSpec{autoRead: true, acpHandshake: true}}
}

// withSecretDelivery 给生成的行挂上真机核对记录（G1）。
func withSecretDelivery(row agentRow, records ...secretCheckRecord) agentRow {
	row.secretDelivery = records
	return row
}

var acpReportViaHermes = verifyNote{capability: "report", form: "acp-session-mcp", source: "TestACPCarrierGenericAgent",
	representative: "hermes", level: verifyViaRepresentative}

var antigravityNativeID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func withAntigravityFiles(row agentRow) agentRow {
	row.filesDir = func(home, nativeID string) string {
		if home == "" || !antigravityNativeID.MatchString(nativeID) {
			return ""
		}
		return filepath.Join(home, ".gemini", "antigravity-cli", "brain", nativeID)
	}
	return row
}

// agentRows uses the canonical vendor names in wire.SupportedVendors.
var agentRows = map[string]agentRow{
	// 真机门：default、auto、bypassPermissions 在 Linux 上均取到值，上行无明文。
	"antigravity": withAntigravityFiles(withSecretDelivery(newACPAgentRow(acpProfile{
		argv: []string{"acp"}, minVersion: "1.5.16", resume: acpResumeSession | acpLoadSession,
		sendNow: sendNowRule{mode: wire.SendNowJoin, minVersion: "1.5.27"},
		keyEnv:  "GEMINI_API_KEY",
		factory: []wire.PermissionMode{"auto", "bypassPermissions"},
		ownMCPCall: func(raw json.RawMessage) (server, tool string, ok bool) {
			var call struct {
				ServerName string
				ToolName   string
			}
			if json.Unmarshal(raw, &call) != nil || !validACPToken(call.ToolName, 128) {
				return "", "", false
			}
			return call.ServerName, call.ToolName, true
		},
		permissions: map[wire.PermissionMode]acpPermissionForm{
			wire.PermissionModeAttended: {setMode: "default"},
			"accept-edits":              {kind: wire.PermissionKindAcceptEdits, native: "accept-edits", setMode: "accept-edits", reach: permissionEdits},
			"plan":                      {kind: wire.PermissionKindPlan, native: "plan", setMode: "plan"},
			"auto":                      {kind: wire.PermissionKindAuto, native: "auto", setMode: "auto", reach: permissionGuarded},
			"bypassPermissions":         {kind: wire.PermissionKindAllowAll, args: []string{"--dangerously-skip-permissions"}, argsBefore: "acp", reach: permissionAll},
		},
	}, "https://antigravity.google/docs/ide/extensions/acp/",
		verifyNote{capability: "report", form: "acp-session-mcp", source: "TestRealCLI_DSH_MCP/antigravity (1.5.23)", level: verifyReal},
		verifyNote{capability: "send-now", form: "acp-stdio", source: "TestRealCLIACPSendNow/antigravity", level: verifyReal}),
		secretCheckRecord{os: "linux", permissionModes: []string{"default", "auto", "bypassPermissions"}, evidence: "TestRealCLISecretDeliveryAgents/antigravity", level: verifyReal})),
	// 真机门：Grok 1.0.104 的 default 和 auto 在 Linux 上均取到值，上行无明文。
	"grok": withSecretDelivery(newACPAgentRow(acpProfile{
		argv: []string{"agent", "stdio"}, resume: acpResumeSession | acpLoadSession, keyEnv: "XAI_API_KEY",
		factory: []wire.PermissionMode{"auto"},
		permissions: map[wire.PermissionMode]acpPermissionForm{
			wire.PermissionModeAttended: {},
			"auto":                      {kind: wire.PermissionKindAuto, sessionMeta: map[string]any{"autoMode": true}, reach: permissionGuarded},
			"yolo":                      {kind: wire.PermissionKindAllowAll, sessionMeta: map[string]any{"yoloMode": true}, reach: permissionAll},
		},
	}, "https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-pager/docs/user-guide/15-agent-mode.md", acpReportViaHermes),
		secretCheckRecord{os: "linux", permissionModes: []string{"default", "auto"}, evidence: "TestRealCLISecretDeliveryAgents/grok", level: verifyReal}),
	"kiro": newACPAgentRow(acpProfile{
		argv: []string{"acp"}, minVersion: "1.25.0", resume: acpLoadSession, keyEnv: "KIRO_API_KEY",
		permissions: map[wire.PermissionMode]acpPermissionForm{
			wire.PermissionModeAttended: {},
			"approve-for-me":            {kind: wire.PermissionKindAuto, native: "Approve for me", sessionMeta: map[string]any{"kiro": map[string]any{"policyPreset": []string{"approve-for-me"}}}, reach: permissionGuarded},
			"allow-all":                 {kind: wire.PermissionKindAllowAll, sessionMeta: map[string]any{"kiro": map[string]any{"policyPreset": []string{"allow-all"}}}, reach: permissionAll},
		},
	}, "https://kiro.dev/docs/cli/acp/", acpReportViaHermes),
	"hermes": newACPAgentRow(acpProfile{
		// Hermes replays history for both methods. Use load to keep replay in the snapshot.
		argv: []string{"acp"}, resume: acpLoadSession, keyEnv: "DEEPSEEK_API_KEY",
		permissions: map[wire.PermissionMode]acpPermissionForm{
			wire.PermissionModeAttended: {setMode: "default"},
			"accept_edits":              {kind: wire.PermissionKindAcceptEdits, native: "accept_edits", setMode: "accept_edits", reach: permissionEdits},
			"yolo":                      {kind: wire.PermissionKindAllowAll, env: []string{"HERMES_YOLO_MODE=1"}, reach: permissionAll},
		},
	}, "https://hermes-agent.nousresearch.com/docs/user-guide/features/acp",
		verifyNote{capability: "report", form: "acp-session-mcp", source: "TestRealCLI_DSH_MCP/hermes (0.19.0)", level: verifyReal}),
	"prime-agent": newACPAgentRow(acpProfile{
		argv: []string{"--mode", "acp"}, minVersion: "0.10.4", resume: acpLoadSession,
	}, "https://github.com/PrimeIntellect-ai/prime-agent/issues/620", acpReportViaHermes),
	"minimax-code": newACPAgentRow(acpProfile{
		argv: []string{"acp"}, resume: acpResumeSession | acpLoadSession,
		permissionConfigID: "permissionMode",
		factory:            []wire.PermissionMode{"auto"},
		permissions: map[wire.PermissionMode]acpPermissionForm{
			wire.PermissionModeAttended: {setMode: "default"},
			"plan":                      {kind: wire.PermissionKindPlan, native: "plan", setMode: "plan"},
			"auto":                      {kind: wire.PermissionKindAuto, native: "auto", configValue: "auto", reach: permissionGuarded},
			"bypassPermissions":         {kind: wire.PermissionKindAllowAll, native: "bypassPermissions", configValue: "bypassPermissions", reach: permissionAll},
		},
	}, "https://github.com/agentclientprotocol/registry/tree/main/minimax-code", acpReportViaHermes),
	"command-code": newACPAgentRow(acpProfile{
		argv: []string{"acp"}, minVersion: "1.74.0", resume: acpLoadSession, windowsBin: "cmdc",
		factory: []wire.PermissionMode{"bypass", "auto-accept"},
		permissions: map[wire.PermissionMode]acpPermissionForm{
			wire.PermissionModeAttended: {setMode: "default"},
			"bypass":                    {kind: wire.PermissionKindAllowAll, native: "bypass", setMode: "bypass", reach: permissionAll},
			"auto-accept":               {kind: wire.PermissionKindAcceptEdits, native: "auto-accept", setMode: "auto-accept", reach: permissionEdits},
		},
	}, "https://commandcode.ai/docs/acp", acpReportViaHermes),
	"devin": newACPAgentRow(acpProfile{
		argv: []string{"acp"}, minVersion: "2026.4.9-0", resume: acpLoadSession, keyEnv: "WINDSURF_API_KEY",
	}, "https://github.com/agentclientprotocol/registry/tree/main/devin", acpReportViaHermes),
	"qwen-code": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "report", form: "json-flag-mcp", source: "TestRealCLINewVendorConformance/qwen (0.29.2)", level: verifyReal},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"auto", "auto-edit"},
			fileRef:                fileRefBare,
			resumeArgs:             []string{"--resume", "{key}"},
			initialPrompt:          initialPromptForm{transport: promptFlag, flag: "--prompt-interactive", standaloneOnly: true},
			mcpInject:              mcpInjectJSONFlag,
			mcpJSONFlag:            mcpJSONFlag{flag: "--mcp-config"},
			toolsReadyGate:         true,
			reportChannelVerified:  true,
			composerReady: composerReady{
				frame: frameRules, glyphs: []string{">"},
				placeholders:   []string{"Type your message or @path/to/file"},
				placeholderSGR: "\x1b[38;2;108;112;134;49m",
				cursorSuffix:   "\u200b",
			},
			permissionModes: map[string]permissionMode{
				"default":   {},
				"attended":  {kind: wire.PermissionKindAsk, native: "default", args: []string{"--approval-mode", "default"}},
				"plan":      {kind: wire.PermissionKindPlan, native: "plan", args: []string{"--approval-mode", "plan"}},
				"auto-edit": {kind: wire.PermissionKindAcceptEdits, native: "auto-edit", args: []string{"--approval-mode", "auto-edit"}, reach: permissionEdits},
				"auto":      {kind: wire.PermissionKindAuto, native: "auto", args: []string{"--approval-mode", "auto"}, reach: permissionGuarded, minVersion: "0.16.0"},
				"yolo":      {kind: wire.PermissionKindAllowAll, native: "yolo", args: []string{"--approval-mode", "yolo"}, reach: permissionAll},
			},
		},
		headless: &headlessSpec{
			oneShot:     &headlessOneShot{promptVia: headlessPromptStdin, outputArgs: []string{"--output-format", "json"}},
			resultShape: resultJSONList,
			permissions: map[string]headlessPermissionForm{
				headlessPermissionReadOnly:       {args: []string{"--approval-mode", "plan"}},
				headlessPermissionWorkspaceWrite: {args: []string{"--approval-mode", "auto-edit"}},
				headlessPermissionFullAccess:     {args: []string{"--approval-mode", "yolo"}},
			},
		},
	},
	"openclaude": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "report", form: "json-flag-mcp", source: "https://github.com/Twigpine/openclaude/blob/main/src/main.tsx", representative: "qwen-code", level: verifyViaRepresentative},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"auto", "acceptEdits"},
			fileRef:                fileRefBare,
			dictatedIDArgs:         []string{"--session-id", "{key}"},
			resumeArgs:             []string{"--resume", "{key}"},
			initialPrompt:          initialPromptForm{transport: promptArgv, standaloneOnly: true},
			mcpInject:              mcpInjectJSONFlag,
			mcpJSONFlag:            mcpJSONFlag{flag: "--mcp-config", strict: true},
			toolsReadyGate:         true,
			reportChannelVerified:  true,
			permissionModes: map[string]permissionMode{
				"auto":              {kind: wire.PermissionKindAuto, native: "auto", args: []string{"--permission-mode", "auto"}, reach: permissionGuarded},
				"bypassPermissions": {kind: wire.PermissionKindAllowAll, native: "bypassPermissions", args: []string{"--permission-mode", "bypassPermissions"}, reach: permissionAll},
				"default":           {},
				"attended":          {kind: wire.PermissionKindAsk, native: "default", args: []string{"--permission-mode", "default"}},
				"plan":              {kind: wire.PermissionKindPlan, native: "plan", args: []string{"--permission-mode", "plan"}},
				"acceptEdits":       {kind: wire.PermissionKindAcceptEdits, native: "acceptEdits", args: []string{"--permission-mode", "acceptEdits"}, reach: permissionEdits},
			},
		},
		headless: &headlessSpec{
			oneShot:     &headlessOneShot{args: []string{"--print"}, outputArgs: []string{"--output-format", "json"}},
			resultShape: resultClaudeJSON,
			permissions: map[string]headlessPermissionForm{
				headlessPermissionReadOnly:       {args: []string{"--permission-mode", "plan"}},
				headlessPermissionWorkspaceWrite: {args: []string{"--permission-mode", "acceptEdits"}},
				headlessPermissionFullAccess:     {args: []string{"--dangerously-skip-permissions"}},
			},
		},
	},
	"auggie": {
		nativeApproval: nativeApprovalAsks,
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "report", form: "json-flag-mcp", source: "https://docs.augmentcode.com/cli/integrations#mcp-overrides", representative: "qwen-code", level: verifyViaRepresentative},
		},
		tty: ttySpec{
			permissionModes:       map[string]permissionMode{"default": {}},
			fileRef:               fileRefBare,
			initialPrompt:         initialPromptForm{transport: promptArgv, standaloneOnly: true},
			mcpInject:             mcpInjectJSONFlag,
			mcpJSONFlag:           mcpJSONFlag{flag: "--mcp-config"},
			toolsReadyGate:        true,
			reportChannelVerified: true,
		},
		headless: &headlessSpec{oneShot: &headlessOneShot{args: []string{"--print", "--mode", "json"}}},
	},
	"amp": {
		nativeApproval: nativeApprovalNoPrompt,
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "report", form: "json-flag-mcp", source: "https://ampcode.com/docs/cli/execute-mode", representative: "qwen-code", level: verifyViaRepresentative},
		},
		tty: ttySpec{
			permissionModes:       map[string]permissionMode{"default": {}},
			fileRef:               fileRefBare,
			resumeArgs:            []string{"threads", "continue", "{key}"},
			mcpInject:             mcpInjectJSONFlag,
			mcpJSONFlag:           mcpJSONFlag{flag: "--mcp-config", inline: true},
			toolsReadyGate:        true,
			reportChannelVerified: true,
		},
		headless: &headlessSpec{oneShot: &headlessOneShot{args: []string{"--execute"}, promptVia: headlessPromptStdin}},
	},
	// Claude Code：单 Esc 中断当前轮。双 Esc 会打开 rewind，因此不补发 Esc。
	// 续接时，初次启动传 --session-id <uuid>，重挂传 --resume <uuid>。
	// 转录记录以 JSONL 增量写入 ~/.claude/projects/*/<sid>.jsonl。恢复时以指定会话的
	// 转录文件存在且非空为依据，因为某些 CLI 的 /exit 可能在记录已落盘后返回非零。
	// 文件缺失且会话异常退出时拒绝恢复（见 contextPersistedForRecord 和 ptySession.cleanExit）。
	// resumeRestoresContext 为 false，daemon 在重启时不自动重挂这类会话。
	// 用户主动恢复正常退出的会话时，另由 recordResumable 判断。
	"claude-code": {
		loginCommand: &wire.AgentLogin{Where: wire.AgentLoginWhereTUI, Command: "/login"},
		account: accountSpec{
			sayHiReason:     wire.AgentSayHiReasonBillingRisk,
			quotaTTYEnv:     []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN"},
			quotaTTYAliases: []string{"claude code"},
		},
		models: modelsSpec{
			autoRead:  true,
			effortEnv: "CLAUDE_CODE_EFFORT_LEVEL",
			help: &helpListPatterns{
				efforts: &helpListPattern{re: regexp.MustCompile(`(?s)--effort <level>.{0,200}?\(([^)]*)\)`)},
			},
		},
		verified: []verifyNote{
			{capability: "conv-page", form: wire.ConvFeaturePageV1, source: "TestRealCLIClaudeNewSessionThreeMessages; TestRealCLIClaudeQuestionCardAnswersTwoQuestions", level: verifyReal},
			{capability: "draft-stash", form: "ctrl+s", source: "TestRealCLIClaudeDeliveryPreservesDraft; TestRealCLIDeliveryTxClaudeCode/long_user_paste_restored_in_full", level: verifyReal},
		},
		flagGates: []flagGate{
			{arg: "--mcp-config", takesValue: true, unapplied: "kite_tools", refused: []*regexp.Regexp{unknownClaudeFlag, managedClaudeFlag}},
			{arg: "--effort", takesValue: true, unapplied: "effort", refused: []*regexp.Regexp{unknownClaudeFlag}},
			{arg: "--model", takesValue: true, unapplied: "model", refused: []*regexp.Regexp{unknownClaudeFlag}},
			{arg: "--json-schema", takesValue: true, unapplied: "schema", refused: []*regexp.Regexp{unknownClaudeFlag}},
		},
		// 密钥交付只认「智能体 × 系统 × 权限档 × 版本」的真机核对记录（G1）。全部放行档只在
		// Linux 上核过（Claude Code 2.1.358）；plan / dontAsk，以及 macOS 的全部放行档没有记录，
		// 即不开放。
		secretDelivery: []secretCheckRecord{
			{os: "linux", permissionModes: []string{"default", "attended", "manual", "auto", "acceptEdits"},
				evidence: "TestRealCLIThreeImmediateMessagesDuringClaudeTurn", level: verifyReal},
			{os: "linux", permissionModes: []string{"bypassPermissions"},
				evidence: "TestRealCLISecretDeliveryAgents/claude-code", level: verifyReal},
			{os: "darwin", permissionModes: []string{"default", "attended", "manual", "auto", "acceptEdits"},
				evidence: "TestRealCLIThreeImmediateMessagesDuringClaudeTurn", level: verifyReal},
		},
		readOnlyWork:   true,
		nativeDelivery: wire.DeliveredOnRecord,
		carrier:        carrierClaudeTx,
		tty: ttySpec{
			factoryPermissionChain: []string{"auto", "acceptEdits"},
			programStatus: programStatusSpec{
				query: true, minVersion: "2.1.335", app: "claude-code",
				states: []string{"idle", "working", "blocked"}, kinds: []string{"permission"},
			},
			reportChannelVerified: true,
			attachment:            imagePasteAttachmentSpec,
			modelForm:             claudeTTYModel,
			effortForm:            claudeTTYEffort,
			login: agentLoginSpec{
				hint: loginHintClaudeCode, reportStatus: true,
				credentialDir: claudeConfigDir, credentialFile: ".credentials.json",
				apiKeyEnvs: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}, settings: claudeAuthSettingsFiles,
			},
			hooks: tuiHookSpec{style: hookSettingsArg, events: tuiHookEvents{
				stop: "Stop", notification: "Notification", authOK: "auth_success",
				blockedPermission: "PermissionRequest", blockedQuestion: "PreToolUse",
				preCompact: "PreCompact", stopFailure: "StopFailure", promptSubmit: "UserPromptSubmit",
			}},
			outcomeShape:      shapeClaude,
			hookInterject:     true,
			convSignalSources: []string{"vendor-hook"},
			composerReady:     composerReady{glyphs: []string{"❯"}, frame: frameRules},
			joinsRunningTurn:  true,
			interruptBytes:    []byte{0x1b}, fileRef: fileRefBare,
			eraseInputKeys: []string{"\x7f"},
			draftStashKey:  keyCtrlS,
			dictatedIDArgs: []string{"--session-id", "{key}"},
			resumeArgs:     []string{"--resume", "{key}"},
			// Claude Code 用 --mcp-config <临时文件> 注入 Kite MCP 服务。会话结束时清理临时文件。
			mcpInject: mcpInjectClaudeConfigFile,
			// Claude Code 官方环境变量：MCP_TOOL_TIMEOUT = 工具调用超时（ms）、MCP_TIMEOUT = server 启动超时（ms）。
			// 逐会话注入，不写用户全局设置。
			mcpToolTimeoutEnv:    []string{"MCP_TOOL_TIMEOUT"},
			mcpStartupTimeoutEnv: []string{"MCP_TIMEOUT"},
			// `claude [options] [prompt]`：带 prompt 启动仍是交互 TUI，首条已提交（2026-08-07 本机 2.1.224 实测）。
			initialPrompt: initialPromptForm{transport: promptArgv, separator: initialPromptArgSeparator},
			// User decision on November 4. Keep this existing Claude behavior scoped to this row.
			legacyWorkspaceTrust: true,
			// 单行长文本也明确粘贴（追加-3）：不套粘贴标记时 TUI 一次读到「正文 + \r」，会把 \r 当成换行，
			// 文字留在输入框里（10-13 实撞 6 次）。仍服从终端当前的 ?2004 状态。
			promptSingleLinePaste: true,
			// 对话里的 `!命令`：Claude 2.1.328 整段粘贴也进 bash 模式并运行（真机，记录里是 <bash-input>）。
			shellInput: shellInputPasteWhole,
			// Empty/default preserves Claude's native conservative behavior. Claude Code 2.1.217
			// names its explicit conservative interactive profile "manual" (the historical
			// "default" parser value is no longer accepted); auto remains opt-in only.
			permissionModes: map[string]permissionMode{
				"default":     {},
				"attended":    {kind: wire.PermissionKindAsk, native: "manual", args: []string{"--permission-mode", "manual"}},
				"manual":      {kind: wire.PermissionKindAsk, native: "manual", args: []string{"--permission-mode", "manual"}},
				"auto":        {kind: wire.PermissionKindAuto, native: "auto", args: []string{"--permission-mode", "auto"}, reach: permissionGuarded},
				"acceptEdits": {kind: wire.PermissionKindAcceptEdits, native: "acceptEdits", args: []string{"--permission-mode", "acceptEdits"}, reach: permissionEdits},
				"plan":        {kind: wire.PermissionKindPlan, native: "plan", args: []string{"--permission-mode", "plan"}},
				// dontAsk 只放行预先批准的工具，官方不把它排进 TUI 的档位切换循环，只能显式指定。
				"dontAsk":           {kind: wire.PermissionKindNoPrompt, native: "dontAsk", args: []string{"--permission-mode", "dontAsk"}},
				"bypassPermissions": {kind: wire.PermissionKindAllowAll, native: "bypassPermissions", args: []string{"--permission-mode", "bypassPermissions"}},
			},
		},
		headless: &headlessSpec{
			phaseShape:      headlessPhaseClaude,
			unattendedWrite: true,
			stream:          headlessStreamClaude,
			toolArgs:        headlessToolsClaude,
			oneShot:         &headlessOneShot{args: []string{"-p"}, outputArgs: []string{"--output-format", "json"}},
			resultShape:     resultClaudeJSON,
			reportsCostUSD:  true,
			minimalArgs: []string{
				"--safe-mode", "--tools", "", "--strict-mcp-config",
				"--mcp-config", `{"mcpServers":{}}`,
				"--setting-sources", "", "--settings", `{"disableAllHooks":true}`, "--no-session-persistence",
			},
			// 只读档和领队档都使用 auto。plan 档会等待人工退出计划模式，
			// 也会拒绝 MCP 调用，因此无法在无人值守时调用 request_review。
			// auto 档允许调用 MCP 和运行只读命令。危险动作由分类器拒绝，
			// 无需等待人工审批。
			//
			// ⚠️ 代价说准：auto **允许写**，所以 claude 上的「只读」是尽力而为，不是强制。
			// 做不到就如实说（readOnlyBestEffort → UnappliedOptions），不假装生效。
			readOnlyBestEffort: true,
			permissions: map[string]headlessPermissionForm{
				// 读文件与联网搜索，不开读网页：无人值守时能读文件又能访问任意网址，内容可能被带出去。
				// 搜索在一次性调用里要另行放行。
				headlessPermissionAutomation: {args: []string{"--tools", "Read,Glob,Grep,WebSearch", "--allowedTools", "WebSearch"}},
				// Linux 实测（2.1.357）：建、改、删全程不询问。
				headlessPermissionAutomationWrite: {args: []string{"--dangerously-skip-permissions"}},
				headlessPermissionReadOnly:        {args: []string{"--permission-mode", "auto"}},
				// acceptEdits 会自动放行 Edit 和 Write，但 Bash 命令仍需审批。
				// 无人值守任务使用该档时无法完成需要 shell 的工作。
				//
				// 为什么不改成更严或换个中间档：claude **没有**与 codex `-s workspace-write`
				// 等价的东西。codex 那个是进程级沙箱（OS 层限制可写路径与网络），claude 的档
				// 全是工具层策略判断，表达不了「工作区内随便动、工作区外不许动」。
				// 找等价档这条路走不通。
				//
				// 所以边界**不放在这里**：relay 派发前校验动作面（`unattendedScopeGate`）、
				// 关键变更强制停到人、全链路审计留痕。CLI 的档位退居最后一道，不再是第一道。
				//
				// ⚠️ **这一步的真实代价，说准**：claude 没有 OS 级沙箱。
				// `canonicalWorkspaceForCommand` 是**启动前**的路径校验（工作区必须在授权范围内），
				// `cmd.Dir` 只是进程起点——这一档下它**确实能写工作区之外**。
				// 别把这两件事说成「限定了 cwd 所以安全」，那是假的。
				//
				// 兜住它的是另外三样：① 关键变更（合并 / 发布 / 生产投放 / 凭据 / 破坏性）
				// 任何档位都跳不过、必须停到人；② 工单本身声明的动作面被派发前校验；
				// ③ 全链路审计。codex 不在此列——它的 `-s workspace-write` 是进程级沙箱，
				// 边界由 OS 保证，比这条路径硬。
				//
				// 用 `--permission-mode bypassPermissions` 而不是 `--dangerously-skip-permissions`：
				// 前者是 `--permission-mode` 上的一个档，与其余三档同形；后者留给 fullAccess，
				// 两档在 argv 上仍分得开。
				headlessPermissionWorkspaceWrite: {args: []string{"--permission-mode", "bypassPermissions"}},
				headlessPermissionFullAccess:     {args: []string{"--dangerously-skip-permissions"}},
				// 2026-08-23 真机核实（2.1.241）：auto 档下 MCP 工具调得动、只读命令跑得了，
				// 危险动作被它自己的 classifier 当场拒而**不是挂起等审批**。
				// plan 档做不到第一条（见 headlessPermissionLead 的注释），所以领队不能用 plan。
				headlessPermissionLead: {args: []string{"--permission-mode", "auto"}},
			},
			// --json-schema 接收 JSON schema 原文。传文件路径会被当作 JSON 解析并导致启动失败。
			schemaArg:    "--json-schema",
			schemaByFile: false,
			// 2026-08-20 本机核实（claude 2.1.238 `--help`）：
			//   --model <model>   别名（opus / sonnet / fable）或全名（claude-fable-5）
			//   --effort <level>  low, medium, high, xhigh, max
			modelForm:  headlessOptionForm{flag: "--model"},
			effortForm: headlessOptionForm{flag: "--effort", values: []string{"low", "medium", "high", "xhigh", "max"}},
		},
	},
	// Codex 的交互界面用单次 Esc 中断当前轮，会话保持运行。
	// 续接（块 B）：会话实时落盘 ~/.codex/sessions/.../rollout-*-<uuid>.jsonl，`codex resume <uuid>` 重挂。
	// 启动不可指定 id（uuid 由 codex 分配在落盘文件名），故无 dictatedIDArgs；Kite 注入进程唯一
	// originator，再从 session_meta 精确回填 resumeKey。
	"codex": {
		loginCommand: &wire.AgentLogin{Where: wire.AgentLoginWhereShell, Command: "codex login"},
		verified: []verifyNote{
			{capability: "conv-page", form: wire.ConvFeaturePageV1, source: "TestRealCLICodexNewSessionThreeMessages", level: verifyReal},
		},
		account: accountSpec{
			quotaProcessEnv: []string{"CODEX_HOME", "OPENAI_API_KEY", "CODEX_ACCESS_TOKEN"},
		},
		models: modelsSpec{
			autoRead: true,
		},
		flagGates: []flagGate{
			{arg: "--model", takesValue: true, unapplied: "model", refused: []*regexp.Regexp{unexpectedCodexFlag}},
			// codex-rs/exec/src/cli.rs adds output_schema in rust-v0.41.0.
			{arg: "--output-schema", minVersion: "0.41.0", takesValue: true, unapplied: "schema", refused: []*regexp.Regexp{unexpectedCodexFlag}},
		},
		imageGenerate: true,
		readOnlyWork:  true,
		// 真机门：fullAccess 从对话里取到值且上行无明文（T1/T2）；auto（未指定档时的出厂档）的沙箱
		// 挡住本机 socket，智能体按 D4 为这一条命令申请越过沙箱后取到值（T1/T3）。Linux 与 macOS
		// 各自实跑。其余档未核对，不写记录。
		secretDelivery: []secretCheckRecord{
			{os: "linux", permissionModes: []string{"fullAccess"}, evidence: "TestRealCLISecretDeliveryAgents/codex/fullAccess", level: verifyReal},
			{os: "linux", permissionModes: []string{"auto"}, evidence: "TestRealCLISecretDeliveryAgents/codex/auto", level: verifyReal},
			{os: "darwin", permissionModes: []string{"fullAccess"}, evidence: "TestRealCLISecretDeliveryAgents/codex/fullAccess", level: verifyReal},
			{os: "darwin", permissionModes: []string{"auto"}, evidence: "TestRealCLISecretDeliveryAgents/codex/auto", level: verifyReal},
		},
		nativeDelivery: wire.DeliveredOnRecord,
		carrier:        carrierCodexProto,
		tty: ttySpec{
			factoryPermissionChain: []string{"auto"},
			reportChannelVerified:  true,
			attachment:             imagePasteAttachmentSpec,
			modelForm:              codexTTYModel,
			effortForm:             codexTTYEffort,
			login:                  agentLoginSpec{hint: loginHintCodex, credentialDir: codexHomeDir, credentialFile: "auth.json", apiKeyEnvs: []string{"OPENAI_API_KEY"}},
			resumeKeyScan:          scanCodexRollout,
			convSignalSources:      []string{codexAppServerSource},
			composerReady:          composerReady{glyphs: []string{"›"}, startupMarkers: []string{"waiting for startup"}},
			remoteClipboard:        true,
			nativeSelectionCopy:    true,
			interruptBytes:         []byte{0x1b}, fileRef: fileRefBare,
			resumeArgs: []string{"resume", "{key}"},
			// Codex 实时保存会话，daemon 重启后可以用 codex resume <uuid> 恢复上下文。
			resumeRestoresContext: true,
			// Codex 用 -c 覆盖 mcp_servers 下服务的 command 和 args 键，不写入 ~/.codex/config.toml。
			mcpInject: mcpInjectCodexCLIOverride,
			// [F 批]：抑制启动更新弹窗（key 为 codex 官方配置项）——headless 委派与真 TUI 共用同一常量。
			startupArgs: []string{"-c", codexNoUpdateCheck},
			// 消息与首条任务都经官方接口送出（codex_proto_deliver.go），不再敲进终端输入框：
			// 不挂启动参数、不需要粘贴/回车节拍、不需要擦输入框。
			// 权限档（Codex 0.144.6 + 官方 config reference 核对）：
			//   - Approve for me / 设置里的 Auto-review 不是 `approval_policy=never`；它是
			//     on-request + workspace-write，并把顶层及 Apps/MCP reviewer 都设为 auto_review。
			//   - Ask for approval 显式设 reviewer=user，避免用户全局配置残留 auto_review 污染本次选择。
			// flag 置于 `codex` 与 `codex resume` 两路之前都接受；default=无参数，由出厂链挑 auto。
			permissionModes: map[string]permissionMode{
				"default":  {},
				"attended": {kind: wire.PermissionKindAsk, native: "Ask for approval", args: []string{"-a", "on-request", "-s", "workspace-write", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}},
				"manual":   {kind: wire.PermissionKindAsk, native: "Ask for approval", args: []string{"-a", "on-request", "-s", "workspace-write", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}},
				"auto":     {kind: wire.PermissionKindAuto, native: "Approve for me", limits: []string{wire.PermissionLimitSandboxKept}, args: []string{"-a", "on-request", "-s", "workspace-write", "-c", "approvals_reviewer='auto_review'", "-c", "apps._default.approvals_reviewer='auto_review'"}, reach: permissionGuarded},
				"plan":     {kind: wire.PermissionKindReadOnly, native: "Read-only", strictProjectTrust: true, args: []string{"-s", "read-only", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}},
				"yolo":     {kind: wire.PermissionKindAllowAll, native: "Full access", args: []string{"-a", "never", "-s", "danger-full-access"}},
				// 兼容 Kite 旧档名 plan/yolo；UI 只展示官方当前名称。
				"readOnly":   {kind: wire.PermissionKindReadOnly, native: "Read-only", strictProjectTrust: true, args: []string{"-s", "read-only", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}},
				"fullAccess": {kind: wire.PermissionKindAllowAll, native: "Full access", args: []string{"-a", "never", "-s", "danger-full-access"}},
			},
		},
		headless: &headlessSpec{
			phaseShape:      headlessPhaseCodex,
			unattendedWrite: true,
			stream:          headlessStreamCodex,
			toolArgs:        headlessToolsCodex,
			stall:           4 * time.Minute,
			// Read the prompt from stdin so long inputs stay within the argument limit.
			oneShot: &headlessOneShot{
				args:      []string{"-c", codexNoUpdateCheck, "exec", "--skip-git-repo-check"},
				promptVia: headlessPromptStdin,
				stdinArgs: []string{"-"},
			},
			minimalArgs: []string{"--ignore-user-config", "--ignore-rules"},
			minimalGlobalArgs: []string{
				"--disable", "hooks", "--disable", "plugins", "--disable", "remote_plugin",
				"--disable", "multi_agent", "--disable", "apps", "--disable", "browser_use",
				"--disable", "browser_use_external", "--disable", "computer_use",
				"--disable", "image_generation", "--disable", "shell_tool", "--disable", "unified_exec",
			},
			permissions: map[string]headlessPermissionForm{
				headlessPermissionReadOnly: {args: []string{"-s", "read-only"}},
				// 可写档放开联网（用户 2026-11-06：「Codex 无人值守执行体 允许联网」）。0.166 的
				// workspace-write 沙箱默认断网，连域名都解析不了：拉依赖、查文档、访问远端一律失败。
				// 2026-11-06 本机核实（codex-cli 0.166.0）：不带时 `getent hosts github.com` 无输出，
				// 带 `-c sandbox_workspace_write.network_access=true` 解析成功。只读档不变。
				headlessPermissionWorkspaceWrite: {args: []string{"-s", "workspace-write", "-c", "sandbox_workspace_write.network_access=true"}},
				headlessPermissionFullAccess:     {args: []string{"--dangerously-bypass-approvals-and-sandbox"}},
				// 2026-08-23 真机核实（0.145.0）：read-only 沙箱下 MCP 工具照常调得动
				//（stderr 里能看到 `mcp: kite/… (completed)`），只读命令也跑得了。
				// 这一家不必为领队换档。
				headlessPermissionLead: {args: []string{"-s", "read-only"}},
			},
			schemaArg:    "--output-schema",
			schemaByFile: true,
			// 2026-08-20 本机核实（codex 0.145.0）：两项都走**全局** `-c key=value` 配置覆盖。
			//
			//	模型     `-c model=<name>`                  —— `codex --help` 的官方例子就是 `-c model="o3"`
			//	思考深度 `-c model_reasoning_effort=<level>` —— 键名由本机 ~/.codex/config.toml 实证
			//	                                             （`model_reasoning_effort = "xhigh"`）
			//
			// 🔴 不用 `-m/--model`：那个 flag 只存在于 `exec` **子命令**上（`codex --help` 的全局
			// Options 里只有 `-c`），而我们的 argv 是「全局参数前置 + exec 在后」——放前面会被当成
			// 未知全局参数。走 `-c` 则与既有的 codexNoUpdateCheck 同位置，位置绝对安全。
			//
			// ✅ 2026-08-20 真机门实测生效：`-c model=gpt-5.1-codex -c model_reasoning_effort=low`
			// 跑起来后 codex 自己打印的运行头部就是 `model: gpt-5.1-codex` / `reasoning effort: low`。
			//
			// ✅ 2026-08-22 本机核实取值域（codex-cli 0.145.0）：传一个非法值跑一次 exec，
			// 服务端把合法枚举原样报了回来——
			//   `[reasoning.effort] [invalid_enum_value] Invalid value: 'bogus'.
			//    Supported values are: 'none', 'minimal', 'low', 'medium', 'high', 'xhigh', and 'max'.`
			// 这是**核实**不是猜：来源是服务端自己的枚举，比 CLI 侧的说明更权威。
			//
			// 🔴 白名单挡的只是「完全不在全集里的值」。某个具体模型可能不支持其中某一档，
			// 那时服务端会拒——那是诚实的失败，仍旧比我们提前猜要好。
			//
			// 模型取值域仍不设白名单：它随账号与 CLI 升级变化，自己维护一张表第二天就过时。
			modelForm: headlessOptionForm{configKey: "model"},
			effortForm: headlessOptionForm{
				configKey: "model_reasoning_effort",
				values:    []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"},
			},
			// `-s` / `-c` 是全局参数（缺项即全局），`--output-schema` 与 `--json` 属于 exec
			// 子命令。这两条早有真机证据：前者见 remoteAgentArgv 里 "Keep every global -c
			// override before the exec subcommand" 那段，后者见 headlessStreamArgs。
			argAnchors: map[string]string{
				headlessArgSchema: "exec",
				headlessArgStream: "exec",
				// --ignore-user-config / --ignore-rules are exec options, including
				// on Codex 0.141.0–0.159.2 (real parser probes, 2026-10-06).
				headlessArgContext: "exec",
			},
		},
	},
	// CodeBuddy Code 用 codebuddy 进入交互式 REPL。单 Esc
	// 中断采用安全默认。官网明确支持逐进程 `--mcp-config <file>`、`--settings <json>`、Stop /
	// Notification hooks 与 `--permission-mode`，所以复用 Claude 形状的临时 MCP/完成事件注入，但
	// 配置文件与参数都只作用于当前进程，不写 ~/.codebuddy。会话恢复虽有 `--resume <id>`，Kite 目前
	// 尚无已核实的 session id 回扫契约，故先不冒充可恢复。
	"codebuddy": {
		account: accountSpec{quotaUnsupported: "codebuddy_account_quota_not_exported"},
		models: modelsSpec{
			help: &helpListPatterns{
				models:  &helpListPattern{re: regexp.MustCompile(`(?s)--model <model>.{0,400}?Currently supported:\s*\(([^)]*)\)`)},
				efforts: &helpListPattern{re: regexp.MustCompile(`(?s)--effort <level>.{0,200}?\(([^)]*)\)`)},
			},
		},
		readOnlyWork: true,
		carrier:      carrierPTY,
		ttyOnly:      true,
		bin:          agentBinProfile{windowsUserDir: "codebuddy/bin", windowsPrivateDir: "codebuddy", windowsPrivateBins: []string{"codebuddy", "cbc"}},
		tty: ttySpec{
			factoryPermissionChain: []string{"auto", "acceptEdits"},
			reportChannelVerified:  true,
			hooks:                  tuiHookSpec{style: hookSettingsArg, events: tuiHookEvents{stop: "Stop", notification: "Notification"}},
			outcomeShape:           shapeClaude,
			interruptBytes:         []byte{0x1b}, fileRef: fileRefBare,
			mcpInject: mcpInjectClaudeConfigFile,
			permissionModes: map[string]permissionMode{
				"default":           {},
				"attended":          {kind: wire.PermissionKindAsk, native: "default", args: []string{"--permission-mode", "default"}},
				"acceptEdits":       {kind: wire.PermissionKindAcceptEdits, native: "acceptEdits", args: []string{"--permission-mode", "acceptEdits"}, reach: permissionEdits},
				"auto":              {kind: wire.PermissionKindAuto, native: "auto", args: []string{"--permission-mode", "auto"}, reach: permissionGuarded},
				"dontAsk":           {kind: wire.PermissionKindNoPrompt, native: "dontAsk", args: []string{"--permission-mode", "dontAsk"}},
				"plan":              {kind: wire.PermissionKindPlan, native: "plan", args: []string{"--permission-mode", "plan"}},
				"bypassPermissions": {kind: wire.PermissionKindAllowAll, native: "bypassPermissions", args: []string{"--permission-mode", "bypassPermissions"}},
			},
		},
		headless: &headlessSpec{
			oneShot:     &headlessOneShot{args: []string{"-p"}, outputArgs: []string{"--output-format", "json"}},
			resultShape: resultCodeBuddyJSON,
			minimalArgs: []string{
				"--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
				"--setting-sources", "", "--settings", `{"disableAllHooks":true}`,
				"--agents", `{}`, "--no-session-persistence",
			},
			permissions: map[string]headlessPermissionForm{
				headlessPermissionReadOnly: {args: []string{"--permission-mode", "plan"}},
				// CodeBuddy 的 acceptEdits 与 Claude Code 档位同名。后者只放行编辑工具，Bash 仍需审批。
				// CodeBuddy 的 Bash 行为仍需独立核实。
				//
				// 调整此档位前，可在 TestRealCLIWorkerScopeCanRunCommands 中
				// 验证 CodeBuddy 是否能执行命令并创建 .git 目录。
				headlessPermissionWorkspaceWrite: {args: []string{"--permission-mode", "acceptEdits"}},
				headlessPermissionFullAccess:     {args: []string{"-y"}},
			},
			// --json-schema 接收 JSON schema 原文。可用 --help 查看输入格式。
			schemaArg:    "--json-schema",
			schemaByFile: false,
			// 2026-08-20 本机核实（codebuddy 2.137.1 `--help`）：
			//   --model <model>  白名单模型 ID（hy3 / glm-5.3 / minimax-m3 / kimi-k3-1 / deepseek-v4-pro …）
			//   --effort <level> minimal, low, medium, high, xhigh, max
			// 模型 ID 是它自己那套，与 claude 的别名完全不同——这正是「不在 Go 侧认识取值」的理由。
			modelForm:  headlessOptionForm{flag: "--model"},
			effortForm: headlessOptionForm{flag: "--effort", values: []string{"minimal", "low", "medium", "high", "xhigh", "max"}},
		},
	},
	// TRAE 的可执行文件是 trae-cli，交互入口为 trae-cli interactive。
	// 不再把历史 bytedance/trae-agent 的 `--console-type rich` / trajectory 参数带给新二进制。
	// 当前公开资料尚未给出不污染用户全局的临时 MCP、恢复 ID 与权限档契约，故只登记最小安全 TUI：
	// 单 Esc、裸路径、无伪恢复、无临时 MCP；登录/订阅沿用用户自己的 TRAE CLI 状态。
	"trae": {
		account:      accountSpec{quotaUnsupported: "trae_account_quota_not_exported", quotaReason: wire.AgentQuotaReasonNoUnifiedQuota},
		readOnlyWork: true,
		carrier:      carrierPTY,
		ttyOnly:      true,
		bin: agentBinProfile{
			windowsUserDir: "trae-cli/bin",
			unixPrivateBin: "trae-cli", unixPrivateDir: "trae-cli", useXDGData: true,
			windowsPrivateDir: "trae-cli", windowsPrivateBins: []string{"trae-cli", "traecli", "trae-agent", "ta"},
		},
		tty: ttySpec{
			hooks:          tuiHookSpec{skipInjection: true},
			baseArgs:       []string{"interactive"},
			interruptBytes: []byte{0x1b}, fileRef: fileRefBare,
			permissionModes: map[string]permissionMode{"default": {}, "attended": {}},
		},
		headless: &headlessSpec{
			oneShot: &headlessOneShot{args: []string{"exec"}},
			// 矩阵里 trae 只有「文档核实」等级，且没有已核实的权限档写法——不瞎给一个可能把权限
			// 放开的参数。缺档时调用会被明确拒绝，而不是悄悄用原生默认跑起来。
			//
			// ⚠️ schema 取值形态**仍未真机核实**（本机无 trae CLI）：这里按与 codex 同名同源的
			// `--output-schema <FILE>` 当文件传。claude / codebuddy 的教训是「同名参数各家取值形态
			// 未必一样」，所以真机核实前不要把这一条当作已知事实。缺权限档时它本就跑不起来。
			schemaArg:    "--output-schema",
			schemaByFile: true,
			// 与 codex 同构：`exec` 是子命令，schema 属于它。trae 没有已核实的权限档，
			// 缺档时调用会被明确拒绝，所以 permission 的位置问题在这一家还不成立。
			argAnchors: map[string]string{headlessArgSchema: "exec"},
		},
	},
	// GitHub Copilot CLI（可执行文件 copilot，npm 包 @github/copilot）提供交互式终端界面。
	// interruptFlush=true：官方文档明确「**Double Esc** 取消在途工作（防误触）」——与 kite 的「Esc→停顿→Esc」
	// 冲刷序列语义吻合，单 Esc 不足以取消当前 turn。fileRef 暂用**裸路径**（`@` 在交互 TUI 触发文件选择菜单、
	// 不适合程序化注入；裸路径是否被 copilot 识别**待真机核实**）。resume（`--resume` / `/resume`）与 MCP 注入
	// 契约**待真机核实**故先不登记（resumeArgs 空 = 不冒充续接；mcpInject 零值 = 不注入，诚实降级，红线 G1）。
	// 计费：走用户 GitHub Copilot 订阅（不注入 key、不覆盖 HOME，与订阅计费红线相容）。
	"copilot": {
		account: accountSpec{
			quotaProcessEnv: []string{"COPILOT_HOME", "COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "GH_HOST", "COPILOT_GH_HOST"},
			quotaTTYEnv:     []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "GH_HOST", "COPILOT_GH_HOST"},
			quotaTTYAliases: []string{"github copilot cli", "github-copilot-cli"},
		},
		models: modelsSpec{
			help: &helpListPatterns{
				efforts: &helpListPattern{re: regexp.MustCompile(`(?s)--reasoning-effort <level>.{0,200}?choices:\s*([^)]*)\)`)},
			},
		},
		readOnlyWork: true,
		carrier:      carrierPTY,
		ttyOnly:      true,
		tty: ttySpec{
			factoryPermissionChain: []string{"autopilot", "allow-all-tools"},
			hooks:                  tuiHookSpec{style: hookPluginDir},
			outcomeShape:           shapeCopilot,
			interruptBytes:         []byte{0x1b}, interruptFlush: true, fileRef: fileRefBare,
			// 权限档（本机实测 `--allow-all-tools` / `--allow-all`）。default=无 flag 原生默认。
			permissionModes: map[string]permissionMode{
				"default":         {},
				"attended":        {},
				"allow-all-tools": {native: "--allow-all-tools", args: []string{"--allow-all-tools"}, reach: permissionGuarded},
				"allow-all":       {kind: wire.PermissionKindAllowAll, native: "--allow-all", args: []string{"--allow-all"}},
				// autopilot = 官方「自主跑完多步」模式。官方同时明确：不给工具权限时它会自动拒绝需批准的
				// 工具、多半干不完活，故这一档连同 --allow-all-tools 一起给（不含 paths/urls 全放行）。
				"autopilot": {native: "--autopilot", args: []string{"--autopilot", "--allow-all-tools"}, reach: permissionGuarded},
			},
		},
		headless: &headlessSpec{
			// The GitHub CLI reference uses piped prompts without -p.
			oneShot:     &headlessOneShot{promptFlag: "-p", promptVia: headlessPromptStdin},
			resultShape: resultCopilotBanner,
			minimalArgs: []string{
				"--no-custom-instructions", "--disable-builtin-mcps", "--available-tools=",
				"--no-bash-env", "--no-experimental", "--no-remote", "--no-remote-export",
			},
			// Copilot CLI 1.0.80 的 -p <text> --mode plan 可正常退出，
			// **stdout 只有答复本身**，用量统计与 resume 提示都在 stderr——结果通道干净，
			// 无结构化输出参数，形状由 relay 侧自校验与重试保证。
			permissions: map[string]headlessPermissionForm{
				headlessPermissionReadOnly:       {args: []string{"--mode", "plan"}},
				headlessPermissionWorkspaceWrite: {args: []string{"--allow-tool", "write"}},
				headlessPermissionFullAccess:     {args: []string{"--allow-all"}},
				// Linux 实测（1.0.120）：建、改、删全程不询问。
				headlessPermissionAutomationWrite: {args: []string{"--allow-all"}},
			},
			// 2026-08-20 本机核实（copilot 1.0.80 `--help` + 真机门实跑）：
			//   --model <model>                      也接受 'auto'
			//   --effort, --reasoning-effort <level> none, minimal, low, medium, high, xhigh, max
			//
			// 🔴 真机发现的组合约束：`--model auto` 与 `--effort` **互斥**——
			//   Error: Model "auto" does not support reasoning effort configuration (requested: "low")
			// 不指定模型时 `--effort low` 跑通（exit 0）。两项都是「要求了但可能没生效」的一类，
			// 组合不合法时 copilot 自己会当场说清楚，我们不在这里猜哪些模型支持哪些档。
			modelForm: headlessOptionForm{flag: "--model"},
			effortForm: headlessOptionForm{
				flag:   "--effort",
				values: []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"},
			},
		},
	},
	// Qoder starts interactively with no subcommand. Its MCP child requires an
	// explicit reference to the per-session key because it filters inherited variables.
	"qoder": {
		account: accountSpec{
			quotaTTYEnv: []string{"QODER_HOME", "QODER_CONFIG_DIR", "QODER_PERSONAL_ACCESS_TOKEN"},
		},
		readOnlyWork: true,
		carrier:      carrierPTY,
		ttyOnly:      true,
		verified: []verifyNote{
			{capability: "report", form: "json-flag-mcp", source: "TestRealCLINewVendorConformance/qoder (1.1.105)", level: verifyReal},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"auto", "accept_edits"},
			// Qoder CLI’s MCP reference documents the per-session JSON file and stdio schema.
			mcpInject: mcpInjectJSONFlag,
			mcpJSONFlag: mcpJSONFlag{flag: "--mcp-config", envReferences: true,
				prefixArgs: []string{"--settings", `{"mcp":{"lazyLoad":false}}`}},
			reportChannelVerified: true,
			toolsReadyGate:        true,
			hooks:                 tuiHookSpec{style: hookSettingsArg, events: tuiHookEvents{stop: "Stop", blockedPermission: "PermissionRequest"}},
			outcomeShape:          shapeClaude,
			composerReady: composerReady{
				frame: frameRules, glyphs: []string{">"},
				placeholders:   []string{"Type your message or @path/to/file"},
				placeholderSGR: "\x1b[38;2;149;149;143;49m",
			},
			interruptBytes: []byte{0x1b}, fileRef: fileRefBare,
			// 权限档（本机实测 `--permission-mode <档>`，档位值与 claude 不同名：accept_edits/auto/
			// bypass_permissions）。default=无 flag 原生默认。
			permissionModes: map[string]permissionMode{
				"default":            {},
				"attended":           {},
				"accept_edits":       {kind: wire.PermissionKindAcceptEdits, native: "accept_edits", args: []string{"--permission-mode", "accept_edits"}, reach: permissionEdits},
				"auto":               {kind: wire.PermissionKindAuto, native: "auto", args: []string{"--permission-mode", "auto"}, reach: permissionGuarded},
				"dont_ask":           {kind: wire.PermissionKindNoPrompt, native: "dont_ask", args: []string{"--permission-mode", "dont_ask"}},
				"bypass_permissions": {kind: wire.PermissionKindAllowAll, native: "bypass_permissions", args: []string{"--permission-mode", "bypass_permissions"}},
			},
		},
		headless: &headlessSpec{
			oneShot: &headlessOneShot{args: []string{"-p"}},
			minimalArgs: []string{
				"--tools=", "--strict-mcp-config", `--mcp-config={"mcpServers":{}}`,
				"--setting-sources", "", "--settings", `{"disableAllHooks":true}`,
				"--agents", `{}`, "--no-session-persistence",
			},
			permissions: map[string]headlessPermissionForm{
				// Qoder CLI 1.0.48 没有已核实的只读档：
				// `--permission-mode` 的 choices 是 default / accept_edits / bypass_permissions /
				// dont_ask / auto——**没有 plan**。此前这里写的 `--permission-mode plan` 是照
				// claude 的档位名推的，本机 CLI 未登录、跑不到判定点，因此连「它会不会静默接受一个
				// 未知值」都不知道。领队是只读档，给不出只读就宁可被明确拒绝：缺档时调用直接失败，
				// 而不是悄悄用一个可能能写文件的档跑起来。核实后再补回。
				headlessPermissionWorkspaceWrite: {args: []string{"--permission-mode", "accept_edits"}},
				headlessPermissionFullAccess:     {args: []string{"--dangerously-skip-permissions"}},
			},
		},
	},
	// Kimi Code（moonshotai/kimi-code）用 kimi 打开全屏交互界面。流式输出时
	// Esc 取消当前 turn，idle 双 Esc 才打开 undo，故 Kite Stop 必须单 Esc、不可 flush。文件 mention 的
	// 官方编辑器入口是 `@path`。会话实时落盘在 ~/.kimi-code/sessions，`--session <id>` 真恢复上下文；
	// resumeKey 由 state.json 严格按 cwd+spawn 时间回扫。当前官方命令面没有单次临时 MCP 参数；
	// 本会话如需临时 MCP 必须走 ACP session/new.mcpServers，不写持久配置。
	"kimi": {
		readOnlyWork: true,
		carrier:      carrierPTY,
		ttyOnly:      true,
		bin:          agentBinProfile{unixPrivateBin: "kimi", unixPrivateDir: ".kimi-code/bin"},
		tty: ttySpec{
			factoryPermissionChain: []string{"yolo"},
			resumeKeyScan:          scanKimiState,
			hooks:                  tuiHookSpec{skipInjection: true},
			outcomeShape:           shapeKimiJournal,
			interruptBytes:         []byte{0x1b}, fileRef: fileRefAt,
			resumeArgs:            []string{"--session", "{key}"},
			resumeRestoresContext: true,
			// 权限档（本机实测 `-y/--yolo`、`--auto`、`--plan`；default=manual 无 flag 原生默认）。
			permissionModes: map[string]permissionMode{
				"default":  {},
				"attended": {},
				"yolo":     {kind: wire.PermissionKindAllowAll, native: "YOLO", args: []string{"--yolo"}, reach: permissionAll},
				"auto":     {kind: wire.PermissionKindAuto, args: []string{"--auto"}},
				"plan":     {kind: wire.PermissionKindPlan, args: []string{"--plan"}},
			},
		},
		headless: &headlessSpec{
			oneShot: &headlessOneShot{promptFlag: "--prompt"},
			// Kimi CLI 0.31.1 的一次性调用无法与交互权限档组合。
			//
			// 三档权限写法此前都在，但真机一跑就发现它们**全都不能与一次性入口组合**：
			//
			//	kimi --plan --prompt … → error: Cannot combine --prompt with --plan.
			//	kimi -y   --prompt … → error: Cannot combine --prompt with --yolo.
			//
			// 也就是说：要么交互着跑并给放行策略，要么一次性跑但**没有任何放行策略**。
			// 后者正是既有原则明令禁止的「不给放行策略就跑」——各家默认行为天差地别，
			// 有的自动拒绝所有权限请求，有的停在审批上等一个永远不会来的人。
			//
			// 所以三档全部留空：kimi 现在既当不了领队，也接不了一次性委派，调用会被明确拒绝。
			// 它的**真 TUI 主路不受影响**（那是 proc_pty 那一套，与本表无关）。
			// 核实出可组合的写法后再补回。
			permissions: map[string]headlessPermissionForm{},
		},
	},
	// OpenCode：单次 Esc 会留在 Bubbletea 的输入缓冲里。interruptFlush 补发 Esc，
	// 使首个 Esc 生效。fileRef 使用 CLI 可直接读取的绝对路径。
	// 续接（块 B）：`opencode --session <id>` 重挂（落盘 ~/.local/share/opencode）；id 由 opencode 自分配，
	// resumeKey 靠落盘后回扫（当前未实现回扫，opencode 续接 plumbing 备而暂不闭环，见 proc_resume.go）。
	"opencode": {
		loginCommand: &wire.AgentLogin{Where: wire.AgentLoginWhereShell, Command: "opencode auth login"},
		verified: []verifyNote{
			{capability: "conv-page", form: wire.ConvFeaturePageV1, source: "TestRealCLIOpenCodeConversation", level: verifyReal},
		},
		account:         accountSpec{quotaUnsupported: "opencode_account_quota_not_exported", quotaReason: wire.AgentQuotaReasonNoUnifiedQuota},
		perModelEfforts: true,
		nativeDelivery:  wire.DeliveredOnRecord,
		carrierSelect: func(features agentFeatures) carrierKind {
			if features.opencode.usesStandalone() {
				return carrierOpenCode2
			}
			return carrierPTY
		},
		bin: agentBinProfile{
			unixPrivateBin: "opencode", unixPrivateDir: ".opencode/bin",
			windowsPlatformBin: "opencode", windowsEnv: []string{"OPENCODE_DISABLE_AUTOUPDATE=true"},
		},
		tty: ttySpec{
			login:                  agentLoginSpec{hint: loginHintOpenCode, reportStatus: true},
			opaqueBackground:       true,
			factoryPermissionChain: []string{"allow"},
			reportChannelVerified:  true,
			modelForm:              openCodeTTYModel,
			effortForm:             openCodeTTYEffort,
			resumeKeyScan:          scanOpenCode,
			hooks:                  tuiHookSpec{style: hookOpenCodePlugin},
			outcomeShape:           shapeOpenCode,
			composerReady:          composerReady{frame: frameBox},
			joinsRunningTurn:       true,
			initialPrompt:          initialPromptForm{transport: promptFlag, flag: "--prompt", standaloneOnly: true},
			interruptBytes:         []byte{0x1b}, interruptFlush: true, fileRef: fileRefBare,
			eraseInputKeys: []string{"\x7f"},
			resumeArgs:     []string{"--session", "{key}"},
			// OpenCode 1.17.20 支持通过 OPENCODE_CONFIG_CONTENT 传入内联 JSON，
			// 可用 opencode mcp list 核对注入的服务是否连接。
			// 注入的服务与用户配置中的服务并存，每次调用单独配置，
			// 无需落盘或写入全局配置。
			mcpInject: mcpInjectOpencodeEnvContent,
			mcpEnvKey: "OPENCODE_CONFIG_CONTENT",
			// 权限档：opencode 无 CLI flag，用 OPENCODE_CONFIG_CONTENT 内联 JSON env 注入
			// （mergeTUIInjectEnv 对该 key 深合并，不与 MCP/completion 注入互盖）。default=无注入。
			permissionModes: map[string]permissionMode{
				"default":  {},
				"attended": {kind: wire.PermissionKindAsk, env: []string{"OPENCODE_CONFIG_CONTENT=" + opencodePermissionAskJSON}},
				"ask":      {kind: wire.PermissionKindAsk, env: []string{"OPENCODE_CONFIG_CONTENT=" + opencodePermissionAskJSON}},
				"allow":    {kind: wire.PermissionKindAllowAll, env: []string{"OPENCODE_CONFIG_CONTENT=" + opencodePermissionAllowJSON}, reach: permissionAll},
			},
		},
		headless: &headlessSpec{
			unattendedWrite: true,
			// This CLI's final output does not reliably match the required lead plan shape.
			phaseShape:  wire.AgentPhaseShapeNoLeadPlan,
			stream:      headlessStreamOpenCode,
			oneShot:     &headlessOneShot{args: []string{"run"}},
			resultShape: resultOpenCodeFence,
			// OpenCode 1.18.18 用 opencode run "<task>" 执行一次性任务，正常退出时，
			// **stdout 只有答复本身**（进度条与模型名都在 stderr），结果通道干净。
			permissions: map[string]headlessPermissionForm{
				// 🔴 不开 `--auto` 时 opencode 会**自动拒绝**所有权限请求（源码里是 reply-deny，
				// 不是挂起）。
				//
				// 禁用 --auto 也会拒绝对外部目录的读取，连需要访问该目录的只读命令都无法运行。
				// CLI 会在 stderr 中指出权限请求被拒绝，例如：
				//   `! permission requested: external_directory (…); auto-rejecting`
				//   `✗ git status && git log --oneline...`
				// ——它连 `git status` 这种纯读命令都过不去，因为工作区之外的路径先要权限，
				// 而只读档下没有任何东西能批准它。
				//
				// 这一档因此**不是一个能干活的只读档**：relay 侧已在派发前把 opencode 排除在
				// 声明 readOnly 的节点之外（agentCanTakeReadOnlyWork）。这里保留空表是为了
				// 「万一还是走到了，别去拼一个不存在的参数」，不是说它可用。
				headlessPermissionReadOnly:       {},
				headlessPermissionWorkspaceWrite: {args: []string{"--auto"}},
				headlessPermissionFullAccess:     {args: []string{"--auto"}},
				// Linux 实测（2.2.0）：建、改、删全程不询问。
				headlessPermissionAutomationWrite: {args: []string{"--auto"}},
			},
			// OpenCode 的一次性执行参数必须放在 run 子命令之后。
			//
			// 2026-09-02 生产实撞：放行档参数被一律前置，拼成 `opencode --auto run <prompt>`。
			// 顶层 opencode 是 TUI 启动命令，它的 `--auto` 与 `run --auto` **不是同一个参数**；
			// 顶层拿到这个组合会打印顶层 usage 并 exit 1。表现是执行体 0.5～0.6 秒退出、
			// 零报告、稳定码 unattended_process_failed，而 argv 里看不出哪里错——两条工单
			// 连着栽在同一处（生产行动 ap_87da7940）。
			//
			// 本机 opencode 1.18.23 对照复现：
			//   opencode --auto run "…"  → exit 1，顶层 usage
			//   opencode run --auto "…"  → exit 0，正常作答
			// 且 `opencode run --help` 的参数表里没有 `--auto`——它在顶层帮助里，
			// 但顶层帮助描述的是 TUI 命令。同名不同命令，这正是「同名参数在各家取值形态未必
			// 一样」那条坑的变体：这次不一样的是**位置**。
			//
			// 用 run 的 --model 显式传入工单选择的模型。
			// 不传模型时，CLI 使用自己的默认值，可能与工单和界面展示不同。
			//
			// 核实方式（两条都做了，缺一条都不算核实）：
			//   opencode run --format json --model zai-coding-plan/glm-5.3 "…"  → 正常作答，
			//     `~/.local/share/opencode/log/*.log` 里 modelID=glm-5.3 与传入一致；
			//   opencode run --format json --model zai-coding-plan/no-such-model-xyz "hi" → 回
			//     `{"type":"error",…}`，证明这个参数**真的被消费**，不是被忽略。
			//
			// 取值形态是 `provider/model`（`run --help` 原文：「model to use in the format of
			// provider/model」）——与 relay 侧目标清单里列出来的写法一致，原样传即可。
			modelForm: headlessOptionForm{flag: "--model"},
			// ⚠️ 思考深度**仍然没有**已核实的写法：`--variant` 收的是「provider-specific
			// reasoning effort」（帮助原文举例 high / max / minimal），与云鸢的
			// low / medium / high / xhigh 不是同一个值域，各家 provider 认什么也没核实过。
			// 没核实过的写法不许进表——照旧如实回报「这一项没生效」。
			//
			// schema 同理：这一家没有 `--json-schema` 之类的参数，形状由 relay 自校验兜。
			// 🔴 opencode **不认进程 cwd**（2026-09-02 真机核实）。
			//
			// 对照实验：在 decoy 目录里起进程、给 `--dir <target>`，`git init` 建出来的
			// `.git` 在 target 里，decoy 里没有。反过来只设 cmd.Dir 不给 `--dir`，它会跑到
			// 别的目录去动手——修好启动之后的第一次真机门就撞上了：`git init` 落在了
			// 测试进程的包目录里，而不是那次调用的工作区。
			//
			// 工作目录错了不是「少一项能力」，是**在别人的目录里动手**，比不跑更糟，
			// 所以这一项放不下去要当场失败，不走 UnappliedOptions 那条降级路。
			workdirForm: headlessOptionForm{flag: "--dir"},
			argAnchors: map[string]string{
				headlessArgPermission: "run",
				headlessArgModel:      "run",
				headlessArgEffort:     "run",
				headlessArgSchema:     "run",
				headlessArgTools:      "run",
				headlessArgStream:     "run",
				headlessArgWorkdir:    "run",
			},
		},
	},
	"deepseek-harness": {
		// 真机门：auto、fullAccess 在 Linux 上从对话里取到值，auto 档上行无明文（socket 在
		// XDG_RUNTIME_DIR 下）。readOnly 档下智能体不执行取值命令，未通过，不写记录。
		secretDelivery: []secretCheckRecord{
			{os: "linux", permissionModes: []string{"auto", "fullAccess"}, evidence: "TestRealCLISecretDeliveryAgents/deepseek-harness", level: verifyReal},
		},
		account:             accountSpec{quotaUnsupported: "deepseek_account_quota_not_exported"},
		plan:                relayPlanSpec{key: true, runOptions: true, readiness: true},
		acpUpgradeNotice:    true,
		startBudget:         runtimeACPBudget,
		acp:                 &acpProfileDSH,
		verified:            []verifyNote{{capability: "send-now", form: "acp-stdio", source: "TestRealCLIACPSendNow/deepseek-harness", level: verifyReal}},
		readOnlyWork:        true,
		acpPermissions:      dshPermissionModes,
		nativeDelivery:      wire.DeliveredOnResponse,
		reportChannelByLock: true,
		carrier:             carrierACP,
		ttyOnly:             true,
		oneShotTask:         true,
		tty:                 defaultTTYSpec(),
		headless: &headlessSpec{
			oneShot: &headlessOneShot{args: []string{"--profile", "headless"}},
			// DSH 0.2.1-rc.2: launcher --patch; headless schema config9 owns
			// provider/model/reasoningEffort. Config replaces wholesale, so stage
			// both selections together and keep the file alive through process exit.
			selectionPatch: &headlessSelectionPatchForm{
				id: "agent-default-model", name: "@deepseek-ai/dsh-agent-default-model",
				provider: "deepseek-official", efforts: []string{"off", "low", "high", "max"},
			},
			// DSH 0.1.0-rc.6 支持 dsh --profile headless "<task>"，并把答复写到 stdout。
			// ⚠️ DSH_PERMISSION_MODE 三档的**实际效力未核实**——它跑起来了，但没有验证 read-only
			// 真的挡住了写。改动这三行前先补一次真机验证。
			permissions: map[string]headlessPermissionForm{
				headlessPermissionReadOnly:       {env: []string{"DSH_PERMISSION_MODE=read-only"}},
				headlessPermissionWorkspaceWrite: {env: []string{"DSH_PERMISSION_MODE=workspace-write"}},
				headlessPermissionFullAccess:     {env: []string{"DSH_PERMISSION_MODE=danger-full-access"}},
			},
		},
	},
	"mistral-vibe": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "report", form: "env-json-mcp", source: "TestRealCLINewVendorConformance/vibe (3.2.0)", level: verifyReal},
			{capability: "status", form: "visible-terminal-output", source: "TestRealCLINewVendorConformance/vibe (3.2.0)", level: verifyReal},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"smart-approve"},
			permissionModes: map[string]permissionMode{
				"smart-approve": {kind: wire.PermissionKindAuto, native: "smart-approve", args: []string{"--approval-policy", "smart-approve"}, minVersion: "2.25.1", reach: permissionGuarded},
				"auto-approve":  {kind: wire.PermissionKindAllowAll, native: "auto-approve", args: []string{"--approval-policy", "auto-approve"}, reach: permissionAll},
				"default":       {},
			},
			composerReady: composerReady{
				frame: frameRules, glyphs: []string{">"}, topRulePrefix: "────────",
				startupMarkers: []string{"initializing…"},
			},

			fileRef:               fileRefBare,
			initialPrompt:         initialPromptForm{transport: promptArgv, separator: initialPromptArgSeparator},
			mcpInject:             mcpInjectStdioListEnv,
			mcpEnvKey:             "VIBE_MCP_SERVERS",
			toolsReadyGate:        true,
			quietUsesVisibleText:  true,
			reportChannelVerified: true,
		},
		headless: &headlessSpec{
			oneShot: &headlessOneShot{
				promptVia: headlessPromptStdin, stdinArgs: []string{"-p"}, outputArgs: []string{"--output", "json"},
			},
			resultShape: resultAssistantHistory,
			permissions: map[string]headlessPermissionForm{
				headlessPermissionFullAccess: {args: []string{"--auto-approve"}},
			},
		},
	},
	"mimo-code": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "env-json-mcp", source: "https://github.com/XiaomiMiMo/MiMo-Code/blob/main/packages/cli/src/flag/flag.ts", level: verifyDocumented},
		},
		tty: ttySpec{
			permissionModes: map[string]permissionMode{
				"allow":    {kind: wire.PermissionKindAllowAll, env: []string{`MIMOCODE_PERMISSION={"*":"allow","external_directory":"ask"}`}, reach: permissionAll},
				"attended": {},
				"default":  {},
			},

			fileRef:        fileRefBare,
			resumeArgs:     []string{"--session", "{key}"},
			initialPrompt:  initialPromptForm{transport: promptFlag, flag: "--prompt"},
			mcpInject:      mcpInjectOpencodeEnvContent,
			mcpEnvKey:      "MIMOCODE_CONFIG_CONTENT",
			toolsReadyGate: true,
		},
		headless: &headlessSpec{
			oneShot: &headlessOneShot{
				args: []string{"run"}, promptVia: headlessPromptStdin,
			},
			stream:      headlessStreamOpenCode,
			workdirForm: headlessOptionForm{flag: "--dir"},
			permissions: map[string]headlessPermissionForm{
				headlessPermissionFullAccess: {args: []string{"--yolo"}},
			},
			argAnchors: map[string]string{headlessArgPermission: "run", headlessArgWorkdir: "run"},
		},
	},
	"pi": {
		nativeApproval: nativeApprovalNoPrompt,
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "report", form: "pi-extension-mcp", source: "TestRealCLINewVendorConformance/pi (1.8.0)", level: verifyReal},
		},
		tty: ttySpec{
			permissionModes: map[string]permissionMode{"default": {}},
			composerReady:   composerReady{frame: frameStatusEditor, startupMarkers: []string{"Trust project folder?"}},

			fileRef:               fileRefAt,
			dictatedIDArgs:        []string{"--session-id", "{key}"},
			resumeArgs:            []string{"--session-id", "{key}"},
			initialPrompt:         initialPromptForm{transport: promptArgv, separator: initialPromptArgSeparator},
			mcpInject:             mcpInjectPiExtension,
			mcpFileFlag:           "-e",
			toolsReadyGate:        true,
			reportChannelVerified: true,
		},
		headless: &headlessSpec{
			oneShot: &headlessOneShot{
				promptVia: headlessPromptStdin, stdinArgs: []string{"-p"}, outputArgs: []string{"--mode", "json"},
			},
		},
	},
	"autohand": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://github.com/autohandai/code-cli#interactive-mode", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"unrestricted"},
			interruptBytes:         []byte{0x1b},
			fileRef:                fileRefAt,
			permissionModes: map[string]permissionMode{
				"unrestricted": {kind: wire.PermissionKindAllowAll, args: []string{"--unrestricted"}, reach: permissionAll},
				"default":      {},
				"restricted":   {args: []string{"--restricted"}},
			},
		},
	},
	"crush": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://github.com/charmbracelet/crush#usage", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"yolo"},
			permissionModes: map[string]permissionMode{
				"attended": {},
				"yolo":     {kind: wire.PermissionKindAllowAll, native: "--yolo", limits: []string{wire.PermissionLimitBlocksDangerous}, args: []string{"--yolo"}, minVersion: "0.100.0", reach: permissionAll},
				"default":  {},
			},
			composerReady: composerReady{
				frame: frameGutter, glyphs: []string{">"}, gutter: ":::", footers: []string{"tab change focus", "tab focus chat"},
				placeholderSGR: "\x1b[38;2;96;95;107;22m",
				placeholders:   []string{"Ready!", "Ready...", "Ready?", "Ready for instructions"},
			},
		},
	},
	"cline": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://docs.cline.bot/usage/cli-overview", level: verifyDocumented},
		},
		tty: ttySpec{permissionModes: map[string]permissionMode{"default": {}}},
	},
	"gemini-cli": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://geminicli.com/docs/cli/cli-reference/", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"yolo", "auto_edit"}, permissionModes: map[string]permissionMode{
				"attended":  {kind: wire.PermissionKindAsk, native: "default", args: []string{"--approval-mode", "default"}},
				"auto_edit": {kind: wire.PermissionKindAcceptEdits, native: "auto_edit", args: []string{"--approval-mode", "auto_edit"}, reach: permissionEdits},
				"yolo":      {kind: wire.PermissionKindAllowAll, native: "yolo", args: []string{"--approval-mode", "yolo"}, reach: permissionAll},
				"default":   {},
			},
			fileRef: fileRefAt},
	},
	"ante": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://github.com/AntigmaLabs/ante", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"auto"},
			fileRef:                fileRefBare,
			resumeArgs:             []string{"-r", "{key}"},
			permissionModes: map[string]permissionMode{
				"attended": {kind: wire.PermissionKindAsk, native: "strict", args: []string{"--permission-mode", "strict"}},
				"auto":     {kind: wire.PermissionKindAuto, native: "auto", args: []string{"--permission-mode", "auto"}, reach: permissionGuarded},
				"yolo":     {kind: wire.PermissionKindAllowAll, args: []string{"--yolo"}, reach: permissionAll},
				"default":  {},
				"strict":   {args: []string{"--permission-mode", "strict"}},
			},
		},
	},
	"openclaw": {
		nativeApproval: nativeApprovalNoPrompt,
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://docs.openclaw.ai/cli/tui", level: verifyDocumented},
		},
		tty: ttySpec{
			permissionModes: map[string]permissionMode{"default": {}},

			baseArgs:             []string{"tui", "--local"},
			dictatedIDArgs:       []string{"--session", "{key}"},
			resumeArgs:           []string{"--session", "{key}"},
			sessionArgsAfterBase: true,
			fileRef:              fileRefBare,
			initialPrompt:        initialPromptForm{transport: promptFlag, flag: "--message"},
		},
	},
	"aider": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://aider.chat/docs/config/options.html", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"yolo"},
			fileRef:                fileRefBare,
			composerReady:          composerReady{glyphs: []string{">"}},
			modelForm: func(model string) ttyLaunchInjection {
				return ttyLaunchInjection{args: []string{"--model", model}}
			},
			permissionModes: map[string]permissionMode{
				"attended": {},
				"default":  {},
				"yolo":     {kind: wire.PermissionKindAllowAll, native: "--yes-always", limits: []string{wire.PermissionLimitNoSuggestedCommands}, args: []string{"--yes-always"}, minVersion: "0.59.0", reach: permissionAll},
			},
		},
	},
	"goose": {
		nativeApproval: nativeApprovalNoPrompt,
		direction:      map[string]permissionDirection{"attended": permissionNarrowing, "smart_approve": permissionNarrowing, "auto": permissionRelaxing},
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://github.com/block/goose/blob/v1.61.1/crates/goose-cli/src/cli.rs", level: verifyDocumented},
		},
		tty: ttySpec{
			baseArgs:             []string{"session"},
			resumeArgs:           []string{"--resume", "--session-id", "{key}"},
			sessionArgsAfterBase: true,
			fileRef:              fileRefBare,
			permissionModes: map[string]permissionMode{
				"attended":      {kind: wire.PermissionKindAsk, env: []string{"GOOSE_MODE=approve"}},
				"smart_approve": {kind: wire.PermissionKindAuto, env: []string{"GOOSE_MODE=smart_approve"}},
				"auto":          {kind: wire.PermissionKindAllowAll, env: []string{"GOOSE_MODE=auto"}, reach: permissionAll},
				"default":       {},
			},
			composerReady: composerReady{
				glyphs: []string{">"}, previousLinePrefixes: []string{"╌╌╌", "━╌╌", "━━╌", "━━━"},
				placeholders: []string{"Enter to send · Ctrl+J newline"}, placeholderSGR: "\x1b[2m",
			},
		},
	},
	"kilo": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://kilo.ai/docs/code-with-ai/platforms/cli", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain: []string{"auto"}, permissionModes: map[string]permissionMode{
				"attended": {},
				"auto":     {kind: wire.PermissionKindAllowAll, args: []string{"--auto"}, reach: permissionAll},
				"default":  {},
			}},
	},
	"oh-my-pi": {
		nativeApproval: nativeApprovalNoPrompt,
		direction:      map[string]permissionDirection{"attended": permissionNarrowing},
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://omp.sh/docs/headless", level: verifyDocumented},
		},
		tty: ttySpec{permissionModes: map[string]permissionMode{
			"attended": {kind: wire.PermissionKindAsk, native: "always-ask", args: []string{"--approval-mode", "always-ask"}},
			"default":  {},
		}},
	},
	"factory-droid": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://docs.factory.com/droid-cli/cli-reference", level: verifyDocumented},
		},
		tty: ttySpec{permissionModes: map[string]permissionMode{"default": {}}},
	},
	"rovo-dev": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://support.atlassian.com/rovo/docs/rovo-dev-cli-commands/", level: verifyDocumented},
		},
		tty: ttySpec{
			factoryPermissionChain:  []string{"yolo"},
			permissionArgsAfterBase: true, permissionModes: map[string]permissionMode{
				"attended": {},
				"yolo":     {kind: wire.PermissionKindAllowAll, native: "--yolo", limits: []string{wire.PermissionLimitBuiltinToolsOnly}, args: []string{"--yolo"}, reach: permissionGuarded},
				"default":  {},
			},
			baseArgs: []string{"rovodev", "run"}},
	},
	"muse": {
		nativeApproval: nativeApprovalNoPrompt,
		direction:      map[string]permissionDirection{"never": permissionRelaxing},
		carrier:        carrierPTY,
		ttyOnly:        true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://www.musemuse.dev/docs/muse-code/configuration", level: verifyDocumented},
		},
		tty: ttySpec{permissionModes: map[string]permissionMode{
			"never":   {kind: wire.PermissionKindNoPrompt, native: "never", limits: []string{wire.PermissionLimitSandboxKept}, args: []string{"--approval-mode", "never"}, reach: permissionAll},
			"default": {},
		}},
	},
	"jcode": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://github.com/1jehuang/jcode", level: verifyDocumented},
		},
		tty: ttySpec{permissionModes: map[string]permissionMode{"default": {}}},
	},
	"freebuff": {
		carrier: carrierPTY,
		ttyOnly: true,
		verified: []verifyNote{
			{capability: "transport", form: "native-terminal", source: "https://github.com/CodebuffAI/freebuff#quick-start", level: verifyDocumented},
		},
		tty: ttySpec{permissionModes: map[string]permissionMode{"default": {}}},
	},
}

func init() {
	// The detector can call the composer parser, which reads agentRows.
	// Bind the callbacks after the table itself is initialized.
	prime := agentRows["prime-agent"]
	prime.nativeApproval = nativeApprovalNoPrompt
	agentRows["prime-agent"] = prime
	claude := agentRows["claude-code"]
	claude.tty.menuDetect = detectClaudeMenu
	claude.tty.menuDetectFull = detectClaudeMenuFull
	claude.models.defaults = readClaudeAgentDefaults
	claude.userConfig = &userConfigForm{dir: claudeConfigDir, like: claudeConfigLike}
	claude.models.tty = &runOptionsTTYContract{
		vendor:          "Claude Code",
		readyMarkers:    []string{"claude code"},
		prepare:         prepareClaudeQuotaPTY, // 与额度探针同一套隔离参数（--safe-mode 等）
		command:         "/model",
		parse:           parseClaudeModelPicker,
		parseWithLabels: parseClaudeModelPickerWithLabels,
		explainEmpty:    explainClaudeEmptyPicker,
	}
	claude.account.probe = probeClaudeAccountForRow
	claude.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeClaudeAgentQuota(ctx, spec, nil)
	})
	claude.stops = modelStopSpec{
		rules: []modelStopRule{
			{nativeIs("overloaded"), wire.ModelStopClassGeneral, wire.ModelStopCodeCapacity},
			{nativeIs("rate_limit"), wire.ModelStopClassGeneral, wire.ModelStopCodeQuota},
			{nativeIs("billing_error"), wire.ModelStopClassGeneral, wire.ModelStopCodeQuota},
			{nativeIs("authentication_failed"), wire.ModelStopClassGeneral, wire.ModelStopCodeLogin},
			{nativeIs("oauth_org_not_allowed"), wire.ModelStopClassGeneral, wire.ModelStopCodeAccount},
			{nativeIs("account_on_hold"), wire.ModelStopClassGeneral, wire.ModelStopCodeAccount},
			{nativeIs("verification_required"), wire.ModelStopClassGeneral, wire.ModelStopCodeAccount},
			{nativeIs("cloud_credential_error"), wire.ModelStopClassGeneral, wire.ModelStopCodeAccount},
			{nativeIs("server_error"), wire.ModelStopClassTransient, wire.ModelStopCodeStream},
			{nativeIs("max_output_tokens"), wire.ModelStopClassNeedsAction, wire.ModelStopCodeContext},
			{nativeIs("invalid_request"), wire.ModelStopClassNeedsAction, wire.ModelStopCodeRequest},
			{nativeIs("model_not_found"), wire.ModelStopClassNeedsAction, wire.ModelStopCodeRequest},
		},
	}
	claude.archive = &nativeArchive{locate: locateClaudeTranscript}
	claude.headless.image = &headlessImageForm{
		promptSuffix: true,
		insert: func(argv, paths []string) ([]string, bool) {
			return append([]string(nil), argv...), true
		},
	}
	claude.conv = &convSpec{
		projection: convproj.VendorClaude, interruptPrefix: "claude-interrupt:", compactScreen: claudeCompactScreen,
		subtaskPath: (*ptySession).claudeSubtaskPath, subtaskTail: nativeTailForm{limits: claudeTailLimits},
	}
	claude.tty.askPanel = &askPanelForm{
		parse: parseClaudeAsk, gone: claudeAskPanelGone, previewNotFree: true, scrollback: true, fallback: askFallbackLoading,
	}
	claude.tty.panel = claudePanel
	claude.tty.switchSpec = &switchSpec{
		command:      "/model",
		slashMenuTop: claudeSlashMenuTop,
		drive:        driveClaudeSwitch,
		sessionOnlyEcho: func(e switchEcho) bool {
			return !e.persisted
		},
		echoes: claudeSwitchEchoes,
		snapshotModel: func(e switchEcho) (string, bool) {
			return claudeSwitchEchoModel(e.display)
		},
		effortCommand:  "/effort ",
		effortPersists: true,
		stashDraft:     true,
		echoValue:      claudeModelValue,
		echoAlias:      claudeAliasMatchesEcho,
	}
	claude.tty.login.signedIn = claudeSignedInByState
	agentRows["claude-code"] = claude

	codex := agentRows["codex"]
	codex.models.catalog = readCodexCatalogModels
	codex.models.defaults = readCodexAgentDefaults
	codex.userConfig = &userConfigForm{dir: codexHomeDir, like: codexConfigLike}
	codex.models.tty = &runOptionsTTYContract{
		vendor:       "Codex",
		readyMarkers: []string{"openai codex"},
		prepare:      prepareCodexRunOptionsPTY,
		command:      "/model",
		parse:        parseCodexModelPicker,
		// 2026-09-04 本机实证（0.151.0）：启动要联网刷一次模型缓存，冷启动经常过 8 秒；
		// 而暖机之后 2 秒就画完。给足预算，别把一次慢启动判成「这一家列不出可选项」。
		startupBudget: runOptionsTTYSlowStartup,
		// 2026-08-22 本机实证（0.145.0）：启动没完成时 /model 会被当场拒掉。
		retryMarkers: []string{"model selection is disabled until startup completes"},
		guardConfig:  true,
	}
	codex.account.probe = probeCodexAccountForRow
	codex.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeCodexAgentQuota(ctx, spec, openCodexQuotaTransport)
	})
	codex.account.sayHi = prepareCodexSayHi
	codex.stops = modelStopSpec{
		rules: []modelStopRule{
			{nativeIs("server_overloaded"), wire.ModelStopClassGeneral, wire.ModelStopCodeCapacity},
			{nativeIs("usage_limit_exceeded"), wire.ModelStopClassGeneral, wire.ModelStopCodeQuota},
			{nativeIs("context_window_exceeded"), wire.ModelStopClassNeedsAction, wire.ModelStopCodeContext},
			{codexOtherPrefix("unexpected status 401 Unauthorized"), wire.ModelStopClassGeneral, wire.ModelStopCodeLogin},
			{codexOtherPrefix("stream disconnected before completion"), wire.ModelStopClassTransient, wire.ModelStopCodeStream},
			{codexOtherPrefix("Error running remote compact task: stream disconnected before completion"), wire.ModelStopClassTransient, wire.ModelStopCodeStream},
			{codexOtherPrefix(`{"type":"error","status":400`), wire.ModelStopClassNeedsAction, wire.ModelStopCodeRequest},
		},
		unavailable: codexModelNotAvailable,
	}
	codex.processOrigin = codexProcessOriginEnv
	codex.archive = &nativeArchive{rolloutScan: true, locate: locateCodexTranscript}
	codex.headless.image = &headlessImageForm{insert: codexImageArgv, rpcArgs: []string{"app-server", "--stdio"}}
	codex.conv = &convSpec{
		projection: convproj.VendorCodex, resumeHistoryGap: true,
		subtaskPath: codexSubtaskPath, subtaskTail: nativeTailForm{limits: codexTailLimits, ordinal: true},
	}
	agentRows["codex"] = codex

	opencode := agentRows["opencode"]
	opencode.models.list = &agentListCommand{args: []string{"models"}, parse: parseOpencodeModelList, argv: opencodeListArgv}
	opencode.models.modelEfforts = &modelEffortsForm{onProbe: opencodeEffortsOnProbe, onRefresh: opencodeEffortsOnRefresh}
	opencode.account.sayHi = prepareOpenCodeSayHi
	opencode.headless.features = opencodeHeadlessFeatures
	opencode.conv = &convSpec{
		projection: convproj.VendorOpenCode, configure: configureOpenCodeConvIfV2, ingestVersion: supportsOpenCodeConv, resumeHistoryGap: true,
	}
	opencode.tty.askPanel = &askPanelForm{
		parse: parseOpenCodeAsk, gone: openCodeAskPanelGone, singleQuestion: true, proofFromDrive: true, fallback: askFallbackProven,
	}
	agentRows["opencode"] = opencode

	// Grok：ACP 扩展方法 _x.ai/billing 只读，要 grok.com 账号登录；只放行 Grok 自己的配置目录变量，
	// 不放行 XAI_API_KEY（探针不带密钥，也不读 Grok 的鉴权文件）。
	grok := agentRows["grok"]
	grok.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeGrokAgentQuota(ctx, spec)
	})
	grok.account.quotaUnsupported = ""
	grok.account.quotaProcessEnv = []string{"GROK_HOME"}
	grok.headless = grokHeadlessSpec()
	agentRows["grok"] = grok

	copilot := agentRows["copilot"]
	copilot.models.tty = &runOptionsTTYContract{
		vendor: "GitHub Copilot CLI",
		// 🔴 就绪判据必须是**输入框**，不能是横幅。copilot 0.7 秒就打出 "Copilot v1.0.80"，
		// 而信任对话框要过几秒才弹——用横幅当就绪标记，`/model` 会在对话框弹出前被敲进去、
		// 随后连同那一屏一起丢掉（2026-08-21 真机实撞：屏幕最后是空的，一个模型都没问到）。
		// `--screen-reader` 下输入框会打出 "Start of Prompt Indicator"，那才是真的能收命令了。
		// 🔴 两个标记并列，因为 1.0.80 与 1.0.82 的那一屏不是同一个。
		//
		// 1.0.80（2026-08-22 核实）：`--screen-reader` 下输入框会打 "Start of Prompt Indicator"。
		// 1.0.82（2026-09-04 本机核实）：那句话**不再出现**，起始屏换成一个带页签的
		// Home 视图（"Home: current tab: Current, Sessions, Issues, …" + "Check for mistakes."）。
		// 只留旧标记的后果是探针永远等不到就绪、8 秒后判 probe_not_ready，
		// 而界面据此说「这一次没读到，稍后可以再试」——那是假承诺：等多久都一样。
		//
		// ⚠️ 加上新标记之后探针**发得出 `/model`，但那一屏仍然解析不出来**
		// （本机连跑：picker_unrecognized）。这是**故意留成这样**的：unsupported 是实话，
		// 界面据它说「这一家列不出可选项，请按它认的写法填」，用户手填就能用；
		// 而 probe_not_ready 会让他一直点「重新读取」。1.0.82 的 `/model` 屏要怎么读，
		// 只为已经核实的选择器界面添加解析规则。
		readyMarkers: []string{"start of prompt indicator", "check for mistakes"},
		prepare:      prepareCopilotRunOptionsPTY,
		command:      "/model",
		parse:        parseCopilotModelPicker,
		// 1.0.82 的起始屏比 1.0.80 重（多了 Home 页签那一层），冷启动过得了 8 秒。
		startupBudget: runOptionsTTYSlowStartup,
		trustAnswer:   "\r", // 方向键选择式，默认项就是「信任」
		// 2026-08-22 本机实证（1.0.80，未登录）：这一屏的原话。
		needsLoginMarkers: []string{"must be logged in", "use /login"},
		denied:            copilotModelPolicyDenied,
	}
	copilot.account.probe = probeCopilotAgentAccount
	copilot.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeCopilotAgentQuota(ctx, spec, openCopilotQuotaTransport)
	})
	copilot.account.sayHi = prepareCopilotSayHi
	agentRows["copilot"] = copilot

	qoder := agentRows["qoder"]
	qoder.models.tty = &runOptionsTTYContract{
		vendor: "Qoder",
		// 同 copilot：横幅（"Qoder CLI v1.1.27"）在信任对话框还开着时就已经在屏幕上了，
		// 拿它当就绪标记，命令会被敲进对话框。输入框那一行才是真的能收命令。
		readyMarkers: []string{"type your message"},
		prepare:      prepareQoderQuotaPTY,
		command:      "/model",
		parse:        parseQoderModelPicker,
		trustAnswer:  "\r",
		commitKeys:   []string{"\x1b", "\r"}, // 先关补全菜单，再执行
	}
	qoder.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeQoderAgentQuota(ctx, spec, nil)
	})
	qoder.account.sayHi = prepareQoderSayHi
	agentRows["qoder"] = qoder

	kimi := agentRows["kimi"]
	kimi.tty.menuDetect = detectKimiMenu
	kimi.models.list = &agentListCommand{args: []string{"provider", "list", "--json"}, parse: parseKimiModelList}
	kimi.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeKimiAgentQuota(ctx, spec, nil)
	})
	kimi.account.sayHi = prepareKimiSayHi
	agentRows["kimi"] = kimi

	agy := agentRows["antigravity"]
	agy.tty.sandboxUserns = true
	agy.nativeApproval = nativeApprovalAsks
	agy.account.quotaReadPolicy = quotaReadCostly
	agy.account.quota = agentQuotaProviderFunc(func(ctx context.Context, spec AgentSpec) quotaProbeResult {
		return probeAntigravityAgentQuota(ctx, spec, nil)
	})
	agentRows["antigravity"] = agy

	codebuddy := agentRows["codebuddy"]
	codebuddy.models.tty = &runOptionsTTYContract{
		vendor:       "CodeBuddy Code",
		readyMarkers: []string{"codebuddy code"},
		prepare:      prepareCodebuddyRunOptionsPTY,
		command:      "/model",
		parse:        parseCodebuddyModelPicker,
		trustAnswer:  "\r", // 同 copilot：选择式，默认项是「只信任这个目录」
	}
	agentRows["codebuddy"] = codebuddy

	acpProfileDSH.startManaged = startDSHManaged
	dsh := agentRows["deepseek-harness"]
	dsh.self = &selfRuntime{dirName: "dsh", lockPath: dshRuntimeLockPath, prepare: func() { dshUpgradeOnUse() }, installState: dshInstallState}
	agentRows["deepseek-harness"] = dsh
}

func permissionModeAgentsFromRows() []string {
	var vendors []string
	for _, spec := range wire.SupportedVendors {
		row := agentRows[spec.Vendor]
		if len(row.tty.permissionModes) != 0 || len(row.acpPermissions) != 0 ||
			row.acp != nil && len(row.acp.permissions) != 0 {
			vendors = append(vendors, spec.Vendor)
		}
	}
	return vendors
}

// legacyAgentsSeeds 是历代 install 脚本写死进 daemon.env 的 KITE_DAEMON_AGENTS 默认种子
// 归一化后忽略顺序。旧安装脚本曾填入仅有 Claude Code 的集合，或
// Claude Code、Codex 和 OpenCode 的集合。该变量现在限制本机可启动的智能体，安装
// 模板改写空，但只走 autoupdate 的存量机不重跑 install——遗留行在新语义下把 copilot/qoder/trae
// 全部挡死（网页勾选控制的是 relay 侧 A、管不到这道闸），故须一次性迁移。
var legacyAgentsSeeds = [][]string{
	{"claude-code"},
	{"claude-code", "codex", "opencode"},
}

const legacyDefaultAgent = "claude"
const legacyClaudeBin = "claude"

func carrierExact(key string) carrierKind {
	return agentRows[key].carrier
}

// modelAdapters 登记各家在「模型标识」上的接入差异（见 model_key.go 的 modelAdapter）：
// 原生值怎么拆成「厂商 + 模型」、原生值上限、ACP 分组节点是不是厂商。规则函数各在本家的专属文件里；
// 没登记的家（通用 ACP 等）不分厂商，原生值就是模型。
var modelAdapters = map[string]modelAdapter{
	"claude-code":      {ref: claudeModelRef},
	"codex":            {ref: codexModelRef},
	"opencode":         {ref: providerSlashModelRef},
	"kimi":             {ref: providerSlashModelRef},
	"deepseek-harness": {ref: dshModelRef, nativeMax: wire.ModelNativeMaxLenDSH, groupNodeIsProvider: true},
}
