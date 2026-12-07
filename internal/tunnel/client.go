// Package tunnel 是调试隧道的本机那一侧。
//
// 它独立成包不是为了分层好看，是为了**测试能走真实路径**：relay 侧的端到端回归
// 可以直接 import 它，把「relay 流管理 ↔ 本机客户端 ↔ 真实 TCP 服务」拼成一条真链路，
// 而不是在测试里另写一个长得像 daemon 的替身——那种替身证明不了产品代码是对的。
package tunnel

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 调试隧道的本机那一侧 ──
//
// relay 说「为这条隧道开一条流，连到本机 5173」，daemon 就在**本机回环**上建一条 TCP，
// 之后两边搬字节。
//
// 红线：**只出不进**。这里从头到尾没有一个 Listen——daemon 依旧只有出站连接，宿主机不
// 因为调试隧道多出任何一个入站口（回归里用 check_host 同一探针把这条钉住）。
// 调试开流固定拨本机回环端口。MCP 开流只接受专用隧道上的主机与端口，经本机
// 开关和地址规则核对后才拨号；中转负责服务归属及已确认目的集合。

const (
	// dialTimeout 是连本机端口的等待上限。本机回环连不上通常是瞬时的（没起进程 /
	// 端口写错），不值得久等——尽快回一条 refused，让网页那边立刻看到人话。
	dialTimeout = 3 * time.Second
	// upstreamRecvBuffer 是单条流的入向缓冲条数（relay→本机方向）。
	upstreamRecvBuffer = 64
	// DeliverWait 是入向缓冲满时的等待上界，超过即收掉这一条流。
	DeliverWait = 30 * time.Second
	// readChunk 是从本机端口读字节的缓冲大小，与 relay 侧的分片上限同量级。
	readChunk = 128 << 10
)

// streamKey 唯一标识一条流。
type streamKey struct {
	tunnelID string
	streamID uint32
}

// Client 管理本机这一侧的全部隧道流。
type Client struct {
	mu      sync.Mutex
	streams map[streamKey]*upstream
	send    func([]byte) bool
	log     *zap.Logger
	// allowPort 判断这个端口是否允许被打开。P1 先恒放行、由 relay 侧把关；
	// 机器策略那道闸在 P2 接进来（判据 C4：调试 MCP 只能申请不能自开）。
	allowPort func(uint16) bool
	// dial 可在测试里替换成一个不碰真实网络的替身；产品路径恒为拨回环。
	dial   func(port uint16) (net.Conn, error)
	egress func(context.Context, string, uint16) (net.Conn, error)
}

type ClientOption func(*Client)

func WithEgress(dial func(context.Context, string, uint16) (net.Conn, error)) ClientOption {
	return func(c *Client) { c.egress = dial }
}

func NewClient(log *zap.Logger, send func([]byte) bool, options ...ClientOption) *Client {
	c := &Client{
		streams:   map[streamKey]*upstream{},
		send:      send,
		log:       log,
		allowPort: func(uint16) bool { return true },
		dial:      dialLoopback,
	}
	for _, option := range options {
		option(c)
	}
	return c
}

// dialLoopback 拨本机回环上的一个端口。地址由 daemon 自己拼，relay 只能影响端口号。
func dialLoopback(port uint16) (net.Conn, error) {
	return net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), dialTimeout)
}

// OnFrame 处理一条来自 relay 的隧道帧。
func (c *Client) OnFrame(frame []byte) {
	typ, tunnelID, streamID, err := wire.TunnelRoute(frame)
	if err != nil || tunnelID == "" {
		c.log.Debug("丢弃非法隧道帧")
		return
	}
	key := streamKey{tunnelID: tunnelID, streamID: streamID}

	switch typ {
	case wire.BinTunnelOpen:
		if strings.HasPrefix(tunnelID, wire.MCPEgressTunnelPrefix) {
			c.send(wire.EncodeTunnelClose(tunnelID, streamID, wire.TunnelCloseDenied))
			return
		}
		_, _, port, derr := wire.DecodeTunnelOpen(frame)
		if derr != nil {
			return
		}
		c.open(key, port)
	case wire.BinTunnelEgressOpen:
		_, _, host, port, decodeErr := wire.DecodeTunnelEgressOpen(frame)
		if decodeErr != nil || !strings.HasPrefix(tunnelID, wire.MCPEgressTunnelPrefix) || tunnelID == wire.MCPEgressTunnelPrefix {
			c.send(wire.EncodeTunnelClose(tunnelID, streamID, wire.TunnelCloseDenied))
			return
		}
		c.openEgress(key, host, port)
	case wire.BinTunnelData:
		_, _, data, derr := wire.DecodeTunnelData(frame)
		if derr != nil {
			return
		}
		c.mu.Lock()
		up, ok := c.streams[key]
		c.mu.Unlock()
		if !ok {
			// 流已经收掉了，但 relay 还在发——回一条 close 让它也别等了。
			c.send(wire.EncodeTunnelClose(key.tunnelID, key.streamID, wire.TunnelCloseGone))
			return
		}
		// 零拷贝切片跨 goroutine 用必须拷。
		buf := make([]byte, len(data))
		copy(buf, data)
		up.deliver(buf)
	case wire.BinTunnelClose:
		c.mu.Lock()
		up, ok := c.streams[key]
		c.mu.Unlock()
		if ok {
			up.shutdown(false)
		}
	}
}

// open 登记并拨号。**登记是同步的**：relay 发完 open 会立刻发第一段请求字节，
// 若登记放到拨号完成之后，那几帧就会落到「找不到流」的分支上被丢掉。
func (c *Client) open(key streamKey, port uint16) {
	if !c.allowPort(port) {
		c.send(wire.EncodeTunnelClose(key.tunnelID, key.streamID, wire.TunnelCloseRefused))
		return
	}
	c.openStream(key, func(context.Context) (net.Conn, byte) {
		conn, err := c.dial(port)
		if err != nil {
			c.log.Debug("调试隧道连不上本机端口", zap.Uint16("port", port), zap.Error(err))
			return nil, wire.TunnelCloseRefused
		}
		return conn, wire.TunnelCloseNormal
	})
}

func (c *Client) openEgress(key streamKey, host string, port uint16) {
	log := func(reason byte) {
		c.log.Info("MCP machine egress", zap.String("host", host), zap.Uint16("port", port), zap.Uint8("result", reason))
	}
	if c.egress == nil {
		log(wire.TunnelCloseDisabled)
		c.send(wire.EncodeTunnelClose(key.tunnelID, key.streamID, wire.TunnelCloseDisabled))
		return
	}
	c.openStream(key, func(ctx context.Context) (net.Conn, byte) {
		conn, err := c.egress(ctx, host, port)
		reason := wire.TunnelCloseNormal
		switch {
		case errors.Is(err, errEgressDenied):
			reason = wire.TunnelCloseDenied
		case err != nil:
			reason = wire.TunnelCloseRefused
		}
		log(reason)
		return conn, reason
	})
}

func (c *Client) openStream(key streamKey, dial func(context.Context) (net.Conn, byte)) {
	ctx, cancel := context.WithCancel(context.Background())
	up := &upstream{
		client: c, key: key, cancel: cancel,
		recv: make(chan []byte, upstreamRecvBuffer), closed: make(chan struct{}),
	}
	c.mu.Lock()
	if _, exists := c.streams[key]; exists {
		c.mu.Unlock()
		cancel()
		return
	}
	c.streams[key] = up
	c.mu.Unlock()

	go func() {
		conn, reason := dial(ctx)
		if conn == nil {
			up.finish(reason, true)
			return
		}
		up.attach(conn)
	}()
}

// CloseAll 收掉全部流（连接断开时调用）。
func (c *Client) CloseAll() {
	c.mu.Lock()
	ups := make([]*upstream, 0, len(c.streams))
	for _, up := range c.streams {
		ups = append(ups, up)
	}
	c.mu.Unlock()
	for _, up := range ups {
		up.shutdown(false)
	}
}

// drop 注销一条流。
func (c *Client) drop(key streamKey) {
	c.mu.Lock()
	delete(c.streams, key)
	c.mu.Unlock()
}

// StreamCount 报告当前活着的流数（测试与观测用）。
func (c *Client) StreamCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.streams)
}

// upstream 是本机这一侧的一条流：一头是本机 TCP，另一头是 relay。
type upstream struct {
	client *Client
	key    streamKey
	recv   chan []byte

	mu     sync.Mutex
	conn   net.Conn
	cancel context.CancelFunc

	closeOnce sync.Once
	closed    chan struct{}
}

// deliver 把 relay 来的一段字节排进队列。满则等——不丢字节，压力回传给 relay。
func (u *upstream) deliver(b []byte) {
	timer := time.NewTimer(DeliverWait)
	defer timer.Stop()
	select {
	case <-u.closed:
	case u.recv <- b:
	case <-timer.C:
		u.client.log.Warn("调试隧道本机侧写不动，收掉该流",
			zap.String("tunnel", u.key.tunnelID), zap.Uint32("stream", u.key.streamID))
		u.finish(wire.TunnelCloseCongested, true)
	}
}

// attach 拨号成功后接上本机连接，起两条搬运协程。
func (u *upstream) attach(conn net.Conn) {
	u.mu.Lock()
	select {
	case <-u.closed:
		u.mu.Unlock()
		_ = conn.Close() // 拨号期间流已被收掉：别留一条没人管的 TCP
		return
	default:
	}
	u.conn = conn
	u.mu.Unlock()

	// 本机 → relay
	go func() {
		buf := make([]byte, readChunk)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if !u.client.send(wire.EncodeTunnelData(u.key.tunnelID, u.key.streamID, buf[:n])) {
					u.finish(wire.TunnelCloseCongested, false)
					return
				}
			}
			if err != nil {
				// 本机那侧读到头或出错：正常收尾也是「上游结束」，由 relay 侧按 HTTP 语义处理。
				u.finish(wire.TunnelCloseUpstream, true)
				return
			}
		}
	}()

	// relay → 本机
	go func() {
		for {
			select {
			case <-u.closed:
				return
			case b := <-u.recv:
				if _, err := conn.Write(b); err != nil {
					u.finish(wire.TunnelCloseUpstream, true)
					return
				}
			}
		}
	}()
}

// finish 收掉这条流，并按需告诉 relay。
func (u *upstream) finish(reason byte, notifyPeer bool) {
	u.closeOnce.Do(func() {
		close(u.closed)
		u.cancel()
		u.mu.Lock()
		conn := u.conn
		u.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		u.client.drop(u.key)
		if notifyPeer {
			u.client.send(wire.EncodeTunnelClose(u.key.tunnelID, u.key.streamID, reason))
		}
	})
}

// shutdown 是「对端要求关」的入口：不再回 close 帧，避免两侧互相回帧。
func (u *upstream) shutdown(notifyPeer bool) {
	u.finish(wire.TunnelCloseNormal, notifyPeer)
}
