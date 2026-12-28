//go:build !windows

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

func TestExtractAgentCostClaudeJSONAndStream(t *testing.T) {
	const single = `{"type":"result","subtype":"success","result":"OK","total_cost_usd":0.0213}`
	const stream = `{"type":"system","subtype":"init"}
{"type":"result","result":"preliminary","total_cost_usd":0.003}
{"type":"assistant","message":{"content":[{"type":"text","text":"OK"}]}}
{"type":"result","subtype":"success","result":"OK","total_cost_usd":0.0213}`
	for _, sample := range []string{single, stream} {
		if cost := extractAgentCost("claude-code", sample); cost == nil || *cost != 0.0213 {
			t.Fatalf("Claude cost = %v, want 0.0213", cost)
		}
		if cost := extractAgentCost("codex", sample); cost != nil {
			t.Fatalf("Codex reported unexpected cost %v", *cost)
		}
	}
}

// 使用真实子进程测试跨机委派的发起与执行。
// Unix-tagged：用真 `sh -c` + syscall.Kill 验组杀收割（win-build 门只编译不跑测，go test 在 Linux 跑）。

func newRemoteTestLink(cfg *Config) *RelayLink {
	return &RelayLink{
		cfg:    cfg,
		log:    zap.NewNop(),
		ctx:    context.Background(),
		remote: newRemoteInitiator(),
	}
}

func TestCodexHeadlessSchemaStaysInsideExecSubcommand(t *testing.T) {
	base, ok := remoteAgentArgv("codex", "prompt")
	if !ok {
		t.Fatal("codex headless argv unavailable")
	}
	base, ok = minimalRemoteAgentArgv("codex", base)
	if !ok {
		t.Fatal("codex minimal context unavailable")
	}
	permission, _, ok := headlessPermissionArgs("codex", headlessPermissionReadOnly)
	if !ok {
		t.Fatal("codex read-only permission form unavailable")
	}
	base = append(permission, base...)
	got, ok := applyHeadlessSchemaArgs("codex", base, []string{"--output-schema", "/tmp/schema.json"})
	if !ok {
		t.Fatal("codex schema placement failed")
	}
	execIndex, schemaIndex, promptIndex := -1, -1, -1
	for index, arg := range got {
		switch arg {
		case "exec":
			execIndex = index
		case "--output-schema":
			schemaIndex = index
		case "prompt":
			promptIndex = index
		}
	}
	if execIndex < 0 || schemaIndex != execIndex+1 || promptIndex <= schemaIndex {
		t.Fatalf("--output-schema 必须位于 codex exec 之后、prompt 之前：%v", got)
	}
}

func TestRemoteExecArgvBypassesShellAndHonorsTimeout(t *testing.T) {
	ws := t.TempDir()
	l := newRemoteTestLink(&Config{AllowShell: true, Workspace: ws, MachineID: "m-target"})

	resp := l.runRemoteExec(wire.RemoteExecRequest{
		ReqID: "r-argv", Argv: []string{"printf", "%s", "hello; touch should-not-exist"},
	})
	if resp.Status != wire.RemoteStatusOK || resp.Stdout != "hello; touch should-not-exist" {
		t.Fatalf("shell-free argv response=%+v", resp)
	}
	if _, err := os.Stat(filepath.Join(ws, "should-not-exist")); !os.IsNotExist(err) {
		t.Fatalf("argv metacharacters escaped into a shell: %v", err)
	}

	// The real child must be killed (signal exit), not finish its 2s sleep normally.
	// Exact execution/grace deadlines are verified on the production wait path with a virtual clock.
	timed := l.runRemoteExec(wire.RemoteExecRequest{
		ReqID: "r-argv-timeout", Argv: []string{"sleep", "2"}, TimeoutMs: 100,
	})
	if timed.Status != wire.RemoteStatusError || !strings.Contains(timed.Error, "timed out") ||
		timed.EffectiveTimeoutMs != 100 || timed.ExitCode != -1 || timed.OutputIncomplete {
		t.Fatalf("argv timeout did not kill and reap the process: response=%+v", timed)
	}
}

// TestRemoteExecCwdIsWorkspace：命令在目标机 workspace 里跑（cmd.Dir=workspace）。
func TestRemoteExecCwdIsWorkspace(t *testing.T) {
	ws := t.TempDir()
	l := newRemoteTestLink(&Config{AllowShell: true, Workspace: ws, MachineID: "m-target"})
	resp := l.runRemoteExec(wire.RemoteExecRequest{ReqID: "r-cwd", Command: "pwd"})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("Status=%q want ok", resp.Status)
	}
	// macOS 的 TempDir 可能含 /private 前缀软链，故用 HasSuffix 容错。
	got := strings.TrimSpace(resp.Stdout)
	if !strings.HasSuffix(got, filepath.Base(ws)) {
		t.Fatalf("pwd=%q 不在 workspace %q 内", got, ws)
	}
}

// TestRemoteExecTimeoutGroupKillReaps：SIGTERM-ignoring 命令超时 → 进程组 SIGTERM→SIGKILL 收割：
//   - timedOut 状态 error；
//   - 不 hang（有界返回，证明 SIGKILL 逃生对 TERM-ignoring 忙循环生效）；
//   - 后台子进程被组杀收割（无孤儿——只杀组长会漏掉它）。
func TestRemoteExecTimeoutGroupKillReaps(t *testing.T) {
	oldGrace := remoteProcKillGrace
	remoteProcKillGrace = 150 * time.Millisecond
	defer func() { remoteProcKillGrace = oldGrace }()

	ws := t.TempDir()
	pidFile := filepath.Join(ws, "child.pid")
	l := newRemoteTestLink(&Config{AllowShell: true, Workspace: ws, MachineID: "m-target"})

	// 父 shell：后台起一个 `sleep 60` 子进程记录其 pid，然后 trap 掉 TERM + 忙循环——
	// 父只有 SIGKILL 才死（证逃生升级），子 sleep 由组杀收割（证组targeting、无孤儿）。
	cmd := fmt.Sprintf(`sleep 60 & echo $! > %s; trap "" TERM; while true; do :; done`, pidFile)
	start := time.Now()
	resp := l.runRemoteExec(wire.RemoteExecRequest{ReqID: "r-timeout", Command: cmd, TimeoutMs: 300})
	elapsed := time.Since(start)

	if resp.Status != wire.RemoteStatusError || !strings.Contains(resp.Error, "timed out") {
		t.Fatalf("want error/timed out, got Status=%q Error=%q", resp.Status, resp.Error)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("疑似 hang：耗时 %v（应在 timeout+grace 内返回）", elapsed)
	}
	// 子进程应被组杀收割：读回 pid，断言进程已不存在（kill(pid,0)=ESRCH）。
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("读子进程 pidFile 失败: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("子进程 pid 解析失败: %q", string(data))
	}
	// 给收割一点传播时间后断言已死。
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break // ESRCH：已被收割
		}
		if time.Now().After(deadline) {
			t.Fatalf("子进程 %d 未被组杀收割（孤儿）", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRemoteExecTimeoutClampAndTruncate：TimeoutMs 生效缩短 + 大输出诚实截断标注。
func TestRemoteExecOutputTruncation(t *testing.T) {
	oldMax := maxRemoteOutputBytes
	maxRemoteOutputBytes = 128
	defer func() { maxRemoteOutputBytes = oldMax }()

	ws := t.TempDir()
	l := newRemoteTestLink(&Config{AllowShell: true, Workspace: ws, MachineID: "m-target"})
	// 打印 1000 个字符，远超 128 上限。
	resp := l.runRemoteExec(wire.RemoteExecRequest{
		ReqID:   "r-trunc",
		Command: `for i in $(seq 1 1000); do printf x; done`,
	})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("Status=%q want ok", resp.Status)
	}
	if !strings.Contains(resp.Stdout, "输出已截断") {
		t.Fatalf("大输出未标注截断: %q", resp.Stdout)
	}
}

// TestRemoteAgentHeadlessNoSkipPermissions：headless 一次性委派拿回 claude json result；
// 且 argv **不含** --dangerously-skip-permissions（安全关键，用假 agent 脚本核 argv）。
func TestRemoteAgentHeadlessNoSkipPermissions(t *testing.T) {
	ws := t.TempDir()
	argvFile := filepath.Join(ws, "argv.txt")
	fake := filepath.Join(ws, "fakeclaude.sh")
	// 桩要吐 claude 事件流里真正带结果的那一行（type=result），不是一坨裸 JSON——
	// streamed 之后结果就不在老地方了，吐错地方的桩会把「取结果」这条路验成假绿。
	t.Setenv("GH_TOKEN", "fake-gh")
	// 只记变量在不在，失败时也不把环境打出来。
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + argvFile + "\necho \"${GH_TOKEN:+gh}\" > " +
		filepath.Join(ws, "tokens.txt") + "\necho '{\"type\":\"result\",\"result\":\"delegated-ok\"}'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Workspace: ws,
		MachineID: "m-target",
		AgentBins: map[string]AgentSpec{"claude-code": {Bin: fake}},
	}
	l := newRemoteTestLink(cfg)

	resp := l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-agent", Agent: "claude", Prompt: "hi there"})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("Status=%q want ok（Error=%q）", resp.Status, resp.Error)
	}
	if resp.Result != "delegated-ok" {
		t.Fatalf("result=%q want delegated-ok（应从 --output-format json 提取）", resp.Result)
	}
	argv, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("读 argv 文件失败: %v", err)
	}
	got := string(argv)
	if strings.Contains(got, "dangerously-skip-permissions") {
		t.Fatalf("argv 含 skip-permissions（安全回归！）: %q", got)
	}
	for _, want := range []string{"-p", "hi there", "--output-format", "json"} {
		if !strings.Contains(got, want) {
			t.Fatalf("argv 缺 %q: %q", want, got)
		}
	}
	assertAgentTokens := func() {
		t.Helper()
		tokens, err := os.ReadFile(filepath.Join(ws, "tokens.txt"))
		if err != nil || string(tokens) != "gh\n" {
			t.Fatalf("agent token variables = %q, %v", tokens, err)
		}
	}
	assertAgentTokens()

	// 自动任务：同样不带本机令牌，并且能搜网，不多给别的工具。
	resp = l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-auto", Agent: "claude", Prompt: "news",
		PermissionMode: headlessPermissionAutomation})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("automation Status=%q Error=%q", resp.Status, resp.Error)
	}
	argv, err = os.ReadFile(argvFile)
	if err != nil || !strings.Contains(string(argv), "--tools Read,Glob,Grep,WebSearch --allowedTools WebSearch ") {
		t.Fatalf("automation argv = %q, %v", argv, err)
	}
	assertAgentTokens()
}

// TestRemoteAgentCodexArgv（[F 批]）：codex headless 委派 argv 含 `--skip-git-repo-check` +
// `-c check_for_update_on_startup=false`（跳目录信任门 + 抑制更新弹窗），且**绝不含** skip-permissions。
func TestRemoteAgentCodexArgv(t *testing.T) {
	ws := t.TempDir()
	argvFile := filepath.Join(ws, "argv.txt")
	fake := filepath.Join(ws, "fakecodex.sh")
	// codex 的结果落在最后一条 item.completed(agent_message) 上（真机形态）。
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + argvFile + "\ncat > prompt.txt\necho '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"codex-done\"}}'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	l := newRemoteTestLink(&Config{
		Workspace: ws, MachineID: "m-target",
		AgentBins: map[string]AgentSpec{"codex": {Bin: fake}},
	})
	resp := l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-cx", Agent: "codex", Prompt: "现在几点"})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("Status=%q want ok（Error=%q）", resp.Status, resp.Error)
	}
	got, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("读 argv 文件失败: %v", err)
	}
	s := string(got)
	if strings.Contains(s, "dangerously-skip-permissions") {
		t.Fatalf("argv 含 skip-permissions（安全回归！）: %q", s)
	}
	for _, want := range []string{"exec", "--skip-git-repo-check", "check_for_update_on_startup=false"} {
		if !strings.Contains(s, want) {
			t.Fatalf("codex argv 缺 %q: %q", want, s)
		}
	}
	l.agents = []wire.AgentInfo{{Name: "codex", Models: []string{"gpt-6.1-sol-c"}}}
	l.modelKeyCap.Store(true)
	keyed := l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-cx-key", Agent: "codex", Prompt: "现在几点", Model: "openai/gpt-6.1-sol-c"})
	if argv, err := os.ReadFile(argvFile); keyed.Status != wire.RemoteStatusOK || err != nil || !strings.Contains(string(argv), "gpt-6.1-sol-c") || strings.Contains(string(argv), "openai/") {
		t.Fatalf("规范键应还原成原生值再进 argv：%+v %q %v", keyed, argv, err)
	}
	if bad := l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-cx-bad", Agent: "codex", Prompt: "x", Model: "openai/missing"}); bad.Status != wire.RemoteStatusError || bad.ErrorCode != wire.SwitchReasonModelNotListed {
		t.Fatalf("目录里没有的键应拒绝：%+v", bad)
	}
	l.modelKeyCap.Store(false)
	if prompt, err := os.ReadFile(filepath.Join(ws, "prompt.txt")); err != nil || string(prompt) != "现在几点" || strings.Contains(s, "现在几点") {
		t.Fatalf("codex prompt must only arrive on stdin: argv=%q stdin=%q err=%v", s, prompt, err)
	}
	if strings.Index(s, "check_for_update_on_startup=false") > strings.Index(s, "exec") {
		t.Fatalf("global Codex -c must precede exec so MCP overrides remain active: %q", s)
	}

	for _, tc := range []struct {
		version string
		blocked bool
	}{
		{version: "codex-cli 0.40.0", blocked: true},
		{version: "version unavailable"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			ws := t.TempDir()
			fake, output := filepath.Join(ws, "codex"), filepath.Join(ws, "argv.txt")
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then printf '%%s\n' '%s'; exit 0; fi
printf '%%s\n' "$@" > %q
cat > prompt.txt
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
`, tc.version, output)
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			link := newRemoteTestLink(&Config{Workspace: ws, AgentBins: map[string]AgentSpec{"codex": {Bin: fake}}})
			response := link.runRemoteAgent(wire.RemoteAgentRequest{
				ReqID: "version-gate", Agent: "codex", Prompt: "probe", OutputSchema: `{"type":"object"}`,
			})
			if tc.blocked {
				want := wire.UnappliedDetail{Code: "schema", Reason: "version_too_old"}
				if response.ErrorCode != launchFlagRefused || response.Detail == nil || response.Detail.Arg != "--output-schema" ||
					!slices.Contains(response.UnappliedOptions, want.Code) ||
					!slices.Contains(response.UnappliedDetails, want) {
					t.Fatalf("required schema flag must report its version refusal: %+v", response)
				}
				if _, err := os.Stat(output); !os.IsNotExist(err) {
					t.Fatalf("required flag refusal started a process, stat err=%v", err)
				}
				row, _ := rowFor("codex")
				gates := newLaunchFlags(t.Context(), row, fake, nil, ws, tc.version, false, "")
				got, details, rejected := gates.filter([]string{"exec", "--output-schema", "schema.json", "prompt"})
				if !slices.Equal(got, []string{"exec", "prompt"}) || !slices.Contains(details, want) || rejected != "" {
					t.Fatalf("optional schema flag was not removed with its operand: %v %v %q", got, details, rejected)
				}
				response = link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "prompt-matches-option", Agent: "codex", Prompt: "--output-schema"})
				argv, err := os.ReadFile(output)
				prompt, promptErr := os.ReadFile(filepath.Join(ws, "prompt.txt"))
				if err != nil || response.Status != wire.RemoteStatusOK || len(response.UnappliedDetails) != 0 ||
					slices.Contains(strings.Split(string(argv), "\n"), "--output-schema") || promptErr != nil || string(prompt) != "--output-schema" {
					t.Fatalf("literal prompt changed by startup flag handling: %+v argv=%q stdin=%q err=%v", response, argv, prompt, errors.Join(err, promptErr))
				}
				return
			}
			argv, err := os.ReadFile(output)
			if err != nil || response.Status != wire.RemoteStatusOK || !strings.Contains(string(argv), "--output-schema\n") {
				t.Fatalf("unknown version must leave the schema flag in place: %+v argv=%q err=%v", response, argv, err)
			}
		})
	}
}

func TestRemoteAgentNeverLeaksPerProcessCredentialIntoArgv(t *testing.T) {
	ws := t.TempDir()
	argvFile := filepath.Join(ws, "argv.txt")
	fake := filepath.Join(ws, "fakecodex.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + argvFile + "\ncat >/dev/null\necho '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	l := newRemoteTestLink(&Config{
		Workspace: ws, MachineID: "m-target",
		AgentBins: map[string]AgentSpec{"codex": {Bin: fake}},
	})
	resp := l.runRemoteAgent(wire.RemoteAgentRequest{
		ReqID: "r-cx-credential", Agent: "codex", Prompt: "perform scoped task",
		EphemeralEnv: map[string]string{"DEERLIGHT_CONTEXT_TOKEN": "dlt_secret"},
	})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("Status=%q Error=%q", resp.Status, resp.Error)
	}
	got, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "dlt_secret") {
		t.Fatalf("per-process credential escaped into argv: %q", got)
	}
	prompt := "-start\n" + strings.Repeat("stdin-data-01234\n", 12_800) + "tail"
	for _, tc := range []struct {
		name, input, code string
	}{
		{name: "complete", input: "cat > prompt.txt\n"},
		{name: "unread", code: wire.RemoteAgentErrorPromptShortRead},
		{name: "inherited pipe", input: "sleep 2 <&0 >/dev/null 2>&1 &\n", code: wire.RemoteAgentErrorPromptShortRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > argv.txt\n" + tc.input +
				"echo '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}'\n"
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			resp := l.runRemoteAgent(wire.RemoteAgentRequest{
				ReqID: "probe-stdin", Agent: "codex", Prompt: prompt, MaxRuntimeSeconds: 12,
			})
			if time.Since(start) > 11*time.Second {
				t.Fatal("prompt delivery did not return within its pipe wait budget")
			}
			if resp.ErrorCode != tc.code || (resp.Status == wire.RemoteStatusOK) != (tc.code == "") {
				t.Fatalf("status=%q, code=%q, want code %q", resp.Status, resp.ErrorCode, tc.code)
			}
			args, err := os.ReadFile(argvFile)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(args), "stdin-data-01234") || !strings.Contains(string(args), " -") {
				t.Fatalf("prompt leaked into argument list or stdin marker missing: %q", args)
			}
			if tc.code == "" {
				received, err := os.ReadFile(filepath.Join(ws, "prompt.txt"))
				if err != nil || string(received) != prompt {
					t.Fatalf("received %d prompt bytes, want %d: %v", len(received), len(prompt), err)
				}
			}
		})
	}
	t.Run("copilot documented piped prompt", func(t *testing.T) {
		work := t.TempDir()
		copilot := filepath.Join(work, "copilot")
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > argv.txt\ncat > prompt.txt\necho copilot-done\n"
		if err := os.WriteFile(copilot, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		link := newRemoteTestLink(&Config{Workspace: work, AgentBins: map[string]AgentSpec{"copilot": {Bin: copilot}}})
		response := link.runRemoteAgent(wire.RemoteAgentRequest{
			ReqID: "copilot-stdin", Agent: "copilot", Prompt: prompt, PermissionMode: "readOnly",
		})
		args, argsErr := os.ReadFile(filepath.Join(work, "argv.txt"))
		body, bodyErr := os.ReadFile(filepath.Join(work, "prompt.txt"))
		if response.Status != wire.RemoteStatusOK || argsErr != nil || bodyErr != nil || string(body) != prompt {
			t.Fatalf("documented piped prompt failed: %+v, read errors=%v", response, errors.Join(argsErr, bodyErr))
		}
		if strings.Contains(string(args), "stdin-data-01234") || slices.Contains(strings.Split(string(args), "\n"), "-p") {
			t.Fatalf("copilot piped prompt carried a positional argument: %q", args)
		}
	})
}

// TestRemoteAgentFailureNeverBecomesResult：agent 非零退出或没有 stdout 最终消息时必须
// fail closed。RC2 曾把 exit 1 的 Codex stderr 当作 Result + Status=ok，令调用方把
// 网络/启动失败误报成结果校验失败。
func TestRemoteAgentFailureNeverBecomesResult(t *testing.T) {
	tests := []struct {
		name     string
		script   string
		wantCode string
	}{
		{
			name:     "nonzero stderr",
			script:   "#!/bin/sh\ncat >/dev/null\necho '{\"looks\":\"complete\"}'\necho 'transport reconnecting' >&2\nexit 1\n",
			wantCode: wire.RemoteAgentErrorProcessFailed,
		},
		{
			name:     "zero with stderr only",
			script:   "#!/bin/sh\ncat >/dev/null\necho 'diagnostic only' >&2\nexit 0\n",
			wantCode: wire.RemoteAgentErrorResultMissing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			fake := filepath.Join(ws, "fakecodex.sh")
			if err := os.WriteFile(fake, []byte(tt.script), 0o755); err != nil {
				t.Fatal(err)
			}
			l := newRemoteTestLink(&Config{
				Workspace: ws, MachineID: "m-target",
				AgentBins: map[string]AgentSpec{"codex": {Bin: fake}},
			})
			resp := l.runRemoteAgent(wire.RemoteAgentRequest{
				ReqID: "r-codex-failure", Agent: "codex", Prompt: "return JSON",
			})
			if resp.Status != wire.RemoteStatusError {
				t.Fatalf("Status=%q want error（Error=%q Result=%q）", resp.Status, resp.Error, resp.Result)
			}
			if resp.Result != "" {
				t.Fatalf("失败诊断不得进入业务 Result，got %q", resp.Result)
			}
			if resp.ErrorCode != tt.wantCode {
				t.Fatalf("失败必须带稳定错误码，got %q want %q", resp.ErrorCode, tt.wantCode)
			}
		})
	}
}

func TestRemoteAgentFailureCodesAreStable(t *testing.T) {
	for _, tc := range []struct {
		goos string
		args []string
		shim bool
	}{
		{"linux", []string{"agent", strings.Repeat("é", 64*1024)}, false},
		{"windows", []string{"agent.exe", strings.Repeat("🪁", 16383)}, false},
		{"windows", []string{"cmd.exe", "/c", "agent.cmd", strings.Repeat("a", 8191)}, true},
	} {
		if code := checkPromptTransport(tc.goos, tc.shim, tc.args); code != wire.RemoteAgentErrorPromptTransport {
			t.Errorf("%s shim=%t returned %q", tc.goos, tc.shim, code)
		}
	}
	if code := checkPromptTransport("linux", false, []string{"agent", strings.Repeat("a", 128*1024-1)}); code != "" {
		t.Errorf("last valid Linux argument produced %q", code)
	}
	tests := []struct {
		name       string
		script     string
		maxRuntime int64
		wantCode   string
		agent      string // empty = opencode, which reports events
	}{
		{
			name: "no result", script: "#!/bin/sh\nexit 0\n",
			wantCode: wire.RemoteAgentErrorResultMissing,
		},
		{
			name:     "flag the agent does not know",
			script:   "#!/bin/sh\necho 'ERROR Unrecognized flag: --dir in command opencode run' >&2; exit 1\n",
			wantCode: wire.RemoteAgentErrorVersionUnsupported,
		},
		{
			name:     "signed out, reported as an error event",
			script:   "#!/bin/sh\necho '{\"type\":\"error\",\"error\":{\"name\":\"ProviderAuthError\",\"data\":{\"message\":\"Unauthorized\"}}}'; exit 1\n",
			wantCode: wire.RemoteAgentErrorLoginRequired,
		},
		{
			name:     "answer text mentioning a sign-in is not a reason",
			script:   "#!/bin/sh\necho '{\"type\":\"text\",\"text\":\"please log in\"}'; exit 1\n",
			wantCode: wire.RemoteAgentErrorProcessFailed,
		},
		{
			name:     "tool output on stderr after work started is not a reason",
			script:   "#!/bin/sh\necho '{\"type\":\"tool_use\"}'; echo 'curl: unauthorized' >&2; exit 1\n",
			wantCode: wire.RemoteAgentErrorProcessFailed,
		},
		{
			name:     "plain answer quoting an error is not a reason",
			script:   "#!/bin/sh\necho '{\"type\":\"error\",\"message\":\"unauthorized\"}'; echo unauthorized >&2; exit 1\n",
			wantCode: wire.RemoteAgentErrorProcessFailed,
			agent:    "qwen-code",
		},
		{
			name: "timeout", script: "#!/bin/sh\nsleep 3\n",
			maxRuntime: 1, wantCode: wire.RemoteAgentErrorTimeout,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			fake := filepath.Join(ws, "fake-opencode.sh")
			// A stand-in that exits with its prompt unread can close the pipe under the
			// writer, which is a failure of its own; each reads the input first.
			script := strings.Replace(tt.script, "\n", "\ncat >/dev/null\n", 1)
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			link := newRemoteTestLink(&Config{
				Workspace: ws, MachineID: "m-target",
				AgentBins: map[string]AgentSpec{cmp.Or(tt.agent, "opencode"): {Bin: fake}},
			})
			resp := link.runRemoteAgent(wire.RemoteAgentRequest{
				ReqID: "r-stable-code", Agent: cmp.Or(tt.agent, "opencode"), Prompt: "probe",
				MaxRuntimeSeconds: tt.maxRuntime,
			})
			if resp.Status != wire.RemoteStatusError || resp.ErrorCode != tt.wantCode {
				t.Fatalf("stable failure code: got=%+v want=%q", resp, tt.wantCode)
			}
		})
	}
	for _, tc := range []struct {
		name, cases, schema string
		profile             string
		launches            int
		wantCode, wantArg   string
		mode                wire.PermissionMode
	}{
		{name: "optional", cases: `*" --model "*) reject --model;;`, launches: 2},
		{name: "retry of a write run", cases: `*" --model "*) reject --model;;`, launches: 2, profile: wire.ToolProfileBot, mode: "automationWrite"},
		{name: "second refusal", cases: `*" --model "*) reject --model;; *" --effort "*) reject --effort;;`, launches: 2, wantCode: launchFlagRefused, wantArg: "--effort"},
		{name: "required", cases: `*" --json-schema "*) reject --json-schema;;`, schema: `{"type":"object"}`, launches: 1, wantCode: launchFlagRefused, wantArg: "--json-schema"},
		{name: "required for worker", cases: `*" --mcp-config "*) reject --mcp-config;;`, profile: wire.ToolProfileWorker, launches: 1, wantCode: launchFlagRefused, wantArg: "--mcp-config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KITE_DAEMON_FLAG_REFUSAL_RETRY", "1")
			ws := t.TempDir()
			fake, log := filepath.Join(ws, "claude"), filepath.Join(ws, "launches")
			envLog := filepath.Join(ws, "launch-env")
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo '2.1.335'; exit 0; fi
echo launch >> %q
echo "${DEERLIGHT_CONTEXT_TOKEN:+call}" >> %q
reject() { printf "error: unknown option '%%s'\n" "$1" >&2; exit 1; }
case " $* " in %s esac
echo '{"type":"result","result":"ok"}'
`, log, envLog, tc.cases)
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			link := newRemoteTestLink(&Config{Workspace: ws, AgentBins: map[string]AgentSpec{"claude-code": {Bin: fake}}})
			if tc.profile != "" {
				link.sup = NewProcSupervisor(t.Context(), link.cfg, func(wire.Frame) {}, nil, link.log)
				link.sup.SetMCPEndpoint(filepath.Join(ws, "mcp.sock"), fake)
				link.sup.SetMCPIdentities(newMCPIdentityRegistry())
			}
			response := link.runRemoteAgent(wire.RemoteAgentRequest{
				ReqID: "refusal-gate", Agent: "claude", Prompt: "probe", Model: "sonnet", Effort: "low",
				OutputSchema: tc.schema, ToolProfile: tc.profile, PermissionMode: tc.mode,
				EphemeralEnv: map[string]string{"DEERLIGHT_CONTEXT_TOKEN": "fake-call"},
			})
			contents, err := os.ReadFile(log)
			if err != nil || strings.Count(string(contents), "launch\n") != tc.launches || response.ErrorCode != tc.wantCode {
				t.Fatalf("launches=%q err=%v response=%+v, want %d launches and code %q", contents, err, response, tc.launches, tc.wantCode)
			}
			// 被拒后重起的那次也用这次调用拼的环境，不回落成本机程序的整份环境；能运行命令的运行同样拿不到连接令牌。只记变量在不在。
			if launched, err := os.ReadFile(envLog); err != nil || string(launched) != strings.Repeat("call\n", tc.launches) {
				t.Fatalf("variables per launch = %q, %v", launched, err)
			}
			if tc.wantArg != "" && (response.Detail == nil || response.Detail.Arg != tc.wantArg) {
				t.Fatalf("refusal argument: got %+v, want %q", response.Detail, tc.wantArg)
			}
			if len(response.UnappliedDetails) == 0 || response.UnappliedDetails[0].Reason != "unknown_option" {
				t.Fatalf("refusal did not preserve its reason: %+v", response)
			}
			if tc.name == "second refusal" {
				row, _ := rowFor("claude-code")
				flags := newLaunchFlags(t.Context(), row, fake, nil, ws, "2.1.335", false, "")
				for _, gate := range flags.gates {
					if (gate.arg == "--model" || gate.arg == "--effort") && flags.blockReason(gate) != "unknown_option" {
						t.Fatalf("missing cached refusal for %s", gate.arg)
					}
				}
			}
		})
	}
}

// 接入令牌无论从哪里给进来，启动探测和启动后各条起进程的路径都看不到它。只记变量在不在。
func TestStartupTokenStaysOutOfChildren(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("HOME", ws)
	for key, dir := range map[string]string{"TMPDIR": "scratch", "XDG_CACHE_HOME": "cache", "XDG_CONFIG_HOME": "config"} {
		t.Setenv(key, filepath.Join(ws, dir))
		if err := os.MkdirAll(filepath.Join(ws, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(ws, "daemon.env")
	t.Setenv("KITE_DAEMON_CONF_FILE", conf)
	t.Setenv("KITE_DAEMON_RELAY_URL", "ws://127.0.0.1:9/isolated")
	t.Setenv("KITE_DAEMON_MANAGED", "")
	// 假登录 shell：启动时的环境探测会起它。
	shell, probed := filepath.Join(ws, "shell"), filepath.Join(ws, "shell.env")
	if err := os.WriteFile(shell, fmt.Appendf(nil, "#!/bin/sh\necho \"x${KITE_DAEMON_TOKEN:+daemon}\" >> %q\n", probed), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	t.Setenv("PATH", os.Getenv("PATH")) // 启动会增补 PATH，跑完复原
	previous := ensureCredentialsAttempt
	t.Cleanup(func() { ensureCredentialsAttempt = previous })
	loaded := ""
	ensureCredentialsAttempt = func(_ context.Context, cfg *Config, _ *zap.Logger) error {
		loaded = cfg.Token
		return errMachineRemovedLocal // 取到凭据这一步就够了，不去连 relay
	}
	// 两种给法：服务配置给进程环境（优先于文件），或只写在 daemon.env 里。
	for _, source := range []struct{ env, file string }{{"fake-daemon", "fake-file"}, {"", "fake-daemon"}} {
		t.Setenv("KITE_DAEMON_TOKEN", source.env) // 登记复原
		if source.env == "" {
			if err := os.Unsetenv("KITE_DAEMON_TOKEN"); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.WriteFile(conf, []byte("KITE_DAEMON_TOKEN="+source.file+"\n"), 0o600), os.RemoveAll(probed)); err != nil {
			t.Fatal(err)
		}
		loaded = ""
		if code := runDaemon(t.Context(), zap.NewNop(), ensureCredentialsWithRetry); code != 0 || loaded != "fake-daemon" {
			t.Fatalf("startup exit=%d token loaded=%t", code, loaded == "fake-daemon")
		}
		if got, err := os.ReadFile(probed); len(got) == 0 || strings.Trim(string(got), "x\n") != "" {
			t.Fatalf("startup probe shell: token variable = %q, %v", got, err)
		}
	}
	t.Setenv("SHELL", "/bin/sh")

	fake := func(name string) (AgentSpec, string) {
		t.Helper()
		bin, seen := filepath.Join(ws, name), filepath.Join(ws, name+".env")
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.335'; exit 0; fi\n"+
			"echo \"x${KITE_DAEMON_TOKEN:+daemon}\" > %q\necho '{\"type\":\"result\",\"result\":\"ok\"}'\n", seen)
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return AgentSpec{Bin: bin}, seen
	}
	check := func(entry, seen string) {
		t.Helper()
		var got []byte
		for deadline := time.Now().Add(5 * time.Second); len(got) == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			got, _ = os.ReadFile(seen)
		}
		if string(got) != "x\n" {
			t.Errorf("%s: token variable = %q", entry, got)
		}
	}
	link := func(spec AgentSpec) *RelayLink {
		l := newRemoteTestLink(&Config{Workspace: ws, AllowShell: true, AgentBins: map[string]AgentSpec{"claude-code": spec}})
		l.sup = NewProcSupervisor(t.Context(), l.cfg, func(wire.Frame) {}, nil, l.log)
		return l
	}

	spec, seen := fake("interactive")
	if err := link(spec).sup.spawnPTYSession("s-env-pty", spec, sessionMeta{vendor: "claude-code", agent: "claude", workspace: ws}, false, "", 100, 30); err != nil {
		t.Fatal(err)
	}
	check("interactive", seen)

	spec, seen = fake("acp")
	// 假程序不讲协议，起会话必然失败；进程已经起过，环境记下了。
	_ = link(spec).sup.spawnACPSession("s-env-acp", spec, sessionMeta{agent: "agy", vendor: "antigravity", workspace: ws, transport: wire.SessionTransportACP}, false, false)
	check("acp", seen)

	spec, seen = fake("plugin")
	daemonPluginHost{link(spec)}.RunHeadless(t.Context(), daemonext.HeadlessCall{Vendor: "claude-code", Prompt: "hi", Dir: ws, Timeout: 5 * time.Second})
	check("plugin", seen)

	spec, seen = fake("delegated")
	link(spec).runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-env-agent", Agent: "claude", Prompt: "hi"})
	check("delegated", seen)

	command := link(spec).runRemoteExec(wire.RemoteExecRequest{ReqID: "r-env-exec", Command: `echo "x${KITE_DAEMON_TOKEN:+daemon}"`})
	if command.Stdout != "x\n" {
		t.Errorf("remote command: token variable = %q (%s)", command.Stdout, command.Error)
	}
}

// TestShellExecArgv：登录 shell -c argv 选择（Unix 用 -c）。
func TestShellExecArgv(t *testing.T) {
	if got := shellExecArgv("/bin/bash", "echo x"); len(got) != 2 || got[0] != "-c" || got[1] != "echo x" {
		t.Fatalf("unix argv=%v", got)
	}
	if got := shellExecArgv(`C:\Windows\System32\cmd.exe`, "dir"); got[0] != "/c" {
		t.Fatalf("cmd.exe argv=%v", got)
	}
	if got := shellExecArgv("powershell.exe", "ls"); got[0] != "-NoProfile" {
		t.Fatalf("powershell argv=%v", got)
	}
}

// copilot free 档自动挑模型时，答复前多一段模型说明：取结果要剥掉它，答复本身一字不动；
// 没有这段说明（指定了模型 / 付费档）时原样返回。夹具是 1.0.106 free 档的原样输出。
func TestExtractAgentResultCopilotDropsModelBanner(t *testing.T) {
	const banner = " ● Copilot Fusion selected MAI-Code-1.1-Flash because it was the best choice out of the models\n   available in your plan.\n\n"
	plan := `{"objective":"给玩具项目加单元测试","tasks":[{"title":"写用例"}]}`
	if got := extractAgentResult("copilot", banner+plan+"\n\n"); got != plan {
		t.Fatalf("应只剩答复本身，got %q", got)
	}
	if got := extractAgentResult("copilot", plan+"\n"); got != plan {
		t.Fatalf("没有说明时原样返回，got %q", got)
	}
	answer := "第一段\n\n● Copilot Fusion selected 这一行在正文里，不能剥"
	if got := extractAgentResult("copilot", answer); got != answer {
		t.Fatalf("正文中间的同样文字不能动，got %q", got)
	}
}

// Grok 的自动走一次性调用：参数、只读两层、取正文、花费和失败归类。
// 事件与错误文字的形态取自 Grok 1.0.116 的真实输出。
func TestRemoteAgentGrokAutomation(t *testing.T) {
	assistant := func(blocks string) string {
		return `{"type":"assistant","message":{"role":"assistant","content":[` + blocks + `]}}`
	}
	const (
		preamble = `{"type":"text","text":"正在检索最近两天的全球航天要闻。"}`
		search   = `{"type":"server_tool_use","id":"ws_1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"ws_1","content":[]}`
		openPage = `{"type":"tool_use","id":"call_1","name":"list_dir","input":{}}`
		toolDone = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"","is_error":false}]}}`
		thinking = `{"type":"thinking","thinking":"整理","signature":""}`
		answer   = `{"type":"text","text":"1. 航天新闻 https://www.nasa.gov/news-release/example/"}`
	)
	success := func(cost string) []string {
		return []string{
			`{"type":"system","subtype":"init","permissionMode":"dontAsk","tools":["read_file","list_dir","grep","web_search"]}`,
			assistant(preamble + "," + search + `,{"type":"text","text":"再核对一下链接。"},` + openPage),
			toolDone,
			assistant(thinking + "," + answer),
			`{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","total_cost_usd":` + cost +
				`,"result":"正在检索最近两天的全球航天要闻。再核对一下链接。1. 航天新闻 https://www.nasa.gov/news-release/example/"}`,
		}
	}
	failed := func(message string) []string {
		return []string{`{"type":"result","subtype":"error_during_execution","is_error":true,"stop_reason":null,"total_cost_usd":0.0,"errors":[` + message + `]}`}
	}
	const news = "1. 航天新闻 https://www.nasa.gov/news-release/example/"
	for _, tc := range []struct {
		name     string
		lines    []string
		stderr   string
		exit     int
		wantCode string
		wantText string
		wantCost float64 // 0 = 不报花费
	}{
		{name: "answer without preamble", lines: success("0.079016"), wantText: news, wantCost: 0.079016},
		{name: "unknown cost", lines: success("0.0"), wantText: news},
		{name: "result field when there is no assistant text", lines: success("0.01")[4:], wantCost: 0.01,
			wantText: "正在检索最近两天的全球航天要闻。再核对一下链接。" + news},
		{name: "nothing after the tool call", lines: append([]string{assistant(preamble + "," + search)}, success("0.01")[4:]...),
			wantCode: wire.RemoteAgentErrorResultMissing, wantCost: 0.01},
		{name: "thinking after the answer", lines: append([]string{assistant(answer), assistant(thinking)}, success("0.01")[4:]...),
			wantText: news, wantCost: 0.01},
		{name: "cancelled with partial text", lines: []string{
			assistant(`{"type":"text","text":"前半截"}`),
			`{"type":"result","subtype":"error_during_execution","is_error":true,"stop_reason":"cancelled","total_cost_usd":0.02554,"result":null,"errors":["cancelled"]}`,
		}, wantCode: wire.RemoteAgentErrorResultMissing, wantCost: 0.02554},
		{name: "no result line", lines: []string{assistant(answer)}, wantCode: wire.RemoteAgentErrorResultMissing},
		{name: "signed out", lines: failed(`"Not signed in. To authenticate without a browser, run:\n  grok login --device-code"`),
			stderr: "Error: Not signed in. To authenticate without a browser, run:", exit: 1, wantCode: wire.RemoteAgentErrorLoginRequired},
		{name: "free allowance used up", stderr: "You've reached your free Grok Build usage limit for now", exit: 1,
			wantCode: wire.RemoteAgentErrorQuotaExhausted},
		{name: "plan rate limit", lines: failed(`"You've hit the rate limit for your plan"`), exit: 1,
			wantCode: wire.RemoteAgentErrorQuotaExhausted},
		{name: "offline", lines: failed(`"Internal error: \"reqwest error stream: error sending request for url (https://cli-chat-proxy.grok.com/v1/responses)\""`),
			exit: 1, wantCode: wire.RemoteAgentErrorUnreachable},
		{name: "unknown model", stderr: `Error: Couldn't set model 'x': "unknown model id"`, exit: 1, wantCode: wire.RemoteAgentErrorProcessFailed},
		{name: "error words inside the answer", lines: []string{assistant(`{"type":"text","text":"error sending request"}`)}, exit: 1,
			wantCode: wire.RemoteAgentErrorProcessFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
				t.Setenv(key, "fake-"+key)
			}
			ws := t.TempDir()
			// 末行不带换行：逐行回调收不到它，也得认得出。
			if err := os.WriteFile(filepath.Join(ws, "stream.jsonl"), []byte(strings.Join(tc.lines, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, "stderr.txt"), []byte(tc.stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := filepath.Join(t.TempDir(), "grok")
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'grok 1.0.116'; exit 0; fi\n"+
				"printf '%%s\\n' \"$@\" > argv.txt\necho \"$GROK_MAX_RETRIES $GROK_CLAUDE_HOOKS_ENABLED $GROK_CURSOR_HOOKS_ENABLED\" > env.txt\n"+
				"echo \"${GH_TOKEN:+gh}${GITHUB_TOKEN:+github}\" > tokens.txt\n"+
				"cat stream.jsonl\ncat stderr.txt >&2\nexit %d\n", tc.exit)
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			link := newRemoteTestLink(&Config{Workspace: ws, MachineID: "m-target", AgentBins: map[string]AgentSpec{"grok": {Bin: fake,
				ExtraArgs: []string{"--permission-mode", "bypassPermissions", "--tools", "write", "--output-format", "plain"}}}})
			resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-grok", Agent: "grok", Prompt: "收集新闻",
				PermissionMode: headlessPermissionAutomation, ToolProfile: wire.ToolProfileBot, Model: "grok-4.6", Effort: "low"})
			wantStatus := wire.RemoteStatusOK
			if tc.wantCode != "" {
				wantStatus = wire.RemoteStatusError
			}
			if resp.Status != wantStatus || resp.ErrorCode != tc.wantCode || resp.Result != tc.wantText || len(resp.UnappliedOptions) != 0 {
				t.Fatalf("response = %+v", resp)
			}
			if tc.wantCost == 0 && resp.CostUSD != nil || tc.wantCost != 0 && (resp.CostUSD == nil || *resp.CostUSD != tc.wantCost) {
				t.Fatalf("cost = %v, want %v", resp.CostUSD, tc.wantCost)
			}
			argv, err := os.ReadFile(filepath.Join(ws, "argv.txt"))
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"--reasoning-effort", "low", "-m", "grok-4.6", "--permission-mode", "dontAsk",
				"--tools", "web_search,read_file,grep,list_dir", "--disallowed-tools", "search_tool,use_tool",
				"--no-subagents", "--no-memory", "-p", "收集新闻", "--output-format", "streaming-messages-json"}
			if got := strings.Split(strings.TrimSuffix(string(argv), "\n"), "\n"); !slices.Equal(got, want) {
				t.Fatalf("argv = %#v", got)
			}
			env, err := os.ReadFile(filepath.Join(ws, "env.txt"))
			if err != nil || string(env) != "3 0 0\n" {
				t.Fatalf("env = %q, %v", env, err)
			}
			// 只记有没有，失败时也不把环境打出来。
			tokens, err := os.ReadFile(filepath.Join(ws, "tokens.txt"))
			if err != nil || string(tokens) != "\n" {
				t.Fatalf("tokens reached the agent: %q, %v", tokens, err)
			}
		})
	}

	// 能改文件的运行要停得下来，从收帧入口走：取消先到、紧跟着取消、连接断开。
	for _, name := range []string{"cancel before request", "cancel right after request", "disconnect", "from another machine"} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			fake := filepath.Join(t.TempDir(), "grok")
			script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'grok 1.0.116'; exit 0; fi\n: > started\nsleep 2\n: > survived\n"
			agent, bin := "grok", "grok"
			if name == "from another machine" {
				agent, bin, script = "claude", "claude-code", "#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.335'; exit 0; fi\necho \"$*\" > argv\necho '{\"type\":\"result\",\"result\":\"ok\"}'\n"
			}
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			outbound, inbound, drop := make(chan wire.Frame, 4), make(chan wire.Frame, 64), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				go func() {
					for {
						var frame wire.Frame
						if conn.ReadJSON(&frame) != nil {
							return
						}
						if frame.Type == wire.TypeRemoteAgentResponse {
							inbound <- frame
						}
					}
				}()
				for {
					select {
					case frame := <-outbound:
						if conn.WriteJSON(frame) != nil {
							return
						}
					case <-drop:
						return
					case <-ctx.Done():
						return
					}
				}
			}))
			defer server.Close()
			link := NewRelayLink(ctx, &Config{MachineID: "m-target", RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"), Workspace: ws,
				Heartbeat: 50 * time.Millisecond, AgentBins: map[string]AgentSpec{bin: {Bin: fake}}}, zap.NewNop())
			done := make(chan error, 1)
			go func() { done <- link.ConnectOnce(ctx) }()
			defer func() { cancel(); <-done }()
			send := func(kind wire.Type, payload any) {
				t.Helper()
				frame, err := wire.NewFrame(kind, payload)
				if err != nil {
					t.Fatal(err)
				}
				outbound <- frame
			}
			// 真实服务端先回握手、协商工作区限制，之后的请求都带着策略。
			policy := &wire.WorkspacePolicy{}
			send(wire.TypeHelloAck, wire.HelloAck{OK: true, Caps: []string{wire.CapWorkspaceJailV1}, WorkspacePolicy: policy})
			request := wire.RemoteAgentRequest{ReqID: "r-write", Agent: agent, Prompt: "清理", TargetMachineID: "m-target", WorkspacePolicy: policy,
				PermissionMode: "automationWrite", ToolProfile: wire.ToolProfileBot}
			stop := wire.RemoteAgentCancel{ReqID: "r-write"}
			if name == "cancel before request" {
				send(wire.TypeRemoteAgentCancel, stop)
			}
			if name == "from another machine" {
				request.OriginMachineID = "m-other" // 旧服务端原样转来的权限档与工具档不认
			}
			send(wire.TypeRemoteAgentRequest, request)
			switch name {
			case "cancel right after request":
				send(wire.TypeRemoteAgentCancel, stop)
			case "disconnect":
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(filepath.Join(ws, "started")); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the agent never started")
					}
				}
				close(drop)
			}
			if name != "disconnect" {
				select {
				case frame := <-inbound:
					var response wire.RemoteAgentResponse
					want := wire.RemoteStatusError
					if name == "from another machine" {
						want = wire.RemoteStatusOK
					}
					if err := frame.Decode(&response); err != nil || response.Status != want {
						t.Fatalf("response = %+v, %v", response, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("no response")
				}
			}
			if name == "from another machine" {
				argv, err := os.ReadFile(filepath.Join(ws, "argv"))
				if err != nil || !strings.Contains(string(argv), "--permission-mode auto") || strings.Contains(string(argv), "--dangerously-skip-permissions") {
					t.Fatalf("a request from another machine ran with %q, %v", argv, err)
				}
				return
			}
			time.Sleep(3 * time.Second) // 假进程 2 秒后落标记：没被收掉就会出现
			if _, err := os.Stat(filepath.Join(ws, "survived")); !os.IsNotExist(err) {
				t.Fatalf("the agent kept running: %v", err)
			}
			if _, err := os.Stat(filepath.Join(ws, "started")); name == "cancel before request" && !os.IsNotExist(err) {
				t.Fatalf("a cancelled request still started: %v", err)
			}
		})
	}
}

// 一次性调用自动重试时沿用首次启动拼好的环境：注入的密钥与网关地址每次都一样，电脑端登录令牌仍不在里面。
func TestRemoteAgentRetriesKeepInjectedEnv(t *testing.T) {
	t.Setenv("KITE_DAEMON_FLAG_REFUSAL_RETRY", "1")
	for _, key := range []string{"KITE_DEEPSEEK_API_KEY", "DEEPSEEK_API_KEY", "DEEPSEEK_BASE_URL"} {
		t.Setenv(key, "")
	}
	// 真实 daemon 启动时会把登录令牌从进程环境取走（见 runDaemon）。
	t.Setenv("KITE_DAEMON_TOKEN", "fake-daemon-login-token")
	if err := os.Unsetenv("KITE_DAEMON_TOKEN"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(dshAgentsDirEnv, t.TempDir())
	// 借 deepseek-harness 的平台通道注入假密钥与假网关地址，并借用 claude-code 的参数门与静默窗口触发重试。
	original := agentRows["deepseek-harness"]
	claude := agentRows["claude-code"]
	row := original
	row.self = nil
	row.flagGates = claude.flagGates
	spec := *claude.headless
	spec.stall = time.Minute
	row.headless = &spec
	agentRows["deepseek-harness"] = row
	t.Cleanup(func() { agentRows["deepseek-harness"] = original })

	const gatewayKey = "gateway-injected-fixture-key"
	pool := secretmem.NewUnlocked(4096)
	password, err := pool.Alloc(len(gatewayKey))
	if err != nil {
		t.Fatal(err)
	}
	copy(password.Bytes(), gatewayKey)
	ticket, err := pool.Alloc(8)
	if err != nil {
		t.Fatal(err)
	}
	copy(ticket.Bytes(), "ticket-f")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		password.Free()
		ticket.Free()
		_ = listener.Close()
		_ = pool.Close()
	})
	keys := &runtimeKeys{containerMode: true}
	keys.gateway.Store(&platformGateway{password: password, ticket: ticket, expiresAt: time.Now().Add(time.Minute).UnixMilli(), listener: listener, now: time.Now})
	expectedEnv := fmt.Sprintf("key=%s|base=http://%s|token=\n", gatewayKey, listener.Addr().String())

	for _, tc := range []struct {
		name   string
		script func(log, count string) string
		req    wire.RemoteAgentRequest
	}{
		{
			name: "flag refusal",
			script: func(log, _ string) string {
				return fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo '2.1.335'; exit 0; fi
printf 'key=%%s|base=%%s|token=%%s\n' "${DEEPSEEK_API_KEY:-}" "${DEEPSEEK_BASE_URL:-}" "${KITE_DAEMON_TOKEN+x}" >> %q
case " $* " in *" --model "*) printf "error: unknown option '--model'\n" >&2; exit 1;; esac
echo '{"type":"result","result":"ok"}'
`, log)
			},
			req: wire.RemoteAgentRequest{ReqID: "retry-env-flag", Agent: "deepseek", Prompt: "probe", Model: "sonnet", Effort: "low"},
		},
		{
			name: "structured stall",
			script: func(log, count string) string {
				return fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo '2.1.335'; exit 0; fi
printf 'key=%%s|base=%%s|token=%%s\n' "${DEEPSEEK_API_KEY:-}" "${DEEPSEEK_BASE_URL:-}" "${KITE_DAEMON_TOKEN+x}" >> %q
echo x >> %q
if [ $(wc -l < %q) -eq 1 ]; then
  echo '{"type":"thread.started"}'
  echo '{"type":"turn.started"}'
  sleep 10
fi
echo '{"type":"result","result":"ok"}'
`, log, count, count)
			},
			req: wire.RemoteAgentRequest{ReqID: "retry-env-stall", Agent: "deepseek", Prompt: "plan",
				OutputSchema: `{"type":"object","required":["a"],"properties":{"a":{"type":"string"}}}`, MaxRuntimeSeconds: 60},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			fake := filepath.Join(ws, "deepseek")
			log := filepath.Join(ws, "env.log")
			count := filepath.Join(ws, "count")
			if err := os.WriteFile(fake, []byte(tc.script(log, count)), 0o755); err != nil {
				t.Fatal(err)
			}
			link := newRemoteTestLink(&Config{Workspace: ws, MachineID: "m-target", AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: fake}}})
			link.runtimeKeys = keys
			link.headlessStallWindowForTest = stallWindow
			req := tc.req
			req.ReqID += "-" + strings.ReplaceAll(t.Name(), "/", "-")
			resp := link.runRemoteAgent(req)
			if resp.Status != wire.RemoteStatusOK || resp.Error != "" {
				t.Fatalf("request failed: %+v", resp)
			}
			got, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if want := strings.Repeat(expectedEnv, 2); string(got) != want {
				t.Fatalf("retry environment = %q, want %q", got, want)
			}
		})
	}
	t.Run("saved key retry", func(t *testing.T) {
		rig := newRuntimeRig(t)
		version := answerRuntimeKeys(t, rig)
		ws := t.TempDir()
		fake := filepath.Join(ws, "deepseek")
		log := filepath.Join(ws, "env.log")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo '2.1.335'; exit 0; fi
printf 'key=%%s|base=%%s|token=%%s\n' "${DEEPSEEK_API_KEY:-}" "${DEEPSEEK_BASE_URL:-}" "${KITE_DAEMON_TOKEN+x}" >> %q
case " $* " in *" --model "*) printf "error: unknown option '--model'\n" >&2; exit 1;; esac
echo '{"type":"result","result":"ok"}'
`, log)
		if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		link := newRemoteTestLink(&Config{Workspace: ws, MachineID: "m-target", AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: fake}}})
		link.runtimeKeys = rig.s
		resp := link.runRemoteAgent(wire.RemoteAgentRequest{
			ReqID: "retry-env-saved-key", Agent: "deepseek", Prompt: "probe", Model: "sonnet", Effort: "low",
			KeySource: wire.AgentKeySourceSaved, KeyVersion: version,
		})
		if resp.Status != wire.RemoteStatusOK || resp.Error != "" {
			t.Fatalf("request failed: %+v", resp)
		}
		got, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if want := strings.Repeat(fmt.Sprintf("key=%s|base=|token=\n", runtimeSentinel), 2); string(got) != want {
			t.Fatalf("retry environment = %q, want %q", got, want)
		}
	})
}
