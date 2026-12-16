package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// DSH 真机验收（失败上报 / 贴图 / 工具面）共用的测试辅助。
// 下方的桩覆盖多条真机测试公用的工作回执与文件传输。

// Inspect the live waiting model rather than a removed terminal event stream.
func testDSHWaitViews(s *acpSession) []dshWaitView {
	s.mu.Lock()
	defer s.mu.Unlock()
	var views []dshWaitView
	for _, w := range s.waits {
		views = append(views, *w.view())
	}
	return views
}

const egressValue = "zebra-lantern-48213-quietly"

func readAllFiles(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr == nil {
			b.WriteString(filepath.Base(path) + "\n")
			b.Write(raw)
			b.WriteByte('\n')
		}
		return nil
	})
	return b.String()
}

// mockDelegate 是 remoteDelegate 的测试桩：记录透传入参、按需返回预设响应 / error。
type mockDelegate struct {
	// keepPorts / keepOutcome 记保留声明。
	keepPorts   []int
	keepOutcome keepServingOutcome
	askReq      wire.DebugTunnelRequest
	askRes      wire.DebugTunnelRequestResult
	askErr      error
	listResp    wire.RemoteListResponse
	listErr     error
	execResp    wire.RemoteExecResponse
	execErr     error
	agentResp   wire.RemoteAgentResponse
	agentErr    error
	attachResp  wire.AttachRequestResult
	attachErr   error
	reviewResp  wire.ReviewAnswer
	reviewErr   error
	// 跨机文件传输桩。
	putResp     wire.RemoteFilePutResponse
	putErr      error
	readContent []byte
	readResp    wire.RemoteFileReadResponse
	readErr     error
	// 本机路径入口：桩只记「走了哪一条、给了哪个本机路径」，字节由 RelayLink 自己读盘，
	// 那一段的真实行为归 remote_file_test.go 的端到端用例，不在这里造。
	putFromBytes int64
	putFromErr   error
	readToAbs    string
	readToBytes  int64
	readToErr    error
	actionResp   wire.ActionToolResponse
	actionErr    error

	// 捕获透传入参，断言 machine/command/prompt/agent/timeout 正确到达发起方。
	gotTarget     string
	gotCommand    string
	gotPrompt     string
	gotAgent      string
	gotWorkdir    string
	gotTimeout    time.Duration
	gotAttachKind string
	gotAttachMode string
	gotAttachRoot string
	gotReview     wire.ReviewRequest
	listCalls     int
	// 捕获文件传输透传入参。
	gotSessionID    string
	gotPath         string
	gotPutContent   []byte
	gotSourcePath   string
	gotDestPath     string
	gotActionMethod string
	gotActionArgs   json.RawMessage
	actionCalls     int
	gotResultData   []byte
	gotResultSchema string
	gotResultSHA    string
	gotResultSize   int64
	resultUploadErr error
}

func helloLine(sid, key string) string {
	hello := map[string]any{"sessionId": sid}
	if key != "" {
		hello["sessionKey"] = key
	}
	b, _ := json.Marshal(map[string]any{"kiteHello": hello})
	return string(b) + "\n"
}

// readMCPReply 读一行响应；连接被对端关闭返回 ("", false)。
func readMCPReply(t *testing.T, c net.Conn) (string, bool) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReaderSize(c, 64*1024).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", false
	}
	return strings.TrimSpace(line), true
}

func installEgressGuard(t *testing.T, sessionID string) {
	t.Helper()
	pool := secretmem.NewUnlocked(1 << 20)
	key := bytes.Repeat([]byte{7}, 32)
	g, err := secretguard.New(secretguard.Options{Pool: pool, Key: key, PersistLowEntropy: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Add(sessionID, "sr_egress", []byte(egressValue)); err != nil {
		t.Fatal(err)
	}
	installSecretEgress(g, nil)
	t.Cleanup(func() { installSecretEgress(nil, nil) })
}

// listedLocalTools 走真实的 tools/list 序列化路径，返回名称 → 线上 JSON 里的 annotations。
// 序列化后再检查，才能证明转换（共享定义 → 本地工具）没有把声明丢掉。
// warmRemoteCatalog 跑完会话起来前的那次预取：握手只读缓存，列工具前先让缓存就位（生产里由 onSpawn 触发）。
func warmRemoteCatalog(srv *mcpServer, ctx context.Context) {
	for _, done := range srv.startRemoteCatalog(mcpSessionIDFrom(ctx), mcpToolProfileFrom(ctx)) {
		<-done
	}
}

func listedLocalTools(t *testing.T, srv *mcpServer, ctx context.Context) map[string]map[string]any {
	t.Helper()
	warmRemoteCatalog(srv, ctx)
	raw, err := json.Marshal(srv.toolsListResult(ctx))
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Tools []struct {
			Name        string         `json:"name"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]map[string]any, len(result.Tools))
	for _, tool := range result.Tools {
		out[tool.Name] = tool.Annotations
	}
	return out
}

func (m *mockDelegate) RemoteList(context.Context) (wire.RemoteListResponse, error) {
	m.listCalls++
	return m.listResp, m.listErr
}

func (m *mockDelegate) RemoteExec(_ context.Context, target, command, workdir string, timeout time.Duration) (wire.RemoteExecResponse, error) {
	m.gotTarget, m.gotCommand, m.gotWorkdir, m.gotTimeout = target, command, workdir, timeout
	return m.execResp, m.execErr
}

func (m *mockDelegate) RemoteAgent(_ context.Context, target, prompt, agent, workdir string) (wire.RemoteAgentResponse, error) {
	m.gotTarget, m.gotPrompt, m.gotAgent, m.gotWorkdir = target, prompt, agent, workdir
	return m.agentResp, m.agentErr
}

func (m *mockDelegate) RequestAttach(_ context.Context, target, mode, kind, root, _, _ string) (wire.AttachRequestResult, error) {
	m.gotTarget, m.gotAttachMode, m.gotAttachKind, m.gotAttachRoot = target, mode, kind, root
	return m.attachResp, m.attachErr
}

func (m *mockDelegate) RequestReview(_ context.Context, req wire.ReviewRequest) (wire.ReviewAnswer, error) {
	m.gotReview = req
	return m.reviewResp, m.reviewErr
}

func (m *mockDelegate) RemotePutFile(_ context.Context, sessionID, target, path string, content []byte) (wire.RemoteFilePutResponse, error) {
	m.gotSessionID, m.gotTarget, m.gotPath, m.gotPutContent = sessionID, target, path, content
	return m.putResp, m.putErr
}

func (m *mockDelegate) RemotePutFileFrom(_ context.Context, sessionID, target, path, sourcePath string) (wire.RemoteFilePutResponse, int64, error) {
	m.gotSessionID, m.gotTarget, m.gotPath, m.gotSourcePath = sessionID, target, path, sourcePath
	return m.putResp, m.putFromBytes, m.putFromErr
}

func (m *mockDelegate) RemoteReadFile(_ context.Context, sessionID, target, path string) ([]byte, wire.RemoteFileReadResponse, error) {
	m.gotSessionID, m.gotTarget, m.gotPath = sessionID, target, path
	return m.readContent, m.readResp, m.readErr
}

func (m *mockDelegate) RemoteReadFileTo(_ context.Context, sessionID, target, path, destPath string) (wire.RemoteFileReadResponse, string, int64, error) {
	m.gotSessionID, m.gotTarget, m.gotPath, m.gotDestPath = sessionID, target, path, destPath
	return m.readResp, m.readToAbs, m.readToBytes, m.readToErr
}

// KeepServingPort 记下保留声明，回测试预设的下落。
func (m *mockDelegate) KeepServingPort(sessionID string, port int) keepServingOutcome {
	m.gotSessionID = sessionID
	m.keepPorts = append(m.keepPorts, port)
	return m.keepOutcome
}

// AskToShowDebugPage 记下这次转告：测试只需要它不报错。
func (m *mockDelegate) AskToShowDebugPage(_ context.Context, sessionID string, req wire.DebugTunnelRequest) (wire.DebugTunnelRequestResult, error) {
	m.gotSessionID = sessionID
	m.askReq = req
	return m.askRes, m.askErr
}

func (m *mockDelegate) ActionCall(
	_ context.Context,
	sessionID, method string,
	arguments json.RawMessage,
) (wire.ActionToolResponse, error) {
	m.actionCalls++
	m.gotSessionID = sessionID
	m.gotActionMethod = method
	m.gotActionArgs = append(json.RawMessage(nil), arguments...)
	return m.actionResp, m.actionErr
}

func (m *mockDelegate) UploadActionResult(
	_ context.Context,
	_, _, schema, sha string,
	size int64,
	_ string,
	data []byte,
) error {
	m.gotResultSchema = schema
	m.gotResultSHA = sha
	m.gotResultSize = size
	m.gotResultData = append([]byte(nil), data...)
	return m.resultUploadErr
}

// realCLIDaemonBin 给真机门一个 kite-daemon 二进制当 MCP 桥。
// 真机门只使用执行器预编译的二进制。
func realCLIDaemonBin(ctx context.Context, t *testing.T, dir string) string {
	t.Helper()
	if bin := os.Getenv("KITE_REAL_CLI_DAEMON_BIN"); bin != "" {
		if info, err := os.Stat(bin); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			t.Fatalf("KITE_REAL_CLI_DAEMON_BIN is not an executable file: %T", err)
		}
		return bin
	}
	t.Fatalf("真机门不在本机编译：把 KITE_REAL_CLI_DAEMON_BIN 指向执行器编好的 kite-daemon（或测试二进制的包装），见 docs/conventions/verification.md 真机门一节")
	return ""
}
