package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// 终端排队的「强制送达」让智能体处理它自己的排队。Claude 分支由 daemon 先把钩子待取的消息放进 Claude 的排队，再按一次立即发送键（Ctrl+X Ctrl+S）。
//
// 这里发送控制输入，轮次和阶段由 daemon 上报（T2、T3）。对需要打断标记的厂商，
// 随后那次 cancelled 结束会保留排队条的自动送出模式（T4，stagedOnTurnDone）。

const (
	// Claude Code 2.1.275 首次支持 chat:sendNow。
	claudeQueueForceMinVersion = "2.1.275"
	claudeQueueForceUpgrade    = "claude_send_now_upgrade_required"

	// queueForceReplayTTL：同一个幂等键在这段时间里只发起一次强制送达。
	queueForceReplayTTL = 10 * time.Minute
	// queueForceMarkTTL：「由强制送达发起」的标记最多认这么久。打断后智能体可能要先停住手上的工具调用，
	// 现场样本（2026-11-08 15:09:51，Codex）是十几秒；留到两分钟，过期没等到结束就作废，不残留。
	queueForceMarkTTL = 2 * time.Minute
)

var escB64 = base64.StdEncoding.EncodeToString([]byte{0x1b})

// openCodeForceEscGap 是 OpenCode 强制送达两个 ESC 之间的间隔：OpenCode 的第一次 Esc 只提示，5 秒内再按一次才打断。
// 300 ms 远大于实测能用的 80 ms、远小于 5 s，且两帧 term.input 分开写，不让两个 ESC 落进同一次读被当成 Alt+Esc。
var openCodeForceEscGap = 300 * time.Millisecond

type queueForceKey struct{ actor, session, key string }

type queueForceEntry struct {
	at  time.Time
	res queueForceResult
	err error
}

// queueForceState 挂在 App 上：幂等记录与「由强制送达发起」的标记。relay 单实例，进程内即可。
type queueForceState struct {
	mu      sync.Mutex // 只管 entries；持有它时会去写终端，所以标记另用一把锁
	entries map[queueForceKey]queueForceEntry
	markMu  sync.Mutex
	marks   map[string]time.Time // 会话 → 标记到期时刻
}

// queueForceResult 是网页与 MCP 共用的回执。
type queueForceResult struct {
	Status string `json:"status"` // sent：强制送达已下发
	Queued int    `json:"queued"` // 下发时终端排队里有几条云鸢送的话
	// Resubmit：Codex 停下后 daemon 会不会把 codex 排队里最前面的那条单独发出（走官方接口的 codex 对话）。
	Resubmit bool `json:"resubmit"`
}

// nativeQueuedCount 数这个对话里停在智能体自己排队里的云鸢消息（写进去了、还没被取走）。
func (a *App) nativeQueuedCount(ctx context.Context, sid string) (int, error) {
	rows, err := a.deliveries.list(ctx, "", sid, false)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range rows {
		if d.State == "done" && d.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(d.Reason) ||
			hookWaiting(d) {
			n++
		}
	}
	return n, nil
}

// forceQueuedNow 是网页气泡上的「强制送达」与 MCP send_queued_now 的同一个服务端操作。
func (a *App) forceQueuedNow(ctx context.Context, actor, sid, key string) (queueForceResult, error) {
	if strings.TrimSpace(key) == "" || utf8.RuneCountInString(key) > 128 {
		return queueForceResult{}, errors.New("invalid_input")
	}
	s, code := a.deliverySession(actor, sid, true)
	if code != "" {
		return queueForceResult{}, errors.New(code)
	}
	k := queueForceKey{actor, sid, key}
	f := &a.queueForce
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for old, e := range f.entries {
		if now.Sub(e.at) >= queueForceReplayTTL {
			delete(f.entries, old)
		}
	}
	if e, ok := f.entries[k]; ok {
		return e.res, e.err
	}
	res, err := a.sendQueueForceInput(ctx, actor, s)
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errDeliveryUnavailable)) {
		return res, err // 没碰终端的暂时性失败不占幂等键：同一个键重试可以再来
	}
	if f.entries == nil {
		f.entries = make(map[queueForceKey]queueForceEntry)
	}
	f.entries[k] = queueForceEntry{at: now, res: res, err: err}
	return res, err
}

func (a *App) sendQueueForceInput(ctx context.Context, actor string, s Session) (res queueForceResult, err error) {
	defer func() {
		result, detail := "sent", ""
		if err != nil {
			result, detail = "failed", textx.TruncForAudit("reason="+err.Error())
		}
		if a.audit != nil {
			a.audit.Log(AuditEntry{Kind: "session.queue.force", Actor: actor, MachineID: s.MachineID, SessionID: s.ID, Result: result, Detail: detail})
		}
	}()
	if a.hub == nil || !a.hub.DaemonOnline(s.MachineID) {
		return res, errors.New("machine_offline")
	}
	mode := a.sessionSendNowMode(s)
	if isACPSession(s) && mode != wire.SendNowTurnEnd {
		return res, errors.New("nothing_queued")
	}
	queued, err := a.nativeQueuedCount(ctx, s.ID)
	if err != nil {
		return res, errDeliveryUnavailable
	}
	if queued == 0 {
		return res, errors.New("nothing_queued")
	}
	if mode == wire.SendNowTurnEnd {
		if err := a.forceManagedQueue(ctx, actor, s, ""); err != nil {
			return res, err
		}
		return queueForceResult{Status: "sent", Queued: queued, Resubmit: true}, nil
	}
	vendor := wire.VendorOf(s.Vendor)
	if _, known := wire.VendorSpecByName(vendor); !known {
		vendor = wire.VendorOf(s.Agent)
	}
	input := escB64
	claude := vendor == "claude-code"
	if claude {
		info, _ := a.reportedAgentInfo(s.MachineID, vendor)
		lock, _ := agents.Lookup(vendor)
		behind, known := agentVersionBehind(lock, info.Version, claudeQueueForceMinVersion)
		if !known {
			return res, errDeliveryUnavailable
		}
		if behind {
			return res, errors.New(claudeQueueForceUpgrade)
		}
		if a.hub.DaemonSupportsClaudeForceEsc(s.MachineID) {
			if err := a.forceManagedQueue(ctx, actor, s, escB64); err != nil {
				return res, err
			}
			return queueForceResult{Status: "sent", Queued: queued}, nil
		}
		// 兼容旧 daemon 的原生立即发送。它可在同一轮内提交，轮末为 completed，不打标记。
		input = base64.StdEncoding.EncodeToString([]byte(wire.ClaudeSendNowKeys))
	} else {
		// 标记先于按键落下：智能体报来的 cancelled 结束可能先于这里返回。
		a.markQueueForce(s.ID)
	}
	codexResubmit := (wire.VendorOf(s.Vendor) == "codex" || wire.VendorOf(s.Agent) == "codex") && a.hub.DaemonSupportsCodexAppServer(s.MachineID)
	press := func() bool {
		if code := a.relayTermInput(actor, nil, wire.TermInput{SessionID: s.ID, DataB64: input, Intent: wire.TermInputIntentForceQueued}); code != "" {
			if !claude {
				a.takeQueueForceMark(s.ID)
			}
			err = errors.New(code)
			return false
		}
		return true
	}
	if !press() {
		return res, err
	}
	if vendor == "opencode" {
		// OpenCode：ESC → 300 ms → ESC（KZ2 Q3）。这一下不是在等状态，是两次按键之间的固定间隔。
		time.Sleep(openCodeForceEscGap) // poll-ok: 不等任何状态，OpenCode 第二次 Esc 才打断，两次按键须间隔 openCodeForceEscGap
		if !press() {
			return res, err
		}
	}
	return queueForceResult{Status: "sent", Queued: queued, Resubmit: codexResubmit}, nil
}

func (a *App) forceManagedQueue(ctx context.Context, actor string, s Session, input string) error {
	id := uuid.NewString()
	wait := &webTermInputWait{sessionID: s.ID, machineID: s.MachineID, result: make(chan wire.TermInputResult, 1)}
	a.termInputWaits.Store(id, wait)
	defer a.termInputWaits.Delete(id)
	a.markQueueForce(s.ID)
	if code := a.relayTermInput(actor, nil, wire.TermInput{SessionID: s.ID, DataB64: input, Intent: wire.TermInputIntentForceQueued, RequestID: id}); code != "" {
		a.takeQueueForceMark(s.ID)
		return errors.New(code)
	}
	timer := time.NewTimer(wire.DeliverReceiptWait)
	defer timer.Stop()
	select {
	case res := <-wait.result:
		if res.Result != "written" {
			a.takeQueueForceMark(s.ID)
			return errors.New(res.Reason)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errDeliveryUnavailable
	}
}

// markQueueForce 记下「这个对话随后的那次 cancelled 结束由强制送达发起」。
// 期限在取的时候判（takeQueueForceMark）；落新标记时顺手清掉别的对话已过期的，不靠计时器。
func (a *App) markQueueForce(sid string) {
	f := &a.queueForce
	f.markMu.Lock()
	defer f.markMu.Unlock()
	now := time.Now()
	if f.marks == nil {
		f.marks = make(map[string]time.Time)
	}
	for old, until := range f.marks {
		if !now.Before(until) {
			delete(f.marks, old)
		}
	}
	f.marks[sid] = now.Add(queueForceMarkTTL)
}

// takeQueueForceMark 取走标记：还在期限内回 true。只取一次，之后的 cancelled 结束照常算用户停下。
func (a *App) takeQueueForceMark(sid string) bool {
	f := &a.queueForce
	f.markMu.Lock()
	defer f.markMu.Unlock()
	until, ok := f.marks[sid]
	delete(f.marks, sid)
	return ok && time.Now().Before(until)
}

// postSessionQueueForce：POST /v1/sessions/:id/queue/force，body {idempotencyKey}。
// 成功回 200；失败回 {error: 码}，网页按码出话（nothing_queued：那条刚好已经被取走了；machine_offline：电脑不在线）。
func (a *App) postSessionQueueForce(c *gin.Context) {
	if !a.isUserWebSession(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "user_identity_required"})
		return
	}
	var in struct {
		Key string `json:"idempotencyKey"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return
	}
	res, err := a.forceQueuedNow(c.Request.Context(), webActor(c), c.Param("id"), in.Key)
	if err != nil {
		status := http.StatusServiceUnavailable
		switch err.Error() {
		case "not_found":
			status = http.StatusNotFound
		case "forbidden":
			status = http.StatusForbidden
		case "invalid_input":
			status = http.StatusBadRequest
		case "nothing_queued", "unsupported_session", "session_unavailable", wire.DeliverReasonForceNotStopped, claudeQueueForceUpgrade,
			wire.WaitDraft, wire.WaitAnswer, wire.WaitTerminal:
			status = http.StatusConflict
		}
		code := err.Error()
		if errors.Is(err, errDeliveryUnavailable) {
			code = "unavailable"
		}
		c.JSON(status, gin.H{"error": code})
		return
	}
	c.JSON(http.StatusOK, res)
}
