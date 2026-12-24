package daemon

import (
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 对话中途切换模型和思考深度。
//
// 骨架沿用送达事务（term_deliver_tx.go）：持送达锁与输入锁 → 暂存用户草稿 → 在 PTY 里替用户走一遍原生 `/model`
// 选择器（只对本会话生效）→ 屏幕确认回显 → 放回草稿 → 解锁。按键序列与屏幕措辞按家分派，见 switch_spec.go。
//
// 纪律（这几条是整个事务的命脉，改之前先读）：
//   - **每个键都等屏幕出现目标状态再按**，认不出屏幕就不按下一个键；
//   - 选择器里绝不按回车；回车只用于按下 `s` 后、本事务里新出现且已核对的「Switch model?」确认；
//   - `not_applied`（确认没换）要同时满足：按了 Esc、选择器已收、输入框回到原样、没有新的切换回显；
//     确认不了的一律 `unconfirmed`，不断言模型；
//   - 整个事务 30 秒封顶（从收到命令起算，含等可写）；单步读屏 5 秒封顶。

var (
	switchTxMax      = wire.SwitchTxMax
	switchStepMax    = wire.SwitchStepMax
	switchRecoverMax = 3 * time.Second        // 放弃（Esc）与收尾自己的预算，不占用事务的 30 秒
	switchSettle     = 120 * time.Millisecond // 读深度行之前，等屏幕稳定的间隔
	switchBottomWait = 700 * time.Millisecond // 光标键按下去这么久没动，就认为已经到头
	switchBarWait    = 1500 * time.Millisecond
	switchLockPoll   = 100 * time.Millisecond
	// 草稿欠着时定期检查；switchOwedMax 到期只告警，不解除未归还草稿的保护。
	switchOwedPoll = 400 * time.Millisecond
	switchOwedMax  = 10 * time.Minute
)

const (
	keyDown  = "\x1b[B"
	keyRight = "\x1b[C"
	keyEsc   = "\x1b"
)

// switchScreen 是某一刻的屏幕。
type switchScreen struct {
	raw   []byte
	lines []string
}

// switchDrive 是某一家的选择器流程交回的结果（在按下 `s` 并读到回显之前的部分）。
type switchDrive struct {
	echo          *switchEcho // 读到了这一次新出的切换回显
	outcome       string      // 没读到回显时：not_applied / unconfirmed
	reason        string
	effortSkipped bool // 请求了深度，但目标模型没有深度可调
	clearEffort   bool // 目标模型没有深度：快照里的深度清空
}

type switchTx struct {
	p               *ProcSupervisor
	ps              *ptySession
	vendor          string
	spec            switchSpec
	cmd             wire.SessionSwitchModel
	deadline        time.Time
	baseEchoes      []switchEcho
	barBefore       string
	targetDisplay   string
	confirmAnswered bool
	// stashed / draft：事务开始时把用户的草稿暂存了（claude ctrl+s）。claude 提交 `/model` 时会自己把暂存弹回输入框，
	// 所以放弃（Esc）之后输入框里是这份草稿而不是空——那是我们该看到的样子，不算「认不出」（2026-10-24 真机门实撞）。
	stashed bool
	draft   string
}

func (t *switchTx) screen() switchScreen {
	raw := t.ps.screenRaw()
	vis := splitVisibleLines(raw)
	lines := make([]string, len(vis))
	for i, l := range vis {
		lines[i] = l.text
	}
	return switchScreen{raw: raw, lines: lines}
}

func (t *switchTx) box(s switchScreen) (string, bool) { return tuiInputBox(t.vendor, s.raw) }

func (t *switchTx) press(key string) bool { return t.p.txWrite(t.ps, key) == nil }

// await 在 max 时限内（且不超过整个事务的上限）每 termLockPoll 读一次屏，等 pred 成立。
func (t *switchTx) await(max time.Duration, pred func(switchScreen) bool) (switchScreen, bool) {
	end := time.Now().Add(max)
	if t.deadline.Before(end) {
		end = t.deadline
	}
	return t.awaitUntil(end, pred)
}

func (t *switchTx) awaitUntil(end time.Time, pred func(switchScreen) bool) (switchScreen, bool) {
	for {
		s := t.screen()
		if pred(s) {
			return s, true
		}
		if !time.Now().Before(end) {
			return s, false
		}
		termSubmitSleep(termLockPoll)
	}
}

func (t *switchTx) pickerVisible(s switchScreen) bool {
	for _, l := range s.lines {
		low := strings.ToLower(l)
		if strings.Contains(low, claudePickerMarker) {
			return true
		}
	}
	_, confirming := parseClaudeSwitchConfirm(s.lines)
	return confirming
}

// openPicker：输入命令 → 等输入框回显恰为命令（且补全菜单首项就是它）→ 回车 → 等 picker 出现。
func (t *switchTx) openPicker(pickerUp func(switchScreen) bool) bool {
	if !t.press(t.spec.command) {
		return false
	}
	typed := func(s switchScreen) bool {
		box, ok := t.box(s)
		return ok && box == t.spec.command && (t.spec.slashMenuTop == nil || t.spec.slashMenuTop(s.lines))
	}
	if _, ok := t.await(switchStepMax, typed); !ok {
		return false
	}
	if !t.press("\r") {
		return false
	}
	_, ok := t.await(switchStepMax, pickerUp)
	return ok
}

func cursorRow(rows []switchPickerRow) *switchPickerRow {
	for i := range rows {
		if rows[i].cursor {
			return &rows[i]
		}
	}
	return nil
}

// moveCursor 把选择器光标移到满足 want 的那一行：每按一次上下键，都等光标行号变了再按下一次。
// 返回 found=目标行已被光标选中；ok=false 表示读不懂屏幕或按键没有响应（调用方放弃）。
func (t *switchTx) moveCursor(parse func([]string) ([]switchPickerRow, bool), want func(switchPickerRow) bool) (found, ok bool) {
	dir, flipped := 1, false
	// 同一个方向上一路按下去，光标回到这一趟已经到过的行 = 清单是循环的（claude 2.1.310 到底再按一下回到第一行），整圈都没有。
	sweep := map[int]bool{}
	for iter := 0; iter < 64; iter++ {
		s, got := t.await(switchStepMax, func(s switchScreen) bool {
			rows, ok := parse(s.lines)
			return ok && cursorRow(rows) != nil
		})
		if !got {
			return false, false
		}
		rows, _ := parse(s.lines)
		cur := cursorRow(rows)
		var target *switchPickerRow
		for i := range rows {
			if want(rows[i]) {
				target = &rows[i]
				break
			}
		}
		if target != nil {
			if target.number == cur.number {
				return true, true
			}
			key := keyDown
			if target.number < cur.number {
				key = keyUp
			}
			if !t.press(key) || !t.awaitCursorMove(parse, cur.number, switchStepMax) {
				return false, false
			}
			continue
		}
		// 目标不在屏上：先往下翻到底，再往上翻到顶，两头都没有才算没有。
		if sweep[cur.number] {
			return false, true
		}
		sweep[cur.number] = true
		key := keyDown
		if dir < 0 {
			key = keyUp
		}
		if !t.press(key) {
			return false, false
		}
		if !t.awaitCursorMove(parse, cur.number, switchBottomWait) {
			if flipped {
				return false, true
			}
			flipped, dir = true, -dir
			sweep = map[int]bool{}
		}
	}
	return false, false
}

func (t *switchTx) awaitCursorMove(parse func([]string) ([]switchPickerRow, bool), before int, max time.Duration) bool {
	_, ok := t.await(max, func(s switchScreen) bool {
		rows, ok := parse(s.lines)
		if !ok {
			return false
		}
		c := cursorRow(rows)
		return c != nil && c.number != before
	})
	return ok
}

// newEcho 取出这一次新出的那条切换回显：数量比事务开始时多，或最后一条与开始时的最后一条不同。
func (t *switchTx) newEcho(lines []string) (switchEcho, bool) {
	now := t.spec.echoes(lines)
	if len(now) == 0 {
		return switchEcho{}, false
	}
	last := now[len(now)-1]
	if len(now) > len(t.baseEchoes) || len(t.baseEchoes) > 0 && last != t.baseEchoes[len(t.baseEchoes)-1] {
		return last, true
	}
	return switchEcho{}, false
}

func (t *switchTx) awaitEcho() (switchEcho, bool) {
	var found switchEcho
	_, ok := t.await(switchStepMax, func(s switchScreen) bool {
		e, ok := t.newEcho(s.lines)
		if ok {
			found = e
		}
		return ok
	})
	return found, ok
}

func (t *switchTx) awaitEchoOrConfirm() (switchEcho, *switchConfirm, bool) {
	var echo switchEcho
	var confirm *switchConfirm
	_, ok := t.await(switchStepMax, func(s switchScreen) bool {
		if c, shown := parseClaudeSwitchConfirm(s.lines); shown {
			confirm = &c
			return true
		}
		var echoed bool
		echo, echoed = t.newEcho(s.lines)
		return echoed
	})
	return echo, confirm, ok
}

func (t *switchTx) answerConfirm(c switchConfirm) (switchEcho, bool) {
	target := t.cmd.Model
	model, mapped := claudeSwitchEchoModel(c.display)
	matches := mapped && model == target || claudeAliasMatchesEcho(target, c.display) || c.display == t.targetDisplay
	if t.confirmAnswered || !c.cursorYes || !matches {
		return switchEcho{}, false
	}
	current, shown := parseClaudeSwitchConfirm(t.screen().lines)
	if !shown || current != c || !time.Now().Before(t.deadline) || !t.press("\r") {
		return switchEcho{}, false
	}
	t.confirmAnswered = true
	return t.awaitEcho()
}

// abort 在还没按 `s` 之前放弃：按一次 Esc（codex 在深度屏上 Esc 是「回到模型列表」，屏上还是我们认得的选择器时最多补一次），
// 读屏确认选择器已收，输入框里若还停着我们敲进去的命令就退格删掉。
// 只有「选择器已收、输入框回到空、没有新的切换回显」才报 not_applied；确认不了的是 unconfirmed，之后不再按键。
func (t *switchTx) abort(reason string) (result switchDrive) {
	defer func() {
		if result.reason == "" {
			result.reason = reason
		}
	}()
	end := time.Now().Add(switchRecoverMax)
	if _, confirming := parseClaudeSwitchConfirm(t.screen().lines); confirming {
		return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed, reason: wire.SwitchReasonSwitchEchoMissing}
	}
	if !t.press(keyEsc) {
		return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
	}
	escs, lastEsc := 1, time.Now()
	var s switchScreen
	for {
		s = t.screen()
		if _, confirming := parseClaudeSwitchConfirm(s.lines); confirming {
			return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed, reason: wire.SwitchReasonSwitchEchoMissing}
		}
		if _, ok := t.box(s); ok && !t.pickerVisible(s) {
			break
		}
		if !time.Now().Before(end) {
			return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
		}
		if escs < 2 && t.pickerVisible(s) && time.Since(lastEsc) > 500*time.Millisecond {
			if !t.press(keyEsc) {
				return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
			}
			escs, lastEsc = escs+1, time.Now()
		}
		termSubmitSleep(termLockPoll)
	}
	if box, _ := t.box(s); box == squeezeSpaces(t.spec.command) {
		// 命令还没执行就放弃了：把它删掉。
		if !t.press(strings.Repeat("\x7f", utf8.RuneCountInString(t.spec.command))) {
			return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
		}
		if _, ok := t.awaitUntil(end, func(s switchScreen) bool { b, ok := t.box(s); return ok && b == "" }); !ok {
			return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
		}
		s = t.screen()
	}
	box, ok := t.box(s)
	if !ok || box != "" && !(t.stashed && box == t.draft) {
		return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
	}
	if _, echoed := t.newEcho(s.lines); echoed {
		return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed}
	}
	return switchDrive{outcome: wire.SwitchOutcomeNotApplied, reason: reason}
}

// ── claude ───────────────────────────────────────────────────────────────────

func claudePickerRows(lines []string) ([]switchPickerRow, bool) { return parseClaudePicker(lines) }

// settledEffort 等选择器里的深度行（或「不支持」行）出现并稳定下来。
// 光标刚换到另一行模型时，深度行要晚一拍才跟着变，读太早会读到上一个模型的档位。
func (t *switchTx) settledEffort() (level string, present, unsupported bool) {
	type state struct {
		level                  string
		present, unsupportedAt bool
	}
	var last state
	haveLast := false
	end := time.Now().Add(switchStepMax)
	if t.deadline.Before(end) {
		end = t.deadline
	}
	for {
		lv, pr, un := claudeEffortState(t.screen().lines)
		cur := state{lv, pr, un}
		if pr && haveLast && cur == last {
			return lv, pr, un
		}
		last, haveLast = cur, true
		if !time.Now().Before(end) {
			return lv, pr, un
		}
		termSubmitSleep(switchSettle)
	}
}

func driveClaudeSwitch(t *switchTx) switchDrive {
	if t.cmd.Model == "" && t.cmd.Effort != "" {
		// 只改深度直接执行已核实的原生命令，不依赖模型菜单的当前行。
		if !t.press(t.spec.command) {
			return t.abort(wire.SwitchReasonInputFailed)
		}
		if _, ok := t.await(switchStepMax, func(s switchScreen) bool {
			box, known := t.box(s)
			return known && box == squeezeSpaces(t.spec.command)
		}); !ok {
			return t.abort(wire.SwitchReasonCommandEchoMissing)
		}
		if !t.press("\r") {
			return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed, reason: wire.SwitchReasonInputFailed}
		}
		echo, ok := t.awaitEcho()
		if !ok {
			return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed, reason: wire.SwitchReasonSwitchEchoMissing}
		}
		return switchDrive{echo: &echo}
	}
	d := claudePickerPass(t)
	if d.echo == nil || d.echo.persisted || t.cmd.Effort == "" || d.echo.effort != "" || d.clearEffort || !time.Now().Before(t.deadline) {
		return d
	}
	// 第一遍收起选择器时 Claude 可能已弹回草稿。只暂存原稿，等输入框清空再打开 /model。
	screen := t.screen()
	box, known := t.box(screen)
	if !known || t.pickerVisible(screen) {
		return d
	}
	if box != "" {
		if !t.stashed || box != t.draft || !t.press(ttySpecFor(t.vendor).draftStashKey) {
			return d
		}
		if _, ok := t.await(switchStepMax, func(s switchScreen) bool { box, ok := t.box(s); return ok && box == "" }); !ok {
			return d
		}
	}
	t.baseEchoes = t.spec.echoes(screen.lines)
	retry := claudePickerPass(t)
	if retry.outcome == wire.SwitchOutcomeNotApplied {
		// 第一遍已读到切换回显，补深度失败不能报「确认没换」。
		retry.outcome = wire.SwitchOutcomeUnconfirmed
	}
	return retry
}

func claudePickerPass(t *switchTx) switchDrive {
	if !t.openPicker(func(s switchScreen) bool { _, ok := parseClaudePicker(s.lines); return ok }) {
		return t.abort(wire.SwitchReasonPickerUnavailable)
	}
	if t.cmd.Model != "" {
		found, ok := t.moveCursor(claudePickerRows, func(r switchPickerRow) bool {
			if r.value == "" || r.value != t.cmd.Model {
				return false
			}
			t.targetDisplay = r.display
			return true
		})
		if !ok {
			return t.abort(wire.SwitchReasonPickerUnavailable)
		}
		if !found {
			return t.abort(wire.SwitchReasonModelNotListed)
		}
	}
	var d switchDrive
	level, present, unsupported := t.settledEffort()
	if !present {
		return t.abort(wire.SwitchReasonEffortUnavailable)
	}
	switch {
	case unsupported:
		d.clearEffort = true
		d.effortSkipped = t.cmd.Effort != ""
	case t.cmd.Effort != "" && level != t.cmd.Effort:
		target := effortRank(t.cmd.Effort)
		if target < 0 {
			return t.abort(wire.SwitchReasonEffortNotListed)
		}
		for i := 0; level != t.cmd.Effort; i++ {
			cur := effortRank(level)
			if cur < 0 || i >= len(switchEffortOrder) {
				return t.abort(wire.SwitchReasonEffortUnavailable) // 档名认不出：不猜
			}
			key := keyRight
			if target < cur {
				key = keyLeft
			}
			before := level
			if !t.press(key) {
				return t.abort(wire.SwitchReasonPickerUnavailable)
			}
			next, moved := before, false
			end := time.Now().Add(switchStepMax)
			if t.deadline.Before(end) {
				end = t.deadline
			}
			if _, ok := t.awaitUntil(end, func(s switchScreen) bool {
				lv, pr, _ := claudeEffortState(s.lines)
				if pr && lv != before {
					next, moved = lv, true
				}
				return moved
			}); !ok {
				return t.abort(wire.SwitchReasonEffortNotListed) // 按到头还是没有这一档
			}
			level = next
		}
	}
	if !t.press("s") {
		return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed, reason: wire.SwitchReasonSwitchEchoMissing}
	}
	echo, confirm, ok := t.awaitEchoOrConfirm()
	if confirm != nil {
		echo, ok = t.answerConfirm(*confirm)
	}
	if !ok {
		return switchDrive{outcome: wire.SwitchOutcomeUnconfirmed, reason: wire.SwitchReasonSwitchEchoMissing}
	}
	d.echo = &echo
	return d
}

// ── 事务 ─────────────────────────────────────────────────────────────────────

// SwitchModel 执行 relay 下发的一次切换并把结果回给 relay（session.switch-result）。同一请求编号重发时原样回报上次的结果。
func (p *ProcSupervisor) SwitchModel(cmd wire.SessionSwitchModel) wire.SessionSwitchResult {
	// 见到 model.key.v1 时 cmd.Model 是规范键：先按目录还原成原生值，事务与读回比对全程用原生值；
	// 回执里的模型出口再换成键。目录里没有这个键就不动会话，回 model_not_listed。
	vendor, native := "", cmd
	if p.modelKeysOn() {
		var options []wire.ModelOption
		vendor, options = p.switchModelContext(cmd.SessionID)
		if cmd.Model != "" {
			model, ok := nativeOfKey(options, cmd.Model)
			if !ok {
				return p.finishSwitch(vendor, wire.SessionSwitchResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID,
					Outcome: wire.SwitchOutcomeNotApplied, Reason: wire.SwitchReasonModelNotListed})
			}
			native.Model = model
		}
	}
	res := p.runSwitch(native)
	if res.Outcome == "" {
		return res // 同一请求还在跑：它做完自己会回报
	}
	return p.finishSwitch(vendor, res)
}

// finishSwitch 把回执里的原生模型换成键，再回给 relay（session.switch-result）。
func (p *ProcSupervisor) finishSwitch(vendor string, res wire.SessionSwitchResult) wire.SessionSwitchResult {
	res = p.switchResultOut(vendor, res)
	if p.emit != nil {
		if frame, err := wire.NewFrame(wire.TypeSessionSwitchResult, res); err == nil {
			p.emit(frame)
		}
	}
	return res
}

func (p *ProcSupervisor) runSwitch(cmd wire.SessionSwitchModel) (res wire.SessionSwitchResult) {
	if ds := p.acpSessionFor(cmd.SessionID); ds != nil {
		return p.runDSHSwitch(cmd, ds)
	}
	// OpenCode 2.x 经插件桥换模型，不走屏幕驱动。
	if ps, _ := p.deliveryTarget(cmd.SessionID); ps != nil && ps.openCodeConv != nil {
		return p.switchOpenCodeModel(cmd, ps)
	}
	res = wire.SessionSwitchResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID}
	notApplied := func(reason string) wire.SessionSwitchResult {
		res.Outcome, res.Reason = wire.SwitchOutcomeNotApplied, reason
		return res
	}
	if cmd.SessionID == "" || cmd.RequestID == "" || cmd.Model == "" && cmd.Effort == "" ||
		cmd.Model != "" && !wire.ModelValueValid(cmd.Model) || cmd.Effort != "" && !wire.EffortValueValid(cmd.Effort) {
		return notApplied("")
	}

	p.switchMu.Lock()
	if done, ok := p.switchDone[cmd.SessionID]; ok && done.RequestID == cmd.RequestID {
		p.switchMu.Unlock()
		return done
	}
	if active, busy := p.switchActive[cmd.SessionID]; busy {
		p.switchMu.Unlock()
		if active == cmd.RequestID {
			return wire.SessionSwitchResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID}
		}
		return notApplied("")
	}
	if p.switchActive == nil {
		p.switchActive = map[string]string{}
	}
	p.switchActive[cmd.SessionID] = cmd.RequestID
	p.switchMu.Unlock()
	defer func() {
		p.switchMu.Lock()
		delete(p.switchActive, cmd.SessionID)
		if p.switchDone == nil {
			p.switchDone = map[string]wire.SessionSwitchResult{}
		}
		p.switchDone[cmd.SessionID] = res
		p.switchMu.Unlock()
	}()

	start := time.Now()
	deadline := start.Add(switchTxMax)
	ps, _ := p.deliveryTarget(cmd.SessionID)
	if ps == nil {
		return notApplied("")
	}
	// codex 走官方接口换模型（thread/settings/update），结论只认它广播回来的设置，不打 /model、不读屏。
	if cs := ps.codexProto.Load(); cs != nil {
		res = p.switchCodexProtoModel(cmd, cs)
		return res
	}
	p.mu.Lock()
	vendor := p.sessMeta[cmd.SessionID].vendor
	p.mu.Unlock()
	spec, ok := switchSpecFor(vendor)
	if !ok {
		return notApplied("")
	}
	if command := switchEffortCommand(wire.VendorOf(vendor)); command != "" && cmd.Model == "" && cmd.Effort != "" {
		spec.command = command + cmd.Effort
	}

	// 等待可写时不持送达锁：欠稿归还也要用这把锁。
	var snap inputSnap
	for {
		if !time.Now().Before(deadline) {
			return notApplied("")
		}
		if ps.deliveryMu.TryLock() {
			reason, current := p.deliveryWait(ps, vendor)
			if reason == "" {
				snap = current
				break
			}
			ps.deliveryMu.Unlock()
		}
		termSubmitSleep(switchLockPoll)
	}
	defer ps.deliveryMu.Unlock()
	// 3 输入锁（S4）：拿不到就不开始。
	if !ps.inputLock.acquire() {
		return notApplied("")
	}
	ps.outputHold.Store(true)
	v := wire.VendorOf(vendor)
	userStash := switchStashesDraft(v) && ps.claudeUserStash.Load()
	tx := &switchTx{p: p, ps: ps, vendor: vendor, spec: spec, cmd: cmd, deadline: deadline}
	stashed := false
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			p.finishDeliveryLock(ps, vendor, &deliveryLockLog{Instance: ps.instanceID(), Phase: lockPhaseLocked})
		}
	}
	defer unlock()
	guard := snapshotAgentConfig(vendor)
	if !guard.complete() {
		// 备份不完整（文件太大 / 读不出来 / 目录读不了）：万一选择器把设置存成默认，原先的配置就还原不了。一个键都不按。
		p.log.Warn("session.switch-model 停手：配置备份不完整", zap.String("session", cmd.SessionID), zap.String("request", cmd.RequestID),
			zap.Strings("unprotected", guard.unprotected), zap.Bool("unreadable", guard.unreadable))
		return notApplied(wire.SwitchReasonConfigUnprotected)
	}

	// 4 暂存草稿：非空才按（同送达事务）。
	if snap.box != "" {
		if !tx.press(ttySpecFor(vendor).draftStashKey) {
			return notApplied("")
		}
		if _, ok := tx.await(switchStepMax, func(s switchScreen) bool { b, ok := tx.box(s); return ok && b == "" }); !ok {
			return notApplied("")
		}
		stashed = true
		tx.stashed, tx.draft = true, snap.box
		if switchStashesDraft(v) {
			ps.claudeUserStash.Store(true)
		}
	}

	// 5 走选择器。
	s0 := tx.screen()
	tx.baseEchoes = spec.echoes(s0.lines)
	tx.barBefore = claudeBarMode(s0.lines)
	approval := &switchApproval{cmd: cmd, barBefore: tx.barBefore}
	ps.switchApproval.Store(approval)
	drive := spec.drive(tx)

	// 6 结果。
	settled := drive.echo != nil
	if drive.echo != nil {
		p.applySwitchEcho(tx, &res, drive, guard)
	} else {
		res.Outcome, res.Reason = drive.outcome, drive.reason
		if res.Outcome == "" {
			res.Outcome = wire.SwitchOutcomeUnconfirmed
		}
		settled = res.Outcome == wire.SwitchOutcomeNotApplied
	}
	// /effort 会保存默认档位；即便回显没读到，也要收回这次操作留下的配置副作用。
	if switchEffortPersists(v) && cmd.Model == "" && cmd.Effort != "" {
		res.PersistedReverted = guard.restore() || res.PersistedReverted
	}

	// 即时判定已有定论后不再接收迟到降级：后续原生 /model 不属于这次请求。
	if res.Outcome != wire.SwitchOutcomeUnconfirmed {
		ps.switchApproval.CompareAndSwap(approval, nil)
	}

	// 7 放回草稿。屏幕不明（unconfirmed）时不再按任何键——屏幕上可能是原生确认框，按键会替用户答了它。
	// 草稿记成「欠着」：等屏幕又能写了（确认框答完）再放回，期间别的送达事务不写（deliveryWait），免得被下一次暂存盖掉。
	restored := false
	if res.Outcome != wire.SwitchOutcomeUnconfirmed || drive.echo != nil {
		restored = tx.restoreDraft(snap, stashed, userStash)
	}
	if !restored && (stashed || userStash) {
		owed := &switchOwedDraft{snap: snap, stashed: stashed, userStash: userStash, approval: approval}
		ps.owedDraft.Store(owed)
		go p.settleOwedDraft(ps, vendor, spec, owed, switchOwedPoll, switchOwedMax)
	}
	unlock()
	p.log.Info("session.switch-model 结束", zap.String("session", cmd.SessionID), zap.String("request", cmd.RequestID),
		zap.String("outcome", res.Outcome), zap.String("reason", res.Reason), zap.Bool("settled", settled), zap.Duration("took", time.Since(start)))
	return res
}

// applySwitchEcho 在读到新回显后收尾：核对模型、还原配置、读底栏、上报快照、更新恢复记录。
func (p *ProcSupervisor) applySwitchEcho(tx *switchTx, res *wire.SessionSwitchResult, d switchDrive, guard *agentConfigGuard) {
	echo := *d.echo
	spec, cmd := tx.spec, tx.cmd
	// 回显表明被存成了这台电脑的默认设置：整文件还原并如实告知。
	if !spec.sessionOnlyEcho(echo) {
		res.PersistedReverted = guard.restore()
	}
	model, mapped := spec.snapshotModel(echo)
	if mapped {
		res.Model = model
	}
	if wire.ConcreteEffortValue(echo.effort) {
		res.Effort = echo.effort
	}
	// 屏上换成的不是请求的模型（光标没落在目标行）：照实更新快照，但不断言「换上了目标」。
	mismatch := false
	if cmd.Model != "" {
		if mapped {
			mismatch = model != cmd.Model
		} else if valueFor := switchEchoValue(wire.VendorOf(tx.vendor)); valueFor != nil {
			if v, ok := valueFor(echo.display); ok {
				mismatch = v != cmd.Model
			}
		}
		// 选择器列的是别名（`Sonnet`、`Opus`），回显写的是带版本号的展示名（`Sonnet 5.5`）：同一个系列就是选对了行，
		// 不能因为取值写法不同就判成「换到了别的模型」。
		if alias := switchEchoAlias(wire.VendorOf(tx.vendor)); mismatch && alias != nil && alias(cmd.Model, echo.display) {
			mismatch = false
		}
	}
	clear := d.clearEffort || mapped && res.Effort == "" && wire.ModelWithoutEffort(tx.vendor, model)
	res.ClearEffort = clear
	// 请求了什么就必须读回什么（评审必改 4）：请求带了深度，回显里却没有、或认不出深度，就不能报「已换上」——
	// 那一项没读回来，如实报没能确认；目标模型本来没有深度可调才是「没生效」（partial）。
	effortUnread := cmd.Effort != "" && res.Effort == "" && !clear
	switch {
	case mismatch:
		res.Outcome = wire.SwitchOutcomeUnconfirmed
	case cmd.Effort != "" && (d.effortSkipped || res.Effort != "" && res.Effort != cmd.Effort || res.Effort == "" && clear):
		res.Outcome = wire.SwitchOutcomePartial
	case effortUnread:
		res.Outcome = wire.SwitchOutcomeUnconfirmed
	default:
		res.Outcome = wire.SwitchOutcomeApplied
	}
	// 底栏：切换前是「自动」，换后落成手动。底栏晚一拍才变，等一小会儿。
	if tx.barBefore == "auto" {
		s, _ := tx.await(switchBarWait, func(s switchScreen) bool { m := claudeBarMode(s.lines); return m == "unavailable" || m == "manual" })
		if m := claudeBarMode(s.lines); m == "unavailable" || m == "manual" {
			res.ApprovalDowngraded = true
		}
	}
	now := time.Now().UTC()
	reportModel := ""
	if mapped {
		reportModel = model
	}
	p.changeSessionOptionsClear(cmd.SessionID, reportModel, res.Effort, "user_switch", now, clear && mapped)
	if res.Outcome == wire.SwitchOutcomeApplied || res.Outcome == wire.SwitchOutcomePartial || mismatch || effortUnread && mapped {
		resumeModel := cmd.Model
		if mapped {
			resumeModel = model
		}
		if mismatch && !mapped {
			resumeModel = ""
		}
		p.persistSwitchedOptions(cmd.SessionID, resumeModel, res.Effort, clear)
	}
}

// restoreDraft 把暂存的用户草稿放回输入框（只在屏幕是「选择器已收、输入框认得出」时按键）。
func (t *switchTx) restoreDraft(snap inputSnap, stashed, userStash bool) bool {
	if !stashed && !userStash {
		return true
	}
	s := t.screen()
	if t.pickerVisible(s) {
		return false
	}
	box, ok := t.box(s)
	if !ok {
		return false
	}
	end := time.Now().Add(switchRecoverMax)
	hasDraft := func(s switchScreen) bool { b, ok := t.box(s); return ok && b == snap.box }
	if switchStashesDraft(wire.VendorOf(t.vendor)) {
		if stashed && box != snap.box {
			// 答框后用户已输入新字时，不能用 ctrl+s 顶掉原稿。保留欠稿与暂存标记。
			if box != "" || !t.press(keyCtrlS) {
				return false
			}
			if _, ok := t.awaitUntil(end, hasDraft); !ok {
				return false
			}
		} else if !stashed && userStash && box != "" {
			if !t.press(keyCtrlS) {
				return false
			}
			if _, ok := t.awaitUntil(end, hasDraft); !ok {
				return false
			}
		}
		if !hasDraft(t.screen()) {
			return false
		}
		t.ps.claudeUserStash.Store(userStash)
		return true
	}
	return false
}

// switchOwedDraft 是没能确认的那次换模型欠着没放回的草稿。
type switchOwedDraft struct {
	approval  *switchApproval // 欠稿只使用所属切换的提示上下文，不借用后续请求
	snap      inputSnap
	stashed   bool
	userStash bool
}

// settleOwedDraft 只在读回核对成功后清欠稿。超过等待预算只告警，保留稿件和暂存保护，继续等可写。
func (p *ProcSupervisor) settleOwedDraft(ps *ptySession, vendor string, spec switchSpec, owed *switchOwedDraft, poll, max time.Duration) {
	deadline := time.Now().Add(max)
	warned := false
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(poll): // poll-ok: 原生确认框作答与输入框可写没有可订阅事件；会话结束或上下文取消即退出
		}
		if cur, _ := p.deliveryTarget(ps.sessionID); cur != ps {
			ps.owedDraft.CompareAndSwap(owed, nil) // PTY 实例已结束，没有后续事务会覆盖它的暂存
			return
		}
		if ps.owedDraft.Load() != owed {
			return
		}
		if ps.deliveryMu.TryLock() {
			restored := p.tryRestoreOwedDraft(ps, vendor, spec, owed)
			if restored {
				ps.owedDraft.CompareAndSwap(owed, nil)
			}
			ps.deliveryMu.Unlock()
			if restored {
				return
			}
		}
		if !warned && !time.Now().Before(deadline) {
			warned = true
			p.log.Warn("session.switch-model：草稿尚未核对归还，保留暂存保护并继续等待", zap.String("session", ps.sessionID))
		}
	}
}

func (p *ProcSupervisor) tryRestoreOwedDraft(ps *ptySession, vendor string, spec switchSpec, owed *switchOwedDraft) bool {
	if p.deliveryBlocked(ps) || ps.startingUpNow(vendor) {
		return false
	}
	if snap := p.probeInput(ps, vendor); !snap.recognized {
		return false
	}
	tx := &switchTx{p: p, ps: ps, vendor: vendor, spec: spec, deadline: time.Now().Add(switchRecoverMax), stashed: owed.stashed, draft: owed.snap.box}
	if tx.pickerVisible(tx.screen()) || !ps.inputLock.acquire() {
		return false
	}
	ps.outputHold.Store(true)
	defer p.finishDeliveryLock(ps, vendor, &deliveryLockLog{Instance: ps.instanceID(), Phase: lockPhaseLocked})
	p.reportSwitchApproval(ps, vendor, owed.approval)
	return tx.restoreDraft(owed.snap, owed.stashed, owed.userStash)
}

// switchApproval 保留本次切换前的底栏，迟到回显和欠稿归还不能用切换后的底栏充当前值。
type switchApproval struct {
	cmd       wire.SessionSwitchModel
	barBefore string
}

func (p *ProcSupervisor) reportSwitchApproval(ps *ptySession, vendor string, before *switchApproval) {
	if before == nil || before.barBefore != "auto" || ps.switchApproval.Load() != before {
		return
	}
	p.switchMu.Lock()
	res, ok := p.switchDone[ps.sessionID]
	p.switchMu.Unlock()
	if !ok || res.RequestID != before.cmd.RequestID || res.ApprovalDowngraded {
		return
	}
	tx := &switchTx{p: p, ps: ps, vendor: vendor}
	s, _ := tx.awaitUntil(time.Now().Add(switchBarWait), func(s switchScreen) bool {
		mode := claudeBarMode(s.lines)
		return mode == "manual" || mode == "unavailable"
	})
	mode := claudeBarMode(s.lines)
	if mode != "manual" && mode != "unavailable" {
		return
	}
	p.switchMu.Lock()
	res, ok = p.switchDone[ps.sessionID]
	if !ok || res.RequestID != before.cmd.RequestID || res.ApprovalDowngraded || ps.switchApproval.Load() != before {
		p.switchMu.Unlock()
		return
	}
	res.ApprovalDowngraded = true
	p.switchDone[ps.sessionID] = res
	p.switchMu.Unlock()
	if p.emit != nil {
		if f, err := wire.NewFrame(wire.TypeSessionSwitchResult, res); err == nil {
			p.emit(f)
		}
	}
}
