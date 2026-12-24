package daemon

import (
	"encoding/json"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 一次性调用只给「自动」用：只登记 automation 与 automationWrite 两档，委派等其它入口照旧拒绝。
// 只读靠两层：只给读和搜索工具，加上 dontAsk（没预先批准的一律不执行）。两层都不能少：
// --tools 里的名字全认不得时 Grok 会变成不限制工具，而本机全局设置可能是一律放行。
// 不给 web_fetch：它不在 dontAsk 的免批准清单里，一调用整轮作废。
// 参数在 Grok 1.0.116 上真机核过；Grok 升级后跑 TestRealCLIGrokAutomationStaysReadOnly 重核。
func grokHeadlessSpec() *headlessSpec {
	return &headlessSpec{
		oneShot:        &headlessOneShot{args: []string{"-p"}, outputArgs: []string{"--output-format", "json"}},
		stream:         headlessStreamGrok,
		reportsCostUSD: true,
		// 用户给交互会话配的参数会盖掉只读参数；没有命令行工具，凭据只会被读走。
		sealedAutomation: true,
		permissions: map[string]headlessPermissionForm{
			headlessPermissionAutomation: {
				args: []string{"--permission-mode", "dontAsk", "--tools", "web_search,read_file,grep,list_dir",
					"--disallowed-tools", "search_tool,use_tool", "--no-subagents", "--no-memory"},
				// 断网默认重试 15 次；无人值守时不执行用户给别家配的钩子。
				env: []string{"GROK_MAX_RETRIES=3", "GROK_CLAUDE_HOOKS_ENABLED=0", "GROK_CURSOR_HOOKS_ENABLED=0"},
			},
			// Linux 实测（1.0.116）：建、改、删全程不询问。
			headlessPermissionAutomationWrite: {
				args: []string{"--permission-mode", "bypassPermissions"},
				env:  []string{"GROK_MAX_RETRIES=3", "GROK_CLAUDE_HOOKS_ENABLED=0", "GROK_CURSOR_HOOKS_ENABLED=0"},
			},
		},
		modelForm:  headlessOptionForm{flag: "-m"},
		effortForm: headlessOptionForm{flag: "--reasoning-effort", values: []string{"low", "medium", "high", "xhigh"}},
	}
}

// grokStream 读 `--output-format streaming-messages-json` 的事件流。
//
// 结果行的 result 把过程中的开场白和正文拼在一起，所以正文取最后一条 assistant 消息里
// 最后一个工具块之后的文字；一条 assistant 消息都没有时才用 result。
type grokStream struct {
	sawAssistant bool
	answer       string
	result       *grokResultLine
}

type grokResultLine struct {
	Subtype    string   `json:"subtype"`
	IsError    bool     `json:"is_error"`
	StopReason string   `json:"stop_reason"`
	Result     string   `json:"result"`
	Errors     []string `json:"errors"`
}

func (s *grokStream) onLine(line string) {
	var event struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(line), &event) != nil {
		return
	}
	switch event.Type {
	case "assistant":
		s.sawAssistant = true
		var text strings.Builder
		onlyThinking := true
		for _, block := range event.Message.Content {
			switch block.Type {
			case "thinking":
				continue
			case "text":
				text.WriteString(block.Text)
			default:
				text.Reset()
			}
			onlyThinking = false
		}
		// 只有思考的消息不改动已经拿到的正文。
		if !onlyThinking {
			s.answer = text.String()
		}
	case "result":
		var result grokResultLine
		if json.Unmarshal([]byte(line), &result) == nil {
			s.result = &result
		}
	}
}

// outcome 回正文，或一个失败码。不成功的调用不交回任何正文。
func (s *grokStream) outcome(r cappedProcResult) (string, string) {
	if s.result == nil {
		// 最后一行没带换行时逐行回调收不到它，从收集到的输出里再读一遍。
		for _, line := range strings.Split(r.stdout, "\n") {
			s.onLine(line)
		}
	}
	ok := s.result != nil && s.result.Subtype == "success" && !s.result.IsError && s.result.StopReason == "end_turn"
	if r.exitCode != 0 || !ok {
		// 只认 CLI 自己的报错；正文和搜索结果里出现同样的字样不算。
		diagnostic := r.stderr
		if s.result != nil {
			diagnostic += "\n" + strings.Join(s.result.Errors, "\n")
		}
		if code := grokFailureCode(diagnostic); code != "" {
			return "", code
		}
		if r.exitCode != 0 {
			return "", wire.RemoteAgentErrorProcessFailed
		}
		return "", wire.RemoteAgentErrorResultMissing
	}
	// result 里混着开场白：只在一条 assistant 消息都没见到时才用它。
	answer := s.answer
	if !s.sawAssistant {
		answer = s.result.Result
	}
	text, found := normalizeHeadlessStreamResult(strings.TrimSpace(answer))
	if !found {
		return "", wire.RemoteAgentErrorResultMissing
	}
	return text, ""
}

func (l *RelayLink) finishGrokAgent(req wire.RemoteAgentRequest, vendor string,
	resp wire.RemoteAgentResponse, r cappedProcResult, stream *grokStream) wire.RemoteAgentResponse {
	text, code := stream.outcome(r)
	if code != "" {
		resp.Status, resp.ErrorCode = wire.RemoteStatusError, code
		resp.Error = fmt.Sprintf("agent exited %d without a successful result", r.exitCode)
		if diagnostic := remoteAgentDiagnostic(r.stderr); diagnostic != "" {
			resp.Error += "：" + diagnostic
		}
		l.logRemoteAgentFailure(req, vendor, resp.Error, r)
		return resp
	}
	resp.Result, resp.Status = text, wire.RemoteStatusOK
	l.log.Info("跨机 remote_agent 完成", zap.String("origin", req.OriginMachineID),
		zap.String("reqId", req.ReqID), zap.String("vendor", vendor), zap.Int("exit", r.exitCode))
	return resp
}

// grokFailureCode 按 Grok 自己的错误文字归类；认不出回空。
func grokFailureCode(diagnostic string) string {
	switch {
	case strings.Contains(diagnostic, "Not signed in"):
		return wire.RemoteAgentErrorLoginRequired
	case strings.Contains(diagnostic, "reached your free Grok Build usage limit"),
		strings.Contains(diagnostic, "hit the rate limit for your plan"):
		return wire.RemoteAgentErrorQuotaExhausted
	case strings.Contains(diagnostic, "error sending request"):
		return wire.RemoteAgentErrorUnreachable
	}
	return ""
}
