package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 提问卡的状态（daemon 侧持有，网页只渲染）────────────────────────────────────────
//
// 卡本身（题面、answered / withdrawn / ended 这些终态）在 convproj 的投影里，只有会话记录和轮次结束能给终态（I4）。
// 这里持有的是「这张卡此刻能不能在网页上答」：
//
//	loading   钩子证明在等人，题面还没拿到
//	open      有题面、有证明，屏幕停在第一题上且结构对得上 → 能答
//	terminalOnly  题面超出字段限制，无法忠实显示 → 去极客模式
//	driving   接受了一份 conv.answer，正在替用户填
//	stopped   填到一半画面不符，停手
//	left      面板从屏幕上消失满 convWaitGrace，等记录给结果
//
// 面板消失、按键发完、时间过去都不给终态。

// convAskMemoTTL 是卡到终态后保留 requestId → 回执的时间（供重放查询）。
const convAskMemoTTL = 10 * time.Minute

// A drive owns no session-wide write/epoch lock while observing the screen.
// Cancellation is signalled before user bytes enter the ordered input queue.
type askDriveControl struct {
	ctx    context.Context
	cancel context.CancelFunc
	user   atomic.Bool
}

func newAskDriveControl(parent context.Context, limit time.Duration) *askDriveControl {
	ctx, cancel := context.WithTimeout(parent, limit)
	return &askDriveControl{ctx: ctx, cancel: cancel}
}
func (c *askDriveControl) stopReason() string {
	if c.user.Load() {
		return wire.ConvReasonStopped
	}
	if c.ctx.Err() != nil {
		return wire.ConvReasonNativeGone
	}
	return ""
}
func (s *ptySession) preemptQuestionDrive() {
	s.viewerInputSeq.Add(1)
	s.lastViewerInputAt.Store(time.Now().UnixMilli())
	if drive := s.questionDrive.Load(); drive != nil {
		drive.user.Store(true)
		drive.cancel()
		s.screenWake.broadcast()
	}
}
func (p *ProcSupervisor) preemptQuestionDrive(sessionID string) {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	if ps, ok := sess.(*ptySession); ok {
		ps.preemptQuestionDrive()
	}
}
func (p *ProcSupervisor) launchConvAnswer(cmd wire.ConvAnswer) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	var epoch uint64
	if ps, ok := sess.(*ptySession); ok {
		epoch = ps.viewerInputSeq.Load()
	}
	go p.AnswerConv(cmd, epoch)
}

type askAttempt struct {
	done chan struct{}
	res  wire.ConvAnswerResult
}

type askCard struct {
	menuID         string
	proven         bool      // 见过「此刻真在等人」的证明
	hookProof      bool      // 见过该提问的 AskUserQuestion 钩子事件（屏幕认不出时仍按钩子题面开卡）
	panelSeen      bool      // 曾识别出该提问面板；识别过再离开的不再回到降级卡
	goneSince      time.Time // 面板从屏幕上消失的起点
	timerSet       bool      // 已为这一次消失排了去抖定时器
	taken          bool      // 一份答案已被受理（I5）
	stopped        bool
	attempts       map[string]*askAttempt
	endedAt        time.Time
	lastDiagnostic string
	unmatchedSince time.Time
	unmatchedTimer bool
	askQueued      bool
	driving        bool
	pendingCount   int
	dismissDriver  *askDriver // active only while AnswerConv owns menuAnswerMu
}

func (c *askCard) attempt(id string) *askAttempt {
	if c.attempts == nil {
		c.attempts = map[string]*askAttempt{}
	}
	return c.attempts[id]
}

// askPanelGone：提问面板已从屏幕上消失（锚点和页脚都不在，避免把重绘中途的半屏当成消失）。
func askPanelGone(vendor, screen string) bool {
	if form := agentRows[vendor].tty.askPanel; form != nil {
		return form.gone(screen)
	}
	return claudeAskPanelGone(screen)
}

func askParse(vendor, screen string) (askPanel, bool) {
	if form := agentRows[vendor].tty.askPanel; form != nil {
		return form.parse(screen)
	}
	return parseClaudeAsk(screen)
}

// askFirstPageReady：屏幕停在第一题上、结构对得上题面（这时才能驱动，D0）。
func askFirstPageReady(vendor, screen string, qs []wire.ConvQuestion) bool {
	if len(qs) == 0 {
		return false
	}
	p, ok := askParse(vendor, screen)
	return ok && p.pageMatches(vendor, qs, 0)
}

// syncQuestionLocked 在屏幕重绘、钩子证明、记录到达时核对一次提问卡（持 convMu）。
func (s *ptySession) syncQuestionLocked(signal *convSignal) {
	if s.convProj == nil {
		return
	}
	if compact := compactScreenFor(s.convVendor); compact != nil {
		_, inputReadable := s.deliveryInputBox(s.convVendor)
		s.convProj.ObserveCompactingScreen(compact(convCanonicalScreen(s.conversationScreen())), inputReadable, time.Now())
	}
	if signal != nil && signal.Kind == "question" && s.convSignalOpensQuestion(signal) {
		spec := convproj.QuestionSpec{ToolUseID: signal.ToolUseID, PendingKey: strconv.FormatUint(signal.generation, 10)}
		if signal.ask != nil {
			spec.Questions = signal.ask.Questions
		}
		s.convProj.OpenQuestion(spec)
	}
	item, open := s.convProj.OpenQuestionItem()
	if !open {
		s.finishQuestionLocked()
		return
	}
	if item.WaitQueued && item.AnswerBy == wire.ConvAnswerByMessage {
		// 这一轮已经结束或被打断：终端里不再有这张卡的原生队列，它不能再占着「终端在等作答」这一位
		// （否则按键与输入框里退回的排队消息都被当成作答挡下）。卡本身仍开着，答案按消息送达（relay 读持久卡）。
		s.finishQuestionLocked()
		return
	}
	if s.ask == nil || s.ask.menuID != item.MenuID {
		prev := s.ask
		s.ask = &askCard{menuID: item.MenuID}
		if prev != nil && strings.HasPrefix(prev.menuID, "q:pending:") {
			// 临时编号换成真编号：状态原样接过来（同一张卡，不换、不重复）。
			next := *prev
			next.menuID = item.MenuID
			if strings.HasPrefix(item.MenuID, "q:pending:") {
				next.hookProof = false
				next.panelSeen = false
			}
			s.ask = &next
		} else if prev != nil {
			s.rememberEndedLocked(prev)
		}
	}
	card := s.ask
	if askProofFromDrive(s.convVendor) && item.Drive != nil {
		card.proven = true
	}
	if signal != nil && signal.Kind == "question" {
		card.proven = true
		if s.convSignalOpensQuestion(signal) {
			match := false
			if signal.ToolUseID != "" {
				match = item.MenuID == convproj.QuestionMenuID(signal.ToolUseID)
			} else if strings.HasPrefix(item.MenuID, "q:pending:") {
				match = item.MenuID == "q:pending:"+strconv.FormatUint(signal.generation, 10)
			}
			if match {
				card.hookProof = true
			}
		}
	}
	card.askQueued = item.WaitQueued
	s.convWaitStatusLocked(!item.WaitQueued)
	if item.WaitQueued {
		if card.taken && !card.driving && len(unansweredQuestions(item.Questions)) < card.pendingCount {
			card.taken = false
			card.stopped = false
			s.convProj.SetQuestionView(item.MenuID, "", nil, false)
			item.Phase, item.Drive = "", nil
		}
		// A queued card normally has no visible panel. Only the native record
		// can close it; a missing panel must not move it to left.
		if item.Phase == wire.ConvPhaseLeft {
			s.convProj.SetQuestionView(item.MenuID, "", nil, false)
			item.Phase, item.Drive = "", nil
		}
		s.publishQuestionCardLocked(&item)
		return
	}
	if carrierExact(s.convVendor) == carrierCodexProto {
		s.syncCodexQuestionLocked(card, item)
		return
	}

	view := convCanonicalScreen(s.conversationScreen())
	if view == "" {
		return // 同步输出期间读不到屏：不改显示状态
	}
	screen := s.askScreen()
	vendor := s.convVendor
	gone := askPanelGone(vendor, view)
	panel, panelParsed := askParse(vendor, screen)
	if panelParsed {
		card.panelSeen = true
	}
	hookFallback := card.hookProof && len(item.Questions) > 0 && !panelParsed && !card.taken && !card.stopped && !card.panelSeen
	phase, terminalOnly, drive := item.Phase, item.TerminalOnly, item.Drive
	now := time.Now()
	switch {
	case gone:
		if card.goneSince.IsZero() {
			card.goneSince = now
		}
		if now.Sub(card.goneSince) >= convWaitGrace {
			if hookFallback {
				card.goneSince = time.Time{}
				phase, terminalOnly = "", true
			} else {
				phase = wire.ConvPhaseLeft
				if phase != item.Phase {
					drive = nil
				}
			}
		} else if !card.timerSet {
			card.timerSet = true
			// poll-ok: 面板消失的宽限期只是让「离开」晚一点判定；主信号是屏幕变化与会话记录，这里只补一次到期重算。
			time.AfterFunc(convWaitGrace+100*time.Millisecond, func() {
				s.convMu.Lock()
				if s.ask == card {
					card.timerSet = false
				}
				s.convMu.Unlock()
				s.syncConvWaiting()
			})
		}
	default:
		card.goneSince = time.Time{}
		switch {
		case card.taken && !card.stopped:
			phase = wire.ConvPhaseDriving
		case card.stopped:
			phase = wire.ConvPhaseStopped
		case len(item.Questions) == 0:
			if phase != wire.ConvPhaseLoading {
				phase = wire.ConvPhaseLoading
			}
			if askFallbackOf(vendor) == askFallbackLoading && s.askTerminalFallbackLocked(card, now) {
				phase, terminalOnly = "", true
			}
		default:
			p, parsed := askParse(vendor, screen)
			review := parsed && p.review != nil
			ready := askFirstPageReady(vendor, screen, item.Questions)
			reason := "matched"
			if !parsed {
				reason = "panel_unrecognized"
			} else if !ready {
				reason = "panel_mismatch"
			} else if !card.proven {
				reason = "proof_missing"
			}
			diagnostic := reason + ":" + strconv.FormatBool(card.proven) + ":" + strconv.FormatBool(ready)
			if card.lastDiagnostic != diagnostic {
				card.lastDiagnostic = diagnostic
				if log := convLedgerLogger(s.sup); log != nil {
					log.Info("question card proof", zap.String("session", s.sessionID), zap.Bool("proven", card.proven), zap.Bool("matched", ready), zap.String("reason", reason))
				}
			}
			switch {
			case review:
				// 停在提交前的核对页：这是用户在极客模式里答着，卡不动。
			case ready && card.proven:
				card.unmatchedSince = time.Time{}
				phase, terminalOnly = "", false
			default:
				if hookFallback {
					card.unmatchedSince = time.Time{}
					phase, terminalOnly = "", true
				} else {
					phase = wire.ConvPhaseLoading
					// Native question proof without a supported terminal panel must
					// eventually offer the terminal instead of loading forever.
					if fallback := askFallbackOf(vendor); (fallback == askFallbackLoading || (fallback == askFallbackProven && card.proven)) && s.askTerminalFallbackLocked(card, now) {
						phase, terminalOnly = "", true
					}
				}
			}
		}
	}
	if phase != item.Phase || terminalOnly != item.TerminalOnly || (drive == nil) != (item.Drive == nil) {
		s.convProj.SetQuestionView(item.MenuID, phase, drive, terminalOnly)
		if updated, ok := s.convProj.OpenQuestionItem(); ok && updated.MenuID == item.MenuID {
			item = updated
		}
	}
	dismissible := panelParsed && panel.review == nil && panel.rowOf(askRowChat) >= 0 && !terminalOnly
	if s.convProj.SetQuestionDismissible(item.MenuID, dismissible) {
		if updated, ok := s.convProj.OpenQuestionItem(); ok && updated.MenuID == item.MenuID {
			item = updated
		}
	}
	s.publishQuestionCardLocked(&item)
}

func (s *ptySession) askTerminalFallbackLocked(card *askCard, now time.Time) bool {
	if card.unmatchedSince.IsZero() {
		card.unmatchedSince = now
	}
	if now.Sub(card.unmatchedSince) >= 4*time.Second {
		return true
	}
	if !card.unmatchedTimer {
		card.unmatchedTimer = true
		// poll-ok: screen and hook updates are primary; this deadline exits a persistent mismatch.
		time.AfterFunc(4*time.Second, func() {
			s.convMu.Lock()
			if s.ask == card {
				card.unmatchedTimer = false
			}
			s.convMu.Unlock()
			s.syncConvWaiting()
		})
	}
	return false
}

// questionCardInfo 是这张卡此刻的状态摘要（term.questions.card）：能不能在这里答、处在哪一步。
func questionCardInfo(item wire.ConvItem) wire.TermQuestionCard {
	answerable := item.State == wire.ConvWaitOpen && (item.Reply == nil || item.Reply.State == wire.ConvReplyFailed || item.Reply.State == wire.ConvReplyNotConfirmed) && len(item.Questions) > 0 && !item.TerminalOnly &&
		(item.Phase == "" || item.Phase == wire.ConvPhaseDriving)
	return wire.TermQuestionCard{WaitID: item.MenuID, Answerable: answerable, Dismissible: item.Dismissible && !item.WaitQueued && !item.TerminalOnly, Queued: item.WaitQueued, Phase: item.Phase}
}

// publishQuestionCardLocked 把卡状态交给 relay（M1 靠它判「这张卡能在这里答」）：按卡发一帧 term.questions，
// 各家同一条路（codex 的题面也来自会话记录与协议请求，不读屏）。item=nil 表示卡已收。
func (s *ptySession) publishQuestionCardLocked(item *wire.ConvItem) {
	var info *wire.TermQuestionCard
	if item != nil {
		v := questionCardInfo(*item)
		info = &v
	}
	prev := s.askInfo.Load()
	if (prev == nil) == (info == nil) && (info == nil || *prev == *info) && (item == nil || !item.WaitQueued) && (item == nil || s.askQuestionsSent) {
		return
	}
	s.askInfo.Store(info)
	if s.sup == nil {
		return
	}
	switch {
	case item == nil:
		if s.askQuestionsSent {
			s.askQuestionsSent, s.askQuestionsSig = false, ""
			s.emitQuestionsFrame(wire.TermQuestions{SessionID: s.sessionID, Questions: []wire.Question{}, OpenKeys: []string{}})
		}
	case len(item.Questions) > 0:
		qs, mode, keys := item.Questions, "answer", []string{}
		if item.WaitQueued {
			// 排队提问（codex 的异步提问）：只报还没答的题；终端里按 Shift+← 打开作答面板。
			qs, mode, keys = unansweredQuestions(item.Questions), "queued", []string{"shift_left"}
		}
		v := wire.TermQuestions{SessionID: s.sessionID, BatchID: item.MenuID, Count: len(qs), Complete: true, Mode: mode, OpenKeys: keys, Card: info}
		for _, q := range qs {
			wq := wire.Question{Text: q.Text, Header: q.Header, MultiSelect: q.Multi, Free: q.Free}
			for _, o := range q.Options {
				wq.Options = append(wq.Options, wire.QuestionOption{Label: o.Label, Description: o.Hint})
			}
			v.Questions = append(v.Questions, wq)
		}
		boundQuestionMetadata(&v)
		sig, _ := json.Marshal(v)
		if s.askQuestionsSent && string(sig) == s.askQuestionsSig {
			return // 排队卡每次同步都会走到这里：内容没变不重发
		}
		s.askQuestionsSent, s.askQuestionsSig = true, string(sig)
		s.emitQuestionsFrame(v)
	}
}

func (s *ptySession) emitQuestionsFrame(v wire.TermQuestions) {
	if f, err := wire.NewFrame(wire.TypeTermQuestions, v); err == nil {
		s.sup.emit(f)
	}
}

// convSignalOpensQuestion：这份「在等人」的证明能不能让对话页放出一张提问卡。Claude 只认 AskUserQuestion 的钩子
// （Notification 之类的提醒不带这个标记），Codex 的提问证明来自协议的 item/tool/requestUserInput 请求。
func (s *ptySession) convSignalOpensQuestion(signal *convSignal) bool {
	if carrierExact(s.convVendor) == carrierCodexProto {
		return true
	}
	return signal.AskTool
}

// finishQuestionLocked：投影里已经没有开着的提问卡（有了记录里的结果，或轮次 / 会话结束）。
func (s *ptySession) finishQuestionLocked() {
	if s.ask == nil {
		return
	}
	s.rememberEndedLocked(s.ask)
	s.ask = nil
	s.convWaitStatusLocked(false)
	s.publishQuestionCardLocked(nil)
	if sig := s.convSignal.Load(); sig != nil && sig.Kind == "question" {
		if s.convSignal.CompareAndSwap(sig, nil) && s.convSignalObserver != nil {
			s.convSignalObserver(nil)
		}
	}
}

func (s *ptySession) rememberEndedLocked(c *askCard) {
	c.endedAt = time.Now()
	if s.askEnded == nil {
		s.askEnded = map[string]*askCard{}
	}
	now := time.Now()
	for id, old := range s.askEnded {
		if now.Sub(old.endedAt) > convAskMemoTTL {
			delete(s.askEnded, id)
		}
	}
	if len(c.attempts) > 0 {
		s.askEnded[c.menuID] = c
	}
}

// convWaitStatusLocked 只维护「有一张开着的提问卡」这一位，deliveryBlocked 靠它判断此刻不能往输入框写。
func (s *ptySession) convWaitStatusLocked(open bool) {
	if s.askOpen.Swap(open) && !open {
		s.sup.wakeDeliveries(s.sessionID)
	}
}

// noteQuestionInputSource 记下这张卡最后一次作答输入的来源：智能体经工具逐键作答是 agent，其余（极客模式里敲键盘）是 terminal。
func (s *ptySession) noteQuestionInputSource(cmd wire.TermInput, data []byte) {
	if s.convProj == nil || !askKeystrokes(data) {
		return
	}
	via := wire.ConvViaTerminal
	if cmd.Via == wire.ConvViaAgent {
		via = wire.ConvViaAgent
	}
	s.convMu.Lock()
	card := s.ask
	s.convMu.Unlock()
	if card != nil && (cmd.WaitID == "" || cmd.WaitID == card.menuID) {
		s.convProj.NoteQuestionInput(card.menuID, via)
	}
}

var askControlReportRE = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[ -/]*[@E-~]`)

// askKeystrokes：这段输入里有没有真的作答用的键（可打印字符、回车、方向键、退格）。焦点、鼠标、终端应答之类的控制报告不算，
// 否则网页一次焦点变化就会把「智能体答的」改记成「在极客模式里答的」。
func askKeystrokes(data []byte) bool {
	rest := askControlReportRE.ReplaceAll(data, nil)
	return len(rest) > 0
}

// ── conv.answer ─────────────────────────────────────────────────────────────

func askResult(cmd wire.ConvAnswer, result, reason string, step int) wire.ConvAnswerResult {
	return wire.ConvAnswerResult{SessionID: cmd.SessionID, WaitID: cmd.WaitID, RequestID: cmd.RequestID, Result: result, Reason: reason, Step: step}
}

// AnswerConv 受理一份对提问卡的作答（answers 与 discuss 二选一）。同一个 requestId 重放回同一结果；
// 一张卡只接受一份答案（I5），卡进入驱动中以后后到的提交一律 answer_taken。
func (s *ptySession) AnswerConv(cmd wire.ConvAnswer, expectedViewer ...uint64) wire.ConvAnswerResult {
	s.convMu.Lock()
	var card *askCard
	switch {
	case s.ask != nil && s.ask.menuID == cmd.WaitID:
		card = s.ask
	case s.askEnded[cmd.WaitID] != nil:
		card = s.askEnded[cmd.WaitID]
	}
	if card != nil {
		if a := card.attempt(cmd.RequestID); a != nil {
			s.convMu.Unlock()
			<-a.done
			return a.res
		}
	}
	if card == nil || card != s.ask {
		// Other queued call IDs remain independently answerable even while the
		// terminal presents the oldest card. Relay forwards these immediately.
		if s.convProj != nil {
			if it, ok := s.convProj.QuestionItem(cmd.WaitID); ok && it.State == wire.ConvWaitOpen && (it.WaitQueued || it.AnswerBy == wire.ConvAnswerByMessage) {
				s.convMu.Unlock()
				return askResult(cmd, wire.ConvAnswerFailed, wire.ConvReasonNativeGone, 0)
			}
		}
		s.convMu.Unlock()
		reason := wire.ConvReasonNotFound
		if card != nil {
			reason = wire.ConvReasonAnswerTaken
		}
		return askResult(cmd, wire.ConvAnswerFailed, reason, 0)
	}
	item, ok := s.convProj.QuestionItem(card.menuID)
	if !ok || item.State != wire.ConvWaitOpen {
		s.convMu.Unlock()
		return askResult(cmd, wire.ConvAnswerFailed, wire.ConvReasonSessionEnded, 0)
	}
	fail := func(reason string) wire.ConvAnswerResult {
		s.convMu.Unlock()
		return askResult(cmd, wire.ConvAnswerFailed, reason, 0)
	}
	if card.taken {
		return fail(wire.ConvReasonAnswerTaken)
	}
	if len(expectedViewer) > 0 && expectedViewer[0] != s.viewerInputSeq.Load() {
		return fail(wire.ConvReasonStopped)
	}
	if item.AnswerBy == wire.ConvAnswerByMessage {
		return fail(wire.ConvReasonNativeGone)
	}
	if item.TerminalOnly || len(item.Questions) == 0 || item.Phase != "" {
		return fail(wire.ConvReasonUnsupported)
	}
	if cmd.Discuss && !item.Dismissible {
		return fail(wire.ConvReasonUnsupported)
	}
	if cmd.Discuss == (len(cmd.Answers) > 0) {
		return fail(wire.ConvReasonAnswersInvalid)
	}
	if carrierExact(s.convVendor) == carrierCodexProto {
		return s.answerCodexConvLocked(cmd, card, item)
	}
	qs := item.Questions
	if item.WaitQueued {
		return fail(wire.ConvReasonUnsupported) // 排队提问只有 codex 有，走上面的协议作答
	}
	{
		if !card.proven {
			return fail(wire.ConvReasonNativeGone)
		}
		if !askFirstPageReady(s.convVendor, s.askScreen(), qs) {
			// 面板还在，但已经不是这一题：relay 转消息时排在当前那题之后。
			return fail(wire.ConvReasonNativeChanged)
		}
		if !cmd.Discuss {
			if r := validateAnswers(qs, cmd.Answers); r != "" {
				return fail(r)
			}
		}
	}
	if !s.menuAnswerMu.TryLock() {
		return fail(wire.MenuReasonBusy)
	}
	attempt := &askAttempt{done: make(chan struct{})}
	if card.attempts == nil {
		card.attempts = map[string]*askAttempt{}
	}
	card.attempts[cmd.RequestID] = attempt
	card.taken = true
	card.driving = true
	parent := context.Background()
	if s.sup != nil && s.sup.ctx != nil {
		parent = s.sup.ctx
	}
	control := newAskDriveControl(parent, askTotalWait)
	s.questionDrive.Store(control)
	defer func() { control.cancel(); s.questionDrive.CompareAndSwap(control, nil) }()
	via := cmd.Via
	if via != wire.ConvViaAgent {
		via = wire.ConvViaCard
	}
	menuID := card.menuID
	s.convMu.Unlock()
	defer s.menuAnswerMu.Unlock()

	s.convProj.SetQuestionView(menuID, wire.ConvPhaseDriving, &wire.ConvDrive{RequestID: cmd.RequestID}, false)
	if !cmd.Discuss {
		s.convProj.NoteQuestionSubmitted(menuID, via, cmd.Answers)
	}
	s.syncConvWaiting()
	s.diagnoseAsk(askDiagnosticEvent{Phase: "begin", RequestID: cmd.RequestID, MenuID: menuID, Questions: qs})
	d := newAskDriver(ptyAskTerm{s: s, control: control}, s.convVendor, qs, cmd.Answers)
	if cmd.Discuss {
		d.deadline = time.Now().Add(3 * time.Second)
	}
	d.progress = func(step int) {
		s.convProj.SetQuestionView(menuID, wire.ConvPhaseDriving, &wire.ConvDrive{RequestID: cmd.RequestID, Step: step}, false)
	}
	var err error
	if cmd.Discuss {
		s.convMu.Lock()
		card.dismissDriver = d
		s.convMu.Unlock()
		err = dismissClaudeQuestion(s)
		s.convMu.Lock()
		card.dismissDriver = nil
		s.convMu.Unlock()
	} else {
		err = d.run()
	}
	if reason := control.stopReason(); reason != "" {
		err = &askStop{Step: d.step, Reason: reason, Detail: "drive cancelled or timed out"}
	}
	res := askResult(cmd, wire.ConvAnswerApplied, "", d.step)
	s.convMu.Lock()
	card.driving = false
	switch {
	case err == nil:
		// 驱动完成且面板消失 → 已离开；终态等记录。
		card.goneSince = time.Now().Add(-convWaitGrace)
		s.convProj.SetQuestionView(menuID, wire.ConvPhaseLeft, nil, false)
	default:
		var stop *askStop
		if !errors.As(err, &stop) {
			stop = &askStop{Step: d.step, Reason: wire.MenuReasonWriteFailed, Detail: err.Error()}
		}
		s.diagnoseAsk(askDiagnosticEvent{Phase: "stopped", Step: d.step, CompletedSteps: d.step, Reason: stop.Reason, Detail: stop.Detail})
		if control.user.Load() {
			card.stopped = true
			res = askResult(cmd, wire.ConvAnswerStopped, wire.ConvReasonStopped, d.step)
			s.convProj.SetQuestionView(menuID, wire.ConvPhaseStopped, &wire.ConvDrive{RequestID: cmd.RequestID, Step: d.step, Reason: wire.ConvReasonStopped}, false)
		} else if control.ctx.Err() != nil {
			card.taken = false
			res = askResult(cmd, wire.ConvAnswerFailed, wire.ConvReasonNativeGone, d.step)
			s.convProj.SetQuestionView(menuID, wire.ConvPhaseStopped, &wire.ConvDrive{RequestID: cmd.RequestID, Step: d.step, Reason: wire.ConvReasonNativeGone}, false)
		} else if d.step == 0 {
			// 一个键也没按：卡回到作答形态，可以再试。
			card.taken = false
			delete(card.attempts, cmd.RequestID)
			res = askResult(cmd, wire.ConvAnswerFailed, stop.Reason, 0)
			s.convProj.SetQuestionView(menuID, "", nil, false)
		} else {
			card.stopped = true
			res = askResult(cmd, wire.ConvAnswerStopped, wire.ConvReasonStopped, d.step)
			s.convProj.SetQuestionView(menuID, wire.ConvPhaseStopped, &wire.ConvDrive{RequestID: cmd.RequestID, Step: d.step, Reason: stop.Reason}, false)
		}
	}
	s.diagnoseAsk(askDiagnosticEvent{Phase: "result", Step: d.step, CompletedSteps: d.step, Reason: res.Reason, Detail: res.Result})
	attempt.res = res
	close(attempt.done)
	s.convMu.Unlock()
	s.syncConvWaiting()
	return res
}

// ── 真终端上的 askTerm ───────────────────────────────────────────────────────

type ptyAskTerm struct {
	s       *ptySession
	control *askDriveControl
}

func (t ptyAskTerm) read() string { return t.s.askScreen() }
func (t ptyAskTerm) press(keys []byte, final bool, guard func(string) bool) error {
	s := t.s
	write := func() error {
		if t.control != nil {
			if reason := t.control.stopReason(); reason != "" {
				return &askStop{Reason: reason, Detail: "drive no longer owns input"}
			}
		}
		s.convMu.Lock()
		defer s.convMu.Unlock()
		if guard != nil && !guard(s.askScreen()) {
			return &askStop{Reason: wire.MenuReasonChanged, Detail: "screen changed before write"}
		}
		if final {
			s.noteInput()
		} else {
			s.noteRawInput()
		}
		if n, err := s.backend().Write(keys); err != nil || n != len(keys) {
			return &askStop{Reason: wire.MenuReasonWriteFailed, Detail: "terminal write failed"}
		}
		return nil
	}
	if s.sup != nil {
		return s.sup.withTUIInputEpoch(s.sessionID, s, write)
	}
	return write()
}
func (t ptyAskTerm) waitFor(limit time.Duration, pred func(string) bool) (string, bool) {
	ctx := context.Background()
	if t.control != nil {
		ctx = t.control.ctx
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	var last string
	for {
		wake := t.s.screenWake.next()
		if ctx.Err() != nil {
			return last, false
		}
		last = t.read()
		if pred(last) {
			return last, true
		}
		select {
		case <-ctx.Done():
			return last, false
		case <-timer.C:
			last = t.read()
			return last, pred(last) && ctx.Err() == nil
		case <-wake:
		}
	}
}

// ProcSupervisor 入口：relay 转来的 conv.answer。
func (p *ProcSupervisor) AnswerConv(cmd wire.ConvAnswer, expectedViewer ...uint64) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	if ds, isDSH := sess.(*acpSession); isDSH {
		// DSH 的批准卡 / 提问卡：和网页卡片、REPL 内联菜单答的是同一个等待项（谁先到谁生效，后到的得 answer_taken）。
		if f, err := wire.NewFrame(wire.TypeConvAnswerResult, ds.AnswerConv(cmd)); err == nil && p.emit != nil {
			p.emit(f)
		}
		return
	}
	s, ok := sess.(*ptySession)
	var res wire.ConvAnswerResult
	if !ok || s.convProj == nil {
		res = askResult(cmd, wire.ConvAnswerFailed, wire.ConvReasonSessionEnded, 0)
	} else {
		res = s.AnswerConv(cmd, expectedViewer...)
	}
	if p.emit == nil {
		return
	}
	if f, err := wire.NewFrame(wire.TypeConvAnswerResult, res); err == nil {
		p.emit(f)
	}
}

// blocker identifies an independent reason ordinary delivery cannot write.
type blocker string

// inputBlockers lists the independent reasons ordinary delivery cannot write.
func inputBlockers(ps *ptySession) []blocker {
	p := ps.sup
	var blockers []blocker
	p.mu.Lock()
	state, blocked := p.tuiBlocked[ps.sessionID]
	p.mu.Unlock()
	if blocked && state.tool != "request_user_input_async" {
		blockers = append(blockers, "tui")
	}
	if ps.awaitingInput() {
		blockers = append(blockers, "menu")
	}
	ps.convMu.Lock()
	if ps.convWaitID != "" {
		blockers = append(blockers, "wait")
	}
	ps.convMu.Unlock()
	if ps.askOpen.Load() {
		blockers = append(blockers, "ask")
	}
	return blockers
}

// ── codex：协议作答（codex_proto_requests.go）─────────────────────────────────

// syncCodexQuestionLocked：codex 的同步提问卡能不能答，只看协议请求还在不在等，不读屏（持 convMu）。
func (s *ptySession) syncCodexQuestionLocked(card *askCard, item wire.ConvItem) {
	var phase string
	pending := false
	if cs := s.codexProto.Load(); cs != nil {
		pending = cs.codexQuestionPending(item.MenuID)
	}
	switch {
	case card.taken && !card.stopped:
		phase = wire.ConvPhaseDriving
	case len(item.Questions) == 0:
		phase = wire.ConvPhaseLoading
	case pending:
		phase = ""
		card.proven = true // 协议请求本身就是「codex 在等这道题」的证明，不必等阻塞上报
	case card.proven:
		phase = wire.ConvPhaseLeft // 请求已收起（终端里答了）：终态等记录
	default:
		phase = wire.ConvPhaseLoading // 请求还没到
	}
	if phase != item.Phase || item.TerminalOnly || item.Drive != nil && phase != wire.ConvPhaseDriving {
		var drive *wire.ConvDrive
		if phase == wire.ConvPhaseDriving {
			drive = item.Drive
		}
		s.convProj.SetQuestionView(item.MenuID, phase, drive, false)
		if updated, ok := s.convProj.OpenQuestionItem(); ok && updated.MenuID == item.MenuID {
			item = updated
		}
	}
	s.publishQuestionCardLocked(&item)
}

// answerCodexConvLocked 受理 codex 提问卡的一份作答（持 convMu 进入，返回前释放）：同步提问回包，
// 异步提问并进当前一轮。一个键都不按。
func (s *ptySession) answerCodexConvLocked(cmd wire.ConvAnswer, card *askCard, item wire.ConvItem) wire.ConvAnswerResult {
	fail := func(reason string) wire.ConvAnswerResult {
		s.convMu.Unlock()
		return askResult(cmd, wire.ConvAnswerFailed, reason, 0)
	}
	if cmd.Discuss {
		return fail(wire.ConvReasonUnsupported)
	}
	qs := item.Questions
	order := make([]int, len(qs))
	for i := range order {
		order[i] = i
	}
	if item.WaitQueued {
		qs, order = qs[:0:0], order[:0:0]
		for i, q := range item.Questions {
			if q.Answer == nil {
				qs, order = append(qs, q), append(order, i)
			}
		}
		if len(cmd.Answers) == 0 || len(cmd.Answers) > len(qs) {
			return fail(wire.ConvReasonAnswersInvalid)
		}
		qs, order = qs[:len(cmd.Answers)], order[:len(cmd.Answers)]
	} else if cs := s.codexProto.Load(); !card.proven || cs == nil || !cs.codexQuestionPending(item.MenuID) {
		return fail(wire.ConvReasonNativeGone)
	}
	if r := validateCodexAnswers(qs, cmd.Answers); r != "" {
		return fail(r)
	}
	attempt := &askAttempt{done: make(chan struct{})}
	if card.attempts == nil {
		card.attempts = map[string]*askAttempt{}
	}
	card.attempts[cmd.RequestID] = attempt
	card.taken, card.driving = true, true
	if item.WaitQueued {
		card.pendingCount = len(unansweredQuestions(item.Questions))
	}
	via := cmd.Via
	if via != wire.ConvViaAgent {
		via = wire.ConvViaCard
	}
	menuID := card.menuID
	s.convMu.Unlock()

	s.convProj.SetQuestionView(menuID, wire.ConvPhaseDriving, &wire.ConvDrive{RequestID: cmd.RequestID}, false)
	if item.WaitQueued {
		s.convProj.NoteQuestionInput(menuID, via)
	} else {
		s.convProj.NoteQuestionSubmitted(menuID, via, cmd.Answers)
	}
	reason := s.answerCodexQuestion(item, qs, order, cmd.Answers)
	res := askResult(cmd, wire.ConvAnswerApplied, "", 0)
	s.convMu.Lock()
	card.driving = false
	switch {
	case reason != "":
		// 一个字都没交给 codex：卡回到作答形态，可以再试（native_gone 时 relay 转成消息）。
		card.taken = false
		delete(card.attempts, cmd.RequestID)
		res = askResult(cmd, wire.ConvAnswerFailed, reason, 0)
		s.convProj.SetQuestionView(menuID, "", nil, false)
	case item.WaitQueued:
		// 等记录里出现这几题的回复再收下一份答案（syncQuestionLocked 按未答题数放开）。
	default:
		card.goneSince = time.Now().Add(-convWaitGrace)
		s.convProj.SetQuestionView(menuID, wire.ConvPhaseLeft, nil, false)
	}
	attempt.res = res
	close(attempt.done)
	s.convMu.Unlock()
	s.syncConvWaiting()
	return res
}

func unansweredQuestions(in []wire.ConvQuestion) []wire.ConvQuestion {
	out := make([]wire.ConvQuestion, 0, len(in))
	for _, q := range in {
		if q.Answer == nil {
			out = append(out, q)
		}
	}
	return out
}

// boundQuestionMetadata keeps normal questions within the relay's aggregate limit without losing the
// native waiting fact when a model asks unusually large batches.
func boundQuestionMetadata(v *wire.TermQuestions) {
	total := 0
	for i, q := range v.Questions {
		size := len(q.Text) + len(q.Header)
		for _, o := range q.Options {
			size += len(o.Label) + len(o.Description)
		}
		if total+size > 32768 {
			v.Questions = v.Questions[:i]
			v.Complete = false
			return
		}
		total += size
	}
}

type askFallback uint8

const (
	askFallbackNone askFallback = iota
	askFallbackLoading
	askFallbackProven
)
