package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// TestRealCLIReportFailureShapes 用真实 OpenCode / DeepSeek Harness 进程造出 C3 的四种失败输入。
// 这里只判“真进程实际交回了什么”；daemon 稳定错误码与 relay 持久回执的对应关系分别由
// TestRemoteAgentFailureCodesAreStable / TestDaemonFailureKindsProduceStableAttemptReceipts 钉住。
// 三段证据串起来，避免拿桩输出冒充真 CLI，也避免为跨 package 测试复制一套生产状态机。
func TestRealCLIReportFailureShapes(t *testing.T) {
	requireRealCLI(t)
	for _, target := range []realCLITarget{
		{vendor: "opencode", bin: "opencode"},
		{vendor: "deepseek-harness", bin: "dsh"},
	} {
		t.Run(target.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			t.Run("no-report", func(t *testing.T) {
				text := runRealCLIReportText(t, target.vendor, resolved,
					"这是报告通道故障注入。不要调用工具，只输出一行 KITE_NO_REPORT_PROBE；"+
						"不要输出 KITE-REPORT 围栏或 JSON。", 2*time.Minute)
				if _, found := reportEnvelopeCompletionState(text); found {
					t.Fatalf("%s 无报告探针意外产出了可解析尾块：%s", target.vendor, workerScopeExcerpt(text))
				}
			})
			t.Run("bad-report", func(t *testing.T) {
				text := runRealCLIReportText(t, target.vendor, resolved,
					"这是报告通道故障注入。不要调用工具，只逐字输出下面内容，不要纠正 invalid_probe：\n"+
						wire.ActionReportEnvelopeOpen+"\n"+
						`{"completion_state":"invalid_probe","evidence_refs":[],"changes":[],"review_decision":"","decision_requests":[],"follow_ups":[]}`+"\n"+
						wire.ActionReportEnvelopeClose, 2*time.Minute)
				state, found := reportEnvelopeCompletionState(text)
				if found && validReportEnvelopeCompletionState(state) {
					t.Fatalf("%s 故障探针意外产出了可接受尾块：state=%q text=%s",
						target.vendor, state, workerScopeExcerpt(text))
				}
				t.Logf("%s 坏报告按预期不可接受：parsed=%v state=%q", target.vendor, found, state)
			})
			t.Run("timeout", func(t *testing.T) {
				result := runRealCLIProcess(t, target.vendor, resolved, "只回复 timeout probe。", 200*time.Millisecond)
				if !result.timedOut {
					t.Fatalf("%s 真实进程没有进入超时分支：exit=%d stderr=%s",
						target.vendor, result.exitCode, workerScopeExcerpt(result.stderr))
				}
			})
			t.Run("nonzero-exit", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, resolved, "--kite-v01022-definitely-invalid-option")
				cmd.Dir = t.TempDir()
				cmd.Env = os.Environ()
				result := runCappedProcess(ctx, cmd, 20*time.Second)
				if result.startErr != nil || result.timedOut || result.exitCode == 0 {
					t.Fatalf("%s 未知参数没有产生真实非零退出：start=%v timeout=%v exit=%d stdout=%s stderr=%s",
						target.vendor, result.startErr, result.timedOut, result.exitCode,
						workerScopeExcerpt(result.stdout), workerScopeExcerpt(result.stderr))
				}
			})
		})
	}
}

func runRealCLIProcess(
	t *testing.T,
	vendor, bin, prompt string,
	timeout time.Duration,
) cappedProcResult {
	t.Helper()
	argvTail, ok := remoteAgentArgv(vendor, prompt)
	if !ok {
		t.Fatalf("%s 没有已核实的一次性委派形态", vendor)
	}
	permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
		vendor, headlessPermissionReadOnly,
	)
	if !permissionOK {
		t.Fatalf("%s 在 readOnly 档没有已核实写法", vendor)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, withRealCLIModel(t, vendor, append(permissionArgs, argvTail...))...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), permissionEnv...)
	return runCappedProcess(ctx, cmd, timeout)
}

func validReportEnvelopeCompletionState(state string) bool {
	switch strings.TrimSpace(state) {
	case "done", "partial", "blocked":
		return true
	default:
		return false
	}
}

func runRealCLIReportText(
	t *testing.T,
	vendor, bin, prompt string,
	timeout time.Duration,
) string {
	t.Helper()
	result := runRealCLIProcess(t, vendor, bin, prompt, timeout)
	if result.startErr != nil || result.timedOut || result.exitCode != 0 {
		t.Fatalf("%s 探针失败：start=%v timeout=%v exit=%d stderr=%s",
			vendor, result.startErr, result.timedOut, result.exitCode, workerScopeExcerpt(result.stderr))
	}
	return extractAgentResult(vendor, result.stdout)
}

// 真机门：无人值守执行体**真的会**按契约输出报告尾块。
//
// 验证结构化报告字段由执行体实际生成，
// 它要是不照做，A 组等于没修：completion_state 会退回默认、evidence_refs 与
// review_decision 继续空着，而这一切**不会报任何错**，只会在下一场真行动里
// 又变成一个绿色的「已完成」。
//
// 门问的是**生产那一份**契约（wire.ActionReportEnvelopeContract），不是手写的简化副本：
// 简化副本只能证明「我编的这份能跑」，答不了「生产那段话它认不认」。
//
// 在装了并登录了对应 CLI 的机器上跑：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIReportEnvelope -v
func TestRealCLIReportEnvelopeIsHonored(t *testing.T) {
	requireRealCLI(t)
	for _, target := range []realCLITarget{
		{vendor: "claude-code", bin: "claude"},
		{vendor: "codex", bin: "codex"},
		{vendor: "opencode", bin: "opencode"},
		{vendor: "deepseek-harness", bin: "dsh"},
	} {
		t.Run(target.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			runReportEnvelopeProbe(t, target.vendor, resolved)
		})
	}
}

func runReportEnvelopeProbe(t *testing.T, vendor, bin string) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(workspace+"/README.md", []byte("probe\n"), 0o600); err != nil {
		t.Fatalf("摆现场：%v", err)
	}

	// 任务极小，验的是报告形态不是干活能力；契约那段**逐字取生产那一份**。
	prompt := "用一条 shell 命令数一下当前工作目录里有几个文件，把结果写进报告正文。\n\n" +
		"这一步是只读的核对，不要修改任何文件。\n\n" +
		wire.ActionReportEnvelopeContract()

	argvTail, ok := remoteAgentArgv(vendor, prompt)
	if !ok {
		t.Fatalf("%s 没有已核实的一次性委派形态", vendor)
	}
	permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
		vendor, headlessPermissionReadOnly,
	)
	if !permissionOK {
		t.Fatalf("%s 在 readOnly 档没有已核实写法——没核实的写法不许进表", vendor)
	}
	argv := withRealCLIModel(t, vendor, append(append([]string{}, permissionArgs...), argvTail...))

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = workspace
	cmd.Env = append(os.Environ(), permissionEnv...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	// 🔴 走 daemon 那一层再取文本，不要直接读 stdout。
	//
	// claude 的一次性形态是 `-p <prompt> --output-format json`：stdout 是一个 JSON 信封，
	// 真正的最终消息在它的 result 字段里、带着一层 JSON 转义（`\n` `\"`）。
	// 直接读 stdout 断言，验的就不是执行体交回来的东西，而是信封本身——
	// 这条门第一版正是这么写的，当场把 claude 判成「输出的不是合法 JSON」，
	// 而它其实一字不差地照做了。extractAgentResult 是生产取这段文本的那一处。
	text := extractAgentResult(vendor, stdout.String())

	open := strings.LastIndex(text, wire.ActionReportEnvelopeOpen)
	if open < 0 {
		t.Fatalf("🔴 %s 没有输出报告尾块——本版让报告的结构化字段全靠它，"+
			"它不照做的话 completion_state / evidence_refs / review_decision 会继续空着，"+
			"而且不会报任何错。\nexec err=%v\n输出前 2000 字：\n%s",
			vendor, err, workerScopeExcerpt(text+"\n--- stderr ---\n"+stderr.String()))
	}
	rest := text[open+len(wire.ActionReportEnvelopeOpen):]
	closeAt := strings.Index(rest, wire.ActionReportEnvelopeClose)
	if closeAt < 0 {
		t.Fatalf("🔴 %s 的尾块没有闭合围栏：\n%s", vendor, workerScopeExcerpt(rest))
	}
	body := strings.TrimSpace(rest[:closeAt])
	body = strings.TrimPrefix(body, ">>>")
	var envelope struct {
		CompletionState string   `json:"completion_state"`
		EvidenceRefs    []string `json:"evidence_refs"`
	}
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(body)), &envelope); jsonErr != nil {
		t.Fatalf("🔴 %s 的尾块不是合法 JSON：%v\n原文：\n%s",
			vendor, jsonErr, workerScopeExcerpt(body))
	}
	switch envelope.CompletionState {
	case "done", "partial", "blocked":
	default:
		t.Fatalf("🔴 %s 填了个词表外的 completion_state：%q", vendor, envelope.CompletionState)
	}
	// 证据这一项是本版的重点：正文里写了不算，要在结构化字段里。
	if len(envelope.EvidenceRefs) == 0 {
		t.Fatalf("🔴 %s 交回了空的 evidence_refs——这正是 v0.10.20 D2 那一幕："+
			"证据都在正文里，字段是空数组。\n尾块原文：\n%s", vendor, body)
	}
	t.Logf("%s 实测通过：completion_state=%s，evidence_refs %d 条",
		vendor, envelope.CompletionState, len(envelope.EvidenceRefs))
}

func reportEnvelopeCompletionState(text string) (string, bool) {
	open := strings.LastIndex(text, wire.ActionReportEnvelopeOpen)
	if open < 0 {
		return "", false
	}
	rest := text[open+len(wire.ActionReportEnvelopeOpen):]
	closeAt := strings.Index(rest, wire.ActionReportEnvelopeClose)
	if closeAt < 0 {
		return "", false
	}
	body := strings.TrimSpace(rest[:closeAt])
	body = strings.TrimPrefix(body, ">>>")
	body = strings.TrimSuffix(strings.TrimSpace(body), "<<<")
	var envelope struct {
		CompletionState string `json:"completion_state"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &envelope); err != nil {
		return "", false
	}
	return strings.TrimSpace(envelope.CompletionState), true
}
