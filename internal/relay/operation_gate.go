package relay

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type openGates struct{}

func (openGates) Check(context.Context, string, string, string, string) *ext.Denial { return nil }
func (openGates) Concurrency(context.Context, string, string) (int, string, *ext.Denial) {
	return -1, "", nil
}

func (a *App) allowHTTP(c *gin.Context, op, actor, machine string) bool {
	_, allowed := a.allowHTTPDenial(c, op, actor, machine)
	return allowed
}

func (a *App) peekGate(ctx context.Context, op, actor, machine string) *ext.Denial {
	return a.gateProvider().Check(ctx, op, actor, machine, "")
}

func (a *App) allowHTTPDenial(c *gin.Context, op, actor, machine string) (*ext.Denial, bool) {
	ctx := ext.WithGateBearer(c.Request.Context(), webBearerToken(c))
	if d := a.peekGate(ctx, op, actor, machine); d != nil {
		c.JSON(d.HTTPStatus, d.Body)
		return d, false
	}
	return nil, true
}
func (a *App) evaluateGate(op, actor, machine string) (bool, string, string) {
	if d := a.gateProvider().Check(context.Background(), op, actor, machine, ""); d != nil {
		return false, d.Code, d.Message
	}
	return true, "", ""
}
func (a *App) allowSessionInput(actor, machine, session string) bool {
	d := a.gateProvider().Check(context.Background(), ext.GateSessionInput, actor, machine, session)
	if d == nil {
		return true
	}
	if session != "" && a.inputDenyThr.allow(session, time.Now()) {
		a.emitStartDenied(machine, d.Code, d.Message)
	}
	return false
}

// concurrentIsUnlimited 报告一个并发上限取值是否表示「不限」。
func concurrentIsUnlimited(maxConcurrent int) bool { return ext.ConcurrentIsUnlimited(maxConcurrent) }

// concurrentSlots 是报价里的「还剩几个并发名额」：不限返回 (nil, true)，有限返回 (剩余，false)，超额按 0。
func concurrentSlots(maxConcurrent, running int) (*int, bool) {
	if concurrentIsUnlimited(maxConcurrent) {
		return nil, true
	}
	remaining := maxConcurrent - running
	if remaining < 0 {
		remaining = 0
	}
	return &remaining, false
}

// accountLimitForDispatch 是行动调度里的账号并发口径：不限折成一个足够大的数，
// 让下游的容量运算（取各层上限的最小值、剩余名额）原样工作；实际并发仍受项目与机器上限约束。
func accountLimitForDispatch(maxConcurrent int) int {
	if concurrentIsUnlimited(maxConcurrent) {
		return accountUnlimitedDispatchCap
	}
	return maxConcurrent
}

// accountUnlimitedDispatchCap 是不限折成的大数（1048576）；只在内存里给容量运算用，不对外发。
const accountUnlimitedDispatchCap = 1 << 20

func accountCode(code string) string {
	if code == "" {
		return ActionDispatchAccountLimit
	}
	return code
}
func dispatchConcurrencyReason(reason string) bool {
	return reason == ActionDispatchConcurrency || strings.HasSuffix(reason, "_concurrency_limit")
}

// inputDenyThrottle 按会话节流输入拒绝的 session.error 回投。纯内存、机会式回收超窗旧条目。
type inputDenyThrottle struct {
	mu     sync.Mutex
	last   map[string]time.Time
	window time.Duration
}

func newInputDenyThrottle(window time.Duration) *inputDenyThrottle {
	return &inputDenyThrottle{last: map[string]time.Time{}, window: window}
}

// allow 报告是否应为该会话回投一条 denial（true = 应回投并记录时刻）。顺带回收超 window*4 的陈旧条目
// （会话早已结束）保 map 有界——被拒会话集本就极小（被拒后仍有输入的会话），逐调用扫描成本可忽略。
func (t *inputDenyThrottle) allow(sessionID string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for sid, ts := range t.last {
		if now.Sub(ts) > t.window*4 {
			delete(t.last, sid)
		}
	}
	if ts, ok := t.last[sessionID]; ok && now.Sub(ts) < t.window {
		return false
	}
	t.last[sessionID] = now
	return true
}
