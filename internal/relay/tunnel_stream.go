package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// ── 调试隧道的传输层──
//
// 本文件只做一件事：把「一条隧道 + 一个 streamId」包装成一个 **net.Conn**。
// 这个选择是整条链路的杠杆——拿到 net.Conn 之后，P2 的公网承载可以直接把它交给
// httputil.ReverseProxy 的 Transport.DialContext，于是 HTTP/1.1、分块传输、
// WebSocket 升级（HMR 热更新走的就是它）全部由标准库负责，relay 侧一行协议解析都不用写。
//
// 隧道的生命周期、owner 守门、短期凭据与端口策略在 P2；这里只保证字节**不丢、不乱序、
// 收得干净**。

const (
	// tunnelChunkBytes 是搬字节时的分片上限。分片是为了不撞 relay/daemon 的单帧读上限
	// （PTY 子流那条 16 MB 护栏同样罩着隧道帧），也让背压的粒度细一些。
	tunnelChunkBytes       = 128 << 10
	tunnelStreamRecvBuffer = 64
	tunnelStreamInboxMax   = 8 << 20
)

// errTunnelGone 表示这条隧道已经不在了（用户关闭 / 凭据到期 / daemon 断线）。
var errTunnelGone = errors.New("relay: 调试隧道已关闭")

// tunnelStreamHub 持有所有活着的隧道与它们的流。
//
// 它不知道「谁有权访问这条隧道」——那是 P2 的门。它只知道 tunnelId 落在哪台机器的哪个端口上，
// 以及每条流的收发两端。
type tunnelStreamHub struct {
	mu      sync.Mutex
	tunnels map[string]*tunnelEntry
	nextID  uint32
	log     *zap.Logger
	// send 把一条已编码的隧道帧发给某机器的 daemon。抽成字段是为了让传输层能在没有真实
	// WebSocket 的情况下被完整测试——测试替身照样走同一条代码路径。
	send, sendEgress func(machineID string, frame []byte) bool
	// meter 记调试页搬过的字节。nil = 不计量（单测里的裸 hub）。
	// 归属键见 traffic_debug_tunnel.go：按「机器 × 端口」而不是按隧道 id。
	meter *TrafficMeter
}

// tunnelEntry 是一条已开通的隧道：它绑在哪台机器的哪个端口上，以及当前所有的流。
type tunnelEntry struct {
	machineID string
	port      uint16
	streams   map[uint32]*tunnelStream
}

func newTunnelStreamHub(log *zap.Logger, send func(string, []byte) bool, meter *TrafficMeter) *tunnelStreamHub {
	return &tunnelStreamHub{
		tunnels: map[string]*tunnelEntry{},
		log:     log,
		send:    send,
		meter:   meter,
	}
}

// countDown 记一段「调试页 → 用户浏览器」的字节（下行）。
//
// 口径与 PTY 那条路不同：PTY 记的是**会话逻辑流量**（不乘 web 订阅者数，用户多开一个浏览器看同一个
// 终端不该被重复计费）；隧道是**一对一的 HTTP 代理**，搬多少就是多少，按实际中转字节记。
func (h *tunnelStreamHub) countDown(machineID string, port uint16, n int) {
	if h.meter == nil {
		return
	}
	if key := debugTrafficKey(machineID, port); key != "" {
		h.meter.AddDown(key, machineID, n)
	}
}

// countUp 记一段「用户浏览器 → 调试页」的字节（上行）。
func (h *tunnelStreamHub) countUp(machineID string, port uint16, n int) {
	if h.meter == nil {
		return
	}
	if key := debugTrafficKey(machineID, port); key != "" {
		h.meter.AddUp(key, machineID, n)
	}
}

// Register 登记一条隧道（P2 在签发凭据时调用）。重复登记同一 id 视为更新目标。
func (h *tunnelStreamHub) Register(tunnelID, machineID string, port uint16) {
	if strings.HasPrefix(tunnelID, wire.MCPEgressTunnelPrefix) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.tunnels[tunnelID]; ok {
		e.machineID, e.port = machineID, port
		return
	}
	h.tunnels[tunnelID] = &tunnelEntry{machineID: machineID, port: port, streams: map[uint32]*tunnelStream{}}
}

// Target 返回一条隧道的落点（机器 + 端口）。
func (h *tunnelStreamHub) Target(tunnelID string) (machineID string, port uint16, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.tunnels[tunnelID]
	if !ok {
		return "", 0, false
	}
	return e.machineID, e.port, true
}

// Close 关掉整条隧道：所有流一次性收干净，之后再来的帧一律丢弃。
// 用户点关闭、凭据到期、daemon 断线三条路都走这里。
func (h *tunnelStreamHub) Close(tunnelID string, reason byte) {
	h.mu.Lock()
	e, ok := h.tunnels[tunnelID]
	if !ok {
		h.mu.Unlock()
		return
	}
	delete(h.tunnels, tunnelID)
	streams := make([]*tunnelStream, 0, len(e.streams))
	for _, s := range e.streams {
		streams = append(streams, s)
	}
	h.mu.Unlock()
	for _, s := range streams {
		s.shutdown(reason, false) // 隧道整条没了，不必再逐流回 close 帧
	}
}

// CloseMachine 关掉某台机器名下的全部隧道（daemon 断线时调用）。
func (h *tunnelStreamHub) CloseMachine(machineID string) {
	h.mu.Lock()
	var ids []string
	for id, e := range h.tunnels {
		if e.machineID == machineID {
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.Close(id, wire.TunnelCloseGone)
	}
}

// Dial 在一条隧道上开一条新流，并把它作为 net.Conn 交出去。
//
// 它只负责把 open 帧发给 daemon 就立即返回——不等 daemon 回「连上了」。理由是 HTTP 语义
// 本身就能表达失败：daemon 连不上本机端口会立刻回一条 close(refused)，这条流上的 Read
// 随即返回错误，反向代理把它变成 502 并由壳页面说人话。等一个额外的确认往返只会让每条
// 资源请求都多一个 RTT，而一个网页会并发拉几十条。
func (h *tunnelStreamHub) Dial(ctx context.Context, tunnelID string) (net.Conn, error) {
	h.mu.Lock()
	e, ok := h.tunnels[tunnelID]
	if !ok {
		h.mu.Unlock()
		return nil, errTunnelGone
	}
	s := h.newStreamLocked(tunnelID, e)
	h.mu.Unlock()
	if !h.send(s.machineID, wire.EncodeTunnelOpen(tunnelID, s.streamID, s.port)) {
		s.shutdown(wire.TunnelCloseGone, false)
		return nil, fmt.Errorf("relay: 这台机器现在收不了隧道开流请求")
	}
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			_ = s.SetDeadline(deadline)
		}
	}
	return s, nil
}

var errMCPEgressOffline = errors.New("MCP egress connection unavailable")

func (h *tunnelStreamHub) DialEgress(ctx context.Context, machineID, host string, port uint16) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tunnelID := wire.MCPEgressTunnelPrefix + machineID
	h.mu.Lock()
	entry := h.tunnels[tunnelID]
	if entry == nil {
		entry = &tunnelEntry{machineID: machineID, streams: make(map[uint32]*tunnelStream)}
		h.tunnels[tunnelID] = entry
	}
	s := h.newStreamLocked(tunnelID, entry)
	h.mu.Unlock()
	frame := wire.EncodeTunnelEgressOpen(tunnelID, s.streamID, host, port)
	if frame == nil || !s.sendFrame(frame) {
		s.shutdown(wire.TunnelCloseGone, false)
		return nil, errMCPEgressOffline
	}
	// The HTTP transport owns request deadlines. Leave this stream reusable.
	return s, nil
}

func (h *tunnelStreamHub) newStreamLocked(tunnelID string, e *tunnelEntry) *tunnelStream {
	h.nextID++
	sid := h.nextID
	s := &tunnelStream{
		hub:       h,
		tunnelID:  tunnelID,
		machineID: e.machineID,
		port:      e.port,
		streamID:  sid,
		recv:      make(chan []byte, tunnelStreamRecvBuffer),
		inboxWake: make(chan struct{}, 1),
		closed:    make(chan struct{}),
	}
	e.streams[sid] = s
	go s.runInbox()
	return s
}

func (s *tunnelStream) sendFrame(frame []byte) bool {
	if strings.HasPrefix(s.tunnelID, wire.MCPEgressTunnelPrefix) {
		return s.hub.sendEgress != nil && s.hub.sendEgress(s.machineID, frame)
	}
	return s.hub.send(s.machineID, frame)
}

// OnDaemonFrame 处理一条来自 daemon 的隧道帧。返回 false 表示这条帧没有归属（隧道或流已经没了），
// 调用方据此回一条 close 让 daemon 也收掉自己那一侧，避免半开连接。
func (h *tunnelStreamHub) OnDaemonFrame(machineID string, frame []byte) bool {
	typ, tunnelID, streamID, err := wire.TunnelRoute(frame)
	if err != nil || tunnelID == "" {
		return false
	}
	h.mu.Lock()
	e, ok := h.tunnels[tunnelID]
	// 来源机器必须与这条隧道登记的机器一致：否则另一台机器可以往别人的隧道里灌字节。
	if !ok || e.machineID != machineID {
		h.mu.Unlock()
		return false
	}
	s, ok := e.streams[streamID]
	h.mu.Unlock()
	if !ok {
		return false
	}

	switch typ {
	case wire.BinTunnelData:
		_, _, data, derr := wire.DecodeTunnelData(frame)
		if derr != nil {
			return false
		}
		// DecodeTunnelData 是零拷贝切片，而这段字节要跨 goroutine 交给 Read——必须拷。
		buf := make([]byte, len(data))
		copy(buf, data)
		// 计量在这里而不是在 Read 里：这是字节从 daemon 到达的唯一入口，Read 会因 pending
		// 分多次读同一段，在那里记会重复计。
		if s.port != 0 {
			h.countDown(machineID, s.port, len(buf))
		}
		if s.deliver(buf) {
			return true
		}
		s.mu.Lock()
		congested := s.inboxCongested
		s.mu.Unlock()
		// 超限已由该流回拥塞帧，无需再回一个 gone。
		return congested
	case wire.BinTunnelClose:
		_, _, reason, derr := wire.DecodeTunnelClose(frame)
		if derr != nil {
			reason = wire.TunnelCloseUpstream
		}
		s.shutdown(reason, false)
		return true
	default: // open 只由 relay 发起，daemon 发过来即非法
		return false
	}
}

// drop 把一条流从登记表里摘掉。
func (h *tunnelStreamHub) drop(tunnelID string, streamID uint32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.tunnels[tunnelID]; ok {
		delete(e.streams, streamID)
	}
}

// tunnelStream 是一条隧道流，实现 net.Conn。
type tunnelStream struct {
	hub       *tunnelStreamHub
	tunnelID  string
	machineID string
	// port 是这条流落在机器上的哪个端口。计量归属按「机器 × 端口」，所以流自己要记得住
	// ——隧道关掉之后 entry 就没了，而最后一段字节可能还在路上。
	port     uint16
	streamID uint32

	recv chan []byte
	// pending 是上一次 Read 没读完的残余（Read 的调用方给多大 buf 就读多少）。
	pending []byte

	closeOnce sync.Once
	closed    chan struct{}

	mu             sync.Mutex
	inbox          [][]byte
	inboxBytes     int // 尚未被 Read 消费的字节，包含 recv 和 pending
	inboxCongested bool
	inboxWake      chan struct{}
	reason         byte
	rdlDeadl       time.Time
	wrDeadl        time.Time
}

// deliver 把字节交给本流的暂存，由 runInbox 推给读端。
func (s *tunnelStream) deliver(b []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closed:
		return false
	default:
	}
	if s.inboxCongested {
		return false
	}
	if s.inboxBytes+len(b) > tunnelStreamInboxMax {
		s.inboxCongested = true
		go s.shutdown(wire.TunnelCloseCongested, true)
		return false
	}
	if len(b) > 0 {
		s.inbox = append(s.inbox, b)
		s.inboxBytes += len(b)
		s.wakeInbox()
	}
	return true
}

func (s *tunnelStream) wakeInbox() {
	select {
	case s.inboxWake <- struct{}{}:
	default:
	}
}

func (s *tunnelStream) runInbox() {
	for {
		select {
		case <-s.closed:
			return
		case <-s.inboxWake:
		}
		s.mu.Lock()
		for len(s.inbox) > 0 && len(s.recv) < cap(s.recv) {
			s.recv <- s.popInbox()
		}
		s.mu.Unlock()
	}
}

// popInbox is called with s.mu held and the inbox nonempty.
func (s *tunnelStream) popInbox() []byte {
	b := s.inbox[0]
	s.inbox[0] = nil
	s.inbox = s.inbox[1:]
	return b
}

// shutdown 收掉这条流。notifyPeer 决定要不要给 daemon 回一条 close 帧
// （对端主动关的、或整条隧道没了的，就不必再回）。
func (s *tunnelStream) shutdown(reason byte, notifyPeer bool) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		if s.inboxCongested {
			reason, notifyPeer = wire.TunnelCloseCongested, true
		}
		s.reason = reason
		close(s.closed)
		s.mu.Unlock()
		s.hub.drop(s.tunnelID, s.streamID)
		if notifyPeer {
			s.sendFrame(wire.EncodeTunnelClose(s.tunnelID, s.streamID, reason))
		}
	})
}

// Read 实现 net.Conn。流被对端正常关闭时返回 io.EOF；其它收尾原因返回可读的错误。
func (s *tunnelStream) Read(p []byte) (int, error) {
	if len(s.pending) > 0 {
		return s.readChunk(p, s.pending)
	}
	var timeout <-chan time.Time
	s.mu.Lock()
	dl := s.rdlDeadl
	s.mu.Unlock()
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case b := <-s.recv:
		s.wakeInbox()
		return s.readChunk(p, b)
	case <-s.closed:
		// 收流前已收到的字节仍按顺序交付。
		s.mu.Lock()
		var b []byte
		select {
		case b = <-s.recv:
		default:
			if len(s.inbox) > 0 {
				b = s.popInbox()
			}
		}
		s.mu.Unlock()
		if b != nil {
			return s.readChunk(p, b)
		}
		return 0, s.closeErr()
	case <-timeout:
		return 0, os.ErrDeadlineExceeded
	}
}

func (s *tunnelStream) readChunk(p, b []byte) (int, error) {
	n := copy(p, b)
	s.pending = b[n:]
	if len(s.pending) == 0 {
		s.pending = nil
	}
	s.mu.Lock()
	s.inboxBytes -= n
	s.mu.Unlock()
	return n, nil
}

// Write 实现 net.Conn：按 tunnelChunkBytes 分片发给 daemon。
// 任一片入队失败（连接没了或背压等待超时）即收掉这条流——不假装写成功。
func (s *tunnelStream) Write(p []byte) (int, error) {
	select {
	case <-s.closed:
		return 0, s.closeErr()
	default:
	}
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > tunnelChunkBytes {
			chunk = chunk[:tunnelChunkBytes]
		}
		if !s.sendFrame(wire.EncodeTunnelData(s.tunnelID, s.streamID, chunk)) {
			s.shutdown(wire.TunnelCloseCongested, false)
			return written, s.closeErr()
		}
		// 发出去了才计——没发出去的字节不该记到用户账上。
		if s.port != 0 {
			s.hub.countUp(s.machineID, s.port, len(chunk))
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

// Close 实现 net.Conn：幂等，并告诉 daemon 收掉它那一侧。
func (s *tunnelStream) Close() error {
	s.shutdown(wire.TunnelCloseNormal, true)
	return nil
}

func (s *tunnelStream) closeErr() error {
	s.mu.Lock()
	reason := s.reason
	s.mu.Unlock()
	if reason == wire.TunnelCloseNormal {
		return io.EOF
	}
	return &tunnelClosedError{Reason: reason}
}

type tunnelClosedError struct{ Reason byte }

func (e *tunnelClosedError) Is(target error) bool {
	return e.Reason == wire.TunnelCloseGone && target == errTunnelGone
}

func (e *tunnelClosedError) Error() string {
	switch e.Reason {
	case wire.TunnelCloseRefused:
		return agenttext.T(agenttext.ZH, "mcp.tunnel.error.refused", nil)
	case wire.TunnelCloseGone:
		return errTunnelGone.Error()
	case wire.TunnelCloseCongested:
		return agenttext.T(agenttext.ZH, "mcp.tunnel.error.congested", nil)
	default:
		return agenttext.T(agenttext.ZH, "mcp.tunnel.error.upstream", nil)
	}
}

func (s *tunnelStream) LocalAddr() net.Addr  { return tunnelAddr(s.tunnelID) }
func (s *tunnelStream) RemoteAddr() net.Addr { return tunnelAddr(s.tunnelID) }

func (s *tunnelStream) SetDeadline(t time.Time) error {
	_ = s.SetReadDeadline(t)
	return s.SetWriteDeadline(t)
}

func (s *tunnelStream) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.rdlDeadl = t
	s.mu.Unlock()
	return nil
}

func (s *tunnelStream) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	s.wrDeadl = t
	s.mu.Unlock()
	return nil
}

// tunnelAddr 让 net.Conn 的地址有个可读的名字（日志与标准库错误信息里会出现）。
type tunnelAddr string

func (a tunnelAddr) Network() string { return "kite-tunnel" }
func (a tunnelAddr) String() string  { return string(a) }
