package daemon

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// ── 提问卡的作答驱动（Claude Code 多题分页 / OpenCode 单题）──────────────────────
//
// 驱动在 daemon 接受一份 conv.answer 之后串行执行。每一步都是「读屏核对 → 按键 → 等重绘 → 读屏核对」：
// 期望画面用 askPanel 的解析结果（页签序列、当前页、题干、选项、光标、勾选态、核对页）判定，不按文字猜（I2、I7）。
// 任一步画面不符就停手：之后不再按任何键，**也不按 Esc**（Esc 会把整组问题取消）；已经填进去的半截答案留在终端上，
// 用户接着答。题目和选项只来自 questions[]（钩子与记录），屏幕只用来核对送达。

const (
	// askStepWait 是一步按键后等屏幕反映出来的上限（与现有作答流程同一常量）。
	askStepWait = menuStepWait
	// askTotalWait 是整次驱动的上限。
	askTotalWait = 10 * time.Second
)

// askTerm 是驱动需要的终端能力；单测里用脚本化的假终端替换。
type askTerm interface {
	// read 取当前整屏的纯文本（已去样式、去右侧空白）。
	read() string
	// press 写一步键。guard 在写入的同一把锁里再核对一次屏幕，不成立就不写；final 表示这一下交出了整组答案。
	press(keys []byte, final bool, guard func(screen string) bool) error
	// waitFor 反复读屏，直到 pred 成立或超过 limit（超时前再判最后一次）。
	waitFor(limit time.Duration, pred func(screen string) bool) (string, bool)
}

// askStop 是驱动中途停手。Step 是已经按过的键数（回执里的 step）。
type askStop struct {
	Step   int
	Reason string
	Detail string
}

func (e *askStop) Error() string {
	return fmt.Sprintf("提问作答在第 %d 步停手（%s）：%s", e.Step, e.Reason, e.Detail)
}

type askDriver struct {
	t        askTerm
	vendor   string
	qs       []wire.ConvQuestion
	answers  []wire.ConvAnswerPick
	step     int
	deadline time.Time
	// directSubmit：多选最后一页回车前已核实是「新版题头行 + 末行独立的 Submit」，这样的面板回车后直接交出。
	directSubmit bool
	// progress 在每按一键后回报（卡上的 drive.step）。
	progress func(step int)
}

func newAskDriver(t askTerm, vendor string, qs []wire.ConvQuestion, answers []wire.ConvAnswerPick) *askDriver {
	return &askDriver{t: t, vendor: vendor, qs: qs, answers: answers, deadline: time.Now().Add(askTotalWait)}
}

func (d *askDriver) stop(reason, detail string) error {
	return &askStop{Step: d.step, Reason: reason, Detail: detail}
}

func (d *askDriver) wait() time.Duration {
	left := time.Until(d.deadline)
	if left <= 0 {
		return 0
	}
	return min(left, askStepWait)
}

func (d *askDriver) parse(screen string) (askPanel, bool) {
	return askParse(d.vendor, screen)
}

// validateAnswers 在按任何键之前核对答案和题面对得上（I6）。网页与 MCP 交来的答案走同一套校验。
func validateAnswers(qs []wire.ConvQuestion, answers []wire.ConvAnswerPick) (reason string) {
	if len(answers) != len(qs) {
		return wire.ConvReasonAnswersInvalid
	}
	for i, a := range answers {
		q := qs[i]
		seen := map[int]bool{}
		for _, k := range a.Picks {
			if k < 0 || k >= len(q.Options) || seen[k] {
				return wire.MenuReasonPicksInvalid
			}
			seen[k] = true
		}
		text := normalizeMenuText(a.Text)
		switch {
		case utf8.RuneCountInString(strings.TrimSpace(a.Text)) > menuTextMax:
			return wire.MenuReasonTextRejected // 超长不静默截断，整组拒收
		case a.Text != "" && text == "":
			return wire.MenuReasonTextRequired
		case text != "" && !q.Free:
			return wire.MenuReasonTextRejected
		case len(a.Picks) == 0 && text == "":
			return wire.ConvReasonAnswersInvalid
		case !q.Multi && len(a.Picks) > 0 && text != "":
			return wire.MenuReasonPicksInvalid // 单选：选了选项就不能再自己填写
		case !q.Multi && len(a.Picks) > 1:
			return wire.MenuReasonPicksInvalid
		}
	}
	return ""
}

// run 执行整组作答。返回 nil = 最后一下已交出、面板已消失（等记录给结果）。
func (d *askDriver) run() error {
	if r := validateAnswers(d.qs, d.answers); r != "" {
		return &askStop{Reason: r, Detail: "答案与题面对不上"}
	}
	if _, ok := d.t.waitFor(d.wait(), func(s string) bool { return d.onPage(s, 0) }); !ok {
		return d.stop(wire.MenuReasonChanged, "终端不在第一题上")
	}
	for i := range d.qs {
		if err := d.answerOne(i); err != nil {
			return err
		}
		last := i == len(d.qs)-1
		switch {
		case !last:
			if _, ok := d.t.waitFor(d.wait(), func(s string) bool { return d.onPage(s, i+1) }); !ok {
				return d.stop(wire.MenuReasonChanged, fmt.Sprintf("没有翻到第 %d 题", i+2))
			}
		case len(d.qs) == 1 && (!d.qs[0].Multi || d.directSubmit):
			// 最后一题的回车直接交出整组：面板消失。多选只在回车前核实过是新版直交结构时才这样收尾：
			// 空屏不算消失，中途出现核对页仍先核对；其余多选走核对页，区分不了就不报成功。
			multi := d.qs[0].Multi
			limit := d.wait()
			if multi {
				limit = menuReviewWait
			}
			last, ok := d.t.waitFor(limit, func(s string) bool {
				p, parsed := d.parse(s)
				if multi && parsed && p.review != nil {
					return true
				}
				return d.gone(s) && (!multi || strings.TrimSpace(s) != "")
			})
			if !ok {
				return d.stop(wire.MenuReasonSubmitNotReached, "提交后面板没有消失")
			}
			if !d.gone(last) {
				return d.submitReview()
			}
		default:
			return d.submitReview()
		}
	}
	return nil
}

func (d *askDriver) onPage(screen string, i int) bool {
	p, ok := d.parse(screen)
	return ok && p.pageMatches(d.vendor, d.qs, i)
}

// gone：提问面板已从屏幕上消失（锚点和页脚都不在，避免把重绘中途的半屏当成消失）。
func (d *askDriver) gone(screen string) bool {
	view := askViewOnly(screen)
	form := agentRows[d.vendor].tty.askPanel
	if form != nil && form.singleQuestion {
		return form.gone(screen)
	}
	if p, ok := d.parse(view); ok && p.review != nil {
		return false // 核对页还在（页签行可能不在屏上，下面的锚点认不出它）
	}
	return askPanelGone(d.vendor, screen)
}

// cur 取此刻第 i 页的解析结果；不在这一页就停手。
func (d *askDriver) cur(i int) (askPanel, error) {
	p, ok := d.parse(d.t.read())
	if !ok || !p.pageMatches(d.vendor, d.qs, i) {
		return askPanel{}, d.stop(wire.MenuReasonChanged, fmt.Sprintf("屏幕不在第 %d 题上", i+1))
	}
	return p, nil
}

var (
	askKeyDown  = menuKeyDown
	askKeyUp    = menuKeyUp
	askKeyEnter = menuKeyEnter
	askKeySpace = menuKeySpace
)

func (d *askDriver) press(keys []byte, final bool, guard func(string) bool) error {
	if time.Now().After(d.deadline) {
		return d.stop(wire.MenuReasonChanged, "整次作答超过时限")
	}
	d.diagnose(askDiagnosticEvent{Phase: "key-before", Step: d.step + 1, CompletedSteps: d.step, Keys: keys, Final: final})
	err := d.t.press(keys, final, guard)
	completed := d.step
	if err == nil {
		completed++
	}
	after := askDiagnosticEvent{Phase: "key-after-write", Step: d.step + 1, CompletedSteps: completed, Keys: keys, Final: final}
	if err != nil {
		after.Detail = err.Error()
	}
	d.diagnose(after)
	if err != nil {
		var s *askStop
		if errors.As(err, &s) {
			return d.stop(s.Reason, s.Detail)
		}
		return d.stop(wire.MenuReasonWriteFailed, err.Error())
	}
	d.step++
	if d.progress != nil {
		d.progress(d.step)
	}
	return nil
}

// moveTo 一格一格把光标移到第 i 页的目标行，每一格读回确认；不绕环。
func (d *askDriver) moveTo(i int, target func(askPanel) int) error {
	for guard := 0; guard < 64; guard++ {
		p, err := d.cur(i)
		if err != nil {
			return err
		}
		to := target(p)
		if to < 0 || to >= len(p.rows) {
			return d.stop(wire.MenuReasonChanged, "目标行不在屏幕上")
		}
		if p.cursor == to {
			return nil
		}
		key, want := askKeyDown, p.cursor+1
		if to < p.cursor {
			key, want = askKeyUp, p.cursor-1
		}
		stillHere := func(s string) bool { return d.onPage(s, i) }
		if err := d.press(key, false, stillHere); err != nil {
			return err
		}
		if _, ok := d.t.waitFor(d.wait(), func(s string) bool {
			q, ok := d.parse(s)
			return ok && q.pageMatches(d.vendor, d.qs, i) && q.cursor == want
		}); !ok {
			return d.stop(wire.MenuReasonWriteFailed, "按键没有生效")
		}
	}
	return d.stop(wire.MenuReasonWriteFailed, "光标没能移到目标行")
}

func isFreePlaceholder(label string) bool { return isFreeTextPlaceholder(label) }

// typeFree 把 text 打进第 i 页的自由填写行（光标须已在这一行）。行里已有别的字先删净；打完读回确认那一行已是所打的字
// （多选里还要读回它被自动勾上）。读回失败尽力把打进去的字删掉。
func (d *askDriver) typeFree(i int, text string, multi bool) error {
	here := func(s string) bool { return d.onPage(s, i) }
	freeLabel := func(p askPanel) string {
		if k := p.rowOf(askRowFree); k >= 0 {
			return p.rows[k].label
		}
		return ""
	}
	p, err := d.cur(i)
	if err != nil {
		return err
	}
	if old := freeLabel(p); old != "" && !isFreePlaceholder(old) {
		if err := d.press([]byte(strings.Repeat("\x7f", utf8.RuneCountInString(old))), false, here); err != nil {
			return err
		}
		if _, ok := d.t.waitFor(d.wait(), func(s string) bool {
			q, ok := d.parse(s)
			return ok && q.pageMatches(d.vendor, d.qs, i) && isFreePlaceholder(freeLabel(q))
		}); !ok {
			return d.stop(wire.MenuReasonTextRejected, "行里原有的字没能清掉")
		}
	}
	if err := d.press([]byte(text), false, here); err != nil {
		return err
	}
	prefix := textPrefix(text)
	if _, ok := d.t.waitFor(d.wait(), func(s string) bool {
		q, ok := d.parse(s)
		if !ok || !q.pageMatches(d.vendor, d.qs, i) {
			return false
		}
		k := q.rowOf(askRowFree)
		return k >= 0 && strings.HasPrefix(q.rows[k].label, prefix) && (!multi || q.rows[k].checked)
	}); !ok {
		_ = d.t.press([]byte(strings.Repeat("\x7f", utf8.RuneCountInString(text))), false, here)
		return d.stop(wire.MenuReasonTextRejected, "内容没能写进那一行")
	}
	return nil
}

func (d *askDriver) answerOne(i int) error {
	a := d.answers[i]
	q := d.qs[i]
	text := normalizeMenuText(a.Text)
	here := func(s string) bool { return d.onPage(s, i) }
	freeRow := func(p askPanel) int { return p.rowOf(askRowFree) }

	if !q.Multi {
		if text != "" {
			if err := d.moveTo(i, freeRow); err != nil {
				return err
			}
			if err := d.typeFree(i, text, false); err != nil {
				return err
			}
			prefix := textPrefix(text)
			return d.press(askKeyEnter, d.finalPage(i), func(s string) bool {
				p, ok := d.parse(s)
				if !ok || !p.pageMatches(d.vendor, d.qs, i) {
					return false
				}
				k := p.rowOf(askRowFree)
				return k >= 0 && p.cursor == k && strings.HasPrefix(p.rows[k].label, prefix)
			})
		}
		k := a.Picks[0]
		if err := d.moveTo(i, func(p askPanel) int { return p.optionRow(k) }); err != nil {
			return err
		}
		return d.press(askKeyEnter, d.finalPage(i), func(s string) bool {
			p, ok := d.parse(s)
			return ok && p.pageMatches(d.vendor, d.qs, i) && p.cursor == p.optionRow(k)
		})
	}

	// 多选：把每一项调到目标勾选态，读回确认；自由填写行按文字处理；全部对上之后移到 Next / Submit 行回车。
	want := map[int]bool{}
	for _, k := range a.Picks {
		want[k] = true
	}
	for k := range q.Options {
		p, err := d.cur(i)
		if err != nil {
			return err
		}
		row := p.optionRow(k)
		if row < 0 {
			return d.stop(wire.MenuReasonChanged, "选项不在屏幕上")
		}
		if p.rows[row].checked == want[k] {
			continue
		}
		if err := d.moveTo(i, func(p askPanel) int { return p.optionRow(k) }); err != nil {
			return err
		}
		if err := d.press(askKeySpace, false, here); err != nil {
			return err
		}
		target := want[k]
		last, ok := d.t.waitFor(d.wait(), func(s string) bool {
			q, ok := d.parse(s)
			if !ok || !q.pageMatches(d.vendor, d.qs, i) {
				return false
			}
			r := q.optionRow(k)
			return r >= 0 && q.rows[r].checked == target
		})
		if !ok {
			// 画面已不在这一题上（有人翻了页）是「变了」；还在这一题上而勾选没变才是没写进去。
			if q, parsed := d.parse(last); !parsed || !q.pageMatches(d.vendor, d.qs, i) {
				return d.stop(wire.MenuReasonChanged, "画面已经变了")
			}
			return d.stop(wire.MenuReasonWriteFailed, "勾选没有生效")
		}
	}
	p, err := d.cur(i)
	if err != nil {
		return err
	}
	if fr := freeRow(p); fr >= 0 {
		switch {
		case text != "":
			if err := d.moveTo(i, freeRow); err != nil {
				return err
			}
			if err := d.typeFree(i, text, true); err != nil {
				return err
			}
		case p.rows[fr].checked:
			// 终端里原先敲过字且勾着，这次不要：把字删净，读回它回到占位且没勾。
			if err := d.moveTo(i, freeRow); err != nil {
				return err
			}
			if err := d.press([]byte(strings.Repeat("\x7f", utf8.RuneCountInString(p.rows[fr].label))), false, here); err != nil {
				return err
			}
			if _, ok := d.t.waitFor(d.wait(), func(s string) bool {
				q, ok := d.parse(s)
				if !ok || !q.pageMatches(d.vendor, d.qs, i) {
					return false
				}
				k := q.rowOf(askRowFree)
				return k >= 0 && !q.rows[k].checked
			}); !ok {
				return d.stop(wire.MenuReasonTextRejected, "内容没能清掉")
			}
		}
	}
	// 整体再确认一遍：勾上的恰是要勾的。
	p, err = d.cur(i)
	if err != nil {
		return err
	}
	for k := range q.Options {
		if r := p.optionRow(k); r < 0 || p.rows[r].checked != want[k] {
			return d.stop(wire.MenuReasonPicksInvalid, "勾选的结果与要的不一致")
		}
	}
	advance := func(p askPanel) int {
		if k := p.rowOf(askRowNext); k >= 0 {
			return k
		}
		return p.rowOf(askRowSubmit)
	}
	d.directSubmit = p.modern && len(p.tabs) == 0 && len(p.rows) > 0 && p.rows[len(p.rows)-1].kind == askRowSubmit
	if err := d.moveTo(i, advance); err != nil {
		return err
	}
	return d.press(askKeyEnter, false, func(s string) bool {
		p, ok := d.parse(s)
		return ok && p.pageMatches(d.vendor, d.qs, i) && p.cursor == advance(p) && p.cursor >= 0
	})
}

// finalPage：这一页的回车是不是直接交出整组答案（Claude 单题单选直接交出）。
func (d *askDriver) finalPage(i int) bool {
	return i == len(d.qs)-1 && len(d.qs) == 1 && !d.qs[0].Multi
}

// submitReview：多题或多选在最后一题之后会来到核对页。等它出现、核实逐题答案与要交的一致、光标在 Submit answers，
// 才按最后一下回车；核对页没出现就停在原地，不再往下按。
func (d *askDriver) submitReview() error {
	var rev askPanel
	ok := func(s string) bool {
		p, ok := parseClaudeAsk(s)
		if ok && p.review != nil && p.review.submitCursor {
			rev = p
			return true
		}
		return false
	}
	if _, reached := d.t.waitFor(menuReviewWait, ok); !reached {
		return d.stop(wire.MenuReasonSubmitNotReached, "没有走到提交前的确认页")
	}
	// 页签行不在屏上的核对页（比视口高）没有页签可对，题数只核核对项；逐题题面与答案照样一项不少地核。
	if len(rev.tabs) > 0 && len(rev.tabs) != len(d.qs) || len(rev.review.items) != len(d.qs) {
		return d.stop(wire.MenuReasonChanged, "核对页的题数对不上")
	}
	if rev.review.modern {
		seen := map[string]bool{}
		bad := len(rev.tabs) != len(d.qs)
		for _, q := range d.qs {
			h := askNorm(q.Header)
			if h == "" || strings.HasSuffix(h, "…") || seen[h] {
				bad = true
			}
			seen[h] = true
		}
		for i, tab := range rev.tabs {
			h := askNorm(tab.header)
			if !tab.done || h == "" || strings.HasSuffix(h, "…") || h != askNorm(d.qs[i].Header) {
				bad = true
			}
		}
		if bad {
			return d.stop(wire.MenuReasonChanged, "review_tabs_ambiguous")
		}
	}
	for i, it := range rev.review.items {
		questionOK := askSame(it.question, d.qs[i].Text)
		answerOK := reviewAnswerHolds(it.answer, d.qs[i], d.answers[i])
		if rev.review.modern {
			h := askNorm(it.question)
			questionOK = h != "" && !strings.HasSuffix(h, "…") && h == askNorm(d.qs[i].Header)
			answerOK = reviewAnswerHoldsModern(it.answer, d.qs[i], d.answers[i])
		}
		if !questionOK {
			return d.stop(wire.MenuReasonChanged, fmt.Sprintf("核对页第 %d 题对不上", i+1))
		}
		if !answerOK {
			return d.stop(wire.MenuReasonChanged, fmt.Sprintf("核对页第 %d 题的答案与要交的不一致", i+1))
		}
	}
	if err := d.press(askKeyEnter, true, func(s string) bool { return ok(s) }); err != nil {
		return err
	}
	if _, gone := d.t.waitFor(d.wait(), d.gone); !gone {
		return d.stop(wire.MenuReasonSubmitNotReached, "提交后面板没有消失")
	}
	return nil
}

// reviewAnswerHolds：核对页那一题的答案包含了要交的每个选项名和自己填写的内容（多选的连接符不同版本可能不同，只核包含）。
func reviewAnswerHolds(shown string, q wire.ConvQuestion, a wire.ConvAnswerPick) bool {
	n := askNorm(shown)
	for _, k := range a.Picks {
		if k < 0 || k >= len(q.Options) || !strings.Contains(n, askNorm(q.Options[k].Label)) {
			return false
		}
	}
	if t := normalizeMenuText(a.Text); t != "" && !strings.Contains(n, askNorm(textPrefix(t))) {
		return false
	}
	return true
}

// reviewAnswerHoldsModern：新版核对页的单选答案必须整项相同，避免「不同意」包含「同意」。
func reviewAnswerHoldsModern(shown string, q wire.ConvQuestion, a wire.ConvAnswerPick) bool {
	n := askNorm(shown)
	if n == "" {
		return false
	}
	if len(a.Picks) > 0 {
		if !q.Multi {
			if len(a.Picks) != 1 {
				return false
			}
			k := a.Picks[0]
			return k >= 0 && k < len(q.Options) && n == askNorm(q.Options[k].Label)
		}
		for _, k := range a.Picks {
			if k < 0 || k >= len(q.Options) || !strings.Contains(n, askNorm(q.Options[k].Label)) {
				return false
			}
		}
		if t := normalizeMenuText(a.Text); t != "" && !strings.Contains(n, askNorm(t)) {
			return false
		}
		return true
	}
	if t := normalizeMenuText(a.Text); t != "" {
		return n == askNorm(t)
	}
	return false
}

// discuss：在当前页移到「Chat about this」行回车。这一组问题作废，对话回到输入框；终态等记录里的 clarify 结果。
func (d *askDriver) discuss() error {
	var page = -1
	if _, ok := d.t.waitFor(d.wait(), func(s string) bool {
		for i := range d.qs {
			if d.onPage(s, i) {
				page = i
				return true
			}
		}
		return false
	}); !ok {
		return d.stop(wire.MenuReasonChanged, "屏幕不在这一组问题上")
	}
	chat := func(p askPanel) int { return p.rowOf(askRowChat) }
	if err := d.moveTo(page, chat); err != nil {
		return err
	}
	if err := d.press(askKeyEnter, true, func(s string) bool {
		p, ok := d.parse(s)
		return ok && p.pageMatches(d.vendor, d.qs, page) && p.cursor == chat(p) && p.cursor >= 0
	}); err != nil {
		return err
	}
	if _, ok := d.t.waitFor(d.wait(), d.gone); !ok {
		return d.stop(wire.MenuReasonSubmitNotReached, "面板没有消失")
	}
	return nil
}
