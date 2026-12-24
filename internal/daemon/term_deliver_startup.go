package daemon

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// 对话刚启动时，输入框先画出来、程序过一会儿才开始读输入。这段时间贴进去的字压在终端里：输入框看着是空的，
// 字晚一点才冒出来，也可能丢了。所以「贴完输入框仍是空的」此时不能当成没写进去：记下贴过什么，稍后再试。
//
// 再试靠一条事实判断压着的字到没到齐：终端按写入先后交给程序。后写的退格生效了，先写的字必然已经到了（或丢了）。
// 因此只要见到我们的字，就按贴过的总字数一次删净，输入框空了才算了结，再贴一份干净的。回车只在了结之后按。

const (
	// startupInputWindow：进程起来这么久以内、输入框还没回显过云鸢贴的字，才算「刚启动」。
	startupInputWindow = 30 * time.Second
	// startupRepasteGap：输入框一直是空的时，隔这么久才再贴一次；字一冒出来就立刻重判，不等它。
	startupRepasteGap = 5 * time.Second
)

var (
	foldedPaste        = regexp.MustCompile(`\[Pastedtext#\d+(\+\d+lines)?\]`)
	pastedPlaceholders = regexp.MustCompile(`^(` + foldedPaste.String() + `)+$`)
	bracketedPastes    = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(bracketedPasteStart) + `.*?` + regexp.QuoteMeta(bracketedPasteEnd))
)

// startupPaste 是启动期贴进这个终端、还没了结的正文。调用方持 ps.deliveryMu。
type startupPaste struct {
	viewerMark          // 第一次贴之前
	ids        []string // 贴过的是哪几条送达
	parts      []string // 按写入先后，每次贴的正文（去空白）
	runes      int      // 一共贴了多少字：删净时按它退格
	at         time.Time
}

func (l *startupPaste) has(id string) bool { return l != nil && slices.Contains(l.ids, id) }

// viewerMark 是某一刻观看者往终端写过几次、其中几次带回车。
type viewerMark struct{ keys, enters uint64 }

func (s *ptySession) viewerMark() viewerMark {
	return viewerMark{keys: s.viewerKeys.Load(), enters: s.viewerEnters.Load()}
}

// noteViewerKeys 记观看者往终端写了什么：写过几次、其中几次带回车（粘贴标记里的换行是草稿，不算）。
func (s *ptySession) noteViewerKeys(data []byte) {
	if terminalReplyOnly(data) {
		return
	}
	s.viewerKeys.Add(1)
	if bytes.ContainsAny(bracketedPastes.ReplaceAll(data, nil), "\r\n") {
		s.viewerEnters.Add(1)
	}
}

// mine 判断输入框里的字是不是我们贴的：all 是全部都是；只有 some 是混着别的字，或分不清是谁的。
// 长文字会被折叠成占位，看不出是谁贴的：这个进程里用户从没往终端写过字（keys 为 0），才认作我们的。
func (l *startupPaste) mine(box string, keys uint64, now ...string) (all, some bool) {
	if box == "" {
		return false, false
	}
	parts := append(slices.Clone(l.parts), now...)
	rest := box
	for _, part := range parts { // 前面的可能丢了：对不上就跳过它
		rest = strings.TrimPrefix(rest, part)
	}
	if rest == "" || residueTail(box, strings.Join(parts, "")) {
		return true, true
	}
	if foldedPaste.MatchString(box) {
		return keys == 0 && pastedPlaceholders.MatchString(box), true
	}
	return false, rest != box
}

// arriving：我们的字还没冒出来，或只画出了前半截。
func (l *startupPaste) arriving(box string) bool {
	return box == "" || slices.ContainsFunc(l.parts, func(part string) bool {
		return box != part && strings.HasPrefix(part, box)
	})
}

// startupHold：这条刚在启动期贴过、字还没冒出来，先别动终端。
func (s *ptySession) startupHold(id, box string, now time.Time) bool {
	l := s.startupPaste
	return l.has(id) && l.enters == s.viewerEnters.Load() && l.arriving(box) && now.Sub(l.at) < startupRepasteGap
}

// startupSettled：贴过的字已经了结，程序也确实在读输入了。
func (s *ptySession) startupSettled() {
	s.startupPaste, s.startupInputSeen = nil, true
}

// startupStop：贴过的每一条都记下来，之后轮到它时不再贴。
func (s *ptySession) startupStop() {
	if s.startupStopped == nil {
		s.startupStopped = map[string]bool{}
	}
	for _, id := range s.startupPaste.ids {
		s.startupStopped[id] = true
	}
	s.startupPaste.ids = nil
}

// startupGiveUp：分不清输入框里是谁的字，贴过的几条都不再贴，框里的字也不再当成我们的。
func (s *ptySession) startupGiveUp() {
	s.startupStop()
	s.startupPaste = nil
}

// startupVerdict：启动期贴过的这条，不碰终端就能下的结论。记录里已经有它就是已送达；有人按过回车、或已经放弃的，
// 请用户看终端。回车是谁先看见的不要紧：别的送达先进来时，也替贴过的每一条记下。
func (p *ProcSupervisor) startupVerdict(ps *ptySession, id string) (out txOutcome, done bool) {
	if l := ps.startupPaste; l != nil && l.enters != ps.viewerEnters.Load() {
		// 贴过的字仍然记着：它们可能还压在终端里，冒出来时后面的送达要认得出，不能当成用户的草稿。
		ps.startupStop()
		l.enters = ps.viewerEnters.Load()
	}
	if l := ps.startupPaste; l != nil && len(l.ids) == 0 && ps.pairs.seen.Load() {
		ps.startupSettled() // 那次回车已经把先前贴的字发出去了
	}
	pending, stopped := ps.startupPaste.has(id), ps.startupStopped[id]
	if !pending && !stopped {
		return txOutcome{}, false
	}
	for ch := ps.pairs.get(id); ch != nil; {
		select {
		case kind := <-ch:
			if kind != pairPaired {
				continue
			}
			if pending {
				ps.startupSettled()
			}
			delete(ps.startupStopped, id)
			ps.pairForget(id)
			return txOutcome{outcome: wire.DeliverDelivered}, true
		default:
			ch = nil
		}
	}
	if !stopped {
		return txOutcome{}, false
	}
	delete(ps.startupStopped, id)
	return startupUnconfirmed(ps.eraseRetries[id]), true
}

// settleStartupVerdict 把 startupVerdict 的结论记进账本并回报；没能确认的照常留着等迟到的记录。
func (p *ProcSupervisor) settleStartupVerdict(ps *ptySession, cmd wire.TermDeliver, e *deliveryEntry, out txOutcome, save func() error, opts deliverOpts) wire.TermDelivered {
	delete(ps.eraseRetries, cmd.DeliveryID)
	advanceDelivery(e, out.outcome, out.reason, p.deliveryTime(), out.outcome == wire.DeliverDelivered)
	e.Stage, e.Text, e.TerminalAt = "entered", "", p.deliveryTime()
	e.Attempt, e.Via, e.Erased = out.attempt, "pty", false
	if save() != nil {
		return wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: wire.DeliverFailed, Reason: "ledger_unavailable"}
	}
	res := e.report(cmd.SessionID)
	res.NotSubmitted = out.notSubmitted
	gen, via := e.Generation, e.Via
	opts.startWatch(func() { p.watchDAB1DeliveryPair(ps, cmd, gen, out.outcome, out.reason, via) })
	return res
}

// startupUnseen 记下这次贴的字没有出现，稍后再试；次数用完报没能确认，不报「没送成」。before 是贴之前的样子。
func (p *ProcSupervisor) startupUnseen(ps *ptySession, id, body, echo string, before viewerMark) txOutcome {
	l := ps.startupPaste
	if l == nil {
		l = &startupPaste{viewerMark: before}
		ps.startupPaste = l
	}
	if !l.has(id) {
		l.ids = append(l.ids, id)
	}
	if echo != "" {
		l.parts, l.runes = append(l.parts, echo), l.runes+utf8.RuneCountInString(body)
	}
	l.at = p.deliveryTime()
	n := ps.noteEraseRetry(id)
	if n >= maxEraseRetries {
		return startupUnconfirmed(n)
	}
	// poll-ok: 主信号是字冒出来时的画面变化，这里只在一直没动静时补一次到点重判。
	time.AfterFunc(startupRepasteGap+50*time.Millisecond, func() { p.wakeDeliveries(ps.sessionID) })
	return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, attempt: n}
}

func startupUnconfirmed(attempt int) txOutcome {
	return txOutcome{outcome: wire.DeliverNotConfirmed, reason: wire.DeliverReasonStartUnconfirmed, notSubmitted: true, attempt: attempt}
}

// startupSteadyBox：贴过之后用户也在终端里打过字，他的字排在我们后面、可能还没画出来。退格会删到最后面的字，
// 所以先等输入框不再变，再判断里面是谁的。没人打过字就不等。
func (p *ProcSupervisor) startupSteadyBox(ps *ptySession, vendor, box string) string {
	if box == "" || ps.viewerKeys.Load() == ps.startupPaste.keys {
		return box
	}
	for range maxEraseRetries {
		next, changed := p.pollBox(ps, vendor, time.Now().Add(termLockStepTimeout), func(b string, ok bool) bool { return ok && b != box })
		if !changed {
			break
		}
		box = next
	}
	return box
}

// settleStartupPaste 在动输入框之前先看启动期贴过的字到哪一步了。done 为真时 out 就是这次送达的结果；
// 否则输入框里已经没有我们早先贴的字，可以照常往下走。
func (p *ProcSupervisor) settleStartupPaste(ps *ptySession, vendor, id, box string) (out txOutcome, done bool) {
	if out, done = p.startupVerdict(ps, id); done || ps.startupPaste == nil {
		return out, done
	}
	l := ps.startupPaste
	box = p.startupSteadyBox(ps, vendor, box)
	all, some := l.mine(box, ps.viewerKeys.Load())
	switch {
	case box == "":
		return txOutcome{}, false
	case all:
		if !p.eraseRunes(ps, vendor, max(l.runes, utf8.RuneCountInString(box))) {
			return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitTerminal, attempt: ps.eraseRetries[id]}, true
		}
		ps.startupErased()
		return txOutcome{}, false
	case l.arriving(box) && (l.has(id) || p.deliveryTime().Sub(l.at) < startupRepasteGap):
		if !l.has(id) { // 别的送达：等前面那段冒完再说，不久等
			return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, attempt: ps.eraseRetries[id]}, true
		}
		return p.startupUnseen(ps, id, "", "", l.viewerMark), true
	case some:
		// 用户接着我们的字往下写了，或分不清是谁的：贴过的那几条一个键都不再按。别的送达照常当用户的草稿收起、放回。
		ps.startupGiveUp()
		ps.startupInputSeen = true
		return p.startupVerdict(ps, id)
	}
	ps.startupSettled() // 框里是用户自己的字：先贴的那段已经丢了
	return txOutcome{}, false
}

// startupErased：贴过的字全部删净，贴过的每一条都不再等记录里出现。
func (s *ptySession) startupErased() {
	for _, id := range s.startupPaste.ids {
		s.pairForget(id)
	}
	s.startupSettled()
}

// startupEcho 在贴完正文、等过回显之后判断是不是撞上了启动期。done 为假就照常往下走（提交，或按原来的办法报失败）。
// fresh：这次贴之前输入框没有任何「程序在读输入」的迹象，且贴的只有文字；before 是贴之前观看者写过几次。
func (p *ProcSupervisor) startupEcho(ps *ptySession, vendor, id, body, want, box string, echoed, fresh bool, before viewerMark) (out txOutcome, done bool) {
	l := ps.startupPaste
	fresh = fresh && !ps.startupInputSeen
	if l == nil {
		if echoed {
			ps.startupInputSeen = true
			return txOutcome{}, false
		}
		fresh = fresh && p.deliveryTime().Sub(ps.spawnedAt) < startupInputWindow
	} else {
		if echoed && box == want && !slices.Contains(l.parts, want) {
			ps.startupSettled() // 后贴的到了、先贴的没出现：先贴的那段丢了
			return txOutcome{}, false
		}
		// 可能还有一份压着：全是我们的就删净再来，不提交；混着用户的字就分不开了，一个键都不按。
		box = p.startupSteadyBox(ps, vendor, box)
		all, some := l.mine(box, ps.viewerKeys.Load(), want)
		if some && !all {
			ps.startupGiveUp()
			delete(ps.startupStopped, id) // 这条当场就有结论
			return startupUnconfirmed(ps.eraseRetries[id]), true
		}
		if all {
			if !p.eraseRunes(ps, vendor, l.runes+utf8.RuneCountInString(body)) {
				return p.startupUnseen(ps, id, body, want, before), true
			}
			ps.pairForget(id)
			ps.startupErased()
			return txOutcome{outcome: wire.DeliverWaiting, reason: wire.WaitStart, erased: true, attempt: ps.eraseRetries[id]}, true
		}
	}
	if current, ok := ps.deliveryInputBox(vendor); !fresh || !ok || current != "" {
		return txOutcome{}, false
	}
	return p.startupUnseen(ps, id, body, want, before), true
}
