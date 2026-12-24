package relay

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// 菜单点选的结局回执（term.menu.result）：网页点选与 MCP 应答菜单都经 selectTermMenuAs，这里负责把 daemon 的结局
// 送回发起方，让点选永远有一个交代——applied / failed(原因码) / unconfirmed（等不到 daemon 的回执）。
//
// 只对声明了 term.menu-result.v1 的 daemon 等回执：旧 daemon 从不回，等它只会白等；relay 自己的拒绝
// （没找到会话、无权限、只读观察、机器不在线）不论新旧 daemon 都立刻回 failed。

// 自由输入与多选勾选的上限：daemon 自己还会再裁（文字 500 字），这里只拦明显越界的载荷，不让它进到终端那一侧。
const (
	termMenuTextMaxBytes = 4096
	termMenuPicksMax     = 64
)

// checkTermMenuPayload 在路由前拦下形状不对的 text / picks；题目层面的对错（这一项收不收字、是不是多选）由 daemon 对着屏幕判。
func checkTermMenuPayload(cmd wire.TermMenuSelect) string {
	if len(cmd.Text) > termMenuTextMaxBytes {
		return wire.MenuReasonTextRejected
	}
	if len(cmd.Picks) > termMenuPicksMax {
		return wire.MenuReasonPicksInvalid
	}
	seen := make(map[int]bool, len(cmd.Picks))
	for _, p := range cmd.Picks {
		if p < 0 || p > termMenuPicksMax || seen[p] {
			return wire.MenuReasonPicksInvalid
		}
		seen[p] = true
	}
	return ""
}

var termMenuResultWait = 10 * time.Second // 测试里会缩短

type termMenuWait struct {
	origin        *wsConn // 网页点选的发起连接；MCP 为 nil
	clientRequest string
	sessionID     string
	machineID     string
	menuID        string
	done          chan wire.TermMenuResult // MCP 等结局用，容量 1
	mu            sync.Mutex               // 守 timer：定时器回调（finish）可能先于登记收尾去读它
	timer         *time.Timer
}

func (a *App) beginTermMenuWait(w *termMenuWait) string {
	request := uuid.NewString() // 不让浏览器挑别人在等的回执编号
	// 登记与装定时器在 w.mu 内一并完成：finish 要先拿到这把锁才读 timer，所以不会读到半截，
	// 也不会因为回调先跑而漏掉收尾（回调拿不到锁就等到赋值完成，之后照常收尾）。
	w.mu.Lock()
	a.termMenuWaits.Store(request, w)
	// poll-ok: 主信号是 term.menu.result；该定时器只是丢回执时的「未确认」出口，不轮询状态。
	w.timer = time.AfterFunc(termMenuResultWait, func() { a.finishTermMenuWait(request, wire.TermMenuUnconfirmed, "no_reply") })
	w.mu.Unlock()
	return request
}

func (a *App) finishTermMenuWait(request, result, reason string) {
	v, ok := a.termMenuWaits.LoadAndDelete(request)
	if !ok {
		return
	}
	w := v.(*termMenuWait)
	w.mu.Lock()
	if w.timer != nil {
		w.timer.Stop()
	}
	w.mu.Unlock()
	res := wire.TermMenuResult{SessionID: w.sessionID, MenuID: w.menuID, RequestID: w.clientRequest, Result: result, Reason: reason}
	if w.origin != nil {
		if f, err := wire.NewFrame(wire.TypeTermMenuResult, res); err == nil {
			w.origin.enqueue(f)
		}
	}
	if w.done != nil {
		w.done <- res
	}
}

func (a *App) noteDaemonTermMenuResult(machineID string, ev wire.TermMenuResult) {
	if ev.RequestID == "" || (ev.Result != wire.TermMenuApplied && ev.Result != wire.TermMenuFailed) {
		return
	}
	v, ok := a.termMenuWaits.Load(ev.RequestID)
	if !ok {
		return
	}
	w := v.(*termMenuWait)
	if w.machineID != machineID || w.sessionID != ev.SessionID {
		return // 别的机器 / 别的会话不能替这一次点选回结局
	}
	a.finishTermMenuWait(ev.RequestID, ev.Result, ev.Reason)
}

// routeWebTermMenuSelect 是网页点选的入口。旧网页不带 requestId：照旧直接点，不回。
func (a *App) routeWebTermMenuSelect(actor string, origin *wsConn, cmd wire.TermMenuSelect) {
	if origin == nil || cmd.RequestID == "" {
		a.selectTermMenuAs(actor, origin, cmd)
		return
	}
	client := cmd.RequestID
	reply := func(result, reason string) {
		if f, err := wire.NewFrame(wire.TypeTermMenuResult, wire.TermMenuResult{SessionID: cmd.SessionID, MenuID: cmd.MenuID, RequestID: client, Result: result, Reason: reason}); err == nil {
			origin.enqueue(f)
		}
	}
	if len(client) > 96 {
		reply(wire.TermMenuFailed, "internal")
		return
	}
	machine, _ := a.sessions.MachineOf(cmd.SessionID)
	if a.hub == nil || !a.hub.DaemonSupportsTermMenuResult(machine) {
		// 旧 daemon 不回结局：能交给它就交，relay 自己判的拒绝照样如实回；其余网页自己按「没有收到回应」处理。
		cmd.RequestID = ""
		if code := a.selectTermMenuAs(actor, origin, cmd); code != "" {
			reply(wire.TermMenuFailed, code)
		}
		return
	}
	request := a.beginTermMenuWait(&termMenuWait{origin: origin, clientRequest: client, sessionID: cmd.SessionID, machineID: machine, menuID: cmd.MenuID})
	cmd.RequestID = request
	if code := a.selectTermMenuAs(actor, origin, cmd); code != "" {
		a.finishTermMenuWait(request, wire.TermMenuFailed, code)
	}
}

// selectTermMenuAwait 是 MCP 应答菜单的入口：同一个 selectTermMenuAs，并同步等 daemon 的结局。
// supported=false：这台机器的 daemon 太旧、不回结局，调用方只能说「已交给终端」。code 非空是 relay 自己的拒绝。
func (a *App) selectTermMenuAwait(ctx context.Context, actor string, cmd wire.TermMenuSelect) (res wire.TermMenuResult, supported bool, code string) {
	machine, _ := a.sessions.MachineOf(cmd.SessionID)
	if a.hub == nil || !a.hub.DaemonSupportsTermMenuResult(machine) {
		cmd.RequestID = ""
		return wire.TermMenuResult{}, false, a.selectTermMenuAs(actor, nil, cmd)
	}
	done := make(chan wire.TermMenuResult, 1)
	request := a.beginTermMenuWait(&termMenuWait{clientRequest: cmd.RequestID, sessionID: cmd.SessionID, machineID: machine, menuID: cmd.MenuID, done: done})
	cmd.RequestID = request
	if code := a.selectTermMenuAs(actor, nil, cmd); code != "" {
		a.finishTermMenuWait(request, wire.TermMenuFailed, code)
		<-done
		return wire.TermMenuResult{}, true, code
	}
	select {
	case res = <-done:
		return res, true, ""
	case <-ctx.Done():
		a.finishTermMenuWait(request, wire.TermMenuUnconfirmed, "cancelled")
		return <-done, true, ""
	}
}
