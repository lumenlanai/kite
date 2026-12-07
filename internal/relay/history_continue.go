package relay

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/relay/cache"

	"github.com/lumenlanai/kite/wire"
)

// 「继续」的可用条件：打开一条历史对话时 relay 现问一次那台电脑，
// 只有「在线 + 本机原生记录还在 + 这家能续接 + 这是会话的主对话」时才画「继续」。
// 按钮可见性只来自本次现查结果（R6），不用缓存的 Session.Resumable；同一对话 5 秒内重复打开复用上一次。

const resumeCheckTimeout = 3 * time.Second

type resumeCheckFlight struct {
	session string
	actor   string
	ch      chan wire.SessionResumeCheckResult
	until   time.Time
}

type resumeCheckKey struct {
	app            *App
	actor, session string
}
type resumeCheckRouter struct {
	mu      sync.Mutex
	pending map[string]*resumeCheckFlight
	facts   *cache.External[resumeCheckKey, wire.HistoryContinue]
}

var resumeChecks = resumeCheckRouter{pending: map[string]*resumeCheckFlight{}}

func init() {
	resumeChecks.facts = cache.NewExternal(cache.NewRegistry(cache.NoopBus(), nil), cache.ExternalSpec[resumeCheckKey, wire.HistoryContinue]{
		Name: "cl.history.resume-availability", Source: "daemon.session.resume.check", TTL: 5 * time.Second, MaxStale: 5 * time.Second, MaxEntries: 4096,
		Owner: func(k resumeCheckKey) string { return k.actor },
		Load: func(ctx context.Context, k resumeCheckKey) (wire.HistoryContinue, bool, error) {
			out := k.app.probeResumeAvailability(ctx, k.actor, k.session)
			if out.Reason == wire.ContinueReasonCheckTimeout {
				return out, false, context.DeadlineExceeded
			}
			return out, true, nil
		},
	})
}

// continueFacts 是判定「继续」可用性要用到的事实，一处收齐（单测按约定 的八行表驱动它）。
type continueFacts struct {
	accessible    bool // 会话存在且这个 actor 看得见
	main          bool // 是会话的主对话（成员对话、交接前的主持不是）
	resuming      bool // 同一会话的续接正在途
	active        bool // 与 Session.EndedAt 同源，进行中的对话不给历史继续入口
	machineOnline bool
	hasConn       bool // 拿得到这台机器的 daemon 连接
	capCheck      bool // daemon 声明了 session.resume.check.v1
	flagResumable bool // hello 里报的 Session.Resumable（只有旧 daemon 才用）
	timeout       bool
	result        wire.SessionResumeCheckResult
}

// decideContinue 是那张八行表的唯一实现：每行只让一个事实为真，结果与约定 一致。
func decideContinue(f continueFacts) wire.HistoryContinue {
	switch {
	case !f.accessible:
		return wire.HistoryContinue{Available: false, Reason: wire.ContinueReasonNotFound}
	case !f.main:
		return wire.HistoryContinue{Available: false, Reason: wire.ContinueReasonNotMain}
	case f.resuming:
		return wire.HistoryContinue{Available: false, Reason: wire.ContinueReasonResuming}
	case f.active:
		return wire.HistoryContinue{Available: false, Reason: wire.ContinueReasonSessionActive}
	case !f.machineOnline || !f.hasConn:
		return wire.HistoryContinue{Available: false, Reason: wire.ContinueReasonMachineOffline}
	case !f.capCheck:
		// 旧 daemon 不认现查帧：退回 hello 旗标（同今天的可见性，不放大也不缩小）。
		return wire.HistoryContinue{Available: f.flagResumable, Reason: wire.ContinueReasonCheckedByFlag}
	case f.timeout:
		return wire.HistoryContinue{Available: false, Reason: wire.ContinueReasonCheckTimeout}
	case !f.result.Available:
		return wire.HistoryContinue{Available: false, Reason: f.result.Reason}
	}
	return wire.HistoryContinue{Available: true}
}

// continueCheck 现算一段已结束对话的「继续」可用性：先收事实，再交给 decideContinue 判；
// 要问那台电脑时走共用的 5 秒事实缓存（同一对话 5 秒内重复打开复用上一次）。
func (a *App) continueCheck(ctx context.Context, actor, sid string) wire.HistoryContinue {
	sess, ok := a.sessions.Get(sid)
	f := continueFacts{accessible: ok && a.sessionAccessibleTo(actor, sid), main: true}
	if !f.accessible {
		return decideContinue(f)
	}
	// 只有会话的主对话能继续：成员对话、交接前的主持都不行。
	if sess.TaskID != "" && a.tasks != nil {
		if task, found, err := a.tasks.GetTask(ctx, sess.TaskID); err == nil && found {
			if task.MainSessionID != "" && task.MainSessionID != sid {
				f.main = false
			}
		}
	}
	f.resuming = a.resumeInflight != nil && a.resumeInflight.active(sid)
	f.active = sess.EndedAt == nil
	if f.active || f.resuming || !f.main {
		return decideContinue(f)
	}
	f.machineOnline = a.hub != nil && a.hub.DaemonOnline(sess.MachineID)
	f.flagResumable = sess.Resumable
	if !f.machineOnline {
		return decideContinue(f)
	}
	conn, ok := a.hub.DaemonConn(sess.MachineID)
	f.hasConn = ok
	f.capCheck = ok && conn.sessionResumeCheckCap
	if !f.hasConn || !f.capCheck {
		return decideContinue(f)
	}
	out, _, err := resumeChecks.facts.Get(ctx, resumeCheckKey{app: a, actor: actor, session: sid})
	if err != nil {
		f.timeout = true
		return decideContinue(f)
	}
	return out
}

// probeResumeAvailability 真去问一次那台电脑（缓存未命中时由 resumeChecks.facts 调）。
// 前置条件已在 continueCheck 判过，这里只补「发得出去 / 等到回音 / 回音是什么」三项事实，
// 结论同样交给 decideContinue。
func (a *App) probeResumeAvailability(ctx context.Context, actor, sid string, expectedGeneration ...uint64) wire.HistoryContinue {
	sess, ok := a.sessions.Get(sid)
	if !ok {
		return decideContinue(continueFacts{})
	}
	f := continueFacts{accessible: true, main: true, machineOnline: true, hasConn: true, capCheck: true}
	now := time.Now()
	id := uuid.NewString()
	flight := &resumeCheckFlight{session: sid, actor: actor, ch: make(chan wire.SessionResumeCheckResult, 1), until: now.Add(resumeCheckTimeout)}
	resumeChecks.mu.Lock()
	resumeChecks.pending[id] = flight
	resumeChecks.mu.Unlock()
	defer func() {
		resumeChecks.mu.Lock()
		delete(resumeChecks.pending, id)
		resumeChecks.mu.Unlock()
	}()

	frame, err := wire.NewFrame(wire.TypeSessionResumeCheck, wire.SessionResumeCheck{SessionID: sid, RequestID: id})
	if err != nil {
		f.timeout = true
		return decideContinue(f)
	}
	if len(expectedGeneration) > 0 {
		frame.MachineID = sess.MachineID
		_, err = a.hub.sendToDaemonCheckedGen(sess.MachineID, frame, expectedGeneration[0])
		f.machineOnline = err == nil
	} else {
		f.machineOnline = a.routeToDaemon(sess.MachineID, frame)
	}
	if !f.machineOnline {
		return decideContinue(f)
	}
	timer := time.NewTimer(resumeCheckTimeout)
	defer timer.Stop()
	select {
	case res := <-flight.ch:
		f.result = res
		return decideContinue(f)
	case <-timer.C:
		f.timeout = true
		return decideContinue(f)
	case <-ctx.Done():
		f.timeout = true
		return decideContinue(f)
	}
}

// replySessionResumeCheck 收 daemon 的现查结果，只还给发起请求的那次调用。
func (a *App) replySessionResumeCheck(f wire.Frame) {
	var res wire.SessionResumeCheckResult
	if f.Decode(&res) != nil || res.RequestID == "" {
		return
	}
	resumeChecks.mu.Lock()
	flight := resumeChecks.pending[res.RequestID]
	resumeChecks.mu.Unlock()
	if flight == nil || flight.session != res.SessionID {
		return
	}
	select {
	case flight.ch <- res:
	default:
	}
}
