package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

const (
	builtinMethodologyProvider = "builtin"
	builtinMethodologyID       = "lumenlan-dev-v1"
	// v1 冻结不动，v2 是当前默认（加了工作区那一段行动指南）。
	//
	// 🔴 **不能就地改 v1 的内容**：方法论引用带内容 hash，存量行动的
	// orchestrator_snapshot 里钉着 v1 的那一串。改了内容而不换版本号，
	// 每一场存量行动下一次唤起领队时都会撞 methodology_hash_mismatch——
	// 界面上看是「行动突然跑不动了」，而没有任何一处说得清为什么。
	builtinMethodologyVersionV1 = "1"
	builtinMethodologyVersion   = "2"
	maxMethodologyPackBytes     = 64 << 10
)

var (
	errMethodologyInvalid      = errors.New("invalid management methodology pack")
	errMethodologyUnknown      = errors.New("management methodology pack not found")
	errMethodologyHashMismatch = errors.New("management methodology pack hash mismatch")
)

// ManagementMethodologyPack is immutable once published. SHA256 is deliberately absent from the
// payload: references hash the canonical JSON representation of these fields.
type ManagementMethodologyPack struct {
	Provider       string                         `json:"provider"`
	ID             string                         `json:"id"`
	Version        string                         `json:"version"`
	Name           string                         `json:"name"`
	Summary        string                         `json:"summary"`
	Stages         []ManagementMethodologyStage   `json:"stages"`
	Transitions    []ManagementMethodologyMove    `json:"transitions"`
	Decomposition  ManagementMethodologyBreakdown `json:"decomposition"`
	Gates          ManagementMethodologyGates     `json:"gates"`
	Decisions      ManagementMethodologyDecisions `json:"decisions"`
	Recovery       ManagementMethodologyRecovery  `json:"recovery"`
	WakeTriggers   []string                       `json:"wakeTriggers"`
	ProgressFormat string                         `json:"progressFormat"`
	Instructions   []string                       `json:"instructions"`
	Limits         OrchestratorLimits             `json:"limits"`
}

type ManagementMethodologyStage struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	CompletionCriteria []string `json:"completionCriteria"`
}

type ManagementMethodologyMove struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Trigger string `json:"trigger"`
}

type ManagementMethodologyBreakdown struct {
	RequireBoundedScope       bool `json:"requireBoundedScope"`
	RequireAcceptanceCriteria bool `json:"requireAcceptanceCriteria"`
	RequireExplicitTarget     bool `json:"requireExplicitTarget"`
}

type ManagementMethodologyGates struct {
	Code       []string `json:"code"`
	Completion []string `json:"completion"`
	Evidence   []string `json:"evidence"`
}

type ManagementMethodologyDecisions struct {
	Automatic []string `json:"automatic"`
	Escalate  []string `json:"escalate"`
}

type ManagementMethodologyRecovery struct {
	OnRetry    string `json:"onRetry"`
	OnPause    string `json:"onPause"`
	OnFailure  string `json:"onFailure"`
	OnRollback string `json:"onRollback"`
}

type ManagementMethodologyDescriptor struct {
	Ref     OrchestratorMethodologyRef `json:"ref"`
	Name    string                     `json:"name"`
	Summary string                     `json:"summary"`
	Limits  OrchestratorLimits         `json:"limits"`
	Default bool                       `json:"default"`
}

type ManagementMethodologyProvider interface {
	Resolve(ref OrchestratorMethodologyRef) (ManagementMethodologyPack, error)
	List() []ManagementMethodologyDescriptor
	DefaultRef() OrchestratorMethodologyRef
}

type staticManagementMethodologies struct {
	packs      map[string]ManagementMethodologyPack
	refs       map[string]OrchestratorMethodologyRef
	defaultKey string
}

func newStaticManagementMethodologies(
	packs []ManagementMethodologyPack,
	defaultProvider, defaultID, defaultVersion string,
) (*staticManagementMethodologies, error) {
	registry := &staticManagementMethodologies{
		packs: make(map[string]ManagementMethodologyPack),
		refs:  make(map[string]OrchestratorMethodologyRef),
	}
	for _, pack := range packs {
		normalizeManagementMethodologyPack(&pack)
		if err := validateManagementMethodologyPack(pack); err != nil {
			return nil, err
		}
		key := methodologyVersionKey(pack.Provider, pack.ID, pack.Version)
		if _, duplicate := registry.packs[key]; duplicate {
			return nil, fmt.Errorf("%w: duplicate %s", errMethodologyInvalid, key)
		}
		ref, err := methodologyRefFor(pack)
		if err != nil {
			return nil, err
		}
		registry.packs[key] = cloneManagementMethodologyPack(pack)
		registry.refs[key] = ref
	}
	registry.defaultKey = methodologyVersionKey(
		strings.TrimSpace(defaultProvider),
		strings.TrimSpace(defaultID),
		strings.TrimSpace(defaultVersion),
	)
	if _, found := registry.packs[registry.defaultKey]; !found {
		return nil, fmt.Errorf("%w: default pack missing", errMethodologyInvalid)
	}
	return registry, nil
}

func newBuiltinManagementMethodologies() ManagementMethodologyProvider {
	registry, err := newStaticManagementMethodologies(
		[]ManagementMethodologyPack{
			builtinLumenlanDevelopmentMethodologyV1(),
			builtinLumenlanDevelopmentMethodology(),
		},
		builtinMethodologyProvider,
		builtinMethodologyID,
		builtinMethodologyVersion,
	)
	if err != nil {
		panic(err)
	}
	return registry
}

func (r *staticManagementMethodologies) Resolve(
	ref OrchestratorMethodologyRef,
) (ManagementMethodologyPack, error) {
	normalizeMethodologyRef(&ref)
	key := methodologyVersionKey(ref.Provider, ref.ID, ref.Version)
	pack, found := r.packs[key]
	if !found {
		return ManagementMethodologyPack{}, errMethodologyUnknown
	}
	expected := r.refs[key]
	if ref.SHA256 != expected.SHA256 {
		return ManagementMethodologyPack{}, errMethodologyHashMismatch
	}
	return cloneManagementMethodologyPack(pack), nil
}

func (r *staticManagementMethodologies) List() []ManagementMethodologyDescriptor {
	out := make([]ManagementMethodologyDescriptor, 0, len(r.packs))
	for key, pack := range r.packs {
		out = append(out, ManagementMethodologyDescriptor{
			Ref: r.refs[key], Name: pack.Name, Summary: pack.Summary,
			Limits: pack.Limits, Default: key == r.defaultKey,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := out[i].Ref, out[j].Ref
		if left.Provider != right.Provider {
			return left.Provider < right.Provider
		}
		if left.ID != right.ID {
			return left.ID < right.ID
		}
		return left.Version < right.Version
	})
	return out
}

func (r *staticManagementMethodologies) DefaultRef() OrchestratorMethodologyRef {
	return r.refs[r.defaultKey]
}

func (a *App) resolveProjectMethodology(
	project ActionProject,
) (ManagementMethodologyPack, error) {
	if a.methodologies == nil {
		return ManagementMethodologyPack{}, errMethodologyUnknown
	}
	ref := project.OrchestratorSnapshot.MethodologyRef
	normalizeMethodologyRef(&ref)
	if ref == (OrchestratorMethodologyRef{}) {
		return ManagementMethodologyPack{}, errMethodologyUnknown
	}
	return a.methodologies.Resolve(ref)
}

func methodologyActionError(err error) error {
	switch {
	case errors.Is(err, errMethodologyHashMismatch):
		return actionError("methodology_hash_mismatch", "项目固定方法论内容 hash 不匹配")
	case errors.Is(err, errMethodologyUnknown):
		return actionError("methodology_unknown", "项目固定方法论版本不存在")
	default:
		return actionError("methodology_invalid", "项目固定方法论无效")
	}
}

func methodologyVersionKey(provider, id, version string) string {
	return provider + "\x00" + id + "\x00" + version
}

func methodologyRefFor(pack ManagementMethodologyPack) (OrchestratorMethodologyRef, error) {
	normalizeManagementMethodologyPack(&pack)
	if err := validateManagementMethodologyPack(pack); err != nil {
		return OrchestratorMethodologyRef{}, err
	}
	raw, err := json.Marshal(pack)
	if err != nil {
		return OrchestratorMethodologyRef{}, err
	}
	sum := sha256.Sum256(raw)
	return OrchestratorMethodologyRef{
		Provider: pack.Provider,
		ID:       pack.ID,
		Version:  pack.Version,
		SHA256:   hex.EncodeToString(sum[:]),
	}, nil
}

func normalizeMethodologyRef(ref *OrchestratorMethodologyRef) {
	ref.Provider = strings.TrimSpace(ref.Provider)
	ref.ID = strings.TrimSpace(ref.ID)
	ref.Version = strings.TrimSpace(ref.Version)
	ref.SHA256 = strings.ToLower(strings.TrimSpace(ref.SHA256))
}

func normalizeManagementMethodologyPack(pack *ManagementMethodologyPack) {
	pack.Provider = strings.TrimSpace(pack.Provider)
	pack.ID = strings.TrimSpace(pack.ID)
	pack.Version = strings.TrimSpace(pack.Version)
	pack.Name = strings.TrimSpace(pack.Name)
	pack.Summary = strings.TrimSpace(pack.Summary)
	pack.ProgressFormat = strings.TrimSpace(pack.ProgressFormat)
	for index := range pack.Stages {
		pack.Stages[index].ID = strings.TrimSpace(pack.Stages[index].ID)
		pack.Stages[index].Name = strings.TrimSpace(pack.Stages[index].Name)
		normalizeMethodologyStrings(pack.Stages[index].CompletionCriteria)
	}
	for index := range pack.Transitions {
		pack.Transitions[index].From = strings.TrimSpace(pack.Transitions[index].From)
		pack.Transitions[index].To = strings.TrimSpace(pack.Transitions[index].To)
		pack.Transitions[index].Trigger = strings.TrimSpace(pack.Transitions[index].Trigger)
	}
	normalizeMethodologyStrings(pack.Gates.Code)
	normalizeMethodologyStrings(pack.Gates.Completion)
	normalizeMethodologyStrings(pack.Gates.Evidence)
	normalizeMethodologyStrings(pack.Decisions.Automatic)
	normalizeMethodologyStrings(pack.Decisions.Escalate)
	normalizeMethodologyStrings(pack.WakeTriggers)
	normalizeMethodologyStrings(pack.Instructions)
	pack.Recovery.OnRetry = strings.TrimSpace(pack.Recovery.OnRetry)
	pack.Recovery.OnPause = strings.TrimSpace(pack.Recovery.OnPause)
	pack.Recovery.OnFailure = strings.TrimSpace(pack.Recovery.OnFailure)
	pack.Recovery.OnRollback = strings.TrimSpace(pack.Recovery.OnRollback)
}

func normalizeMethodologyStrings(values []string) {
	for index := range values {
		values[index] = strings.TrimSpace(values[index])
	}
}

func validateManagementMethodologyPack(pack ManagementMethodologyPack) error {
	if !ids.ValidOrchestratorIdentifier(pack.Provider, 64) ||
		!ids.ValidOrchestratorIdentifier(pack.ID, 128) ||
		!ids.ValidOrchestratorIdentifier(pack.Version, 64) ||
		!validActionText(pack.Name, 128, true) ||
		!validActionText(pack.Summary, 2048, true) ||
		len(pack.Stages) < 2 || len(pack.Stages) > 32 ||
		len(pack.Transitions) == 0 || len(pack.Transitions) > 128 ||
		!validMethodologyLimits(pack.Limits) ||
		!validMethodologyTextList(pack.Gates.Code, 1, 64, 512) ||
		!validMethodologyTextList(pack.Gates.Completion, 1, 64, 512) ||
		!validMethodologyTextList(pack.Gates.Evidence, 1, 64, 512) ||
		!validMethodologyTextList(pack.Decisions.Automatic, 1, 64, 256) ||
		!validMethodologyTextList(pack.Decisions.Escalate, 1, 64, 256) ||
		!validMethodologyTextList(pack.WakeTriggers, 1, 64, 128) ||
		!validMethodologyTextList(pack.Instructions, 1, 64, 1024) ||
		!validActionText(pack.ProgressFormat, 2048, true) ||
		!validActionText(pack.Recovery.OnRetry, 1024, true) ||
		!validActionText(pack.Recovery.OnPause, 1024, true) ||
		!validActionText(pack.Recovery.OnFailure, 1024, true) ||
		!validActionText(pack.Recovery.OnRollback, 1024, true) {
		return errMethodologyInvalid
	}
	stageIDs := make(map[string]struct{}, len(pack.Stages))
	for _, stage := range pack.Stages {
		if !ids.ValidOrchestratorIdentifier(stage.ID, 64) ||
			!validActionText(stage.Name, 128, true) ||
			!validMethodologyTextList(stage.CompletionCriteria, 1, 32, 512) {
			return errMethodologyInvalid
		}
		if _, duplicate := stageIDs[stage.ID]; duplicate {
			return errMethodologyInvalid
		}
		stageIDs[stage.ID] = struct{}{}
	}
	moves := make(map[string]struct{}, len(pack.Transitions))
	for _, move := range pack.Transitions {
		if _, found := stageIDs[move.From]; !found {
			return errMethodologyInvalid
		}
		if _, found := stageIDs[move.To]; !found {
			return errMethodologyInvalid
		}
		if move.From == move.To || !ids.ValidOrchestratorIdentifier(move.Trigger, 128) {
			return errMethodologyInvalid
		}
		key := move.From + "\x00" + move.To + "\x00" + move.Trigger
		if _, duplicate := moves[key]; duplicate {
			return errMethodologyInvalid
		}
		moves[key] = struct{}{}
	}
	raw, err := json.Marshal(pack)
	if err != nil || len(raw) > maxMethodologyPackBytes {
		return errMethodologyInvalid
	}
	return nil
}

func validMethodologyLimits(limits OrchestratorLimits) bool {
	return limits.MaxParallelWorkers >= 1 &&
		limits.MaxParallelWorkers <= systemOrchestratorMaxParallelWorkers &&
		limits.MaxAttemptsPerWorkOrder >= 1 &&
		limits.MaxAttemptsPerWorkOrder <= systemOrchestratorMaxAttemptsPerWorkOrder &&
		limits.MaxDelegationDepth >= 1 &&
		limits.MaxDelegationDepth <= systemOrchestratorMaxDelegationDepth
}

func validMethodologyTextList(values []string, minimum, maximum, maxText int) bool {
	if len(values) < minimum || len(values) > maximum {
		return false
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if !validActionText(value, maxText, true) {
			return false
		}
		if _, duplicate := seen[value]; duplicate {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

func cloneManagementMethodologyPack(pack ManagementMethodologyPack) ManagementMethodologyPack {
	raw, err := json.Marshal(pack)
	if err != nil {
		return ManagementMethodologyPack{}
	}
	var clone ManagementMethodologyPack
	if json.Unmarshal(raw, &clone) != nil {
		return ManagementMethodologyPack{}
	}
	return clone
}

func renderLeadMethodologyPrompt(
	ref OrchestratorMethodologyRef,
	pack ManagementMethodologyPack,
) string {
	stageNames := make([]string, 0, len(pack.Stages))
	for _, stage := range pack.Stages {
		stageNames = append(stageNames, stage.ID+"="+stage.Name)
	}
	return fmt.Sprintf(
		"固定方法论：%s/%s@%s sha256=%s\n阶段：%s\n执行要求：%s\n"+
			"必须升级用户：%s\n进度格式：%s",
		ref.Provider, ref.ID, ref.Version, ref.SHA256,
		strings.Join(stageNames, " → "),
		strings.Join(pack.Instructions, "；"),
		strings.Join(pack.Decisions.Escalate, "、"),
		pack.ProgressFormat,
	)
}

func renderWorkerMethodologyPrompt(
	ref OrchestratorMethodologyRef,
	pack ManagementMethodologyPack,
	o sessiontools.TextOverlay,
) string {
	return fmt.Sprintf(
		"项目固定方法论：%s/%s@%s sha256=%s。\n代码门：%s。\n完成门：%s。\n证据要求：%s。\n"+
			workerMethodologyWritebackNote(o),
		ref.Provider, ref.ID, ref.Version, ref.SHA256,
		strings.Join(pack.Gates.Code, "；"),
		strings.Join(pack.Gates.Completion, "；"),
		strings.Join(pack.Gates.Evidence, "；"),
	)
}

// workerMethodologyWritebackNote 把方法论里「回写 docs app」这一类收工要求从执行体身上摘掉。
//
// 2026-09-05 实际运行验证（ap_2b71bcfd）：方法论的「证据要求」被原样塞进每个执行体的任务书，
// 其中「回写 docs app 文档版本与运行终态」执行体根本做不到（它没有文档应用工具）——
// 一个执行体为此写了一页「待回写」，另一个为此向用户提问、多停一次。
// 收工门是整场行动的门，不是这一步的门：该回写的事实写进报告，收尾时统一回写。
func workerMethodologyWritebackNote(o sessiontools.TextOverlay) string {
	return agenttext.T(agenttext.ZH, "runtime.methodology.writeback_note", agenttext.P{
		"writeback": o.Unit("eco.rt.methodology.writeback", nil),
	})
}

// builtinLumenlanDevelopmentMethodologyV1 是**冻结的历史版本**。存量行动引用着它的内容 hash，
// 所以它一个字都不能改——要改指南就加一版（见 builtinLumenlanDevelopmentMethodology）。
func builtinLumenlanDevelopmentMethodologyV1() ManagementMethodologyPack {
	pack := builtinLumenlanDevelopmentMethodology()
	pack.Version = builtinMethodologyVersionV1
	// v1 里没有工作区那一段：那时候行动的工作区还是隐式的（早期版本）。
	pack.Instructions = []string{
		"先读 Deerlight 当前原文，不用聊天记忆代替",
		"先固定契约，再创建有边界 WorkOrder",
		"执行智能体只提交报告和待决策项，不扩大总计划",
		"以结构化报告和验收门收敛，不把 PTY 退出当成功",
		"收工时把精确版本、Git 证据和真实终态回写 Deerlight",
	}
	return pack
}

func builtinLumenlanDevelopmentMethodology() ManagementMethodologyPack {
	return ManagementMethodologyPack{
		Provider: builtinMethodologyProvider,
		ID:       builtinMethodologyID,
		Version:  builtinMethodologyVersion,
		Name:     "灵澜开发闭环",
		Summary:  "从 Deerlight 当前事实出发，以有边界任务、独立验证、结构化报告和版本化回写闭环推进。",
		Stages: []ManagementMethodologyStage{
			{ID: "context", Name: "读取当前事实", CompletionCriteria: []string{"已读取 Deerlight 目标、契约和当前实现状态"}},
			{ID: "contract", Name: "固定任务契约", CompletionCriteria: []string{"目标、范围、验收和权限边界明确"}},
			{ID: "execute", Name: "执行有界任务", CompletionCriteria: []string{"每个 WorkOrder 有固定目标、工作区和执行智能体"}},
			{ID: "verify", Name: "独立验证", CompletionCriteria: []string{"相关代码门与完成门有可复现结果"}},
			{ID: "report", Name: "提交结构化报告", CompletionCriteria: []string{"报告包含 changes、evidence、结果或明确阻塞"}},
			{ID: "writeback", Name: "回写唯一事实源", CompletionCriteria: []string{"Deerlight 版本与 Git/Kite 终态一致"}},
		},
		Transitions: []ManagementMethodologyMove{
			{From: "context", To: "contract", Trigger: "context_verified"},
			{From: "contract", To: "execute", Trigger: "contract_approved"},
			{From: "execute", To: "verify", Trigger: "work_reported"},
			{From: "verify", To: "report", Trigger: "gates_passed"},
			{From: "report", To: "writeback", Trigger: "report_accepted"},
			{From: "verify", To: "execute", Trigger: "changes_requested"},
		},
		Decomposition: ManagementMethodologyBreakdown{
			RequireBoundedScope:       true,
			RequireAcceptanceCriteria: true,
			RequireExplicitTarget:     true,
		},
		Gates: ManagementMethodologyGates{
			Code: []string{
				"运行任务相关专项测试",
				"运行仓库规定的静态检查与构建",
				"数据库变化在兼容版本完成真实事务验证",
			},
			Completion: []string{
				"用户目标逐项对应可观察结果",
				"失败、取消和恢复不被伪造成成功",
				"发布与生产动作保留既有人工授权门",
			},
			Evidence: []string{
				"记录精确 Git SHA 与 PR",
				"记录测试命令及结果",
				"回写 Deerlight 文档版本与运行终态",
			},
		},
		Decisions: ManagementMethodologyDecisions{
			Automatic: []string{
				"在批准范围内拆分 WorkOrder",
				"在硬门通过的候选中选择软路由优先目标",
				"释放旧 claim 后按 attempt 上限重试",
			},
			Escalate: []string{
				"扩大目标或权限范围",
				"获取新凭据",
				"破坏性操作",
				"release 合入 main",
				"正式发布或生产部署",
			},
		},
		Recovery: ManagementMethodologyRecovery{
			OnRetry:    "保留上一 attempt 的报告和证据；只有旧 claim 已释放时创建新 attempt。",
			OnPause:    "持久化任务图并停止新派发；恢复时重新读取实时账号策略和资源快照。",
			OnFailure:  "记录稳定失败原因并进入 needs_review 或 blocked，不用 PTY 退出码伪造完成。",
			OnRollback: "发布或生产变更前固定回滚目标；回滚后重新验证健康和外部链路。",
		},
		WakeTriggers: []string{
			"project_created",
			"work_reported",
			"decision_received",
			"resource_released",
			"quota_refreshed",
			"lease_expired",
			"relay_restarted",
		},
		ProgressFormat: "阶段 / 已完成 / 正在执行 / 风险与决策 / 下一次唤醒条件",
		Instructions: []string{
			"先读 Deerlight 当前原文，不用聊天记忆代替",
			// ── 工作区那一段──
			//
			// 🔴 云鸢是工具提供方，不做流程、不做方案：这段话写在方法论里，
			// **不写死进 relay 的状态机**，也不设「前置检查」那种关卡。
			// 硬门只在资源层——工作区在目标机上不成立，那一步就是派不出去。
			// 智能体的活是在撞门之前把它定好。
			"读懂用户要什么之后，先弄清这件事要动哪几个项目（生态联调可能不止一个）",
			"对每一个项目：先用 lookup_workspace 查记忆里记着的目录",
			"查不到就用 list_workspaces 看设备上真实有什么，自己认——记忆是简化，不是前提",
			"还是定不下来就用 request_decision 如实问用户（answer_kind 填 workspace，" +
				"界面会弹目录选择器），并给出「选个目录 / 这个库这次先不动 / 结束这场行动」三条出路",
			"工作区没定之前，不要拟出带执行目标的计划",
			"用户确认之后用 remember_workspace 记一笔，下次不必再问",
			"计划里每一步都标上它动的那个项目，跨仓的活才派得到各自的目录上",
			"先固定契约，再创建有边界 WorkOrder",
			"执行智能体只提交报告和待决策项，不扩大总计划",
			"以结构化报告和验收门收敛，不把 PTY 退出当成功",
			"收工时把精确版本、Git 证据和真实终态回写 Deerlight",
		},
		Limits: OrchestratorLimits{
			MaxParallelWorkers:      4,
			MaxAttemptsPerWorkOrder: 2,
			MaxDelegationDepth:      1,
		},
	}
}
