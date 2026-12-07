package daemon

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// mcp_stdio.go —— `kite-daemon mcp-stdio --socket <path>` 子命令。
//
// MCP 客户端（claude/codex 真 TUI）据注入的配置**自己 spawn** 本子进程走 stdio；本子进程只做一件事：
// 把自己的 stdin/stdout 与运行中 daemon 的本机 unix socket **双向裸字节对拷**。故真正的 MCP JSON-RPC
// 服务全在 daemon 侧（mcp_server.go，可单测钉死），本桥是零逻辑的字节泵——协议演进不必改桥。
//
// 退出语义：任一方向 EOF（daemon 关 socket / 客户端关 stdin）即收尾退出，不 hang。

// runMCPStdio 实现 mcp-stdio 子命令，返回进程退出码。
func runMCPStdio(args []string) int {
	fs := flag.NewFlagSet("mcp-stdio", flag.ContinueOnError)
	socket := fs.String("socket", "", "运行中 kite-daemon 的本机 MCP unix socket 路径")
	session := fs.String("session", "", "可选：发起会话 id（注入时钉入；桥连上先发 hello 行绑定连接归属会话）")
	// 一次性调用没有会话，绑的是**这一次调用**。两者互斥：
	// 谁在问、能问什么，由绑定对象决定，同时给两个只会让归属含糊。
	call := fs.String("call", "", "可选：发起这次一次性调用的 reqId（与 --session 互斥）")
	profile := fs.String("profile", "", agenttext.T(agenttext.ZH, "d1.daemon.owner.10", nil))
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "kite mcp-stdio: 解析参数失败:", err)
		return 2
	}
	if *socket == "" {
		fmt.Fprintln(os.Stderr, "kite mcp-stdio: 缺少 --socket <path>")
		return 2
	}
	if *session != "" && *call != "" {
		fmt.Fprintln(os.Stderr, "kite mcp-stdio: --session 与 --call 只能给一个")
		return 2
	}
	origin := *session
	if origin == "" {
		origin = *call
	}
	return bridgeStdioToSocket(*socket, origin, *profile)
}

// bridgeStdioToSocket 连本机 unix socket、把进程 stdin↔socket、socket↔stdout 双向对拷，直到任一方向结束。
// sessionID 非空时先发一行 kite hello：daemon 侧据此把本连接的 MCP 调用绑定到发起
// 会话（request_review 评审卡锚定会话页）。hello 是本桥**唯一**的协议知识——JSON-RPC 仍零逻辑对拷。
func bridgeStdioToSocket(socketPath, originID, toolProfile string) int {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kite mcp-stdio: 连接 daemon 失败（daemon 未运行 / socket 路径不符）:", err)
		return 1
	}
	defer conn.Close()
	if originID != "" {
		if err := writeMCPHello(conn, originID, toolProfile, os.Getenv(mcpSessionKeyEnv)); err != nil {
			fmt.Fprintln(os.Stderr, "kite mcp-stdio: 发送会话绑定 hello 失败:", err)
			return 1
		}
	}
	pumpBridge(conn, os.Stdin, os.Stdout)
	return 0
}

// writeMCPHello 写会话绑定 hello 行（newline-delimited，与 JSON-RPC 同一行协议；daemon 侧非 hello 首行
// 按普通消息处理，老 daemon 收到会当坏 JSON-RPC 回 parse error——但桥与 daemon 同一二进制、版本恒一致）。
// toolProfile 非空时一并绑定工具档：daemon 据它决定这条连接
// 能看见哪些工具。字段仍叫 sessionId——它承载的是「这次调用的上下文标识」，
// 一次性调用填的是 `hl_…` reqId，relay 侧按前缀分派身份解析。
//
// sessionKey 是 daemon 起这个会话时经环境交来的一次性密钥（mcpSessionKeyEnv）：daemon 凭它确认
// 「自报的会话 id」属实，不带或不符会被拒绝并断开（牵线 SEC-MCPID）。
func writeMCPHello(conn net.Conn, originID, toolProfile, sessionKey string) error {
	hello := map[string]any{"sessionId": originID}
	if sessionKey != "" {
		hello["sessionKey"] = sessionKey
	}
	if toolProfile != "" {
		hello["toolProfile"] = toolProfile
	}
	b, err := json.Marshal(map[string]any{"kiteHello": hello})
	if err != nil {
		return err
	}
	_, err = conn.Write(append(b, '\n'))
	return err
}

// pumpBridge 是桥的可测内核：in→conn、conn→out 双向裸字节对拷。in 读完（客户端关 stdin）后半关 conn 写
// 半边，让 daemon 侧读到 EOF 收尾。**前台等 conn→out**：daemon 收尾并关连接（是「服务结束」的权威信号）才
// 返回——绝不因 stdin 先 EOF 就提前退出、把在途响应截断（否则末条 JSON-RPC 响应会丢）。
func pumpBridge(conn net.Conn, in io.Reader, out io.Writer) {
	go func() {
		_, _ = io.Copy(conn, in)
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite() // 半关：告知 daemon 入站结束，daemon 读到 EOF 收尾后关连接
		}
	}()
	_, _ = io.Copy(out, conn) // 阻塞直到 daemon 关连接（响应已先写出）
}
