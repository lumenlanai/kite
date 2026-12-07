// Package adapter holds shared PTY and DeepSeek ACP session contracts.
// Unattended one-shot headless execution lives outside this package.
package adapter

import (
	"github.com/lumenlanai/kite/wire"
)

// Emit 是 adapter 把一条归一化事件上推（→ relay → web）的回调。
type Emit func(wire.Frame)

// Transport is the byte-level duplex channel used by background protocol probes.
// PTY and DSH expose the shared Session interface separately.
type Transport interface {
	// Send 写一行 JSON 给 agent（stdin / HTTP 请求体，由实现决定）。
	Send(line []byte) error
	// Lines 返回 agent 输出（stdout / SSE 事件流）的逐行 JSON 通道；进程结束 / 连接断开时关闭。
	Lines() <-chan []byte
	// Close 终止该 agent 进程 / 通道。
	Close() error
}
