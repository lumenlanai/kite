package daemon

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// 每家 × 每放行档的**完整 argv** 断言。
//
// 🔴 为什么非要断言完整序列，而不是「参数在不在里面」：
//
// 2026-09-02 生产上两条工单连着栽在同一处——放行档参数被一律前置，对 opencode 拼成
// `opencode --auto run <prompt>`，而 `--auto` 属于 `run` 子命令、顶层是另一个命令，
// 于是 CLI 打印顶层 usage 并 exit 1，执行体 0.6 秒退出、零报告（行动 ap_87da7940）。
// 参数**在** argv 里，只是位置错了——只查「在不在」的断言一条都拦不住。
//
// 而当时的真机门是全绿的：它自己按 `append(permissionArgs, argvTail...)` 又拼了一遍，
// 复刻了产品代码的拼法，两边一致地错。所以这条门取 argv 的地方必须是
// assembleHeadlessArgv——**产品代码走的就是它**。把任一家任一档的参数挪到错误位置，
// 或者改动落点表，这里立刻变红。
type headlessArgvGolden struct {
	vendor string
	mode   string
	// want 为 nil = 这一家这一档**没有已核实的写法**，调用必须被明确拒绝而不是用原生默认跑。
	want []string
}

// headlessArgvGoldens 是全量矩阵：agentRows 的 headless 条目 里的每一家 × 三档，一条都不缺。
// TestHeadlessArgvGoldenCoversEveryVendor 会盯着这一点。
func headlessArgvGoldens() []headlessArgvGolden {
	return []headlessArgvGolden{
		{"claude-code", headlessPermissionAutomation, []string{"--tools", "Read,Glob,Grep,WebSearch,WebFetch", "--allowedTools", "WebSearch,WebFetch", "-p", "PROMPT", "--output-format", "json"}},
		// grok 只开放自动这一档：dontAsk 与 --tools 两层都在，没有 web_fetch。
		{"grok", headlessPermissionAutomation, []string{"--permission-mode", "dontAsk", "--tools", "web_search,read_file,grep,list_dir",
			"--disallowed-tools", "search_tool,use_tool", "--no-subagents", "--no-memory", "-p", "PROMPT", "--output-format", "json"}},
		{"grok", headlessPermissionReadOnly, nil},
		{"grok", headlessPermissionWorkspaceWrite, nil},
		{"grok", headlessPermissionFullAccess, nil},
		{"codex", headlessPermissionAutomation, []string{"-s", "read-only", "-c", "check_for_update_on_startup=false", "exec", "--skip-git-repo-check", "PROMPT"}},
		{"codebuddy", headlessPermissionAutomation, []string{"--permission-mode", "plan", "-p", "PROMPT", "--output-format", "json"}},
		{"copilot", headlessPermissionAutomation, []string{"--mode", "plan", "-p", "PROMPT"}},
		{"qwen-code", headlessPermissionAutomation, []string{"--approval-mode", "plan", "PROMPT", "--output-format", "json"}},
		{"openclaude", headlessPermissionAutomation, []string{"--permission-mode", "plan", "--print", "PROMPT", "--output-format", "json"}},
		{"deepseek-harness", headlessPermissionAutomation, []string{"--profile", "headless", "PROMPT"}},
		{"opencode", headlessPermissionAutomation, nil},
		{"qoder", headlessPermissionAutomation, nil},
		{"mistral-vibe", headlessPermissionAutomation, nil},
		{"mimo-code", headlessPermissionAutomation, nil},
		// claude / codebuddy / copilot / qoder / deepseek：参数都是全局的，前置正确。
		// 只读档用 auto，因为 plan 会等待人工批准，
		// 无人值守里没有人会批准退出，同一档下 MCP 工具还一律被拒（生产实拍见 headless_spec.go）。
		{"claude-code", headlessPermissionReadOnly,
			[]string{"--permission-mode", "auto", "-p", "PROMPT", "--output-format", "json"}},
		{"claude-code", headlessPermissionWorkspaceWrite,
			[]string{"--permission-mode", "bypassPermissions", "-p", "PROMPT", "--output-format", "json"}},
		{"claude-code", headlessPermissionFullAccess,
			[]string{"--dangerously-skip-permissions", "-p", "PROMPT", "--output-format", "json"}},

		{"codebuddy", headlessPermissionReadOnly,
			[]string{"--permission-mode", "plan", "-p", "PROMPT", "--output-format", "json"}},
		{"codebuddy", headlessPermissionWorkspaceWrite,
			[]string{"--permission-mode", "acceptEdits", "-p", "PROMPT", "--output-format", "json"}},
		{"codebuddy", headlessPermissionFullAccess,
			[]string{"-y", "-p", "PROMPT", "--output-format", "json"}},

		// codex：`-s` / `-c` 是全局参数，必须留在 `exec` **之前**——放到之后，
		// mcp_servers.* 覆盖会静默不生效（工具面凭空消失）。
		{"codex", headlessPermissionReadOnly,
			[]string{"-s", "read-only", "-c", "check_for_update_on_startup=false", "exec", "--skip-git-repo-check", "PROMPT"}},
		{"codex", headlessPermissionWorkspaceWrite,
			[]string{"-s", "workspace-write", "-c", "sandbox_workspace_write.network_access=true", "-c", "check_for_update_on_startup=false", "exec", "--skip-git-repo-check", "PROMPT"}},
		{"codex", headlessPermissionFullAccess,
			[]string{"--dangerously-bypass-approvals-and-sandbox", "-c", "check_for_update_on_startup=false", "exec", "--skip-git-repo-check", "PROMPT"}},

		{"copilot", headlessPermissionReadOnly, []string{"--mode", "plan", "-p", "PROMPT"}},
		{"copilot", headlessPermissionWorkspaceWrite, []string{"--allow-tool", "write", "-p", "PROMPT"}},
		{"copilot", headlessPermissionFullAccess, []string{"--allow-all", "-p", "PROMPT"}},

		{"deepseek-harness", headlessPermissionReadOnly, []string{"--profile", "headless", "PROMPT"}},
		{"deepseek-harness", headlessPermissionWorkspaceWrite, []string{"--profile", "headless", "PROMPT"}},
		{"deepseek-harness", headlessPermissionFullAccess, []string{"--profile", "headless", "PROMPT"}},

		// 🔴 opencode：`run` 是子命令，放行档参数必须在它**之后**。
		// 这三行就是那次生产断链的回归钉子。
		{"opencode", headlessPermissionReadOnly, []string{"run", "PROMPT"}},
		{"opencode", headlessPermissionWorkspaceWrite, []string{"run", "--auto", "PROMPT"}},
		{"opencode", headlessPermissionFullAccess, []string{"run", "--auto", "PROMPT"}},

		// qoder 只读档、trae 与 kimi 三档：矩阵里没有已核实的写法，必须被拒绝。
		{"qoder", headlessPermissionReadOnly, nil},
		{"qoder", headlessPermissionWorkspaceWrite,
			[]string{"--permission-mode", "accept_edits", "-p", "PROMPT"}},
		{"qoder", headlessPermissionFullAccess,
			[]string{"--dangerously-skip-permissions", "-p", "PROMPT"}},

		{"trae", headlessPermissionReadOnly, nil},
		{"trae", headlessPermissionWorkspaceWrite, nil},
		{"trae", headlessPermissionFullAccess, nil},

		{"kimi", headlessPermissionReadOnly, nil},
		{"kimi", headlessPermissionWorkspaceWrite, nil},
		{"kimi", headlessPermissionFullAccess, nil},

		{"qwen-code", headlessPermissionReadOnly, []string{"--approval-mode", "plan", "PROMPT", "--output-format", "json"}},
		{"qwen-code", headlessPermissionWorkspaceWrite, []string{"--approval-mode", "auto-edit", "PROMPT", "--output-format", "json"}},
		{"qwen-code", headlessPermissionFullAccess, []string{"--approval-mode", "yolo", "PROMPT", "--output-format", "json"}},
		{"openclaude", headlessPermissionReadOnly, []string{"--permission-mode", "plan", "--print", "PROMPT", "--output-format", "json"}},
		{"openclaude", headlessPermissionWorkspaceWrite, []string{"--permission-mode", "acceptEdits", "--print", "PROMPT", "--output-format", "json"}},
		{"openclaude", headlessPermissionFullAccess, []string{"--dangerously-skip-permissions", "--print", "PROMPT", "--output-format", "json"}},
		{"auggie", headlessPermissionReadOnly, nil},
		{"auggie", headlessPermissionWorkspaceWrite, nil},
		{"auggie", headlessPermissionFullAccess, nil},
		{"amp", headlessPermissionReadOnly, nil},
		{"amp", headlessPermissionWorkspaceWrite, nil},
		{"amp", headlessPermissionFullAccess, nil},
		{"mistral-vibe", headlessPermissionReadOnly, nil},
		{"mistral-vibe", headlessPermissionWorkspaceWrite, nil},
		{"mistral-vibe", headlessPermissionFullAccess, []string{"--auto-approve", "PROMPT", "--output", "json"}},
		{"mimo-code", headlessPermissionReadOnly, nil},
		{"mimo-code", headlessPermissionWorkspaceWrite, nil},
		{"mimo-code", headlessPermissionFullAccess, []string{"run", "--yolo", "PROMPT"}},
		{"pi", headlessPermissionReadOnly, nil},
		{"pi", headlessPermissionWorkspaceWrite, nil},
		{"pi", headlessPermissionFullAccess, nil},
	}
}

type argvSelectionFixture struct {
	patch        []daemonext.DSHPatchEntry
	defaultModel string
	models       map[string]wire.TeamModel
}

func (s argvSelectionFixture) Default() (string, bool) { return s.defaultModel, s.defaultModel != "" }

func (s argvSelectionFixture) PatchEntries() []daemonext.DSHPatchEntry { return s.patch }

func (s argvSelectionFixture) Model(selected string) (string, wire.TeamModel, bool) {
	model, found := s.models[selected]
	return "deepseek-official", model, found
}

func TestHeadlessArgvGoldenPerVendorPerMode(t *testing.T) {
	for _, golden := range headlessArgvGoldens() {
		t.Run(golden.vendor+"/"+golden.mode, func(t *testing.T) {
			permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(golden.vendor, golden.mode)
			if golden.want == nil {
				if permissionOK {
					t.Fatalf("🔴 %s 的 %s 档冒出了一份写法：%v\n"+
						"没核实过的写法不许进表——缺档时调用必须被明确拒绝，"+
						"而不是悄悄用一个可能能写文件的档跑起来。",
						golden.vendor, golden.mode, permissionArgs)
				}
				return
			}
			if !permissionOK {
				t.Fatalf("🔴 %s 的 %s 档写法不见了：这一档本来是已核实的",
					golden.vendor, golden.mode)
			}
			base, baseOK := remoteAgentArgv(golden.vendor, "PROMPT")
			if !baseOK {
				t.Fatalf("🔴 %s 没有已登记的一次性入口", golden.vendor)
			}
			// 取 argv 的地方必须是产品代码那一处，不在测试里重拼一遍。
			got, failedKind, placedOK := assembleHeadlessArgv(
				golden.vendor, base, headlessArgvParts{permission: permissionArgs},
			)
			if !placedOK {
				t.Fatalf("🔴 %s/%s 的 %s 参数放不下去：锚点在 argv 里找不到",
					golden.vendor, golden.mode, failedKind)
			}
			if !slices.Equal(got, golden.want) {
				t.Fatalf("🔴 %s 的 %s 档 argv 变了\n实际: %#v\n期望: %#v\n"+
					"位置错了的后果不是报错清楚的失败，而是 CLI 打印 usage 并 exit 1——"+
					"在无人值守链路上表现为秒级退出、零报告，从现象反推不到参数位置。",
					golden.vendor, golden.mode, got, golden.want)
			}
			if golden.mode == headlessPermissionAutomation {
				if golden.vendor == "deepseek-harness" && !slices.Equal(permissionEnv, []string{"DSH_PERMISSION_MODE=read-only"}) {
					t.Fatalf("DeepSeek automation environment = %v", permissionEnv)
				}
				spec := agentRows[golden.vendor].headless
				for _, minimal := range [][]string{spec.minimalArgs, spec.minimalGlobalArgs} {
					for i := 0; len(minimal) != 0 && i+len(minimal) <= len(got); i++ {
						if slices.Equal(got[i:i+len(minimal)], minimal) {
							t.Fatalf("automation argv included minimal context flags: %v", got)
						}
					}
				}
			}
		})
	}
	t.Run("team DeepSeek patch", func(t *testing.T) {
		disabled := false
		selection, err := headlessSelectionArgs("deepseek-harness", "", "", t.TempDir(), headlessSelectionSource{
			team: argvSelectionFixture{patch: []daemonext.DSHPatchEntry{{ID: "llm-deepseek-account", Enabled: &disabled}}},
		})
		if err != nil || len(selection.model) != 2 || selection.model[0] != "--patch" {
			t.Fatalf("team launches must supply a patch file: %v, %v", selection.model, err)
		}
		defer selection.cleanup()
		base, ok := remoteAgentArgv("deepseek-harness", "PROMPT")
		argv, kind, placed := assembleHeadlessArgv("deepseek-harness", base, headlessArgvParts{model: selection.model})
		index := slices.Index(argv, "--patch")
		if !ok || !placed || index < 0 || index+1 >= len(argv) || argv[index+1] != selection.model[1] {
			t.Fatalf("team launcher lost the patch in %v (%s)", argv, kind)
		}
		var entries []dshPatchEntry
		body, err := os.ReadFile(argv[index+1])
		if err != nil || yaml.Unmarshal(body, &entries) != nil || !slices.ContainsFunc(entries, func(entry dshPatchEntry) bool {
			return entry.ID == "llm-deepseek-account" && entry.Enabled != nil && !*entry.Enabled
		}) {
			t.Fatal("the team patch did not disable the DeepSeek account plugin")
		}
	})
	// N06：团队版选 Pro + low 要经 ACP 真正切到 DSH；读回取 DSH 回显的实际值，不是请求值。
	// 模型列表用真机录下的 session/new（dshRealSessionNew）：DSH 列出的值是 ["provider","id"] 串（N06 rc3）。
	t.Run("team DeepSeek ACP selection", func(t *testing.T) {
		team := argvSelectionFixture{models: map[string]wire.TeamModel{
			"deepseek/deepseek-flash":  {ID: "deepseek-flash", Efforts: []string{"off", "low", "high", "max"}},
			"deepseek/deepseek-v4-pro": {ID: "deepseek-v4-pro", Efforts: []string{"low", "high", "max"}},
		}}
		if runtime.GOOS != "windows" {
			dir := t.TempDir()
			bin := filepath.Join(dir, "dump-config")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' '- id: agent-default-model' '  config: {provider: deepseek-official, model: deepseek-v4-flash}'\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv(dshBinEnv, bin)
			manager := newManagedDSHManager(filepath.Join(dir, "dsh"), agents.Lock{})
			dshManagerMu.Lock()
			previous := dshManagerInst
			dshManagerInst = manager
			dshManagerMu.Unlock()
			t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })
			const flash = "deepseek/deepseek-flash"
			team.patch = []dshPatchEntry{{ID: "llm-deepseek-account", Name: "account"}}
			for _, pick := range []struct{ explicit, fallback string }{{flash, ""}, {"", flash}, {"", ""}} {
				team.defaultModel = pick.fallback
				selected := dshTeamStartModel(team, pick.explicit, false)
				patch, err := headlessSelectionArgs("deepseek-harness", selected, "", dir,
					headlessSelectionSource{ctx: t.Context(), profile: "acp", team: team})
				if err != nil || len(patch.model) != 2 {
					t.Fatalf("ACP launch patch for %+v: %v, %v", pick, patch.model, err)
				}
				defer patch.cleanup()
				body, err := os.ReadFile(patch.model[1])
				id := strings.Contains(string(body), "id: acp")
				if err != nil || id != (pick.explicit != "" || pick.fallback != "") ||
					id && (!strings.Contains(string(body), "provider: deepseek-official") || !strings.Contains(string(body), "model: deepseek-flash")) {
					t.Fatalf("ACP launch patch for %+v: %s, %v", pick, body, err)
				}
			}
		}
		const saved = `["deepseek-official","deepseek-flash"]`
		for _, model := range []string{saved, ""} {
			launcher := argvSelectionFixture{patch: []daemonext.DSHPatchEntry{{ID: "llm-deepseek-account", Name: "account"}}}
			staged, err := headlessSelectionArgs("deepseek-harness", "", "", t.TempDir(), headlessSelectionSource{
				profile: "acp", team: launcher, launchModel: model,
			})
			if err != nil || len(staged.model) != 2 {
				t.Fatalf("resume patch: %v, %v", staged.model, err)
			}
			defer staged.cleanup()
			body, err := os.ReadFile(staged.model[1])
			if err != nil {
				t.Fatal(err)
			}
			containsModel := strings.Contains(string(body), "id: acp") &&
				strings.Contains(string(body), "provider: deepseek-official") && strings.Contains(string(body), "model: deepseek-flash")
			if containsModel != (model != "") {
				t.Fatalf("resume model %q produced patch %s", model, body)
			}
		}
		var recorded dshConfigResult
		if err := json.Unmarshal([]byte(dshRealSessionNew), &recorded); err != nil {
			t.Fatal(err)
		}
		const pro, flash = `["deepseek-official","deepseek-v4-pro"]`, `["deepseek-official","deepseek-flash"]`
		// run 起一个只回 set_config_option 的假 DSH，返回读回值与 DSH 收到的设置。
		run := func(selected, effort string) (string, string, []string, error) {
			toDSH, fromKite := io.Pipe()
			fromDSH, toKite := io.Pipe()
			defer fromKite.Close()
			defer toKite.Close()
			var mu sync.Mutex
			var calls []string
			echoed := recorded.ConfigOptions[0] // 假 DSH 记住当前模型，像真机一样跨调用保持
			go func() {
				decoder, encoder := json.NewDecoder(toDSH), json.NewEncoder(toKite)
				for {
					var req struct {
						ID     json.RawMessage   `json:"id"`
						Params map[string]string `json:"params"`
					}
					if decoder.Decode(&req) != nil {
						return
					}
					mu.Lock()
					calls = append(calls, req.Params["configId"]+"="+req.Params["value"])
					mu.Unlock()
					effort := dshConfigOption{ID: "reasoning_effort", Category: "thought_level", CurrentValue: "high", Options: []dshConfigChoice{{Value: "low"}, {Value: "high"}}}
					if req.Params["configId"] == "reasoning_effort" {
						effort.CurrentValue = req.Params["value"]
					}
					if req.Params["configId"] == "model" {
						echoed.CurrentValue = req.Params["value"]
					}
					options := []dshConfigOption{echoed, effort}
					_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": dshConfigResult{ConfigOptions: options}})
				}
			}()
			s := newACPSession(dshOptions{SessionID: "s-team-selection", LedgerDir: t.TempDir(), Emit: func(wire.Frame) {}})
			s.peer = acp.NewPeer(fromKite, fromDSH, nil, nil)
			s.state, s.agentID = dshIdle, "fixture"
			s.setConfigEchoLocked(recorded.ConfigOptions)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { _ = s.peer.Serve(ctx) }()
			err := s.configureTeamContext(ctx, team, selected, effort)
			model, actual := s.configValues()
			mu.Lock()
			defer mu.Unlock()
			return model, actual, slices.Clone(calls), err
		}
		if model, effort, calls, err := run("deepseek/deepseek-v4-pro", "low"); err != nil || model != pro || effort != "low" ||
			!slices.Equal(calls, []string{"model=" + pro, "reasoning_effort=low"}) {
			t.Fatalf("Pro + low did not reach DSH: %s/%s %v calls=%v", model, effort, err, calls)
		}
		if model, effort, calls, err := run("deepseek/deepseek-v4-pro", "max"); err != nil || model != pro || effort != "high" ||
			!slices.Equal(calls, []string{"model=" + pro}) {
			t.Fatalf("an unlisted depth must start and read back the actual depth: %s/%s %v calls=%v", model, effort, err, calls)
		}
		if model, _, calls, err := run("deepseek/deepseek-flash", ""); err != nil || model != flash || !slices.Equal(calls, []string{"model=" + flash}) {
			t.Fatalf("the default Flash did not reach DSH: %s %v calls=%v", model, err, calls)
		}
	})
}

// 新加一家 CLI 却不给它写 golden，这条门会红。
func TestHeadlessArgvGoldenCoversEveryVendor(t *testing.T) {
	covered := map[string]map[string]bool{}
	for _, golden := range headlessArgvGoldens() {
		if covered[golden.vendor] == nil {
			covered[golden.vendor] = map[string]bool{}
		}
		covered[golden.vendor][golden.mode] = true
	}
	grokCap := wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly", Cost: true, Model: true, Effort: true}
	if cap := automationCapsFor("grok"); cap == nil || *cap != grokCap {
		t.Errorf("grok automation capability = %+v, want %+v", cap, grokCap)
	}
	for vendor, row := range agentRows {
		if row.headless == nil {
			continue
		}
		if row.headless.oneShot != nil {
			excluded := slices.Contains([]string{"auggie", "amp", "trae", "kimi", "pi", "opencode", "qoder", "mistral-vibe", "mimo-code"}, vendor)
			cap := automationCapsFor(vendor)
			if excluded && cap != nil || !excluded && (cap == nil || cap.Files != "readOnly") {
				t.Errorf("%s automation capability = %+v, excluded = %t", vendor, cap, excluded)
			}
		}
		for _, mode := range []string{
			headlessPermissionReadOnly, headlessPermissionWorkspaceWrite, headlessPermissionFullAccess,
		} {
			if !covered[vendor][mode] {
				t.Errorf("🔴 %s 的 %s 档没有 golden：每家每档的完整 argv 都要钉住，"+
					"漏掉的那一档就是下一次生产断链的位置", vendor, mode)
			}
		}
	}
}

// 不认 cwd 的家必须把工作目录放进 argv，且放在锚点之后。
//
// 启动成功不等于干对了活：opencode 修好启动之后，第一次真机门就把 `git init`
// 建到了测试进程的包目录里——它无视 cmd.Dir。工作目录错了是「在别人的目录里动手」，
// 比不跑更糟，所以这条单独钉。
func TestHeadlessArgvCarriesWorkdirForVendorsIgnoringCwd(t *testing.T) {
	const workdir = "/home/you/worktree/kite-v01023"
	workdirArgs, needed := headlessWorkdirArgs("opencode", workdir)
	if !needed {
		t.Fatalf("🔴 opencode 必须显式带工作目录：它不认进程 cwd（2026-09-02 真机核实）")
	}
	base, _ := remoteAgentArgv("opencode", "PROMPT")
	permissionArgs, _, _ := headlessPermissionArgs("opencode", headlessPermissionWorkspaceWrite)
	got, _, ok := assembleHeadlessArgv("opencode", base, headlessArgvParts{
		permission: permissionArgs, workdir: workdirArgs,
	})
	if !ok {
		t.Fatal("🔴 opencode 的工作目录参数放不下去")
	}
	want := []string{"run", "--dir", workdir, "--auto", "PROMPT"}
	if !slices.Equal(got, want) {
		t.Fatalf("🔴 opencode 带工作目录的 argv 变了"+"\n实际: %#v\n期望: %#v", got, want)
	}
	// 跟随 cwd 的家不该凭空长出一个工作目录参数。
	for _, vendor := range []string{"claude-code", "codex", "copilot", "codebuddy"} {
		if _, needed := headlessWorkdirArgs(vendor, workdir); needed {
			t.Errorf("🔴 %s 跟随进程 cwd，不该带工作目录参数——没核实的写法不许进表", vendor)
		}
	}
}

// 落点表说了要插在锚点之后，就必须真的在锚点之后——而不是碰巧被前置对了。
func TestHeadlessArgvAnchoredArgsLandAfterAnchor(t *testing.T) {
	for vendor, row := range agentRows {
		spec := row.headless
		if spec == nil {
			continue
		}
		anchor, anchored := spec.argAnchors[headlessArgPermission]
		if !anchored || anchor == "" {
			continue
		}
		base, baseOK := remoteAgentArgv(vendor, "PROMPT")
		if !baseOK {
			continue
		}
		for _, mode := range []string{
			headlessPermissionWorkspaceWrite, headlessPermissionFullAccess,
		} {
			permissionArgs, _, permissionOK := headlessPermissionArgs(vendor, mode)
			if !permissionOK || len(permissionArgs) == 0 {
				continue
			}
			got, _, placedOK := assembleHeadlessArgv(
				vendor, base, headlessArgvParts{permission: permissionArgs},
			)
			if !placedOK {
				t.Fatalf("🔴 %s/%s 放置失败", vendor, mode)
			}
			anchorAt := slices.Index(got, anchor)
			firstArgAt := slices.Index(got, permissionArgs[0])
			if anchorAt < 0 {
				t.Fatalf("🔴 %s 的 argv 里没有锚点 %q", vendor, anchor)
			}
			if firstArgAt < anchorAt {
				t.Fatalf("🔴 %s/%s 的放行档参数落在锚点 %q **之前**：%#v\n"+
					"这正是 2026-09-02 生产断链的形态——CLI 会打印 usage 并 exit 1。",
					vendor, mode, anchor, got)
			}
		}
	}
}

// 锚点找不到时必须明确失败，不许猜一个位置放上去。
func TestHeadlessArgvRefusesWhenAnchorMissing(t *testing.T) {
	// opencode 的锚点是 `run`；给一条不含 run 的 argv，放置必须失败。
	got, failedKind, placedOK := assembleHeadlessArgv(
		"opencode", []string{"PROMPT"}, headlessArgvParts{permission: []string{"--auto"}},
	)
	if placedOK {
		t.Fatalf("🔴 锚点缺失却放置成功了：%#v\n"+
			"猜一个位置放上去，等于把「CLI 打印 usage 并 exit 1」留到生产上才发现", got)
	}
	if failedKind != headlessArgPermission {
		t.Fatalf("🔴 失败类别应当指名道姓是 %q，实际 %q", headlessArgPermission, failedKind)
	}
}
