package daemonext

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// mcpbridge.go —— stdio ↔ HTTP 的 MCP JSON-RPC 桥，与任何生态产品无关。
//
// 各家 agent 的 MCP 客户端拉起 `kite-daemon app-mcp-stdio`，桥在运行时从自己的进程环境读取
// bearer token 再转发给远端 MCP 端点：凭据因此不进 argv、不进任何临时配置文件。
//
// 这条桥为已连接的应用提供 MCP 接入。

const (
	MCPBridgeMaxMessage = 1 << 20
	MCPBridgeProtocol   = "2025-11-25"

	// MCPBridgeProxyEnv 只给这条短命桥配代理。进程级 HTTPS_PROXY 对 agent 是不安全的：
	// 模型流量会一并继承它，于是 MCP 写入成功、模型回程却在返回结果前断掉。
	MCPBridgeProxyEnv = "KITE_MCP_BRIDGE_PROXY"
	// MCPBridgeLegacyProxyEnv 是同一设置的旧键名。受限网络里已经配好它的机器不该在升级后
	// 悄悄失去代理——读取时兼容，写进子进程定义时一律用新键。
	MCPBridgeLegacyProxyEnv = "KITE_DEERLIGHT_MCP_PROXY"
)

// MCPBridgeProxyFromEnv 读取桥专用代理设置，新键优先、旧键兜底；都没配返回空串。
func MCPBridgeProxyFromEnv() string {
	if value := strings.TrimSpace(os.Getenv(MCPBridgeProxyEnv)); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv(MCPBridgeLegacyProxyEnv))
}

func NewMCPBridgeHTTPClient(proxyRaw string) (*http.Client, error) {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("daemon: default HTTP transport is unavailable")
	}
	transport = transport.Clone()
	if proxyRaw != "" {
		proxyURL, err := ParseMCPBridgeProxy(proxyRaw)
		if err != nil {
			return nil, err
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       70 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func ParseMCPBridgeProxy(proxyRaw string) (*url.URL, error) {
	proxyURL, err := url.Parse(proxyRaw)
	if err != nil || proxyURL.Host == "" || proxyURL.User != nil || proxyURL.RawQuery != "" || proxyURL.Fragment != "" {
		return nil, errors.New("daemon: MCP bridge proxy URL is invalid")
	}
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("daemon: MCP bridge proxy scheme is not allowed")
	}
	return proxyURL, nil
}

func ReadMCPBridgeHTTPResponse(contentType string, body io.Reader) ([]byte, bool, error) {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if strings.EqualFold(mediaType, "text/event-stream") {
		return readMCPBridgeSSE(body)
	}
	var raw json.RawMessage
	decoder := json.NewDecoder(io.LimitReader(body, MCPBridgeMaxMessage+1))
	if err := decoder.Decode(&raw); err != nil {
		// 保留底层错误：读正文读到一半超时，上层要据此报「超时」而不是「内容无法识别」。
		return nil, false, fmt.Errorf("MCP JSON response unreadable: %w", err)
	}
	if len(raw) > MCPBridgeMaxMessage {
		return nil, false, errors.New("MCP JSON response too large")
	}
	raw = bytes.TrimSpace(raw)
	return raw, json.Valid(raw), nil
}

func readMCPBridgeSSE(body io.Reader) ([]byte, bool, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 1024), MCPBridgeMaxMessage)
	var data []string
	total := 0
	flush := func() ([]byte, bool) {
		if len(data) == 0 {
			return nil, false
		}
		candidate := []byte(strings.Join(data, "\n"))
		data = data[:0]
		if json.Valid(candidate) {
			return candidate, true
		}
		return nil, false
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		total += len(line) + 1
		if total > MCPBridgeMaxMessage {
			return nil, false, errors.New("MCP SSE response too large")
		}
		if line == "" {
			if candidate, ok := flush(); ok {
				// Streamable HTTP 的 SSE 连接在响应事件之后可能仍然开着。
				// 立刻返回，不要等 EOF 而被客户端判超时取消。
				return candidate, true, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			data = append(data, value)
			candidate := []byte(strings.Join(data, "\n"))
			if json.Valid(candidate) {
				// MCP Streamable HTTP 每个 data 事件承载一个完整 JSON-RPC 对象；
				// 有些中间层会在结束空行之前就把 data 行刷出来。
				return candidate, true, nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, false, err
	}
	candidate, ok := flush()
	return candidate, ok, nil
}

var appMCPTokenEnvRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)

// appMCPReservedEnvPrefix / appMCPReservedEnv 是**绝不允许**被连接凭据占用的环境变量名。
// 模型厂商凭据一旦被顶掉，等于替用户换了账单与服务端；PATH/HOME 一类被顶掉则是任意代码执行。
// 与 relay 侧同一份口径，两端各自硬校验。
var appMCPReservedEnv = map[string]struct{}{
	"PATH": {}, "HOME": {}, "USER": {}, "SHELL": {}, "PWD": {}, "TMPDIR": {},
	"LD_PRELOAD": {}, "LD_LIBRARY_PATH": {}, "DYLD_INSERT_LIBRARIES": {},
	"NODE_OPTIONS": {}, "PYTHONPATH": {},
	"HTTP_PROXY": {}, "HTTPS_PROXY": {}, "ALL_PROXY": {}, "NO_PROXY": {},
	"DEERLIGHT_CONTEXT_TOKEN": {}, "DEERLIGHT_WRITE_TOKEN": {},
}

var appMCPReservedEnvPrefix = []string{
	"ANTHROPIC_", "OPENAI_", "AZURE_", "GOOGLE_", "GEMINI_", "MOONSHOT_", "KIMI_", "DEEPSEEK_",
	"AWS_", "CLAUDE_", "CODEX_", "OPENCODE_", "KITE_", "LD_", "DYLD_",
}

// ValidAppMCPTokenEnv 判一个环境变量名能否承载连接凭据。
func ValidAppMCPTokenEnv(name string) bool {
	if !appMCPTokenEnvRe.MatchString(name) {
		return false
	}
	if _, bad := appMCPReservedEnv[name]; bad {
		return false
	}
	for _, p := range appMCPReservedEnvPrefix {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

// ValidateAppMCPEndpoint limits app endpoints to the deployment's trusted domains.
func ValidateAppMCPEndpoint(raw string, trustedSuffixes []string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("daemon: app MCP endpoint must be a plain HTTPS URL")
	}
	if u.Port() != "" && u.Port() != "443" {
		return "", errors.New("daemon: app MCP endpoint port is not allowed")
	}
	if u.Path == "" || u.Path == "/" {
		return "", errors.New("daemon: app MCP endpoint must carry a path")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	for _, suffix := range trustedSuffixes {
		suffix = strings.ToLower(suffix)
		if strings.HasPrefix(suffix, ".") && (host == suffix[1:] || strings.HasSuffix(host, suffix)) {
			u.Host = host
			return u.String(), nil
		}
	}
	return "", errors.New("daemon: app MCP endpoint host is not trusted")
}
