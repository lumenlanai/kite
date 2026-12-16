package daemon

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// inboundQueue 把「读帧」和「处理帧」拆成两条线。
//
// gorilla/websocket 只有在 ReadMessage 里才会回 pong、才会读到对端的关闭。此前读协程每读到一帧就
// 同步执行业务处理，只要某个处理卡住（例如拿一把正被慢操作持有的锁），整条连接就跟着失聪：心跳回不去，
// relay 判离线，daemon 自己要等读超时才发现（点一次「重新读取」，电脑掉线 53 秒）。
//
// 现在读协程只把帧放进这个队列，立刻回去读；业务由单独的派发协程按原顺序处理。业务再卡，心跳照常。
// 队列有上限：积压到上限说明派发已经卡死很久，此时如实断线重连（并记日志），而不是无限吃内存。
type inboundQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []inboundMsg
	closed bool
	limit  int

	length  atomic.Int64
	current atomic.Pointer[inboundHandling]
}

type inboundHandling struct {
	kind  string
	start time.Time
}

type inboundMsg struct {
	binary []byte     // 非 nil：二进制子流（PTY 输入）
	frame  wire.Frame // 否则：JSON 控制帧
}

func (m inboundMsg) kind() string {
	if m.binary != nil {
		return "<binary>"
	}
	return string(m.frame.Type)
}

// inboundQueueLimit 远大于 relay 单连接的发送队列（64），正常情况下碰不到。
const inboundQueueLimit = 4096

// inboundSlowAfter 之后仍没处理完的下行帧会记一条告警，带上帧类型，方便定位是哪一类业务卡住了。
const inboundSlowAfter = 5 * time.Second

func newInboundQueue(limit int) *inboundQueue {
	q := &inboundQueue{limit: limit}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push 不阻塞。返回 false 表示已关闭或积压到上限。
func (q *inboundQueue) push(m inboundMsg) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(q.items) >= q.limit {
		return false
	}
	q.items = append(q.items, m)
	q.length.Store(int64(len(q.items)))
	q.cond.Signal()
	return true
}

// pop 阻塞到有帧可取；队列关闭且已取空时返回 false。关闭前已收下的帧照常交给派发，与拆分前的行为一致。
func (q *inboundQueue) pop() (inboundMsg, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return inboundMsg{}, false
	}
	m := q.items[0]
	q.items[0] = inboundMsg{}
	q.items = q.items[1:]
	q.length.Store(int64(len(q.items)))
	return m, true
}

func (q *inboundQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

// drain 在派发协程里依次处理队列中的帧，直到队列关闭并取空。slow 在某一帧处理超过 inboundSlowAfter 时调用一次。
func (q *inboundQueue) drain(handle func(inboundMsg), slow func(kind string, elapsed time.Duration, done bool)) {
	for {
		m, ok := q.pop()
		if !ok {
			return
		}
		start := time.Now()
		kind := m.kind()
		q.current.Store(&inboundHandling{kind: diagInboundKind(m), start: start})
		// poll-ok: 不是等状态变化，只是给超过 inboundSlowAfter 还没处理完的帧记一条告警；处理完即 Stop。
		timer := time.AfterFunc(inboundSlowAfter, func() { slow(kind, time.Since(start), false) })
		handle(m)
		q.current.Store(nil)
		if !timer.Stop() {
			slow(kind, time.Since(start), true)
		}
	}
}
