package relay

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 按游标续传的 SSE 推送流的公共部件。
//
// 委托事件推送流（delegate_event_stream.go）与通知推送流（notification_stream.go）共用这一套：
// 连接表与写入唤醒、按页写出与写超时（背压）、心跳、连接数上限、票到期 / 关停时的 end 帧。
// 各流自己只管三件事：准入、游标起点、以及「从某个游标往后读一页并写出去」。
//
// 🔴 不是轮询：连接只在两个时刻读库——刚连上补积压、被写入那一刻唤醒。心跳只写一行注释。
//
// relay 目前是单实例（见 lockout.go 的前提），唤醒走进程内信号即可。若将来多副本，
// notify 必须换成跨实例的通知，否则别的副本上的连接收不到唤醒（事件不丢，要等重连才补到）。

// 连接收尾时最后一帧 end 的 reason。两条流共用同一张原因表。
const (
	sseEndTokenExpired = "token_expired"
	sseEndSuperseded   = "superseded"
	sseEndShutdown     = "shutdown"
	sseEndLifetime     = "lifetime"
	sseEndUnavailable  = "unavailable"
	// sseEndCursorExpired —— 续传途中发现游标接不上了（要的下一条已经不在保留范围内）。
	// 静默跳过会让调用方以为什么都没漏，所以收尾并说清楚，由它重新对齐。
	sseEndCursorExpired = "cursor_expired"
)

var (
	errSSEStreamWrite = errors.New("sse stream write failed")
	// errSSEStreamFull —— 总量已满，调用方退避后再连。
	errSSEStreamFull = errors.New("sse stream capacity reached")
	// errSSEStreamClosing —— relay 正在关停，调用方等重启完再连。两者分开报，下一步不一样。
	errSSEStreamClosing = errors.New("sse stream hub shutting down")
)

// sseStreamStopped 表示补积压途中该收尾了（票到期 / 被挤掉 / 关停），reason 即 end 帧的原因。
type sseStreamStopped struct{ reason string }

func (s sseStreamStopped) Error() string { return "sse stream stopped: " + s.reason }

// ── 连接表 ──────────────────────────────────────────────────────────────────

type sseStreamSub struct {
	group string
	key   string
	// kick 容量 1：写入端只管「有新东西了」，多次唤醒合并成一次，读方再从库里按游标取。
	// 连接上因此没有任何内存队列——慢消费者积压的是库里的行，不是 relay 的内存。
	kick chan struct{}
	// superseded 在这条连接被更新的一条挤掉时关闭。
	superseded chan struct{}
	serial     uint64
}

// sseStreamHub 登记推送流连接。每条连接有两个归属：
//   - group（唤醒组）：写入时唤醒哪些连接——事件属于谁，就唤醒谁的全部连接；
//   - key（限额键）：同时开着的连接数按它计，超出时同一键下最早的让位。
//
// 委托事件流两者相同（账号 × 产品）；通知流唤醒按账号、限额按「账号 × 哪个产品的票」
// （账号本人的票单独一档）：别的产品连得再多，也挤不掉用户自己的那条。
type sseStreamHub struct {
	mu     sync.Mutex
	byKey  map[string]map[*sseStreamSub]struct{}
	groups map[string]map[*sseStreamSub]struct{}
	total  int
	serial uint64
	closed chan struct{}
	done   bool
	// limits 在每次登记时现取：同一键下的连接数上限（超出时最早的让位）与整个 hub 的总量上限（超出拒新）。
	limits func() (perKey, global int)
}

func newSSEStreamHub(limits func() (perKey, global int)) *sseStreamHub {
	return &sseStreamHub{
		byKey:  make(map[string]map[*sseStreamSub]struct{}),
		groups: make(map[string]map[*sseStreamSub]struct{}),
		closed: make(chan struct{}),
		limits: limits,
	}
}

func sseStreamKey(parts ...string) string { return strings.Join(parts, "\x00") }

// subscribe 登记一条连接。总量已满返回 errSSEStreamFull，正在关停返回 errSSEStreamClosing。
//
// 同一限额键下超出上限时**最早的那条让位**：桌面端崩溃重启留下的半开连接要等很久才会被 TCP 发现，
// 拒新连接会把重启后的客户端挡在门外。
func (h *sseStreamHub) subscribe(group, key string) (*sseStreamSub, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return nil, errSSEStreamClosing
	}
	perKey, global := h.limits()
	if peers := h.byKey[key]; len(peers) >= perKey {
		var oldest *sseStreamSub
		for sub := range peers {
			if oldest == nil || sub.serial < oldest.serial {
				oldest = sub
			}
		}
		h.removeLocked(oldest)
		close(oldest.superseded)
	}
	if h.total >= global {
		return nil, errSSEStreamFull
	}
	h.serial++
	sub := &sseStreamSub{
		group:      group,
		key:        key,
		kick:       make(chan struct{}, 1),
		superseded: make(chan struct{}),
		serial:     h.serial,
	}
	if h.byKey[key] == nil {
		h.byKey[key] = make(map[*sseStreamSub]struct{})
	}
	h.byKey[key][sub] = struct{}{}
	if h.groups[group] == nil {
		h.groups[group] = make(map[*sseStreamSub]struct{})
	}
	h.groups[group][sub] = struct{}{}
	h.total++
	return sub, nil
}

func (h *sseStreamHub) removeLocked(sub *sseStreamSub) bool {
	if _, found := h.byKey[sub.key][sub]; !found {
		return false
	}
	delete(h.byKey[sub.key], sub)
	if len(h.byKey[sub.key]) == 0 {
		delete(h.byKey, sub.key)
	}
	delete(h.groups[sub.group], sub)
	if len(h.groups[sub.group]) == 0 {
		delete(h.groups, sub.group)
	}
	h.total--
	return true
}

func (h *sseStreamHub) unsubscribe(sub *sseStreamSub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// 已被挤掉的连接在挤掉那一刻就出表了，这里什么都不做。
	h.removeLocked(sub)
}

// notify 唤醒这个唤醒组下所有开着的连接。事件已经提交，唤醒丢了也不丢事件——
// 但它是连接得知「有新东西」的唯一途径，所以每一条成功的追加都必须走到这里。
func (h *sseStreamHub) notify(parts ...string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.groups[sseStreamKey(parts...)] {
		select {
		case sub.kick <- struct{}{}:
		default:
		}
	}
}

// closeAll 在 relay 关停时让所有连接发出 end 帧后退出。http.Server.Shutdown 不会打断
// 正在写的长连接，不主动收尾的话关停要白等满超时。
func (h *sseStreamHub) closeAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.done {
		h.done = true
		close(h.closed)
	}
}

// ── 游标起点 ────────────────────────────────────────────────────────────────

// parseSSECursorHeaderOrQuery 取续传起点：Last-Event-ID 优先（它是断线前真正收到的最后一条），
// 其次 ?since=。present=false 表示两者都没给。
func parseSSECursorHeaderOrQuery(c *gin.Context) (cursor uint64, present, valid bool) {
	raw := strings.TrimSpace(c.GetHeader("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("since"))
	}
	if raw == "" {
		return 0, false, true
	}
	cursor, err := strconv.ParseUint(raw, 10, 64)
	return cursor, true, err == nil
}

// ── 写出 ────────────────────────────────────────────────────────────────────

type sseStreamWriter struct {
	w       gin.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

// put 写一段但不冲。每次写之前续一次写超时：对端持续在读就不会被误断，停着不读才会。
func (s sseStreamWriter) put(chunk string) error {
	// 测试用的 ResponseRecorder 不支持写超时，报 ErrNotSupported；真连接上一定支持。
	_ = s.rc.SetWriteDeadline(time.Now().Add(s.timeout))
	if _, err := s.w.WriteString(chunk); err != nil {
		return errSSEStreamWrite
	}
	return nil
}

func (s sseStreamWriter) flush() error {
	_ = s.rc.SetWriteDeadline(time.Now().Add(s.timeout))
	if err := s.rc.Flush(); err != nil {
		return errSSEStreamWrite
	}
	return nil
}

func (s sseStreamWriter) write(chunk string) error {
	if err := s.put(chunk); err != nil {
		return err
	}
	return s.flush()
}

// event 写一条带游标的事件帧（不冲）。body 必须是单行 JSON。
func (s sseStreamWriter) event(cursor uint64, body []byte) error {
	return s.put("id: " + strconv.FormatUint(cursor, 10) + "\ndata: " + string(body) + "\n\n")
}

// end 写最后一帧，告诉调用方这条连接为什么结束、下一步该怎么做。
func (s sseStreamWriter) end(reason string) error {
	return s.write("event: end\ndata: {\"reason\":\"" + reason + "\"}\n\n")
}

// clearDeadline 撤掉写超时：连接可能被复用给下一条请求，留着一个过去的期限会让它无故失败。
func (s sseStreamWriter) clearDeadline() {
	_ = s.rc.SetWriteDeadline(time.Time{})
}

// ── 收发循环 ────────────────────────────────────────────────────────────────

// sseCursorStream 描述一条已通过准入、已登记进连接表的推送流。
type sseCursorStream struct {
	hub          *sseStreamHub
	sub          *sseStreamSub
	cursor       uint64
	expiresAt    time.Time
	heartbeat    time.Duration
	writeTimeout time.Duration
	maxLifetime  time.Duration
	// preamble 可选：在补积压之前先写的帧（不冲）。
	preamble func(stream sseStreamWriter) error
	pageSize int
	// readPage 读 cursor 之后已提交的至多 limit 条，按游标升序，每条已编码成单行 JSON。
	readPage func(cursor uint64, limit int) ([]sseCursorFrame, error)
}

// sseCursorFrame 是一条待写出的事件：游标即 SSE 的 id。
type sseCursorFrame struct {
	cursor uint64
	body   []byte
}

// flushFrom 把 cursor 之后已提交的事件一页一页写完，返回写到的最后一个游标。
//
// 背压就在这里：下一页只在上一页写出去之后才读，写不动（对端不读）就卡在写超时上断开。
// 没有任何事件先读进内存排队。每读一页之前先问 stop：补积压可能要写很多页，一条票早已到期、
// 或已被新连接挤掉的连接不该把几千条写完才发现——停在已冲出去的游标上，交给调用方发 end。
func (s sseCursorStream) flushFrom(stream sseStreamWriter, cursor uint64, stop func() string) (uint64, error) {
	for {
		if reason := stop(); reason != "" {
			return cursor, sseStreamStopped{reason: reason}
		}
		frames, err := s.readPage(cursor, s.pageSize)
		if err != nil {
			return cursor, err
		}
		if len(frames) == 0 {
			return cursor, nil
		}
		// 游标是连续发的：读到的第一条必须紧接着上一条。接不上说明中间那段已经不在了
		// （落后超出保留窗口、或者被清理追上），停下来如实说，不跳过。
		if frames[0].cursor != cursor+1 {
			return cursor, sseStreamStopped{reason: sseEndCursorExpired}
		}
		for _, frame := range frames {
			if stream.event(frame.cursor, frame.body) != nil {
				return cursor, errSSEStreamWrite
			}
		}
		// 一页写完才冲一次；游标只在冲出去之后前移。
		if stream.flush() != nil {
			return cursor, errSSEStreamWrite
		}
		cursor = frames[len(frames)-1].cursor
		if len(frames) < s.pageSize {
			return cursor, nil
		}
	}
}

// run 写响应头并进入收发循环，直到对端断开、被挤掉、关停或票到期。调用方负责 unsubscribe。
func (s sseCursorStream) run(c *gin.Context) {
	ctx := c.Request.Context()
	lifetime := s.maxLifetime
	endReason := sseEndLifetime
	if !s.expiresAt.IsZero() {
		if untilExpiry := time.Until(s.expiresAt); untilExpiry < lifetime {
			lifetime, endReason = untilExpiry, sseEndTokenExpired
		}
	}
	deadline := time.Now().Add(lifetime)
	expiry := time.NewTimer(lifetime)
	defer expiry.Stop()
	heartbeat := time.NewTicker(s.heartbeat)
	defer heartbeat.Stop()

	header := c.Writer.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache, no-store")
	// nginx 默认缓冲上游响应，SSE 会被攒着不发。
	header.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	stream := sseStreamWriter{w: c.Writer, rc: http.NewResponseController(c.Writer), timeout: s.writeTimeout}
	defer stream.clearDeadline()
	if stream.put("retry: 5000\n\n") != nil {
		return
	}
	if s.preamble != nil && s.preamble(stream) != nil {
		return
	}
	if stream.flush() != nil {
		return
	}

	// 只在两个时刻读库：刚连上（补积压）与被写入唤醒。心跳只写一行注释，不查库——
	// 连接空闲时服务端这一侧没有任何周期查询。
	stopReason := func() string {
		select {
		case <-s.sub.superseded:
			return sseEndSuperseded
		case <-s.hub.closed:
			return sseEndShutdown
		default:
		}
		if !time.Now().Before(deadline) {
			return endReason
		}
		return ""
	}
	cursor := s.cursor
	flush := func() bool {
		next, err := s.flushFrom(stream, cursor, stopReason)
		cursor = next
		var stopped sseStreamStopped
		switch {
		case err == nil:
			return true
		case errors.As(err, &stopped):
			_ = stream.end(stopped.reason)
		case !errors.Is(err, errSSEStreamWrite):
			_ = stream.end(sseEndUnavailable)
		}
		return false
	}
	if !flush() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.sub.kick:
			if !flush() {
				return
			}
		case <-heartbeat.C:
			if stream.write(": ping\n\n") != nil {
				return
			}
		case <-s.sub.superseded:
			_ = stream.end(sseEndSuperseded)
			return
		case <-s.hub.closed:
			_ = stream.end(sseEndShutdown)
			return
		case <-expiry.C:
			_ = stream.end(endReason)
			return
		}
	}
}

// groupNames 返回当前有连接的全部唤醒组（给「对所有在线连接各推一次」的场景用）。
func (h *sseStreamHub) groupNames() []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.groups))
	for group := range h.groups {
		out = append(out, group)
	}
	return out
}
