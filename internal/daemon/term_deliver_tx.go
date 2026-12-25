package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// 送达事务：锁 → 暂存草稿 → 整条发送 → 屏幕确认已提交 → 放回草稿 → 重放按键 → 解锁；
// 记录配对在解锁后异步完成（pair.go 里的 awaitDeliveryPair）。
//
// 各步时限在这里换成变量，测试里缩短；常量本身和「锁 < 配对 < 网页等回执」的配对断言在 wire 里。
var (
	termLockStepTimeout = wire.TermLockStepTimeout
	termLockMax         = wire.TermLockMax
	termLockPoll        = 10 * time.Millisecond
	// termEnterRetryGap 是 I-C3-4 两次回车之间的间隔；测试里缩短。
	termEnterRetryGap = 500 * time.Millisecond
)

// The submit observation window is independent of the echo budget and must
// expire before the native-record pairing window.
const submitObservationWindow = 2 * time.Second

const _ = uint(wire.DeliverPairTimeout - submitObservationWindow - 1)

// 各家用到的按键。Claude 的 ctrl+s 是原生 chat:stash（暂存文字、光标与已粘贴内容，单槽，是个开关）；
// ctrl+c / ↑ / ← 由切模型的草稿暂存与放回使用（switch_spec.go）。
const (
	keyCtrlS = "\x13"
	keyCtrlC = "\x03"
	keyUp    = "\x1b[A"
	keyLeft  = "\x1b[D"
)

// 锁日志阶段（I26）：收尾按阶段决定放回的做法。
const (
	lockPhaseLocked  = "locked"  // 已上锁、尚未动输入框
	lockPhaseStashed = "stashed" // 已把草稿暂存（Claude ctrl+s），还没发
	lockPhaseSent    = "sent"    // 回车已按下
)

var (
	imagePlaceholderRe = regexp.MustCompile(`\[Image#\d+\]`)
	pastedPlaceholder  = regexp.MustCompile(`^\[Pastedtext#\d+(\+\d+lines)?\]$`)
	imagePlaceholderAt = regexp.MustCompile(`\[Image #\d+\]`)
)

// deliveryLockLog 是写进送达账本的锁日志：任一步失败或 daemon 重启后，据此把草稿放回、按键重放、解锁。
type deliveryLockLog struct {
	DeliveryID  string `json:"deliveryId"`
	Instance    string `json:"instance"` // 锁属于哪个 PTY 实例
	Phase       string `json:"phase"`
	Box         string `json:"box"`         // 锁前输入框文字（去空白）
	CursorAfter int    `json:"cursorAfter"` // 锁前光标后面还有几个字符
	Pressed     bool   `json:"pressed"`     // 是否按过暂存 / 清空键
	UserStash   bool   `json:"userStash"`   // 锁前用户自己已有一份 Claude 暂存
	Keys        []byte `json:"keys,omitempty"`
}

// inputSnap 是某一刻输入框的样子。
type inputSnap struct {
	box         string
	recognized  bool
	cursorAfter int
	mark        viewerMark // 读框之前的按键计数
}

func (p *ProcSupervisor) probeInput(ps *ptySession, vendor string) inputSnap {
	mark := ps.viewerMark()
	box, ok := ps.deliveryInputBox(vendor)
	s := inputSnap{box: box, recognized: ok, mark: mark}
	if ok && box != "" {
		s.cursorAfter = ps.inputCursorAfter(vendor)
	}
	return s
}

// deliveryWait 判断此刻能不能写：停在面板上 → waiting_answer；TUI 还在启动 → waiting_start；输入框认不出 → waiting_terminal；
// 输入框里有字、此刻又不能先把它收起来 → waiting_draft：Claude 用户的暂存槽被占着（原生暂存会顶掉用户那份），
// 或这一家没有核实过的暂存键（draftStashKey 为空，一个键都不按，等输入框清空）。
// 输入框能认出、但智能体还在启动（startupMarkers）同样是 waiting_terminal。
// 返回空串表示可以写。三种都只是等待，不是失败，一个字节都不写（I22、I35）。
func (p *ProcSupervisor) deliveryWait(ps *ptySession, vendor string) (reason string, snap inputSnap) {
	if p.deliveryBlocked(ps) {
		return wire.WaitAnswer, snap
	}
	// 光标查询门不在这里：guard 复核和换模型会持锁调用本函数，这里只判不等。
	// 门见 deliverOnce 与 runDeliveryTx（KZ3d v3.2）。
	snap = p.probeInput(ps, vendor)
	if row, _ := rowFor(vendor); row.carrierSelect != nil {
		// 「可以发」只认插件桥（KZ2 I3）：桥连上 + 屏上认得出输入框 + 没有草稿。
		ready, _ := openCodeInputState(ps)
		if !ready {
			return wire.WaitTerminal, snap
		}
		if snap.recognized && snap.box != "" {
			return wire.WaitDraft, snap
		}
	}
	if ps.startingUpNow(vendor) {
		return wire.WaitStart, snap // TUI 自己还在「启动中」，同样是还没起好
	}
	if !snap.recognized {
		return wire.WaitTerminal, snap
	}
	if carrierFor(vendor) == carrierClaudeTx && snap.box != "" && ps.claudeUserStash.Load() {
		return wire.WaitDraft, snap
	}
	if snap.box != "" && draftStashUnverified(vendor) {
		return wire.WaitDraft, snap // 这一家没有核实过的暂存键：输入框里的字不碰，等它清空
	}
	if ps.owedDraft.Load() != nil {
		return wire.WaitDraft, snap // 换模型那次没能确认，用户的草稿还欠着没放回：先让它放回，别又被一次暂存盖掉
	}
	return "", snap
}

// draftStashUnverified：这一家输入框有字时只能等——没有核实过的暂存键。插件桥（carrierSelect）另有判定，不在此列。
func draftStashUnverified(vendor string) bool {
	row, _ := rowFor(vendor)
	return row.carrierSelect == nil && ttySpecFor(vendor).draftStashKey == ""
}

func (p *ProcSupervisor) deliveryBlocked(ps *ptySession) bool {
	return len(inputBlockers(ps)) > 0
}

// txWrite 写一段字节进 PTY。每次写各自进 withTUIInputEpoch，互斥不跨过等回显（见 term_submit.go 的前提）。
func (p *ProcSupervisor) txWrite(ps *ptySession, key string) error {
	return p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		ps.noteInput()
		n, err := ps.backend().Write([]byte(key))
		if err == nil && n == len(key) && (key == "\r" || key == "\n") {
			ps.enterWritten.Store(true)
			p.armOpencodeEffortReadbackDeadline(ps.sessionID, ps)
		}
		return err
	})
}

func (p *ProcSupervisor) txPaste(ps *ptySession, text string) (n int, ran bool, err error) {
	err = p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		ran = true
		var writeErr error
		n, writeErr = ps.writeSubmitBody(text)
		return writeErr
	})
	return
}

// waitBox 在 step 时限（且不超过整把锁的上限）内每 termLockPoll 读一次输入框，等 pred 成立。
func (p *ProcSupervisor) waitBox(ps *ptySession, vendor string, hardEnd time.Time, pred func(box string, ok bool) bool) (string, bool) {
	end := time.Now().Add(termLockStepTimeout)
	if hardEnd.Before(end) {
		end = hardEnd
	}
	return p.pollBox(ps, vendor, end, pred)
}

// pollBox 每 termLockPoll 读一次输入框，直到 pred 成立或到 end。
func (p *ProcSupervisor) pollBox(ps *ptySession, vendor string, end time.Time, pred func(box string, ok bool) bool) (string, bool) {
	for {
		box, ok := ps.deliveryInputBox(vendor)
		if pred(box, ok) {
			return box, true
		}
		if !time.Now().Before(end) {
			return box, false
		}
		termSubmitSleep(termLockPoll)
	}
}

// waitEcho 等粘贴的正文在输入框里回显出来。单步时限到了而输入框此刻认不出（智能体正在流式输出、
// 整屏频繁重绘）时，不判对不上，接着等到整把锁的上限；认出了输入框、里面却不是我们那段，才是对不上（C21 R5）。
func (p *ProcSupervisor) waitEcho(ps *ptySession, vendor string, hardEnd time.Time, want string, original ...string) (string, bool) {
	clippedSeen := ""
	match := func(b string, ok bool) bool {
		if carrierFor(vendor) == carrierClaudeTx {
			if ok && echoMatches(b, want, original...) {
				return true
			}
			// 长正文只露出尾段：按已核对的可见形态认，框顶被挤出屏幕时常规读法认不出框。
			raw, _, _, rows := ps.Snapshot()
			if visible, matched := claudeClippedEcho(raw, int(rows), want); matched && (!ok || visible == b) {
				clippedSeen = visible
				return true
			}
			return false
		}
		if !ok {
			return false
		}
		return echoMatches(b, want, original...)
	}
	if box, ok := p.waitBox(ps, vendor, hardEnd, match); ok {
		if clippedSeen != "" {
			return clippedSeen, true
		}
		return box, true
	}
	// 单步时限到了：认不出输入框（正在重绘），或输入框里只是我们那段的前半截（回显还在画），都接着等到整把锁的上限；
	// 认出了输入框、里面却是别的内容，才是对不上。
	_, _ = p.pollBox(ps, vendor, hardEnd, func(b string, ok bool) bool {
		return carrierFor(vendor) == carrierClaudeTx && match(b, ok) || ok && !echoInProgress(b, want)
	})
	box, recognized := ps.deliveryInputBox(vendor)
	if clippedSeen = ""; match(box, recognized) {
		if clippedSeen != "" {
			return clippedSeen, true
		}
		return box, true
	}
	return box, false
}

// echoInProgress：输入框里还没画出我们那段话，或只画出前半截（回显还在画）。
func echoInProgress(box, want string) bool {
	rest := imagePlaceholderRe.ReplaceAllString(box, "")
	if rest == "" {
		return want != "" // 一个字还没画出来
	}
	return rest != want && strings.HasPrefix(want, rest)
}

// eraseText 用退格删掉输入框里刚贴进去的一段文字（图片没被认成图片时，路径当文字留在了框里）。
func (p *ProcSupervisor) eraseText(ps *ptySession, vendor string, hardEnd time.Time, text string) bool {
	if p.txWrite(ps, eraseInputBytes(vendor, utf8.RuneCountInString(text))) != nil {
		return false
	}
	gone := squeezeSpaces(text)
	_, ok := p.waitBox(ps, vendor, hardEnd, func(b string, ok bool) bool { return ok && !strings.Contains(b, gone) })
	return ok
}

// eraseAll 用退格把刚贴进空输入框的正文删净，并核对输入框确实空了。
func (p *ProcSupervisor) eraseAll(ps *ptySession, vendor string, text string) bool {
	return p.eraseRunes(ps, vendor, utf8.RuneCountInString(text))
}

// eraseRunes 按 n 个字退格，并核对输入框确实空了。只用在框里全是我们写的字的时候。
func (p *ProcSupervisor) eraseRunes(ps *ptySession, vendor string, n int) bool {
	if p.txWrite(ps, eraseInputBytes(vendor, n)) != nil {
		return false
	}
	// 整把锁的预算多半已在等回显时用完，核对空框另起一个单步时限。
	_, ok := p.pollBox(ps, vendor, time.Now().Add(termLockStepTimeout), func(b string, ok bool) bool { return ok && b == "" })
	return ok
}

// openCodeStaleRunes 是删掉一条 OpenCode 残留要按的退格数：按原文算（含空格、换行、附件路径行），多出来的落在
// 空框上。框读出来不带空白，按读到的字数删会剩尾巴；早先没留原文的条目只能按记下的样子和读到的字数。
func openCodeStaleRunes(vendor string, e *deliveryEntry, box string) int {
	spec := attachmentSpecFor(vendor)
	_, files := spec.split(e.Attachments)
	return max(utf8.RuneCountInString(box), utf8.RuneCountInString(e.EchoForm), utf8.RuneCountInString(e.Residue),
		utf8.RuneCountInString(spec.body(e.Text, files)))
}

// eraseOpenCodeStale 按一次 n 个退格清 OpenCode 框里认出来的残留，核对框空了才算清掉。box 是据以认出残留的那次读数，
// seen 是读它之前的按键计数：按键前在同一道输入关口里重读，框变了或用户又按过键就一个键都不按。
// 没删净、剩下的仍是开头那段时记到 e 上，下次按它认。
func (p *ProcSupervisor) eraseOpenCodeStale(ps *ptySession, vendor string, e *deliveryEntry, box string, seen viewerMark, n int, hardEnd time.Time, mut func(func())) bool {
	sent := false
	if err := p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		if current, ok := ps.deliveryInputBox(vendor); !ok || current != box || ps.viewerMark() != seen {
			return nil
		}
		ps.noteInput()
		keys := eraseInputBytes(vendor, n)
		written, err := ps.backend().Write([]byte(keys))
		sent = err == nil && written == len(keys)
		return err
	}); err != nil || !sent {
		return false
	}
	rest, empty := p.waitBox(ps, vendor, hardEnd, func(b string, ok bool) bool { return ok && b == "" })
	if !empty && rest != box && strings.HasPrefix(box, rest) && utf8.RuneCountInString(rest) >= 12 {
		mut(func() { e.Residue = rest })
	}
	return empty
}

// dropClearedResidue 了结一条清掉了的 OpenCode 残留：不再认第二次，不再等记录里出现它（否则同文的重发会配给它）。
func (p *ProcSupervisor) dropClearedResidue(ps *ptySession, ledger *deliveryLedger, at int, current string, mut func(func())) {
	mut(func() {
		e := &ledger.Entries[at]
		if e.ID != current {
			markStaleDelivery(ledger, at, p.deliveryTime())
			ps.pairForget(e.ID)
		}
		e.Text, e.Attachments, e.EchoForm, e.Residue = "", nil, "", ""
	})
}

// holdsMessage：输入框里还留着我们那条消息（可能掺了别人的字）。只有图片的消息以 [Image#k] 占位为准。
func holdsMessage(box, want string) bool {
	rest := imagePlaceholderRe.ReplaceAllString(box, "")
	if want == "" {
		return rest != box
	}
	return strings.Contains(rest, want) || pastedPlaceholder.MatchString(rest)
}

// echoMatches：粘贴的正文在输入框里回显出来了。Claude 对较长的粘贴会折成「[Pasted text #1 +5 lines]」占位，也算。
func echoMatches(box, want string, original ...string) bool {
	rest := imagePlaceholderRe.ReplaceAllString(box, "")
	return rest == want || pastedPlaceholder.MatchString(rest)
}

type txOutcome struct {
	outcome       string
	via           string
	reason        string
	asFile        []string
	erased        bool
	notSubmitted  bool
	attempt       int
	pasteBytes    int
	epochRan      bool
	sinceResizeMs int64
}

func (ps *ptySession) erasedRetryOutcome(id string) txOutcome {
	n := ps.noteEraseRetry(id)
	if n >= maxEraseRetries {
		return txOutcome{outcome: wire.DeliverFailed, reason: "busy_exhausted", erased: true, attempt: n}
	}
	return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitBusy, erased: true, attempt: n}
}

// runDeliveryTx 做完一次送达事务并返回结果。调用方已持 ps.deliveryMu，并且已确认 deliveryWait 为空。
// admitted 在第一次往输入框写正文之前调用（把本次轮次标记绑定到这条消息）。
func (p *ProcSupervisor) runDeliveryTx(ps *ptySession, vendor string, cmd wire.TermDeliver, snap inputSnap, e *deliveryEntry, ledger *deliveryLedger, save func() error, admitted []func()) (out txOutcome) {
	v := wire.VendorOf(vendor)
	row, _ := rowFor(v)
	claudeTx := row.carrierFor(agentFeatures{}) == carrierClaudeTx
	openCodeCarrier := row.carrierSelect != nil
	if cmd.Kind == wire.DeliverKindShell {
		// 用户命令写进去后输入框切成命令模式（提示符 !）：事务期间读回显要认它。放在最前，最后才清（晚于收尾的 defer）。
		ps.shellEcho.Store(true)
		defer ps.shellEcho.Store(false)
	}
	claudeBusyBefore, openCodeBusyBefore := false, false
	if (claudeTx || openCodeCarrier) && ps.convProj != nil {
		_, state := ps.convProj.CurrentTurn()
		claudeBusyBefore = claudeTx && state == wire.ConvTurnRunning
		openCodeBusyBefore = openCodeCarrier && state == wire.ConvTurnRunning
	}
	spec := attachmentSpecFor(v)
	images, files := spec.split(cmd.Attachments)
	if !ps.inputLock.acquire() {
		if cmd.Guard != nil && cmd.Guard.NoWait {
			return txOutcome{outcome: wire.DeliverFailed, reason: wire.WaitTerminal}
		}
		return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitTerminal}
	}

	start := time.Now()
	var pasteBytes int
	var epochRan bool
	hardEnd := start.Add(termLockMax)
	ps.outputHold.Store(true)

	lg := &deliveryLockLog{DeliveryID: cmd.DeliveryID, Instance: ps.instanceID(), Phase: lockPhaseLocked, Box: snap.box, CursorAfter: snap.cursorAfter, UserStash: claudeTx && ps.claudeUserStash.Load()}
	var logMu sync.Mutex // 缓冲按键的落盘来自网页输入协程，与事务协程各写各的，写账本要串行
	writeLog := func(keys []byte) {
		logMu.Lock()
		defer logMu.Unlock()
		lg.Keys = keys
		ledger.Lock = lg
		_ = save()
	}
	// 在 logMu 内更新阶段和按键缓冲。包括每次追加按键在内的变动都立刻落盘。
	mut := func(f func()) {
		logMu.Lock()
		defer logMu.Unlock()
		f() // Keys 只由 writeLog 写（锁序：inputLock.mu → logMu，这里不碰 inputLock）
		ledger.Lock = lg
		_ = save()
	}
	mut(func() {})
	ps.inputLock.setPersist(writeLog)
	defer func() {
		out.pasteBytes, out.epochRan, out.sinceResizeMs = pasteBytes, epochRan, -1
		if at := ps.resizedAt.Load(); at > 0 {
			out.sinceResizeMs = time.Since(time.Unix(0, at)).Milliseconds()
		}
		// 无论成败都收尾：放回、重放、解锁；收尾的结果并进本次回执（I25）。
		mismatch := p.finishDeliveryLock(ps, vendor, lg, ledger)
		ps.inputLock.setPersist(nil)
		logMu.Lock()
		ledger.Lock = nil
		_ = save()
		logMu.Unlock()
		if mismatch && out.outcome == wire.DeliverWritten && out.reason == "" {
			out.reason = "restore_mismatch"
		}
		if cmd.Guard != nil && cmd.Guard.NoWait && out.outcome == wire.DeliverWaiting {
			out.outcome = wire.DeliverFailed
		}
		if out.outcome != wire.DeliverWaiting && out.outcome != wire.DeliverReady {
			delete(ps.eraseRetries, cmd.DeliveryID)
		}
	}()

	if cmd.Guard != nil {
		reason := p.guardDeliveryInput(ps, vendor, cmd.Guard, nil)
		if reason != "" {
			return txOutcome{outcome: wire.DeliverFailed, reason: reason}
		}
		snap = p.probeInput(ps, vendor)
	}
	// Check again at the first PTY write, atomically with all other input paths.
	firstPaste := true
	paste := func(body string) error {
		if cmd.Guard != nil && firstPaste {
			firstPaste = false
			reason := p.guardDeliveryInput(ps, vendor, cmd.Guard, func() error {
				epochRan = true
				n, err := ps.writeSubmitBody(body)
				pasteBytes += n
				return err
			})
			if reason != "" {
				return fmt.Errorf("%s", reason)
			}
			return nil
		}
		n, ran, err := p.txPaste(ps, body)
		pasteBytes += n
		epochRan = epochRan || ran
		return err
	}
	// C5 第 1 条：Claude 上，云鸢写进去却没确认提交的正文不留在对方输入框。emptyBefore 是写之前核对过
	// 输入框是空的（本来就空，或用户草稿已暂存且核对空了）——此后框里的字都是我们写的：观看者的按键在锁里缓冲，不进框。
	// 回车之后框里只认与已核对回显逐字相同的样子；换了样（多半是用户的暂存被弹回）就不是能证明的我们的字，原样留下。
	var written, entered, tabWritten, emptyBefore bool
	var body, wantEcho, verifiedEcho string
	pasted := 0
	// OpenCode 上没送成、也没核实擦净的正文可能晚些才进框：记下原样，之后框里逐字只有它时认得出是云鸢写的。
	// 短到分不清是谁写的不记，按用户的字处理。
	keepResidue := func() {
		if openCodeCarrier && !entered && pasted == 0 && len(images) == 0 && utf8.RuneCountInString(wantEcho) >= 12 {
			mut(func() { e.Residue = wantEcho })
		}
	}
	fail := func(reason string) txOutcome {
		out := txOutcome{outcome: wire.DeliverNotConfirmed, reason: reason, notSubmitted: !entered && !tabWritten}
		keepResidue()
		if !claudeTx || !written || !emptyBefore {
			return out
		}
		view, readable := ps.deliveryEchoBox(vendor)
		// 残留只记能对上我们那段的样子（原文、核对过的回显、原文的一段、粘贴占位）；读到的别的样子一律按原文形态记，
		// 之后输入框与它完全相同才认作残留。
		residue := wantEcho
		if view != "" && (view == verifiedEcho || strings.Contains(wantEcho, view) || pastedPlaceholder.MatchString(view)) {
			residue = view
		}
		if !readable {
			if wantEcho != "" {
				mut(func() { e.Residue = residue })
			}
			return out
		}
		if view == "" {
			return out
		}
		if entered && view != wantEcho && (verifiedEcho == "" || view != verifiedEcho) {
			return out
		}
		if entered && lg.Pressed && view == lg.Box {
			// 用户草稿恰好与本次正文相同，无法区分已弹回的草稿，保留它。
			return out
		}
		if entered && (lg.Pressed || lg.UserStash) {
			// 先等一轮不改正文的光标响应，再核对先前 Enter 是否弹回了草稿。
			// 若延迟 Enter 此时弹回了用户草稿，或 CLI 仍无响应，不能发退格。
			for _, probe := range []struct {
				key   string
				after int
			}{{keyLeft, 1}, {keyRight, 0}} {
				if p.txWrite(ps, probe.key) != nil {
					mut(func() { e.Residue = residue })
					return out
				}
				_, ack := p.pollBox(ps, vendor, time.Now().Add(termLockStepTimeout), func(_ string, _ bool) bool {
					current, ok := ps.deliveryEchoBox(vendor)
					return ok && (current != view || ps.inputCursorAfter(vendor) == probe.after)
				})
				current, ok := ps.deliveryEchoBox(vendor)
				if !ack || !ok || current != view {
					mut(func() { e.Residue = residue })
					return out
				}
			}
		}
		if p.eraseRunes(ps, vendor, utf8.RuneCountInString(body)+pasted) {
			if entered {
				// 回车已按：可能晚到被收下，待配对保留，如实不报「已擦掉未提交」；放回草稿按「没发出」处理。
				mut(func() { lg.Phase = lockPhaseStashed })
				return out
			}
			ps.pairForget(cmd.DeliveryID)
			out.erased = true
			return out
		}
		mut(func() { e.Residue = residue })
		return out
	}
	retryLater := txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitTerminal}

	if ps.startupPaste != nil {
		if out, done := p.settleStartupPaste(ps, vendor, cmd.DeliveryID, snap.box); done {
			return out
		}
		snap = p.probeInput(ps, vendor)
		mut(func() { lg.Box, lg.CursorAfter = snap.box, snap.cursorAfter })
	}

	// I-C3-3 残留识别：上锁时输入框里如果只是本会话账本里某条云鸢送达的正文（旧消息复活），
	// 擦掉它，不提交、也不当用户草稿；那条旧送达若还没结算就记 failed/submit_not_taken。
	if snap.recognized && snap.box != "" {
		if at, stale := staleLedgerBox(ledger, snap.box, cmd.DeliveryID); stale {
			if openCodeCarrier {
				// 清完这一轮就到此为止：新正文等下一轮写，有完整的回显时间。
				old := &ledger.Entries[at]
				if p.eraseOpenCodeStale(ps, vendor, old, snap.box, snap.mark, openCodeStaleRunes(vendor, old, snap.box), hardEnd, mut) {
					p.dropClearedResidue(ps, ledger, at, cmd.DeliveryID, mut)
				}
				return retryLater
			}
			if !p.eraseRunes(ps, vendor, staleEraseRunes(&ledger.Entries[at], snap.box)) {
				return retryLater // 已认出的云鸢残留删不净，也不能进入用户草稿的暂存与恢复路径。
			}
			if ledger.Entries[at].ID != cmd.DeliveryID {
				markStaleDelivery(ledger, at, p.deliveryTime())
			}
			_ = save()
			snap = p.probeInput(ps, vendor)
			mut(func() { lg.Box, lg.CursorAfter = snap.box, snap.cursorAfter })
		}
	}
	emptyBefore = snap.recognized && snap.box == ""
	// 3 暂存：非空才按，只按本家登记过的暂存键。
	if snap.recognized && snap.box != "" {
		key := ttySpecFor(v).draftStashKey
		if key == "" {
			return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitDraft}
		}
		mut(func() { lg.Pressed, lg.Phase = true, lockPhaseStashed })
		if p.txWrite(ps, key) != nil {
			return retryLater
		}
		if _, ok := p.waitBox(ps, vendor, hardEnd, func(b string, ok bool) bool { return ok && b == "" }); !ok {
			return retryLater
		}
		if claudeTx {
			ps.claudeUserStash.Store(true) // 暂存槽现在是我们占着的；收尾时 Claude 提交会自己弹出
		}
		emptyBefore = true
	}

	if ps.inputLock.overflowed() {
		// 观看者按键超过缓冲上限：还没往输入框写任何东西，收尾后这条稍后重来，用户的字一个不丢。
		return retryLater
	}
	for _, n := range admitted {
		if n != nil {
			n()
		}
	}

	// 4 发送：图片逐张单独粘贴绝对路径，等 [Image #k] 出现再贴下一张；然后整段正文（含文件路径行）括号粘贴。
	// 待配对在贴入之前登记：之后不论这条走到「已提交」还是「回显对不上」，记录里出现的这条都能认下来——
	// 回显对不上不等于没进去，对方正忙时它照样可能进了自己的排队（C21 R5）。
	typed := ps.viewerMark()
	ps.pairExpect(cmd, spec, len(images), nil)
	var asFile []string
	written = true
	for _, img := range images {
		if err := paste(img.Path); err != nil {
			ps.pairForget(cmd.DeliveryID) // 一个字都没贴进去
			if cmd.Guard != nil {
				return txOutcome{outcome: wire.DeliverFailed, reason: err.Error()}
			}
			return fail("paste_failed")
		}
		want := pasted + 1
		match := func(b string, ok bool) bool { return ok && len(imagePlaceholderRe.FindAllString(b, -1)) >= want }
		_, ok := p.waitBox(ps, vendor, hardEnd, match)
		if !ok {
			box, readable := ps.deliveryInputBox(vendor)
			if !readable || !strings.Contains(box, squeezeSpaces(img.Path)) {
				// Neither placeholder nor literal path is visible: it may arrive late.
				// Record only expected image slots and leave every input key untouched.
				mut(func() {
					e.Residue = ""
					for k := 1; k <= want; k++ {
						e.Residue += fmt.Sprintf("[Image#%d]", k)
					}
				})
				return txOutcome{outcome: wire.DeliverNotConfirmed, reason: "image_not_confirmed", notSubmitted: true}
			}
			// The CLI left the literal path in the composer: erase that verified path
			// and report the attachment as a file, as before (I30).
			if !p.eraseText(ps, vendor, hardEnd, img.Path) {
				return fail("echo_mismatch")
			}
			asFile = append(asFile, img.Path)
			files = append(files, img)
			continue
		}
		pasted++
	}
	if pasted != len(images) {
		ps.pairForget(cmd.DeliveryID) // 实际作为图片贴出去的张数变了：按实际重新登记
		ps.pairExpect(cmd, spec, pasted, asFile)
	}
	body = spec.body(cmd.Text, files)
	if strings.TrimSpace(body) != "" {
		if err := paste(body); err != nil {
			if pasted == 0 {
				ps.pairForget(cmd.DeliveryID)
			}
			if cmd.Guard != nil {
				return txOutcome{outcome: wire.DeliverFailed, reason: err.Error()}
			}
			return fail("paste_failed")
		}
	}
	wantEcho = squeezeSpaces(body)
	// 粘贴一写出就先记下期望回显（KZ3d 设计 I-R2）：回显没出现、正文晚到进框时，残留识别 staleLedgerBox
	// 也能认出这是本会话自己的旧送达，擦掉而不是按 Ctrl+C 暂存。核对通过后下面再覆盖成实际看到的形态。
	mut(func() { e.EchoForm = wantEcho })
	echoBox, echoOK := p.waitEcho(ps, vendor, hardEnd, wantEcho, body)
	fresh := claudeTx && cmd.Kind == "" && cmd.Guard == nil && !claudeBusyBefore && !lg.Pressed && len(images) == 0
	if out, done := p.startupEcho(ps, vendor, cmd.DeliveryID, body, wantEcho, echoBox, echoOK, fresh, typed); done {
		return out
	}
	if !echoOK {
		box := echoBox
		if cmd.Guard != nil && cmd.Guard.NoWait {
			erased := pasted == 0 && len(images) == 0 && onlyOurs(box, wantEcho) && p.eraseAll(ps, vendor, body)
			if erased {
				ps.pairForget(cmd.DeliveryID)
			} else {
				keepResidue()
			}
			return txOutcome{outcome: wire.DeliverFailed, reason: wire.WaitBusy, erased: erased}
		}
		if current, ok := ps.deliveryInputBox(vendor); ok && current == "" && pasted == 0 && len(images) == 0 {
			ps.pairForget(cmd.DeliveryID)
			out := submitNotTakenOutcome(0)
			// 这里没做过任何擦除，空框可能只是还没画出来。
			out.erased = !openCodeCarrier
			return out
		}
		if claudeTx {
			return fail("echo_mismatch")
		}
		// 回显对不上，不提交半截或别人的字。输入框里只有我们这段话的（没有图片、没有别人的字）：退格删净、核对输入框
		// 已空，这条什么都没写进去，稍后重来，不报「没确认」。删不净或混了别的字：把现状交回给用户，
		// 待配对保留——之后谁按了回车，记录里出现这条就如实认下。
		if pasted == 0 && len(images) == 0 && onlyOurs(box, wantEcho) && p.eraseAll(ps, vendor, body) {
			ps.pairForget(cmd.DeliveryID)
			// 重来有上限：回显一直只出前半截（长文被显示截断）时，再来多少次都一样，不能占着锁反复贴了删。
			// 次数用完回终态——什么都没写进去，网页可以换新编号重发。
			return ps.erasedRetryOutcome(cmd.DeliveryID)
		}
		// 早先没送成的那段赶在这次写入前才进框：框里两段都是云鸢的，一起清掉稍后重来。
		if earlier, ok := strings.CutSuffix(box, wantEcho); ok && openCodeCarrier && pasted == 0 && len(images) == 0 {
			if at, stale := staleLedgerBox(ledger, earlier, cmd.DeliveryID); stale {
				old := &ledger.Entries[at]
				n := openCodeStaleRunes(vendor, old, earlier) + utf8.RuneCountInString(body)
				if p.eraseOpenCodeStale(ps, vendor, old, box, snap.mark, n, hardEnd, mut) {
					p.dropClearedResidue(ps, ledger, at, cmd.DeliveryID, mut)
					ps.pairForget(cmd.DeliveryID)
					return ps.erasedRetryOutcome(cmd.DeliveryID)
				}
			}
		}
		return fail("echo_mismatch")
	}

	mut(func() { e.EchoForm = squeezeSpaces(echoBox) })
	// A long input can scroll its beginning out of view. waitEcho has already
	// verified this exact visible form against the original message. Retries may
	// use that form, but must never accept a different partial echo.
	verifiedEcho = squeezeSpaces(echoBox)
	stillOurEcho := func(box string) bool {
		current := squeezeSpaces(box)
		if current == "" {
			return false // 我们写进去的至少有一个字或一个图片占位；空框只说明已被收下或被清掉
		}
		return current == wantEcho || verifiedEcho != "" && current == verifiedEcho
	}

	// Submit at most three times, checking that the input still belongs to this delivery before each retry.
	mut(func() { lg.Phase = lockPhaseSent })
	entered = true
	_, enqueuedBefore := openCodeInputState(ps)
	if p.txWrite(ps, "\r") != nil {
		return fail("not_submitted")
	}
	submitted := func(b string, ok bool) bool {
		if ps.startingUpNow(vendor) {
			return false
		}
		if openCodeCarrier {
			// 已提交 = 根会话又收下了一条（session.inbox.enqueued），忙时插话也一样准。
			_, enqueued := openCodeInputState(ps)
			return enqueued > enqueuedBefore
		}
		if claudeTx {
			// Enter can immediately restore the user's stashed paste. Its own
			// placeholder is a different echo and must never receive a retry Enter.
			return ok && !stillOurEcho(b)
		}
		return ok && !holdsMessage(b, wantEcho)
	}
	// I-C3-4: at most three Enters; re-read the exact echo before each retry.
	enters := 1
	for {
		box, ok := p.pollBox(ps, vendor, time.Now().Add(submitObservationWindow), submitted)
		if ok {
			break
		}
		if claudeTx {
			box, _ = ps.deliveryEchoBox(vendor) // 长正文框顶被挤出屏幕时，按露出来的尾段和已核对回显比
		}
		if len(images) == 0 && pasted == 0 && stillOurEcho(box) {
			// Startup screens must never receive retry keys (trust/login menus).
			if ps.startingUpNow(vendor) {
				if !p.eraseAll(ps, vendor, body) {
					return fail("not_submitted")
				}
				mut(func() { lg.Phase = lockPhaseStashed })
				ps.pairForget(cmd.DeliveryID)
				return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, erased: true, attempt: enters}
			}
			// Slash-command completion can consume another Enter. Its first
			// unconfirmed submission must therefore remain uncertain.
			if strings.HasPrefix(strings.TrimSpace(body), "/") {
				return fail("not_submitted")
			}
			if enters >= 3 {
				if _, done := p.pollBox(ps, vendor, time.Now().Add(termLockStepTimeout), submitted); done {
					break // the third Enter was accepted late
				}
				cur, readable := ps.deliveryEchoBox(vendor)
				if !readable || !stillOurEcho(cur) {
					return fail("not_submitted")
				}
				if claudeTx {
					return fail("not_submitted")
				}
				if p.eraseAll(ps, vendor, body) {
					mut(func() { lg.Phase = lockPhaseStashed })
					ps.pairForget(cmd.DeliveryID)
					if ps.startingUpNow(vendor) {
						return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, erased: true, attempt: enters}
					}
					return submitNotTakenOutcome(enters)
				}
				return fail("not_submitted")
			}
			termSubmitSleep(termEnterRetryGap)
			cur, readable := ps.deliveryEchoBox(vendor)
			if !readable {
				return fail("not_submitted")
			}
			if !stillOurEcho(cur) {
				if _, done := p.pollBox(ps, vendor, time.Now().Add(termLockStepTimeout), submitted); done {
					break
				}
				return fail("not_submitted")
			}
			if ps.startingUpNow(vendor) {
				if !p.eraseAll(ps, vendor, body) {
					return fail("not_submitted")
				}
				mut(func() { lg.Phase = lockPhaseStashed })
				ps.pairForget(cmd.DeliveryID)
				return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, erased: true, attempt: enters}
			}
			if p.txWrite(ps, "\r") != nil {
				return fail("not_submitted")
			}
			enters++
			continue
		}
		if len(images) == 0 && pasted == 0 && onlyOurs(box, wantEcho) && p.eraseAll(ps, vendor, body) {
			mut(func() { lg.Phase = lockPhaseStashed })
			ps.pairForget(cmd.DeliveryID)
			if ps.startingUpNow(vendor) {
				return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, erased: true, attempt: enters}
			}
			return ps.erasedRetryOutcome(cmd.DeliveryID)
		}
		return fail("not_submitted")
	}

	if ps.tty.toolsReadyGate && cmd.Kind == "" && cmd.Generation != "" {
		// The quiet detector needs evidence that a delegated prompt reached the composer.
		ps.memberWorking.Store(true)
	}

	if cmd.Kind == wire.DeliverKindShell && claudeTx {
		for {
			raw := ps.screenRaw()
			if box, known := tuiInputBox(vendor, raw); known && box == "" && tuiShellEchoVisible(raw, cmd.Text) {
				return txOutcome{outcome: wire.DeliverDelivered, reason: wire.DeliverReasonShellRunning, asFile: asFile}
			}
			if !time.Now().Before(hardEnd) {
				break
			}
			termSubmitSleep(termLockPoll)
		}
	}
	if claudeTx {
		if queued, reason := p.claudeQueuedSubmission(ps, cmd, claudeBusyBefore, wantEcho, verifiedEcho); queued {
			return txOutcome{outcome: wire.DeliverWritten, reason: reason, asFile: asFile}
		}
	}
	if openCodeBusyBefore {
		// OpenCode 忙时回车是 steer：收件箱计数已确认收下，这条在它自己的排队里，等强制送达或这一轮结束（Q3）。
		return txOutcome{outcome: wire.DeliverWritten, reason: "native_queued", asFile: asFile}
	}
	return txOutcome{outcome: wire.DeliverWritten, asFile: asFile}
}

// submitNotTakenOutcome：回车按满次数仍没被收下，已核实擦净（一次回车没按的那条路径另行改写 erased）。
func submitNotTakenOutcome(enters int) txOutcome {
	return txOutcome{outcome: wire.DeliverFailed, reason: wire.DeliverReasonSubmitNotTaken, erased: true, attempt: enters}
}

// maxEraseRetries：同一条送达「回显对不上、删净」到第几次起不再重来、回终态 failed/echo_mismatch。
const maxEraseRetries = 3

// noteEraseRetry 记一次删净重来，返回这条送达已经删净重来的次数（调用方持 deliveryMu）。
func (ps *ptySession) noteEraseRetry(deliveryID string) int {
	if ps.eraseRetries == nil {
		ps.eraseRetries = map[string]int{}
	}
	ps.eraseRetries[deliveryID]++
	return ps.eraseRetries[deliveryID]
}

// onlyOurs：输入框里除了（可能只写出前半截的）我们那段话，没有别的东西。
func onlyOurs(box, want string) bool {
	rest := imagePlaceholderRe.ReplaceAllString(box, "")
	return rest != "" && strings.HasPrefix(want, rest) || rest == want
}

// finishDeliveryLock 做 6–8 步：放回草稿、重放缓冲按键、解锁、补发整屏。返回 true 表示放回后输入框与锁前对不上。
// 它只看锁日志，所以 daemon 重启后的恢复也走这一个函数（I26）。
func (p *ProcSupervisor) finishDeliveryLock(ps *ptySession, vendor string, lg *deliveryLockLog, ledgers ...*deliveryLedger) (mismatch bool) {
	claudeTx := carrierFor(vendor) == carrierClaudeTx
	end := time.Now().Add(termLockStepTimeout)
	if lg.Pressed {
		if claudeTx {
			// 已发出：Claude 在提交时自己弹出暂存（与第 5 步同一帧）。没发出：输入框为空时按一次 ctrl+s 弹回来。
			if lg.Phase != lockPhaseSent {
				if box, ok := ps.deliveryInputBox(vendor); ok && box == "" {
					_ = p.txWrite(ps, keyCtrlS)
				}
			}
			ps.claudeUserStash.Store(lg.UserStash)
		}
	} else if claudeTx && lg.UserStash && lg.Phase == lockPhaseSent {
		// 用户自己有暂存而输入框是空的：我们没按 ctrl+s，但提交时 Claude 会把用户那份弹出来，要再收回去。
		if box, ok := ps.deliveryInputBox(vendor); ok && box != "" {
			_ = p.txWrite(ps, keyCtrlS)
		}
	}
	if len(ledgers) > 0 && (lg.Pressed || lg.UserStash) {
		if box, ok := ps.deliveryInputBox(vendor); ok {
			if at, stale := staleLedgerBox(ledgers[0], box, lg.DeliveryID); stale && p.eraseRunes(ps, vendor, staleEraseRunes(&ledgers[0].Entries[at], box)) {
				markStaleDelivery(ledgers[0], at, p.deliveryTime())
				lg.Box, lg.CursorAfter = "", 0
			}
		}
	}
	if lg.Pressed || lg.UserStash {
		_, ok := p.waitBox(ps, vendor, end, func(b string, ok bool) bool { return ok && b == lg.Box })
		mismatch = !ok
	}
	// 重放：循环取走缓冲直到为空，解锁与「缓冲为空」的判断在同一把锁里，新到的按键不会掉进缺口。
	for {
		keys := ps.inputLock.drain()
		if len(keys) > 0 {
			p.noteViewerStashKey(ps, keys)
			_ = p.withTUIInputEpoch(ps.sessionID, ps, func() error { return ps.WriteInput(keys) })
			continue
		}
		if ps.inputLock.release() {
			break
		}
	}
	ps.outputHold.Store(false)
	if ps.heldOutput.Swap(false) {
		p.SnapshotTerm(wire.TermSnapshotRequest{SessionID: ps.sessionID})
	}
	return mismatch
}

// recoverStaleLock 在下一次送达开始前先收尾没做完的锁（I26）。锁日志记着它属于哪个 PTY 实例：
// 同一个实例（事务协程意外退出）就按日志放回、重放；换了实例（daemon 重启、会话重起）旧的暂存槽 / 历史已经不在，
// 对新的 TUI 按键只会弄乱它，只把那条送达记成没确认。调用方持 ps.deliveryMu 并负责保存账本。
func (p *ProcSupervisor) recoverStaleLock(ps *ptySession, vendor string, ledger *deliveryLedger) {
	lg := ledger.Lock
	if lg == nil {
		return
	}
	if lg.Instance == ps.instanceID() && ps.inputLock.acquire() {
		ps.inputLock.buf = append(ps.inputLock.buf, lg.Keys...)
		ps.outputHold.Store(true)
		p.finishDeliveryLock(ps, vendor, lg, ledger)
	}
	for i := range ledger.Entries {
		if e := &ledger.Entries[i]; e.ID == lg.DeliveryID && e.Outcome == "" {
			advanceDelivery(e, wire.DeliverNotConfirmed, "restart", p.deliveryTime(), false)
		}
	}
	ledger.Lock = nil
}

// noteViewerStashKey 记下用户自己按的 Claude 暂存键：ctrl+s 在 Claude 里是个开关——输入框有字就暂存，
// 空着且有暂存就弹出。送达事务要知道暂存槽此刻是不是被用户占着（(b)）。
func (p *ProcSupervisor) noteViewerStashKey(ps *ptySession, data []byte) {
	// Ctrl+X Ctrl+S 是立即发送，只有组合键之外的 Ctrl+S 才表示暂存。
	if !strings.Contains(strings.ReplaceAll(string(data), wire.ClaudeSendNowKeys, ""), keyCtrlS) {
		return
	}
	p.mu.Lock()
	vendor := p.sessMeta[ps.sessionID].vendor
	p.mu.Unlock()
	if carrierFor(vendor) != carrierClaudeTx {
		return
	}
	box, ok := ps.deliveryInputBox(vendor)
	if !ok {
		return
	}
	if box != "" {
		ps.claudeUserStash.Store(true)
	} else if ps.claudeUserStash.Load() {
		ps.claudeUserStash.Store(false)
	}
}

// instanceID 是这个 PTY 实例的随机标识（进程内首次取用时生成）。
func (s *ptySession) instanceID() string {
	s.instOnce.Do(func() {
		var b [8]byte
		_, _ = rand.Read(b[:])
		s.inst = hex.EncodeToString(b[:])
	})
	return s.inst
}

// eraseInputBytes 按家取「删掉输入框这段文字」的按键。未登记的家按退格（现有行为）。
func eraseInputBytes(vendor string, n int) string {
	keys := []string{"\x7f"}
	if spec := ttySpecFor(vendor); len(spec.eraseInputKeys) > 0 {
		keys = spec.eraseInputKeys
	}
	return strings.Repeat(keys[0], n)
}

// staleLedgerBox recognizes exact unconfirmed echoes.
func staleLedgerBox(ledger *deliveryLedger, box string, exclude ...string) (int, bool) {
	want := squeezeSpaces(box)
	if ledger == nil || want == "" {
		return -1, false
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	start := max(0, len(ledger.Entries)-50)
	for i := start; i < len(ledger.Entries); i++ {
		e := &ledger.Entries[i]
		excluded := len(exclude) > 0 && e.ID == exclude[0] && !notTaken(e)
		if excluded && (e.Residue == "" || imagePlaceholderRe.ReplaceAllString(e.Residue, "") != "") {
			continue
		}
		at := e.AcceptedAt
		if at.IsZero() {
			at = e.TerminalAt
		}
		if at.IsZero() || at.Before(cutoff) {
			continue
		}
		if e.Residue != "" && e.Outcome != wire.DeliverDelivered && e.Stage != deliveryStageResponded {
			// 云鸢早先没送成、留在框里的那段（C5 第 2 条）：与当时看到的样子逐字相同，
			// 或是原文一段够长的尾段（长正文在框里只露出尾段，见 claudeClippedEcho），才认作残留。
			if want == e.Residue || residueTail(want, e.EchoForm) {
				return i, true
			}
		}
		if excluded {
			continue
		}
		if e.EchoForm == "" || e.Outcome == wire.DeliverDelivered || e.Stage == "entered" && !notTaken(e) || e.Stage == deliveryStageResponded {
			continue
		}
		if want == squeezeSpaces(e.EchoForm) && (utf8.RuneCountInString(want) >= 12 || pastedPlaceholder.MatchString(want)) {
			return i, true
		}
	}
	return -1, false
}

// notTaken：没被收下的那条。擦没擦净另记在 Erased：没核实过的，正文可能晚到进框，同样要认得出。
func notTaken(e *deliveryEntry) bool {
	return e.Outcome == wire.DeliverFailed && e.Reason == wire.DeliverReasonSubmitNotTaken
}

// staleEraseRunes：擦残留按原文长度退格。长正文在框里只露出尾段时，按看到的字数删会把开头留在框里。
// 框里整段都已认作残留，多出来的退格落在空框上不碰别的字。没记过残留的条目照旧按看到的字数删。
func staleEraseRunes(e *deliveryEntry, box string) int {
	n := utf8.RuneCountInString(box)
	if e.Residue == "" {
		return n
	}
	return max(n, utf8.RuneCountInString(e.EchoForm), utf8.RuneCountInString(e.Residue))
}

// residueTail：box 是 echo 的一段真尾段，且够长（与 claudeClippedEcho 同一字数门槛）。用户自己打出一段 64 字以上、
// 恰好与云鸢没送成的那条结尾逐字相同的话，不是现实里会有的事；短的或从中间截的照旧按用户的字处理。
func residueTail(box, echo string) bool {
	echo = squeezeSpaces(echo)
	return box != echo && utf8.RuneCountInString(box) >= claudeClippedMinRunes && strings.HasSuffix(echo, box)
}

func markStaleDelivery(ledger *deliveryLedger, at int, now time.Time) {
	if at < 0 || at >= len(ledger.Entries) {
		return
	}
	e := &ledger.Entries[at]
	e.Residue = "" // 已擦掉，同一段不再追着删
	if !e.TerminalAt.IsZero() {
		return
	}
	e.Outcome, e.Reason, e.TerminalAt = wire.DeliverFailed, wire.DeliverReasonSubmitNotTaken, now
}

// Claude Code 的长正文在输入框里只露出尾段（C5 第 3 条）：正文高过输入框可见高度时框内滚动，
// 或整块高过屏幕时全屏渲染不画框顶（与高面板同一种渲染，见 conv_ask 的 80×24 样本）。这时输入框里看到的
// 是正文的一段后缀，原样比对永远对不上。只在三条同时成立时认它是我们那段话：是原文的真后缀、
// 至少 claudeClippedMinRunes 个字、至少占 claudeClippedMinRows 行——短的或只占一两行的后缀不会是被滚走了开头。
const (
	claudeClippedMinRunes = 64
	claudeClippedMinRows  = 3
)

// claudeScrolledRuleRe：Claude Code 2.1.330 起输入框高度封顶，正文更长时在框内滚动，边框中间带上滚动提示
// （「─── ↑ 3 more ───」，光标不在末尾时下边框可能是「↓ N more」）。去掉空白后匹配。
var claudeScrolledRuleRe = regexp.MustCompile(`^─+[↑↓]\d+more─+$`)

func claudeScrolledRule(text string) bool {
	return claudeScrolledRuleRe.MatchString(squeezeSpaces(text))
}

// deliveryEchoBox 是送达事务核对「框里是不是还是我们那段」时读的输入框：先按常规认，Claude 认不出时再按
// 框顶被挤出屏幕的形态读一次（只用于和已核对过的回显逐字比，不用于判断能不能写）。
func (s *ptySession) deliveryEchoBox(vendor string) (string, bool) {
	if box, ok := s.deliveryInputBox(vendor); ok || carrierFor(vendor) != carrierClaudeTx {
		return box, ok
	}
	raw, _, _, rows := s.Snapshot()
	if visible, _, clipped, ok := claudeInputView(raw, int(rows)); ok && clipped {
		return visible, true
	}
	return "", false
}
