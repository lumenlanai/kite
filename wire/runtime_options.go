package wire

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/redact"
)

// RuntimeOptions is the session's concrete snapshot, never an alias or current machine setting.
// Only whitelisted values, the trigger and its time cross this boundary.
type RuntimeOptions struct {
	// Model 在声明了 CapModelKeyV1 时是规范键；Provider 是随键下发的显式厂商（不从键里反拆）。
	Model      string    `json:"model,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	ModelLabel string    `json:"modelLabel,omitempty"`
	Effort     string    `json:"effort,omitempty"`
	Source     string    `json:"source"` // startup, startup_correction, user_switch, opencode_readback, image_capability, observed or unknown
	At         time.Time `json:"at"`
	// Origin 是这个会话创建时的来由：explicit / tier / agent_default。它不随之后切换改写；读方据此说
	// 「当时是显式指定的」还是「智能体默认」，不拿账号默认反推。
	Origin string `json:"origin,omitempty"`
	// Tier 是 origin=tier 时的档位键。
	Tier             string `json:"tier,omitempty"`
	Permission       string `json:"permission,omitempty"`
	PermissionSource string `json:"permissionSource,omitempty"`
	// PermissionLive 是对话中读回的审批档键（含 custom：读到的组合对不上任何一档）。它不改写 Permission。
	PermissionLive string `json:"permissionLive,omitempty"`
	// PermissionTracked：这份对话的读回值此刻可不可信。缺省 = 这一帧没提到，沿用旧值；进程重新启动时清空。
	PermissionTracked *bool `json:"permissionTracked,omitempty"`
	// ModelUnknown / EffortUnknown 是「未知」的原因码（source=unknown 时带）：
	// evidence_pending（第一轮还没出现）/ evidence_unavailable（这家没有可读证据）/ managed_settings（受管配置读不到）
	// / alias_unresolved（只拿到别名）。
	ModelUnknown  string `json:"modelUnknown,omitempty"`
	EffortUnknown string `json:"effortUnknown,omitempty"`
	ModelState    string `json:"modelState,omitempty"`
	EffortState   string `json:"effortState,omitempty"`
	ModelReason   string `json:"modelReason,omitempty"`
	EffortReason  string `json:"effortReason,omitempty"`
	// ImageInput 是这个会话此刻能不能把图片以图片内容送给当前模型（DeepSeek 对话读回的事实）：
	// true 能、false 不能、缺省 = 还不知道（不拦，照常发，由模型一侧最终校验）。
	// image_capability 帧只带这一项，relay 把它并进已有快照，不动模型与深度。
	ImageInput *bool `json:"imageInput,omitempty"`
	// ImageConn 表示 ACP 连接此刻能否把图片送给当前模型。nil 表示 PTY 或旧 daemon。
	// DSH 还要求当前模型与握手时的模型一致。
	ImageConn *bool `json:"imageConn,omitempty"`
	// SendNowMode is observed on this session's ACP handshake. Empty means unreported.
	SendNowMode string `json:"sendNowMode,omitempty"`
	// SendNowInTurn: in turn_end mode, the message is also read after the agent's current step.
	// It is only ever read and written together with SendNowMode.
	SendNowInTurn bool `json:"sendNowInTurn,omitempty"`
	// Commands 是这条连接可用的对话命令，与 Support.Commands 同源。
	Commands []ConvCommand `json:"commands,omitempty"`
	// Choices contains the latest model and depth options reported by an ACP session.
	Choices *RuntimeChoices `json:"choices,omitempty"`
	// ClearEffort is a transient instruction on a user_switch: the new model has no adjustable depth,
	// so the previous depth must not be carried over. It is never part of a stored snapshot.
	ClearEffort bool `json:"clearEffort,omitempty"`
}

// TakeSendNow copies the send-now pair from a source that reports a mode; otherwise both are kept.
func (o *RuntimeOptions) TakeSendNow(source *RuntimeOptions) {
	if source != nil && ValidSendNowMode(source.SendNowMode) {
		o.SendNowMode, o.SendNowInTurn = source.SendNowMode, source.SendNowInTurn
	}
}

// SameSendNow compares the send-now pair.
func SameSendNow(a, b *RuntimeOptions) bool {
	return a.SendNowMode == b.SendNowMode && a.SendNowInTurn == b.SendNowInTurn
}

type RuntimeChoices struct {
	Models  []RuntimeChoice `json:"models"`
	Efforts []RuntimeChoice `json:"efforts"`
}

// RuntimeChoice 是会话自报的一个可选项。模型项在声明了 CapModelKeyV1 时 Value 是规范键；
// Native 是原生取值，只在 daemon 与 relay 之间流动，发往网页前必须去掉（见 RuntimeChoices.Public）。
// 深度项只用 Value / Label。
type RuntimeChoice struct {
	Value         string      `json:"value"`
	Label         string      `json:"label,omitempty"`
	Provider      string      `json:"provider,omitempty"`
	ProviderLabel string      `json:"providerLabel,omitempty"`
	Native        string      `json:"native,omitempty"`
	Group         *ModelGroup `json:"group,omitempty"`
	Planner       string      `json:"planner,omitempty"`
}

// Public 返回去掉 Native 的副本，供发往网页。
func (c *RuntimeChoices) Public() *RuntimeChoices {
	if c == nil {
		return nil
	}
	out := &RuntimeChoices{Models: make([]RuntimeChoice, len(c.Models)), Efforts: c.Efforts}
	for i, m := range c.Models {
		m.Native = ""
		out.Models[i] = m
	}
	return out
}

// 快照的来源（RuntimeOptions.Source）。
const (
	RuntimeSourceStartup          = "startup"
	RuntimeSourceCorrection       = "startup_correction"
	RuntimeSourceUserSwitch       = "user_switch"
	RuntimeSourceReadback         = "opencode_readback"
	RuntimeSourceImage            = "image_capability"
	RuntimeSourceSendNow          = "send_now_capability"
	RuntimeSourceObserved         = "observed" // 承载实际报出的值（智能体默认这条路）
	RuntimeSourceUnknown          = "unknown"  // 还不知道，带原因码
	RuntimeOriginExplicit         = "explicit"
	RuntimeOriginTier             = "tier"
	RuntimeOriginAgentDefault     = "agent_default"
	RuntimePermissionMachine      = "machine"
	RuntimePermissionFactory      = "factory"
	RuntimePermissionAgentDefault = "agent_default"
	RuntimePermissionFallback     = "fallback"
	// RuntimePermissionCustom 只出现在 PermissionLive。
	RuntimePermissionCustom = "custom"
)

// 快照「未知」的原因码（RuntimeOptions.ModelUnknown / EffortUnknown）。
const (
	RuntimeUnknownEvidencePending     = "evidence_pending"
	RuntimeUnknownEvidenceUnavailable = "evidence_unavailable"
	RuntimeUnknownManagedSettings     = "managed_settings"
	RuntimeUnknownAliasUnresolved     = "alias_unresolved"
	RuntimeUnknownAliasPending        = "alias_pending"
)

type SessionRuntimeOptions struct {
	SessionID string         `json:"sessionId"`
	Options   RuntimeOptions `json:"options"`
}

// SessionEffortState is the OpenCode 2.x plugin's confirmation of the requested thinking depth.
// State is requested / confirmed / rejected; Effective is the depth OpenCode actually uses.
type SessionEffortState struct {
	SessionID string `json:"sessionId"`
	Requested string `json:"requested,omitempty"`
	Effective string `json:"effective,omitempty"`
	State     string `json:"state"`
}

// SessionMCPState is the plugin readback of the injected MCP servers. ToolsAttached is about
// the Kite bridge only and is omitted when Kite did not inject one.
type SessionMCPState struct {
	SessionID     string            `json:"sessionId"`
	ToolsAttached *bool             `json:"toolsAttached,omitempty"`
	MCP           map[string]string `json:"mcp,omitempty"`
}

// ConcreteModelValue deliberately excludes unresolved CLI aliases and configuration sentinels.
// No version or vendor default is invented to turn an alias into a concrete model.
func ConcreteModelValue(v string) bool {
	if !safeObservedModel(v) {
		return false
	}
	base := strings.ToLower(strings.TrimSuffix(v, "[1m]"))
	switch base {
	case "default", "auto", "inherit", "opus", "sonnet", "haiku", "fable", "opusplan":
		return false
	}
	return true
}

func safeObservedModel(v string) bool {
	if !ModelValueValid(v) || strings.Contains(v, "..") || strings.Contains(v, ":/") || redact.HasSecret([]byte(v)) {
		return false
	}
	for _, prefix := range []string{"home/", "Users/", "tmp/", "var/", "etc/", "sk-", "ghp_", "github_pat_"} {
		if strings.HasPrefix(v, prefix) {
			return false
		}
	}
	return v != "default" && v != "auto" && v != "inherit"
}

func ConcreteEffortValue(v string) bool {
	return EffortValueValid(v) && v != "default" && v != "auto" && v != "inherit" && !redact.HasSecret([]byte(v))
}

// CopyRuntimeOptionsForAgent keeps DeepSeek's opaque ACP model values while
// retaining the existing concrete-model rules for every other agent.
func CopyRuntimeOptionsForAgent(options *RuntimeOptions, agent string) *RuntimeOptions {
	if options == nil || options.At.IsZero() {
		return nil
	}
	switch options.Source {
	case "startup", "startup_correction", "user_switch", "opencode_readback", "image_capability", RuntimeSourceSendNow, "observed", "unknown":
	default:
		return nil
	}
	result := *options
	if !ValidSendNowMode(result.SendNowMode) {
		result.SendNowMode, result.SendNowInTurn = "", false
	}
	if !runtimePermissionKey(result.Permission) {
		result.Permission = ""
	}
	// custom 只是读回的结论，不能当成启动时的档。
	if result.PermissionLive != RuntimePermissionCustom && !runtimePermissionKey(result.PermissionLive) {
		result.PermissionLive = ""
	}
	if options.PermissionTracked != nil {
		v := *options.PermissionTracked
		result.PermissionTracked = &v
	}
	switch result.PermissionSource {
	case RuntimePermissionMachine, RuntimePermissionFactory, RuntimePermissionAgentDefault, RuntimePermissionFallback:
	default:
		result.PermissionSource = ""
	}
	result.Commands = slices.Clone(options.Commands)
	switch result.Source {
	case RuntimeSourceStartup, RuntimeSourceCorrection, RuntimeSourceUserSwitch, RuntimeSourceObserved:
		if choices := options.Choices; choices != nil {
			result.Choices = CopyRuntimeChoicesForAgent(choices, agent)
		}
	default:
		result.Choices = nil
	}
	if options.ImageInput != nil {
		v := *options.ImageInput
		result.ImageInput = &v
	}
	if options.ImageConn != nil {
		v := *options.ImageConn
		result.ImageConn = &v
	}
	if !RuntimeModelValueValid(agent, result.Model) {
		if result.Model != "" && result.ModelUnknown == "" {
			result.ModelUnknown = RuntimeUnknownAliasPending
		}
		result.Model = ""
	}
	if !ConcreteEffortValue(result.Effort) {
		result.Effort = ""
	}
	if result.Source != RuntimeSourceImage {
		result.ModelState, result.EffortState = "known", "known"
		if result.Model == "" {
			result.ModelState = "unknown"
			if result.ModelUnknown == "" {
				result.ModelUnknown = RuntimeUnknownEvidencePending
			}
			result.ModelReason = result.ModelUnknown
		} else {
			result.ModelUnknown, result.ModelReason = "", ""
		}
		if result.Effort == "" {
			result.EffortState = "unknown"
			if result.EffortUnknown == "" {
				result.EffortUnknown = RuntimeUnknownEvidencePending
			}
			if result.EffortReason == "" {
				result.EffortReason = result.EffortUnknown
			}
		} else {
			result.EffortUnknown = ""
			if result.EffortReason != "env_override" {
				result.EffortReason = ""
			}
		}
		if result.Model == "" && result.Effort == "" && result.Choices == nil && result.Source == RuntimeSourceStartup {
			result.Source = RuntimeSourceUnknown
		}
	}
	return &result
}

func runtimePermissionKey(mode string) bool {
	return mode == "default" || slices.Contains(PermissionModeNarrowing, mode) || slices.Contains(PermissionModeRelaxing, mode)
}

// CopyRuntimeChoicesForAgent applies the wire limits and preserves the order of the agent's values.
func CopyRuntimeChoicesForAgent(choices *RuntimeChoices, agent string) *RuntimeChoices {
	if choices == nil {
		return nil
	}
	copyChoices := func(input []RuntimeChoice, limit int, valid func(RuntimeChoice) bool, models bool) []RuntimeChoice {
		result := make([]RuntimeChoice, 0, min(len(input), limit))
		seen := make(map[string]struct{}, cap(result))
		safeText := func(s string, max int) string {
			if utf8.RuneCountInString(s) > max || redact.HasSecret([]byte(s)) {
				return ""
			}
			return s
		}
		for _, choice := range input {
			if !valid(choice) || redact.HasSecret([]byte(choice.Value)) {
				continue
			}
			if _, ok := seen[choice.Value]; ok {
				continue
			}
			seen[choice.Value] = struct{}{}
			choice.Label = safeText(choice.Label, 80)
			if !models {
				choice.Provider, choice.ProviderLabel, choice.Native, choice.Group, choice.Planner = "", "", "", nil, ""
			} else {
				choice.ProviderLabel = safeText(choice.ProviderLabel, 80)
				choice.Planner = safeText(choice.Planner, 80)
				if choice.Native != "" && (!RuntimeModelNativeValid(agent, choice.Native) || redact.HasSecret([]byte(choice.Native))) {
					choice.Native = ""
				}
				choice.Group = copyModelGroup(choice.Group)
			}
			result = append(result, choice)
			if len(result) == limit {
				break
			}
		}
		return result
	}
	result := &RuntimeChoices{
		Models:  copyChoices(choices.Models, 64, func(c RuntimeChoice) bool { return RuntimeModelChoiceValid(agent, c) }, true),
		Efforts: copyChoices(choices.Efforts, 16, func(c RuntimeChoice) bool { return EffortValueValid(c.Value) }, false),
	}
	if len(result.Models) == 0 && len(result.Efforts) == 0 {
		return nil
	}
	return result
}

// RuntimeModelChoiceValid 判一个会话自报的模型项能不能收：带 Provider 的项 Value 是规范键，
// 具体型号的判定看显式 provider 之后的 model 部分（不从键里反拆）；键本身过长度与形态门。
func RuntimeModelChoiceValid(agent string, c RuntimeChoice) bool {
	if c.Provider == "" {
		return RuntimeModelValueValid(agent, c.Value)
	}
	ref := ModelRef{Provider: c.Provider, Model: ModelPartOf(c.Value, c.Provider)}
	if ref.Key() != c.Value || !ref.Valid() {
		return false
	}
	return RuntimeModelValueValid(agent, ref.Model)
}

// RuntimeModelNativeValid 判原生取值的形态：DSH 的不透明选项串放宽到 ModelNativeMaxLenDSH，其它沿用 ModelValueValid。
func RuntimeModelNativeValid(agent, native string) bool {
	if VendorOf(agent) == "deepseek-harness" {
		return DSRModelValueValid(agent, native)
	}
	return ModelValueValid(native)
}

// copyModelGroup 复制并限长分组；键或中文名缺失、超长、含密钥样式的分组整个丢掉（该项落进默认组）。
func copyModelGroup(g *ModelGroup) *ModelGroup {
	if g == nil || g.Key == "" || len(g.Key) > ModelGroupKeyMaxLen || !ModelValueValid(g.Key) {
		return nil
	}
	ok := func(s string, required bool) bool {
		if s == "" {
			return !required
		}
		return utf8.RuneCountInString(s) <= 80 && !redact.HasSecret([]byte(s))
	}
	if !ok(g.Label.ZH, true) || !ok(g.Label.EN, false) {
		return nil
	}
	out := &ModelGroup{Key: g.Key, Label: g.Label}
	if g.Note != nil && ok(g.Note.ZH, false) && ok(g.Note.EN, false) {
		n := *g.Note
		out.Note = &n
	}
	return out
}

func RuntimeModelValueValid(agent, model string) bool {
	if VendorOf(agent) == "deepseek-harness" {
		return DSRModelValueValid(agent, model)
	}
	return ConcreteModelValue(model)
}
