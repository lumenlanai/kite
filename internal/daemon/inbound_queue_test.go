package daemon

import (
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 防：某个下行业务处理卡住，读协程跟着停读，心跳回不出去，电脑在网页上掉线（点「重新读取」掉线）。
// 断言：派发协程卡住期间，读这一侧仍能不阻塞地收下后续帧；卡住解除后帧按原顺序处理；积压到上限时如实拒收。
func TestInboundQueueReadingNeverWaitsForDispatch(t *testing.T) {
	q := newInboundQueue(8)
	release := make(chan struct{})
	handled := make(chan wire.Type, 16)
	go q.drain(func(m inboundMsg) {
		if m.frame.Type == "block" {
			<-release
		}
		handled <- m.frame.Type
	}, func(string, time.Duration, bool) {})

	if !q.push(inboundMsg{frame: wire.Frame{Type: "block"}}) {
		t.Fatal("第一帧没收下")
	}
	// 派发此刻卡在 block 上；读这一侧继续收帧，每一次都必须立刻返回。
	for i, typ := range []wire.Type{"a", "b", "c"} {
		done := make(chan bool, 1)
		go func() { done <- q.push(inboundMsg{frame: wire.Frame{Type: typ}}) }()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("第 %d 帧被拒收", i+2)
			}
		case <-time.After(time.Second):
			t.Fatal("派发卡住时，收帧被挡住了——心跳会跟着停")
		}
	}
	close(release)
	for _, want := range []wire.Type{"block", "a", "b", "c"} {
		select {
		case got := <-handled:
			if got != want {
				t.Fatalf("处理顺序变了：想要 %s，得到 %s", want, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("等不到 %s 被处理", want)
		}
	}
	q.close()
}

func TestInboundQueueRefusesBeyondLimit(t *testing.T) {
	q := newInboundQueue(2)
	for i := 0; i < 2; i++ {
		if !q.push(inboundMsg{}) {
			t.Fatalf("上限以内的第 %d 帧被拒收", i+1)
		}
	}
	if q.push(inboundMsg{}) {
		t.Fatal("超过上限还在收：派发卡死时会无限吃内存")
	}
	q.close()
	if q.push(inboundMsg{}) {
		t.Fatal("关闭后还在收")
	}
}
