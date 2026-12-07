package tunnel

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// collector 收下客户端发回 relay 的帧，供断言。
type collector struct {
	mu     sync.Mutex
	frames [][]byte
	block  bool // true 时拒收，模拟连接已断
}

func (c *collector) send(b []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.block {
		return false
	}
	c.frames = append(c.frames, append([]byte(nil), b...))
	return true
}

func (c *collector) waitFor(t *testing.T, want byte, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, f := range c.frames {
			if len(f) > 0 && f[0] == want {
				c.mu.Unlock()
				return f
			}
		}
		c.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等 %#x 帧超时", want)
	return nil
}

func listenLoopback(t *testing.T, handle func(net.Conn)) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起本机测试服务失败：%v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(portStr)
	return uint16(p)
}

// 本机端口没人监听时，要立刻回一条 refused，而不是让网页那边挂到超时（AC-4）。
func TestClientReportsRefusedWhenNothingListens(t *testing.T) {
	// 先占一个端口再放掉，拿到一个几乎确定没人监听的号。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(portStr)
	_ = ln.Close()

	col := &collector{}
	c := NewClient(zap.NewNop(), col.send)
	c.OnFrame(wire.EncodeTunnelOpen("tnl-1", 1, uint16(p)))

	frame := col.waitFor(t, wire.BinTunnelClose, 5*time.Second)
	_, _, reason, err := wire.DecodeTunnelClose(frame)
	if err != nil || reason != wire.TunnelCloseRefused {
		t.Fatalf("期望 refused 收尾，得到 reason=%d err=%v", reason, err)
	}
	if c.StreamCount() != 0 {
		t.Fatalf("拨号失败后流应当已注销，仍有 %d 条", c.StreamCount())
	}
}

// 字节双向搬运：请求进得去、响应回得来，且顺序与内容都不变。
func TestClientCarriesBytesBothWays(t *testing.T) {
	port := listenLoopback(t, func(conn net.Conn) {
		defer conn.Close()
		buf := make([]byte, 5)
		if _, err := conn.Read(buf); err != nil {
			return
		}
		_, _ = conn.Write(append([]byte("echo:"), buf...))
	})

	col := &collector{}
	c := NewClient(zap.NewNop(), col.send)
	c.OnFrame(wire.EncodeTunnelOpen("tnl-1", 7, port))
	c.OnFrame(wire.EncodeTunnelData("tnl-1", 7, []byte("hello")))

	frame := col.waitFor(t, wire.BinTunnelData, 5*time.Second)
	_, sid, data, err := wire.DecodeTunnelData(frame)
	if err != nil {
		t.Fatalf("解 data 帧出错：%v", err)
	}
	if sid != 7 {
		t.Fatalf("流号不对：%d", sid)
	}
	if !bytes.Equal(data, []byte("echo:hello")) {
		t.Fatalf("响应字节不对：%q", data)
	}
}

// open 之后紧跟着到的 data 帧不能被丢：登记必须是同步的，拨号才可以异步。
// 这一条钉住的是真实时序——relay 的 Dial 返回后会立刻写第一段 HTTP 请求。
func TestClientKeepsDataThatArrivesBeforeDialCompletes(t *testing.T) {
	got := make(chan []byte, 1)
	port := listenLoopback(t, func(conn net.Conn) {
		defer conn.Close()
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		if err == nil {
			got <- append([]byte(nil), buf[:n]...)
		}
	})

	col := &collector{}
	c := NewClient(zap.NewNop(), col.send)
	// 拨号故意慢一点，把「data 先到」这个时序做实。
	inner := c.dial
	c.dial = func(p uint16) (net.Conn, error) {
		time.Sleep(120 * time.Millisecond)
		return inner(p)
	}
	c.OnFrame(wire.EncodeTunnelOpen("tnl-1", 1, port))
	c.OnFrame(wire.EncodeTunnelData("tnl-1", 1, []byte("GET / HTTP/1.1")))

	select {
	case b := <-got:
		if !bytes.Equal(b, []byte("GET / HTTP/1.1")) {
			t.Fatalf("先到的那段字节被改了：%q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("拨号完成前到达的字节被丢了")
	}
}

// 本机那侧断开时要回一条 close，不能让 relay 一直等。
func TestClientClosesStreamWhenUpstreamHangsUp(t *testing.T) {
	port := listenLoopback(t, func(conn net.Conn) { _ = conn.Close() })

	col := &collector{}
	c := NewClient(zap.NewNop(), col.send)
	c.OnFrame(wire.EncodeTunnelOpen("tnl-1", 3, port))

	frame := col.waitFor(t, wire.BinTunnelClose, 5*time.Second)
	_, _, reason, _ := wire.DecodeTunnelClose(frame)
	if reason != wire.TunnelCloseUpstream {
		t.Fatalf("期望 upstream 收尾，得到 %d", reason)
	}
	if c.StreamCount() != 0 {
		t.Fatalf("流未注销，仍有 %d 条", c.StreamCount())
	}
}

// 连接断开时 CloseAll 要把本机那些 TCP 收干净，不留半开连接。
func TestClientCloseAllShutsEveryStream(t *testing.T) {
	closed := make(chan struct{}, 4)
	port := listenLoopback(t, func(conn net.Conn) {
		defer func() { closed <- struct{}{} }()
		buf := make([]byte, 1)
		_, _ = conn.Read(buf) // 一直读到对端关闭
	})

	col := &collector{}
	c := NewClient(zap.NewNop(), col.send)
	for i := uint32(1); i <= 3; i++ {
		c.OnFrame(wire.EncodeTunnelOpen("tnl-1", i, port))
	}
	deadline := time.Now().Add(3 * time.Second)
	for c.StreamCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	c.CloseAll()
	if c.StreamCount() != 0 {
		t.Fatalf("CloseAll 之后仍有 %d 条流", c.StreamCount())
	}
	for i := 0; i < 3; i++ {
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("本机那侧的 TCP 没被关掉（半开连接会泄漏到系统超时）")
		}
	}
}

// 端口策略拒绝时，直接回 refused，连都不连（P2 会把机器策略接到这个闸上）。
func TestClientRefusesPortOutsidePolicy(t *testing.T) {
	col := &collector{}
	c := NewClient(zap.NewNop(), col.send)
	c.allowPort = func(uint16) bool { return false }
	dialed := false
	c.dial = func(uint16) (net.Conn, error) { dialed = true; return nil, nil }

	c.OnFrame(wire.EncodeTunnelOpen("tnl-1", 1, 5173))
	frame := col.waitFor(t, wire.BinTunnelClose, 2*time.Second)
	_, _, reason, _ := wire.DecodeTunnelClose(frame)
	if reason != wire.TunnelCloseRefused {
		t.Fatalf("期望 refused，得到 %d", reason)
	}
	if dialed {
		t.Fatal("策略拒绝的端口不该被拨号")
	}
}

// 🔴 零入站口（AC-5）：daemon 侧的隧道代码里**不许出现任何监听**。
//
// 这条断言钉的是一个具体的将来风险：有人图省事在 daemon 里起一个本地代理监听端口，
// 那样宿主机就多了一个入站口，day0 红线破在一个没人会注意的地方。运行时那一层由真机门
// 用 check_host 实测（开隧道前后监听端口集合不变）。
func TestTunnelClientNeverListens(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("列本包源码失败：%v", err)
	}
	scanned := 0
	banned := map[string]bool{"Listen": true, "ListenTCP": true, "ListenPacket": true, "ListenUnix": true, "ListenConfig": true}
	fset := token.NewFileSet()
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s 失败：%v", name, err)
		}
		scanned++
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "net" {
				return true
			}
			if banned[sel.Sel.Name] {
				t.Errorf("%s 出现了 net.%s：daemon 侧隧道代码不许监听任何端口（宿主机零新增入站口）",
					filepath.Base(name), sel.Sel.Name)
			}
			return true
		})
	}
	// 一个文件都没扫到也是失败：这条断言必须真的看过产品代码。
	if scanned == 0 {
		t.Fatal("没有扫到任何非测试源码，这条断言等于没跑")
	}
}
