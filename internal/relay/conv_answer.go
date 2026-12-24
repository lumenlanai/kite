package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 对话页提问卡的作答（conv.answer / conv.answer.result）──────────────────────────
//
// 网页点选与 MCP 的 answer_session_menu 都走这一条服务端路径、同一套校验与守门（I5、I6）：relay 按调用方填 via
// （网页帧 card，MCP 工具 agent，不信网页自报），路由给 daemon，daemon 驱动终端填完后回 conv.answer.result。
// 只对声明了 conv.answer.v1 的 daemon 发；旧 daemon 不认这帧，relay 直接回 unsupported。

const (
	convAnswerMaxQuestions = 8
	convAnswerMaxPicks     = 16
	convAnswerTextBytes    = 4096
	convAnswerWaitMax      = 10 * time.Second // 原生驱动与 relay 等待共享十秒硬上限
)

// 新增原因码：只回给工具调用方，网页不会发出这几种请求（万一出现走兜底文案）。
const (
	reasonAnswersRequired    = "answers_required"
	reasonQuestionCardActive = "question_card_active"
)

type convAnswerWait struct {
	actor         string
	optionIndex   int
	epoch         string
	origin        *wsConn // 网页作答的发起连接；MCP 为 nil
	clientRequest string
	sessionID     string
	machineID     string
	waitID        string
	done          chan wire.ConvAnswerResult // MCP 等结局用，容量 1
	timer         *time.Timer
	once          sync.Once
	// cmd / card 是为了「原生已经不在了」时转消息：答复内容与题面在等到 daemon 结局的这几秒里不能丢。
	cmd  wire.ConvAnswer
	card wire.TermQuestions
}

// convAnswerGroup：同一个发往 daemon 的 requestId 下正在等结局的所有调用。网页重试（含换了一条连接）同一个 clientRequest
// 会派生出同一个 requestId，daemon 按它回放第一次的结局；这里让重试和第一次一起拿到同一份结局，谁也不会被覆盖。
type convAnswerGroup struct {
	mu    sync.Mutex
	waits []*convAnswerWait
	// closed：这个组已经交完结局（或最后一个等待者走了）并从表里摘掉。晚到一步、还拿着这个组的调用不能再往里挂——
	// 挂进去没人会交结局，只能干等到超时。closed 与 waits 在同一把锁下读写。
	closed     bool
	audited    bool
	forwarding bool
}

// questionAnswerClaim serializes different requests for the same card. The
// request itself remains replayable with its original idempotency key.
type questionAnswerClaim struct {
	request string
	count   int
}

func questionAnswerClaimKey(sessionID, waitID string) string {
	return "question-claim:" + strconv.Itoa(len(sessionID)) + ":" + sessionID + waitID
}

func (a *App) releaseQuestionAnswerClaim(sessionID, waitID, request string) {
	key := questionAnswerClaimKey(sessionID, waitID)
	if value, ok := a.convAnswerWaits.Load(key); ok {
		claim, ok := value.(*questionAnswerClaim)
		if ok && (request == "" || claim.request == request) {
			a.convAnswerWaits.CompareAndDelete(key, claim)
		}
	}
}

// Reap abandoned claims only after the session ends. An unanswered live card
// must not become answerable again merely because time passed.
func (a *App) reapQuestionAnswerClaim(sessionID, waitID string, claim *questionAnswerClaim) {
	// poll-ok: card and session lifecycle events are primary; this only reaps claims after a lost close.
	time.AfterFunc(time.Hour, func() {
		key := questionAnswerClaimKey(sessionID, waitID)
		value, ok := a.convAnswerWaits.Load(key)
		if !ok || value != claim {
			return
		}
		session, ok := a.sessions.Get(sessionID)
		if !ok || !session.Running {
			a.convAnswerWaits.CompareAndDelete(key, claim)
			return
		}
		a.reapQuestionAnswerClaim(sessionID, waitID, claim)
	})
}

// convAnswerRequestID：发往 daemon 的作答编号由 actor + 会话 + 卡 + 调用方给的 clientRequest 哈希派生。
// 同一个人对同一张卡用同一个 clientRequest 重试，编号不变，daemon 的重放表才命得中；
// 浏览器仍然挑不到别人在等的编号（actor 进了哈希，换人就换编号）。
func convAnswerRequestID(actor, sessionID, waitID, clientRequest string) string {
	h := sha256.New()
	for _, part := range []string{actor, sessionID, waitID, clientRequest} {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	return "ca-" + hex.EncodeToString(h.Sum(nil))[:40]
}

func (a *App) beginConvAnswerWait(actor string, w *convAnswerWait) string {
	request := convAnswerRequestID(actor, w.sessionID, w.waitID, w.clientRequest)
	for {
		v, _ := a.convAnswerWaits.LoadOrStore(request, &convAnswerGroup{})
		g := v.(*convAnswerGroup)
		if a.convAnswerJoinHook != nil {
			a.convAnswerJoinHook() // 测试在「拿到组」与「挂进组」之间插入结局
		}
		g.mu.Lock()
		if g.closed {
			// 组在这一步之间被收掉了：重新取一个。发往 daemon 的是同一个编号，daemon 会回放已有的结局。
			g.mu.Unlock()
			continue
		}
		g.waits = append(g.waits, w)
		g.mu.Unlock()
		break
	}
	// poll-ok: 主信号是 conv.answer.result；该定时器只是丢回执时的「没有回应」出口，不轮询状态。
	w.timer = time.AfterFunc(convAnswerWaitMax, func() {
		a.convAnswerTimedOut(request, w)
	})
	return request
}

func (a *App) deliverConvAnswer(w *convAnswerWait, result, reason string, step int, deliveryIDs ...string) {
	w.once.Do(func() {
		if w.timer != nil {
			w.timer.Stop()
		}
		res := wire.ConvAnswerResult{SessionID: w.sessionID, WaitID: w.waitID, RequestID: w.clientRequest, Result: result, Reason: reason, Step: step}
		if len(deliveryIDs) > 0 {
			res.DeliveryID = deliveryIDs[0]
		}
		if w.origin != nil {
			if f, err := wire.NewFrame(wire.TypeConvAnswerResult, res); err == nil {
				w.origin.enqueue(f)
			}
		}
		if w.done != nil {
			w.done <- res
		}
	})
}

// finishConvAnswerWait 把结局交给这个编号下所有在等的调用。
func (a *App) finishConvAnswerWait(request, result, reason string, step int, deliveryIDs ...string) {
	v, ok := a.convAnswerWaits.LoadAndDelete(request)
	if !ok {
		return
	}
	g := v.(*convAnswerGroup)
	g.mu.Lock()
	waits := g.waits
	g.waits = nil
	g.closed = true
	g.mu.Unlock()
	for _, w := range waits {
		a.deliverConvAnswer(w, result, reason, step, deliveryIDs...)
	}
}

// dropConvAnswerWait 只结束这一次调用（超时、调用方取消），同编号下别的调用照常等结局。
func (a *App) dropConvAnswerWait(request string, w *convAnswerWait, result, reason string) {
	if v, ok := a.convAnswerWaits.Load(request); ok {
		g := v.(*convAnswerGroup)
		g.mu.Lock()
		for i, x := range g.waits {
			if x == w {
				g.waits = append(g.waits[:i], g.waits[i+1:]...)
				break
			}
		}
		empty := len(g.waits) == 0
		if empty {
			g.closed = true
		}
		g.mu.Unlock()
		if empty {
			a.convAnswerWaits.CompareAndDelete(request, v)
		}
	}
	a.deliverConvAnswer(w, result, reason, 0)
}

func (a *App) noteDaemonConvAnswerResult(machineID string, ev wire.ConvAnswerResult) {
	if ev.RequestID == "" {
		return
	}
	v, ok := a.convAnswerWaits.Load(ev.RequestID)
	if !ok {
		return
	}
	g := v.(*convAnswerGroup)
	g.mu.Lock()
	var first *convAnswerWait
	if len(g.waits) > 0 {
		first = g.waits[0]
	}
	shouldAudit := first != nil && first.machineID == machineID && first.sessionID == ev.SessionID && first.waitID == ev.WaitID && strings.HasPrefix(first.waitID, "acp:") && ev.Result == wire.ConvAnswerApplied && !g.audited
	if shouldAudit {
		g.audited = true
	}
	g.mu.Unlock()
	if first == nil || first.machineID != machineID || first.sessionID != ev.SessionID || strings.HasPrefix(first.waitID, "acp:") && first.waitID != ev.WaitID {
		return // 别的机器 / 别的会话不能替这一次作答回结局
	}
	// Forward on the relay worker, never on the daemon frame reader. The card
	// claim remains held until the exclusive reply delivery owns this answer.
	if ev.Result == wire.ConvAnswerFailed && len(first.cmd.Answers) > 0 &&
		(ev.Reason == wire.ConvReasonNativeGone || ev.Reason == wire.ConvReasonNativeChanged) {
		go a.forwardConvAnswerGroup(ev.RequestID, first, "native_gone")
		return
	}
	g.mu.Lock()
	forwarding := g.forwarding
	g.mu.Unlock()
	if forwarding {
		return
	}
	if ev.Result == wire.ConvAnswerFailed && ev.Step == 0 {
		a.releaseQuestionAnswerClaim(first.sessionID, first.waitID, ev.RequestID)
	}
	if shouldAudit {
		decision, err := a.recordCommonCardAnswer(first.sessionID, first.waitID, first.epoch, first.optionIndex)
		if err != nil {
			a.log.Warn("persist permission answer", zap.Error(err))
		}
		detail := "option_index=" + strconv.Itoa(first.optionIndex)
		if decision.Valid() {
			detail = string(decision)
		}
		a.audit.Log(AuditEntry{Kind: AuditPermissionDecision, MachineID: machineID, SessionID: first.sessionID, Actor: first.actor, Detail: detail})
		if err != nil {
			a.finishConvAnswerWait(ev.RequestID, wire.ConvAnswerFailed, "no_reply", 0)
			return
		}
	}
	a.finishConvAnswerWait(ev.RequestID, ev.Result, ev.Reason, ev.Step)
}

// checkConvAnswerPayload 在路由前拦下形状不对的载荷；题目层面的对错（选项编号对不对得上）由 daemon 对着题面判。
func checkConvAnswerPayload(cmd wire.ConvAnswer) string {
	reusingDSHReply := isDSHAskWait(cmd.WaitID) && cmd.Replaces != "" && len(cmd.Answers) == 0 && !cmd.Discuss
	if !reusingDSHReply && cmd.Discuss == (len(cmd.Answers) > 0) {
		return wire.ConvReasonAnswersInvalid
	}
	if cmd.Discuss && cmd.Replaces != "" {
		return wire.ConvReasonAnswersInvalid
	}
	if len(cmd.WaitID) == 0 || len(cmd.WaitID) > 160 || !strings.HasPrefix(cmd.WaitID, "q:") && !isDSHAskWait(cmd.WaitID) && !strings.HasPrefix(cmd.WaitID, "acp:") {
		return wire.ConvReasonNotFound
	}
	return checkConvAnswers(cmd.Answers)
}

// checkConvAnswers is shared by web payload validation and DSH composition for MCP.
func checkConvAnswers(answers []wire.ConvAnswerPick) string {
	if len(answers) > convAnswerMaxQuestions {
		return wire.ConvReasonAnswersInvalid
	}
	for _, ans := range answers {
		if len(ans.Text) > convAnswerTextBytes {
			return wire.MenuReasonTextRejected
		}
		if len(ans.Picks) > convAnswerMaxPicks {
			return wire.MenuReasonPicksInvalid
		}
		seen := map[int]bool{}
		for _, p := range ans.Picks {
			if p < 0 || p >= convAnswerMaxPicks || seen[p] {
				return wire.MenuReasonPicksInvalid
			}
			seen[p] = true
		}
	}
	return ""
}

// convAnswerAs 做和 selectTermMenuAs 同样的守门（归属、会话级 scope、执行态、到期锁输入、观察镜像只读），再路由给 daemon。
// 作答本质就是往终端注入按键，少一道门就等于从这一侧绕过了按键那一侧的闸。
func (a *App) convAnswerAs(actor string, cmd wire.ConvAnswer) string {
	if code := a.convAnswerAccess(actor, cmd); code != "" {
		return code
	}
	machineID, _ := a.sessions.MachineOf(cmd.SessionID)
	lock := a.questionInputLock(cmd.SessionID)
	lock.Lock()
	q, card, present := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	if !present || card == nil || cmd.RequestID == "" {
		lock.Unlock()
		return wire.MenuReasonChanged
	}
	key := questionAnswerClaimKey(cmd.SessionID, cmd.WaitID)
	candidate := &questionAnswerClaim{request: cmd.RequestID, count: q.Count}
	value, loaded := a.convAnswerWaits.LoadOrStore(key, candidate)
	claim, valid := value.(*questionAnswerClaim)
	if !valid || (loaded && claim.request != cmd.RequestID) {
		lock.Unlock()
		return wire.ConvReasonAnswerTaken
	}
	if !loaded {
		a.reapQuestionAnswerClaim(cmd.SessionID, cmd.WaitID, claim)
	}
	lock.Unlock()
	a.noteUserTouchedSession(cmd.SessionID)
	f, err := wire.NewFrame(wire.TypeConvAnswer, cmd)
	if err != nil {
		if !loaded {
			a.releaseQuestionAnswerClaim(cmd.SessionID, cmd.WaitID, cmd.RequestID)
		}
		return "internal"
	}
	if !a.routeToDaemon(machineID, f) {
		if !loaded {
			a.releaseQuestionAnswerClaim(cmd.SessionID, cmd.WaitID, cmd.RequestID)
		}
		return "machine_offline"
	}
	return ""
}

// convAnswerAccess applies the same authorization to native and message answers.
func (a *App) convAnswerAccess(actor string, cmd wire.ConvAnswer) string {
	if code := checkConvAnswerPayload(cmd); code != "" {
		return code
	}
	machineID, ok := a.sessions.MachineOf(cmd.SessionID)
	if !ok {
		return "not_found"
	}
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "conv.answer")
		return "not_found"
	}
	if !a.sessionAccessibleTo(actor, cmd.SessionID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "conv.answer")
		return "not_found"
	}
	if !a.activeSessionExecutionAllowed(actor, cmd.SessionID, "conv.answer") {
		return "execution_denied"
	}
	if !a.allowSessionInput(actor, machineID, cmd.SessionID) {
		return "execution_denied"
	}
	if owner, isMirror := a.attaches.mirrorInputOwner(cmd.SessionID); isMirror && owner != attachInputUser {
		return "observe_only"
	}
	return ""
}

func (a *App) convAnswerTimedOut(request string, w *convAnswerWait) {
	if strings.HasPrefix(w.waitID, "q:") && len(w.cmd.Answers) > 0 {
		a.forwardConvAnswerGroup(request, w, "driving_timeout")
		return
	}
	a.dropConvAnswerWait(request, w, wire.ConvAnswerFailed, "no_reply")
}

func (a *App) forwardConvAnswerGroup(request string, w *convAnswerWait, via string) {
	value, ok := a.convAnswerWaits.Load(request)
	if !ok {
		return
	}
	g := value.(*convAnswerGroup)
	g.mu.Lock()
	if g.closed || g.forwarding {
		g.mu.Unlock()
		return
	}
	g.forwarding = true
	g.mu.Unlock()
	reason := "no_reply"
	if s, ok := a.sessions.Get(w.sessionID); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		reply, err := a.forwardQuestionAnswer(ctx, w.actor, s, w.card, w.waitID, w.cmd.Answers, w.cmd.Replaces, via)
		cancel()
		if err == nil && reply != nil {
			a.finishConvAnswerWait(request, wire.ConvAnswerForwarded, "", 0, reply.DeliveryID)
			return
		}
		if err != nil && err.Error() == wire.ConvReasonAnswerTaken {
			reason = wire.ConvReasonAnswerTaken
		}
		if a.log != nil {
			a.log.Warn("relay: 提问卡转消息失败", zap.String("session", w.sessionID), zap.String("wait", w.waitID), zap.Error(err))
		}
	}
	a.finishConvAnswerWait(request, wire.ConvAnswerFailed, reason, 0)
}

func (a *App) shouldForwardConvAnswer(sessionID, waitID string) bool {
	if it, ok := a.persistedQuestionItem(sessionID, waitID); ok && it.AnswerBy == wire.ConvAnswerByMessage {
		return true
	}
	machine, _ := a.sessions.MachineOf(sessionID)
	if a.hub == nil || !a.hub.DaemonSupportsConvAnswer(machine) {
		return true
	}
	s, _ := a.sessions.Get(sessionID)
	_, card, ok := a.questionCardOf(sessionID, waitID)
	return ok && card != nil && card.Queued && wire.VendorOf(s.Vendor) == "codex" && !a.hub.DaemonSupportsConvAnswerForward(machine)
}

// forwardKnownCard 在 daemon 不认作答帧（旧版）时把答案转成消息：只对 relay 手上有卡的情况生效。
func (a *App) forwardKnownCard(ctx context.Context, actor, sessionID, waitID string, answers []wire.ConvAnswerPick, replaces string) (*wire.ConvReply, error) {
	if code := a.convAnswerAccess(actor, wire.ConvAnswer{SessionID: sessionID, WaitID: waitID, Answers: answers, Replaces: replaces}); code != "" {
		return nil, errors.New(code)
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok {
		return nil, errors.New(wire.ConvReasonNotFound)
	}
	q, card, ok := a.questionCardOf(sessionID, waitID)
	if !ok || card == nil || !card.Answerable {
		return nil, errors.New(wire.ConvReasonAnswerTaken)
	}
	return a.forwardQuestionAnswer(ctx, actor, s, q, waitID, answers, replaces, "unsupported")
}

// routeWebConvAnswer 是网页作答的入口：via 一律写 card；回执送回发起的那条连接。
func (a *App) routeWebConvAnswer(actor string, origin *wsConn, cmd wire.ConvAnswer) {
	if origin == nil {
		return
	}
	client := cmd.RequestID
	reply := func(result, reason string, deliveryIDs ...string) {
		res := wire.ConvAnswerResult{SessionID: cmd.SessionID, WaitID: cmd.WaitID, RequestID: client, Result: result, Reason: reason}
		if len(deliveryIDs) > 0 {
			res.DeliveryID = deliveryIDs[0]
		}
		if f, err := wire.NewFrame(wire.TypeConvAnswerResult, res); err == nil {
			origin.enqueue(f)
		}
	}
	if client == "" || len(client) > 96 {
		reply(wire.ConvAnswerFailed, "internal")
		return
	}
	if isDSHAskWait(cmd.WaitID) {
		// DeepSeek 的提问卡不走 daemon 填终端：答复是一行送达记录（answerDSHAsk）。
		s, ok := a.sessions.Get(cmd.SessionID)
		if code := checkConvAnswerPayload(cmd); code != "" {
			reply(wire.ConvAnswerFailed, code)
			return
		}
		if !ok {
			reply(wire.ConvAnswerFailed, wire.ConvReasonNotFound)
			return
		}
		if cmd.Discuss {
			// Queued DSH questions do not hold the input box. Discuss only returns
			// focus to normal conversation; it must not create or consume a reply.
			reply(wire.ConvAnswerApplied, "")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := a.answerDSHAsk(ctx, actor, s, cmd.WaitID, cmd.Answers, cmd.Replaces); err != nil {
			reply(wire.ConvAnswerFailed, err.Error())
			return
		}
		reply(wire.ConvAnswerApplied, "")
		return
	}
	machine, _ := a.sessions.MachineOf(cmd.SessionID)
	if a.shouldForwardConvAnswer(cmd.SessionID, cmd.WaitID) {
		// 旧 daemon 不认作答帧：Codex 异步提问这类卡直接转成消息，避开它的自锁路径。
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if r, err := a.forwardKnownCard(ctx, actor, cmd.SessionID, cmd.WaitID, cmd.Answers, cmd.Replaces); err == nil && r != nil {
			reply(wire.ConvAnswerForwarded, "", r.DeliveryID)
			return
		}
		reply(wire.ConvAnswerFailed, wire.ConvReasonUnsupported)
		return
	}
	cmd.Via = wire.ConvViaCard
	epoch, err := a.permissionAnswerEpoch(cmd.SessionID, cmd.WaitID)
	if err != nil {
		reply(wire.ConvAnswerFailed, "internal")
		return
	}
	q, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	w := &convAnswerWait{origin: origin, clientRequest: client, sessionID: cmd.SessionID, machineID: machine, waitID: cmd.WaitID, actor: actor, optionIndex: convPermissionOption(cmd), epoch: epoch, cmd: cmd, card: q}
	request := a.beginConvAnswerWait(actor, w)
	cmd.RequestID = request
	if code := a.convAnswerAs(actor, cmd); code != "" {
		a.dropConvAnswerWait(request, w, wire.ConvAnswerFailed, code)
	}
}

// convAnswerAwait 是 MCP 作答的入口：同一个 convAnswerAs，via 写 agent，并同步等 daemon 的结局。
func (a *App) convAnswerAwait(ctx context.Context, actor string, cmd wire.ConvAnswer) (wire.ConvAnswerResult, string) {
	machine, _ := a.sessions.MachineOf(cmd.SessionID)
	if a.shouldForwardConvAnswer(cmd.SessionID, cmd.WaitID) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if r, err := a.forwardKnownCard(ctx, actor, cmd.SessionID, cmd.WaitID, cmd.Answers, cmd.Replaces); err == nil && r != nil {
			return wire.ConvAnswerResult{SessionID: cmd.SessionID, WaitID: cmd.WaitID, Result: wire.ConvAnswerForwarded, DeliveryID: r.DeliveryID}, ""
		}
		return wire.ConvAnswerResult{}, wire.ConvReasonUnsupported
	}
	cmd.Via = wire.ConvViaAgent
	done := make(chan wire.ConvAnswerResult, 1)
	epoch, err := a.permissionAnswerEpoch(cmd.SessionID, cmd.WaitID)
	if err != nil {
		return wire.ConvAnswerResult{}, "internal"
	}
	q, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	w := &convAnswerWait{clientRequest: cmd.RequestID, sessionID: cmd.SessionID, machineID: machine, waitID: cmd.WaitID, done: done, actor: actor, optionIndex: convPermissionOption(cmd), epoch: epoch, cmd: cmd, card: q}
	request := a.beginConvAnswerWait(actor, w)
	cmd.RequestID = request
	if code := a.convAnswerAs(actor, cmd); code != "" {
		a.dropConvAnswerWait(request, w, wire.ConvAnswerFailed, code)
		<-done
		return wire.ConvAnswerResult{}, code
	}
	select {
	case res := <-done:
		return res, ""
	case <-ctx.Done():
		a.dropConvAnswerWait(request, w, wire.ConvAnswerFailed, "no_reply")
		return <-done, ""
	}
}

func convPermissionOption(cmd wire.ConvAnswer) int {
	if len(cmd.Answers) == 1 && len(cmd.Answers[0].Picks) == 1 {
		return cmd.Answers[0].Picks[0]
	}
	return -1
}

// ── MCP：answer_session_menu 的提问卡分支 ──────────────────────────────────

// questionCardOf 取这个会话此刻的提问卡（daemon 随 term.questions 报上来的）。waitID 非空时必须对得上。
func (a *App) questionCardOf(sessionID, waitID string) (wire.TermQuestions, *wire.TermQuestionCard, bool) {
	if strings.HasPrefix(waitID, "acp:") {
		return a.permissionWaitCard(sessionID, waitID)
	}
	if q, card, ok := a.persistedQuestionCard(sessionID, waitID); ok {
		return q, card, true
	}
	q, ok := a.currentSessionQuestions(sessionID)
	if !ok || q.Card == nil {
		return q, nil, false
	}
	if waitID != "" && q.Card.WaitID != waitID {
		return q, q.Card, false
	}
	return q, q.Card, true
}

// questionCardActiveError 是 M1 的拒绝：这张卡能在这里答，逐键作答一个键都不发，改用 answer_session_menu。
func questionCardActiveError(card *wire.TermQuestionCard) error {
	return hintedError{code: reasonQuestionCardActive, hint: "这张提问卡（waitId=" + card.WaitID + "，phase=" + card.Phase + "）用 answer_session_menu 作答：menuId 填 waitId，answers 按题给答案；要放弃这一组改成对话传 discuss=true。不要用 send_session_input 逐键作答。"}
}

// convAnswerFromArgs 把 MCP 的 answers / discuss / optionIndex(es) 对着卡理成一份 conv.answer；形状不对直接回原因码。
func convAnswerFromArgs(q wire.TermQuestions, p sessionToolArgs) (wire.ConvAnswer, error) {
	cmd := wire.ConvAnswer{SessionID: p.SessionID, WaitID: p.MenuID}
	legacy := p.OptionIndex != nil || len(p.OptionIndexes) > 0
	switch {
	case p.Discuss && (len(p.Answers) > 0 || legacy):
		return cmd, errors.New("invalid_arguments")
	case len(p.Answers) > 0 && (legacy || p.Text != ""):
		return cmd, errors.New("invalid_arguments")
	case p.Discuss:
		cmd.Discuss = true
		return cmd, nil
	case len(p.Answers) > 0:
		cmd.Answers = p.Answers
		return cmd, nil
	}
	// 老调用方：单题卡继续接受 optionIndex(es)，等价于 answers:[{picks, text}]；多题卡只收 answers。
	if len(q.Questions) != 1 {
		return cmd, errors.New(reasonAnswersRequired)
	}
	one := q.Questions[0]
	pick := wire.ConvAnswerPick{Text: p.Text}
	switch {
	case len(one.Options) == 0 && p.OptionIndex == nil && len(p.OptionIndexes) == 0 && p.Text != "":
		// 没有选项的题：只写文字（与 answers:[{text}] 等价）。
	case one.MultiSelect:
		if len(p.OptionIndexes) == 0 || p.OptionIndex != nil {
			return cmd, errors.New(wire.MenuReasonPicksInvalid)
		}
		pick.Picks = p.OptionIndexes
	default:
		if p.OptionIndex == nil || len(p.OptionIndexes) > 0 {
			return cmd, errors.New(wire.MenuReasonPicksInvalid)
		}
		if *p.OptionIndex < 0 || *p.OptionIndex >= len(one.Options) {
			return cmd, errors.New(wire.MenuReasonOutOfRange)
		}
		pick.Picks = []int{*p.OptionIndex}
	}
	cmd.Answers = []wire.ConvAnswerPick{pick}
	return cmd, nil
}

// answerQuestionCard 是 answer_session_menu 对提问卡的作答：与网页同一份服务端状态、同一条 conv.answer 路径。
func (a *App) answerQuestionCard(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	q, card, ok := a.questionCardOf(s.ID, p.MenuID)
	if card == nil {
		return nil, errors.New(wire.MenuReasonChanged)
	}
	if !ok {
		return nil, errors.New(wire.MenuReasonChanged)
	}
	p.SessionID = s.ID
	cmd, err := convAnswerFromArgs(q, p)
	if err != nil {
		return nil, err
	}
	if !card.Answerable {
		switch card.Phase {
		case "", wire.ConvPhaseDriving, wire.ConvPhaseStopped:
			return nil, errors.New(wire.ConvReasonAnswerTaken)
		}
		return nil, hintedError{code: wire.ConvReasonUnsupported, hint: "这张提问卡在这里答不了（兜底、正在读取或已离开这一题）：请用户在极客模式里回答，或按 Skill 第 5 步带 batchId 逐键作答。"}
	}
	if err = hnTextAnswerCode(q, cmd.Answers); err != nil {
		return nil, err
	}
	cmd.RequestID = firstNonEmptyStr(p.Key, uuid.NewString())
	res, code := a.convAnswerAwait(ctx, owner, cmd)
	status := ""
	if code != "" {
		a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: "failed", Detail: sessionToolAuditExtra(ctx) + " channel=question_card reason=" + code})
		return nil, errors.New(code)
	}
	switch res.Result {
	case wire.ConvAnswerApplied:
		status = "applied"
	case wire.ConvAnswerForwarded:
		status = "forwarded"
	case wire.ConvAnswerStopped:
		status = "stopped"
	default:
		if res.Reason == "no_reply" {
			return nil, hintedError{code: "no_reply", hint: "没有等到终端的回应，这份答案可能已经交出去了：先读这张提问卡的状态确认（已回答 / 正在填写 / 已停手），确认没有受理再重答，别立刻重复提交。"}
		}
		if res.Reason == wire.MenuReasonChanged && card.Queued {
			return nil, hintedError{code: wire.MenuReasonChanged, hint: "终端里的作答面板停在另一道题上：请用户在极客模式里切回这一题（⇧←），或先答面板上那一题。"}
		}
		return nil, errors.New(firstNonEmptyStr(res.Reason, "internal"))
	}
	// 审计只记到题数与字数，不记所填内容本身。
	chars := 0
	for _, ans := range cmd.Answers {
		chars += len([]rune(ans.Text))
	}
	detail := sessionToolAuditExtra(ctx) + " channel=question_card questions=" + strconv.Itoa(len(cmd.Answers)) + " discuss=" + strconv.FormatBool(cmd.Discuss)
	if chars > 0 {
		detail += " chars=" + strconv.Itoa(chars)
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: status, Detail: detail})
	out := map[string]any{"status": status, "sessionId": s.ID, "waitId": cmd.WaitID, "executionConfirmed": false}
	if res.DeliveryID != "" {
		out["deliveryId"] = res.DeliveryID
	}
	if res.Step > 0 {
		out["step"] = res.Step
	}
	if status == "forwarded" {
		out["hint"] = "对方已经不在等这个问题了，你的回答会作为一条消息发给它。"
	}
	if status == "stopped" {
		out["hint"] = "填到一半画面对不上，已经停手，已填的部分留在终端里；剩下的请用户在极客模式里接着回答。"
	}
	return out, nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// DSH 的提问卡与答复（P3，D1 @4、P4D）。
//
// 提问卡由 daemon 随对话投影报上来（ConvItem{kind=waiting, menuId=ask-<toolCallId>}），relay 不改它的内容，
// 只在下发给网页与 MCP 之前按 reply:<waitId>:<n> 那几行送达记录补上 Reply。答复本身就是一行送达记录：
// 一次 INSERT，同一个提问同一个 n 只有一个入口抢得到（answer_taken），不经暂存列表。

const dshAskPrefix = "ask-"

func isDSHAskWait(id string) bool {
	return strings.HasPrefix(id, dshAskPrefix) && len(id) > len(dshAskPrefix)
}

// The complete ask- identifier is also the waitId in reply:<waitId>:<n>.

// dshAskCache 记每个 DSH 会话里 relay 最近见过的开着的提问卡，供作答时对照与 MCP 列待办用。
// 持久快照记在 session_waits；relay 重启后列待办或作答时恢复。
type dshAskCache struct {
	mu      sync.Mutex
	items   map[string]map[string]wire.ConvItem // 会话 → 卡编号 → 卡
	retired map[string][]string                 // 会话 → 最近被替代的随机 epoch（有界且持久化）
	rev     map[string]dshConvPos               // 会话 → 最近见到的投影位置
	marks   map[string][]convRevMark            // 会话 → 本进程提交过的 daemon 位置

	// 查写库按会话串行：同一会话的读改写不交错，别的会话不受它的库 I/O 拖累。
	// tableMu 只在取锁、还锁时短暂持有，锁内不做任何 I/O；mu 只护上面几张内存表，锁内也不做库 I/O。
	tableMu  sync.Mutex
	sessions map[string]*dshSessionLock
}

// dshSessionLock 是一个会话的查写库锁，refs 为正时留在表里，归零即删。
type dshSessionLock struct {
	mu   sync.Mutex
	refs int
}

// lockSession 取得会话 sid 的查写库锁，返回的函数归还它。不可重入。
func (c *dshAskCache) lockSession(sid string) (unlock func()) {
	c.tableMu.Lock()
	if c.sessions == nil {
		c.sessions = map[string]*dshSessionLock{}
	}
	l := c.sessions[sid]
	if l == nil {
		l = &dshSessionLock{}
		c.sessions[sid] = l
	}
	l.refs++
	c.tableMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		c.tableMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(c.sessions, sid)
		}
		c.tableMu.Unlock()
	}
}

type convRevMark struct {
	relayRev      int64
	epoch         string
	projectionRev int64
}

type dshConvPos struct {
	epoch string
	rev   int64
}

func (c *dshAskCache) restored(sid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.rev[sid]
	return ok
}

func (c *dshAskCache) get(sid, waitID string) (wire.ConvItem, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[sid][waitID]
	return it, ok
}

func (c *dshAskCache) open(sid string) []wire.ConvItem {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]wire.ConvItem, 0, len(c.items[sid]))
	for _, it := range c.items[sid] {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func (c *dshAskCache) forget(sid string) {
	// 与同一会话正在进行的查写库串行，避免它把刚清掉的内存表写回去。
	unlock := c.lockSession(sid)
	defer unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, sid)
	delete(c.rev, sid)
	delete(c.retired, sid)
	delete(c.marks, sid)
}

// sinceToSource 把 relay 版本换成网页实际已见到的 daemon 位置；无法换算时重取整窗。
func (c *dshAskCache) sinceToSource(cmd wire.ConvSnapshotRequest) wire.ConvSnapshotRequest {
	if cmd.SinceRev == 0 {
		return cmd
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	marks := c.marks[cmd.SessionID]
	for i := len(marks) - 1; i >= 0; i-- {
		m := marks[i]
		if m.relayRev > cmd.SinceRev {
			continue
		}
		if m.epoch == cmd.Epoch && m.projectionRev > 0 {
			cmd.SinceRev = m.projectionRev
			return cmd
		}
		break
	}
	cmd.SinceRev, cmd.Epoch = 0, ""
	return cmd
}

// deriveConvReply 由一个提问的所有答复尝试推出卡上看的状态（P4D 的映射表）。
// 取最后一次尝试；被用户重发顶替的行不参与。没有可用的尝试返回 nil。
func deriveConvReply(attempts []sessionDelivery) *wire.ConvReply {
	var last *sessionDelivery
	lastN := 0
	for i := range attempts {
		d := &attempts[i]
		if d.State == deliveryStateReplaced {
			continue
		}
		_, n, err := wire.ParseReplyDeliveryID(d.DeliveryID)
		if err != nil || n < lastN {
			continue
		}
		last, lastN = d, n
	}
	if last == nil {
		return nil
	}
	r := &wire.ConvReply{DeliveryID: last.DeliveryID, Attempt: lastN, Answer: last.Text, AnswerShown: last.AnswerShown}
	switch last.State {
	case "failed":
		r.State, r.Reason = wire.ConvReplyFailed, publicDeliveryReason(last.Reason)
	case "done":
		switch last.Outcome {
		case wire.DeliverWritten:
			r.State = wire.ConvReplyWritten
		case wire.DeliverNotConfirmed:
			r.State, r.Reason = wire.ConvReplyNotConfirmed, "uncertain"
		default:
			r.State = wire.ConvReplyDelivered
		}
	default: // pending / inflight
		if last.Outcome == wire.DeliverWritten {
			r.State = wire.ConvReplyWritten
		} else {
			r.State, r.Cancellable = wire.ConvReplyQueued, true
		}
	}
	return r
}

// withReply 把答复状态补到一张提问卡上；答复已被智能体收下的，卡同时收成已回答。
func withReply(it wire.ConvItem, r *wire.ConvReply) wire.ConvItem {
	it.Reply = r
	if r != nil && r.State == wire.ConvReplyDelivered {
		it.State = "answered"
	}
	return it
}

// decorateConvReplies 在对话投影下发给网页与 MCP 之前补上提问卡的状态：
// 所有承载都补 Reply（答复送到没有），DSH 另外记承担任卡的持久投影。
func (a *App) decorateConvReplies(sid string, f wire.Frame) wire.Frame {
	return a.persistConversationFrame(sid, f)
}

// composeQuestionAnswers 把作答的选项与填写拼成答复的可读正文：题面原文加所选项文字。
// 提问卡与 DSH 的卡共用这一份校验与拼装，差别只在题目从哪来。
func composeQuestionAnswers(qs []wire.ConvQuestion, answers []wire.ConvAnswerPick) (string, string, error) {
	if code := checkConvAnswers(answers); code != "" {
		return "", "", errors.New(code)
	}
	if len(answers) != len(qs) {
		return "", "", errors.New(wire.ConvReasonAnswersInvalid)
	}
	var parts, shown []string
	for i, q := range qs {
		ans := answers[i]
		text := strings.TrimSpace(ans.Text)
		// After shared payload guards, reject in fixed per-question order:
		// Free permission, blank text, single-choice shape, bounds, empty answer.
		if ans.Text != "" && !q.Free && len(q.Options) > 0 {
			return "", "", errors.New(wire.MenuReasonTextRejected)
		}
		if ans.Text != "" && text == "" {
			return "", "", errors.New(wire.MenuReasonTextRequired)
		}
		if !q.Multi && (len(ans.Picks) > 1 || len(ans.Picks) > 0 && text != "") {
			return "", "", errors.New(wire.MenuReasonPicksInvalid)
		}
		selected := make(map[int]bool, len(ans.Picks))
		for _, p := range ans.Picks {
			if p < 0 || p >= len(q.Options) {
				return "", "", errors.New(wire.MenuReasonOutOfRange)
			}
			selected[p] = true
		}
		var picked, labels []string
		for p, opt := range q.Options {
			if selected[p] {
				picked = append(picked, opt.Label)
				labels = append(labels, opt.Label)
			}
		}
		if text != "" {
			picked = append(picked, text)
			labels = append(labels, ans.Text)
		}
		if len(picked) == 0 {
			return "", "", errors.New(wire.MenuReasonPicksInvalid)
		}
		shown = append(shown, strings.Join(labels, "、"))
		line := strings.Join(picked, "、")
		if q.Text != "" {
			line = q.Text + "\n" + line
		}
		parts = append(parts, line)
	}
	return strings.Join(parts, "\n\n"), strings.Join(shown, "\n\n"), nil
}

// answerDSHAsk 是对 DSH 提问卡的作答（网页与 MCP 共用的唯一入口）。
//
//   - 编号 reply:<waitId>:<n>：第一次 n=1；上一次是失败 / 没确认时，用 replaces 指向它再发一次，n 加一。
//   - 一次 INSERT（exclusive）：别的入口抢先了返回 answer_taken，不重复写。
//   - 不经暂存列表：这条答复自己就是一行送达记录，一小时截止从受理起算。
func (a *App) answerDSHAsk(ctx context.Context, actor string, s Session, waitID string, answers []wire.ConvAnswerPick, replaces string) (*wire.ConvReply, error) {
	if !isACPSession(s) || !isDSHAskWait(waitID) || len(waitID) > 120 {
		return nil, errors.New(wire.ConvReasonNotFound)
	}
	if s.EndedAt != nil {
		return nil, errors.New(wire.ConvReasonSessionEnded)
	}
	if _, err := a.restoreDSHAsks(s.ID); err != nil {
		return nil, err
	}
	it, ok := a.dshAsks.get(s.ID, waitID)
	if !ok {
		a.refreshDSHAsks(ctx, actor, s)
		it, ok = a.dshAsks.get(s.ID, waitID)
	}
	if !ok {
		return nil, errors.New(wire.ConvReasonNotFound)
	}
	q := termQuestionsFromItem(s.ID, it)
	return a.forwardQuestionAnswer(ctx, actor, s, q, waitID, answers, replaces, "dsh")
}

// withdrawDSHReply 撤回一次还没写进智能体的答复：对它发送达撤回。结果仍由 daemon 回执定，卡跟着回执变。
func (a *App) withdrawDSHReply(ctx context.Context, actor string, s Session, waitID string) (*wire.ConvReply, error) {
	if !isACPSession(s) || !isDSHAskWait(waitID) {
		return nil, errors.New(wire.ConvReasonNotFound)
	}
	attempts, err := a.deliveries.replyAttempts(ctx, s.ID, waitID)
	if err != nil {
		return nil, err
	}
	cur := deriveConvReply(attempts)
	if cur == nil {
		return nil, errors.New(wire.ConvReasonNotFound)
	}
	if !cur.Cancellable {
		return cur, errors.New("not_cancellable")
	}
	for _, d := range attempts {
		if d.DeliveryID == cur.DeliveryID && d.Owner == actor {
			if !a.sendDeliveryCancel(s, d) {
				return cur, errors.New("machine_offline")
			}
			return cur, nil
		}
	}
	return nil, errors.New(wire.ConvReasonNotFound)
}

// refreshDSHAsks 向 daemon 要一份对话快照，让 relay 重启后重新认得开着的提问卡（快照经过 decorateConvReplies 时记下）。
func (a *App) refreshDSHAsks(ctx context.Context, owner string, s Session) {
	waiter := newMCPConvWaiter(owner)
	a.requestConversationSnapshot(ctx, s.MachineID, waiter, wire.ConvSnapshotRequest{SessionID: s.ID, RequestID: uuid.NewString(), Tail: true})
	timer := time.NewTimer(sessionToolConvWait)
	defer timer.Stop()
	select {
	case <-waiter.ch:
	case <-timer.C:
		a.dropConvWaiter(waiter)
	case <-ctx.Done():
		a.dropConvWaiter(waiter)
	}
}

// answerDSHAskTool 是 answer_session_menu 对 DSH 提问卡的分支：作答 / 再发一次（replaces）/ 撤回（withdraw）。
func (a *App) answerDSHAskTool(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	var (
		reply *wire.ConvReply
		err   error
	)
	switch {
	case p.Discuss:
		return nil, errors.New(wire.ConvReasonUnsupported)
	case p.Withdraw:
		reply, err = a.withdrawDSHReply(ctx, owner, s, p.MenuID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": "cancel_requested", "sessionId": s.ID, "waitId": p.MenuID, "reply": reply}, nil
	}
	answers := p.Answers
	if len(answers) == 0 && (p.OptionIndex != nil || len(p.OptionIndexes) > 0 || p.Text != "") {
		pick := wire.ConvAnswerPick{Text: p.Text, Picks: p.OptionIndexes}
		if p.OptionIndex != nil {
			pick.Picks = []int{*p.OptionIndex}
		}
		answers = []wire.ConvAnswerPick{pick}
	}
	reply, err = a.answerDSHAsk(ctx, owner, s, p.MenuID, answers, p.Replaces)
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "accepted", "sessionId": s.ID, "waitId": p.MenuID, "reply": reply, "executionConfirmed": false}, nil
}

// The event type is retained for migration and transcript filtering only.
const dshAskStateEvent wire.Type = "session.dsh_asks"

type dshAskSnapshot struct {
	RetiredEpochs []string        `json:"retiredEpochs,omitempty"`
	SessionID     string          `json:"sessionId"`
	Epoch         string          `json:"epoch"`
	Rev           int64           `json:"rev"`
	Items         []wire.ConvItem `json:"items"`
}

const dshRetiredEpochLimit = 8

var errDSHAskStaleProjection = errors.New("dsh_ask_stale_projection")

// Assemble the DSH projection from the common wait store. Old snapshots are
// consumed only by migration.
func loadDSHAsks(repo interface {
	LoadSessionWaits(string) ([]sessionWait, error)
	LoadSessionWaitPosition(string) (*sessionWaitPosition, error)
}, sid string) (*dshAskSnapshot, error) {
	rows, err := repo.LoadSessionWaits(sid)
	if err != nil {
		return nil, err
	}
	position, err := repo.LoadSessionWaitPosition(sid)
	if err != nil {
		return nil, err
	}
	var snap *dshAskSnapshot
	if position != nil {
		snap = &dshAskSnapshot{SessionID: sid, Epoch: position.Epoch, Rev: position.ProjectionRev, RetiredEpochs: append([]string(nil), position.Retired...)}
	}
	for _, row := range rows {
		if !isACPWaitCarrier(row.Carrier) || row.PayloadKind != "conv_item" || row.Kind != "question" {
			continue
		}
		if snap == nil {
			snap = &dshAskSnapshot{SessionID: sid}
		}
		if row.State == "retired" {
			continue
		}
		if position == nil && (snap.Epoch == "" || row.ProjectionRev > snap.Rev) {
			snap.Epoch, snap.Rev = row.Epoch, row.ProjectionRev
		}
		if row.Epoch != snap.Epoch {
			continue
		}
		if row.State == "open" {
			var it wire.ConvItem
			if err := json.Unmarshal(row.Payload, &it); err != nil {
				return nil, err
			}
			snap.Items = append(snap.Items, it)
		}
	}
	return snap, nil
}

func (a *App) rememberDSHAsks(sid, epoch string, rev int64, items []wire.ConvItem, results ...*waitProjectionResult) error {
	lifecycle := a.sessions.sessionWriteLock(sid)
	lifecycle.Lock()
	defer lifecycle.Unlock()
	if s, ok := a.sessions.Get(sid); !ok || s.EndedAt != nil {
		return nil
	}
	lock := a.questionInputLock(sid)
	lock.Lock()
	defer lock.Unlock()
	session, _ := a.sessions.Get(sid)
	carrier := session.Vendor
	if isACPSession(session) {
		carrier = acpWaitCarrier(session)
	}
	if carrier == "" {
		carrier = session.Agent
	}
	if isACPSession(session) {
		if _, err := a.restoreDSHAsks(sid); err != nil {
			return err
		}
	}
	c := &a.dshAsks
	unlock := c.lockSession(sid)
	defer unlock()
	durablePos, err := a.sessions.repo.LoadSessionWaitPosition(sid)
	if err != nil {
		return err
	}
	c.mu.Lock()
	pos := c.rev[sid]
	retired := append([]string(nil), c.retired[sid]...)
	c.mu.Unlock()
	if durablePos != nil {
		pos = dshConvPos{durablePos.Epoch, durablePos.ProjectionRev}
		retired = append([]string(nil), durablePos.Retired...)
	}
	if slices.Contains(retired, epoch) || pos.epoch == epoch && pos.rev > rev {
		return errDSHAskStaleProjection
	}
	// A private reply leaves the daemon position alone, so the frames queued behind
	// it still reach the other viewers. It records unseen cards, and the cards the
	// user moved past: nothing is pushed for a terminal message nobody watched.
	private := len(results) > 0 && results[0].private
	hold := private && durablePos != nil && durablePos.Epoch == epoch
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return err
	}
	byID := map[string]sessionWait{}
	for _, row := range rows {
		if row.PayloadKind == "conv_item" || row.PayloadKind == "term_questions" {
			byID[row.WaitID] = row
		}
	}
	next := map[string]wire.ConvItem{}
	for _, row := range byID {
		if row.PayloadKind == "conv_item" && row.Epoch == pos.epoch && row.Kind == "question" && row.State == "open" {
			var it wire.ConvItem
			if err := json.Unmarshal(row.Payload, &it); err != nil {
				return err
			}
			next[row.WaitID] = it
		}
	}
	var changes []sessionWaitChange
	var retiredItems []wire.ConvItem
	if pos.epoch != "" && pos.epoch != epoch {
		retired = append(retired, pos.epoch)
		if len(retired) > dshRetiredEpochLimit {
			retired = retired[len(retired)-dshRetiredEpochLimit:]
		}
		carried := map[string]wire.ConvItem{}
		for id, old := range byID {
			if old.PayloadKind == "conv_item" && old.Epoch == pos.epoch && old.State == "open" {
				// A permission belongs to the old ACP process. Keep the durable
				// item across upgrade, but do not invent a live responder for it.
				if durablePos != nil && durablePos.CarryOpen && old.Kind == "permission" && old.State == "open" {
					continue
				}
				newRow := old
				newRow.Rev++
				if durablePos != nil && durablePos.CarryOpen && old.Kind == "question" && old.State == "open" {
					newRow.Epoch = epoch
					newRow.ProjectionRev = rev
					var it wire.ConvItem
					if err := json.Unmarshal(old.Payload, &it); err != nil {
						return err
					}
					carried[id] = it
				} else {
					newRow.State = "retired"
				}
				oldCopy := old
				changes = append(changes, sessionWaitChange{Previous: &oldCopy, Next: newRow})
				byID[id] = newRow
			}
		}
		next = carried
	}
	// A native user message is also a user-moved-on fact. Kite echoes carry a
	// delivery ID and are handled by the delivery transaction callback instead.
	for _, message := range items {
		if message.Kind != wire.ConvKindUser || message.Source != "terminal" || message.DeliveryID != "" || message.Queued {
			continue
		}
		for id, old := range byID {
			if old.PayloadKind != "conv_item" || old.Kind != "question" || old.State != "open" || old.Epoch != epoch {
				continue
			}
			var it wire.ConvItem
			if err := json.Unmarshal(old.Payload, &it); err != nil {
				return err
			}
			if it.AnswerBy != wire.ConvAnswerByMessage || it.Seq >= message.Seq || it.Reply != nil && it.Reply.State != wire.ConvReplyFailed && it.Reply.State != wire.ConvReplyNotConfirmed {
				continue
			}
			it.State, it.CloseReason = wire.ConvWaitWithdrawn, wire.ConvCloseUserMovedOn
			retiredItems = append(retiredItems, it)
			raw, err := json.Marshal(it)
			if err != nil {
				return err
			}
			row := old
			row.Payload = raw
			row.State = "retired"
			row.Rev++
			previous := old
			changes = append(changes, sessionWaitChange{Previous: &previous, Next: row})
			byID[id] = row
			delete(next, id)
		}
	}
	for _, it := range items {
		if it.Kind != "waiting" || it.MenuID == "" {
			continue
		}
		if old, ok := byID[it.MenuID]; ok && old.Kind == "permission" && (old.Epoch == epoch || old.State == "open") {
			var previous wire.ConvItem
			if err := json.Unmarshal(old.Payload, &previous); err != nil {
				return err
			}
			if it.Permission == nil {
				it.Permission = previous.Permission
			}
			if previous.PermissionDecision.Valid() {
				it.PermissionDecision = previous.PermissionDecision
				it.EndedAt = previous.EndedAt
			}
		}
		if old, ok := byID[it.MenuID]; ok && old.PayloadKind == "conv_item" && old.Epoch == epoch {
			var previous wire.ConvItem
			if err := json.Unmarshal(old.Payload, &previous); err != nil {
				return err
			}
			// Native projection cannot undo a relay reply or user-moved-on tombstone.
			if previous.Reply != nil {
				it = withReply(it, previous.Reply)
			}
			if old.State != "open" && it.State == "open" {
				it.State, it.CloseReason = previous.State, previous.CloseReason
			}
		}
		raw, err := json.Marshal(it)
		if err != nil {
			return err
		}
		kind := "permission"
		if it.WaitKind == wire.ConvWaitQuestion || isDSHAskWait(it.MenuID) {
			kind = "question"
		}
		state := "retired"
		if it.State == "answered" {
			state = "answered"
		}
		if it.State == "open" {
			state = "open"
			if kind == "question" {
				next[it.MenuID] = it
			}
		} else {
			delete(next, it.MenuID)
		}
		row := sessionWait{SessionID: sid, WaitID: it.MenuID, Kind: kind, Carrier: carrier, Epoch: epoch, Rev: 1, ProjectionRev: rev, PayloadKind: "conv_item", Payload: raw, State: state}
		if old, exists := byID[it.MenuID]; exists {
			if old.PayloadKind == "conv_item" && (old.Epoch == epoch || strings.HasPrefix(old.Epoch, "unprojected:") && !slices.Contains(retired, old.Epoch)) && old.State != "open" && state == "open" {
				delete(next, it.MenuID)
				continue
			}
			if old.Epoch == epoch && old.ProjectionRev == rev && old.State == state && equalWaitPayload(old.Payload, raw) {
				continue
			}
			row.Rev = old.Rev + 1
			if !hold {
				oldCopy := old
				changes = append(changes, sessionWaitChange{Previous: &oldCopy, Next: row})
			}
		} else {
			changes = append(changes, sessionWaitChange{Next: row})
		}
		byID[it.MenuID] = row
	}
	newPos := sessionWaitPosition{SessionID: sid, Epoch: epoch, ProjectionRev: rev, Rev: 1, Retired: retired}
	if newPos.Retired == nil {
		newPos.Retired = []string{}
	}
	if durablePos != nil {
		newPos.Rev = durablePos.Rev + 1 + int64(len(retiredItems))
		if durablePos.CarryOpen {
			seen := make(map[string]bool, len(items))
			for _, item := range items {
				if item.State == "open" {
					seen[item.MenuID] = true
				}
			}
			for id, old := range byID {
				if old.Kind == "question" && old.State == "open" && !seen[id] {
					newPos.CarryOpen = true
					break
				}
			}
		}
	}
	position := &sessionWaitPositionChange{Previous: durablePos, Next: newPos}
	if private {
		// Nothing of this epoch has been broadcast from a position a reply creates.
		position.Next.ProjectionRev = 0
	}
	unmoved := durablePos != nil && len(changes) == 0 && durablePos.Epoch == epoch && durablePos.ProjectionRev == rev && durablePos.CarryOpen == newPos.CarryOpen
	if hold {
		position, unmoved = nil, true
		// Each retired card is announced under a relay revision of its own.
		if n := int64(len(retiredItems)); n > 0 {
			next := *durablePos
			next.Rev += n
			position, unmoved = &sessionWaitPositionChange{Previous: durablePos, Next: next}, false
		}
	}
	if len(changes) != 0 || !unmoved {
		if err := a.sessions.repo.SaveSessionWaits(sid, changes, position); err != nil {
			return err
		}
	}
	var committed sessionWaitPosition
	if unmoved {
		committed = *durablePos
	} else {
		committed = position.Next
	}
	for _, result := range results {
		result.position = committed
		result.rows = byID
		result.retired = retiredItems
		result.duplicate = durablePos != nil && durablePos.Epoch == epoch && durablePos.ProjectionRev == rev && len(changes) == 0
	}
	for _, it := range items {
		if it.Kind == "waiting" && it.State != "open" && it.MenuID != "" {
			a.releaseQuestionAnswerClaim(sid, it.MenuID, "")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if durablePos == nil || committed.Rev > durablePos.Rev {
		if c.marks == nil {
			c.marks = map[string][]convRevMark{}
		}
		marks := c.marks[sid]
		for i := range retiredItems {
			marks = append(marks, convRevMark{committed.Rev - int64(len(retiredItems)) + int64(i), epoch, committed.ProjectionRev})
		}
		marks = append(marks, convRevMark{committed.Rev, epoch, committed.ProjectionRev})
		if len(marks) > 2048 {
			marks = marks[len(marks)-2048:]
		}
		c.marks[sid] = marks
	}
	if c.items == nil {
		c.items = map[string]map[string]wire.ConvItem{}
	}
	if c.rev == nil {
		c.rev = map[string]dshConvPos{}
	}
	if c.retired == nil {
		c.retired = map[string][]string{}
	}
	c.items[sid], c.rev[sid], c.retired[sid] = next, dshConvPos{committed.Epoch, committed.ProjectionRev}, retired
	return nil
}

func equalWaitPayload(left, right []byte) bool {
	var a, b wire.ConvItem
	return json.Unmarshal(left, &a) == nil && json.Unmarshal(right, &b) == nil && reflect.DeepEqual(a, b)
}

const waitLifecycleStart = "\x00start"

func (a *App) clearDSHAsks(sid, reason string) error {
	lock := a.questionInputLock(sid)
	lock.Lock()
	defer lock.Unlock()
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return err
	}
	position, err := a.sessions.repo.LoadSessionWaitPosition(sid)
	if err != nil {
		return err
	}
	if reason == waitLifecycleStart && position != nil && position.CarryOpen {
		return nil
	}
	if reason == "daemon_upgrading" {
		if position == nil {
			for _, row := range rows {
				if row.Carrier == "deepseek-harness" && row.PayloadKind == "conv_item" && row.State == "open" {
					next := sessionWaitPosition{SessionID: sid, Epoch: row.Epoch, Rev: 1, Retired: []string{}, CarryOpen: true}
					return a.sessions.repo.SaveSessionWaits(sid, nil, &sessionWaitPositionChange{Next: next})
				}
			}
			return nil
		}
		next := *position
		next.CarryOpen = true
		next.Rev++
		return a.sessions.repo.SaveSessionWaits(sid, nil, &sessionWaitPositionChange{Previous: position, Next: next})
	}
	var changes []sessionWaitChange
	hasDSHRows := false
	for _, old := range rows {
		if old.Carrier == "deepseek-harness" {
			hasDSHRows = true
		}
		if old.Carrier != "deepseek-harness" || old.State != "open" {
			continue
		}
		row := old
		row.State = "retired"
		row.Rev++
		previous := old
		changes = append(changes, sessionWaitChange{Previous: &previous, Next: row})
	}
	var positionChange *sessionWaitPositionChange
	if reason != waitLifecycleStart || position != nil || hasDSHRows {
		next := sessionWaitPosition{SessionID: sid, Rev: 1, Retired: []string{}}
		if position != nil {
			next = *position
			next.Retired = append([]string(nil), position.Retired...)
			next.Rev++
		}
		for _, row := range rows {
			if row.Carrier == "deepseek-harness" && row.Epoch != "" && (position == nil || row.Epoch != position.Epoch) && !slices.Contains(next.Retired, row.Epoch) {
				next.Retired = append(next.Retired, row.Epoch)
			}
		}
		if position != nil && position.Epoch != "" && !slices.Contains(next.Retired, position.Epoch) {
			next.Retired = append(next.Retired, position.Epoch)
		}
		if len(next.Retired) > dshRetiredEpochLimit {
			next.Retired = next.Retired[len(next.Retired)-dshRetiredEpochLimit:]
		}
		next.Epoch = ""
		next.ProjectionRev = 0
		if next.Retired == nil {
			next.Retired = []string{}
		}
		next.CarryOpen = false
		positionChange = &sessionWaitPositionChange{Previous: position, Next: next}
	}
	if err := a.sessions.repo.SaveSessionWaits(sid, changes, positionChange); err != nil {
		return err
	}
	a.dshAsks.forget(sid)
	return nil
}

func (a *App) restoreDSHAsks(sid string) (bool, error) {
	c := &a.dshAsks
	if c.restored(sid) {
		return true, nil
	}
	unlock := c.lockSession(sid)
	defer unlock()
	if c.restored(sid) {
		return true, nil
	}
	snap, err := loadDSHAsks(a.sessions.repo, sid)
	if err != nil || snap == nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]map[string]wire.ConvItem{}
	}
	if c.rev == nil {
		c.rev = map[string]dshConvPos{}
	}
	if c.retired == nil {
		c.retired = map[string][]string{}
	}
	next := map[string]wire.ConvItem{}
	for _, it := range snap.Items {
		next[it.MenuID] = it
	}
	c.items[sid], c.rev[sid], c.retired[sid] = next, dshConvPos{snap.Epoch, snap.Rev}, snap.RetiredEpochs
	return true, nil
}
