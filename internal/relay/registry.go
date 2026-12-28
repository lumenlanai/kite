package relay

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// AgentState 是一个 agent 实例在某机上的运行态（映射原型 .ag run|idle|wait）。
type AgentState string

const (
	AgentRunning AgentState = "run"  // 在跑（编译中…）
	AgentIdle    AgentState = "idle" // 空闲
	AgentWaiting AgentState = "wait" // 等审批
)

// AgentInfo 描述机器上的一个 agent **能力**（这台机能驱动哪家 agent）。
//
// 运行态（run / wait / idle）不再挂在 agent 名维度——同 vendor 可并发多实例，挂名会互相
// 覆盖（WS-E 根因③）。State / Detail 改为 relay 构建快照时**从 SessionStore 实时派生**
// （按 machine+agent 聚合活动会话），见 App.buildFleetSnapshot。
type AgentInfo struct {
	Tier          string                  `json:"tier,omitempty"`
	Custom        *wire.CustomAgent       `json:"custom,omitempty"`
	AccountStatus wire.AgentAccountStatus `json:"-"`
	// RunIDEcho is this machine's current answer to "do lifecycle frames echo the relay's runId".
	// It is not persisted: an offline machine must re-announce it on the next hello (D3).
	RunIDEcho bool `json:"-"`
	// Terminal / DeliveredOn are reported capability facts, passed through to the console as-is.
	Terminal     *bool                      `json:"terminal,omitempty"`
	DeliveredOn  wire.DeliveredOn           `json:"deliveredOn,omitempty"`
	Readiness    *bool                      `json:"readiness,omitempty"`
	RuntimeKey   *wire.AgentRuntimeKeyFacts `json:"-"`
	Conversation *wire.ConvSupport          `json:"conversation,omitempty"`
	Caps         *wire.AgentCaps            `json:"caps,omitempty"`
	Sandbox      *wire.AgentSandbox         `json:"sandbox,omitempty"`
	Name         string                     `json:"name"`              // 实例名（claude / codex …）
	Vendor       string                     `json:"vendor"`            // 厂商
	Installed    bool                       `json:"installed"`         // 本机是否真装了该 agent CLI（web 据此置灰未装项）
	Version      string                     `json:"version,omitempty"` // 已装版本
	State        AgentState                 `json:"state"`             // 派生态（注册表里恒为 idle 缺省，快照时回填）
	// ReportChannel 是这台机器上这一家有没有交回工作报告的通道（wire.ReportChannel*，
	// 空 = 旧 daemon 没报）。**内部判据，不下发 web**：用户不需要知道这个词，
	// 他们该看到的是被拒时那句说清「换谁」的话。
	ReportChannel string `json:"-"`
	// LeadCapable 是这一家能不能当领队（wire.LeadCapable*，空 = 旧 daemon 没报）。同样是内部判据。
	LeadCapable string `json:"-"`
	// Models / Efforts 是这台机器上这个 CLI 自己说的可选值（都可空 = 给不出清单）。
	// 不在这里下发 web——它们经 SupportedAgentView 出去（那才是设置界面读的那份）。
	Models  []string `json:"-"`
	Efforts []string `json:"-"`
	// ModelEfforts 是按模型给的思考深度（opencode 2.x，C49）；空 = 这一家不按模型给。
	ModelEfforts map[string][]string `json:"-"`
	ModelLabels  map[string]string   `json:"-"`
	// ModelOptions 是收入口之后的规范目录（含 Native，只在 relay 内部用）：Models / ModelLabels / ModelEfforts / DefaultModel 都以它的键为索引。
	ModelOptions []wire.ModelOption `json:"-"`
	// Features 是按二进制的事实（目前只有 opencode.standalone / opencode.featureProbe）。
	Features      map[string]string `json:"-"`
	DefaultModel  string            `json:"defaultModel,omitempty"`
	DefaultEffort string            `json:"defaultEffort,omitempty"`
	// ModelsRead 是那台机器最近一次读可选模型的结局（nil = 没报过：老接入程序，或还没读过）。
	// 不直接下发 web——经 modelsReadState 折成 readState / reason 再出去。
	ModelsRead *wire.ModelsRead `json:"-"`
	// SelfInstall / Install / InstallReason / Status 是云鸢自管安装的那一家（目前只有 DeepSeek）的安装进度与不可用原因，
	// 含义见 wire.AgentInfo。同样不直接下发 web，经 SupportedAgentView 出去。
	SelfInstall      bool                       `json:"-"`
	Install          string                     `json:"-"`
	InstallReason    string                     `json:"-"`
	InstallState     string                     `json:"-"`
	InstallDownload  *wire.UpdateDownload       `json:"-"`
	InstallProgress  *wire.AgentInstallProgress `json:"-"`
	InstallPlan      *wire.AgentInstallPlan     `json:"-"`
	InstallNeedBytes int64                      `json:"-"`
	InstallPlatform  string                     `json:"-"`
	InstallRetryAt   int64                      `json:"-"`
	// InstallVersion 是这台电脑的接入程序会装的版本，只用于安装预览，不下发网页。
	InstallVersion string `json:"-"`
	// InstallSource 是 daemon 明确上报的「现在用的是哪一份」（wire.AgentInstallSource*，空 = 旧 daemon 没报）。
	InstallSource string        `json:"-"`
	Status        string        `json:"-"`
	AttentionKind AttentionKind `json:"attentionKind,omitempty"` // 等人语义；唯一用户可见分类
	Detail        string        `json:"detail,omitempty"`        // Deprecated: 仅短兼容文案；不得承载 tool key / 动态正文
}

// SupportedAgentView 是「可驱动智能体」弹窗里的一行：kite 支持全集(S) ⋈ 本机已装(I)。
// 与机群树的可见 agents（A∩I）分离——弹窗要列**全 S**（含未装、未允许项）供用户勾选编辑允许集(A)，
// 每项标注本机装没装。S 权威取自 wire.SupportedVendors（离线机 ReportedAgents 空时仍能列全 S、标未装）。
type SupportedAgentView struct {
	Caps          *wire.AgentCaps    `json:"caps,omitempty"`
	Sandbox       *wire.AgentSandbox `json:"sandbox,omitempty"`
	OneShot       *bool              `json:"oneShot,omitempty"` // relay is the authority; R populates it.
	KeySupport    *wire.KeySupport   `json:"keySupport,omitempty"`
	KeyResult     *agentKeyResult    `json:"keyResult,omitempty"`
	Conversation  *wire.ConvSupport  `json:"conversation,omitempty"`
	DefaultModel  string             `json:"defaultModel,omitempty"`
	DefaultEffort string             `json:"defaultEffort,omitempty"`
	Name          string             `json:"name"`              // 实例名 / scope 键（由 wire.SupportedVendors 定义）
	Vendor        string             `json:"vendor"`            // 归一化厂商串
	Display       string             `json:"display"`           // 展示名
	Installed     bool               `json:"installed"`         // 本机是否已装（I）
	Version       string             `json:"version,omitempty"` // 已装版本
	TTYOnly       bool               `json:"ttyOnly,omitempty"` // 仅真 TUI（Windows 无 ConPTY 时会诚实回退失败，web 可提示）
	// Models / Efforts 是这台机器上这个 CLI 自己说的可选值（都可空 = 给不出清单）。
	// 束策略界面据此渲染下拉；空时如实说「请填它认的标识」，绝不编一个清单出来。
	Models       []string            `json:"models,omitempty"`
	Efforts      []string            `json:"efforts,omitempty"`
	ModelEfforts map[string][]string `json:"modelEfforts,omitempty"`
	ModelLabels  map[string]string   `json:"modelLabels,omitempty"`
	// ModelOptions 是与 Models 同序同键的目录视图（去掉 Native；厂商显示名已补全）。
	ModelOptions []wire.ModelOption `json:"modelOptions,omitempty"`
	// ModelsReadState / ModelsReadReason：清单为空时「是没读过，还是读了没读成」（见 modelsReadState）。
	// Runtime DeepSeek also requires a probe from the currently expected source.
	modelCatalogProjected bool
	ModelsReadState       string `json:"modelsReadState,omitempty"`
	ModelsReadReason      string `json:"modelsReadReason,omitempty"`
	ModelsReadAt          string `json:"modelsReadAt,omitempty"`
	ModelsReading         bool   `json:"modelsReading,omitempty"`
	// SelfInstall：这一家由云鸢替用户安装（界面给「安装」按钮，不给安装命令）。目前只有 DeepSeek。
	// Install：请求空窗 wire.AgentInstallRequested，或 daemon 安装进度（wire.AgentInstalling / wire.AgentInstallFailed）。
	// InstallReason：安装失败的原因码（wire.AgentInstallReason*），界面按码查文案。
	// Status：这一家当前不能用的原因码（dsh_key_missing / dsh_update_required），空 = 没有已知障碍。
	SelfInstall      bool                       `json:"selfInstall,omitempty"`
	Install          string                     `json:"install,omitempty"`
	InstallReason    string                     `json:"installReason,omitempty"`
	InstallState     string                     `json:"installState,omitempty"`
	InstallDownload  *wire.UpdateDownload       `json:"installDownload,omitempty"`
	InstallProgress  *wire.AgentInstallProgress `json:"installProgress,omitempty"`
	InstallPlan      *wire.AgentInstallPlan     `json:"installPlan,omitempty"`
	InstallNeedBytes int64                      `json:"installNeedBytes,omitempty"`
	InstallPlatform  string                     `json:"installPlatform,omitempty"`
	InstallRetryAt   int64                      `json:"installRetryAt,omitempty"`
	InstallVersion   string                     `json:"installVersion,omitempty"` // 锁定版本（内部预览用）
	// InstallSource：这一家现在用的是云鸢装的（managed）还是用户自己装的（self）；与 list_agent_installs 的 source 同一口径。
	InstallSource string `json:"installSource,omitempty"`
	Status        string `json:"status,omitempty"`
	// Detection 区分 Installed=false 的两种成因。
	//
	// 🔴 在此之前它们被显示成同一句「未安装」，而下一步完全相反：一种是去装，另一种是装了也没用。
	// 用户 2026-08-14 装好 CodeBuddy 与 DeepSeek Harness 后两家都仍显示未安装，只能自己猜
	// 是不是装的方式不对（不是）——照着装完回到同一个地方，看到的还是那四个字。
	//
	// 判据是干净的：daemon 的探测遍历它**自己二进制里编译进去的**支持全集，并对其中每一家都
	// 上报一条（未装的也报 Installed=false）。所以上报集里连这一项都没有，只可能是这台机器上的
	// 接入程序还不认识这一家——它根本没去找过，重探多少次都不会变，只有升级接入程序才行。
	Detection AgentDetection `json:"detection,omitempty"`
}

// AgentDetection 是 SupportedAgentView.Detection 的稳定词表。空值按 probed 读（老 relay 的回执）。
type AgentDetection string

const (
	// AgentDetectionProbed：这台机器探过这一家，Installed 是客观事实。
	AgentDetectionProbed AgentDetection = "probed"
	// AgentDetectionNotProbed：这台机器上的接入程序不认识这一家，没去找过。
	AgentDetectionNotProbed AgentDetection = "not_probed"
)

// agentsOnly 从 scope.Agents 里剔除终端设置项和空集哨兵，只留下可驱动的智能体。
func agentsOnly(agents []string) []string {
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		if strings.EqualFold(a, wire.SessionKindShell) || strings.EqualFold(a, wire.ScopeAgentShell) || a == scopeNoneSentinel {
			continue
		}
		out = append(out, a)
	}
	return out
}

func (v *SupportedAgentView) applyModelCatalog(catalog modelCatalog) {
	v.modelCatalogProjected = true
	v.Models, v.Efforts = catalog.models, catalog.efforts
	v.ModelEfforts, v.ModelLabels = catalog.modelEfforts, catalog.modelLabels
	v.ModelOptions = publicModelOptions(catalog.options)
	v.DefaultModel, v.DefaultEffort = catalog.defaultModel, catalog.defaultEffort
	v.ModelsReadState, v.ModelsReadReason = catalog.readState, catalog.reason
}

// buildSupportedAgents 把 kite 支持全集(S)与本机已装探测(I)合并成弹窗视图。
// 顺序随 wire.SupportedVendors（稳定）；未在 reported 里的 vendor = 这台机器没探过它（见 Detection）。
func buildSupportedAgents(reported []AgentInfo, runtimeV1 ...bool) []SupportedAgentView {
	byName := make(map[string]AgentInfo, len(reported))
	for _, a := range reported {
		byName[a.Name] = a
	}
	// 一条都没上报 = 这台机器从来没连上来过（离线机、刚接入还没握手）。这既不是「探过没装」
	// 也不是「接入程序太旧」，此时不做任何成因判断——不知道就不说，别把离线说成版本旧。
	everReported := len(reported) > 0
	out := make([]SupportedAgentView, 0, len(wire.SupportedVendors))
	for _, s := range wire.SupportedVendors {
		v := SupportedAgentView{Name: s.Name, Vendor: s.Vendor, Display: s.Display, TTYOnly: s.TTYOnly}
		if a, ok := byName[s.Name]; ok {
			v.Installed = a.Installed
			v.Version = a.Version
			v.Conversation = a.Conversation
			v.Caps = a.Caps
			v.Sandbox = a.Sandbox
			v.Models = append([]string(nil), a.Models...)
			v.ModelOptions = publicModelOptions(optionsForModels(a.Models, a.ModelOptions, a.ModelLabels))
			v.Efforts = append([]string(nil), a.Efforts...)
			v.DefaultModel, v.DefaultEffort = safeDefaultModel(a.DefaultModel), safeDefaultEffort(a.DefaultEffort)
			v.ModelsReadState, v.ModelsReadReason = modelsReadState(a, len(v.Models) > 0)
			if a.ModelsRead != nil {
				v.ModelsReading = a.ModelsRead.Reading
				if !a.ModelsRead.At.IsZero() {
					v.ModelsReadAt = a.ModelsRead.At.UTC().Format(time.RFC3339Nano)
				}
			}
			v.SelfInstall, v.Install, v.InstallReason, v.Status = a.SelfInstall, a.Install, a.InstallReason, a.Status
			v.InstallVersion = a.InstallVersion
			v.InstallDownload = copyUpdateDownload(a.InstallDownload)
			v.InstallSource = agentInstallSource(a)
			// 经用户确认：原始新原因留在存储中，旧兼容只在出站时生成。
			if a.InstallState != "" {
				if len(runtimeV1) > 0 && runtimeV1[0] {
					v.InstallState = a.InstallState
					v.InstallProgress = copyInstallProgress(a.InstallProgress)
					v.InstallPlan = copyInstallPlan(a.InstallPlan)
					v.InstallNeedBytes, v.InstallPlatform, v.InstallRetryAt = a.InstallNeedBytes, a.InstallPlatform, a.InstallRetryAt
				} else {
					v.Install, v.InstallReason = wire.LegacyAgentInstallFields(a.InstallState, a.InstallReason)
				}
			}
			v.Detection = AgentDetectionProbed
		} else if everReported {
			v.Detection = AgentDetectionNotProbed
		}
		out = append(out, v)
	}
	return out
}

// Machine 是机群里的一台机器（映射原型 .fcard / .m）。
//
// Agents 是**可见 agents**（本机已装 ∩ token scope，web 据此展示）；ReportedAgents 是 daemon 自报的
// **完整能力集**（scope 过滤前），不下发给 web，仅供 relay 在 scope 改动 / 重启回填后回算可见 agents
// （scope 改了就地重过滤、不必等 daemon 重连；离线机重启后也能回填已知能力集）。
// MachineUpdateRunSummary is the externally visible summary of one update.
type MachineUpdateRunSummary struct {
	RunID       string    `json:"runId"`
	Target      string    `json:"target"`
	FinishedAt  time.Time `json:"finishedAt"`
	Outcome     string    `json:"outcome"`
	NotReopened int       `json:"notReopened"`
}

type Machine struct {
	UpdateNotifiedTarget string                  `json:"updateNotifiedTarget,omitempty"`
	UpdateNotifiedAt     time.Time               `json:"updateNotifiedAt,omitzero"`
	UpdateFailures       int                     `json:"updateFailures,omitempty"`
	UpdateWaitingFor     []wire.UpdateWaitReason `json:"updateWaitingFor,omitempty"`
	BelowMin             *wire.UpdateWaitReason  `json:"-"`
	LegacyData           []string                `json:"legacyData,omitempty"`
	LastUpdateDownload   *wire.UpdateDownload    `json:"-"`
	DeviceKind           string                  `json:"deviceKind"`
	ServerID             string                  `json:"serverId,omitempty"`
	ContainerID          string                  `json:"containerId,omitempty"`
	Power                string                  `json:"power,omitempty"`
	Retired              bool                    `json:"retired,omitempty"`
	ID                   string                  `json:"id"`
	Hostname             string                  `json:"hostname,omitempty"`
	// OS —— 该机操作系统（daemon hello.OS=runtime.GOOS：linux/darwin/windows）。
	// 供 web 按 OS 给对的命令文案（删除/卸载/shell/安装引导）+ 离线重拉引导（需求7）。落库（持久化）：
	// 离线机 daemon 已断连，但 web 仍要据其 OS 给恢复引导，故跨重启回填（不同于实时态的 DaemonVersion/Metrics）。
	// 空=旧 daemon 未上报 → web 回落「多平台全列」，零回归。
	OS          string `json:"os,omitempty"`
	DisplayName string `json:"displayName,omitempty"` // 用户网页改的别名；空则 web 回退 hostname||id
	// MentionName —— 对话里 @ 提到这台电脑时用的名字（D-INPUT）：同名时已带区分。快照里现算、不落库，
	// 只由 assignMentionNames 一处产出（候选含离线机，连接状态不是输入），网页与 list_machines 都只用不算。
	MentionName string `json:"mentionName,omitempty"`
	Mentionable bool   `json:"mentionable"`
	// Purposes / Dispatchable / PurposesUnknown —— 设备用途标签（· C12），由 buildFleetSnapshotFor 按账号的
	// 用途表现算后填入，不存在 registry 里（用途是账号级的，库里读，缓存见 purposeService）。
	// PurposesUnknown：relay 暂时读不到这台电脑的用途，此时 Dispatchable=false（fail closed）。
	Purposes        []MachinePurpose `json:"purposes"`
	Dispatchable    bool             `json:"dispatchable"`
	PurposesUnknown bool             `json:"purposesUnknown,omitempty"`
	Online          bool             `json:"online"`
	// DaemonVersion —— 该机 daemon 上报的当前**基线**版本（hello.Version；[
	// 选项 A] 已剥 -rcN）。web 机群视图据它展示（版本分布，WS-6）——生产不再现 rcN。实时态、随重连刷新。
	DaemonVersion            string   `json:"daemonVersion,omitempty"`
	DaemonStartedAt          string   `json:"daemonStartedAt,omitempty"`
	RestartResumableSessions []string `json:"-"`
	// DaemonBuildRef —— 该机 daemon 上报的完整 build 标识（hello.BuildRef，含 -rcN）。
	// **不对外当版本展示**，relay 自更新方向比对优先用它（同基线线内多 RC 区分「该升不升」）；web 可在
	// title 浮层带它供排查。空=旧 daemon 未报（relay 自更新回落用 DaemonVersion 比对）。实时态。
	DaemonBuildRef string `json:"daemonBuildRef,omitempty"`
	// UpgradeStatus —— 该机最近一次自更新的状态，供 web 机群视图展示升级进展 / 失败。
	// 取值：空=无升级活动 / "upgrading" / "ok"(replaced) / "failed"(验签/sha256/版本不符等) /
	// "rolled-back"(launcher 回滚过、hello 报了 failed-versions) / "blocked"(命中已知坏版本拒装)。
	// 实时态、不持久化（同 Metrics）。UpgradeDetail 是最近一次告警/失败的简要原因。
	UpgradeStatus    string                 `json:"upgradeStatus,omitempty"`
	LauncherRecovery *wire.LauncherRecovery `json:"launcherRecovery,omitempty"`
	// UpgradePendingTarget —— 该机**该升而未升**时的目标版本。空 = 已在目标版本 / 自更新
	// 总开关关着 / 目标未配 / 版本串比不出来。
	//
	// 为什么要有它：自更新对有活跃会话的机器会一直避让（不强退会话，这是红线），但避让此前对用户**完全
	// 不可见**——daemon 上报的 deferred 事件被映射成空徽标，机群里只剩一个旧版本号，看不出「有更新正在
	// 等这台机器空下来」。用户主力机因此连续三轮开窗全被跳过、落后五个版本；更糟的是修好的东西到不了
	// 那台机器，用户在旧版上反复复现已修的毛病，还以为是修法无效。
	//
	// 由快照按 relay 侧权威事实**现算**（该机当前版本 vs fleet 目标），不依赖 daemon 事件时序——事件会
	// 因 relay 重启或机器重连而丢，「该不该升」这件事不该跟着丢。实时态、不落库。
	UpgradePendingTarget string `json:"upgradePendingTarget,omitempty"`
	// UpgradeWaitingSessions —— 有更新在等时，这台机器上还在跑、更新要等它们结束的会话数。
	// 「等这台机器空下来」对一台一直有人在用的机器等于永远：说清在等几个会话，用户才知道该不该点「现在更新」。
	UpgradeWaitingSessions int `json:"upgradeWaitingSessions,omitempty"`
	// UpgradeBlockers —— daemon 随心跳上报的「拦住自更新的事项」清单，是设备卡 / 弹框 / MCP 里「还在等几个」的唯一来源
	// （UpgradeWaitingSessions 是活动会话与在途启动的并集计数）。UpgradeBlockersKnown=false 表示 daemon 没报（旧版本或刚接入还没收到心跳）：
	// 这时不显示个数，也不拿 relay 库里的会话数顶替。离线时清空。实时态、不落库。
	UpgradeBlockers      []wire.UpgradeBlocker    `json:"upgradeBlockers,omitempty"`
	UpgradeBlockersKnown bool                     `json:"upgradeBlockersKnown,omitempty"`
	UpdateState          string                   `json:"updateState,omitempty"`
	UpdateStateSince     *time.Time               `json:"updateStateSince,omitempty"`
	UpdateWaitingSince   *time.Time               `json:"updateWaitingSince,omitempty"`
	UpdateIdleSessions   *int                     `json:"updateIdleSessions,omitempty"`
	UpdateHeld           bool                     `json:"updateHeld,omitempty"`
	UpdateUnavailable    string                   `json:"updateUnavailable,omitempty"`
	UpdateWindowUntil    *time.Time               `json:"updateWindowUntil,omitempty"`
	UpdateScheduleMode   string                   `json:"updateScheduleMode,omitempty"`
	UpdateScheduledUntil *time.Time               `json:"updateScheduledUntil,omitempty"`
	UpdateLastRun        *MachineUpdateRunSummary `json:"updateLastRun,omitempty"`
	// DeliveryNeedsUpdate —— 这台电脑在线、但接入程序太旧收不到对话模式的消息（没声明 term.deliver.v2）。
	// 与 queueSessionDelivery 拒绝时用的是同一个判断，快照里现算、不落库；界面据它在选电脑时标「需更新」。
	DeliveryNeedsUpdate bool `json:"deliveryNeedsUpdate,omitempty"`
	// DualInstanceSuspect —— 疑似同机双 daemon 实例互顶：实时态、不落库；
	// web 机群视图琥珀徽标提示 + 指引检查重复安装。平静后干净接入时撤。
	DualInstanceSuspect bool        `json:"dualInstanceSuspect,omitempty"`
	UpgradeDetail       string      `json:"upgradeDetail,omitempty"`
	UpgradeFailure      string      `json:"upgradeFailure,omitempty"` // while "failed": download, verify, permission, selfcheck or other
	UpgradeRetryAt      *time.Time  `json:"upgradeRetryAt,omitempty"` // when it is tried again by itself, if it is
	Workspace           string      `json:"workspace,omitempty"`
	Agents              []AgentInfo `json:"agents"`
	CustomAgentsRev     *int64      `json:"customAgentsRev,omitempty"`
	ReportedAgents      []AgentInfo `json:"-"` // 完整能力集（scope 过滤前），内部用、不下发 web
	// SupportedAgents —— kite 支持全集(S) ⋈ 本机已装(I)， 供 owner「可驱动智能体」弹窗
	// 列全 S + 标已装/未装。per-actor 视图字段（仅 buildFleetSnapshotFor 为 owner 填；grantee 不填，
	// 弹窗是 owner-only）。快照态、不持久化（S 静态 + I 随 ReportedAgents）。
	SupportedAgents []SupportedAgentView `json:"supportedAgents,omitempty"`
	// AllowedAgents —— 该机允许集 A（scope.Agents 原样）， 弹窗勾选态的真相源
	// （不再从可见 agents 反推）。空=不限（全 S 允许）。per-actor（同 SupportedAgents，owner-only）。
	AllowedAgents []string  `json:"allowedAgents,omitempty"`
	ConnectedAt   time.Time `json:"connectedAt,omitempty"`
	LastSeen      time.Time `json:"lastSeen,omitempty"`
	// OfflineSince —— 本机「转离线那一刻」（修 #9）。LastSeen 在线期每帧刷新、转离线时不动，故离线时长不能用
	// LastSeen 起算（会复用接近上线时刻的旧值→「在线 10m」变「离线 10m」）。Disconnect/SweepStale 转离线时钉 now、
	// Connect 重连清零；web 离线标签优先用它、为空（旧 relay / 跨重启 hydrate）回落 LastSeen。**不参与 grace 收尸
	// 判定（仍用 LastSeen），故不影响僵死会话收尸时序**——与 LastSeen 解耦是为零回归。
	OfflineSince time.Time `json:"offlineSince,omitempty"`
	// offlineNotified —— 该机是否已就本次 online→offline 转变外发过「机器离线」通知（去重用）。
	// 内存态、不下发 web（unexported 不被 MarshalJSON 序列化）；Connect 重连清零，故每段离线只发一次。
	offlineNotified bool
	Pending         int `json:"pending"` // 该机待审批数（牵丝金角标 ⚑）
	// ShellAllowed is the owner-visible, explicit grant for agents to use this computer's terminal.
	ShellAllowed bool `json:"shellAllowed,omitempty"`
	// ShellEnabled is the last reported local terminal state, with nil meaning unknown.
	ShellEnabled  *bool `json:"shellEnabled,omitempty"`
	FileTreeWatch bool  `json:"fileTreeWatch,omitempty"`
	// ShellOffReason is local_off or update_required when ShellEnabled is false.
	ShellOffReason string                     `json:"shellOffReason,omitempty"`
	AdminRun       *wire.AdminRunAvailability `json:"adminRun,omitempty"`
	AdminRunActive *AdminRunActiveView        `json:"adminRunActive,omitempty"`
	adminRunBootID string
	adminRunCap    bool
	// CredFileFallback —— 该机 daemon 凭证存储已降级为 0600 文件（headless 无
	// Secret Service，keyring 失败自动回退）。web 机器详情标注 + 修复指引。实时态、不持久化（随
	// hello 刷新）；false/缺 = keyring 正常 / 旧 daemon 未报。
	CredFileFallback bool `json:"credFileFallback,omitempty"`
	// FsAuthPending —— 该机受系统权限保护、当前不可访问的常用目录（macOS TCC 预检：
	// 待授权/被拒展示名，如 ~/Documents）。daemon hello / fs.auth.updated 上报；web 新开终端与选目录面
	// 显示授权待办 + 修复指引。实时态、不持久化（随重连刷新）；切片只整体替换、绝不原地改（同 Metrics，
	// 防 cloneMachine 浅拷后并发序列化 data race）。空/缺 = 无待办（全通过 / 非 darwin / 旧 daemon 未报）。
	FsAuthPending []string `json:"fsAuthPending,omitempty"`
	// Workspaces —— 该机 scope 允许的工作区前缀（接入后按机器设置工作区，OS 感知 + 终端联动）。
	// buildFleetSnapshot 据 scope.Workspaces 回填，供 web「机器设置」回显现态 + 新建终端时联动提示/约束。
	// 空=不限目录（scope.Workspaces 为空）。仅快照态、不持久化（权威落在 authn token scope）。
	Workspaces []string `json:"workspaces,omitempty"`
	// DefaultAgent —— 该机默认 agent（[B9 真机验反馈]）：buildFleetSnapshot 据 scope.DefaultAgent 回填，
	// 供 web「机器设置」回显 + 新建终端/委派预选并标「默认」。空=未设。仅快照态、不持久化（权威落 token scope）。
	DefaultAgent string `json:"defaultAgent,omitempty"`
	// DefaultWorkspace / WorkspaceSource / ReportedWorkspace / DefaultWorkspaceStale —— 默认工作目录的来源说明（快照态、不持久化）。
	// Workspace 在快照里已是**生效值**：用户设的目录（落在可访问目录内时）优先，否则是机器自己上报的目录。
	// DefaultWorkspace=用户设的值（owner 回显用）；WorkspaceSource="custom"|"machine"；ReportedWorkspace=机器自己上报的目录
	// （仅用户设过值时下发，供「恢复为机器自带」说明）；DefaultWorkspaceStale=用户设的值已落到可访问目录之外、当前不生效。
	DefaultWorkspace      string `json:"defaultWorkspace,omitempty"`
	WorkspaceSource       string `json:"workspaceSource,omitempty"`
	ReportedWorkspace     string `json:"reportedWorkspace,omitempty"`
	DefaultWorkspaceStale bool   `json:"defaultWorkspaceStale,omitempty"`
	// AgentOrder —— owner 配置的 agent 展示顺序；快照态，权威落 token scope JSON。
	// 不参与 registry 的能力过滤或执行，只供各端一致排序。
	AgentOrder []string `json:"agentOrder,omitempty"`
	// AgentPermissions —— 该机「各 agent 默认权限档」（agent 实例名 → vendor 专属档位串）：
	// buildFleetSnapshot 据 scope.AgentPermissions 回填，供 web 机器设置回显 + 新建终端按选中 agent
	// 带默认档起会话。空=未配（全原生默认）。仅快照态、不持久化（权威落 token scope）；只整体替换、
	// 绝不原地改（同 Workspaces，防 cloneMachine 浅拷后并发序列化 data race）。
	AgentPermissions map[string]string `json:"agentPermissions,omitempty"`
	// Metrics —— 本机 host 资源指标（[#8]）：随心跳上行；SetMetrics 每次赋**新指针**（不可变快照），绝不原地
	// 改字段——否则 cloneMachine 浅拷出的副本与之共享指针，并发 JSON 序列化时触发 data race。omitempty：无指标
	// 的机器（旧 daemon）不下发空对象、web 回落不显指标。不持久化（实时值，同 Effort/Kind）。
	Metrics *MachineMetrics `json:"metrics,omitempty"`
	// LastDisconnect —— 该机 daemon 重连 hello 上报的「上一条出站连接怎么断的」诊断（[
	// P0-1 可观测]，wire.DisconnectInfo：reason/uptimeMs/errText）。供云端不必登客户机抓 daemon.log 即可看
	// 断连模式（如某机反复断、每次仅存活 0.4s、reason=conn_reset）。实时态、不持久化（同 Metrics，随重连刷新）；
	// 这里 仅存机器态 + relay 结构化日志，透出 web 卡片（AC-D8）为可选后续。空=旧 daemon 不报 / 该机首连。
	LastDisconnect *wire.DisconnectInfo `json:"lastDisconnect,omitempty"`
	// Owned —— 该机对**接收快照的 actor** 是否本人拥有：owner / 无主 / dev 逃生 → true；
	// 经分享 grant 可见 → false。**per-actor 视图字段**，仅 buildFleetSnapshotFor 按 actor 填（registry 全局态不填）。
	// web 据此对 !owned 机器移除 owner-only 菜单项（rename / scope / 删除 / 再分享）。无 omitempty——必显式下发。
	Owned bool `json:"owned"`
	// SharedFrom —— 该机经分享 grant 对 grantee 可见时的来源标记（徽标「来自 138****8888」）。
	// per-actor 视图字段（同 Owned）；owner 看自己机器 → nil。
	SharedFrom *ShareFrom `json:"sharedFrom,omitempty"`

	// upgradeRetryTarget is the version UpgradeRetryAt was worked out for.
	upgradeRetryTarget string
}

// ShareFrom 是被分享机器对 grantee 的来源徽标信息。
type ShareFrom struct {
	PhoneMasked string `json:"phoneMasked"` // 分享者手机号脱敏（best-effort，空 → 前端回落「来自分享」）
}

// MarshalJSON 让 time.Time 字段的 omitempty 真正生效（修 离线时长整型溢出）。
//
// 根因：Go 的 `json:",omitempty"` 对 time.Time 这类**非空 struct 永远不判空**——零值
// （`0001-01-01T00:00:00Z`，公元 1 年）照样被序列化下发，web humanSince 拿 `Date.now()-公元1年`
// ≈ 2000 余年 → 天文数字离线时长。这里把三个时间字段在零值时显式置 nil（`*time.Time`），
// 让真正的 omitempty 省略掉它们；非零值原样下发。内部仍用 time.Time（不波及 Connect/repo/clone 调用点）。
func (m Machine) MarshalJSON() ([]byte, error) {
	type alias Machine // 借别名避免 MarshalJSON 递归
	out := struct {
		alias
		ConnectedAt  *time.Time `json:"connectedAt,omitempty"`
		LastSeen     *time.Time `json:"lastSeen,omitempty"`
		OfflineSince *time.Time `json:"offlineSince,omitempty"`
	}{alias: alias(m)}
	if !m.ConnectedAt.IsZero() {
		out.ConnectedAt = &m.ConnectedAt
	}
	if !m.LastSeen.IsZero() {
		out.LastSeen = &m.LastSeen
	}
	if !m.OfflineSince.IsZero() {
		out.OfflineSince = &m.OfflineSince
	}
	return json.Marshal(out)
}

// MachineMetrics 本机 host 资源指标（[#8]）：daemon gopsutil 周期采集、随心跳上行；web 机器卡片定时展示。
type MachineMetrics struct {
	FileDescriptors *wire.FileDescriptorUsage `json:"fileDescriptors,omitempty"`
	CPUPercent      float64                   `json:"cpuPercent"`
	MemUsedPercent  float64                   `json:"memUsedPercent"`
	DiskUsedPercent float64                   `json:"diskUsedPercent"` // 各本地磁盘里最满的一块（旧 daemon 只报系统盘一块）
	// 按盘明细（Windows 各盘符 / Linux·macOS 各本地磁盘）；旧 daemon 不报则为空，网页与 MCP 只用上面的单值。
	// 整切片替换、绝不原地改（同 Metrics：cloneMachine 浅拷）。
	Disks []DiskMetric `json:"disks,omitempty"`
	At    time.Time    `json:"at"`
}

// DiskMetric 是一块本地磁盘的占用。
type DiskMetric struct {
	Mount       string  `json:"mount"`
	Label       string  `json:"label,omitempty"` // 卷标（Windows）；没有就省略
	TotalBytes  uint64  `json:"totalBytes"`
	UsedBytes   uint64  `json:"usedBytes"`
	UsedPercent float64 `json:"usedPercent"`
}

const maxMachineDisks = 16

// diskMetricsFromWire 把心跳里的按盘明细收成存储态：限条数、限名长、占比夹到 0-100，空名丢弃。
func diskMetricsFromWire(in []wire.DiskUsage) []DiskMetric {
	if len(in) == 0 {
		return nil
	}
	out := make([]DiskMetric, 0, min(len(in), maxMachineDisks))
	for _, d := range in {
		mount := strings.TrimSpace(d.Mount)
		if mount == "" || len(out) >= maxMachineDisks {
			continue
		}
		if r := []rune(mount); len(r) > 64 {
			mount = string(r[:64])
		}
		label := strings.TrimSpace(d.Label)
		if r := []rune(label); len(r) > 32 {
			label = string(r[:32])
		}
		out = append(out, DiskMetric{Mount: mount, Label: label, TotalBytes: d.TotalBytes, UsedBytes: d.UsedBytes, UsedPercent: math.Max(0, math.Min(100, d.UsedPercent))})
	}
	return out
}

// Registry 维护机群注册表与每机在线态（[architecture ]）。
//
// repo 非 nil（接 MySQL）时，机器接入 upsert 进 machines 表，relay 重启后 Hydrate 回填
// （online=false 占位等重连）—— relay 重启不再「机器丢了」。repo nil 退纯内存。
type Registry struct {
	mu       sync.RWMutex
	machines map[string]*Machine
	// Checkpoint I/O is serialized separately from heartbeats and tracks only
	// successfully persisted observations.
	checkpointMu    sync.Mutex
	checkpointSeen  map[string]time.Time
	noteRuntimeCA1  func(string, time.Time, bool)
	flushRuntimeCA1 func(context.Context) error
	now             func() time.Time
	repo            MachineRepo
	log             *zap.Logger
	// retryStopped, when set, hides a retry time that will not happen. It is
	// called without the registry lock.
	retryStopped func(machineID, target string) bool
	// onRemoved 在一台机器被永久移除后调用（App 装配：清掉它的用途引用）。nil = 无。
	onRemoved func(id string)
}

// NewRegistry 构建空注册表（纯内存，重启即丢——仅本地 / 单测）。
func NewRegistry() *Registry {
	return NewRegistryWithRepo(nil, nil)
}

// NewRegistryWithRepo 构建带持久层的注册表；repo 非 nil 时机器落库 + 可 Hydrate 回填。
func NewRegistryWithRepo(repo MachineRepo, log *zap.Logger) *Registry {
	if log == nil {
		log = zap.NewNop()
	}
	return &Registry{
		machines: make(map[string]*Machine),
		now:      time.Now,
		repo:     repo,
		log:      log,
	}
}

// Hydrate 从 machines 表回填已知机器（relay 启动调一次，仿 sessions.Hydrate）。
// 回填的机器 online=false（重启瞬间无 live 连接），等 daemon 重连 Connect 转 true。
func (r *Registry) Hydrate(heartbeatTimeout ...time.Duration) error {
	if r.repo == nil {
		return nil
	}
	rows, err := r.repo.LoadMachines()
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	timeout := 45 * time.Second
	if len(heartbeatTimeout) > 0 && heartbeatTimeout[0] > 0 {
		timeout = heartbeatTimeout[0]
	}
	var lastAlive time.Time
	for _, rec := range rows {
		if rec.LastSeen.After(lastAlive) {
			lastAlive = rec.LastSeen
		}
	}
	for _, rec := range rows {
		// Downtime is irrelevant. Include one checkpoint interval of sampling
		// uncertainty when a newer connect/capability report advances the maximum.
		stale := rec.LastSeen.IsZero() || lastAlive.Sub(rec.LastSeen) > timeout+machineLastSeenCheckpointInterval+machineOfflineNotifyGrace
		var offlineSince time.Time
		if !stale {
			offlineSince = now
		}
		if _, ok := r.machines[rec.ID]; ok {
			continue
		}
		// 回填完整能力集（10b）：可见 agents 先以完整集兜底（重启瞬无 scope 上下文，
		// App 启动时随即对每台机调 ApplyScope 按真实 scope 重过滤）。
		reported := rec.Agents
		r.machines[rec.ID] = &Machine{
			ID:              rec.ID,
			Retired:         rec.Retired,
			Hostname:        rec.Hostname,
			OS:              rec.OS, // 跨重启回填 OS：离线机 web 仍据此给恢复引导
			DisplayName:     rec.DisplayName,
			Workspace:       rec.Workspace,
			Online:          false, // 等 daemon 重连转 true（KITE-AC-F1-02）
			Agents:          append([]AgentInfo(nil), reported...),
			ReportedAgents:  reported,
			LastSeen:        rec.LastSeen,
			OfflineSince:    offlineSince, // Recent relative to the previous relay's last-alive point.
			offlineNotified: stale,        // Long-offline machines stay quiet until their next connection.
		}
	}
	return nil
}

// PrepareEnrollment 先把「已入册、尚未 hello」的机器占位持久化，但不发布到内存视图。
// postEnroll 在 owner token 已安全落库后才调用 PublishEnrollment，因此并发 REST 读取不会在
// owner 未确定的短窗里把无主占位泄露给其他账号。
func (r *Registry) PrepareEnrollment(id, hostname string) (inserted bool, err error) {
	if r.repo == nil {
		return false, nil
	}
	return r.repo.EnsureMachine(MachineRecord{
		ID: id, Hostname: strings.TrimSpace(hostname), Agents: []AgentInfo{}, LastSeen: r.now(),
	})
}

// ConfirmEnrollment 在 owner/token 已原子落库后确认持久占位。Relay 若在 Prepare 与本调用之间退出，
// pending 行不会被下一进程 Hydrate，因而不会按历史“无主机器”兼容规则泄露给其它账号。
func (r *Registry) ConfirmEnrollment(id string) error {
	if r.repo == nil {
		return nil
	}
	return r.repo.ConfirmEnrollment(id)
}

// PublishEnrollment 把已完成 owner+token 落库的机器发布为离线条。已有在线/离线机器保持原状态，
// 防重复 enroll 把活机误切离线或清掉 daemon 已上报能力。
func (r *Registry) PublishEnrollment(id, hostname string) bool {
	return r.publishEnrollment(id, hostname)
}

func (r *Registry) publishEnrollment(id, hostname string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.machines[id]; ok {
		return false
	}
	now := r.now()
	r.machines[id] = &Machine{
		ID:             id,
		Hostname:       strings.TrimSpace(hostname),
		Online:         false,
		Agents:         []AgentInfo{},
		ReportedAgents: []AgentInfo{},
		LastSeen:       now,
		OfflineSince:   now,
	}
	return true
}

// RollbackPreparedEnrollment 仅回滚 PrepareEnrollment 明确新插入的占位。用于 token 签发失败；
// 既有机器绝不删除。内存尚未 Publish，无需改视图。
func (r *Registry) RollbackPreparedEnrollment(id string, inserted bool) {
	if !inserted || r.repo == nil {
		return
	}
	if err := r.repo.RemoveMachine(id); err != nil {
		r.log.Warn("kite-relay: 入册失败后回滚离线占位失败", zap.Error(err), zap.String("machine", id))
	}
}

// Connect 标记机器上线（daemon 出站连上、握手完成）。重连即复位在线（KITE-AC-F1-02）。
//
// reported 是 daemon 自报的**完整能力集**（scope 过滤前）；scope 是该机 token 的 scope。
// 可见 agents = reported ∩ scope（filterAgentsByScope）。完整能力集落库（10b 跨重启回填）。
//
// 返回 wasOffline —— 本次连接是否构成真实的「离线→在线」跳变（首次接入或先前离线）。供调用方只在
// 真跳变时记「机器上线」审计，不把 reconnect 竞态 / 互踢替换（机器本就在线、只是换了条连接）误记成一次
// 上线（生产实测双 daemon 互踢每 ~20s 刷一对上下线，污染审计）。
func (r *Registry) Connect(id, hostname, workspace string, reported []AgentInfo, scope MachineScope, customRev ...*int64) (wasOffline bool) {
	r.mu.Lock()
	now := r.now()
	m, ok := r.machines[id]
	if !ok {
		m = &Machine{ID: id}
		r.machines[id] = m
	}
	wasOffline = !m.Online // 首次接入（新建 m.Online 零值 false）或先前离线 → 真「上线」跳变
	m.Hostname = hostname
	m.Workspace = workspace
	m.CustomAgentsRev = nil
	if len(customRev) > 0 && customRev[0] != nil && *customRev[0] >= 0 {
		rev := *customRev[0]
		m.CustomAgentsRev = &rev
	} else {
		reported = registeredAgentInfos(reported)
	}
	m.ReportedAgents = reported
	m.Agents = filterAgentsByScope(reported, scope)
	m.Online = true
	m.ConnectedAt = now
	m.LastSeen = now
	m.OfflineSince = time.Time{} // 重连即在线，清离线起点（修 #9）
	m.offlineNotified = false    // 重连清「已发离线通知」标记，下段离线可再发
	// 阻挡清单属于连接：新连接（含直接顶替活连接）在报出首个心跳前一律「未知」，
	// 升级评估据此等待，不按旧连接的空清单发关停。
	m.UpgradeBlockers, m.UpgradeBlockersKnown = nil, false
	r.mu.Unlock()
	r.checkpointMu.Lock()
	delete(r.checkpointSeen, id)
	r.checkpointMu.Unlock()
	r.persist(id, hostname, workspace, reported, now)
	if r.noteRuntimeCA1 != nil {
		r.noteRuntimeCA1(id, now, true)
	}
	return wasOffline
}

// SetDaemonVersion 记某机 daemon 上报的当前基线版本 + 完整 build 标识。
// 单列方法、不改 Connect 签名（Connect 调用点多），daemon 接入时在 Connect 后调用。version=基线（展示用、
// 已剥 -rcN）；buildRef=完整 build 标识（含 -rcN，供 relay 自更新精确比对，可空=旧 daemon）。机器不存在则忽略。
func (r *Registry) SetDaemonVersion(id, version, buildRef string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.DaemonVersion = version
		m.DaemonBuildRef = buildRef
	}
}

// SetLastUpdateDownload replaces the last observation on every hello, including nil.
func (r *Registry) SetLastUpdateDownload(id string, d *wire.UpdateDownload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		if d == nil {
			m.LastUpdateDownload = nil
		} else {
			v := *d
			m.LastUpdateDownload = &v
		}
	}
}

func (r *Registry) SetBelowMin(id string, reason *wire.UpdateWaitReason) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.machines[id]
	if m == nil || m.Retired || m.BelowMin == nil && reason == nil {
		return false
	}
	if reason == nil {
		m.BelowMin, m.UpdateWaitingFor = nil, nil
		return true
	}
	if m.BelowMin != nil && *m.BelowMin == *reason {
		return false
	}
	value := *reason
	m.BelowMin = &value
	m.UpdateWaitingFor = []wire.UpdateWaitReason{value}
	return true
}

func (r *Registry) ClearBelowMin(id string) {
	r.SetBelowMin(id, nil)
}

func (r *Registry) SetLegacyData(id string, values []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.machines[id]
	if m == nil || slices.Equal(m.LegacyData, values) {
		return false
	}
	m.LegacyData = slices.Clone(values)
	return true
}

func (r *Registry) SetFileTreeWatch(id string, watch bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.machines[id]; m != nil {
		m.FileTreeWatch = watch
	}
}

// SetMachineOS 记某机操作系统（daemon hello.OS=runtime.GOOS）。仿 SetDaemonVersion
// 单列方法、不改 Connect 签名（调用点多）。**落库**（与 DaemonVersion 纯内存不同）：离线机 daemon 已断连，
// 但 web 仍要据其 OS 给恢复引导，故跨重启回填。os 空（旧 daemon 不报）→ 不覆盖已知值。机器不存在则忽略。
func (r *Registry) SetMachineOS(id, os string) {
	if os == "" {
		return
	}
	r.mu.Lock()
	m, ok := r.machines[id]
	if ok {
		m.OS = os
	}
	r.mu.Unlock()
	if ok && r.repo != nil {
		if err := r.repo.UpdateMachineOS(id, os); err != nil {
			r.log.Warn("kite-relay: 机器 OS 落库失败", zap.Error(err), zap.String("machine", id))
		}
	}
}

// SetLastDisconnect 记某机 daemon 重连 hello 上报的「上次断连诊断」。
// 仿 SetMachineOS/SetDaemonVersion 单列方法、不改 Connect 签名。实时态、**不落库**（同 Metrics，随重连刷新）。
// info 为 nil（旧 daemon 不报 / 首连无上一次）→ 不覆盖（保留已有诊断，避免重连首帧把历史抹掉）。机器不存在则忽略。
func (r *Registry) SetLastDisconnect(id string, info *wire.DisconnectInfo) {
	if info == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.LastDisconnect = info
	}
}

// SetShellEnabled 记某机 daemon 物理 shell 闸现态（hello.AllowShell）。仿
// SetLastDisconnect 单列方法、不改 Connect 签名。实时态、**不落库**（随重连刷新）。v 为 nil（旧 daemon
// 不报）→ 不覆盖（三态语义：未知就保持未知/上次值，web 不置灰）。机器不存在则忽略。
func (r *Registry) SetShellEnabled(id string, v *bool, defaultOn bool) {
	if v == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.ShellEnabled = v
		m.ShellOffReason = ""
		if !*v {
			m.ShellOffReason = "update_required"
			if defaultOn {
				m.ShellOffReason = "local_off"
			}
		}
	}
}

func (r *Registry) SetAdminRun(id, bootID string, available *wire.AdminRunAvailability, cap bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.machines[id]; m != nil {
		m.AdminRun, m.adminRunBootID, m.adminRunCap = available, bootID, cap
	}
}

// SetFsAuthPending 记某机受保护目录授权待办（macOS TCC 预检，hello.FsAuthPending /
// fs.auth.updated）。实时态、不落库（随重连刷新）。**整切片替换、绝不原地改**（同 Metrics：cloneMachine
// 浅拷后并发序列化防 data race）。空/ nil = 无待办（清空）——与 SetShellEnabled 的三态不同：本状态
// 「旧 daemon 不报」与「无待办」对 web 同义（都不显示），无需区分，一律覆盖。
// 返回值报告是否真变了：daemon 侧每 60s 周期重报现态（自愈队列满丢帧），relay 据此只在变化时
// broadcastFleet / 记日志，稳态零广播。
func (r *Registry) SetFsAuthPending(id string, dirs []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.machines[id]
	if !ok {
		return false
	}
	if slices.Equal(m.FsAuthPending, dirs) { // nil 与空切片等价（都 = 无待办），Equal 同判
		return false
	}
	if len(dirs) == 0 {
		m.FsAuthPending = nil
	} else {
		m.FsAuthPending = append([]string(nil), dirs...)
	}
	return true
}

// SetCredFileFallback 记某机凭证存储降级标注（hello.CredFileFallback）。
// 实时态、不落库（随 hello 刷新，直接覆盖——false 即撤标注，如用户装好 keyring 后重启 daemon）。
func (r *Registry) SetCredFileFallback(id string, v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.CredFileFallback = v
	}
}

// SetDualInstanceSuspect 置/撤某机「疑似双实例」提示。实时态、不落库。
func (r *Registry) SetDualInstanceSuspect(id string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.DualInstanceSuspect = on
	}
}

// SetUpgradeStatus 记某机自更新状态。实时态、不落库（同 SetMetrics）。
// 机器不存在则忽略（Connect 必先建）。status 空串保持原值（只更新 detail 的场景不传空覆盖）。
func (r *Registry) SetUpgradeStatus(id, status, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		if status != "" {
			m.UpgradeStatus, m.UpgradeFailure, m.UpgradeRetryAt = status, "", nil
		}
		m.UpgradeDetail = detail
	}
}

func (r *Registry) clearUpgradeStatus(id, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.UpgradeStatus, m.UpgradeDetail = "", detail
		m.UpgradeFailure, m.UpgradeRetryAt = "", nil
	}
}

// clearUpgradingStatus clears only an in-progress install badge; a rolled-back
// or failed status stays visible until the daemon reports a new outcome.
func (r *Registry) clearUpgradingStatus(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok && m.UpgradeStatus == "upgrading" {
		m.UpgradeStatus, m.UpgradeDetail = "", ""
	}
}

// setUpgradeFailed records an update that did not go through. A report that only
// says it waits to try again keeps the cause reported before it.
func (r *Registry) setUpgradeFailed(id, detail, cause string, waiting bool, target string, retryAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.machines[id]
	if !ok {
		return
	}
	if waiting && m.UpgradeFailure != "" {
		cause = m.UpgradeFailure
	}
	m.UpgradeStatus, m.UpgradeDetail, m.UpgradeFailure, m.UpgradeRetryAt = "failed", detail, cause, nil
	if !retryAt.IsZero() {
		at := retryAt.UTC()
		m.UpgradeRetryAt, m.upgradeRetryTarget = &at, target
	}
}

// ApplyScope 按新 scope 就地重算某机的可见 agents：从已存的完整能力集
// （ReportedAgents）重过滤，无需等 daemon 重连即生效。返回机器是否存在（不存在 → false 供 API 404）。
// 改 scope 的 token 持久化在 authn 层（PATCH 调 authn.UpdateScope）；此处只刷新 registry 展示态。
func (r *Registry) ApplyScope(id string, scope MachineScope) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.machines[id]
	if !ok {
		return false
	}
	m.Agents = filterAgentsByScope(m.ReportedAgents, scope)
	return true
}

// ApplyReportedAgents 用 daemon 运行中重探上报的新完整能力集替换 ReportedAgents，并按 scope 重过滤
// 可见 agents。与 Connect 同口径（reported = scope 过滤前完整集），但不动
// 在线态 / 连接时间 / OS——只刷新 agent 能力。返回机器是否存在（不存在 → false）。落库（跨重启回填）。
func (r *Registry) ApplyReportedAgents(id string, reported []AgentInfo, scope MachineScope, customRev ...*int64) bool {
	r.mu.Lock()
	m, ok := r.machines[id]
	if !ok {
		r.mu.Unlock()
		return false
	}
	switch {
	case m.CustomAgentsRev == nil:
		reported = registeredAgentInfos(reported)
	case len(customRev) > 0 && customRev[0] != nil && *customRev[0] >= *m.CustomAgentsRev:
		rev := *customRev[0]
		m.CustomAgentsRev = &rev
	default:
		// A delayed regular roster update cannot replace custom agents from a newer revision.
		reported = registeredAgentInfos(reported)
		for _, previous := range m.ReportedAgents {
			if previous.Tier == "custom" {
				reported = append(reported, previous)
			}
		}
	}
	m.ReportedAgents = reported
	m.Agents = filterAgentsByScope(reported, scope)
	hostname, workspace, lastSeen := m.Hostname, m.Workspace, m.LastSeen
	r.mu.Unlock()
	r.persist(id, hostname, workspace, reported, lastSeen)
	return true
}

// Keep the owner's command arrays in the daemon's roster and relay memory only.
func registeredAgentInfos(agents []AgentInfo) []AgentInfo {
	if !slices.ContainsFunc(agents, func(info AgentInfo) bool { return info.Tier == "custom" }) {
		return agents
	}
	return slices.DeleteFunc(slices.Clone(agents), func(info AgentInfo) bool { return info.Tier == "custom" })
}

// persist 把机器 upsert 进 machines 表（best-effort，落库失败不阻断接入，仅告警）。
// agents 存完整能力集（10b），daemon 每次重连覆盖为最新。
func (r *Registry) persist(id, hostname, workspace string, reported []AgentInfo, lastSeen time.Time) {
	if r.repo == nil {
		return
	}
	if err := r.repo.SaveMachine(MachineRecord{
		ID: id, Hostname: hostname, Workspace: workspace, Agents: registeredAgentInfos(reported), LastSeen: lastSeen,
	}); err != nil {
		r.log.Warn("kite-relay: 机群注册表落库失败", zap.Error(err), zap.String("machine", id))
	}
}

// SetDisplayName 改一台机器的显示名：改内存态 + 写穿落库（repo nil 时仅内存）。
// 返回机器是否存在（不存在 → false，供 API 区分 404）。owner 守门在 API 层做。
func (r *Registry) SetDisplayName(id, name string) bool {
	r.mu.Lock()
	m, ok := r.machines[id]
	if !ok {
		r.mu.Unlock()
		return false
	}
	m.DisplayName = name
	r.mu.Unlock()
	if r.repo != nil {
		if err := r.repo.UpdateDisplayName(id, name); err != nil {
			r.log.Warn("kite-relay: 机器显示名落库失败", zap.Error(err), zap.String("machine", id))
		}
	}
	return true
}

// Touch 刷新最后心跳时间。
func (r *Registry) Touch(id string) {
	r.mu.Lock()
	m, ok := r.machines[id]
	var at time.Time
	if ok {
		m.LastSeen = r.now()
		at = m.LastSeen
	}
	r.mu.Unlock()
	if ok && r.noteRuntimeCA1 != nil {
		r.noteRuntimeCA1(id, at, true)
	}
}

// SetMetrics 更新某机 host 资源指标（[#8]）：赋一个**新** MachineMetrics 指针（不可变快照）——绝不原地改
// m.Metrics 的字段，否则 cloneMachine 浅拷出的副本与之共享指针、并发 JSON 序列化触发 data race。
func (r *Registry) SetMetrics(id string, cpuPct, memPct, diskPct float64, disks []wire.DiskUsage, descriptors *wire.FileDescriptorUsage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.Metrics = &MachineMetrics{
			FileDescriptors: validDescriptorUsage(descriptors),
			CPUPercent:      cpuPct, MemUsedPercent: memPct, DiskUsedPercent: diskPct, Disks: diskMetricsFromWire(disks), At: r.now(),
		}
	}
}

// SetUpgradeBlockers 记下 daemon 心跳里的更新阻塞清单；清单有变化返回 true（调用方据此广播机群视图）。
func (r *Registry) SetUpgradeBlockers(id string, blockers []wire.UpgradeBlocker) bool {
	return r.replaceUpgradeBlockers(id, blockers, true)
}

func (r *Registry) replaceUpgradeBlockers(id string, blockers []wire.UpgradeBlocker, known bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.machines[id]
	if !ok {
		return false
	}
	if !known {
		blockers = nil
	}
	if m.UpgradeBlockersKnown == known && sameUpgradeBlockers(m.UpgradeBlockers, blockers) {
		return false
	}
	m.UpgradeBlockers, m.UpgradeBlockersKnown = append([]wire.UpgradeBlocker(nil), blockers...), known
	return true
}

func sameUpgradeBlockers(a, b []wire.UpgradeBlocker) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// OfflineSinceOf 读某机「转离线那一刻」（幽灵闪断窗判据用）：在线/未知机返回零值。
// 须在 Connect **之前**读取——Connect 重连即清零该字段。
func (r *Registry) OfflineSinceOf(id string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		return m.OfflineSince
	}
	return time.Time{}
}

// Disconnect 标记机器离线（连接断开），保留其记录（牵线松垂，等重连）。
func (r *Registry) Disconnect(id string) {
	r.mu.Lock()
	m, ok := r.machines[id]
	var at time.Time
	if ok {
		if m.Online {
			m.OfflineSince = r.now()
		}
		m.Online = false
		m.UpgradeBlockers, m.UpgradeBlockersKnown = nil, false
		at = r.now()
	}
	r.mu.Unlock()
	if ok && r.noteRuntimeCA1 != nil {
		r.noteRuntimeCA1(id, at, false)
	}
}

// Remove 永久移除一台机器：从内存注册表删除 + 写穿删库（repo nil 时仅内存）。
// 与 Disconnect 区别：Disconnect 只标离线、保留记录等重连；Remove 彻底删除（web 据 broadcastFleet
// 看到该机消失）。返回机器先前是否存在（供 API 区分 404）。
func (r *Registry) Remove(id string) bool {
	r.mu.Lock()
	_, ok := r.machines[id]
	delete(r.machines, id)
	r.mu.Unlock()
	r.checkpointMu.Lock()
	delete(r.checkpointSeen, id)
	r.checkpointMu.Unlock()
	if r.repo != nil {
		if err := r.repo.RemoveMachine(id); err != nil {
			r.log.Warn("kite-relay: 移除机器删库失败", zap.Error(err), zap.String("machine", id))
		}
	}
	if r.onRemoved != nil {
		r.onRemoved(id)
	}
	return ok
}

// markRetired publishes a committed retirement without writing the machine again.
func (r *Registry) markRetired(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.machines[id]; m != nil {
		m.Retired = true
	}
}

// SetPending 设置某机待审批计数。
func (r *Registry) SetPending(machineID string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[machineID]; ok {
		m.Pending = n
	}
}

// StaleOfflineMachines 返回「已离线且超过 timeout 未活动」的机器 ID（grace 收尸用）：涵盖干净断开
// （Disconnect 置 Online=false）与心跳超时（SweepStale 置 Online=false）两类离线机。用与 LastSeen
// 同一时钟（r.now）判定，宽限期 = timeout——daemon 在宽限期内重连即刷新 LastSeen / 转在线，不被命中。
func (r *Registry) StaleOfflineMachines(timeout time.Duration) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := r.now()
	var out []string
	for id, m := range r.machines {
		if !m.Online && now.Sub(m.LastSeen) > timeout {
			out = append(out, id)
		}
	}
	return out
}

// ClaimOfflineForNotify measures notification grace from the actual disconnect,
// independently of the heartbeat/session timeout. Reconnect resets this claim.
func (r *Registry) ClaimOfflineForNotify(timeout time.Duration) []Machine {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var out []Machine
	for _, m := range r.machines {
		if !m.Online && !m.offlineNotified && !m.OfflineSince.IsZero() && now.Sub(m.OfflineSince) >= timeout {
			m.offlineNotified = true
			out = append(out, cloneMachine(m))
		}
	}
	return out
}

// Retry only the same outage; a late failed write cannot unclaim a new segment.
func (r *Registry) releaseOfflineNotifyClaim(id string, since time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.machines[id]; m != nil && !m.Online && m.OfflineSince.Equal(since) {
		m.offlineNotified = false
	}
}

// SweepStale 把超过 timeout 未活动的在线机器标离线，返回被标离线的机器 ID。
func (r *Registry) SweepStale(timeout time.Duration) []string {
	return r.SweepStaleExcept(timeout, nil)
}

// SweepStaleExcept 同 SweepStale，但**跳过** keep(id)==true 的机器（不标离线）。
// [fix: live-WS 护栏] sweepStaleAndReap 传「该机 WS 是否仍在 hub」谓词——WS 在 hub = daemon 进程确凿
// 存活（pong 维持连接至 pongWait；真死会在 pongWait 内被读循环报错摘出 hub），即使 app 心跳帧短暂断流
// （>timeout）也不判离线。根治：live-WS 机因 app 帧 45s 空档被误标离线 → 其在跑会话被误挂起，而 Touch
// 只刷 LastSeen、永不复位 Online（唯 Connect 复位），会话卡「离线·重连中」直到 30min SuspendTTL 收尸。
// keep 谓词由调用方在 registry 锁外预取快照（见 Hub.OnlineDaemonSet），此处只读局部 map、不再嵌套加锁。
func (r *Registry) SweepStaleExcept(timeout time.Duration, keep func(string) bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var dropped []string
	for id, m := range r.machines {
		if m.Online && now.Sub(m.LastSeen) > timeout {
			if keep != nil && keep(id) {
				continue // WS 仍活 → 不判离线（app 帧空档非真离线）
			}
			m.Online = false
			m.UpgradeBlockers, m.UpgradeBlockersKnown = nil, false
			m.OfflineSince = now // 心跳超时判离线那一刻起算「离线 Xm」（修 #9）
			dropped = append(dropped, id)
		}
	}
	return dropped
}

// Get 返回某机的快照副本。
func (r *Registry) Get(id string) (Machine, bool) {
	m, ok := r.stored(id)
	r.dropStoppedRetry(&m)
	return m, ok
}

func (r *Registry) stored(id string) (Machine, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.machines[id]
	if !ok {
		return Machine{}, false
	}
	return cloneMachine(m), true
}

// List 返回全部机器快照，按 ID 稳定排序（盯盘对齐）。
func (r *Registry) List() []Machine {
	out := r.storedList()
	for i := range out {
		r.dropStoppedRetry(&out[i])
	}
	return out
}

func (r *Registry) dropStoppedRetry(m *Machine) {
	if m.UpgradeRetryAt != nil && r.retryStopped != nil && r.retryStopped(m.ID, m.upgradeRetryTarget) {
		m.UpgradeRetryAt = nil
	}
}

func (r *Registry) storedList() []Machine {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Machine, 0, len(r.machines))
	for _, m := range r.machines {
		out = append(out, cloneMachine(m))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// OnlineCount 供顶栏「长空状态」统计的在线机数。
// 注意：在跑（running）/ 等审批数不再从 agent 名维度算（会被多实例覆盖），
// 改由 App 从 SessionStore 实时派生，见 buildFleetSnapshot。
func (r *Registry) OnlineCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	online := 0
	for _, m := range r.machines {
		if m.Online {
			online++
		}
	}
	return online
}

func cloneMachine(m *Machine) Machine {
	c := *m
	// Agents 一律深拷成**非 nil** 副本：`append([]AgentInfo(nil), empty...)` 会返回 nil，nil slice 经
	// json.Marshal 序列化成 `null`（Agents 字段无 omitempty），而 web wire 契约 agents 为非空数组、全前端
	// 直接读 m.agents.length —— 刚接入、agent 扫描未完成的机器 Agents 为空即下发 null → 前端整帧崩、白屏
	// 用 make(...,0,len) 初始化切片，确保即使为空也序列化成 `[]`。
	c.Agents = append(make([]AgentInfo, 0, len(m.Agents)), m.Agents...)
	c.ReportedAgents = append(make([]AgentInfo, 0, len(m.ReportedAgents)), m.ReportedAgents...)
	c.AgentOrder = append([]string(nil), m.AgentOrder...)
	c.UpgradeBlockers = append([]wire.UpgradeBlocker(nil), m.UpgradeBlockers...)
	c.RestartResumableSessions = append([]string(nil), m.RestartResumableSessions...)
	return c
}

// Copy the optional telemetry so published machine snapshots remain immutable.
func validDescriptorUsage(value *wire.FileDescriptorUsage) *wire.FileDescriptorUsage {
	if value == nil || value.SoftLimit == 0 {
		return nil
	}
	copy := *value
	copy.NearLimit = float64(copy.Count)/float64(copy.SoftLimit) >= 0.8
	return &copy
}

func (r *Registry) SetLauncherRecovery(id string, recovery *wire.LauncherRecovery) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		if recovery == nil {
			m.LauncherRecovery = nil
		} else {
			cp := *recovery
			m.LauncherRecovery = &cp
		}
	}
}

// setCloudServerProjection stores only fields derived from a committed binding.
// It never creates a machine or writes the machine repository.
func (r *Registry) setCloudServerProjection(machineID, serverID, clearIf string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	machine, ok := r.machines[machineID]
	if !ok {
		return false
	}
	if clearIf != "" && machine.ServerID != clearIf {
		return false
	}
	kind := "computer"
	if serverID != "" {
		kind = "cloud_host"
	}
	if machine.DeviceKind == kind && machine.ServerID == serverID {
		return false
	}
	machine.DeviceKind, machine.ServerID = kind, serverID
	return true
}

func containerDeviceKind(channel string) string {
	if channel == "team" {
		return wire.DeviceKindTeamWorkspace
	}
	return "container"
}

func (r *Registry) setContainerProjection(machine, id, channel string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.machines[machine]; current != nil {
		current.ContainerID = id
		current.DeviceKind = containerDeviceKind(channel)
		current.ServerID = ""
	}
}

func (r *Registry) setContainerMachineState(machine, id, name, power, channel string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.machines[machine]
	kind := containerDeviceKind(channel)
	if m == nil || m.ContainerID == id && m.DisplayName == name && m.Power == power && m.DeviceKind == kind {
		return false
	}
	m.ContainerID, m.DisplayName, m.Power = id, name, power
	m.DeviceKind, m.ServerID = kind, ""
	return true
}
