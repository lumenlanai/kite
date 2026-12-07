package relay

import (
	"encoding/base64"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// fakeWebConn 构造一台不绑真 socket 的 web wsConn（可设 actor / termBinary）。
// 两条队列都给足容量，便于离线断言路由/编码结果。
func fakeWebConn(actor string, termBinary bool) *wsConn {
	return &wsConn{
		actor:      actor,
		termBinary: termBinary,
		send:       make(chan outMsg, 1024),
		ptyOut:     make(chan []byte, 1024),
		log:        zap.NewNop(),
		closed:     make(chan struct{}),
	}
}

// reassembleWeb 排空一条 web 连接的两条队列，把它收到的 PTY 字节按到达序拼回（ WS-2 逐字节一致核验）。
//   - termBinary 连接：从 ptyOut 收二进制帧，解头取 payload 拼接。
//   - base64 连接：从 send 收 JSON term.output，解 base64 拼接。
//
// 返回拼回的连续字节流（= web 端 xterm 实际会 term.write 的字节）。
func reassembleWeb(c *wsConn) []byte {
	var out []byte
	for {
		select {
		case b := <-c.ptyOut:
			_, _, payload, err := wire.DecodeTermOutputBinary(b)
			if err == nil {
				out = append(out, payload...)
			}
		default:
			goto drainJSON
		}
	}
drainJSON:
	for {
		select {
		case m := <-c.send:
			if m.json.Type == wire.TypeTermOutput {
				var to wire.TermOutput
				if m.json.Decode(&to) == nil {
					if raw, err := base64.StdEncoding.DecodeString(to.DataB64); err == nil {
						out = append(out, raw...)
					}
				}
			}
		default:
			return out
		}
	}
}

// TestBinaryOutputCrossTenantNotLeaked 二进制 PTY 输出守门与 JSON 路一致：非 owner 的 web 收不到。
func TestBinaryOutputCrossTenantNotLeaked(t *testing.T) {
	app := newTestApp()
	seedOwnedMachine(app, "ownerA", "PC-A", "s1")

	attacker := fakeWebConn("ownerB", true) // 别的租户
	app.hub.addWeb(attacker)

	app.handleDaemonBinary("PC-A", wire.EncodeTermOutputBinary("s1", 1, []byte("机密输出")))

	if got := reassembleWeb(attacker); len(got) != 0 {
		t.Fatalf("非 owner 不应收到他人会话的二进制 PTY 输出（跨租泄露）：got=%q", got)
	}
}
