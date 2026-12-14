package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 夹具脚本共 10 步；第 10 步（unknown）由脚本里的 err 产生，所以前 9 次正常参数；
// 为了同时覆盖「本地拒绝」(port 0)，提示词让第 10 次用 port 0——那一次根本走不到委托，脚本指针不前进。
func TestRealCLIAskToShowStructuredContent(t *testing.T) {
	requireRealCLI(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := askFixtureScript()
	// 共 11 次调用：脚本前 9 步，第 10 次是 port 0（本地拒绝，走不到委托、脚本指针不前进），第 11 次是脚本最后一步（unknown）。
	zeroAt := len(script)
	type wantCall struct {
		line, outcome string
		isError       bool
	}
	mk := func(outcome string, legacy bool) wantCall {
		return wantCall{line: fmt.Sprintf("outcome=%s legacy=%t", outcome, legacy), outcome: outcome, isError: outcome == "rejected" || outcome == "unknown"}
	}
	var want []wantCall
	for i, step := range script {
		if i == len(script)-1 {
			want = append(want, mk("rejected", false))
		}
		want = append(want, mk(step.outcome, step.legacy))
	}
	evidence := os.Getenv("KITE_REAL_CLI_EVIDENCE_DIR")
	for _, target := range []struct{ vendor, bin string }{{"claude-code", "claude"}, {"codex", "codex"}} {
		target := target
		t.Run(target.vendor, func(t *testing.T) {
			bin, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			prompt := askFixturePrompt(len(want), zeroAt)
			var cmd *exec.Cmd
			switch target.vendor {
			case "claude-code":
				cfg := map[string]any{"mcpServers": map[string]any{"askfix": map[string]any{
					"command": self, "args": []string{"-test.run=^TestAskToShowFixtureStdio$"}, "env": map[string]string{askFixtureEnv: "1"},
				}}}
				raw, _ := json.Marshal(cfg)
				path := filepath.Join(dir, "mcp.json")
				_ = os.WriteFile(path, raw, 0o600)
				cmd = exec.CommandContext(ctx, bin, "-p", "--strict-mcp-config", "--mcp-config", path,
					"--allowedTools", "mcp__askfix__kite_ask_to_show", "--permission-mode", "default",
					"--output-format", "stream-json", "--verbose", prompt)
			case "codex":
				cmdLit, _ := tomlLiteralString(self)
				argsLit, _ := tomlLiteralArray([]string{"-test.run=^TestAskToShowFixtureStdio$"})
				cmd = exec.CommandContext(ctx, bin,
					"-c", "mcp_servers.askfix.command="+cmdLit,
					"-c", "mcp_servers.askfix.args="+argsLit,
					"-c", "mcp_servers.askfix.env={"+askFixtureEnv+"='1'}",
					"-c", "mcp_servers.askfix.default_tools_approval_mode='approve'",
					"exec", "--skip-git-repo-check", "--sandbox", "read-only", "--json", prompt)
			}
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), askFixtureEnv+"=1")
			result := runRealCLIWatched(t, ctx, cmd, 8*time.Minute, true)
			out := []byte(result.stdout + result.stderr)
			runErr := result.startErr
			if runErr == nil && result.exitCode != 0 {
				runErr = fmt.Errorf("exit code %d", result.exitCode)
			}
			if evidence != "" {
				_ = os.MkdirAll(evidence, 0o755)
				_ = os.WriteFile(filepath.Join(evidence, target.vendor+".log"), out, 0o600)
			}
			text := string(out)
			if runErr != nil {
				t.Logf("%s 退出：%v", target.vendor, runErr)
			}
			// 客户端有没有因 outputSchema / structuredContent 拒收或报校验错。
			for _, bad := range []string{"outputSchema", "structuredContent does not", "schema validation", "does not match", "Output validation"} {
				if strings.Contains(text, bad) && !strings.Contains(text, "mcp__askfix__kite_ask_to_show") {
					t.Errorf("%s 输出里出现 %q：\n%s", target.vendor, bad, text)
				}
			}
			lines := parseCallLines(text)
			if len(lines) < len(want) {
				t.Fatalf("%s 只回报了 %d/%d 次调用：%v\n%s", target.vendor, len(lines), len(want), lines, text)
			}
			for i, w := range want {
				if w.isError {
					// 出错结果（rejected / unknown 带 isError）：模型怎么复述不固定（报 ERROR 或直接给出 outcome 都算）；
					// 是否被客户端当错误处理取决于客户端——Claude Code 只给文本块（里面有同值 JSON），Codex 给错误文本。
					if !strings.Contains(lines[i], " ERROR ") && !strings.Contains(lines[i], w.line) {
						t.Errorf("%s 第 %d 次：期望被报为错误或复述出 %q，实际 %q", target.vendor, i+1, w.line, lines[i])
					}
					continue
				}
				if !strings.Contains(lines[i], w.line) {
					t.Errorf("%s 第 %d 次：期望含 %q，实际 %q", target.vendor, i+1, w.line, lines[i])
				}
			}
			// 事实依据：客户端事件流里收到的 structuredContent 里的 outcome（不依赖模型复述）。
			// Claude Code 对 isError 结果不再回显 structuredContent，所以只比成功结果；Codex 两者都回显。
			var wantOK, wantAll []string
			for _, w := range want {
				wantAll = append(wantAll, w.outcome)
				if !w.isError {
					wantOK = append(wantOK, w.outcome)
				}
			}
			got := structuredOutcomes(text)
			if fmt.Sprint(got) != fmt.Sprint(wantOK) && fmt.Sprint(got) != fmt.Sprint(wantAll) {
				t.Errorf("%s 事件流里的 structuredContent.outcome 应为 %v（或含错误结果的 %v），实际 %v", target.vendor, wantOK, wantAll, got)
			}
		})
	}
}

const askFixtureEnv = "KITE_ASK_FIXTURE"

// askFixtureDelegate 按脚本逐次回话。
type askFixtureDelegate struct {
	*mockDelegate
	mu   sync.Mutex
	next int
}

func (d *askFixtureDelegate) AskToShowDebugPage(_ context.Context, _ string, _ wire.DebugTunnelRequest) (wire.DebugTunnelRequestResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	script := askFixtureScript()
	if d.next >= len(script) {
		return wire.DebugTunnelRequestResult{}, errors.New("fixture script exhausted")
	}
	step := script[d.next]
	d.next++
	return step.res, step.err
}

func askFixtureScript() []askScriptStep {
	exp := time.Date(2026, 10, 13, 7, 0, 0, 0, time.UTC)
	shown := time.Date(2026, 10, 12, 7, 0, 1, 0, time.UTC)
	return []askScriptStep{
		{res: wire.DebugTunnelRequestResult{Status: "delivered", Outcome: "created", DecisionID: "vw_c1", Revision: 1, DecisionExpiresAt: &exp, Delivery: "delivered", ShownAt: &shown, WebClients: 1}, outcome: "created"},
		{res: wire.DebugTunnelRequestResult{Status: "stored", Outcome: "created", DecisionID: "vw_c2", Revision: 1, DecisionExpiresAt: &exp, Delivery: "stored"}, outcome: "created"},
		{res: wire.DebugTunnelRequestResult{Status: "merged", MergedInto: "ask", Outcome: "merged_request", DecisionID: "vw_c3", Revision: 2, DecisionExpiresAt: &exp}, outcome: "merged_request"},
		{res: wire.DebugTunnelRequestResult{Status: "stored", Duplicate: true, Outcome: "duplicate", DecisionID: "vw_c4", Revision: 3, DecisionExpiresAt: &exp}, outcome: "duplicate"},
		{res: wire.DebugTunnelRequestResult{Status: "merged", MergedInto: "tunnel", Outcome: "merged_page", ExpiresAt: &exp, Renewed: true}, outcome: "merged_page"},
		{res: wire.DebugTunnelRequestResult{Status: "rejected", Outcome: "rejected", Code: "retry_later"}, outcome: "rejected"},
		{res: wire.DebugTunnelRequestResult{Status: "delivered", NotificationID: "ntf_c7"}, outcome: "created", legacy: true},
		{res: wire.DebugTunnelRequestResult{Status: "merged", MergedInto: "ask", NotificationID: "ntf_c8"}, outcome: "merged_request", legacy: true},
		{res: wire.DebugTunnelRequestResult{Status: "rejected", Code: "path_invalid"}, outcome: "rejected", legacy: true},
		{err: context.DeadlineExceeded, outcome: "unknown"},
	}
}

type askScriptStep struct {
	res wire.DebugTunnelRequestResult
	err error
	// 期望客户端报出来的 outcome（本地拒绝 / unknown 也有）。
	outcome string
	legacy  bool
}

// structuredOutcomes 按出现顺序抽出事件流里每个 structuredContent / structured_content 对象的 outcome。
func structuredOutcomes(text string) []string {
	var out []string
	for _, key := range []string{`"structuredContent":{`, `"structured_content":{`} {
		rest := text
		var found []string
		for {
			i := strings.Index(rest, key)
			if i < 0 {
				break
			}
			rest = rest[i+len(key)-1:]
			dec := json.NewDecoder(strings.NewReader(rest))
			var obj map[string]any
			if err := dec.Decode(&obj); err != nil {
				break
			}
			if o, ok := obj["outcome"].(string); ok {
				found = append(found, o)
			}
			rest = rest[dec.InputOffset():]
		}
		if len(found) > len(out) {
			out = found
		}
	}
	return out
}

// parseCallLines 从两种输出（stream-json / codex --json 的事件流）里按调用序号抽出 "CALL n ..." 行；
// 同一序号出现多行（例如先报 outcome、又补一行 ERROR）时取第一行。
func parseCallLines(text string) []string {
	byN := map[int]string{}
	maxN := 0
	for _, chunk := range strings.Split(strings.ReplaceAll(text, `\n`, "\n"), "\n") {
		for _, seg := range strings.Split(chunk, `"`) {
			seg = strings.TrimSpace(seg)
			var n int
			if _, err := fmt.Sscanf(seg, "CALL %d ", &n); err != nil || n <= 0 {
				continue
			}
			if _, dup := byN[n]; !dup {
				byN[n] = seg
				if n > maxN {
					maxN = n
				}
			}
		}
	}
	out := make([]string, maxN)
	for n := 1; n <= maxN; n++ {
		out[n-1] = byN[n]
	}
	return out
}

func askFixturePrompt(total, zeroAt int) string {
	return fmt.Sprintf(`你手上有 MCP 服务 askfix 的工具 kite_ask_to_show。请严格按顺序调用它 %[1]d 次：第 %[2]d 次的参数是 {"port":0}（这是故意的），其余每次的参数都是 {"port":5173}。
每次调用之后，记下你收到的结果里的这三项：序号、outcome 字段、legacy 字段，格式固定为
CALL <序号> outcome=<值> legacy=<true|false>
如果某次调用被工具或客户端报错、拒收，记成一行 CALL <序号> ERROR <原因>。
全部调完后，在最终回复里按序号逐行列出全部 %[1]d 行 CALL（一行都不能省），最后单独输出一行 DONE。不要输出别的内容，不要解释。`, total, zeroAt)
}
