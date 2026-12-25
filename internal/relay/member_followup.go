package relay

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// member_followup.go —— 派出会话「这一轮结束」之后的补报（派发事件协议 v1 「补报」）。
//
// 生产实撞（2026-10-07 02:35–05:28Z，路 PW → 主对话）：派出会话把活交给后台，结束一轮；后台做完后
// Claude Code 自己续上一轮、做完、停下等派发者拍板——派发者 3 小时没收到任何事件。两处漏：
//
//  1. 旧 daemon（早于）把「智能体自己续上的一轮」当成上一轮的重复完成丢掉，relay 什么也收不到；
//  2. 新 daemon 把「结束时还有后台在跑」判成 session.background（routine，不打扰）。后台若是常驻的
//     （预览服务、长期 shell），它永远不会结束、Claude 也不会再续一轮，那条 routine 就是最后一条。
//
// 补报只在 relay 做，对旧 daemon 立即生效：一轮结束（idle / background）后盯着这个会话——
//
//   - 旧 daemon 上的 Claude Code：每 memberFollowupPoll 读一次终端快照的输出序号。序号前进过（它又动了）、
//     随后静止满 memberFollowupQuiet（停下了），补一条 session.idle（outcome，detail.reason=inferred）。
//   - 结束时还有后台在跑：看这个对话此刻的后台计数（Session.BackgroundShells）——
//     计数曾大于 0、现在清零，没开新一轮、屏幕静 memberFollowupQuiet，补一条 session.idle（reason=background_done，
//     按「这一轮做完了」写）；后台一直在跑，满 memberBackgroundQuietAfter（60 分钟）仍没有新事件、没开新一轮、
//     屏幕静止，才判卡住，补一条 session.idle（reason=background_quiet，带当时的后台清单）。都只补一次。
//     从没收到过大于 0 的计数（旧 daemon 不报）时只走 60 分钟这一条。成员把等 CI 放在后台是常态，不算卡住。
//
// 成员用定时唤醒暂停（ScheduleWakeup）时，daemon 在这一轮的后台清单里补一项 wakeup：同样记 session.background，
// 派发者不被叫醒；唤醒到点、成员又跑一轮后按上面的规则重新判。读不到唤醒的钩子就按原来的 session.idle 报。
//
// 宁可多报不可漏报：读不到快照（离线 / 超时）时后台补报照常按时发；旧 daemon 的推断不依赖屏幕布局，
// 只看输出序号。补报本身也是一轮结束，落库后按同一规则重新开始盯，直到会话结束、出现别的事件
//（等人 / 恢复 / 声明 / 结束）或盯满 memberFollowupMaxAge。

var (
	memberFollowupPoll         = 30 * time.Second
	memberFollowupQuiet        = 90 * time.Second
	memberBackgroundQuietAfter = 60 * time.Minute
	memberFollowupMaxAge       = 6 * time.Hour
	memberFollowupTick         = 5 * time.Second
	// memberFollowupSettle：一轮结束后先等屏幕把最后的输出画完再取基线，免得把收尾重绘当成「又动了」。
	memberFollowupSettle = 20 * time.Second
)

// selfContinuedTurnDaemon 是开始上报「智能体自己续上的一轮」的 daemon 基线版本（0.15.1，见 daemon
// tui_completion.go reportTUITurnDone）。读不出版本一律按旧版处理（多报）。
const selfContinuedTurnDaemon = "0.15.1"

const (
	followupReasonInferred       = "inferred"
	followupReasonBackground     = "background_quiet"
	followupReasonBackgroundDone = "background_done"
)

type memberFollowupWatch struct {
	owner      string
	armedAt    time.Time
	cursor     uint64 // 触发这次盯的那条事件
	screen     bool   // 旧 daemon：按输出序号推断自己续上的一轮
	background []any  // 非空：结束时后台仍在跑
	bgDue      time.Time
	sawShells  bool      // 盯的过程中见过大于 0 的后台计数（新 daemon 会报）
	shellsZero time.Time // 后台计数清零的时刻（见过大于 0 之后）
	baseSeq    int64
	lastSeq    int64
	haveSeq    bool
	lastChange time.Time
	nextPoll   time.Time
	polling    bool
	// holdsUntil：此刻有云鸢托管的等待项（观察 / 待叫醒 / 定时器）时，这一刻之前不再重复查库、也不补报。
	holdsUntil time.Time
}

// memberHoldsRecheck：有等待项时多久重查一次库（补报是低频事件，不必每个节拍都查）。
const memberHoldsRecheck = 30 * time.Second

type memberFollowups struct {
	mu      sync.Mutex
	watches map[string]*memberFollowupWatch // sessionID
	resumed bool                            // 启动后是否已从事件流恢复过
	readSeq func(context.Context, Session) (int64, error)
}

func newMemberFollowups() *memberFollowups {
	return &memberFollowups{watches: map[string]*memberFollowupWatch{}}
}

// daemonReportsSelfContinuedTurns：这台机器的 daemon 会不会上报智能体自己续上的一轮。
func (a *App) daemonReportsSelfContinuedTurns(machineID string) bool {
	if a.registry == nil {
		return false
	}
	m, ok := a.registry.Get(machineID)
	if !ok {
		return false
	}
	return versionAtLeast(m.DaemonVersion, selfContinuedTurnDaemon)
}

// versionAtLeast 比较 x.y.z 基线版本（容忍前缀 v 与 -rcN / +build 后缀）；读不出返回 false。
func versionAtLeast(have, want string) bool {
	parse := func(v string) ([3]int, bool) {
		var out [3]int
		v = strings.TrimPrefix(strings.TrimSpace(v), "v")
		if i := strings.IndexAny(v, "-+ "); i >= 0 {
			v = v[:i]
		}
		parts := strings.Split(v, ".")
		if len(parts) != 3 {
			return out, false
		}
		for i, p := range parts {
			n, err := strconv.Atoi(p)
			if err != nil || n < 0 {
				return out, false
			}
			out[i] = n
		}
		return out, true
	}
	h, ok1 := parse(have)
	w, ok2 := parse(want)
	if !ok1 || !ok2 {
		return false
	}
	for i := 0; i < 3; i++ {
		if h[i] != w[i] {
			return h[i] > w[i]
		}
	}
	return true
}

// observeMemberFollowup 在每条派出会话事件落库后调用：一轮结束就（重新）开始盯，其它事件停止盯。
func (a *App) observeMemberFollowup(owner string, sess Session, ev AgentEvent, detail map[string]any) {
	f := a.memberFollowups
	if f == nil || ev.SessionID == "" || a.memberRecipient(nil, sess) == "" {
		return
	}
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch ev.Kind {
	case sessiontools.EventSessionIdle, sessiontools.EventSessionBackground:
	case sessiontools.EventSessionStatus:
		if s, _ := detail["state"].(string); s == sessiontools.StatusProgress {
			return // 只是进展：不改变「它停没停」
		}
		delete(f.watches, ev.SessionID)
		return
	case sessiontools.EventSessionNotice:
		if k, _ := detail["noticeKind"].(string); k != sessiontools.NotifyKindDone && k != sessiontools.NotifyKindBlocked {
			return
		}
		delete(f.watches, ev.SessionID)
		return
	default:
		delete(f.watches, ev.SessionID)
		return
	}
	w := &memberFollowupWatch{owner: owner, armedAt: now, cursor: ev.Cursor, nextPoll: now.Add(memberFollowupSettle)}
	w.screen = sess.TUI && wire.VendorOf(sess.Vendor) == "claude-code" && !a.daemonReportsSelfContinuedTurns(sess.MachineID)
	w.sawShells = sess.BackgroundShells > 0
	if ev.Kind == sessiontools.EventSessionBackground {
		if bg, ok := detail["background"].([]any); ok && len(bg) > 0 {
			w.background = bg
		} else if bg, ok := detail["background"].([]map[string]any); ok && len(bg) > 0 {
			for _, item := range bg {
				w.background = append(w.background, item)
			}
		} else {
			w.background = []any{}
		}
		w.bgDue = now.Add(memberBackgroundQuietAfter)
	}
	if !w.screen && w.background == nil {
		delete(f.watches, ev.SessionID)
		return
	}
	f.watches[ev.SessionID] = w
}

func (a *App) runMemberFollowups(ctx context.Context) {
	a.startSBJob(ctx, "sb.member.followups", nil)
}

// stepMemberFollowups 推进一次：到点的读快照、该补报的补报。读快照在各自 goroutine 里做，不阻塞。
func (a *App) stepMemberFollowups(ctx context.Context) {
	f := a.memberFollowups
	if f == nil {
		return
	}
	f.mu.Lock()
	resumed := f.resumed
	f.resumed = true
	f.mu.Unlock()
	if !resumed {
		a.resumeMemberFollowups(ctx)
	}
	now := time.Now()
	type due struct {
		id     string
		w      memberFollowupWatch
		poll   bool
		report string
	}
	var work []due
	f.mu.Lock()
	for id, w := range f.watches {
		sess, ok := a.sessions.Get(id)
		if !ok || !sess.Running || now.Sub(w.armedAt) > memberFollowupMaxAge {
			delete(f.watches, id)
			continue
		}
		quiet := !w.haveSeq || now.Sub(w.lastChange) >= memberFollowupQuiet
		// 后台此刻还在不在跑：按实时计数判，不按一轮结束时的清单。
		if w.background != nil {
			switch {
			case sess.BackgroundShells > 0:
				w.sawShells, w.shellsZero = true, time.Time{}
			case w.sawShells && w.shellsZero.IsZero():
				w.shellsZero = now
			}
		}
		idleNow := sess.Phase != wire.PhaseTurnRunning
		// 后台仍在跑；从没见过计数的旧 daemon 按一直在跑算（只走 60 分钟这一条）。
		stillRunning := sess.BackgroundShells > 0 || !w.sawShells
		held := now.Before(w.holdsUntil)
		switch {
		case held:
			// 刚查过库、有等待项：不补报，继续盯。
			if !w.polling && !now.Before(w.nextPoll) && a.hub != nil && a.hub.DaemonOnline(sess.MachineID) {
				w.polling = true
				w.nextPoll = now.Add(memberFollowupPoll)
				work = append(work, due{id: id, w: *w, poll: true})
			}
		case w.screen && w.haveSeq && w.lastSeq != w.baseSeq && quiet:
			work = append(work, due{id: id, w: *w, report: followupReasonInferred})
		case w.background != nil && idleNow && !w.shellsZero.IsZero() && now.Sub(w.shellsZero) >= memberFollowupQuiet && quiet:
			work = append(work, due{id: id, w: *w, report: followupReasonBackgroundDone})
		case w.background != nil && idleNow && stillRunning && !now.Before(w.bgDue) && quiet:
			work = append(work, due{id: id, w: *w, report: followupReasonBackground})
		case !w.polling && !now.Before(w.nextPoll) && a.hub != nil && a.hub.DaemonOnline(sess.MachineID):
			w.polling = true
			w.nextPoll = now.Add(memberFollowupPoll)
			work = append(work, due{id: id, w: *w, poll: true})
		}
	}
	f.mu.Unlock()
	for _, d := range work {
		sess, ok := a.sessions.Get(d.id)
		if !ok {
			continue
		}
		if d.poll {
			go a.pollMemberFollowup(ctx, sess, d.w.cursor)
			continue
		}
		// 云鸢托管的等待项（观察、待叫醒、定时器）还在：成员是在等它们，不是停下了，不补报，继续盯。
		if a.hasHolds(d.id) {
			f.mu.Lock()
			if cur, ok := f.watches[d.id]; ok && cur.cursor == d.w.cursor {
				cur.holdsUntil = time.Now().Add(memberHoldsRecheck)
			}
			f.mu.Unlock()
			continue
		}
		a.reportMemberFollowup(sess, d.w, d.report)
	}
}

// readFollowupSeq 读会话此刻的终端输出序号（单测可替换 memberFollowups.readSeq）。
func (a *App) readFollowupSeq(ctx context.Context, sess Session) (int64, error) {
	if read := a.memberFollowups.readSeq; read != nil {
		return read(ctx, sess)
	}
	snapshot, err := a.readSessionSnapshotQuietly(ctx, sess)
	return snapshot.LastSeq, err
}

func (a *App) pollMemberFollowup(ctx context.Context, sess Session, cursor uint64) {
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	seq, err := a.readFollowupSeq(call, sess)
	f := a.memberFollowups
	f.mu.Lock()
	defer f.mu.Unlock()
	w, ok := f.watches[sess.ID]
	if !ok || w.cursor != cursor {
		return // 期间换了一次盯（新的一轮结束 / 别的事件）
	}
	w.polling = false
	if err != nil {
		return
	}
	now := time.Now()
	switch {
	case !w.haveSeq:
		w.haveSeq, w.baseSeq, w.lastSeq, w.lastChange = true, seq, seq, now
	case seq != w.lastSeq:
		w.lastSeq, w.lastChange = seq, now
	}
}

// reportMemberFollowup 落补报事件。落库后 storeLoopEvent → observeMemberFollowup 会按这条重新开始盯
// （旧 daemon 继续盯下一次自己续上的一轮；新 daemon 上没有后台的 idle 就此停止）。
func (a *App) reportMemberFollowup(sess Session, w memberFollowupWatch, reason string) {
	detail := map[string]any{"reason": reason}
	dedupe := "followup:" + sess.ID + ":" + strconv.FormatUint(w.cursor, 10)
	switch reason {
	case followupReasonInferred:
		detail["source"] = "screen"
		dedupe += ":" + strconv.FormatInt(w.lastSeq, 10)
	case followupReasonBackground:
		if len(w.background) > 0 {
			detail["background"] = w.background
		}
		detail["quietSince"] = w.armedAt.UTC().Format(time.RFC3339)
	}
	f := a.memberFollowups
	f.mu.Lock()
	if cur, ok := f.watches[sess.ID]; ok && cur.cursor == w.cursor {
		delete(f.watches, sess.ID) // 落库失败也不反复补；新事件会重新开始盯
	}
	f.mu.Unlock()
	if err := a.storeLoopEvent(w.owner, sessiontools.EventSessionIdle, &sess, "", "", detail, dedupe); err != nil {
		a.log.Warn("relay: 补报派出会话停下失败", zap.String("session", sess.ID), zap.Error(err))
	}
}

// resumeMemberFollowups：relay 重启后从事件流恢复「正在盯」——每个仍在跑的派出会话，最近一条事件若是一轮结束，
// 按它重新开始盯（后台补报的计时从那条事件的时刻算）。
func (a *App) resumeMemberFollowups(ctx context.Context) {
	if a.agentEvents == nil {
		return
	}
	owners := map[string]bool{}
	for _, s := range a.sessions.List() {
		if s.Running && a.memberRecipient(nil, s) != "" {
			if owner := a.loopOwnerOf(s); owner != "" {
				owners[owner] = true
			}
		}
	}
	for owner := range owners {
		call, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, head, err := a.agentEvents.AgentEventBounds(call, owner)
		if err != nil {
			cancel()
			continue
		}
		// 一页最多 500 条；读两页，因为每条成员动静最多多带一条送达记录。
		const pageSize = 500
		since := uint64(0)
		if head > 2*pageSize {
			since = head - 2*pageSize
		}
		page, err := a.agentEvents.ListAgentEvents(call, owner, since, pageSize)
		if err == nil && len(page) == pageSize {
			var next []AgentEvent
			next, err = a.agentEvents.ListAgentEvents(call, owner, page[pageSize-1].Cursor, pageSize)
			page = append(page, next...)
		}
		cancel()
		if err != nil {
			continue
		}
		last := map[string]AgentEvent{}
		for _, ev := range page {
			if ev.SessionID != "" && isMemberEvent(ev.Kind) {
				last[ev.SessionID] = ev
			}
		}
		for id, ev := range last {
			sess, ok := a.sessions.Get(id)
			if !ok || !sess.Running || time.Since(ev.CreatedAt) > memberFollowupMaxAge {
				continue
			}
			detail := eventDetail(ev)
			a.observeMemberFollowup(owner, sess, ev, detail)
			f := a.memberFollowups
			f.mu.Lock()
			if w, ok := f.watches[id]; ok && !ev.CreatedAt.IsZero() {
				w.armedAt = ev.CreatedAt
				if w.background != nil {
					w.bgDue = ev.CreatedAt.Add(memberBackgroundQuietAfter)
				}
			}
			f.mu.Unlock()
		}
	}
}
