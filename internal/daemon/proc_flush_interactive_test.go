//go:build !windows

package daemon

// 交互快 flush 门控回归。
//
// 背景（复现台坐实）：codex ≥0.14x 内联渲染（非 alt-screen）的流式小 delta（≤512B）恒命中本为
// 「人打字回显」设计的 3ms 快 flush，帧率被放大到 200-380fps（16ms 合批的 ~6 倍帧数），白耗全链。
// 修法：快 flush 仅在最近 ptyInteractiveWindow（1s）内有过用户输入类动作时生效。
//
// 先红后绿：去掉 Run 循环里的 s.recentInput() 门控，TestStreamingWithoutInputBatchesAt16ms 即红
// （帧数按 3ms 节拍膨胀）。
import (
	"io"
	"sync"
)

// streamBackend 是可控输出泵的 ptyBackend 桩：测试端经 feed 塞输出字节（模拟 TUI 流式小 delta），
// Read 阻塞取；Close 后 Read 返回 EOF 结束 Run。
type streamBackend struct {
	ch     chan []byte
	closed chan struct{}
	once   sync.Once
}

func (b *streamBackend) Read(p []byte) (int, error) {
	select {
	case data := <-b.ch:
		return copy(p, data), nil
	case <-b.closed:
		return 0, io.EOF
	}
}
func (b *streamBackend) Write(p []byte) (int, error)    { return len(p), nil }
func (b *streamBackend) Resize(cols, rows uint16) error { return nil }
func (b *streamBackend) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}
func (b *streamBackend) ForceKill() error { return b.Close() }
func (b *streamBackend) Wait() error      { <-b.closed; return nil }

var _ ptyBackend = (*streamBackend)(nil)
