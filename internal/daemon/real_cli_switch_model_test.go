//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门（C33 对话中途换模型）：真 claude 的 `/model` 选择器里走一遍事务（codex 走官方接口换模型，不在这里）。
//
// 为什么必须真跑：事务里的每一个键、每一处读屏都押在两家 CLI 的原生选择器上——
//
//	① claude 的 `s` 是「只对本会话」、回车是「存成默认」。按错一个键，
//	   用户那台电脑上的默认模型就被悄悄改掉（单测里选择器是我们自己演的，演不出 CLI 改版）；
//	② 草稿暂存 / 取回（claude ctrl+s）在真输入框里到底生不生效，只有真 TUI 说了算。
//
// Claude Code 先发一条短消息热缓存。隔离：用临时配置目录（CLAUDE_CONFIG_DIR），
// 只把凭据拷进去（0600），用户自己的配置与默认模型全程不碰；并清掉 CLAUDE_CODE_* 环境变量（它们会盖过设置文件里的取值）。
//
// 断言的是不变量而不是某个具体模型（候选在账号里不一定都有）：
//
//   - 至少有一个候选换成了（applied / partial），其余是 model_not_listed 而不是别的失败；
//
//   - 配置文件逐字节不变（只按了 s；或者回显说存成了默认、已被还原且如实报了 persistedReverted）；
//
//   - 草稿原样回到输入框、没有被当成消息发出去；
//
//   - 快照记着这次换的结果（来源 user_switch）。
//
//     KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLISwitchModel -v
func TestRealCLISwitchModel(t *testing.T) {
	requireRealCLI(t)
	// 与生产读屏一致：用带颜色的原生版面。
	for _, key := range []string{"NO_COLOR"} {
		if v, ok := os.LookupEnv(key); ok {
			_ = os.Unsetenv(key)
			t.Cleanup(func() { _ = os.Setenv(key, v) })
		}
	}
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "CLAUDE_CODE_") {
			_ = os.Unsetenv(name)
			t.Cleanup(func() { _ = os.Setenv(name, value) })
		}
	}
	t.Run("claude-code", func(t *testing.T) { runRealCLISwitchModel(t, "claude-code") })
	t.Run("opencode", func(t *testing.T) { // KZ2 v3 M2–M3：经插件桥换，结论与快照只认读回；根会话首条消息才建，带一句短首句
		from, to := os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL"), os.Getenv("KITE_REAL_CLI_OPENCODE_SWITCH_MODEL")
		if from == "" || to == "" || from == to {
			t.Fatal("set KITE_REAL_CLI_OPENCODE_MODEL and a different KITE_REAL_CLI_OPENCODE_SWITCH_MODEL")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		sup, _, sid := startRealOpenCode(t, ctx, wire.SessionStart{Model: from, InitialPrompt: "Reply exactly KZSW_OK. Do not use tools."})
		for end := time.Now().Add(60 * time.Second); realOpenCodeOptions(sup, sid).Source != wire.RuntimeSourceReadback; time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("根会话 60 s 内没有读回")
			}
		}
		for i, target := range []string{to, "opencode/kite-no-such-model"} {
			res := sup.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: fmt.Sprintf("oc-switch-%d", i), Model: target})
			o := realOpenCodeOptions(sup, sid)
			if i == 0 && (res.Outcome != wire.SwitchOutcomeApplied || res.Model != to || o.Model != to || o.Source != wire.RuntimeSourceReadback) {
				t.Fatalf("换到 %s：%+v，快照 %+v", to, res, o)
			}
			if i == 1 && (res.Outcome != wire.SwitchOutcomeNotApplied || res.Reason != wire.SwitchReasonModelNotListed || o.Model != to) {
				t.Fatalf("清单外的模型应被拒、快照不动：%+v，快照 %+v", res, o)
			}
		}
	})
}

func runRealCLISwitchModel(t *testing.T, vendor string) {
	name := vendor
	if vendor == "claude-code" {
		name = "claude"
	}
	bin, ok := resolveAgentBin(name)
	if !ok {
		t.Skipf("CLI not installed: %s", name)
	}
	home, _ := os.UserHomeDir()
	workspace := t.TempDir()
	cfg := t.TempDir() // 隔离的配置目录
	var cfgFile, cfgBody string
	var candidates []string
	var efforts []string
	switch vendor {
	case "claude-code":
		if !copyCredential(t, filepath.Join(home, ".claude", ".credentials.json"), filepath.Join(cfg, ".credentials.json")) {
			t.Skip("没有可拷贝的 claude 凭据文件（macOS 钥匙串里的拿不出来）")
		}
		cfgFile, cfgBody = "settings.json", "{}\n"
		if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(fmt.Sprintf(`{"hasCompletedOnboarding":true,"theme":"dark","projects":{%q:{"hasTrustDialogAccepted":true}}}`, workspace)), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CONFIG_DIR", cfg)
		// 选择器列的是别名（2.1.310）或带版本号的展示名（2.1.28x），两种写法都试。
		candidates = []string{"sonnet", "haiku", "claude-sonnet-5-5", "claude-haiku-4-5"}
		efforts = []string{"low", "high"}
	}
	cfgPath := filepath.Join(cfg, cfgFile)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sup := NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}, nil, zap.NewNop())
	spec := ttySpecFor(vendor)
	const sid = "s-switch"
	args := spec.startupArgs
	if vendor == "claude-code" {
		args = append(append([]string(nil), args...), "--model", "sonnet", "Reply exactly KITE_MS_WARM_OK. Do not use tools.")
	}
	sess, err := startPTYSession(sup, sid, spec, bin, args, workspace, nil, 120, 40)
	if err != nil {
		t.Fatal(err)
	}
	ps := sess.(*ptySession)
	t.Cleanup(func() { _ = ps.Close() })
	ps.sup = sup
	ps.convVendor = vendor
	sup.sessions[sid] = ps
	meta := sessionMeta{vendor: vendor, workspace: workspace}
	sup.sessMeta[sid] = meta
	sup.prepareRuntimeOptions(sid, meta, false, true)
	go ps.Run()

	wait := func(stage string, accept func([]byte) bool) []byte {
		t.Helper()
		deadline := time.NewTimer(40 * time.Second)
		defer deadline.Stop()
		for {
			raw, _, _, _ := ps.Snapshot()
			if accept(raw) {
				return raw
			}
			select {
			case <-changed:
			case <-time.After(300 * time.Millisecond):
			case <-deadline.C:
				t.Fatalf("%s: native screen did not reach expected state:\n%s", stage, raw)
			}
		}
	}
	wait("input ready after warm-up", func(raw []byte) bool {
		return ps.bracketedPasteOn() && deliveryTestScreen(vendor, raw) == "ready" &&
			(vendor != "claude-code" || strings.Contains(string(raw), "· done "))
	})

	const draft = "我本来在写的半句话"
	if err := ps.WriteInput([]byte(draft)); err != nil {
		t.Fatal(err)
	}
	wait("draft echoed", func(raw []byte) bool { box, ok := tuiInputBox(vendor, raw); return ok && strings.Contains(box, draft) })

	run := func(id, model, effort string) wire.SessionSwitchResult {
		t.Helper()
		res := sup.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: id, Model: model, Effort: effort})
		t.Logf("switch %s model=%q effort=%q → %+v", id, model, effort, res)
		if res.Outcome == wire.SwitchOutcomeUnconfirmed {
			raw, _, _, _ := ps.Snapshot()
			var lines []string
			for _, l := range splitVisibleLines(raw) {
				lines = append(lines, l.text)
			}
			t.Logf("没能确认时的屏幕：\n%s", strings.Join(lines, "\n"))
		}
		return res
	}
	assertConfigUntouched := func(stage string, res wire.SessionSwitchResult) {
		t.Helper()
		// CLI 自己会往配置文件里写界面状态（codex 的 [tui]、首次提示记录），那不是默认设置；
		// 要断言的是「模型 / 深度」这两个默认值没被写进去。
		body, err := os.ReadFile(cfgPath)
		if err != nil || defaultsWrittenRe.Match(body) {
			t.Fatalf("%s: 默认模型 / 深度被写进了配置文件（res=%+v）：\n%s", stage, res, body)
		}
		// 只按 s 的路径下回显必须是「只对本会话」——persistedReverted 意味着我们按错了键、靠还原兜住了。
		if res.PersistedReverted {
			t.Fatalf("%s: 回显说存成了默认设置（persistedReverted）：事务按到了「存成默认」的键，只是被还原兜住了", stage)
		}
	}
	assertDraft := func(stage string) {
		t.Helper()
		raw := wait(stage+": draft back in the input box", func(raw []byte) bool {
			box, ok := tuiInputBox(vendor, raw)
			return ok && box == draft
		})
		box, ok := tuiInputBox(vendor, raw)
		if !ok || box != draft {
			t.Fatalf("%s: 草稿没有原样回到输入框：%q ok=%v\n%s", stage, box, ok, raw)
		}
	}

	if vendor == "claude-code" {
		const model, effort = "claude-opus-5-5", "high"
		res := run("r-warm-switch", model, effort)
		if res.Outcome != wire.SwitchOutcomeApplied || res.Model != model || res.Effort != effort {
			t.Fatalf("换模型和深度应在一轮后同时生效：%+v", res)
		}
		assertConfigUntouched("缓存预热后换模型", res)
		assertDraft("缓存预热后换模型")
	}

	// 1 换模型：候选里至少一个换成了。
	var landed wire.SessionSwitchResult
	for i, model := range candidates {
		res := run(fmt.Sprintf("r-model-%d", i), model, "")
		switch res.Outcome {
		case wire.SwitchOutcomeApplied, wire.SwitchOutcomePartial:
			assertConfigUntouched("换模型 "+model, res)
			assertDraft("换模型 " + model)
			if landed.Outcome == "" {
				landed = res
			}
		case wire.SwitchOutcomeNotApplied:
			if res.Reason != wire.SwitchReasonModelNotListed {
				t.Fatalf("候选 %s 没换成，原因应是「清单里没有」，实际 %+v", model, res)
			}
			assertDraft("跳过 " + model)
		default:
			t.Fatalf("候选 %s：事务没能确认结果 %+v", model, res)
		}
		if landed.Outcome != "" {
			break
		}
	}
	if landed.Outcome == "" {
		t.Fatalf("三个候选模型都不在这个账号的选择器里：%v", candidates)
	}
	state := func() wire.RuntimeOptions {
		sup.runtimeOptionsMu.Lock()
		defer sup.runtimeOptionsMu.Unlock()
		return sup.runtimeOptions[sid].options
	}
	if got := state(); got.Source != "user_switch" || landed.Model != "" && got.Model != landed.Model {
		t.Fatalf("快照没记下这次换的结果：%+v（事务回报 %+v）", got, landed)
	}

	// 2 只换深度：低 / 高各试一次；模型本身没有深度可调时事务如实回报，不算失败。
	switched := false
	for i, effort := range efforts {
		res := run(fmt.Sprintf("r-effort-%d", i), "", effort)
		switch res.Outcome {
		case wire.SwitchOutcomeApplied:
			switched = true
			// 评审必改 4：报「已换」就必须读回到这一档，空值不放行。
			if res.Effort != effort {
				t.Fatalf("深度没读回到 %s（空值也不算）：%+v", effort, res)
			}
			assertConfigUntouched("换深度 "+effort, res)
			assertDraft("换深度 " + effort)
		case wire.SwitchOutcomePartial:
			t.Logf("这个模型没有深度可调（%+v），跳过", res)
			assertConfigUntouched("换深度 "+effort, res)
			assertDraft("换深度 " + effort)
		case wire.SwitchOutcomeNotApplied:
			if res.Reason != wire.SwitchReasonEffortNotListed {
				t.Fatalf("深度 %s 没换成，原因应是「这一档没有」，实际 %+v", effort, res)
			}
			assertDraft("跳过深度 " + effort)
		default:
			t.Fatalf("深度 %s：事务没能确认结果 %+v", effort, res)
		}
	}
	t.Logf("换深度 %s", map[bool]string{true: "至少换成了一次", false: "该模型没有可调的档位（事务如实回报）"}[switched])

	// 3 同一个请求编号重发：原样回报、不再按键。
	again := run("r-model-0", candidates[0], "")
	if again.Outcome == "" {
		t.Fatal("重发的请求编号应原样回报上一次的结果")
	}
	if got := run("r-bad", "no-such-model-9-9", ""); got.Outcome != wire.SwitchOutcomeNotApplied {
		t.Fatalf("不存在的模型：应报没换成，实际 %+v", got)
	}
	assertDraft("收尾")
	assertConfigUntouched("收尾", wire.SessionSwitchResult{})
}

// 配置里的「默认模型 / 默认深度」键：claude 的 settings.json（"model"、"effortLevel"）。
var defaultsWrittenRe = regexp.MustCompile(`(?m)^\s*"?(model|effortLevel)"?\s*[:=]`)

func copyCredential(t *testing.T, from, to string) bool {
	t.Helper()
	body, err := os.ReadFile(from)
	if err != nil {
		return false
	}
	if err := os.WriteFile(to, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return true
}
