package relay

import (
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// remote_req_router.go —— 跨机委派响应的「reqId→发起 daemon 连接」定向回投。
//
// 仿 file_req_router.go（web 侧文件响应回投）：区别是**发起方是另一台 daemon 连接**（不是 web）。
// 发起 daemon 发 remote.exec/agent.request → relay 授权放行后记 reqId→（发起连接 + 发起机 + 目标机 + 动作 +
// 命令摘要 + 响应帧类型）；目标 daemon 回 remote.*.response 时**只定向回发起连接**（+ 目标机身份复核，
// 防别的 daemon 冒名回投他人 reqId）。reqId 未登记（连接已断 / relay 重启 / 伪造）→ **诚实丢弃，绝不回退广播**
// （file_transfer.go dropConn 那条泄露口红线同理）。
//
// 有界性（照 file_req_router）：① 终态响应到达即 consume 删项；② 发起 daemon 断开（dropConn）清其全部登记；
// ③ TTL 兜底清 + 硬上界 maxRemoteReqEntries 逐出最旧。防抢占：登记项绑 originMachine，同 reqId 若已被**另一
// 未过期 origin** 占用则拒覆盖（UUIDv4 下无实际可利用性，纵深一层）。

// remoteReqTTL 跨机请求来源记录存活窗口：跨机调用通常秒级；relay 侧看门狗超时（remoteReqTimeout）远小于它，
// 正常路径 consume 早已删项，TTL 只兜底清「连接断在响应前」的残留。
const remoteReqTTL = 70 * time.Minute

// maxRemoteReqEntries 在途跨机请求登记硬上界：达上界再 record 逐出最旧一项，防 TTL 窗口内被灌爆内存。
const maxRemoteReqEntries = 8192

// remoteReqOrigin 记一次跨机请求的发起来源 + 回投所需上下文。
type remoteReqOrigin struct {
	external      func(wire.Frame)
	conn          *wsConn   // 发起 daemon 连接（响应 / 超时 error 定向回投它）；console 来源为 nil
	console       bool      // 控制台来源：无发起 daemon 连接，回投不转发（只更新委派任务终态 + 审计）
	originMachine string    // 发起机（relay 登记身份，防抢占键 + 审计）；console 为空
	owner         string    // 授权时确认的共同 owner；响应计费复用，避免完成态再查 DB 失败而漏账/错账
	originActor   string    // daemon 自报的发起主体（不可信，仅审计留证）；console 为已验签 actor（权威）
	targetMachine string    // 路由目标（响应回投前复核回投者身份 = 它）
	action        string    // wire.RemoteActionExec / RemoteActionAgent（超时构 error 用）
	command       string    // 命令 / prompt 摘要（超时 / 完成审计用）
	respType      wire.Type // 该请求对应的响应帧类型（超时构诚实 error 用对的类型）
	at            time.Time
}

// remoteReqRouter 是 reqId→发起来源 的有界映射（TTL + 连接断开 + 硬上界三重回收）。
type remoteReqRouter struct {
	mu  sync.Mutex
	m   map[string]remoteReqOrigin
	ttl time.Duration
	now func() time.Time
}

func newRemoteReqRouter() *remoteReqRouter {
	return &remoteReqRouter{m: map[string]remoteReqOrigin{}, ttl: remoteReqTTL, now: time.Now}
}

// record 登记一次跨机请求来源（reqId / conn 任一空 → 不登记：其响应据此被诚实丢弃，不回退广播）。
//   - 同 reqId 已被另一未过期 origin 占用 → 拒覆盖（防抢占越权）。
//   - 达硬上界再插入新键 → 先逐出最旧一项。
func (r *remoteReqRouter) record(reqID string, o remoteReqOrigin) {
	// console 来源无发起 daemon 连接（conn==nil 合法）：仍登记以支持 consumeResponse 复核 + 看门狗超时，
	// 回投时不转发（handleRemoteResponse 据 console/conn==nil 只更新委派任务终态 + 审计）。
	if reqID == "" || (o.conn == nil && !o.console && o.external == nil) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	if existing, ok := r.m[reqID]; ok && existing.originMachine != o.originMachine && r.now().Sub(existing.at) <= r.ttl {
		return // 另一 origin 已占用该 reqId 且未过期：拒覆盖（纵深防御）
	}
	if _, dup := r.m[reqID]; !dup && len(r.m) >= maxRemoteReqEntries {
		r.evictOldestLocked()
	}
	o.at = r.now()
	r.m[reqID] = o
}

// consume 取并删（超时看门狗触发时调，与 consumeResponse 竞争由本锁裁定谁先谁独得）。过期视作无。
func (r *remoteReqRouter) consume(reqID string) (remoteReqOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.takeLocked(reqID)
}

// consumeResponse 供**目标机回投响应**取并删：**原子复核**回投者 = 当初被路由的目标机才 take。
// 回投者不符 → 不删、返回 false（防别的 daemon 冒名回投同 reqId 把发起方的合法请求「消费」掉——
// 消费前置校验，绝不 consume-then-check 留下可被抢删的窗口）。过期视作无。
func (r *remoteReqRouter) consumeResponse(reqID, responder string) (remoteReqOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.m[reqID]
	if !ok || o.targetMachine != responder {
		return remoteReqOrigin{}, false
	}
	return r.takeLocked(reqID)
}

// takeLocked 删并返回 reqId 项（调用方持锁）；过期视作无。
func (r *remoteReqRouter) takeLocked(reqID string) (remoteReqOrigin, bool) {
	o, ok := r.m[reqID]
	if !ok {
		return remoteReqOrigin{}, false
	}
	delete(r.m, reqID)
	if r.now().Sub(o.at) > r.ttl {
		return remoteReqOrigin{}, false
	}
	return o, true
}

// dropConn 清某发起 daemon 连接的全部在途登记（连接断开即回收，不等 TTL / 看门狗）。
func (r *remoteReqRouter) dropConn(conn *wsConn) {
	if conn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, o := range r.m {
		if o.conn == conn {
			delete(r.m, k)
		}
	}
}

func (r *remoteReqRouter) pruneLocked() {
	now := r.now()
	for k, o := range r.m {
		if now.Sub(o.at) > r.ttl {
			delete(r.m, k)
		}
	}
}

func (r *remoteReqRouter) evictOldestLocked() {
	var oldestKey string
	var oldestAt time.Time
	first := true
	for k, o := range r.m {
		if first || o.at.Before(oldestAt) {
			oldestKey, oldestAt, first = k, o.at, false
		}
	}
	if !first {
		delete(r.m, oldestKey)
	}
}
