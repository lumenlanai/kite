package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

// app_mcp_probe.go —— 起 headless agent 之前，确认生态连接**真的挂得上**。
//
// 🔴 为什么非有这一层不可：
//
// daemon 只负责把 `-c mcp_servers.*` / `--mcp-config` 拼进 argv，之后 agent 加载成不成功
// 它一无所知；agent 那边加载失败时（各家都是）**静默跳过该 server**。两头都不负责确认，
// 于是「工具凭空消失、一个字都没有」就成了结构性结果。
//
// 2026-08-26 行动 ap_852718c8 实测：领队 argv 里 5 个桥全在，工具池里一个都没有，
// daemon 与 codex 两侧零错误。三个不同会话各自独立发现「读不到真源」，系统自己没吭声。
// 断点在协议版本协商——远端对旧版本请求强推自己的新版本，agent 判定不匹配后丢弃。
//
// 探不通**不让整件活失败**（与注入本身同一取舍：第三方连接坏了不该赔上这次调用），
// 但必须说出来：结论并入 UnappliedOptions 随执行结果上报，界面据此如实呈现。

const (
	// appMCPProbeProtocol 是探测用的协议版本。
	//
	// 用 kite 自己 MCP server 声明的那一档（mcp_server.go:mcpProtocolVersion）作代理指标：
	// 它是**已实测 codex headless 用得起来**的版本，远端若连它都不回显，这条连接在
	// headless 上很可能挂不上。
	//
	// 📌 如实说：这是代理指标，不是精确判定——各家 agent 实际发什么版本仍未逐条核实，
	// 那一列要进，逐条真机核实后才算数。
	appMCPProbeProtocol = mcpProtocolVersion
	// 探测必须有界：它挂在起调用的关键路径上，宁可这次不带结论，也不能卡住这件活。
	appMCPProbeTimeout = 6 * time.Second
	// UnappliedOptions 里的码。relay 只回码不回文案，界面按码查文案（且必须有兜底）。
	appMCPUnappliedCode = "appMCP"
)

// appMCPProbeResult 是单条连接的探测结论。
type appMCPProbeResult struct {
	Name           string
	Endpoint       string
	RequestVersion string
	// Negotiation 记录协商侧的观察（服务端换了版本、或对本次请求报错）。
	// **它不参与 unusable 判定**——理由见 unusable 的注释。
	Negotiation     string
	ResponseVersion string
	Err             string
}

// unusable 报告这条连接**从 daemon 这一侧看**有没有毛病。
//
// 🔴 它的边界要说清楚，别把它当成「工具一定挂得上」的保证（2026-08-26 差点这么写）：
//
//	· 它能抓到：端点不可达、凭据缺失或被拒、远端报错、握手回不出协议版本；
//	· 它抓不到：agent 侧的加载问题。实测 flicker 对 2024-11-05 正确回显、探测全绿，
//	  而 codex 那边照样没有工具——因为 codex 不把环境传给 MCP server 子进程
//	  （这条已由 --socket 取凭据根治，但「探得通 ≠ 挂得上」这个边界仍然成立）。
//
// 版本不一致只作为**提示**计入：它未必致命（各家容忍度不同），但它是一个真实的不一致，
// 值得在日志里说一句，而不是替 agent 猜「这样也能用」。
// unusable 只回答一件事：**这条连接是不是压根用不了**。
//
// 🔴 这里曾经把「服务端回显的协议版本 ≠ 我请求的版本」也算作用不了，
// 结果是 100% 误报——2026-08-27 一场行动 5 条连接报了 4 条「很可能挂不上」，
// 而那 5 条**全部可用**，工具都真进了 codex 的工具池。
//
// 错在一个更根本的地方：**预检模拟的握手和真实握手不是同一次握手**。
// 预检是 daemon 用自己的 mcpProtocolVersion 去 initialize；真正决定成败的那次
// initialize 是 **agent 自己**发的，用的是 agent 侧的版本。拿 daemon 的协商结果
// 预判 agent 的协商结果，必然失真——而按 MCP 规范，服务端回一个自己支持的版本
// 本来就是**合法协商**，不是失败。
//
// 所以协商这件事一概不判，只留下三类**跟谁来握手无关**的硬失败：
// 没凭据、连不上、以及「这个地址根本不是一个 MCP 端点」。
func (r appMCPProbeResult) unusable() bool {
	return r.Err != ""
}

// probeAppMCPServers 逐条探测，返回**很可能挂不上**的那些。
// 返回空表示每条都探通了（或压根没有连接要探）。
func probeAppMCPServers(
	ctx context.Context,
	l *zap.Logger,
	access *wire.AppMCPAccess,
	env map[string]string,
	reqID string,
) []appMCPProbeResult {
	if access == nil || len(access.Servers) == 0 {
		return nil
	}
	client, err := daemonext.NewMCPBridgeHTTPClient(daemonext.MCPBridgeProxyFromEnv())
	if err != nil {
		return nil
	}
	client.Timeout = appMCPProbeTimeout
	// 并发探，总预算就是单条的预算——它挂在起调用的关键路径上，
	// 五条连接串起来等三十秒是拿用户的时间换一句诊断，不值。
	ctx, cancel := context.WithTimeout(ctx, appMCPProbeTimeout)
	defer cancel()
	results := make([]appMCPProbeResult, len(access.Servers))
	var wg sync.WaitGroup
	for i, server := range access.Servers {
		wg.Add(1)
		go func(idx int, srv wire.AppMCPServer) {
			defer wg.Done()
			token := env[srv.TokenEnv]
			if token == "" {
				token = os.Getenv(srv.TokenEnv)
			}
			results[idx] = probeOneAppMCPServer(ctx, client, srv, token)
		}(i, server)
	}
	wg.Wait()
	bad := make([]appMCPProbeResult, 0, len(access.Servers))
	for _, result := range results {
		if !result.unusable() {
			continue
		}
		bad = append(bad, result)
		// 🔴 这一行就是本版要买的东西：以前这里什么都没有。
		l.Warn("daemon: 生态连接很可能挂不上，本次调用照常跑但工具面可能是空的",
			zap.String("reqId", reqID),
			zap.String("server", result.Name),
			zap.String("endpoint", result.Endpoint),
			zap.String("requestedProtocol", result.RequestVersion),
			zap.String("respondedProtocol", result.ResponseVersion),
			zap.String("negotiation", result.Negotiation),
			zap.String("error", result.Err))
	}
	return bad
}

func probeOneAppMCPServer(
	ctx context.Context,
	client *http.Client,
	server wire.AppMCPServer,
	token string,
) appMCPProbeResult {
	out := appMCPProbeResult{
		Name: server.Name, Endpoint: server.Endpoint, RequestVersion: appMCPProbeProtocol,
	}
	if token == "" {
		out.Err = "token missing"
		return out
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": appMCPProbeProtocol,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "kite-daemon-probe", "version": "1"},
		},
	})
	if err != nil {
		out.Err = "probe payload"
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, appMCPProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.Endpoint, bytes.NewReader(payload))
	if err != nil {
		out.Err = "probe request"
		return out
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		out.Err = "unreachable"
		return out
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.Err = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return out
	}
	body, ok, readErr := daemonext.ReadMCPBridgeHTTPResponse(resp.Header.Get("Content-Type"), resp.Body)
	if readErr != nil || !ok {
		out.Err = "unreadable response"
		return out
	}
	var envelope struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		out.Err = "unparsable response"
		return out
	}
	// 走到这里说明：地址通、凭据被接受、回来的是一份能解析的 JSON-RPC 应答。
	// 剩下的都是**协商**——服务端换个版本、或者对我请求的版本报错，都只说明
	// 「daemon 和它谈不拢」，不说明「agent 和它谈不拢」。记下来供诊断，不判死。
	if envelope.Error != nil {
		out.Negotiation = strings.TrimSpace(envelope.Error.Message)
		if out.Negotiation == "" {
			out.Negotiation = "server error"
		}
		return out
	}
	out.ResponseVersion = strings.TrimSpace(envelope.Result.ProtocolVersion)
	if out.ResponseVersion == "" {
		out.Negotiation = "no protocolVersion in handshake"
	}
	return out
}
