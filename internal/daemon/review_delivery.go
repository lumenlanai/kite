package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// review_delivery.go —— 持久待决项在 daemon 这一侧的两件事：
//
//  1. 发问方的同步等待：等到答复就交给那次 MCP 调用；等待窗到点**不撤销**（不发 review.cancel），
//     返回 pending——待决项继续挂在用户的待决队列里。
//  2. 晚到的答复：发问的那次调用已不在等时，relay 置 Inject=true 并给出定稿的 InjectText（带来源标注），
//     新relay改用持久消息通道，daemon拒绝旧Inject旁路；同步工具等待保持原路，
//     已过期等待的答复由get_decision/wait_events读取。
//
// 1.30.4 F13 的形态正是第 1 条的反面：等待窗到点就撤销，之后用户的答复再也找不到人。

// reviewDecisionIDPrefix 是持久待决项编号（= review.request 的 reqId = decisionId）的前缀。
const reviewDecisionIDPrefix = "dc_"

// review.delivered 的 reason（via=none 时）。
const (
	reviewDeliveredSessionGone  = "session_gone"
	reviewDeliveredNotTUI       = "not_tui"
	reviewDeliveredInjectFailed = "inject_failed"
)

// awaitPersistentReview 是持久待决项的同步等待：登记 → 上行 → 等答复或等待窗到点。
//
// 与 awaitRemoteResponse 的两处不同：到点不撤销、返回 pending；注销之后再看一眼通道——deliver 在锁内投递，
// 注销返回后不会再有帧落进来，而恰好卡在窗口末尾送到的答复就在通道里，捞回来交给调用方，不让它两头落空。
func (l *RelayLink) awaitPersistentReview(
	ctx context.Context, req wire.ReviewRequest, f wire.Frame, waitCap time.Duration,
) (wire.ReviewAnswer, error) {
	ch := l.remote.register(req.ReqID)
	if !l.trySend(f) {
		l.remote.unregister(req.ReqID)
		return wire.ReviewAnswer{}, errRelayNotConnected // 问题没发出去：用户没看到它，不是 pending
	}
	waitCtx, cancel := context.WithTimeout(ctx, waitCap)
	defer cancel()
	var (
		rf  wire.Frame
		got bool
	)
	select {
	case rf = <-ch:
		got = true
	case <-waitCtx.Done():
	case <-l.ctx.Done():
	}
	l.remote.unregister(req.ReqID)
	if !got {
		select {
		case rf = <-ch:
			got = true
		default:
		}
	}
	if !got {
		// 🔴 不发 review.cancel：待决项留在用户的待决队列里，答复晚到时经 handleReviewResponse 送回会话。
		return wire.ReviewAnswer{ReqID: req.ReqID, SessionID: req.SessionID, Status: wire.ReviewStatusPending}, nil
	}
	var ans wire.ReviewAnswer
	if err := rf.Decode(&ans); err != nil {
		return wire.ReviewAnswer{}, err
	}
	if ans.ReqID == "" {
		ans.ReqID = req.ReqID
	}
	if strings.TrimSpace(ans.Error) != "" {
		return wire.ReviewAnswer{}, errors.New(ans.Error) // 没送到人手上：当错误，绝不当答复
	}
	if ans.SessionID == "" {
		ans.SessionID = req.SessionID
	}
	if ctx.Err() != nil {
		// 发问的那次调用已经被客户端掐断：答复交给它等于丢掉。按晚到的答复处理。
		l.deliverLateReviewAnswer(ans)
		return ans, nil
	}
	l.emitReviewDelivered(ans, wire.ReviewDeliveredWaiter, "")
	return ans, nil
}

// handleReviewResponse 处理下行的 review.response：有人在等就交给它（持久待决项由等待方自己回执），
// 没人在等就是晚到的答复。
func (l *RelayLink) handleReviewResponse(f wire.Frame) {
	var ans wire.ReviewAnswer
	if f.Decode(&ans) != nil || ans.ReqID == "" {
		return
	}
	if l.remote.deliver(ans.ReqID, f) {
		return
	}
	l.deliverLateReviewAnswer(ans)
}

// deliverLateReviewAnswer 把一条已没人在等的答复送进发问会话（relay 置了 Inject 才送）。
//
// 送不进去不是错误：答复已在 relay 落库，智能体仍可经 get_decision / wait_events 取到；
// 这里只负责如实回执它的下落。
func (l *RelayLink) deliverLateReviewAnswer(ans wire.ReviewAnswer) {
	if strings.TrimSpace(ans.Error) != "" || !ans.Inject {
		return // relay 没让送（例如已被 wait_events 接走），或这根本不是一条答复
	}
	text := ans.InjectText
	if strings.TrimSpace(text) == "" {
		l.emitReviewDelivered(ans, wire.ReviewDeliveredNone, reviewDeliveredInjectFailed)
		return
	}
	if _, reason := l.sup.reviewInjectTarget(ans.SessionID); reason != "" {
		l.emitReviewDelivered(ans, wire.ReviewDeliveredNone, reason)
		return
	}
	if _, reason := l.sup.reviewInjectTarget(ans.SessionID); reason != "" {
		l.emitReviewDelivered(ans, wire.ReviewDeliveredNone, reason)
		return
	}
	// Old inject frames cannot bypass the relay journal. The answer remains
	// available through get_decision/wait_events; no PTY side effect occurs.
	l.emitReviewDelivered(ans, wire.ReviewDeliveredNone, "delivery_requires_relay")
}

func (l *RelayLink) emitReviewDelivered(ans wire.ReviewAnswer, via, reason string) {
	f, err := wire.NewFrame(wire.TypeReviewDelivered, wire.ReviewDelivered{
		ReqID: ans.ReqID, SessionID: ans.SessionID, Via: via, Reason: reason,
	})
	if err != nil {
		return
	}
	l.emit(f)
}

// reviewInjectTarget 找出能接住晚到答复的交互会话；找不到时给出 review.delivered 的 reason。
func (p *ProcSupervisor) reviewInjectTarget(sessionID string) (*ptySession, string) {
	if p == nil || sessionID == "" {
		return nil, reviewDeliveredSessionGone
	}
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	if sess == nil {
		return nil, reviewDeliveredSessionGone
	}
	ps, ok := sess.(*ptySession)
	if !ok {
		return nil, reviewDeliveredNotTUI
	}
	if ps.closed.Load() || ps.waitDone.Load() {
		return nil, reviewDeliveredSessionGone
	}
	return ps, ""
}
