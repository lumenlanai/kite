package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

// 各 CLI 的一次性非交互调用参数和结果格式。
//
// 各厂商的参数有三处差异：
//
//  1. **九家全部有一次性非交互模式**，「有没有」不是选型依据；
//  2. 真正的分水岭是**结构化输出**——只有 claude / codex / codebuddy / trae 2.0 能按给定
//     JSON Schema 约束最终响应。落到其余五家时**必须自己做 schema 校验与重试**，
//     不能默认模型会照格式输出；
//  3. **每一家非交互跑起来都必须显式给放行策略**：这不是某家的缺陷，是接入必配项。
//     不给的后果各不相同——opencode 会**自动拒绝**所有权限请求（不是卡住），codex/trae 会停在审批上。
//
// 🔴 红线不变：云鸢**不注入 API key、不覆盖 HOME**。headless 调用同样在用户机器上、用他已登录的
// CLI 跑，计费主体与今天的 PTY 主路一模一样。

// headlessPermission 是一次性调用的放行策略档。
//
// 前三档按「能改什么」排：只读 / 能改工作区 / 全放行。第四档 lead 不在这条轴上——
// 见它自己的注释。
const (
	headlessPermissionReadOnly       = "readOnly"
	headlessPermissionWorkspaceWrite = "workspaceWrite"
	headlessPermissionFullAccess     = "fullAccess"
	// headlessPermissionLead 允许领队读取、查询和调用 Kite 工具。
	//
	// 🔴 为什么不直接用 readOnly：因为「只读」在各家不是同一件事，而领队要的那两样能力
	// 恰好被劈开了（2026-08-23 本机真机核实，claude-code 2.1.241 / codex-cli 0.145.0）：
	//
	//	claude `--permission-mode plan`：只读命令跑得了，**MCP 工具一律拒**——
	//	  harness 直接回「Cannot call mcp__… while in plan mode.」，而 plan 档下它
	//	  连 ExitPlanMode 都没有，等于这条工具通道在领队身上永远是死的。
	//	claude `--permission-mode auto`：MCP 调得动、只读命令跑得了，危险动作由它自己的
	//	  classifier 当场拒（**不挂起等审批**，这对无人值守是硬指标）。
	//	codex  `-s read-only`：MCP 与只读命令都通，无需换档。
	//
	// 所以领队档按家给各自已核实的写法，没核实的家回落 readOnly（headlessPermissionArgs）。
	// Claude Code 的 auto 档允许写入。领队的工具清单不包含派发能力，
	// 派发委派任务的权限由 relay 持有。
	headlessPermissionLead = "lead"
)

// headlessSpec 是一家 CLI 的一次性调用形态。
type headlessOneShot struct {
	args       []string
	promptFlag string
	outputArgs []string
	promptVia  headlessPromptTransport
	stdinArgs  []string
	fileFlag   string
}

type headlessPromptTransport uint8

const (
	headlessPromptArgv headlessPromptTransport = iota
	headlessPromptStdin
	headlessPromptFile
)

type headlessResultShape uint8

const (
	resultClaudeJSON headlessResultShape = iota + 1
	resultCodeBuddyJSON
	resultCopilotBanner
	resultOpenCodeFence
	resultJSONList
	resultAssistantHistory
)

type headlessSpec struct {
	image    *headlessImageForm
	features func(context.Context, string) (headlessFeatures, bool)

	unattendedWrite bool
	phaseShape      wire.AgentPhaseShape
	stream          headlessStreamShape
	toolArgs        headlessToolShape
	stall           time.Duration

	oneShot           *headlessOneShot
	minimalArgs       []string
	minimalGlobalArgs []string
	resultShape       headlessResultShape
	// reportsCostUSD 表示一次性调用的最终结果里带本次花费（total_cost_usd）。
	reportsCostUSD bool
	// sealedAutomation 表示自动运行时只用登记的参数：不带用户配置的启动参数，也不带 GitHub 与
	// 云鸢的凭据。给只靠命令行参数限制权限、又能读本机并联网的家。
	sealedAutomation bool

	// permissions 是三档放行策略各自的 argv / env。缺某一档 = 该家在矩阵里没有已核实的写法，
	// 宁可拒绝也不瞎给一个可能把权限放开的参数。
	permissions map[string]headlessPermissionForm
	// readOnlyBestEffort 表示 CLI 的只读档无法强制阻止写入。
	//
	// 🔴 有它是因为「只读」在各家不是同一件事：codex 的 `-s read-only` 是进程级沙箱，
	// 边界由 OS 保证；claude 全是工具层策略判断，能真只读的那一档（plan）在无人值守里
	// 又做不成事（MCP 全拒、要人批准才退出计划模式）。
	//
	// 选了能干活的那一档，就要如实回报这一项没完全生效——做不到就说做不到，绝不静默。
	readOnlyBestEffort bool
	// schemaArg 是「按给定 JSON Schema 约束最终响应」的参数名；空 = 这家不支持，
	// 由 relay 自己校验与重试。
	schemaArg string
	// schemaByFile 说明 schemaArg 的取值是**文件路径**还是 schema 原文。
	schemaByFile bool
	// modelForm 和 effortForm 分别描述模型参数和思考深度参数的格式。
	//
	// 空 = **这一家没有已核实的写法**。那时调用照常跑（模型指定不了不该让一件活直接失败），
	// 但如实把这一项回报成「没生效」——静默丢是这条链上最坏的结果：用户在机器上写了要求，
	// 界面显示一切正常，实际上从来没生效过。
	modelForm  headlessOptionForm
	effortForm headlessOptionForm
	// selectionPatch is a verified per-run overlay for CLIs without selection flags.
	selectionPatch *headlessSelectionPatchForm
	// workdirForm 描述 CLI 的工作目录参数。
	//
	// 🔴 空 = 这一家**跟随进程 cwd**（cmd.Dir 就够），绝大多数家如此。非空 = 它不认 cwd，
	// 必须显式把工作目录传进去。opencode 属于后者：2026-09-02 真机核实，
	// `opencode run --dir <path>` 决定它在哪儿干活，而 cmd.Dir 被无视——修好启动之后
	// 第一次真机门就撞见它把 `git init` 建到了测试进程的目录里，而不是给它的工作区。
	//
	// 这一项做不到时不能只当成降级：工作目录错了意味着这次调用**在别人的目录里动手**，
	// 比不跑更糟。所以没有已核实写法的家一律留空、继续靠 cmd.Dir。
	workdirForm headlessOptionForm
	// argAnchors 指定每类参数应放在哪个子命令之后。
	//
	// 🔴 位置不是「按家」定的，是「按家 × 按参数种类」定的——同一家的不同参数可以分属
	// 全局与子命令两层。codex 的 `-s` / `-c` 是全局参数（必须在 `exec` 之前，否则
	// mcp_servers.* 静默不生效），而它的 `--output-schema` / `--json` 属于 `exec`。
	// opencode 更极端：`run` 是子命令，**它的每一项参数都在 `run` 之后**。
	//
	// 缺项 = 全局参数，前置到 argv 最前（绝大多数家如此）。锚点在 argv 里找不到时
	// 明确失败，不猜一个位置放上去——放错位置的后果是 CLI 打印 usage 并 exit 1，
	// 而那在无人值守链路上表现为「秒级失败、零报告」，极难从现象反推。
	//
	// 这张表的每一条都要有真机证据；没核实过的家保持缺项（全局），改动前先真跑。
	argAnchors map[string]string
}

type headlessPermissionForm struct {
	args []string
	env  []string
}

// 参数种类：headlessSpec.argAnchors 的键。
const (
	headlessArgPermission = "permission"
	headlessArgModel      = "model"
	headlessArgEffort     = "effort"
	headlessArgSchema     = "schema"
	headlessArgTools      = "tools"
	headlessArgStream     = "stream"
	headlessArgWorkdir    = "workdir"
	headlessArgContext    = "context"
)

// headlessOptionForm 是一项可选参数在某家 CLI 上的写法。
//
// 两种形态都真实存在（2026-08-20 本机核实）：claude / copilot / codebuddy 用独立 flag，
// codex 没有这个 flag，得走 `-c key=value` 的配置覆盖。
type headlessOptionForm struct {
	// flag 是独立参数名（`--model` / `--effort`）。configKey 非空时不看它。
	flag string
	// configKey 非空 = 这家走 `-c <key>=<value>` 配置覆盖（codex 的思考深度）。
	configKey string
	// values 是**已核实的取值白名单**。空 = 开放集合（模型名就是开放的，各家自己的模型库）。
	// 白名单存在时，不在其中的取值一律当作没生效——宁可如实说没生效，也不要把一个 CLI 不认
	// 的值塞进 argv 让整次调用当场失败。
	values []string
}

// headlessReadOnlyIsBestEffort 报告只读档是否只能尽力限制写入。
func headlessReadOnlyIsBestEffort(vendor, mode string) bool {
	if strings.TrimSpace(mode) != headlessPermissionReadOnly {
		return false
	}
	spec := agentRows[vendor].headless
	return spec != nil && spec.readOnlyBestEffort
}

// headlessPermissionArgs 返回 CLI 指定权限档的 argv 与环境变量。
// 无法映射权限档时返回失败，避免 CLI 使用未请求的默认档。
func headlessPermissionArgs(vendor, mode string) ([]string, []string, bool) {
	if mode == headlessPermissionAutomation {
		form, ok := automationPermission(vendor)
		if !ok {
			return nil, nil, false
		}
		return append([]string(nil), form.args...), append([]string(nil), form.env...), true
	}
	spec := agentRows[vendor].headless
	if spec == nil {
		return nil, nil, false
	}
	if strings.TrimSpace(mode) == "" {
		mode = headlessPermissionReadOnly
	}
	form, ok := spec.permissions[mode]
	if !ok && mode == headlessPermissionLead {
		// 没有已核实的领队档时，退回该 CLI 的只读档。
		// 领队档的收益是「能调工具」，退回后它就只是一次普通的只读调用——
		// 少一项能力，不是少一次调用。工具面那边同样按家分派，两处一致地降级。
		form, ok = spec.permissions[headlessPermissionReadOnly]
	}
	if !ok {
		return nil, nil, false
	}
	return append([]string(nil), form.args...), append([]string(nil), form.env...), true
}

// headlessSchemaArgs 返回「按 schema 约束最终响应」的参数。
//
// 只有四家支持；其余五家返回空——它们的形状由 relay 侧自校验与重试保证。
// 需要落文件时把 schema 写进本次调用的私有临时目录，调用结束即删。
func headlessSchemaArgs(vendor, schema, dir string) ([]string, func(), bool) {
	noop := func() {}
	spec := agentRows[vendor].headless
	if spec == nil || spec.schemaArg == "" || strings.TrimSpace(schema) == "" {
		return nil, noop, true
	}
	if !spec.schemaByFile {
		return []string{spec.schemaArg, schema}, noop, true
	}
	file, err := os.CreateTemp(dir, "kite-schema-*.json")
	if err != nil {
		return nil, noop, false
	}
	path := file.Name()
	if _, err := file.WriteString(schema); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, noop, false
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, noop, false
	}
	return []string{spec.schemaArg, filepath.Clean(path)}, func() { _ = os.Remove(path) }, true
}

// headlessArgPlacement 是这一类参数在**没有锚点**时的落点。
type headlessArgPlacement int

const (
	// headlessPlacePrefix：前置到 argv 最前。绝大多数家的放行档、模型、深度、工具面
	// 都是全局参数，走这一档。
	headlessPlacePrefix headlessArgPlacement = iota
	// headlessPlaceSuffix：追加到 argv 末尾，与同级选项并列。claude / codebuddy 的
	// print 形态没有子命令，schema 追加即可，也避免跑到 binary 的全局参数区。
	headlessPlaceSuffix
)

// placeHeadlessArgs 把一类参数放到这家 CLI 真正接受的位置。
//
// 同一 CLI 的参数可以分属全局和子命令两层：
// Codex 的 -s 和 -c 必须在 exec 之前，否则 mcp_servers.* 不会生效。
// --output-schema 和 --json 必须放在 exec 之后，否则 Codex 会以状态码 2 退出。
// OpenCode 的参数都属于 run 子命令。
//
// 放错位置的后果不是报错信息清楚的失败，而是 CLI 打印 usage 并 exit 1——在无人值守链路上
// 表现为「秒级退出、零报告」，从现象反推不到参数位置。所以这里集中承担落点判断，
// 调用方一律不再自行 prepend；锚点找不到时明确失败，不猜一个位置放上去。
func placeHeadlessArgs(
	vendor, kind string, argv, extra []string, fallback headlessArgPlacement,
) ([]string, bool) {
	if len(extra) == 0 {
		return append([]string(nil), argv...), true
	}
	anchor := ""
	if spec := agentRows[vendor].headless; spec != nil {
		anchor = spec.argAnchors[kind]
	}
	if anchor == "" {
		if fallback == headlessPlaceSuffix {
			return append(append([]string(nil), argv...), extra...), true
		}
		return append(append([]string(nil), extra...), argv...), true
	}
	for index, arg := range argv {
		if arg != anchor {
			continue
		}
		out := append([]string(nil), argv[:index+1]...)
		out = append(out, extra...)
		out = append(out, argv[index+1:]...)
		return out, true
	}
	return nil, false
}

// headlessArgvParts 是一次调用里各类参数各自的写法（已按家取好，可能为空）。
type headlessArgvParts struct {
	permission []string
	model      []string
	effort     []string
	tools      []string
	schema     []string
	// workdir 只有「不认 cwd」的家才非空，见 headlessSpec.workdirForm。
	workdir []string
}

// assembleHeadlessArgv 把各类参数按固定顺序放进基础 argv，得到最终要执行的那一条。
//
// 生产入口与测试共用此函数，确保两边验证的是同一组参数位置。
//
// 现在两边都从这里拿 argv：拼错了，真机门与 argv 断言会同时变红。
//
// 放置失败时返回是哪一类没放下去，让调用方能给出指名道姓的错误，而不是笼统一句失败。
func assembleHeadlessArgv(vendor string, base []string, parts headlessArgvParts) ([]string, string, bool) {
	argv := append([]string(nil), base...)
	// 顺序即最终 argv 里的相对位置：后放的更靠前（各步都是前置语义）。
	steps := []struct {
		kind     string
		extra    []string
		fallback headlessArgPlacement
	}{
		{headlessArgPermission, parts.permission, headlessPlacePrefix},
		{headlessArgModel, parts.model, headlessPlacePrefix},
		{headlessArgEffort, parts.effort, headlessPlacePrefix},
		{headlessArgTools, parts.tools, headlessPlacePrefix},
		{headlessArgWorkdir, parts.workdir, headlessPlacePrefix},
		// schema 缺锚点时追加末尾：claude / codebuddy 的 print 形态没有子命令，
		// 它与其它 print 选项并列，不能跑到 binary 的全局参数区。
		{headlessArgSchema, parts.schema, headlessPlaceSuffix},
	}
	for _, step := range steps {
		next, ok := placeHeadlessArgs(vendor, step.kind, argv, step.extra, step.fallback)
		if !ok {
			return nil, step.kind, false
		}
		argv = next
	}
	return argv, "", true
}

// ── 模型与思考深度 ──
//
// 这两项与放行策略、结构化输出是同一种东西：**一张按家分派的形态表**。新增一家或补一项写法
// 就改表，不改逻辑。唯一的纪律是：**没核实过的写法不许进表**——同名参数在各家的取值形态未必
// 一样（claude 的 `--json-schema` 收原文、codex 的 `--output-schema` 收文件路径，就是踩过的坑）。
//
// 取不到写法时返回 ok=false，调用方据此把这一项收进「没生效」如实回报，**不拒绝整次调用**：
// 直接 flag 形态维持原降级语义；文件叠加层的创建/校验失败则明确拒绝，不能换默认模型。

// headlessSelectionPatchForm describes only selection settings, never credentials.
type headlessSelectionPatchForm struct {
	id, name, provider string
	efforts            []string
}

type headlessSelection struct {
	model, effort             []string
	teamProvider, teamModelID string
	unapplied                 []string
	unappliedCode             string
	cleanup                   func()
}

var (
	errHeadlessEffortUnsupported = errors.New("effort_unsupported")
)

// headlessSelectionSource matches the environment and working directory of the
// eventual CLI call. Dump output is private input, never a diagnostic artifact.
type headlessSelectionSource struct {
	vendor      string
	ctx         context.Context
	bin, dir    string
	env         []string
	extraArgs   []string
	ephemeral   map[string]string
	profile     string
	team        daemonext.DSHSelection
	launchModel string
	savedKey    bool           // 这次用的是云鸢保存的钥匙
	launch      *managedLaunch // 读配置用哪一份运行包；空则按当前选中的
	dumpTimeout time.Duration  // 读现有配置的上限；零值用 10 秒。
}

// headlessSelectionArgs is the runtime entry for model and effort. Callers must
// defer cleanup even when a later setup step or the CLI itself fails.
func headlessSelectionArgs(vendor, model, effort, tempDir string, source headlessSelectionSource) (headlessSelection, error) {
	selection := headlessSelection{cleanup: func() {}}
	model, effort = strings.TrimSpace(model), strings.TrimSpace(effort)
	var form *headlessSelectionPatchForm
	if spec := agentRows[vendor].headless; spec != nil {
		form = spec.selectionPatch
	}
	if form == nil {
		if args, applied := headlessModelArgs(vendor, model); applied {
			selection.model = args
		} else {
			selection.unapplied = append(selection.unapplied, "model")
		}
		if args, applied := headlessEffortArgs(vendor, effort); applied {
			selection.effort = args
		} else {
			selection.unapplied = append(selection.unapplied, "effort")
		}
		return selection, nil
	}
	if source.team == nil && effort != "" && !slices.Contains(form.efforts, effort) {
		return selection, errHeadlessEffortUnsupported
	}
	var patch []dshPatchEntry
	if source.team != nil {
		patch = slices.Clone(source.team.PatchEntries())
		if model != "" {
			provider, selected, ok := source.team.Model(model)
			if !ok {
				return selection, errors.New("team_model_not_configured")
			}
			if effort != "" && !slices.Contains(selected.Efforts, effort) {
				return selection, errHeadlessEffortUnsupported
			}
			model = selected.ID
			selection.teamProvider, selection.teamModelID = provider, selected.ID
		}
		if source.profile == "acp" {
			provider, id, ok := dshModelPair(source.launchModel)
			if ok {
				patch = append(patch, dshACPLaunchEntry(provider, id))
			} else if selection.teamProvider != "" && selection.teamModelID != "" {
				patch = append(patch, dshACPLaunchEntry(selection.teamProvider, selection.teamModelID))
			}
		}
	}
	source.vendor = vendor
	if source.savedKey {
		patch = append(patch, dshSavedKeyPatch(source)...)
	}
	if model == "" && effort == "" {
		return stageHeadlessSelection(selection, tempDir, patch)
	}
	config, ok := headlessSelectionBase(source, form.id)
	if !ok {
		if source.team != nil {
			return selection, errors.New("selection_config_unavailable")
		}
		selection.markUnavailable(model, effort)
		return stageHeadlessSelection(selection, tempDir, patch)
	}
	providerFound := false
	for i := 0; i < len(config.Content); i += 2 {
		switch config.Content[i].Value {
		case "provider":
			providerFound = true
		}
	}
	if selection.teamProvider != "" {
		setHeadlessSelectionField(config, "provider", selection.teamProvider)
	} else if !providerFound {
		setHeadlessSelectionField(config, "provider", form.provider)
	}
	if model != "" {
		setHeadlessSelectionField(config, "model", model)
	}
	if effort != "" {
		setHeadlessSelectionField(config, "reasoningEffort", effort)
	}
	if !headlessSelectionIdentityValid(config) {
		if source.team != nil {
			return selection, errors.New("selection_config_unavailable")
		}
		selection.markUnavailable(model, effort)
		return stageHeadlessSelection(selection, tempDir, patch)
	}
	patch = append(patch, dshPatchEntry{ID: form.id, Name: form.name, Config: config})
	return stageHeadlessSelection(selection, tempDir, patch)
}

func stageHeadlessSelection(selection headlessSelection, tempDir string, patch []dshPatchEntry) (headlessSelection, error) {
	if len(patch) == 0 {
		return selection, nil
	}
	args, cleanup, err := stageDSHPatch(tempDir, patch)
	if err != nil {
		return selection, fmt.Errorf("stage DSH selection patch: %w", err)
	}
	selection.model, selection.cleanup = args, cleanup
	return selection, nil
}

func (s *headlessSelection) markUnavailable(model, effort string) {
	s.unappliedCode = "selection_config_unavailable"
	if model != "" {
		s.unapplied = append(s.unapplied, "model")
	}
	if effort != "" {
		s.unapplied = append(s.unapplied, "effort")
	}
}

// Validate after applying requested overrides: only the provider/model actually
// used by this invocation must be nonempty scalars, without evaluating !!js.
func headlessSelectionIdentityValid(config *yaml.Node) bool {
	provider, model := false, false
	for i := 0; i < len(config.Content); i += 2 {
		value := config.Content[i+1]
		if value.Kind != yaml.ScalarNode || value.Tag == "!!null" || strings.TrimSpace(value.Value) == "" {
			continue
		}
		switch config.Content[i].Value {
		case "provider":
			provider = true
		case "model":
			model = true
		}
	}
	return provider && model
}

// setHeadlessSelectionField replaces only the requested scalar, preserving the
// rest of the effective config, including plugin-specific fields and YAML tags.
func setHeadlessSelectionField(config *yaml.Node, key, value string) {
	replacement := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	for i := 0; i < len(config.Content); i += 2 {
		if config.Content[i].Value == key {
			config.Content[i+1] = replacement
			return
		}
	}
	config.Content = append(config.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, replacement)
}

// headlessSelectionBase keeps only the selected plugin's config. Errors, stderr,
// and every other plugin are deliberately discarded; the caller reports each
// requested selection as unapplied and still runs the task if the read fails.
func headlessSelectionBase(source headlessSelectionSource, id string) (*yaml.Node, bool) {
	config := headlessDumpConfigs(source)[id]
	return config, config != nil
}

// headlessDumpConfigs 读一次 DSH 的有效配置，按插件 id 给出 config。读不到返回 nil；
// 重名、没有 config 或 config 不是映射的项记为 nil。
func headlessDumpConfigs(source headlessSelectionSource) map[string]*yaml.Node {
	ctx, cancel := context.WithTimeout(source.ctx, cmp.Or(source.dumpTimeout, 10*time.Second))
	defer cancel()
	profile := source.profile
	if profile == "" {
		profile = "headless"
	}
	args := append([]string{"--profile", profile, "--dump-config"}, source.extraArgs...)
	var managed *managedCmd
	var err error
	if source.launch != nil {
		managed, err = source.launch.command(ctx, args...)
	} else {
		managed, err = managedRuntimeCommand(ctx, source.vendor, args...)
	}
	if err != nil {
		return nil
	}
	defer func() { _ = managed.closeResolutionLock() }()
	for key, value := range source.ephemeral {
		// Dump-config must not regain a key through the final ephemeral overlay.
		if !strings.EqualFold(key, "DEEPSEEK_API_KEY") && !strings.EqualFold(key, dshSavedKeyEnv) && !strings.EqualFold(key, "KITE_TEAM_LOCAL_KEY") {
			managed.ephemeralEnv = append(managed.ephemeralEnv, key+"="+value)
		}
	}
	cmd := managed.Cmd
	// Bound pipe draining too: a descendant may inherit stdout after the
	// launcher exits. Cleanup the probe's process group after Run returns.
	cmd.WaitDelay = 250 * time.Millisecond
	setProcGroup(cmd)
	defer killProcGroup(cmd)
	// Config inspection does not perform inference and must never receive a
	// runtime key, including one supplied by the caller's final environment.
	// The formal headless invocation gets its own guarded injection afterwards.
	cmd.Dir, cmd.Env = source.dir, envWithout(source.env, "DEEPSEEK_API_KEY", dshSavedKeyEnv, "KITE_TEAM_LOCAL_KEY")
	managed.outputLimit = 2 << 20
	cmd.Stderr = io.Discard
	stdout, err := managed.Output()
	if err != nil {
		return nil
	}
	var doc yaml.Node
	if yaml.Unmarshal(stdout, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.SequenceNode {
		return nil
	}
	result := map[string]*yaml.Node{}
	for _, entry := range doc.Content[0].Content {
		if entry.Kind != yaml.MappingNode {
			continue
		}
		var entryID string
		var config *yaml.Node
		for i := 0; i < len(entry.Content); i += 2 {
			switch entry.Content[i].Value {
			case "id":
				entryID = entry.Content[i+1].Value
			case "config":
				config = entry.Content[i+1]
			}
		}
		if _, seen := result[entryID]; seen || config == nil || config.Kind != yaml.MappingNode {
			config = nil
		}
		result[entryID] = config
	}
	return result
}

// headlessModelArgs implements direct flags for headlessSelectionArgs; file-backed
// selections must use that runtime entry so their cleanup stays scoped to a run.
func headlessModelArgs(vendor, model string) ([]string, bool) {
	return headlessOptionArgs(vendor, strings.TrimSpace(model), func(spec headlessSpec) headlessOptionForm {
		return spec.modelForm
	})
}

// headlessWorkdirArgs 返回「在这个目录里干活」的 argv。
//
// 第二个返回值 = 这一家**需要**显式工作目录。false 表示它跟随进程 cwd（cmd.Dir 就够），
// 不是「没生效」——两者的区别在于：前者给了目录就必须放进去，放不下去要当场失败。
func headlessWorkdirArgs(vendor, dir string) ([]string, bool) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, false
	}
	spec := agentRows[vendor].headless
	if spec == nil || spec.workdirForm.flag == "" {
		return nil, false
	}
	return []string{spec.workdirForm.flag, dir}, true
}

// headlessEffortArgs 返回「想到这个深度」的 argv。
func headlessEffortArgs(vendor, effort string) ([]string, bool) {
	return headlessOptionArgs(vendor, strings.TrimSpace(effort), func(spec headlessSpec) headlessOptionForm {
		return spec.effortForm
	})
}

func headlessOptionArgs(vendor, value string, pick func(headlessSpec) headlessOptionForm) ([]string, bool) {
	if value == "" {
		return nil, true // 没要求就没有「没生效」这回事
	}
	spec := agentRows[vendor].headless
	if spec == nil {
		return nil, false
	}
	form := pick(*spec)
	if form.flag == "" && form.configKey == "" {
		return nil, false // 这家没有已核实的写法
	}
	if len(form.values) > 0 && !slices.Contains(form.values, value) {
		return nil, false // 不在已核实的取值里：如实说没生效，不把 CLI 不认的值塞进 argv
	}
	if form.configKey != "" {
		return []string{"-c", form.configKey + "=" + value}, true
	}
	return []string{form.flag, value}, true
}

// ── 带图的一次性调用 ──
//
// 用户在新建行动时贴的截图要真的到智能体眼前，否则「贴图」只是存了个文件给自己看。
//
// 下表只列已验证的一次性图像参数：
//
//   - codex（codex-cli 0.145.0）：`exec … -i <FILE>… -- <prompt>`。
//     `--` 不是可有可无的：`-i` 是可变参数（clap `<FILE>...`），不隔开的话它会把后面的
//     prompt 一并吞成图片路径，codex 转而去 stdin 找 prompt 并以
//     "No prompt provided via stdin." 失败——第一次核实就撞在这上面。
//   - claude-code（2.1.234）：**没有图片参数**，路径写进提示词正文即可，它会自己读进来
//     （核实：给一张网页截图，它准确回答了图里最上面那行字）。
//
// 其余各家没有已核实的写法：不进表。那时调用照常跑完，由上层把 "images" 写进
// UnappliedOptions 如实回报「这一项没生效」——做不到就说做不到，但不让整件活失败。

// headlessImagePromptSuffix 是要追加到提示词正文里的那段话（走正文的家用）。
// 空串表示这一家不走正文。
func headlessImagePromptSuffix(vendor string, paths []string) string {
	spec := agentRows[vendor].headless
	if len(paths) == 0 || spec == nil || spec.image == nil || !spec.image.promptSuffix {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n用户随这件事附了 ")
	b.WriteString(strconv.Itoa(len(paths)))
	b.WriteString(" 张图，就在这台机器上，请读完它们再动手：\n")
	for _, path := range paths {
		b.WriteString("- ")
		b.WriteString(path)
		b.WriteString("\n")
	}
	return b.String()
}

// applyHeadlessImageArgs 把图拼进 argv。ok=false = 这一家没有已核实的写法。
//
// 走正文的家（claude）在这里原样返回并报 ok——它的图已经在提示词里了。
func applyHeadlessImageArgs(vendor string, argv, paths []string) ([]string, bool) {
	if len(paths) == 0 {
		return append([]string(nil), argv...), true
	}
	spec := agentRows[vendor].headless
	if spec == nil || spec.image == nil || spec.image.insert == nil {
		return nil, false
	}
	return spec.image.insert(argv, paths)
}

// The image invocation table is deliberately separate from the text/JSON table.
// Verified on ubuntu with Codex 0.167.0; no unverified vendor is admitted here.
func headlessImageArgs(vendor string) []string {
	spec := agentRows[wire.VendorOf(vendor)].headless
	if spec != nil && spec.image != nil {
		return slices.Clone(spec.image.rpcArgs)
	}
	return nil
}

type headlessImageForm struct {
	promptSuffix bool
	insert       func(argv, paths []string) ([]string, bool)
	rpcArgs      []string
}

type headlessFeatures interface {
	refused() bool
	ownWorkdir() bool
	wrapArgv([]string) ([]string, bool)
	waitStart(context.Context) error
}

type noHeadlessFeatures struct{}

func (noHeadlessFeatures) refused() bool                           { return false }
func (noHeadlessFeatures) ownWorkdir() bool                        { return false }
func (noHeadlessFeatures) wrapArgv(argv []string) ([]string, bool) { return argv, true }
func (noHeadlessFeatures) waitStart(context.Context) error         { return nil }
