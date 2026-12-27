package daemon

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/lib/termsnap"
	"github.com/lumenlanai/kite/wire"
)

// Unknown layouts fail closed. Claude's placeholder is wholly dim SGR, while
// typed text is not. Match the raw attribute boundary, never the visible words.
// Codex 的输入框占位提示会轮换（「Ask Codex to do anything」、各种示例提示……）。认的是属性边界——整段占位是一整段暗色（SGR 2），
// 用户敲的字不是——而不是某几句可见文字，这样新增 / 轮换的占位词不会被误当成用户草稿。
var codexMemberPlaceholder = regexp.MustCompile(`(?:\x1b\[1m)?›(?:\x1b\[m)?[ ]*\x1b\[2m[^\x1b\r\n]+\x1b\[(?:0)?m(?:\x1b\[0m)*[ \t\r]*$`)

// Claude 输入框里灰色的提示（示例、输入建议、排队提示……）按属性边界认，判据见 termsnap.ClaudeHintLine；
// 也不会被误当成本次正文的回显。
func claudeMemberPlaceholderLine(line string) bool {
	// 2.1.330 起空框里的假光标（反色）压在灰字首字上，放行这一格；真敲的字不暗，不受影响。
	return termsnap.ClaudeHintLine(line, true)
}

// stripMemberPlaceholder 把输入框里的占位提示（灰色的「Try …」「Ask Codex to do anything」）换成空输入，
// 免得把占位当成用户草稿。认不出的 vendor 原样返回。
func stripMemberPlaceholder(vendor string, raw []byte) []byte {
	carrier := carrierFor(vendor)
	if carrier != carrierClaudeTx && carrier != carrierCodexProto {
		return raw
	}
	parts := strings.Split(string(raw), "\n")
	for i, line := range parts {
		if carrier == carrierClaudeTx && claudeMemberPlaceholderLine(line) {
			at := strings.Index(line, "❯")
			parts[i] = line[:at] + "❯ "
		} else if carrier == carrierCodexProto && codexMemberPlaceholder.MatchString(line) {
			parts[i] = "› "
		}
	}
	return []byte(strings.Join(parts, "\n"))
}

// memberNoticeSource 是成员动静摘要的送达来源；对话页靠它认出「云鸢提醒」（convSenderOf）。
const memberNoticeSource = "member_notice"

// memberNoticeIDPrefix 是云端给成员提醒批次编号的开头。
const memberNoticeIDPrefix = "notice:"

// isMemberNotice：云端下发的成员提醒。编号只认批次，同编号换正文不算冲突。
func isMemberNotice(cmd wire.TermDeliver) bool {
	return cmd.Source == memberNoticeSource && strings.HasPrefix(cmd.DeliveryID, memberNoticeIDPrefix)
}

// noticeUntouched：这条提醒一个字都没往终端写过。调用方持 ps.deliveryMu。旧账本不记 Source。
func noticeUntouched(ps *ptySession, e *deliveryEntry) bool {
	return strings.HasPrefix(e.ID, memberNoticeIDPrefix) && (e.Source == "" || e.Source == memberNoticeSource) &&
		(e.Stage == "waiting" || e.Stage == interjectPendingStage) && e.Residue == "" && e.EchoForm == "" &&
		!ps.startupPaste.has(e.ID) && !ps.startupStopped[e.ID]
}

// dropUntouchedNotices 删掉一个字都没写过的旧提醒：收到换了批次的提醒（带轮次、还没有结果），或账本满了。
// 还没落定的事件由云端重送。账本存成功了才清内存里的记录。调用方持 ps.deliveryMu。
func (p *ProcSupervisor) dropUntouchedNotices(ps *ptySession, cmd wire.TermDeliver, ledger *deliveryLedger, save func() error) error {
	superseding := isMemberNotice(cmd) && cmd.Generation != "" && ledger.tombstone(cmd.DeliveryID) == nil
	if _, e := ledger.entry(cmd.DeliveryID); e != nil && e.Stage != "waiting" && e.Stage != interjectPendingStage {
		superseding = false
	}
	if !superseding && len(ledger.Entries) < deliveryLedgerMaxEntries {
		return nil
	}
	var dropped []string
	var kept []deliveryEntry
	for _, e := range ledger.Entries {
		if e.ID != cmd.DeliveryID && noticeUntouched(ps, &e) {
			dropped = append(dropped, e.ID)
		} else {
			kept = append(kept, e)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	before := ledger.Entries
	ledger.Entries = kept
	if err := save(); err != nil {
		ledger.Entries = before
		return err
	}
	ps.interjectInbox = slices.DeleteFunc(ps.interjectInbox, func(in wire.TermDeliver) bool { return slices.Contains(dropped, in.DeliveryID) })
	for _, id := range dropped {
		ps.pairForget(id)
		delete(ps.eraseRetries, id)
	}
	return nil
}

// rewordNotice 是 ACP 队列版：成员提醒换了正文照常受理，还没写出的换成新正文。调用方持 c.mu。
func (c *deliveryCore) rewordNotice(cmd wire.TermDeliver, hash string) bool {
	if !isMemberNotice(cmd) {
		return false
	}
	if it := c.find(cmd.DeliveryID); it != nil && it.stage == deliveryStageAccepted {
		it.cmd.Text, it.hash = cmd.Text, hash
		if _, e := c.led.entry(it.id); e != nil {
			e.Hash = hash
			_ = c.save()
		}
	}
	return true
}

// resumeTextSource 是行动续接说明的送达来源（relay 续接 / 换主持时按它送入）；对话页靠它认出「行动续接」。
const resumeTextSource = "resume"

// 成员动静摘要原文走与用户消息同一条送达事务：不再往终端里敲一句固定的提醒。
func (p *ProcSupervisor) injectMemberNotice(cmd wire.MemberNotice, admitted func()) string {
	td := wire.TermDeliver{SessionID: cmd.SessionID, DeliveryID: cmd.NoticeID,
		Text: sanitizeNoticeText(cmd.Text), Source: memberNoticeSource, Generation: cmd.Generation}
	if cmd.Join {
		// 收件对话这一轮还在跑：按插话写进去，进终端自己的排队（与网页「立即发送」同一条路）。
		td.Join, td.WhenBusy, td.NativeQueue = true, "interject", cmd.NativeQueue
	}
	res := p.deliverOnce(td, admitted)
	switch res.Outcome {
	case wire.DeliverWritten, wire.DeliverDelivered:
		return "injected"
	case wire.DeliverWaiting:
		switch res.Reason {
		case wire.WaitDraft:
			return "draft"
		case wire.WaitTerminal, wire.WaitStart:
			return "unknown_screen"
		}
		return "busy"
	case wire.DeliverReady:
		return "busy"
	case wire.DeliverNotConfirmed:
		return "unconfirmed"
	}
	if res.Reason == "ended" {
		return "ended"
	}
	if res.Reason == "not_confirmed" {
		return "unconfirmed"
	}
	return "failed"
}
func (l *RelayLink) deliverMemberNotice(cmd wire.MemberNotice) {
	status := l.sup.injectMemberNotice(cmd, func() { l.noteTurnStarted(wire.TurnStarted{SessionID: cmd.SessionID, Generation: cmd.Generation}) })
	l.emitMemberNoticeReceipt(cmd, status, cmd.Generation)
}

func (l *RelayLink) emitMemberNoticeReceipt(cmd wire.MemberNotice, status, generation string) {
	f, err := wire.NewFrame(wire.TypeMemberNoticeReceipt, wire.MemberNoticeReceipt{SessionID: cmd.SessionID, NoticeID: cmd.NoticeID, Status: status, Generation: generation})
	if err == nil {
		l.emit(f)
	}
}

// Quiet is a factual observation, not a stalled decision. The relay applies task
// policy. Repeating the same since value allows a longer configured threshold.
func (p *ProcSupervisor) observeMemberQuiet(sessionID string, sess termSession) {
	ps, ok := sess.(*ptySession)
	if !ok {
		return
	}
	p.mu.Lock()
	latch := p.tuiOutcomeLatchLocked(sessionID)
	p.mu.Unlock()
	latch.mu.Lock()
	defer latch.mu.Unlock()
	p.mu.Lock()
	token := p.tuiOutcomeTokenLocked(sessionID, latch)
	_, blocked := p.tuiBlocked[sessionID]
	same := p.sessions[sessionID] == sess
	p.mu.Unlock()
	if !same {
		return
	}
	since := ps.memberOutputNano.Load()
	input := ps.lastInputNano.Load()
	if input > since {
		since = input
	}
	spec := ps.tty.programStatus
	hasStatusCompletion := len(spec.states) != 0 &&
		(ps.tty.hooks.events.stop != "" || ps.programStatus.covers(spec, "idle", ""))
	quiet := !hasStatusCompletion && ps.memberWorking.Load() && input > 0 && since > 0 && time.Since(time.Unix(0, since)) >= 2*time.Minute && !blocked && latch.claims[token] != tuiOutcomeCompleted && !ps.awaitingInput()
	if !quiet && !ps.memberQuiet {
		return
	}
	if quiet && time.Since(ps.memberQuietSent) < 5*time.Second {
		return
	}
	ps.memberQuiet = quiet
	ps.memberQuietSent = time.Now()
	f, err := wire.NewFrame(wire.TypeSessionQuiet, wire.SessionQuiet{SessionID: sessionID, Since: time.Unix(0, since).UTC().Format(time.RFC3339Nano), Quiet: quiet})
	if err == nil {
		p.emit(f)
	}
}

// sanitizeNoticeText 去掉摘要里送达事务不接受的控制字符（换行和制表符保留），其余原文不动。
func sanitizeNoticeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, s)
}
