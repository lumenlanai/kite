package daemon

// codex_appserver.go —— codex 对话的官方结构化接口承载（规格 YN）。
//
// 每个 codex 对话一个 `codex app-server --listen unix://<sock>`：daemon 用 JSON-RPC 收发，终端用
// `codex resume <threadId> --remote unix://<sock>` 挂到同一条线程上。忙闲、送达、排队、打断一律以这里
// 收到的协议事件为准，不读屏、不往输入框里送字。
//
// 服务端请求（授权、提问…）codex 同时发给所有挂在线程上的连接：终端照常显示，网页同时出卡。
// 用户在哪边答都行，先答的那一份生效，另一边随 serverRequest/resolved 收起（0.161.0、0.167.0 实测）。
// daemon 只转交用户在网页上的作答（respond），从不替用户做决定。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/wire"
)

const (
	// codexAppServerMinVersion：终端 --remote 挂接要求 0.161.0 起（0.158–0.160.1 报
	// `invalid paginated history lineage`，规格 F13）。
	codexAppServerMinVersion   = wire.CodexAppServerMinVersion
	codexAppServerStartTimeout = 20 * time.Second
	codexAppServerCallTimeout  = 20 * time.Second
	// unix 套接字路径上限：macOS 104 字节、Linux 108 字节（含结尾 NUL）。
	codexAppServerSockPathMax = 100
	// 单帧上限：thread/read、命令输出可能很大；超出就断开，由重连流程核对。
	codexAppServerReadLimit  = 64 << 20
	codexAppServerStderrTail = 16 << 10
)

var (
	errCodexAppServerClosed = errors.New("codex app-server connection closed")
	// errCodexRequestNotSent：请求没写出去（连接在写之前已断，或写失败）。只有它能证明对端没收到。
	errCodexRequestNotSent  = errors.New("codex app-server request not sent")
	errCodexUpgradeRequired = errors.New(wire.SessionErrCodexUpgradeRequired)
)

type codexUpgradeError struct{ Version string }

func (e *codexUpgradeError) Error() string {
	return fmt.Sprintf("codex %s < %s", e.Version, codexAppServerMinVersion)
}
func (e *codexUpgradeError) Is(target error) bool { return target == errCodexUpgradeRequired }

// codexRPCError 是 JSON-RPC 错误原样。-32600 是 codex 对「状态不对」（如没有可 steer 的轮）的回码。
type codexRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *codexRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("codex app-server error %d: %s", e.Code, e.Message)
}

const (
	codexRPCInvalidRequest = -32600
	codexRPCMethodNotFound = -32601
	codexRPCInvalidParams  = -32602
)

func codexRPCErrorCode(err error) int {
	var rpcErr *codexRPCError
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return 0
}

type codexRPCMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *codexRPCError  `json:"error,omitempty"`
}

// codexRPC 是 app-server 套接字上的一条 WebSocket 连接（一帧一条 JSON-RPC 消息）。
// 通知按到达顺序在读协程里同步回调，调用方据此维护状态机；回调里不得阻塞在本连接的调用上。
type codexRPC struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[string]chan codexRPCMessage
	closed  chan struct{}
	once    sync.Once
	err     error

	onNotify  func(method string, params json.RawMessage)
	onRequest func(method string, id, params json.RawMessage)
}

func dialCodexAppServer(ctx context.Context, sock string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}
	conn, resp, err := dialer.DialContext(ctx, "ws://localhost/", nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(codexAppServerReadLimit)
	return conn, nil
}

func newCodexRPC(conn *websocket.Conn, onNotify func(string, json.RawMessage), onRequest func(string, json.RawMessage, json.RawMessage)) *codexRPC {
	return &codexRPC{conn: conn, pending: map[string]chan codexRPCMessage{}, closed: make(chan struct{}), onNotify: onNotify, onRequest: onRequest}
}

// serve 独占读端直到连接断开。
func (c *codexRPC) serve() {
	defer c.shutdown(errCodexAppServerClosed)
	for {
		typ, data, err := c.conn.ReadMessage()
		if err != nil {
			c.shutdown(fmt.Errorf("%w: %v", errCodexAppServerClosed, err))
			return
		}
		if typ != websocket.TextMessage && typ != websocket.BinaryMessage {
			continue
		}
		var msg codexRPCMessage
		if json.Unmarshal(data, &msg) != nil {
			continue // 认不出的帧不影响其它消息；协议层的错误由调用方的超时兜住
		}
		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			if c.onRequest != nil {
				c.onRequest(msg.Method, msg.ID, msg.Params)
			}
		case msg.Method != "":
			if c.onNotify != nil {
				c.onNotify(msg.Method, msg.Params)
			}
		case len(msg.ID) > 0:
			key := codexRPCIDKey(msg.ID)
			c.mu.Lock()
			ch := c.pending[key]
			delete(c.pending, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
	}
}

func codexRPCIDKey(raw json.RawMessage) string {
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.FormatInt(n, 10)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func (c *codexRPC) shutdown(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.closed)
		_ = c.conn.Close()
	})
}

func (c *codexRPC) done() <-chan struct{} { return c.closed }

func (c *codexRPC) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.closed:
		return errCodexAppServerClosed
	default:
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.conn.WriteMessage(websocket.TextMessage, data)
}

// call 发一个请求并等响应。errCodexRequestNotSent 说明请求没写出去；errCodexAppServerClosed 说明
// 写出去之后连接断了，请求可能已经到达对端：需要「只送一次」的调用方按 clientUserMessageId 核对，不能直接重发。
func (c *codexRPC) call(ctx context.Context, method string, params, out any) error {
	id := c.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan codexRPCMessage, 1)
	c.mu.Lock()
	select {
	case <-c.closed:
		c.mu.Unlock()
		return errCodexRequestNotSent
	default:
	}
	c.pending[key] = ch
	c.mu.Unlock()
	drop := func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		drop()
		return fmt.Errorf("%w: %v", errCodexRequestNotSent, err)
	}
	select {
	case msg := <-ch:
		if msg.Error != nil {
			return msg.Error
		}
		if out == nil || len(msg.Result) == 0 || string(msg.Result) == "null" {
			return nil
		}
		if err := json.Unmarshal(msg.Result, out); err != nil {
			return fmt.Errorf("decode codex %s response: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		drop()
		return ctx.Err()
	case <-c.closed:
		drop()
		return errCodexAppServerClosed
	}
}

// respond 回一个服务端请求（id 原样带回）。写出去之后对端可能已经被终端那边先答了：
// 以 serverRequest/resolved 与条目结局为准，这里只报有没有写出去。
func (c *codexRPC) respond(id json.RawMessage, result any) error {
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result}); err != nil {
		return fmt.Errorf("%w: %v", errCodexRequestNotSent, err)
	}
	return nil
}

func (c *codexRPC) notify(method string, params any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	return c.write(msg)
}

// codexAppServerSockPath 为一个对话选套接字路径：放在系统临时目录下按用户隔离、权限 0700 的子目录里
// （套接字不占磁盘，进程退出即可丢弃）；文件名取对话编号的摘要，保证 macOS 104 字节上限之内。
func codexAppServerSockPath(sessionID string) (string, error) {
	// codex 只认「只有当前用户能进」的套接字目录，否则拒绝监听（socket directory is not private to the current user）。
	dir, err := codexPrivateSockDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(sessionID))
	path := filepath.Join(dir, hex.EncodeToString(sum[:8])+".sock")
	if len(path) > codexAppServerSockPathMax {
		return "", fmt.Errorf("codex app-server socket path too long (%d bytes)", len(path))
	}
	return path, nil
}

// codexCLIVersion 读 `codex --version` 的版本号（`codex-cli 0.167.0` → `0.167.0`）。
func codexCLIVersion(ctx context.Context, bin string, prefix []string, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := agentExecCmd(ctx, bin, append(append([]string(nil), prefix...), "--version"))
	cmd.Dir = dir
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return parseCodexCLIVersion(string(out))
}

func parseCodexCLIVersion(out string) (string, error) {
	for _, field := range strings.Fields(out) {
		v := strings.TrimPrefix(field, "v")
		if semver.IsValid("v" + v) {
			return v, nil
		}
	}
	return "", fmt.Errorf("unrecognized codex version output %q", strings.TrimSpace(out))
}

func parseCodexUserAgentVersion(ua string) string {
	for field := range strings.FieldsSeq(ua) {
		_, suffix, _ := strings.Cut(field, "/")
		version, _ := parseCodexCLIVersion(suffix)
		return version
	}
	return ""
}

func codexVersionSupportsAppServer(version string) bool {
	// 预发布号按正式版算：0.168.0-alpha.1 已具备 0.161.0 的能力。
	if i := strings.IndexAny(version, "-+"); i >= 0 {
		version = version[:i]
	}
	return semver.IsValid("v"+version) && semver.Compare("v"+version, "v"+codexAppServerMinVersion) >= 0
}

// codexTailBuffer 只留最后一段 stderr，供启动失败时附进错误（app-server 长期驻留，不能无限增长）。
type codexTailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *codexTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - codexAppServerStderrTail; over > 0 {
		b.buf = append([]byte(nil), b.buf[over:]...)
	}
	return len(p), nil
}

func (b *codexTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(bytes.TrimSpace(b.buf))
}

// codexAppServerProc 是一把 app-server 进程加上 daemon 到它的那条连接。
type codexAppServerProc struct {
	cmd     *exec.Cmd
	rpc     *codexRPC
	exited  chan struct{}
	stderr  *codexTailBuffer
	version string
}

type codexAppServerLaunch struct {
	Bin string
	// Prefix 是受管运行时的入口参数（如 node 起 codex.js 时的脚本路径），与终端那一把同源。
	Prefix            []string
	Args              []string // 位于 `app-server --listen …` 之后的参数（-c 覆盖、--enable/--disable）
	Env               []string
	Dir               string
	Sock              string
	VersionUnverified bool // daemon 没读到 --version，握手后补判。
	// OnStart 在 app-server 进程刚起、还没握手时调用（起会话与断线重起都会调）：
	// 它拉起的 MCP 桥是它的子孙，MCP 会话身份的进程树根要指向它。
	OnStart func(pid int)
}

func (l codexAppServerLaunch) argv() []string {
	argv := append([]string(nil), l.Prefix...)
	argv = append(argv, "app-server", "--listen", "unix://"+l.Sock)
	return append(argv, l.Args...)
}

// startCodexAppServer 起进程、等套接字、连上并完成 initialize 握手。失败时进程已被收掉。
func startCodexAppServer(ctx context.Context, l codexAppServerLaunch, onNotify func(string, json.RawMessage), onRequest func(string, json.RawMessage, json.RawMessage)) (*codexAppServerProc, error) {
	_ = os.Remove(l.Sock) // 上一把留下的套接字文件：新进程会重新绑定
	cmd := agentExecCmd(context.Background(), l.Bin, l.argv())
	cmd.Dir = l.Dir
	cmd.Env = l.Env
	stderr := &codexTailBuffer{}
	cmd.Stderr = stderr
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if l.OnStart != nil {
		l.OnStart(cmd.Process.Pid)
	}
	proc := &codexAppServerProc{cmd: cmd, exited: make(chan struct{}), stderr: stderr}
	go func() {
		_ = cmd.Wait()
		close(proc.exited)
	}()
	fail := func(err error) (*codexAppServerProc, error) {
		proc.kill()
		if tail := stderr.String(); tail != "" {
			return nil, fmt.Errorf("%w (%s)", err, truncateACPRunes(tail, 300))
		}
		return nil, err
	}
	if err := connectCodexAppServer(ctx, proc, l.Sock, onNotify, onRequest); err != nil {
		return fail(err)
	}
	return proc, nil
}

// connectCodexAppServer 等 app-server 打开套接字、连上并完成 initialize 握手（进程由调用方起）。
func connectCodexAppServer(ctx context.Context, proc *codexAppServerProc, sock string, onNotify func(string, json.RawMessage), onRequest func(string, json.RawMessage, json.RawMessage)) error {
	deadline := time.Now().Add(codexAppServerStartTimeout)
	var conn *websocket.Conn
	for {
		select {
		case <-proc.exited:
			return errors.New("codex app-server exited during startup")
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if _, err := os.Stat(sock); err == nil {
			dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			c, derr := dialCodexAppServer(dialCtx, sock)
			cancel()
			if derr == nil {
				conn = c
				break
			}
		}
		if time.Now().After(deadline) {
			return errors.New("codex app-server did not open its socket in time")
		}
		time.Sleep(50 * time.Millisecond) // poll-ok: 进程退出与 ctx 是主信号；套接字文件出现没有可订阅的通知
	}
	proc.rpc = newCodexRPC(conn, onNotify, onRequest)
	go proc.rpc.serve()
	callCtx, cancel := context.WithTimeout(ctx, codexAppServerCallTimeout)
	defer cancel()
	initParams := map[string]any{
		"clientInfo":   map[string]any{"name": "kite-daemon", "title": "Kite", "version": buildOptions.Version},
		"capabilities": map[string]any{"experimentalApi": true},
	}
	var result json.RawMessage
	if err := proc.rpc.call(callCtx, "initialize", initParams, &result); err != nil {
		return fmt.Errorf("codex app-server initialize: %w", err)
	}
	var resp struct {
		UserAgent string `json:"userAgent"`
	}
	_ = json.Unmarshal(result, &resp)
	proc.version = parseCodexUserAgentVersion(resp.UserAgent)
	if err := proc.rpc.notify("initialized", nil); err != nil {
		return fmt.Errorf("codex app-server initialized: %w", err)
	}
	return nil
}

// kill 收掉 app-server 整个进程组（它起的 MCP 服务、命令一并结束）并断开连接。可重复调用。
func (p *codexAppServerProc) kill() {
	if p == nil {
		return
	}
	if p.rpc != nil {
		p.rpc.shutdown(errCodexAppServerClosed)
	}
	if p.cmd != nil && p.cmd.Process != nil {
		killProcGroup(p.cmd)
	}
}

func (p *codexAppServerProc) logFields() []zap.Field {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	return []zap.Field{zap.Int("appServerPid", p.cmd.Process.Pid)}
}
