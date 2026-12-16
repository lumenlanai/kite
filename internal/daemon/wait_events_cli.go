package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// wait_events_cli.go —— `kite-daemon wait-events`：在会话里阻塞等「我派出的会话」与「我发起的待决项」
// 的事件，等到就打印一段简短 JSON 并以 0 退出。
//
// 给能「后台命令结束即叫醒」的智能体用（Claude Code 的后台命令）：派完活把它挂到后台，一条等待覆盖全部派出
// 会话，主会话不被占住；事件一到命令结束，智能体随即被叫醒。语义与 wait_events 相同（同一条本机 socket、
// 同一个会话身份），云鸢据此知道派发者正在等，不再往它的终端里推提醒。
//
// 退出码：0 等到事件；3 到了 --timeout 还没等到（拿输出里的 cursor 续等）；1 连接 / 超时类失败一直重试到上限
// 仍不成（可重试已用尽）；2 参数、权限或身份错误（不重试）；4 其它错误（不重试）。失败时 stdout 同样打印一行
// JSON，带 failed（retry_exhausted / rejected / error）与可续等的 cursor。

const (
	waitEventsSessionEnv = daemonext.SessionIDEnv
	waitEventsSocketEnv  = daemonext.SessionSocketEnv

	waitExitEvent          = 0
	waitExitRetryExhausted = 1
	waitExitUsage          = 2
	waitExitTimeout        = 3
	waitExitFailed         = 4

	// waitEventsCallMax 是单次 wait_events 的上限（会话内智能体 540 秒）；更长的 --timeout 由本命令续等。
	waitEventsCallMax = 540
)

func runWaitEvents(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("wait-events", flag.ContinueOnError)
	fs.SetOutput(stderr)
	session := fs.String("session", "", "以哪个会话的身份等（默认取环境 "+waitEventsSessionEnv+"，或从所在智能体的云鸢配置里找）")
	socket := fs.String("socket", "", "本机 daemon 的 MCP socket（默认取环境 "+waitEventsSocketEnv+"）")
	cursor := fs.String("cursor", "", "从上次输出的 cursor 续等，不漏事件")
	sessions := fs.String("sessions", "", "只等这几个会话（逗号分隔）；不给就等你派出的全部会话与你发起的待决项")
	decisions := fs.String("decisions", "", "只等这几个待决项（逗号分隔）")
	timeout := fs.Duration("timeout", 0, "最多等多久（如 30m、2h）；0 = 一直等到有事件或会话结束")
	kinds := fs.String("kinds", "", "只等这些事件类型（逗号分隔，可用 session.* 这样的前缀；密钥请求的状态变化是 secret_request.updated）")
	classes := fs.String("classes", "", "等哪些层级（dispatcher,outcome,routine）；默认 dispatcher,outcome——例行进展不叫醒你")
	minSeverity := fs.String("min-severity", "", "最低严重度（info / warn / alert）")
	if err := fs.Parse(args); err != nil {
		return waitExitUsage
	}
	if fs.NArg() > 0 || *timeout < 0 || len(*cursor) > 40 {
		fmt.Fprintln(stderr, "kite wait-events: 参数不对，见 kite-daemon wait-events -h")
		return waitExitUsage
	}
	if *session == "" {
		*session = os.Getenv(waitEventsSessionEnv)
	}
	if *socket == "" {
		*socket = os.Getenv(waitEventsSocketEnv)
	}
	if *session == "" || *socket == "" {
		if found := discoverKiteBridge(os.Getppid()); found.socket != "" && found.session != "" {
			if *session == "" {
				*session = found.session
			}
			if *socket == "" {
				*socket = found.socket
			}
		}
	}
	if *session == "" || *socket == "" {
		fmt.Fprintln(stderr, "kite wait-events: 找不到所在的云鸢会话。请在云鸢起的会话里运行，或用 --session / --socket 指明。")
		return waitExitUsage
	}
	base := map[string]any{}
	if list := splitIDs(*sessions); len(list) > 0 {
		base["sessionIds"] = list
	}
	if list := splitIDs(*decisions); len(list) > 0 {
		base["decisionIds"] = list
	}
	if list := splitIDs(*kinds); len(list) > 0 {
		base["kinds"] = list
	}
	if list := splitIDs(*classes); len(list) > 0 {
		base["classes"] = list
	}
	if *minSeverity != "" {
		base["minSeverity"] = *minSeverity
	}
	var deadline time.Time
	if *timeout > 0 {
		deadline = time.Now().Add(*timeout)
	}
	next := *cursor
	failures, reached := 0, false
	var failingSince time.Time
	for {
		wait := waitEventsCallMax
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return printWaitResult(stdout, map[string]any{"timedOut": true, "cursor": next}, waitExitTimeout)
			}
			if left := int((remaining + time.Second - 1) / time.Second); left < wait {
				wait = left
			}
		}
		call := map[string]any{"wait_seconds": wait}
		for k, v := range base {
			call[k] = v
		}
		if next != "" {
			call["cursor"] = next
		}
		result, err := callKiteTool(*socket, *session, sessiontools.WaitEvents, call, time.Duration(wait+60)*time.Second)
		if err != nil {
			reached = reached || !isWaitDialErr(err)
			// 连接或超时类失败使用同一 cursor 退避重试，即使失败发生在首次调用。
			// 旧 daemon 可能在 relay 重启后一直等到超时才返回，
			// 即使是第一次等待，超时后也需要续接游标。
			// 只有始终连不上本机云鸢（socket 不对、daemon 没起）用较短的预算，不白等十分钟。
			switch classifyWaitErr(err) {
			case waitErrRetry:
				budget := waitRetryBudget
				if !reached {
					budget = waitDialBudget
				}
				if retryUntil(&failingSince, budget) {
					failures++
					delay := waitRetryDelay(failures)
					fmt.Fprintf(stderr, "kite wait-events: %v；%s 后用同一个 cursor 再等\n", err, delay)
					waitRetrySleep(delay)
					continue
				}
				fmt.Fprintf(stderr, "kite wait-events: 连接或超时类失败已连续重试 %s 仍不成（最后一次：%v），不再重试。事件不会丢：稍后带 --cursor %s 重新运行即可接着等。\n",
					time.Since(failingSince).Round(time.Second), err, cursorOrNow(next))
				return printWaitResult(stdout, map[string]any{"failed": "retry_exhausted", "message": err.Error(), "cursor": next}, waitExitRetryExhausted)
			case waitErrRejected:
				fmt.Fprintf(stderr, "kite wait-events: 云鸢拒绝了这次等待（参数、权限或身份问题，重试也不会好，不再重试）：%v\n", err)
				return printWaitResult(stdout, map[string]any{"failed": "rejected", "message": err.Error(), "cursor": next}, waitExitUsage)
			default:
				fmt.Fprintf(stderr, "kite wait-events: 出错了（不是连接或超时类问题，不自动重试）：%v。可带 --cursor %s 重新运行。\n", err, cursorOrNow(next))
				return printWaitResult(stdout, map[string]any{"failed": "error", "message": err.Error(), "cursor": next}, waitExitFailed)
			}
		}
		failures, failingSince, reached = 0, time.Time{}, true
		if c, ok := result["cursor"].(string); ok && c != "" {
			next = c
		}
		events, _ := result["events"].([]any)
		if len(events) > 0 {
			return printWaitResult(stdout, map[string]any{"schema": result["schema"], "events": briefWaitEvents(events), "cursor": next,
				"next": waitNextHint(events, next)}, waitExitEvent)
		}
		if reset, _ := result["cursorReset"].(bool); reset {
			next = "" // 游标已失效：从现在起等，与 wait_events 同一口径
		}
	}
}

// waitNextHint 给“拿到事件之后下一步做什么”。用户在行动概览里的动静（action.user_update）不属于任何会话，
// 提示去读行动的待办与概览，而不是读屏——读屏会让主持去找一个不存在的会话。
func waitNextHint(events []any, cursor string) string {
	hasUpdate, hasOther := false, false
	for _, raw := range events {
		ev, _ := raw.(map[string]any)
		if kind, _ := ev["kind"].(string); kind == sessiontools.EventActionUserUpdate {
			hasUpdate = true
		} else {
			hasOther = true
		}
	}
	const resume = "接着等就带上 --cursor "
	switch {
	case hasUpdate && hasOther:
		return agenttext.T(agenttext.ZH, "runtime.wait_events.next_mixed", nil) + resume + cursor
	case hasUpdate:
		return agenttext.T(agenttext.ZH, "runtime.wait_events.next_action", nil) + resume + cursor
	}
	return agenttext.T(agenttext.ZH, "runtime.wait_events.next_session", nil) + resume + cursor
}

func splitIDs(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// briefWaitEvents 只留认人的字段：哪个会话 / 待决项、什么事、目的一句话。会话正文不进输出。
func briefWaitEvents(events []any) []map[string]any {
	out := make([]map[string]any, 0, len(events))
	for _, raw := range events {
		ev, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		item := map[string]any{}
		for _, key := range []string{"id", "cursor", "v", "kind", "class", "severity", "sessionId", "decisionId", "at"} {
			if v, ok := ev[key]; ok {
				item[key] = v
			}
		}
		if detail, ok := ev["detail"].(map[string]any); ok {
			if ev["kind"] == "submission.requested" {
				for _, key := range []string{"submissionId", "submissionVersion", "laneKey"} {
					if v, ok := detail[key]; ok && v != nil && v != "" {
						item[key] = v
					}
				}
				if v, ok := detail["kind"].(string); ok && v != "" {
					item["submissionKind"] = v
				}
			}
			for _, key := range []string{"goal", "title"} {
				if v, ok := detail[key].(string); ok && v != "" {
					item[key] = v
					break
				}
			}
			// 会话自述的状态与一句话结论（它写给派发者的），后台仍在跑的条数。
			if v, ok := detail["state"].(string); ok && v != "" {
				item["state"] = v
			}
			if v, ok := detail["summary"].(string); ok && v != "" {
				item["summary"] = v
			}
			if v, ok := detail["background"].([]any); ok {
				item["backgroundTasks"] = len(v)
			}
		}
		out = append(out, item)
	}
	return out
}

func printWaitResult(w io.Writer, v map[string]any, code int) int {
	b, err := json.Marshal(v)
	if err != nil {
		return waitExitFailed
	}
	fmt.Fprintln(w, string(b))
	return code
}

// callKiteTool 以会话身份经本机 socket 调一次 kite MCP 工具，返回工具结果里的 JSON 对象。
func callKiteTool(socketPath, sessionID, tool string, arguments map[string]any, limit time.Duration) (map[string]any, error) {
	conn, err := net.DialTimeout("unix", socketPath, 5*time.Second)
	if err != nil {
		return nil, waitTransportErr{dial: true, err: fmt.Errorf("连不上本机云鸢（daemon 未运行或 socket 不对）：%w", err)}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(limit))
	if err := writeMCPHello(conn, sessionID, "", os.Getenv(mcpSessionKeyEnv)); err != nil {
		return nil, waitTransportErr{err: fmt.Errorf("与本机云鸢的连接中断：%w", err)}
	}
	reqs := []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "kite-wait-events", "version": buildOptions.Version}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}},
	}
	for _, req := range reqs {
		b, _ := json.Marshal(req)
		if _, err := conn.Write(append(b, '\n')); err != nil {
			return nil, waitTransportErr{err: fmt.Errorf("与本机云鸢的连接中断：%w", err)}
		}
	}
	reader := bufio.NewReaderSize(conn, 1<<16)
	for {
		line, err := reader.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var resp struct {
				ID     json.RawMessage `json:"id"`
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
					IsError bool `json:"isError"`
				} `json:"result"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(line, &resp) == nil && string(resp.ID) == "2" {
				if resp.Error != nil {
					return nil, errors.New(resp.Error.Message)
				}
				text := ""
				if len(resp.Result.Content) > 0 {
					text = resp.Result.Content[0].Text
				}
				if resp.Result.IsError {
					return nil, errors.New(text)
				}
				var out map[string]any
				if json.Unmarshal([]byte(text), &out) != nil {
					return nil, errors.New("云鸢返回的结果看不懂：" + truncateForCLI(text, 200))
				}
				return out, nil
			}
		}
		if err != nil {
			return nil, waitTransportErr{err: fmt.Errorf("与本机云鸢的连接中断：%w", err)}
		}
	}
}

func truncateForCLI(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

type kiteBridge struct{ socket, session string }

var (
	// JSON（Claude Code / OpenCode）用双引号，Codex 的 -c TOML 字面量数组用单引号。
	bridgeSocketRe  = regexp.MustCompile(`["']--socket["']\s*,\s*["']([^"']+)["']`)
	bridgeSessionRe = regexp.MustCompile(`["']--session["']\s*,\s*["']([^"']+)["']`)
)

// discoverKiteBridge 给早于本版的 daemon 起的会话兜底（那时还没注入 KITE_SESSION_ID）：顺着父进程链找所在
// 智能体的云鸢 MCP 配置——Claude Code 的 --mcp-config 文件、Codex 的 -c mcp_servers.kite.args、OpenCode 的
// OPENCODE_CONFIG_CONTENT——取出本机 socket 与会话。只读本用户自己的进程信息，找不到就如实报错。
func discoverKiteBridge(pid int) kiteBridge {
	if runtime.GOOS != "linux" {
		return kiteBridge{}
	}
	for depth := 0; pid > 1 && depth < 12; depth++ {
		dir := filepath.Join("/proc", strconv.Itoa(pid))
		var texts []string
		if raw, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil {
			argv := strings.Split(string(raw), "\x00")
			texts = append(texts, strings.Join(argv, " "))
			for i, arg := range argv {
				if arg == "--mcp-config" && i+1 < len(argv) {
					if file, err := os.ReadFile(argv[i+1]); err == nil && len(file) < 1<<20 {
						texts = append(texts, string(file))
					}
				}
			}
		}
		if raw, err := os.ReadFile(filepath.Join(dir, "environ")); err == nil {
			for _, kv := range strings.Split(string(raw), "\x00") {
				if strings.HasPrefix(kv, waitEventsSessionEnv+"=") || strings.HasPrefix(kv, waitEventsSocketEnv+"=") || strings.Contains(kv, "mcp-stdio") {
					texts = append(texts, kv)
				}
			}
		}
		found := kiteBridge{}
		for _, text := range texts {
			text = strings.ReplaceAll(text, `\"`, `"`)
			if v, ok := strings.CutPrefix(text, waitEventsSessionEnv+"="); ok {
				found.session = v
			}
			if v, ok := strings.CutPrefix(text, waitEventsSocketEnv+"="); ok {
				found.socket = v
			}
			if strings.Contains(text, "mcp-stdio") {
				if m := bridgeSocketRe.FindStringSubmatch(text); m != nil && found.socket == "" {
					found.socket = m[1]
				}
				if m := bridgeSessionRe.FindStringSubmatch(text); m != nil && found.session == "" {
					found.session = m[1]
				}
			}
		}
		if found.socket != "" && found.session != "" {
			return found
		}
		pid = parentPID(dir)
	}
	return kiteBridge{}
}

func parentPID(procDir string) int {
	raw, err := os.ReadFile(filepath.Join(procDir, "stat"))
	if err != nil {
		return 0
	}
	// pid (comm) state ppid ...；comm 可能含空格与括号，从最后一个 ')' 之后切。
	s := string(raw)
	at := strings.LastIndexByte(s, ')')
	if at < 0 {
		return 0
	}
	fields := strings.Fields(s[at+1:])
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}

// waitRetryBudget 是连续连接失败多久之后放弃（退出码 1）。
var waitRetryBudget = 10 * time.Minute

// waitRetryDelay：2s、4s、8s… 封顶 30s。
func waitRetryDelay(failures int) time.Duration {
	d := time.Duration(1<<min(failures, 5)) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// retryUntil 记下这一串连续失败的起点，超出预算返回 false。
func retryUntil(since *time.Time, budget time.Duration) bool {
	if since.IsZero() {
		*since = time.Now()
	}
	return time.Since(*since) < budget
}

// waitDialBudget 是始终连不上本机云鸢（一次也没收到过 daemon 的回应）时的重试预算：daemon 升级重启只要几秒，
// socket 写错或 daemon 根本没跑时不该白等十分钟。
var waitDialBudget = time.Minute

// waitRetrySleep 可在测试里替换，免得真睡。
var waitRetrySleep = time.Sleep

// waitTransportErr 是命令行与本机 daemon 之间的传输失败（拨号、读写、读超时）——一律可重试。
type waitTransportErr struct {
	dial bool
	err  error
}

func (e waitTransportErr) Error() string { return e.err.Error() }
func (e waitTransportErr) Unwrap() error { return e.err }

func isWaitDialErr(err error) bool {
	var t waitTransportErr
	return errors.As(err, &t) && t.dial
}

type waitErrClass int

const (
	waitErrRetry    waitErrClass = iota // 连接 / 超时类：带同一个 cursor 退避重试
	waitErrRejected                     // 参数、权限、身份：不重试，退出 2
	waitErrOther                        // 其它：不重试，退出 4
)

// waitRejectedMarkers 是云鸢「拒绝这次等待」的错误码 / 文案：参数、权限、身份、工具不存在——重试也不会好。
var waitRejectedMarkers = []string{
	"invalid_arguments", "invalid_cursor", "scope_denied", "session_identity_denied", "attended_session_required",
	"not_found", "forbidden", "unauthorized", "permission_denied", "execution_denied", "not_dispatcher",
	"未知工具", "需要会话上下文", "参数不对",
	// 旧版 daemon 只转 relay 的文案、不带码：身份类拒绝的原话。
	"只有所有者", "只有有人在看", "没有权限",
}

// waitRetryMarkers 兼容各版 daemon 的连接和超时提示。断线时会报告
// 「连接刚刚中断」；旧 daemon 可能等到自身超时才报告「行动工具调用失败：context deadline
// exceeded」，或在连不上云鸢时回「未连接 relay」；relay 侧暂时不可用回 request_unavailable。
var waitRetryMarkers = []string{
	"连接刚刚中断", "连不上云鸢", "未连接 relay", "连不上本机云鸢", "与本机云鸢的连接中断",
	"deadline exceeded", "context canceled", "i/o timeout", "timeout", "timed out",
	"connection refused", "connection reset", "broken pipe", "EOF",
	"request_unavailable", "relay_unavailable", "temporarily unavailable", "rate_limited", "too_many_requests",
}

// classifyWaitErr 给一次失败的等待定性：先认命令行自己的传输失败与 daemon 的断线错误，再认「拒绝」，最后认
// 文案里的连接 / 超时类特征；都不像的归「其它」（不重试——没见过的错误连发十分钟只会刷屏）。
func classifyWaitErr(err error) waitErrClass {
	var t waitTransportErr
	if errors.As(err, &t) || errors.Is(err, errRelayConnectionReset) {
		return waitErrRetry
	}
	msg := err.Error()
	for _, s := range waitRejectedMarkers {
		if strings.Contains(msg, s) {
			return waitErrRejected
		}
	}
	for _, s := range waitRetryMarkers {
		if strings.Contains(msg, s) {
			return waitErrRetry
		}
	}
	return waitErrOther
}

func cursorOrNow(cursor string) string {
	if cursor == "" {
		return "（不带，从现在起等）"
	}
	return cursor
}
