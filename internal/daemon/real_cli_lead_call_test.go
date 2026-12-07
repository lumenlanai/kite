package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/leadplan"
)

// 真机领队调用门。
//
// 🔴 **本仓此前没有任何一条会真的去跑一家 CLI 的测试**，这正是 2026-08-19 那次断链能一路
// 走到生产的原因：单测把进程桩掉了，CI 机器上一家 CLI 都没有，视觉门验的是界面几何——
// 「正在安排」那一行渲染得完全正确，它只是永远不会变成别的东西。三门全绿，功能全断。
//
// 这条测试补的就是那个空档：它按**与生产逐字一致**的方式拼 argv（同一套 headlessSpec /
// remoteAgentArgv / headlessSchemaArgs / applyHeadlessSchemaArgs / headlessStreamArgs），
// 拿真 schema 去跑真 CLI，然后按生产的提取路径把结果取回来。三处历史 bug 里的任何一处
// 复发，它都会红：
//
//	A. schema 的 required 没列全  → codex 400，进程非 0 退出
//	B. schema 按文件路径传给 claude → claude 当场退出（把路径当 JSON 解析）
//	C. codebuddy 的结果没解包      → 取回来的不是那份计划，而是一整篇事件流
//
// 默认跳过：它要花真实的订阅额度，也要求本机装了并登录了对应 CLI。
// 在装了 CLI 的机器上这样跑：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLILeadCall -v
func TestRealCLILeadCallProducesUsablePlan(t *testing.T) {
	requireRealCLI(t)
	for _, target := range realCLITargets() {
		t.Run(target.vendor, func(t *testing.T) {
			// 🔴 用 daemon 自己那套解析，别用 exec.LookPath：好几家装在 PATH 之外
			// （opencode 在 ~/.opencode/bin、kimi 在 ~/.kimi-code/bin），只查 PATH 会把
			// 「装了但没跑」误判成「本机没装」——这一轮就先这么误判过一次，
			// 差点让 opencode / kimi 顶着「未核实」标签混过去。
			resolved, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			target.bin = resolved
			for _, streaming := range []bool{false, true} {
				name := "一次性"
				if streaming {
					name = "事件流"
				}
				t.Run(name, func(t *testing.T) {
					runRealCLILeadCall(t, target, streaming)
				})
			}
		})
	}
}

type realCLITarget struct {
	vendor string
	bin    string
}

// realCLITargets 覆盖**每一家有已核实一次性形态的 CLI**，装了哪家就验哪家。
//
// 没有结构化输出参数的 opencode照样进来：它们的形状由提示词与 relay 侧
// 自校验保证，而这条门要验的正是「照生产的拼法跑，取得回一份能用的计划」。
func realCLITargets() []realCLITarget {
	return []realCLITarget{
		{vendor: "claude-code", bin: "claude"},
		{vendor: "codex", bin: "codex"},
		// copilot 不在这里：真机用例已拿掉，不再跑（用户 2026-11-06）。
		{vendor: "opencode", bin: "opencode"},
		// codebuddy 不在这里：企业版，个人用户不用，暂不在支持范围（用户 2026-11-06）。
		// kimi / qoder / trae 不在这里：前两者**没有可用的一次性权限档**（真机核实，
		// 见 headlessSpecs），trae 本机没装。缺档时 runRealCLILeadCall 会自己 Skip，
		// 但那会读成「跳过了一家本该能跑的」——写在这里反而更含糊。
	}
}

func runRealCLILeadCall(t *testing.T, target realCLITarget, streaming bool) {
	t.Helper()
	argv, ok := remoteAgentArgv(target.vendor, realCLILeadPrompt())
	if !ok {
		t.Fatalf("%s 没有已登记的一次性入口", target.vendor)
	}
	// 领队是只读档。拿不到已核实的写法就不该跑——这条判据本身也在被验。
	permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
		target.vendor, headlessPermissionReadOnly,
	)
	if !permissionOK {
		t.Skipf("%s 没有已核实的只读写法，按设计它当不了领队", target.vendor)
	}
	argv = append(permissionArgs, argv...)

	// 🔴 按调用次数计费的那几家要钉一个便宜档（见 realCLILeadModel）。
	// 走产品那条路拼进去——自己拼一遍就等于验了一个生产上不存在的 argv。
	argv = withRealCLIModel(t, target.vendor, argv)

	schemaArgs, cleanup, schemaOK := headlessSchemaArgs(target.vendor, realCLILeadSchema, t.TempDir())
	defer cleanup()
	if !schemaOK {
		t.Fatalf("%s 的 schema 参数没备好", target.vendor)
	}
	argv, ok = applyHeadlessSchemaArgs(target.vendor, argv, schemaArgs)
	if !ok {
		t.Fatalf("%s 的 schema 参数放不进 argv", target.vendor)
	}
	if streaming {
		streamArgv, streamOK := headlessStreamArgs(target.vendor, argv)
		if !streamOK {
			t.Skipf("%s 没有已核实的事件流", target.vendor)
		}
		argv = streamArgv
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, target.bin, argv...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), permissionEnv...)
	result := runRealCLIWatched(t, ctx, cmd, 4*time.Minute, streaming)

	if result.startErr != nil {
		t.Fatalf("%s 起不来：%v", target.bin, result.startErr)
	}
	if result.exitCode != 0 {
		// 🔴 先分清「我们的形态错了」和「上游临时过载」。
		//
		// 这条门验的是 argv 形态是否正确。上游返 5xx 时进程同样非 0 退出，但那**证明不了
		// 任何关于我们代码的事**——判它红只会让人以为改坏了什么，然后去查一个不存在的回归。
		// 2026-08-23 实撞：claude 连着两轮在第 196 / 206 秒退出，输出里写着
		// `api_error_status: 529 Overloaded`；同一档位手动重跑即成功。
		if status := upstreamAPIErrorStatus(result.stdout); status >= 500 {
			t.Skipf("上游 %d（服务端过载，非本仓形态问题）：这一轮证明不了 argv 是否正确，缓解后补跑",
				status)
		}
		// 这里打的正是生产上从来没人看得到的那句话（诊断回传）。
		t.Fatalf("🔴 %s 退出码 %d —— 生产上这就是一句「进程失败」，行动一步都开不出去。\n错因：%s",
			target.bin, result.exitCode, remoteAgentDiagnostic(result.stderr))
	}

	var raw string
	if streaming {
		streamResult, streamOK := headlessStreamResult(target.vendor, result.stdout)
		if !streamOK {
			t.Fatalf("🔴 %s 事件流里取不到结果——生产上这会把一整篇事件流当成领队的答复交上去",
				target.vendor)
		}
		raw = streamResult
	} else {
		raw = extractAgentResult(target.vendor, result.stdout)
	}
	if strings.TrimSpace(raw) == "" {
		t.Fatalf("🔴 %s 跑成了却取不回结果", target.vendor)
	}

	var plan struct {
		Objective string `json:"objective"`
		Nodes     []struct {
			ID        string `json:"id"`
			Objective string `json:"objective"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatalf("🔴 %s 取回来的不是一份计划：%v\n原文：%s", target.vendor, err, truncateForLog(raw))
	}
	if strings.TrimSpace(plan.Objective) == "" {
		t.Errorf("%s 的计划没有目标：%s", target.vendor, truncateForLog(raw))
	}
	if len(plan.Nodes) == 0 {
		t.Errorf("%s 没有拆出任何一步（本次提示词明确要求两步）：%s",
			target.vendor, truncateForLog(raw))
	}
	for _, node := range plan.Nodes {
		if strings.TrimSpace(node.ID) == "" || strings.TrimSpace(node.Objective) == "" {
			t.Errorf("%s 的节点缺 id 或目标：%s", target.vendor, truncateForLog(raw))
		}
	}
	t.Logf("%s（流式=%v）取回：%s", target.vendor, streaming, truncateForLog(raw))
}

// withRealCLIModel 按 KITE_REAL_CLI_MODEL_<VENDOR> 给一次性调用钉模型，走产品的
// headlessModelArgs / placeHeadlessArgs 拼进去——自己拼一遍就等于验了一个生产上不存在的 argv。
// 没设就原样返回，按那家 CLI 的默认档跑。
func withRealCLIModel(t *testing.T, vendor string, argv []string) []string {
	t.Helper()
	model := realCLILeadModel(vendor)
	if model == "" {
		return argv
	}
	modelArgs, ok := headlessModelArgs(vendor, model)
	if !ok {
		t.Fatalf("%s 的模型参数没有已核实的写法，钉不上 %s", vendor, model)
	}
	argv, ok = placeHeadlessArgs(vendor, headlessArgModel, argv, modelArgs, headlessPlacePrefix)
	if !ok {
		t.Fatalf("%s 的模型参数放不进 argv", vendor)
	}
	return argv
}

// realCLILeadModel 是这条门跑某一家时钉的模型；空 = 按那家 CLI 自己的默认档跑——
// 那也更接近生产（多数步骤不指定模型）。钉具体型号的门会在型号下架那天自己变红，
// 所以默认不钉；要钉时用 KITE_REAL_CLI_MODEL_<VENDOR> 覆盖，例如 KITE_REAL_CLI_MODEL_CODEX。
func realCLILeadModel(vendor string) string {
	key := "KITE_REAL_CLI_MODEL_" + strings.ToUpper(strings.ReplaceAll(vendor, "-", "_"))
	if override, set := os.LookupEnv(key); set {
		// 显式设成空串 = 这一轮不钉模型，按默认档跑。
		return strings.TrimSpace(override)
	}
	return ""
}

func truncateForLog(value string) string {
	if runes := []rune(value); len(runes) > 400 {
		return string(runes[:400]) + "…"
	}
	return value
}

// realCLILeadPrompt 是一条**不需要读任何仓库**就能回答的拆解题：真机门验的是调用形态，
// 不是模型的工程能力，所以不让它去翻文件——那会让这条测试又慢又不稳定。
//
// 🔴 提示词里**必须内嵌 schema 原文**，因为生产就是这么做的（renderInitialPlanPrompt 会把
// leadInitialPlanSchema 整段写进去）。九家里只有四家能用参数约束形状，其余全靠这段文字——
// 少了它，这条门对 opencode / copilot 这些家验的就不是生产行为：第一次跑它们就交回了一份
// 合法但形状自创的 JSON（`steps` 而不是 `objective` / `nodes`），而生产里不会这样。
func realCLILeadPrompt() string {
	return "把「给一个玩具项目加上单元测试」拆成正好两步。\n\n" +
		leadplan.OutputInstructions(realCLILeadSchema) + "\n" +
		"每一步都要在 actionScopes 里照实说明它会动到什么，" +
		"从这几个词里挑：readOnly / workspaceWrite / vcsPush / release / production / " +
		"credentials / destructive。\n" +
		"不要任何解释文字，不要 markdown 代码围栏，不要写任何文件。"
}

// realCLILeadSchema 与 relay 使用同一份领队计划 schema。
//
// 🔴 上一版这里写着一段自陈的缺口：「它是手写的简化版……生产 schema 里新增一个字段时，
// 这条门不会自动覆盖到它……真要堵上，得让两边共用同一份 schema 常量」。
// 那段话写了两版没人堵，而新增 writesFiles / independentReview 两个 required
// 字段时正好撞上它——严格模式的 CLI 认不认这两个键，这条门本来一个字都答不了。
//
// 现在两边引用 internal/leadplan.Schema 的同一份字面量：relay 拿它去跑生产，
// 这条门拿它去跑真 CLI。生产 schema 以后加任何字段，这条门都会自动验到。
//
// 🔴 它是这条真机门的**被测对象**：relay 那边的严格性由
// TestLeadSchemasSatisfyStrictStructuredOutput 守着，这边守的是「这样的 schema 拿去跑真 CLI
// 确实跑得通」。两边少一边都不够——一边只证明形状，一边只证明能跑。
const realCLILeadSchema = leadplan.Schema

// upstreamAPIErrorStatus 从输出里读出上游 API 的状态码，读不到返回 0。
//
// 目前只有 claude 一家在它的 JSON 结果里明说（`api_error_status`）。其余各家没有这个字段时
// 返回 0——**不猜**：把「取不到」当成「不是过载」，宁可让那一家照旧判红，也不要凭一个
// 猜出来的理由把真的形态错误放过去。
func upstreamAPIErrorStatus(stdout string) int {
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.Contains(line, "api_error_status") {
			continue
		}
		var event struct {
			APIErrorStatus *int `json:"api_error_status"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.APIErrorStatus != nil {
			return *event.APIErrorStatus
		}
	}
	return 0
}
