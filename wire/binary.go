package wire

import (
	"encoding/binary"
	"errors"
)

// ── 二进制 PTY 子流──
//
// 转向后 PTY 字节流是高频大流量主路（满屏滚动 / 大文件 cat）。base64 over JSON（TermOutput.DataB64）
// 有两个硬伤：① base64 膨胀 ~33%；② 单帧撞 relay 4MB `maxMessageSize`（gorilla SetReadLimit 超限**断整条
// 连接**）。本文件定义一个**紧凑二进制帧**，把 PTY 字节走 websocket.BinaryMessage 子流，与 JSON 控制面
// （TextMessage）分流——去 base64、绕 4MB 顶撞。
//
// 设计红线（稳定优先）：
//   - 二进制子流是**可协商的加速路**，base64 over JSON 仍是默认安全路（两端任一不支持即回落，零回归）。
//   - 二进制帧**自带 sessionId**（JSON 帧靠 payload.sessionId 路由；二进制无 JSON，须紧凑头自带），relay
//     解头取 sessionId 后**复用与 JSON 路完全一致的 owner 守门 / scope / audit / 路由**——安全闸一个不少。
//
// 帧格式（大端）：
//
//	output（daemon→relay→web）：[1B type=0x01][2B sidLen][sid bytes][8B seq][data...]
//	input （web→relay→daemon）：[1B type=0x02][2B sidLen][sid bytes][data...]
//
// seq 只在 output 上带：与 JSON TermOutput.Seq 同义，供 web 重连补屏对 live 帧去重（snapshot 走 JSON 路、
// 带 lastSeq）。input 无 seq（按键流无补屏需求）。sidLen 用 2B（uint16）——sessionId 是短串（UUID/前缀），
// 65535 上限绰绰有余。
const (
	// BinTermOutput 是二进制子流里的 PTY 输出帧类型（daemon→relay→web）。
	BinTermOutput byte = 0x01
	// BinTermInput 是二进制子流里的 PTY 输入帧类型（web→relay→daemon）。
	BinTermInput byte = 0x02
)

// CapTermBinary 是「本端支持二进制 PTY 子流」的能力标识。
// daemon 在 hello.Caps、web 在连接 query（termBinary=1）声明；relay 据此**逐连接**决定该路走二进制还是
// 回落 base64。两端任一不声明 → 该段回落 base64（零回归）。
const CapTermBinary = "term.binary"

// ErrBadBinaryFrame 表示二进制帧头损坏 / 长度不足，无法安全解出 sessionId+payload。
var ErrBadBinaryFrame = errors.New("wire: 二进制 PTY 帧格式非法")

// HasCap 报告能力集是否含某能力（caps 为 nil 安全）。relay 据此判 daemon/web 是否支持二进制子流。
func HasCap(caps []string, want string) bool {
	for _, c := range caps {
		if c == want {
			return true
		}
	}
	return false
}

// binHeaderMin 是任一二进制帧的最小长度：1B type + 2B sidLen（sid 与 payload 可为空）。
const binHeaderMin = 1 + 2

// EncodeTermOutputBinary 把一段 PTY 输出编码成二进制 output 帧。
// sessionId 长度超 uint16 时截断到 65535（实际 sessionId 远短，永不触发）。
func EncodeTermOutputBinary(sessionID string, seq int64, data []byte) []byte {
	sid := []byte(sessionID)
	if len(sid) > 0xffff {
		sid = sid[:0xffff]
	}
	buf := make([]byte, binHeaderMin+len(sid)+8+len(data))
	buf[0] = BinTermOutput
	binary.BigEndian.PutUint16(buf[1:3], uint16(len(sid)))
	n := 3
	n += copy(buf[n:], sid)
	binary.BigEndian.PutUint64(buf[n:n+8], uint64(seq))
	n += 8
	copy(buf[n:], data)
	return buf
}

// EncodeTermInputBinary 把一段 PTY 输入编码成二进制 input 帧。
func EncodeTermInputBinary(sessionID string, data []byte) []byte {
	sid := []byte(sessionID)
	if len(sid) > 0xffff {
		sid = sid[:0xffff]
	}
	buf := make([]byte, binHeaderMin+len(sid)+len(data))
	buf[0] = BinTermInput
	binary.BigEndian.PutUint16(buf[1:3], uint16(len(sid)))
	n := 3
	n += copy(buf[n:], sid)
	copy(buf[n:], data)
	return buf
}

// BinaryFrameType 安全地取一个二进制帧的类型字节（空帧返回 0）。
func BinaryFrameType(b []byte) byte {
	if len(b) == 0 {
		return 0
	}
	return b[0]
}

// DecodeTermOutputBinary 解一个二进制 output 帧，返回 sessionId / seq / data 切片。
// data 是对入参 b 底层数组的切片（零拷贝）——调用方若要长期持有须自行拷贝。
func DecodeTermOutputBinary(b []byte) (sessionID string, seq int64, data []byte, err error) {
	if len(b) < binHeaderMin || b[0] != BinTermOutput {
		return "", 0, nil, ErrBadBinaryFrame
	}
	sidLen := int(binary.BigEndian.Uint16(b[1:3]))
	// 头之后须容下 sid + 8B seq。
	if len(b) < binHeaderMin+sidLen+8 {
		return "", 0, nil, ErrBadBinaryFrame
	}
	off := binHeaderMin
	sessionID = string(b[off : off+sidLen])
	off += sidLen
	seq = int64(binary.BigEndian.Uint64(b[off : off+8]))
	off += 8
	return sessionID, seq, b[off:], nil
}

// DecodeTermInputBinary 解一个二进制 input 帧，返回 sessionId / data 切片（零拷贝，见上注）。
func DecodeTermInputBinary(b []byte) (sessionID string, data []byte, err error) {
	if len(b) < binHeaderMin || b[0] != BinTermInput {
		return "", nil, ErrBadBinaryFrame
	}
	sidLen := int(binary.BigEndian.Uint16(b[1:3]))
	if len(b) < binHeaderMin+sidLen {
		return "", nil, ErrBadBinaryFrame
	}
	off := binHeaderMin
	sessionID = string(b[off : off+sidLen])
	off += sidLen
	return sessionID, b[off:], nil
}

// BinarySessionID 仅从二进制帧头快速取出 sessionId（relay 中转路由用，不关心 payload）。
// 同时返回帧类型，便于 relay 据此判方向（output 转发给 web、input 转发给 daemon）。
func BinarySessionID(b []byte) (typ byte, sessionID string, err error) {
	if len(b) < binHeaderMin {
		return 0, "", ErrBadBinaryFrame
	}
	typ = b[0]
	sidLen := int(binary.BigEndian.Uint16(b[1:3]))
	if len(b) < binHeaderMin+sidLen {
		return typ, "", ErrBadBinaryFrame
	}
	return typ, string(b[binHeaderMin : binHeaderMin+sidLen]), nil
}
