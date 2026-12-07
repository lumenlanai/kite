package daemon

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 从 CLI 自己那里取「能选哪些模型 / 哪些思考深度」。
//
// 🔴 为什么必须从 CLI 取，而不是我们维护一张清单：
//
// 用户在束策略里写下「使用opus 4.8 max」，那是人话；copilot 上真正认的只有
// `claude-opus-4.8` 一个写法——`opus-4.8`、`claude-opus-4-8`、`claude-4.8-opus` 全部被拒
// （2026-08-20 本机实测）。人猜不准，模型也猜不准，而我们自己维护一张表只会在某家 CLI
// 升级的第二天过时。唯一不过时的来源是**那台机器上那个 CLI 此刻自己说的话**。
//
// 取法刻意保守，只跑 `<bin> --help`：不消耗任何订阅额度、不产生任何调用记录、几十毫秒返回。
// 解析各家 help 里那段本来就写给人看的取值说明。
//
// ⚠️ **拿不到就是拿不到**（2026-08-20 本机四家实测）：
//
//	claude 2.1.238     模型 ✗（无列表命令、无 --list；`--model` 不带值只报参数缺失）  深度 ✓ help 列了 low…max
//	codex 0.145.0      模型 ✗（根本不校验，任意串直接进运行头部，真调用时才由 API 拒）  深度 ✗（走 config 键，help 无说明）
//	copilot 1.0.80     模型 ✗（无列表命令；无效名报错不含清单）                      深度 ✓ help 列了 none…max
//	codebuddy 2.137.1  模型 ✓ help 直接列出白名单                                  深度 ✓ help 列了 minimal…max
//
// 取不到时返回空——**界面据此如实说「这家给不出清单，请填它认的标识」，绝不编一个下拉出来**。
// 编出来的清单一旦与真 CLI 不符，用户选了个看着合法的值，最后在派发时才失败，比没有清单更糟。
//
// ⚠️ 「这条路取不到」**不等于**「拿不到」：起一次 PTY 问 CLI 自己还能拿到（claude 的 `/model`
// 选择器会列出全部模型，同屏还带 effort 档位与当前生效配置——2026-08-20 真机验证，零计费）。
// 那条路要起真进程、十几秒，因此只在用户点刷新时跑，不进这条常规探测（几十毫秒）。
// PTY 路径由 agent_run_options_tty.go 实现。

// agentRunOptionsProbeTimeout 是一次 help 探测的上限。它只是本地进程启动 + 打印帮助，
// 3 秒足够宽松；超时就当这家给不出清单，不拖住整轮能力探测。
const agentRunOptionsProbeTimeout = 3 * time.Second

// helpListPattern 描述「从某家 help 里怎么抠出一串取值」。
type helpListPattern struct {
	// re 的第一个捕获组是取值列表原文（如 `low, medium, high` 或 `"none", "minimal"`）。
	re *regexp.Regexp
}

type helpListPatterns struct {
	models  *helpListPattern
	efforts *helpListPattern
}

// probeAgentRunOptions 跑一次 `<bin> --help`，解析出这家能选的模型与思考深度。
//
// 只在这一家有已登记的解析写法时才真的跑——没有写法时连进程都不必起。
func probeAgentRunOptions(ctx context.Context, vendor, bin string) (models, efforts []string) {
	key := wire.VendorOf(vendor)
	patterns, hasHelp := helpPatternsFor(key)
	hasHelp = hasHelp && (patterns.models != nil || patterns.efforts != nil)
	_, hasCommand := listCommandFor(key)
	if !hasHelp && !hasCommand {
		// 🔴 这里不能一律回空：有的家两条探测路都没有，却有**已核实**的深度取值表
		// （codex 就是这种——模型走 `-c model=`、深度走 `-c model_reasoning_effort=`，
		// 两项都不在 help 里）。此前在这里就返回了，于是界面把思考深度渲染成自由输入框，
		// 让用户手打一个本来是固定枚举的值。
		return nil, knownEffortLevels(vendor)
	}
	if hasHelp {
		hctx, cancel := context.WithTimeout(ctx, agentRunOptionsProbeTimeout)
		// help 可能写到 stderr（各家不一），两股都收。失败也照常解析已拿到的部分：
		// 有些 CLI 打完 help 用非 0 退出码。
		out, _ := agentExecCmdResolved(hctx, bin, []string{"--help"}).CombinedOutput()
		cancel()
		text := string(out)
		if patterns.models != nil {
			models = parseHelpList(patterns.models.re, text)
		}
		if patterns.efforts != nil {
			efforts = parseHelpList(patterns.efforts.re, text)
		}
	}
	// help 给不出模型时，试试这一家有没有「把可选模型列出来」的子命令（几百毫秒、零计费）。
	// 它比 help 准：输出就是能直接传的取值，而且随账号与 CLI 升级自动跟上。
	if len(models) == 0 && hasCommand {
		models = probeAgentModelsByCommand(ctx, vendor, bin)
	}
	// 思考深度：help 抠不出来时，回落到**本机已核实**的取值表（headless_spec 的 effortForm.values）。
	//
	// 🔴 这不是「编一个下拉出来」——契约（wire.AgentInfo.Models/Efforts）禁的是那件事，
	// 理由是模型库各家几十上百个、随账号与 CLI 变化，自己维护必然过时。思考深度不一样：
	// 它是**个位数的固定枚举**，而且表里那几行每一行都写着核实来源与日期
	// （codex 那行是 2026-08-22 用一个非法值跑一次 exec、由服务端把合法枚举报回来的）。
	//
	// 没核实过的家仍旧留空——界面照旧如实说「请填它认的标识」，绝不凭空造。
	if len(efforts) == 0 {
		efforts = knownEffortLevels(vendor)
	}
	return models, efforts
}

// knownEffortLevels 取这一家**已核实**的思考深度取值。没有已核实取值时回 nil。
func knownEffortLevels(vendor string) []string {
	spec := agentRows[wire.VendorOf(vendor)].headless
	if spec == nil || len(spec.effortForm.values) == 0 {
		return nil
	}
	return append([]string(nil), spec.effortForm.values...)
}

// parseHelpList 把 help 里那一串取值切成清单。
//
// 各家写法不一（有的带引号、有的不带；分隔符有逗号也有顿号），这里只做最小归一：
// 去引号、按逗号切、去空白、丢空项。**不做大小写归一**——取值要原样进 argv。
func parseHelpList(re *regexp.Regexp, text string) []string {
	match := re.FindStringSubmatch(text)
	if len(match) < 2 {
		return nil
	}
	raw := strings.NewReplacer(`"`, "", `'`, "", "`", "").Replace(match[1])
	out := make([]string, 0, 8)
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		// help 里的括号内容偶尔会夹带说明句（「(use 'auto' to …)」），带空格的一律不当取值。
		if value == "" || strings.ContainsAny(value, " \t\n") {
			continue
		}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ── 第三条路：一条子命令直接列（比 --help 准、比起 PTY 省）────────────────────────

// 有的家干脆提供了「把可选模型列出来」的子命令。那是最好的一条路：
// 输出**就是可以直接传的取值**（不必映射展示名）、随账号与 CLI 升级自动跟上、
// 不起 TUI（几百毫秒）、不发 prompt、零计费。
//
// 2026-08-21 本机逐家核实出两家（其余的 `--help` 与子命令都给不出，只能起 PTY 问）：
//
//	opencode 1.18.19  `opencode models`            一行一个 `provider/model`，11 条
//	kimi 0.31.1       `kimi provider list --json`  JSON 的 models 键就是 `-m` 收的别名，4 条
type agentListCommand struct {
	argv func(context.Context, string, []string) ([]string, bool)
	args []string
	// parse 把子命令的输出切成取值清单。拿不准就返回空——空是「给不出清单」，不是错。
	parse func(out string) []string
}

// agentListCommandTimeout 给子命令的上限。它们只读本地配置 / 目录，几百毫秒返回；
// 5 秒足够宽松，又不会在某家卡住时拖住整轮探测。
const agentListCommandTimeout = 5 * time.Second

// probeAgentModelsByCommand 跑那条子命令，取回可选模型。没有登记子命令的家返回 nil。
func probeAgentModelsByCommand(ctx context.Context, vendor, bin string) []string {
	command, known := listCommandFor(wire.VendorOf(vendor))
	if !known {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, agentListCommandTimeout)
	defer cancel()
	args := command.args
	if argv := listArgvFor(wire.VendorOf(vendor)); argv != nil {
		standalone, ok := argv(cctx, bin, args)
		if !ok {
			return nil
		}
		if standalone != nil {
			result := runCappedProcess(cctx, agentExecCmdResolved(cctx, bin, standalone), agentListCommandTimeout)
			if result.startErr != nil || (result.exitCode != 0 && result.stdout == "") {
				return nil
			}
			return command.parse(result.stdout)
		}
	}
	out, err := agentExecCmdResolved(cctx, bin, args).Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	return command.parse(string(out))
}

// parseOpencodeModelList 解析 `opencode models`：一行一个 `provider/model`，别的什么都没有。
func parseOpencodeModelList(out string) []string {
	seen := make(map[string]struct{}, 16)
	values := make([]string, 0, 16)
	for _, line := range strings.Split(out, "\n") {
		value := strings.TrimSpace(line)
		// 取值形如 `deepseek/deepseek-chat`：按第一个斜杠切成厂商与模型，模型名里的斜杠原样保留
		// （聚合平台转接的 `厂商/上游/模型`，设计 R5.8 / I5）；两侧非空、不含空白。
		if value == "" || strings.ContainsAny(value, " \t") {
			continue
		}
		provider, model, ok := strings.Cut(value, "/")
		if !ok || provider == "" || model == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// parseKimiModelList 解析 `kimi provider list --json`：`models` 的**键**就是 `-m` 收的别名
// （`kimi-code/k3` …），值里那个 `model` 字段是 provider 侧的原始模型名，不是我们要的。
func parseKimiModelList(out string) []string {
	var payload struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil || len(payload.Models) == 0 {
		return nil
	}
	values := make([]string, 0, len(payload.Models))
	for alias := range payload.Models {
		if alias = strings.TrimSpace(alias); alias != "" {
			values = append(values, alias)
		}
	}
	// map 的遍历顺序是随机的：排一下，免得同一台机器每次刷新出来的下拉顺序都在跳。
	sort.Strings(values)
	return values
}
