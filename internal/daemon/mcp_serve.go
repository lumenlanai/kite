package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 此文件处理 Kite MCP 服务的本机传输。
//
// 在本机 unix socket 上服务 MCP JSON-RPC（newline-delimited）。红线：
//   - **day0 零入站口**——只 listen 本机 unix socket，绝不开公网 / TCP 入站 HTTP。
//   - **仅本用户可连**——socket 文件 0600（+ 父目录 0700），别的用户连不上，防跨用户伪造调用。
//   - relay 根据连接登记的身份确定 originActor。MCP 传输只转发请求。
//
// MCP 客户端（claude/codex 真 TUI）**自己 spawn** `kite-daemon mcp-stdio --socket <path>` 子进程走 stdio，
// 该桥把 stdin/stdout 与本 socket 双向对拷（见 mcp_stdio.go）——故本 socket 上跑的就是裸 JSON-RPC 行。

// mcpEndpoint 是运行中的本机 MCP socket 端点：持有 socket 路径供注入配置引用，ctx 取消时清理。
type mcpEndpoint struct {
	socketPath string
	socketDir  string
	listener   net.Listener
	log        *zap.Logger
	// identities 是本端点核对 hello 用的会话身份凭据表；supervisor 起会话时在同一张表里签发密钥。
	identities *mcpIdentityRegistry
}

// mcpUnixSocketPathMaxBytes 取所有受支持 Unix 平台中最小的 sockaddr_un.sun_path 可用长度：
// Darwin 的 sun_path 是 104 bytes，pathname socket 还需尾部 NUL，因此路径最多 103 bytes。
// 即使 Linux 可容纳更长路径，也统一按 103 限制，确保同一配置在 macOS runner / 真机可用。
const mcpUnixSocketPathMaxBytes = 103

// mcpSocketPath 为本 daemon 准备短且唯一的 MCP unix socket 路径及其私有父目录。
//
// 不能直接把 socket 放进 XDG_RUNTIME_DIR/TMPDIR：macOS 的这些目录常是很长的 /var/folders/...，
// 再叠加测试名或 socket 文件名就会在 bind 时以 EINVAL 失败。这里依次尝试 XDG_RUNTIME_DIR、
// os.TempDir() 和固定短基址 /tmp；每次都原子创建 0700 唯一子目录，socket 使用短文件名，并在返回
// 前按字节验证 Darwin 的 103-byte 上限。返回的 socketDir 只由调用方持有，关停时可安全整目录清理。
func mcpSocketPath() (socketPath, socketDir string, err error) {
	bases := []string{
		strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")),
		os.TempDir(),
		"/tmp",
	}
	seen := make(map[string]struct{}, len(bases))
	var attempts []error
	for _, base := range bases {
		if base == "" {
			continue
		}
		absoluteBase, absErr := filepath.Abs(base)
		if absErr != nil {
			attempts = append(attempts, fmt.Errorf("解析候选目录 %q: %w", base, absErr))
			continue
		}
		absoluteBase = filepath.Clean(absoluteBase)
		if _, duplicate := seen[absoluteBase]; duplicate {
			continue
		}
		seen[absoluteBase] = struct{}{}

		dir, mkdirErr := os.MkdirTemp(absoluteBase, "kite-mcp-")
		if mkdirErr != nil {
			attempts = append(attempts, fmt.Errorf("在 %q 创建私有目录: %w", absoluteBase, mkdirErr))
			continue
		}
		if chmodErr := os.Chmod(dir, 0o700); chmodErr != nil {
			_ = os.Remove(dir)
			attempts = append(attempts, fmt.Errorf("收紧私有目录 %q 权限: %w", dir, chmodErr))
			continue
		}

		path := filepath.Join(dir, "m.sock")
		if len([]byte(path)) > mcpUnixSocketPathMaxBytes {
			_ = os.Remove(dir)
			attempts = append(attempts, fmt.Errorf(
				"候选 socket 路径为 %d bytes，超过 %d-byte 上限: %q",
				len([]byte(path)), mcpUnixSocketPathMaxBytes, path,
			))
			continue
		}
		return path, dir, nil
	}
	return "", "", fmt.Errorf("无法创建安全且足够短的 MCP socket 路径: %w", errors.Join(attempts...))
}

// startMCPEndpoint 起本机 MCP socket 端点（best-effort）：listen unix socket、收紧 0600 权限、
// 起 accept 循环（每连接一路 JSON-RPC 服务）；ctx 取消时关 listener + 删 socket 文件。
// del 是跨机委派发起方（RelayLink）。返回端点（socketPath 供注入），失败返回 error（调用方降级不注入）。
func startMCPEndpoint(ctx context.Context, del remoteDelegate, log *zap.Logger) (*mcpEndpoint, error) {
	if log == nil {
		log = zap.NewNop()
	}
	path, socketDir, err := mcpSocketPath()
	if err != nil {
		return nil, fmt.Errorf("解析 MCP socket 路径失败: %w", err)
	}

	lc := &net.ListenConfig{}
	ln, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		_ = os.Remove(path)
		_ = os.Remove(socketDir)
		return nil, fmt.Errorf("监听 MCP unix socket 失败: %w", err)
	}
	// 收紧到仅本用户可连（0600）：父目录已 0700，双保险防跨用户伪造调用（红线：仅本用户）。
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(path)
		_ = os.Remove(socketDir)
		return nil, fmt.Errorf("收紧 MCP socket 权限失败: %w", err)
	}

	srv := newMCPServer(del, log)
	if host, ok := del.(interface{ daemonPluginsRef() *daemonPluginSet }); ok {
		srv.plugins = host.daemonPluginsRef()
	}
	ep := &mcpEndpoint{socketPath: path, socketDir: socketDir, listener: ln, log: log, identities: srv.identities}

	// ctx 取消：关 listener（accept 立即返回 err）+ 删 socket 文件，不留残留。
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		_ = os.Remove(path)
		_ = os.Remove(socketDir)
	}()

	go ep.acceptLoop(ctx, srv)
	log.Info("kite MCP server 已就绪（本机 unix socket）", zap.String("socket", path))
	return ep, nil
}

// acceptLoop 接受本机连接，每条连接起一路 JSON-RPC 服务 goroutine。ctx 取消 / listener 关闭即退出。
func (ep *mcpEndpoint) acceptLoop(ctx context.Context, srv *mcpServer) {
	for {
		conn, err := ep.listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done(): // 正常关停
			default:
				ep.log.Debug("MCP socket accept 结束", zap.Error(err))
			}
			return
		}
		go serveMCPConn(ctx, conn, srv)
	}
}

// serveMCPConn 在一条本机连接上跑 newline-delimited JSON-RPC 循环。
//
// 读循环将消息交给各自的 goroutine，让耗时请求等待期间仍能读取取消通知。
// 响应经带缓冲的 channel 交给单个写协程，避免并发写入交错。
//
// 如果第一行是桥发来的 Kite 握手，例如 {"kiteHello":{"sessionId":…,"sessionKey":…}}，先消费该行：
// 核对会话密钥（及对端进程树，见 mcp_identity.go）通过后把发起会话 id 绑进 ctx（供 request_review
// 锚定会话），不回响应；核对不过回一条错误并断开。非 hello 首行按普通 JSON-RPC 处理（手连客户端只能用
// 不依赖会话身份的工具，所有按会话授权的工具都会因「无会话上下文」拒绝）。
func serveMCPConn(ctx context.Context, conn net.Conn, srv *mcpServer) {
	acceptedAt := time.Now()
	connCtx, cancelConn := context.WithCancel(ctx)
	inflight := newMCPInflight()
	type outboundResponse struct {
		body []byte
		list *mcpIdentity
		// listed is the session whose tools/list response this is ("" for anything else).
		listed string
	}
	out := make(chan outboundResponse, mcpConnResponseQueue)
	writerDone := make(chan struct{})
	// A catalog that arrives before this connection's first tools/list response is flushed is
	// announced right after that flush; whichever side swaps the flag sends the one list_changed.
	// Both flags belong to the connection: another connection of the same identity listing first
	// does not consume this one's notice.
	var listChangePending, connListed atomic.Bool
	var handlers sync.WaitGroup

	// 单写协程：所有响应都从这里出去，故并发处理不会把两条响应交错进同一行。
	go func() {
		defer close(writerDone)
		w := bufio.NewWriter(conn)
		writeLine := func(body []byte) bool {
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_, err := w.Write(body)
			if err == nil {
				err = w.WriteByte('\n')
			}
			if err == nil {
				err = w.Flush()
			}
			if err != nil {
				_ = conn.Close()
				cancelConn()
				return false
			}
			return true
		}
		for msg := range out {
			if !writeLine(msg.body) {
				return
			}
			if msg.list != nil && msg.list.toolsListedAt.CompareAndSwap(0, time.Now().UnixNano()) {
				if msg.list.toolsListReady != nil {
					close(msg.list.toolsListReady)
				}
				if srv.log != nil {
					srv.log.Info("MCP tools listed for the first time", zap.String("session", msg.list.sessionID),
						zap.Duration("sinceConnect", time.Since(acceptedAt)), zap.Int("responseBytes", len(msg.body)))
				}
				if r := msg.list.registry; r != nil && r.onListed != nil {
					go r.onListed(msg.list)
				}
			}
			if msg.listed != "" {
				if !connListed.Load() {
					connListed.Store(true)
					if listChangePending.Swap(false) && !writeLine([]byte(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)) {
						return
					}
				}
				// The handshake read only what was cached; now that the list is out, read the
				// catalogs that were missing or expired (an arriving one sends list_changed).
				go srv.prefetchRemoteCatalog(msg.listed)
			}
		}
	}()

	// emit 把一条响应交给单写协程；连接已收尾则丢弃（不阻塞在途处理 goroutine）。
	emit := func(resp []byte) {
		select {
		case out <- outboundResponse{body: resp}:
		case <-connCtx.Done():
		}
	}

	gracefulEOF := false
	var removeServiceEmitter func()
	defer func() {
		// 读侧结束后先给在途调用一个**有界**排空窗口：桥在客户端关 stdin 时会半关入站
		// （见 pumpBridge），此时已经算完的末条响应必须还写得出去，不能被立刻掐断。
		handlersDone := make(chan struct{})
		go func() { handlers.Wait(); close(handlersDone) }()
		if gracefulEOF {
			timer := time.NewTimer(mcpConnDrainGrace)
			select {
			case <-handlersDone:
			case <-timer.C:
			case <-connCtx.Done():
			}
			timer.Stop()
		}
		// 收尾：取消全部在途调用（登记表清空，不泄漏 goroutine，也不让 relay 侧等待器空等），
		// 等处理 goroutine 全部退出后才关响应通道——此后不会再有人往 out 写。
		cancelConn()
		if removeServiceEmitter != nil {
			removeServiceEmitter()
		}
		inflight.cancelAll()
		<-handlersDone
		close(out)
		timer := time.NewTimer(mcpConnDrainGrace)
		select {
		case <-writerDone:
		case <-timer.C: // 对端不再收：不无限等，关连接让写协程立即失败退出
		}
		timer.Stop()
		_ = conn.Close()
	}()

	r := bufio.NewReaderSize(conn, 64*1024)
	// msgBase 是派给每条消息的基准 ctx（hello 后带上发起会话 id）。**只有读循环这一个 goroutine 读写它**，
	// connCtx 本身始终指向那个可取消的连接级 ctx，不被重新赋值——否则并发处理侧读 connCtx 会撞数据竞争。
	msgBase := daemonext.WithToolsChangedNotifier(connCtx, emit)
	first := true
	// 首行必须在 mcpFirstLineTimeout 内到：身份核对会占着读循环，不能让一条只连不说话的连接无限挂住它。
	_ = conn.SetReadDeadline(time.Now().Add(mcpFirstLineTimeout))
	for {
		line, err := readMCPLine(r)
		if err != nil {
			if errors.Is(err, errMCPMessageTooLarge) {
				resp, _ := srv.encode(nil, nil, &rpcError{
					Code: rpcErrInvalidParams, Message: "result_too_large",
				})
				emit(resp)
				continue
			}
			gracefulEOF = errors.Is(err, io.EOF)
			return // EOF / 连接关闭 / 行超长：结束本连接（桥退出即到此）
		}
		if len(strings.TrimSpace(string(line))) == 0 {
			continue // 空行跳过（JSON-RPC 消息间可能有空行）
		}
		if first {
			first = false
			_ = conn.SetReadDeadline(time.Time{})
			// 本机插件可用首行请求取值，连接在一问一答后关闭。
			if srv.plugins.serveSocketAsk(srv, conn, r, line, acceptedAt) {
				return
			}
			// tui-event 钩子交正文（汇流 KY-D）：一问一答即收尾。
			if ask, ok := readInterjectPull(line); ok {
				srv.serveInterjectPull(conn, ask, acceptedAt)
				return
			}
			// 授权钩子等答复：接住就保持连接到放手为止。
			if ask, ok := parsePermissionAsk(line); ok {
				srv.servePermission(conn, ask, acceptedAt)
				return
			}
			if ask, ok := parseTUIEventAsk(line); ok {
				srv.serveTUIEvent(conn, ask, acceptedAt)
				return
			}
			if ask, ok := parseToolSignalAsk(line); ok {
				srv.serveToolSignal(conn, ask, acceptedAt)
				return
			}
			// OpenCode 2.x 插件桥保持连接，直到对端关闭。
			if ask, ok := parseTUIBridgeAsk(line); ok {
				srv.serveTUIBridge(conn, r, ask, acceptedAt)
				return
			}
			if ask, ok := parseAppMCPCredentialAsk(line); ok {
				// 生态连接桥单独取凭据，避免经智能体进程传递。
				// 调用号在 argv 里可见，不能当凭证：必须同时出示这次调用的身份密钥，
				// 且对端在该调用的进程树内（牵线 SEC-MCPID）。验不过一律当「没有凭据」，不多说一个字。
				if _, err := srv.identities.verifyAt(ask.call, ask.key, conn, acceptedAt); err != nil {
					srv.log.Warn("拒绝向未验证身份的连接交付生态连接凭据", zap.String("claimedCall", ask.call))
					emit(encodeAppMCPCredentialReply(appMCPCredential{}, false))
					return
				}
				credential, found := appMCPCredentials.lookup(ask.call, ask.server)
				if ask.refresh {
					credential, found = appMCPCredential{}, false
					if refresher, ok := srv.del.(appMCPCredentialRefresher); ok {
						refreshCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
						credential, found = refresher.refreshAppMCPCredential(refreshCtx, ask.call, ask.server)
						cancel()
					}
					// The identity may have ended while the relay lookup was in flight.
					if _, err := srv.identities.verifyAt(ask.call, ask.key, conn, acceptedAt); err != nil {
						credential, found = appMCPCredential{}, false
					}
				}
				emit(encodeAppMCPCredentialReply(credential, found))
				return // 一问一答即收尾：这条连接不承载别的东西
			}
			if hello, ok := parseMCPHelloFull(line); ok {
				// 自报会话 id 必须出示该会话的一次性密钥才绑定（牵线 SEC-MCPID）：
				// 不带、不符、会话已结束一律拒绝并断开，绝不回落成「信任自报」。
				// 工具档以 daemon 起会话 / 调用时登记的为准，hello 自报的不一致就拒：
				// 否则拿着收窄档身份的进程省掉 toolProfile 就能换成完整工具面。
				profile := hello.toolProfile
				var boundIdent *mcpIdentity
				if hello.sessionID != "" {
					verified, err := srv.identities.verifyHello(hello, conn, acceptedAt)
					if err != nil {
						srv.log.Warn("拒绝绑定 MCP 连接的会话身份",
							zap.String("claimedSession", hello.sessionID),
							zap.Bool("keyPresented", hello.sessionKey != ""))
						resp, _ := srv.encode(nil, nil, &rpcError{
							Code: rpcErrInternal, Message: mcpIdentityRejection,
						})
						emit(resp)
						return
					}
					profile = verified.profile
					boundIdent = verified
					verified.liveConns.Add(1)
					defer verified.liveConns.Add(-1)
					removeServiceEmitter = srv.mcpServices.addEmitter(hello.sessionID, func() {
						listChangePending.Store(true)
						if connListed.Load() && listChangePending.Swap(false) {
							daemonext.NotifyToolsChanged(daemonext.WithToolsChangedNotifier(connCtx, emit))
						}
					})
					srv.log.Debug("MCP 连接已绑定会话", zap.String("session", hello.sessionID))
				}
				msgBase = withMCPIdentity(withMCPToolProfile(withMCPSessionID(msgBase, hello.sessionID), profile), boundIdent)
				continue // hello 是连接元数据，非 JSON-RPC 消息：不回响应
			}
		}
		// 取消通知在读循环里就地处理：它存在的意义就是「插队叫停别的调用」，
		// 排到工作队列后面等就等于没有。
		if id, ok := parseMCPCancelled(line); ok {
			inflight.cancel(id)
			continue
		}
		msgCtx := msgBase
		// 匿名连接（没发 hello，或 hello 没带会话）只能 initialize / ping / tools/list：
		// tools/call 一律要已验证的会话身份或一次性调用身份（牵线 SEC-MCPID），
		// 机器级工具（remote_shell / remote_agent / list_machines …）也不例外。
		if mcpSessionIDFrom(msgCtx) == "" && isMCPToolsCall(line) {
			srv.log.Warn("拒绝匿名 MCP 连接的工具调用")
			if id, ok := requestIDForCancel(line); ok {
				resp, _ := srv.encode(json.RawMessage(id), nil, &rpcError{
					Code: rpcErrInternal, Message: mcpAnonymousRejection,
				})
				emit(resp)
			}
			continue
		}
		if !inflight.reserve() {
			// 在途消息已达连接上限：诚实回一条错误，不静默丢、也不无上限起 goroutine。
			if id, ok := requestIDForCancel(line); ok {
				resp, _ := srv.encode(json.RawMessage(id), nil, &rpcError{
					Code: rpcErrInternal, Message: "too many concurrent requests on this connection",
				})
				emit(resp)
			}
			continue
		}
		handlers.Add(1)
		go func(line []byte, msgCtx context.Context) {
			defer handlers.Done()
			defer inflight.release()
			// 有 id 的请求登记进取消表，让 notifications/cancelled 能真的取消它。
			if id, ok := requestIDForCancel(line); ok {
				callCtx, cancelCall := context.WithCancel(msgCtx)
				inflight.add(id, cancelCall)
				defer func() {
					inflight.remove(id)
					cancelCall()
				}()
				msgCtx = callCtx
			}
			resp, respond := srv.handleMessage(msgCtx, line)
			if !respond {
				return // 通知：无响应
			}
			var listed *mcpIdentity
			listedSession := ""
			if sessionID := mcpSessionIDFrom(msgCtx); sessionID != "" && bytes.Contains(line, []byte(`tools/list`)) {
				var request rpcRequest
				if json.Unmarshal(line, &request) == nil && request.Method == "tools/list" {
					listedSession = sessionID
				}
			}
			if ident := mcpIdentityFrom(msgCtx); ident != nil && listedSession != "" && ident.toolsListedAt.Load() == 0 {
				listed = ident
				if delay := time.Duration(mcpToolsListDelayForTest.Load()); delay > 0 {
					timer := time.NewTimer(delay)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-msgCtx.Done():
						return
					}
				}
			}
			select {
			case out <- outboundResponse{body: resp, list: listed, listed: listedSession}:
			case <-connCtx.Done():
			}
		}(line, msgCtx)
	}
}

// Keep the response delay at zero outside tests so tool discovery can complete immediately.
var mcpToolsListDelayForTest atomic.Int64

// mcpFirstLineTimeout 是首行时限（变量只为让测试能缩短它）。
var mcpFirstLineTimeout = mcpFirstLineTimeoutDefault

const (
	// mcpFirstLineTimeoutDefault 是一条新连接送出首行（hello / 取凭据 / 第一条消息）的时限。
	mcpFirstLineTimeoutDefault = 10 * time.Second
	// mcpConnResponseQueue 是单写协程的响应缓冲深度：够吸收一阵并发完成，又不会把大响应堆在内存里。
	mcpConnResponseQueue = 32
	// mcpConnMaxInflight 是单连接在途消息上限。socket 只有本用户可连，这道闸不是防外人，
	// 而是防某个客户端 bug 把 goroutine 打爆；撞上限的请求诚实回错误、连接照常可用。
	mcpConnMaxInflight = 64
	// mcpConnDrainGrace 是收尾时的**有界**排空窗口（写出已算完的末条响应 / 等写协程退出）。
	// 读到 EOF 未必意味着对端走了：桥在客户端关 stdin 时只半关入站方向，仍在收响应（见 pumpBridge）。
	// 但对端要是真走了，在途调用就没有等下去的价值——窗口一到即取消，绝不为一条没人要的响应
	// 把 relay 侧的等待器继续挂着。
	mcpConnDrainGrace = 2 * time.Second
)

// mcpInflight 是连接级「JSON-RPC 请求 id → 取消函数」登记表 + 在途计数。
// 连接收尾必须 cancelAll，否则被客户端遗弃的调用会一直占着 relay 侧的等待器。
type mcpInflight struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	active  int
	closed  bool
}

func newMCPInflight() *mcpInflight {
	return &mcpInflight{cancels: make(map[string]context.CancelFunc)}
}

// reserve 占一个在途名额；已达上限或连接已收尾返回 false。
func (i *mcpInflight) reserve() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed || i.active >= mcpConnMaxInflight {
		return false
	}
	i.active++
	return true
}

func (i *mcpInflight) release() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.active > 0 {
		i.active--
	}
}

// add 登记一个可取消的在途请求。连接已收尾时立即取消（不留悬挂调用）。
func (i *mcpInflight) add(id string, cancel context.CancelFunc) {
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		cancel()
		return
	}
	// 同 id 重复在途（客户端不该这么干）：先取消旧的，登记表只保留最新一条。
	if prev, ok := i.cancels[id]; ok {
		defer prev()
	}
	i.cancels[id] = cancel
	i.mu.Unlock()
}

func (i *mcpInflight) remove(id string) {
	i.mu.Lock()
	delete(i.cancels, id)
	i.mu.Unlock()
}

// cancel 取消指定 id 的在途调用（未在途 = 无事发生，取消通知天然可能晚到）。
func (i *mcpInflight) cancel(id string) {
	i.mu.Lock()
	cancel := i.cancels[id]
	delete(i.cancels, id)
	i.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelAll 连接收尾时清空登记表并取消全部在途调用。
func (i *mcpInflight) cancelAll() {
	i.mu.Lock()
	i.closed = true
	pending := make([]context.CancelFunc, 0, len(i.cancels))
	for id, cancel := range i.cancels {
		pending = append(pending, cancel)
		delete(i.cancels, id)
	}
	i.mu.Unlock()
	for _, cancel := range pending {
		cancel()
	}
}

// requestIDForCancel 取一条 JSON-RPC 消息的规范化请求 id（通知 / 无 id / null → false）。
// 规范化用 json.Compact：同一个 id 在请求与取消通知里可能带不同空白，压紧后才比得上。
func requestIDForCancel(line []byte) (string, bool) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(line, &msg) != nil {
		return "", false
	}
	if strings.HasPrefix(msg.Method, "notifications/") {
		return "", false
	}
	return canonicalRPCID(msg.ID)
}

func canonicalRPCID(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err != nil {
		return "", false
	}
	return buf.String(), true
}

// isMCPToolsCall 判一条消息是否 tools/call 请求。
func isMCPToolsCall(line []byte) bool {
	var msg struct {
		Method string `json:"method"`
	}
	return json.Unmarshal(line, &msg) == nil && msg.Method == "tools/call"
}

// parseMCPCancelled 判一条消息是否 MCP 取消通知（`notifications/cancelled`，params.requestId 指名
// 要取消的在途请求）。非取消通知 / 无 requestId → false。
func parseMCPCancelled(line []byte) (string, bool) {
	var msg struct {
		Method string `json:"method"`
		Params struct {
			RequestID json.RawMessage `json:"requestId"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &msg) != nil || msg.Method != "notifications/cancelled" {
		return "", false
	}
	return canonicalRPCID(msg.Params.RequestID)
}

// mcpHello 是桥发来的 hello 行的全部内容。sessionKey 是该会话启动时 daemon 交给桥的一次性密钥，
// 只用来比对，不进日志、不保存。
type mcpHello struct {
	sessionID   string
	toolProfile string
	sessionKey  string
}

func parseMCPHelloFull(line []byte) (mcpHello, bool) {
	var h struct {
		KiteHello *struct {
			SessionID   string `json:"sessionId"`
			ToolProfile string `json:"toolProfile"`
			SessionKey  string `json:"sessionKey"`
		} `json:"kiteHello"`
	}
	if err := json.Unmarshal(line, &h); err != nil || h.KiteHello == nil {
		return mcpHello{}, false
	}
	return mcpHello{
		sessionID:   strings.TrimSpace(h.KiteHello.SessionID),
		toolProfile: strings.TrimSpace(h.KiteHello.ToolProfile),
		sessionKey:  strings.TrimSpace(h.KiteHello.SessionKey),
	}, true
}

// mcpSessionKey 是连接级发起会话 id 的 ctx key（仅本文件与 mcp_server.go 读写）。
type mcpSessionKey struct{}

// withMCPSessionID 把发起会话 id 绑进 ctx（hello 后本连接所有 tools/call 可见）。
func withMCPSessionID(ctx context.Context, sid string) context.Context {
	if sid == "" {
		return ctx
	}
	return context.WithValue(ctx, mcpSessionKey{}, sid)
}

// mcpSessionIDFrom 取 ctx 里绑定的发起会话 id（无 hello / 空 → ""）。
func mcpSessionIDFrom(ctx context.Context) string {
	sid, _ := ctx.Value(mcpSessionKey{}).(string)
	return sid
}

// mcpIdentityKey 是连接 hello 时核对通过的那份会话身份凭据的 ctx key。密钥交付只认这一份：
// 会话被续接、重新签发后，旧连接上的调用拿不到新凭据名下的值。
type mcpIdentityKey struct{}

func withMCPIdentity(ctx context.Context, ident *mcpIdentity) context.Context {
	if ident == nil {
		return ctx
	}
	return context.WithValue(ctx, mcpIdentityKey{}, ident)
}

// mcpIdentityFrom 取连接绑定的会话身份凭据（匿名连接 / 测试直调为 nil）。
func mcpIdentityFrom(ctx context.Context) *mcpIdentity {
	ident, _ := ctx.Value(mcpIdentityKey{}).(*mcpIdentity)
	return ident
}

func withMCPToolProfile(ctx context.Context, profile string) context.Context {
	return sessiontools.WithMCPToolProfile(ctx, profile)
}

func mcpToolProfileFrom(ctx context.Context) string {
	return sessiontools.McpToolProfileFrom(ctx)
}

// mcpMaxLineBytes 单条 JSON-RPC 消息上限。结构化 result 的契约默认硬顶是 64 MiB；
// JSON-RPC + WorkReport 信封另留 64 KiB（relay 入库前仍会把非 result 投影收紧到 48 KiB）。
// 真实 socket 入口必须大于结果正文硬顶，否则 relay 的默认契约不可达。
const mcpMaxLineBytes = int(wire.DefaultActionResultMaxBytes) + (64 << 10)

var errMCPMessageTooLarge = errors.New("kite MCP message too large")

// readMCPLine 读一条以 '\n' 分隔的消息（不含换行）。超过 mcpMaxLineBytes 即报错断连（防滥用）。
func readMCPLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if err == nil {
			// 去掉行尾 '\n'（及可能的 '\r'）。
			buf = buf[:len(buf)-1]
			if n := len(buf); n > 0 && buf[n-1] == '\r' {
				buf = buf[:n-1]
			}
			if len(buf) > mcpMaxLineBytes {
				return nil, fmt.Errorf("%w: 上限 %d 字节", errMCPMessageTooLarge, mcpMaxLineBytes)
			}
			return buf, nil
		}
		if len(buf) > mcpMaxLineBytes {
			drainMCPLine(r)
			return nil, fmt.Errorf("%w: 上限 %d 字节", errMCPMessageTooLarge, mcpMaxLineBytes)
		}
		if err == bufio.ErrBufferFull {
			continue // 行比 bufio 缓冲长：继续拼接
		}
		return nil, err // io.EOF 等：连接结束
	}
}

func drainMCPLine(r *bufio.Reader) {
	for {
		_, err := r.ReadSlice('\n')
		if err == nil || err != bufio.ErrBufferFull {
			return
		}
	}
}
