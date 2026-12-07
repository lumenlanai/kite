package relay

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// TestWSCompressionNegotiatesAndRoundTrips 守护：开启 EnableCompression + enableWSCompression 后，
// permessage-deflate 端到端协商成功，且高度可压的终端载荷往返逐字节无损。
//
// 先红后绿：把 Upgrader/Dialer 的 EnableCompression 去掉，`Sec-WebSocket-Extensions` 不含 permessage-deflate → 红。
func TestWSCompressionNegotiatesAndRoundTrips(t *testing.T) {
	up := websocket.Upgrader{
		CheckOrigin:       func(*http.Request) bool { return true },
		EnableCompression: true, // 同 ws_web/ws_daemon 的 cfg.WSCompression 开启态
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		enableWSCompression(ws) // 被测：本仓压缩启用助手
		defer ws.Close()
		mt, msg, err := ws.ReadMessage()
		if err != nil {
			return
		}
		_ = ws.WriteMessage(mt, msg) // 回显
	}))
	defer srv.Close()

	dialer := websocket.Dialer{EnableCompression: true} // 同 daemon 拨号器 / 浏览器原生
	c, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial 失败：%v", err)
	}
	defer c.Close()

	// ① permessage-deflate 协商成功（否则压缩不生效）。
	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); !strings.Contains(ext, "permessage-deflate") {
		t.Fatalf("permessage-deflate 未协商：Sec-WebSocket-Extensions=%q", ext)
	}

	// ② 高度可压的终端 ANSI 载荷（满屏空格 + 重复转义）往返逐字节无损。
	payload := bytes.Repeat([]byte("\x1b[0m          \x1b[32m行\x1b[0m"), 500)
	c.EnableWriteCompression(true)
	if err := c.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		t.Fatalf("写失败：%v", err)
	}
	_, got, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("读失败：%v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("压缩往返字节不一致：got %d bytes want %d", len(got), len(payload))
	}
}
