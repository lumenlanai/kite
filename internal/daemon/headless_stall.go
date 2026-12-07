package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// 结构化输出「收不了尾」的看门狗。
//
// 2026-11-06 ubuntu 实拍（codex 0.166，gpt-6-astra，--output-schema）：计划已经写到最后一个必填字段，
// 模型不写收尾的 `}`，转而无限输出空白（`\t\t\n\t\t \n…`），一次 11 分钟收了 98 万字节。同参数手动连跑
// 7 次中 2 次如此。期间 `exec --json` 一行都不打（正文没写完就不出 item.completed），连接却一直在收数据，
// 所以进程看上去「活着」，只能等满整次预算（领队出计划 15 分钟），额度一直在烧。
//
// 能拿到的唯一信号是事件流长时间没有新的一行。按家挂表：只登记核实过事件流形态、且确认会这样卡的家；
// 没登记的家行为不变。窗口要盖住正常的「先想后写」：同一提示词正常 18–21 秒出完，带调研的领队每跑一条
// 命令都会有事件，四分钟一行都没有就不是在干活。
// headlessStallWindow 返回这次调用的静默上限；0 = 不看。只看结构化输出（收尾问题出在它身上）。
func headlessStallWindow(vendor string, structured bool) time.Duration {
	if !structured {
		return 0
	}
	if spec := agentRows[vendor].headless; spec != nil {
		return spec.stall
	}
	return 0
}

// stallWatch 记事件流最后一次有新行的时刻；超过窗口就判定卡住、取消这一次尝试。
type stallWatch struct {
	mu       sync.Mutex
	last     time.Time
	started  bool // 见过 item.* 事件 = 已经开始干活（调过工具或写出过一项），不能原样重跑
	stalled  bool
	window   time.Duration
	cancel   context.CancelFunc
	stopOnce sync.Once
	stop     chan struct{}
}

func newStallWatch(window time.Duration, cancel context.CancelFunc) *stallWatch {
	w := &stallWatch{last: time.Now(), window: window, cancel: cancel, stop: make(chan struct{})}
	tick := window / 8
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-t.C:
				w.mu.Lock()
				idle := time.Since(w.last) >= w.window
				if idle {
					w.stalled = true
				}
				w.mu.Unlock()
				if idle {
					w.cancel()
					return
				}
			}
		}
	}()
	return w
}

func (w *stallWatch) onLine(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = time.Now()
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(line)), &ev) == nil && strings.HasPrefix(ev.Type, "item.") {
		w.started = true
	}
}

func (w *stallWatch) close() { w.stopOnce.Do(func() { close(w.stop) }) }

func (w *stallWatch) result() (stalled, started bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stalled, w.started
}
