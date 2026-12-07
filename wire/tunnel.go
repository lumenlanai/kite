package wire

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strings"
)

// ── 调试隧道子流──
//
// 把工作机上一个本机 HTTP 端口的字节，经**既有的** daemon→relay 出站长连带到 relay，
// 宿主机零新增入站口。设计沿用 binary.go 那条二进制子流的既定纪律：
//
//   - 紧凑二进制帧走 websocket.BinaryMessage，与 JSON 控制面（TextMessage）分流；
//   - 帧头自带路由键（这里是 tunnelId + streamId），**relay 解头后复用与 PTY 完全一致的
//     owner 守门 / scope / audit 路由**——安全闸一个不少；
//   - 能力位可协商，两端任一不声明即结构化拒绝开隧道，**不炸连接、不影响既有路径**。
//
// 与 PTY 子流的**关键差异**：PTY 是状态序列，队列满时丢中间帧、靠 seq 缺口重拉快照自愈；
// 隧道是字节流，**丢一个字节就是内容损坏**，既不能丢也不能乱序。因此隧道帧在两侧都走各自
// 独立的第三条队列，满时阻塞发送方（TCP 背压自然传导到上游），而不是丢帧、也不是断整条连接。
//
// 帧格式（大端，统一 7 + len(tid) 字节头）：
//
//	open  (relay→daemon)：[1B 0x10][2B tidLen][tid][4B streamId][2B port]
//	data  (双向)        ：[1B 0x11][2B tidLen][tid][4B streamId][payload...]
//	egress open (relay→daemon)：[1B 0x13][2B tidLen][tid][4B streamId][2B hostLen][host][2B port]
//	close (双向)        ：[1B 0x12][2B tidLen][tid][4B streamId][1B reason]
//
// 一条隧道下并发多条 TCP 连接各占一个 streamId（一个网页会并发拉几十个资源，HMR 还常驻一条
// WebSocket），streamId 由 relay 分配、在隧道内唯一。
const (
	// BinTunnelOpen 是「为这条隧道开一条新流，连到本机某端口」（relay→daemon）。
	BinTunnelOpen byte = 0x10
	// BinTunnelData 是隧道流上的一段字节（双向）。
	BinTunnelData byte = 0x11
	// BinTunnelClose 是「这条流到此为止」（双向），带一个收尾原因。
	BinTunnelClose      byte = 0x12
	BinTunnelEgressOpen byte = 0x13
)

// 隧道流的收尾原因。界面据此说人话，不要把裸值透出去。
const (
	// TunnelCloseNormal：两端正常收尾（HTTP 响应完、连接自然关）。
	TunnelCloseNormal byte = 0
	// TunnelCloseRefused：daemon 连不上本机目标端口（进程没起 / 端口没监听）。
	TunnelCloseRefused byte = 1
	// TunnelCloseUpstream：本机目标端口那侧断开或出错。
	TunnelCloseUpstream byte = 2
	// TunnelCloseGone：隧道整条被关（用户关闭 / 凭据到期 / daemon 断线）。
	TunnelCloseGone byte = 3
	// TunnelCloseCongested：背压等待超时——对端长时间不消费，只收掉这一条流，不断整条连接。
	TunnelCloseCongested byte = 4
	TunnelCloseDenied    byte = 5
	TunnelCloseDisabled  byte = 6
)

// CapDebugTunnel 是「本端支持调试隧道子流」的能力标识。
// daemon 在 hello.Caps 声明；relay 据此**逐连接**决定这台机器能不能开隧道。
// 未声明时开隧道的请求得到结构化拒绝（界面说「这台机器的云鸢版本还不支持」），
// 既有 PTY / 文件 / 行动链路一律不受影响。
const CapDebugTunnel = "debug.tunnel"
const CapMCPEgress = "mcp.egress.v1"
const MCPEgressTunnelPrefix = "mcpx."

// ErrBadTunnelFrame 表示隧道帧头损坏 / 长度不足，无法安全解出 tunnelId + streamId + payload。
var ErrBadTunnelFrame = errors.New("wire: 调试隧道帧格式非法")

// tunnelHeaderMin 是任一隧道帧的最小长度：1B type + 2B tidLen + 4B streamId（tid 与 payload 可为空）。
const tunnelHeaderMin = 1 + 2 + 4

// encodeTunnelHeader 写入统一帧头，返回缓冲与写入位置。extra 是头之后还要预留的字节数。
func encodeTunnelHeader(typ byte, tunnelID string, streamID uint32, extra int) ([]byte, int) {
	tid := []byte(tunnelID)
	if len(tid) > 0xffff {
		tid = tid[:0xffff]
	}
	buf := make([]byte, tunnelHeaderMin+len(tid)+extra)
	buf[0] = typ
	binary.BigEndian.PutUint16(buf[1:3], uint16(len(tid)))
	n := 3
	n += copy(buf[n:], tid)
	binary.BigEndian.PutUint32(buf[n:n+4], streamID)
	n += 4
	return buf, n
}

// decodeTunnelHeader 解统一帧头。要求帧类型匹配 want，并且头之后至少还剩 need 字节。
func decodeTunnelHeader(b []byte, want byte, need int) (tunnelID string, streamID uint32, rest []byte, err error) {
	if len(b) < tunnelHeaderMin || b[0] != want {
		return "", 0, nil, ErrBadTunnelFrame
	}
	tidLen := int(binary.BigEndian.Uint16(b[1:3]))
	if len(b) < tunnelHeaderMin+tidLen+need {
		return "", 0, nil, ErrBadTunnelFrame
	}
	off := 3
	tunnelID = string(b[off : off+tidLen])
	off += tidLen
	streamID = binary.BigEndian.Uint32(b[off : off+4])
	off += 4
	return tunnelID, streamID, b[off:], nil
}

// EncodeTunnelOpen 编一条开流帧（relay→daemon）。
func EncodeTunnelOpen(tunnelID string, streamID uint32, port uint16) []byte {
	buf, n := encodeTunnelHeader(BinTunnelOpen, tunnelID, streamID, 2)
	binary.BigEndian.PutUint16(buf[n:n+2], port)
	return buf
}

func EncodeTunnelEgressOpen(tunnelID string, streamID uint32, host string, port uint16) []byte {
	if !validTunnelEgressHost(host) || port == 0 {
		return nil
	}
	buf, n := encodeTunnelHeader(BinTunnelEgressOpen, tunnelID, streamID, 2+len(host)+2)
	binary.BigEndian.PutUint16(buf[n:n+2], uint16(len(host)))
	copy(buf[n+2:], host)
	binary.BigEndian.PutUint16(buf[len(buf)-2:], port)
	return buf
}

func DecodeTunnelEgressOpen(b []byte) (string, uint32, string, uint16, error) {
	id, stream, rest, err := decodeTunnelHeader(b, BinTunnelEgressOpen, 4)
	if err != nil {
		return "", 0, "", 0, err
	}
	hostLen := int(binary.BigEndian.Uint16(rest[:2]))
	if len(rest) != hostLen+4 {
		return "", 0, "", 0, ErrBadTunnelFrame
	}
	host := string(rest[2 : 2+hostLen])
	port := binary.BigEndian.Uint16(rest[len(rest)-2:])
	if !validTunnelEgressHost(host) || port == 0 {
		return "", 0, "", 0, ErrBadTunnelFrame
	}
	return id, stream, host, port, nil
}

func validTunnelEgressHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// EncodeTunnelData 编一条数据帧（双向）。
func EncodeTunnelData(tunnelID string, streamID uint32, data []byte) []byte {
	buf, n := encodeTunnelHeader(BinTunnelData, tunnelID, streamID, len(data))
	copy(buf[n:], data)
	return buf
}

// EncodeTunnelClose 编一条收尾帧（双向）。
func EncodeTunnelClose(tunnelID string, streamID uint32, reason byte) []byte {
	buf, n := encodeTunnelHeader(BinTunnelClose, tunnelID, streamID, 1)
	buf[n] = reason
	return buf
}

// DecodeTunnelOpen 解一条开流帧。
func DecodeTunnelOpen(b []byte) (tunnelID string, streamID uint32, port uint16, err error) {
	tunnelID, streamID, rest, err := decodeTunnelHeader(b, BinTunnelOpen, 2)
	if err != nil {
		return "", 0, 0, err
	}
	return tunnelID, streamID, binary.BigEndian.Uint16(rest[:2]), nil
}

// DecodeTunnelData 解一条数据帧。data 是对入参 b 底层数组的切片（零拷贝）——
// 调用方若要长期持有须自行拷贝（与 DecodeTermOutputBinary 同一约定）。
func DecodeTunnelData(b []byte) (tunnelID string, streamID uint32, data []byte, err error) {
	return decodeTunnelHeader(b, BinTunnelData, 0)
}

// DecodeTunnelClose 解一条收尾帧。
func DecodeTunnelClose(b []byte) (tunnelID string, streamID uint32, reason byte, err error) {
	tunnelID, streamID, rest, err := decodeTunnelHeader(b, BinTunnelClose, 1)
	if err != nil {
		return "", 0, 0, err
	}
	return tunnelID, streamID, rest[0], nil
}

// IsTunnelFrame 报告一个二进制帧是不是隧道子流的帧（relay / daemon 的读循环据此与 PTY 子流分道）。
func IsTunnelFrame(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	switch b[0] {
	case BinTunnelOpen, BinTunnelData, BinTunnelClose, BinTunnelEgressOpen:
		return true
	}
	return false
}

// TunnelRoute 仅从帧头快速取出路由键（type + tunnelId + streamId），不碰 payload。
// relay 与 daemon 的读循环用它先分流再解具体帧。
func TunnelRoute(b []byte) (typ byte, tunnelID string, streamID uint32, err error) {
	if len(b) < tunnelHeaderMin {
		return 0, "", 0, ErrBadTunnelFrame
	}
	typ = b[0]
	tidLen := int(binary.BigEndian.Uint16(b[1:3]))
	if len(b) < tunnelHeaderMin+tidLen {
		return typ, "", 0, ErrBadTunnelFrame
	}
	off := 3
	tunnelID = string(b[off : off+tidLen])
	off += tidLen
	return typ, tunnelID, binary.BigEndian.Uint32(b[off : off+4]), nil
}
