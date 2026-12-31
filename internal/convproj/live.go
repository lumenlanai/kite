package convproj

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── 进行中层────────────────────────────────────────────────────
//
// 正式层只来自原生记录；进行中层只描述当前开着的这一轮里「已经开始、记录里还没有」的工具：
//   - Claude：执行钩子（PreToolUse / PostToolUse / PostToolUseFailure）经 ObserveTool 喂入，
//     编号与正式层相同（<sessionId>:<tool_use_id>）；
//   - Codex：来自 rollout 里实时写的调用行与调用输出，按调用 / 后台命令 / 脚本单元三种单位补位。
//
// 正式行 upsert 与进行中层的整份替换在同一把锁、同一个 rev、同一帧里发出（flushLocked），网页不去重。

const (
	liveStageMax     = 64   // 无开着的轮时暂存的钩子信号上限
	liveStageTTL     = 30e3 // 暂存信号的存活（毫秒）
	liveTurnSlack    = 2e3  // 一轮开起来后，观测时刻不早于「该轮开始 − 2 s」的暂存信号才放进来
	LivePublishDelay = 150  // Claude 新条目延迟发布，盖住 PermissionRequest 比 PreToolUse 晚到的那几十毫秒
	liveClaudeDefer  = 2e3  // Claude 正式态落后于进行中态时最长暂缓（毫秒）
	liveCodexDefer   = 300  // Codex 同上
	liveCardWindow   = 300  // Codex 批准卡只藏「卡开出前这么久之内新开」的调用
	livePermMax      = 16   // 暂存的 PermissionRequest 上限
	livePermTTL      = 10e3
)

// 钩子事件名。
const (
	ToolPre        = "PreToolUse"
	ToolPost       = "PostToolUse"
	ToolPostFail   = "PostToolUseFailure"
	ToolPermission = "PermissionRequest"
)

// ToolInput 是工具入参里与正式层同口径的摘要字段（其余字段 daemon 一侧不取）。
type ToolInput struct {
	Command      string `json:"command,omitempty"`
	Description  string `json:"description,omitempty"`
	FilePath     string `json:"file_path,omitempty"`
	NotebookPath string `json:"notebook_path,omitempty"`
	Pattern      string `json:"pattern,omitempty"`
	Path         string `json:"path,omitempty"`
	URL          string `json:"url,omitempty"`
	Query        string `json:"query,omitempty"`
}

// ToolSignal 是一次 Claude 执行钩子。ObservedAt 是钩子进程启动的时刻（毫秒）。
type ToolSignal struct {
	Event      string    `json:"event"`
	ToolUseID  string    `json:"toolUseId,omitempty"` // PermissionRequest 不带
	ToolName   string    `json:"toolName,omitempty"`
	Input      ToolInput `json:"input"`
	DurationMs int64     `json:"durationMs,omitempty"`
	ObservedAt int64     `json:"observedAt"`
	PromptID   string    `json:"promptId,omitempty"`
	// StopLoop 是工具入参里的 stop:true（ScheduleWakeup 的「结束循环」）：这次调用不会再挂新的唤醒。
	StopLoop bool `json:"stopLoop,omitempty"`
}

// Line 是 FeedBatch 的一行记录。Data 必须是调用方自己的拷贝（暂缓的行会跨次保留）。
// Slim 非 nil 表示读取器把这一行瘦身过（超长字符串被换空或截短），Off/End 仍是原行的偏移。
type Line struct {
	Data     []byte
	Off, End int64
	Ordinal  int64
	Anchor   string
	Slim     *Slim
}

// Slim 是一行超长记录被瘦身的统计。
type Slim struct {
	Orig        int64
	Binary      int
	BinaryBytes int64
	Text        int
	TextBytes   int64
	TextKeys    []string // 最多 4 个，只进日志
	RecordType  string
}

// Drop 是一行整条没能交给投影（瘦身后仍超限，或不是合法的 JSON 对象）。
type Drop struct {
	Orig       int64
	RecordType string
	Reason     string // too_large / invalid
}

type liveEntry struct {
	item      wire.ConvItem
	publishAt int64 // 此前不发布
	// Codex 批准卡只藏「卡开出前一小会儿新开、且命令原文与卡一致」的行。
	hideCmd  string
	openedAt int64
}

type permReq struct {
	sig ToolSignal
}

type codexCall struct {
	unit     string // 进行中条目编号
	openedAt int64
	cmd      string
	isExec   bool
	waitCell int64 // wait 调用等的脚本单元
}

type liveState struct {
	entries    map[string]*liveEntry
	seenFormal map[string]struct{} // Claude：曾在正式层出现过的条目编号（含被 fork 撤回的）
	staged     []ToolSignal
	perms      []permReq
	// 待批准编号集合：卡就是这些动作此刻的样子，不显示为执行中。
	awaiting map[string]struct{}
	// 宽限到点记「已处理」的卡：动作编号 → 卡编号；记录后来给出拒绝结果时改为「已拒绝」。
	graced map[string]string
	// 进行中条目被正式行接手：条目编号 → 正式条目编号（同一帧里按它排先后，flushLocked 用）。
	counterpart map[string]string

	now         int64 // 最近见到的时钟（毫秒）；发布与否只看它，保证快照与已发的帧一致
	outputSince int64
	outputSrc   string
	deferSince  int64

	emitted wire.ConvLive // 最近一次发出去的进行中层

	// Codex
	calls map[string]*codexCall
	procs map[int64]string
	cells map[int64]string
	card  *liveCard
}

type liveCard struct {
	menuID string
	at     int64
	cmd    string
}

func newLiveState() liveState {
	return liveState{
		entries:     map[string]*liveEntry{},
		seenFormal:  map[string]struct{}{},
		awaiting:    map[string]struct{}{},
		graced:      map[string]string{},
		counterpart: map[string]string{},
		calls:       map[string]*codexCall{},
		procs:       map[int64]string{},
		cells:       map[int64]string{},
		emitted:     wire.ConvLive{Actions: []wire.ConvItem{}},
	}
}

func (l *liveState) bump(now int64) {
	if now > l.now {
		l.now = now
	}
}

// ── 公共入口 ──────────────────────────────────────────────────────────────────

// ObserveTool 喂一条 Claude 执行钩子。其它智能体没有这类钩子，忽略。
func (p *Projection) ObserveTool(sig ToolSignal) {
	p.mu.Lock()
	if p.opt.Vendor == VendorClaude && p.impl != nil && p.degraded == nil {
		p.observeToolLocked(sig)
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// LiveTick 推进进行中层的时钟：延迟发布的条目到点才露面。daemon 在每个钩子后按 LivePublishDelay 补一次。
func (p *Projection) LiveTick(now int64) {
	p.mu.Lock()
	p.live.bump(now)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// WaitingOpen 这张等待卡是否还开着。
func (p *Projection) WaitingOpen(menuID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	card := p.st.get(p.waitingID(menuID))
	return card != nil && card.State == wire.ConvWaitOpen
}

// DropWaiting 整张撤回一张开着的等待卡，不留结论。
func (p *Projection) DropWaiting(menuID string) {
	p.mu.Lock()
	id := p.waitingID(menuID)
	if card := p.st.get(id); card != nil && card.State == wire.ConvWaitOpen {
		if card.ActionID != "" {
			p.clearAwaitingLocked(card.ActionID)
		}
		p.st.retract(id)
		p.live.dropCard(menuID)
	}
	delete(p.openWaits, id)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// CloseAnsweredWaiting 把一张开着的卡收成「已回答」。认到了动作的记下来：记录随后给出拒绝结果时改正一次。
func (p *Projection) CloseAnsweredWaiting(menuID string) {
	p.mu.Lock()
	id := p.waitingID(menuID)
	if card := p.st.get(id); card != nil && card.State == wire.ConvWaitOpen {
		it := *card
		it.State, it.Answer = wire.ConvWaitAnswered, ""
		if it.ActionID != "" {
			p.live.graced[it.ActionID] = id
		}
		p.st.put(it)
		if it.ActionID != "" {
			p.clearAwaitingLocked(it.ActionID)
		}
		p.live.dropCard(menuID)
	}
	delete(p.openWaits, id)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// MenuGone 确认菜单从屏幕上消失（进入宽限）：这张卡认领的动作不再算「等批准」，按真实状态显示。
func (p *Projection) MenuGone(menuID string) {
	p.mu.Lock()
	p.menuGoneLocked(menuID)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

func (p *Projection) menuGoneLocked(menuID string) {
	if card := p.st.get(p.id("wait:" + menuID)); card != nil && card.State == wire.ConvWaitOpen {
		if card.ActionID != "" {
			p.clearAwaitingLocked(card.ActionID)
		}
		p.live.dropCard(menuID)
	}
}

// SetWaitingAutoDeny 只给仍开着的等待卡补自动拒绝时刻；已收起的不动。
func (p *Projection) SetWaitingAutoDeny(menuID string, at int64) {
	p.mu.Lock()
	if card := p.st.get(p.waitingID(menuID)); card != nil && card.State == wire.ConvWaitOpen {
		it := *card
		it.AutoDenyAt = at
		p.st.put(it)
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// MenuBack 菜单再次被认出（屏幕一时认不出造成的误判消失）：重新算「等批准」。
func (p *Projection) MenuBack(menuID string) {
	p.mu.Lock()
	p.menuBackLocked(menuID)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

func (p *Projection) menuBackLocked(menuID string) {
	if card := p.st.get(p.id("wait:" + menuID)); card != nil && card.State == wire.ConvWaitOpen && card.WaitKind == wire.ConvWaitApproval {
		if card.ActionID != "" {
			p.markAwaitingLocked(card.ActionID)
		}
		p.live.holdCard(p, card)
	}
}

// SupersedeWaiting 新框顶掉了旧框。两张卡认的是同一个动作、或只是同一框换了编号（redrawn），旧卡撤掉，
// 不留两张开着的；旧的是「到终端处理」的提示也撤掉。否则旧框是答完了才让出位置：认领了动作的卡等记录给结果，
// 没有动作的工具卡按已回答收。判重和收卡在同一次加锁里做完：记录线程随时可能让旧卡认领到动作。
func (p *Projection) SupersedeWaiting(oldID, newID string, redrawn bool) {
	p.mu.Lock()
	old, next := p.st.get(p.id("wait:"+oldID)), p.st.get(p.id("wait:"+newID))
	if redrawn || strings.HasSuffix(oldID, ManualWaitSuffix) ||
		old != nil && next != nil && old.ActionID != "" && old.ActionID == next.ActionID {
		p.resolveWaitingLocked(oldID, wire.ConvWaitWithdrawn, "")
		p.menuBackLocked(newID) // 收旧卡会顺手清掉同一个动作的「等批准」
	} else {
		p.menuGoneLocked(oldID)
		p.expireWaitGraceLocked(oldID)
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// ExpireWaitGrace 菜单消失满宽限。审批卡只由原生结果落定；菜单消失不能区分批准与拒绝。
// 其它菜单仍按动作是否执行收束。
// 返回最终记成了什么。
func (p *Projection) ExpireWaitGrace(menuID string) string {
	p.mu.Lock()
	state := p.expireWaitGraceLocked(menuID)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return state
}

func (p *Projection) expireWaitGraceLocked(menuID string) string {
	state := wire.ConvWaitWithdrawn
	wid := p.id("wait:" + menuID)
	if cur := p.st.get(wid); cur != nil && cur.State == wire.ConvWaitOpen {
		it := *cur
		// 认不到动作的工具卡等不到结果：框消失就按已回答收。
		if it.WaitKind == wire.ConvWaitApproval && it.Tool != "" && it.ActionID == "" {
			state, it.State = wire.ConvWaitAnswered, wire.ConvWaitAnswered
			p.st.put(it)
		} else if it.WaitKind == wire.ConvWaitApproval {
			state = wire.ConvWaitOpen
		} else {
			if it.ActionID != "" && p.actionRunningLocked(it.ActionID) {
				state = wire.ConvWaitAnswered
				p.live.graced[it.ActionID] = wid
			}
			it.State, it.Answer = state, ""
			p.st.put(it)
		}
		if it.ActionID != "" {
			p.clearAwaitingLocked(it.ActionID)
		}
	}
	if state != wire.ConvWaitOpen {
		delete(p.openWaits, wid)
	}
	p.live.dropCard(menuID)
	return state
}

// actionRunningLocked：动作还没结束——正式行 running 且无结果，或进行中条目还在跑（Pre 到了、Post 没到）。
func (p *Projection) actionRunningLocked(id string) bool {
	if it := p.st.get(id); it != nil && it.Kind == wire.ConvKindAction && it.State == wire.ConvActionRunning && it.Result == nil {
		return true
	}
	e := p.live.entries[id]
	return e != nil && e.item.State == wire.ConvActionRunning
}

// ── 视图与收尾 ────────────────────────────────────────────────────────────────

func (p *Projection) liveViewLocked() wire.ConvLive {
	v := wire.ConvLive{Actions: []wire.ConvItem{}}
	if !p.turnOpen {
		return v
	}
	v.TurnID = p.turnID
	if p.opt.Vendor == VendorClaude && p.nativeQueued > 0 {
		v.Queue = &wire.ConvQueue{Count: p.nativeQueued}
	}
	v.OutputSince, v.OutputSource = p.live.outputSince, p.live.outputSrc
	for id, e := range p.live.entries {
		if e.item.Turn != p.turnID || p.live.now < e.publishAt {
			continue
		}
		if _, wait := p.live.awaiting[id]; wait {
			continue
		}
		if p.live.hidden(e) {
			continue
		}
		v.Actions = append(v.Actions, e.item)
	}
	sort.Slice(v.Actions, func(i, j int) bool {
		a, b := v.Actions[i], v.Actions[j]
		if a.StartedAt != b.StartedAt {
			return a.StartedAt < b.StartedAt
		}
		return a.ID < b.ID
	})
	return v
}

func (l *liveState) hidden(e *liveEntry) bool {
	c := l.card
	return c != nil && e.hideCmd != "" && e.hideCmd == c.cmd && e.openedAt >= c.at-liveCardWindow && e.openedAt <= c.at
}

func liveSame(a, b wire.ConvLive) bool {
	return a.TurnID == b.TurnID && reflect.DeepEqual(a.Actions, b.Actions) && reflect.DeepEqual(a.Queue, b.Queue)
}

func copyLive(v wire.ConvLive) *wire.ConvLive {
	c := v
	c.Actions = append([]wire.ConvItem{}, v.Actions...)
	return &c
}

// flushLocked 把本次加锁期间的变化收成帧：每个被碰过的条目按最终态发一帧，进行中层的变化挂在引起它的那一帧上
// （同帧同 rev，I2）；没有条目变化而进行中层变了，发 Op=live 的单独一帧。
func (p *Projection) flushLocked() []wire.ConvDelta {
	ops := p.st.takePending()
	final := p.liveViewLocked()
	prev := p.live.emitted
	p.live.emitted = final
	cp := p.live.counterpart
	p.live.counterpart = map[string]string{}
	changed := !liveSame(prev, final)
	compactChanged := !reflect.DeepEqual(p.idleCompactEmitted, p.idleCompacting)
	p.idleCompactEmitted = p.idleCompacting
	if len(ops) == 0 && !changed && !compactChanged {
		return nil
	}
	s := p.st
	var out []wire.ConvDelta
	emit := func(d wire.ConvDelta) {
		s.rev++
		d.SessionID, d.Epoch, d.Rev = s.sessionID, s.epoch, s.rev
		s.noteEmit(d)
		if !s.muted {
			out = append(out, d)
		}
	}
	if len(ops) == 0 {
		if changed {
			emit(wire.ConvDelta{Op: wire.ConvOpLive, Live: copyLive(final)})
		}
		if compactChanged {
			emit(wire.ConvDelta{Op: wire.ConvOpCompacting, Compacting: p.idleCompacting})
		}
		return out
	}
	// 退出进行中层的条目，随它的正式行（或最先的一帧）一起消失：任何一帧里同一编号都不同时在两层。
	finalSet := map[string]struct{}{}
	for _, a := range final.Actions {
		finalSet[a.ID] = struct{}{}
	}
	opIdx := map[string]int{}
	for k, op := range ops {
		opIdx[op.id] = k
	}
	retireAt := map[string]int{}
	for _, a := range prev.Actions {
		if _, keep := finalSet[a.ID]; keep {
			continue
		}
		formal := a.ID
		if c, ok := cp[a.ID]; ok {
			formal = c
		}
		retireAt[a.ID] = opIdx[formal] // 对不上正式行的退到第一帧
	}
	cur := prev
	for k, op := range ops {
		view := final
		if k < len(ops)-1 {
			view = wire.ConvLive{TurnID: final.TurnID, Queue: final.Queue, OutputSince: final.OutputSince, OutputSource: final.OutputSource, Actions: append([]wire.ConvItem{}, final.Actions...)}
			for _, a := range prev.Actions {
				if r, gone := retireAt[a.ID]; gone && r > k {
					view.Actions = append(view.Actions, a)
				}
			}
			sort.Slice(view.Actions, func(i, j int) bool {
				a, b := view.Actions[i], view.Actions[j]
				if a.StartedAt != b.StartedAt {
					return a.StartedAt < b.StartedAt
				}
				return a.ID < b.ID
			})
		}
		d := wire.ConvDelta{}
		if op.retire {
			d.Op, d.ID = wire.ConvOpRetract, op.id
		} else {
			d.Op, d.Item = wire.ConvOpUpsert, op.item
		}
		if !liveSame(cur, view) {
			d.Live = copyLive(view)
			cur = view
		}
		emit(d)
	}
	if compactChanged {
		emit(wire.ConvDelta{Op: wire.ConvOpCompacting, Compacting: p.idleCompacting})
	}
	return out
}

// ── 钩子信号（Claude）─────────────────────────────────────────────────────────

func claudeToolInput(in ToolInput) claudeSummaryInput {
	return claudeSummaryInput(in)
}

func (p *Projection) observeToolLocked(sig ToolSignal) {
	p.live.bump(sig.ObservedAt)
	if sig.ToolName == "AskUserQuestion" {
		return // 提问本身就是一张等待卡（I11b）
	}
	if sig.Event == ToolPermission {
		p.permissionLocked(sig)
		return
	}
	if sig.ToolUseID == "" {
		return
	}
	switch sig.Event {
	case ToolPre, ToolPost, ToolPostFail:
		p.clearCompactingOnActivityLocked(sig.ObservedAt)
	default:
		return
	}
	id := p.id(sig.ToolUseID)
	if _, formal := p.live.seenFormal[id]; formal {
		// 记录里已经有这一条了：结束钩子只更新进行中状态，审批结局仍等原生结果。
		if sig.Event != ToolPre {
			p.toolEndedLocked(id, sig.ObservedAt)
		}
		return
	}
	if !p.turnOpen {
		p.stageLocked(sig)
		return
	}
	if sig.ObservedAt < p.turnStart-liveTurnSlack {
		return // 上一轮的尾巴
	}
	p.applyToolLocked(id, sig)
}

func (p *Projection) stageLocked(sig ToolSignal) {
	l := &p.live
	kept := l.staged[:0]
	for _, s := range l.staged {
		if sig.ObservedAt-s.ObservedAt <= liveStageTTL {
			kept = append(kept, s)
		}
	}
	l.staged = append(kept, sig)
	if len(l.staged) > liveStageMax {
		l.staged = l.staged[len(l.staged)-liveStageMax:]
	}
}

// replayStagedLocked 一轮开起来：把暂存的信号放进来（观测时刻太早的丢掉）。
func (p *Projection) replayStagedLocked() {
	staged := p.live.staged
	p.live.staged = nil
	for _, sig := range staged {
		if sig.ObservedAt < p.turnStart-liveTurnSlack {
			continue
		}
		id := p.id(sig.ToolUseID)
		if _, formal := p.live.seenFormal[id]; formal {
			continue
		}
		p.applyToolLocked(id, sig)
	}
}

func (p *Projection) applyToolLocked(id string, sig ToolSignal) {
	l := &p.live
	e := l.entries[id]
	switch sig.Event {
	case ToolPre:
		if e != nil {
			return
		}
		e = p.newToolEntry(id, sig, sig.ObservedAt)
		e.publishAt = sig.ObservedAt + LivePublishDelay
		l.entries[id] = e
		p.claimPermLocked(id, e)
	case ToolPost, ToolPostFail:
		state := wire.ConvActionDone
		if sig.Event == ToolPostFail {
			state = wire.ConvActionFailed
		}
		if e == nil {
			start := sig.ObservedAt - sig.DurationMs
			if start <= 0 {
				start = sig.ObservedAt
			}
			e = p.newToolEntry(id, sig, start)
			l.entries[id] = e
		}
		e.item.State, e.item.EndedAt = state, sig.ObservedAt
		e.publishAt = 0
		p.toolEndedLocked(id, sig.ObservedAt)
	}
}

func (p *Projection) newToolEntry(id string, sig ToolSignal, startedAt int64) *liveEntry {
	return &liveEntry{item: wire.ConvItem{
		ID: id, Kind: wire.ConvKindAction, Turn: p.turnID, At: startedAt, StartedAt: startedAt,
		ActionKind: claudeActionKind(sig.ToolName), Tool: sig.ToolName, Summary: claudeSummaryFrom(p, sig.ToolName, claudeToolInput(sig.Input)),
		State: wire.ConvActionRunning, Provisional: true,
	}}
}

// toolEndedLocked 工具执行结束（钩子证明）：不再等批准，输出时刻前移。
// 钩子没有批准/拒绝结果，审批卡必须等 tool_result 再收起。
func (p *Projection) toolEndedLocked(id string, at int64) {
	p.clearAwaitingLocked(id)
	for wid := range p.openWaits {
		cur := p.st.get(wid)
		if cur == nil || cur.ActionID != id || cur.State != wire.ConvWaitOpen {
			continue
		}
		if cur.WaitKind == wire.ConvWaitApproval {
			continue
		}
		it := *cur
		it.State = wire.ConvWaitAnswered
		p.st.put(it)
		delete(p.openWaits, wid)
		p.live.dropCard(cur.MenuID)
	}
	if p.turnOpen && at >= p.live.outputSince {
		p.live.outputSince, p.live.outputSrc = at, wire.ConvOutputToolEnd
	}
}

// ── 等批准 ────────────────────────────────────────────────────────────────────

func (p *Projection) permissionLocked(sig ToolSignal) {
	// 一轮还没在记录里开起来（用户那一行记录落盘比钩子慢）时也要暂存：等这一轮开起来、暂存的 Pre 放进来，
	// 新条目出现的那一刻 claimPermLocked 会认领它。直接丢掉，这个等批准的命令就会以「执行中」闪出来。
	if !p.matchPermLocked(sig) {
		l := &p.live
		kept := l.perms[:0]
		for _, q := range l.perms {
			if sig.ObservedAt-q.sig.ObservedAt <= livePermTTL {
				kept = append(kept, q)
			}
		}
		l.perms = append(kept, permReq{sig: sig})
		if len(l.perms) > livePermMax {
			l.perms = l.perms[len(l.perms)-livePermMax:]
		}
	}
}

// matchPermLocked：按工具名 + 入参摘要对上最早的、还没结束的进行中条目或正式在跑行。
func (p *Projection) matchPermLocked(sig ToolSignal) bool {
	want := claudeSummaryFrom(p, sig.ToolName, claudeToolInput(sig.Input))
	var best *liveEntry
	for id, e := range p.live.entries {
		if _, wait := p.live.awaiting[id]; wait || e.item.State != wire.ConvActionRunning || e.item.Tool != sig.ToolName || !reflect.DeepEqual(e.item.Summary, want) {
			continue
		}
		if best == nil || e.item.StartedAt < best.item.StartedAt {
			best = e
		}
	}
	if best != nil {
		p.markAwaitingLocked(best.item.ID)
		return true
	}
	for _, it := range p.st.order {
		if it.Kind != wire.ConvKindAction || it.State != wire.ConvActionRunning || it.Result != nil || it.Tool != sig.ToolName || !reflect.DeepEqual(it.Summary, want) {
			continue
		}
		if _, wait := p.live.awaiting[it.ID]; wait {
			continue
		}
		p.markAwaitingLocked(it.ID)
		return true
	}
	return false
}

// claimPermLocked 新条目出现：先到的 PermissionRequest 在暂存里等着它。
func (p *Projection) claimPermLocked(id string, e *liveEntry) {
	for i, q := range p.live.perms {
		if q.sig.ToolName == e.item.Tool && reflect.DeepEqual(claudeSummaryFrom(p, q.sig.ToolName, claudeToolInput(q.sig.Input)), e.item.Summary) {
			p.live.perms = append(p.live.perms[:i], p.live.perms[i+1:]...)
			p.markAwaitingLocked(id)
			return
		}
	}
}

// markAwaitingLocked / clearAwaitingLocked 维护待批准编号集合；正式在跑行带 awaitingApproval 重发。
func (p *Projection) markAwaitingLocked(id string) {
	p.live.awaiting[id] = struct{}{}
	p.syncAwaitingFlag(id)
}

func (p *Projection) clearAwaitingLocked(id string) {
	if _, ok := p.live.awaiting[id]; !ok {
		return
	}
	delete(p.live.awaiting, id)
	p.syncAwaitingFlag(id)
}

func (p *Projection) syncAwaitingFlag(id string) {
	cur := p.st.get(id)
	if cur == nil || cur.Kind != wire.ConvKindAction || cur.State != wire.ConvActionRunning {
		return
	}
	_, want := p.live.awaiting[id]
	if cur.AwaitingApproval == want {
		return
	}
	it := *cur
	it.AwaitingApproval = want
	p.st.put(it)
}

func (l *liveState) dropCard(menuID string) {
	if l.card != nil && l.card.menuID == menuID {
		l.card = nil
	}
}

// holdCard Codex 批准卡开着：只藏「卡开出前一小会儿新开、且命令原文与卡一致」的调用行 / 后台命令行。
func (l *liveState) holdCard(p *Projection, card *wire.ConvItem) {
	if p.opt.Vendor != VendorCodex || card.WaitKind != wire.ConvWaitApproval || card.Detail == "" {
		return
	}
	if l.card != nil && l.card.menuID == card.MenuID {
		return
	}
	l.card = &liveCard{menuID: card.MenuID, at: p.clock(), cmd: p.cut(card.Detail, maxCommand)}
}

func (p *Projection) clock() int64 {
	if p.opt.Now != nil {
		return p.opt.Now()
	}
	return nowMS()
}

// ── 正式层与进行中层的交接（claude.go / codex.go 调）─────────────────────────────

// liveFormalAppeared：记录里读到了这一条（Claude tool_use）。进行中条目撤下，正式行同帧接手；
// 编号曾在待批准集合里，正式行带 awaitingApproval。
func (p *Projection) liveFormalAppeared(id string) (awaiting bool) {
	l := &p.live
	l.seenFormal[id] = struct{}{}
	if _, ok := l.entries[id]; ok {
		delete(l.entries, id)
		l.counterpart[id] = id
	}
	_, awaiting = l.awaiting[id]
	return awaiting
}

// livePermForFormal：正式 running 行落下之后，看暂存的 PermissionRequest 有没有在等它。
func (p *Projection) livePermForFormal(it wire.ConvItem) {
	for i, q := range p.live.perms {
		if q.sig.ToolName == it.Tool && reflect.DeepEqual(claudeSummaryFrom(p, q.sig.ToolName, claudeToolInput(q.sig.Input)), it.Summary) {
			p.live.perms = append(p.live.perms[:i], p.live.perms[i+1:]...)
			p.markAwaitingLocked(it.ID)
			return
		}
	}
}

// liveActionDone：正式行有了结果。待批准标记移出；宽限收卡的卡若遇到拒绝结果，改为「已拒绝」。
func (p *Projection) liveActionDone(id string) {
	delete(p.live.awaiting, id)
	if wid, ok := p.live.graced[id]; ok {
		delete(p.live.graced, id)
		if card := p.st.get(wid); card != nil && card.State == wire.ConvWaitAnswered {
			it := *card
			it.Answer = waitAnswerOf(p.st.get(id))
			p.st.put(it)
		}
	}
}

// liveClear 一轮收束 / 进程退出 / 降级：撤掉属于这一轮的全部进行中条目与相关登记。
func (p *Projection) liveClear() {
	l := &p.live
	l.entries = map[string]*liveEntry{}
	l.awaiting = map[string]struct{}{}
	l.graced = map[string]string{}
	l.perms, l.staged = nil, nil
	l.calls, l.procs, l.cells = map[string]*codexCall{}, map[int64]string{}, map[int64]string{}
	l.card = nil
	l.outputSince, l.outputSrc = 0, ""
	l.deferSince = 0
}

// ── 整批喂入与暂缓（M5）───────────────────────────────────────────────────────

// batchDeferrer：正式态会落后于进行中态时，从哪一行起暂缓到下一块。
type batchDeferrer interface {
	deferAt(p *Projection, lines []Line, now int64) int
}

// FeedBatch 在一次加锁里依次投影一整块记录。返回吃掉了几行；没吃的是暂缓的（正式态落后于进行中态，
// 等下一块，Claude 最长 2 s、Codex 最长 300 ms），调用方下次连同新读到的行一起再交来。
func (p *Projection) FeedBatch(lines []Line, now int64) int {
	return p.feedBatch(lines, now, false)
}

// FeedBatchNoDefer 同 FeedBatch，但不再暂缓：整块一次投完。进程退出、补读历史这类「不会再有下一块」的收尾用它。
// 「不再等」只是这个调用的一个选项，时钟照常取调用方给的 now——不能拿虚高的时间去推进进行中层，
// 否则此后新开的工具会越过发布延迟（等批准的工具会先闪一下「执行中」）。
func (p *Projection) FeedBatchNoDefer(lines []Line, now int64) int {
	return p.feedBatch(lines, now, true)
}

func (p *Projection) feedBatch(lines []Line, now int64, noDefer bool) int {
	p.mu.Lock()
	n := len(lines)
	if p.impl != nil && p.degraded == nil {
		p.live.bump(now)
		if noDefer {
			p.live.deferSince = 0
		} else {
			n = p.consumableLocked(lines, now)
		}
		for _, l := range lines[:n] {
			if i := p.st.ingest; i != nil {
				pos := l.Off
				if p.opt.Vendor == VendorCodex {
					pos = l.Ordinal
				}
				i.current = ingestPoint{src: wire.ConvSrc{File: i.cursor.File, Pos: pos}, off: l.Off, anchor: l.Anchor}
				i.cursor.ReadOff, i.cursor.Anchor = l.End, ""
				i.advanced = true
			}
			p.feedLineLocked(l)
		}
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return n
}

// feedLineLocked 投影一行；瘦身过的行在投影期间设好 lineSlim，截了文字的记一次 truncated_text。
func (p *Projection) feedLineLocked(l Line) {
	p.lineSlim = l.Slim
	if l.Slim != nil && l.Slim.Text > 0 {
		p.unknownField("truncated_text", l.Slim.RecordType)
	}
	p.impl.feed(p, l.Data, l.Off, l.End)
	p.lineSlim = nil
}

// lineTextCut：正在投影的这一行有文字被截（I8：由它得出的字节数与差异都不可信）。
func (p *Projection) lineTextCut() bool { return p.lineSlim != nil && p.lineSlim.Text > 0 }

func (p *Projection) consumableLocked(lines []Line, now int64) int {
	d, ok := p.impl.(batchDeferrer)
	if !ok || len(lines) == 0 {
		return len(lines)
	}
	limit := int64(liveClaudeDefer)
	if p.opt.Vendor == VendorCodex {
		limit = liveCodexDefer
	}
	n := d.deferAt(p, lines, now)
	if n >= len(lines) {
		p.live.deferSince = 0
		return len(lines)
	}
	if p.live.deferSince == 0 {
		p.live.deferSince = now
	}
	if now-p.live.deferSince >= limit {
		p.live.deferSince = 0
		return len(lines) // 等够了：正式态照记录来（该行从「已完成」退回「在跑」）
	}
	return n
}

// deferAt（Claude）：进行中条目已经「做完」（Post 到了），而记录里这一条 tool_use 之后的结果不在同一块时，
// 从该行起暂缓（≤ 2 s），免得页面先看到「已完成」又退回「在跑」。
func (c *claudeImpl) deferAt(p *Projection, lines []Line, now int64) int {
	need := map[string]struct{}{}
	for id, e := range p.live.entries {
		if e.item.State != wire.ConvActionRunning {
			need[id] = struct{}{}
		}
	}
	if len(need) == 0 {
		return len(lines)
	}
	resultAt := map[string]int{}
	for i, l := range lines {
		if !bytes.Contains(l.Data, []byte(`"tool_result"`)) {
			continue
		}
		var r claudeRecord
		if json.Unmarshal(l.Data, &r) != nil || r.Type != "user" || r.Message == nil {
			continue
		}
		if blocks, ok := claudeBlocks(r.Message.Content); ok {
			for _, b := range blocks {
				if b.Type == "tool_result" {
					resultAt[b.ToolUseID] = i
				}
			}
		}
	}
	for i, l := range lines {
		if !bytes.Contains(l.Data, []byte(`"tool_use"`)) {
			continue
		}
		var r claudeRecord
		if json.Unmarshal(l.Data, &r) != nil || r.Type != "assistant" || r.Message == nil {
			continue
		}
		blocks, ok := claudeBlocks(r.Message.Content)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.Type != "tool_use" {
				continue
			}
			if _, live := need[p.id(b.ID)]; !live {
				continue
			}
			if ri, has := resultAt[b.ID]; !has || ri < i {
				return i
			}
		}
	}
	return len(lines)
}

// ── 小工具 ────────────────────────────────────────────────────────────────────
