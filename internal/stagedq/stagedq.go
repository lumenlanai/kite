// Package stagedq 定义忙时暂存列表的状态迁移。
//
// 智能体在跑一轮时，网页发的话（和别的会话经 MCP 带「等这一轮结束」发来的话）先存在这里，
// 每个结束信号只送队首一条；用户可以编辑、删除、立即插话、把几条合成一条。
//
// 这里是纯函数：入参一份列表，回一份新列表，不碰数据库、不写终端。relay 的仓储在一个事务里
// 读出列表、调 Apply、再把结果落库；网页、MCP、一轮结束三个入口都只经 Apply，不在某个调用方身上另挂校验。
// 评审稿 chatStagedList.ts 是同一张状态表的网页版，用例逐条平移（stagedq_test.go）。
package stagedq

import (
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	// LeaseTTL 是编辑租约：页面进入编辑拿一次，开着编辑框每 LeaseRenew 续一次。
	// 页面关了、断网、睡眠导致租约过期，就当作取消编辑，否则一个关掉的标签页会把队首永远卡住。
	LeaseTTL   = 60 * time.Second
	LeaseRenew = 20 * time.Second

	// KeepTurns / KeepHistory 是已处理的结束信号、已送出 / 已作废的编号各留多少：
	// 只为识别短时间内的重复信号与重试，不必无限增长。
	KeepTurns   = 64
	KeepHistory = 100
)

// Message 是列表里的一条。
type Message struct {
	// ID 也是送达的幂等键：编辑不换（同一条），合并出来的那条是新的。
	ID          string                   `json:"id"`
	Text        string                   `json:"text"`
	Attachments []wire.DeliverAttachment `json:"attachments,omitempty"`
	// At 是暂存的时刻（毫秒）；合并出来的那条取被合并各条里最早的。
	At int64 `json:"at"`
	// From 是经 MCP 带「等这一轮结束」发来的那个会话。
	From string `json:"from,omitempty"`
	// Owner 是发起这条的账号（送出时作为投递的发起者）；Source 是 web / mcp。
	Owner  string `json:"owner,omitempty"`
	Source string `json:"source,omitempty"`
	// ExpandMentions 是当前正文的语义；编辑器写入时决定，不由原始来源推断。
	ExpandMentions bool `json:"expandMentions"`
	// LeaseUntil 非零表示正在编辑，值是租约到期的毫秒时刻。
	LeaseUntil int64 `json:"leaseUntil,omitempty"`
}

// Editing 说明这一条有没有被页面拿着编辑。
func (m Message) Editing() bool { return m.LeaseUntil > 0 }

// Undo 记下紧挨着的那一步合并，供撤销。
type Undo struct {
	Merged string    `json:"merged"`
	Before []Message `json:"before"`
}

// List 是一个会话的暂存列表。
type List struct {
	// Rev 是列表版本：每次成功的改动 +1。
	Rev   uint64
	Items []Message
	// Mode：auto 一轮结束送队首；held 用户按了停止、或会话续上，等用户定；ended 会话结束，这些没送到。
	Mode       string
	UpdateHold string `json:"updateHold,omitempty"`
	EndedFrom  string `json:"endedFrom,omitempty"`
	// Owed：轮结束时队首正在编辑，这一轮的那一次送出欠着，保存或取消编辑后补送队首。
	Owed bool
	// Turns 是已处理过的结束信号（同一个信号来两次只算一次）。
	Turns []string
	// Sent 是已写进终端的编号：之后对它的编辑 / 删除 / 插话一律拒。
	Sent []string
	// Void 是合并掉的旧条：作废，不会再送；撤销合并时放回。
	Void []string
	// Undo 在刚合并过时有值：可撤销这一步，任何别的改动之后就撤不了。
	Undo *Undo
}

// Clone 深拷贝一份，迁移函数不改入参。
func (l List) Clone() List {
	out := l
	out.Items = cloneMessages(l.Items)
	out.Turns = slices.Clone(l.Turns)
	out.Sent = slices.Clone(l.Sent)
	out.Void = slices.Clone(l.Void)
	if l.Undo != nil {
		u := *l.Undo
		u.Before = cloneMessages(u.Before)
		out.Undo = &u
	}
	return out
}

func cloneMessages(in []Message) []Message {
	if in == nil {
		return nil
	}
	out := make([]Message, len(in))
	for i, m := range in {
		out[i] = m
		out[i].Attachments = slices.Clone(m.Attachments)
	}
	return out
}

// Empty 是一个会话刚有暂存时的列表。
func Empty() List { return List{Mode: wire.StagedModeAuto} }

// Result 是一次迁移的结果。
type Result struct {
	OK     bool
	List   List
	Reason string
	// Send 非空：这一条该写进终端了（队首、插话的那一条、或补送的）。
	Send *Message
	// Unchanged 为真：这次什么都没改（重复的信号 / 重试），不必落库、不必推送。
	Unchanged bool
}

func reject(l List, reason string) Result { return Result{List: l, Reason: reason} }
func accept(l List) Result                { return Result{OK: true, List: l} }
func same(l List) Result                  { return Result{OK: true, List: l, Unchanged: true} }

// next 是每次成功改动的收口：版本 +1；撤销合并的机会作废（撤销只认紧挨着的那一步）；
// 留着的列表空了就回到自动（停止状态是为了护住留着的这些，没有了就不必再停）。
func next(l List, keepUndo bool) List {
	l.Rev++
	if !keepUndo {
		l.Undo = nil
	}
	if l.Mode == wire.StagedModeHeld && len(l.Items) == 0 {
		l.Mode = wire.StagedModeAuto
	}
	if len(l.Items) == 0 {
		l.UpdateHold = ""
	}
	l.Sent = tail(l.Sent, KeepHistory)
	l.Void = tail(l.Void, KeepHistory)
	l.Turns = tail(l.Turns, KeepTurns)
	return l
}

func tail(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return slices.Clone(in[len(in)-n:])
}

// find 先看版本，再看会话有没有结束、这一条是不是已经送出 / 作废了，最后看它还在不在。
func find(l List, rev uint64, id string) (int, string) {
	if rev != l.Rev {
		return -1, wire.StagedStale
	}
	if l.Mode == wire.StagedModeEnded {
		return -1, wire.StagedEnded
	}
	if slices.Contains(l.Sent, id) {
		return -1, wire.StagedSent
	}
	if slices.Contains(l.Void, id) {
		return -1, wire.StagedVoid
	}
	i := slices.IndexFunc(l.Items, func(m Message) bool { return m.ID == id })
	if i < 0 {
		return -1, wire.StagedMissing
	}
	return i, ""
}

func blank(text string, atts []wire.DeliverAttachment) bool {
	return strings.TrimSpace(text) == "" && len(atts) == 0
}

// Stage 暂存一条（网页忙时发送，或 MCP 带「等这一轮结束」）。忙不忙由 relay 按会话阶段判，判定与暂存在同一把会话锁里。到上限拒收，由输入框说明原因、原文留在输入框里。
// 同一个编号再来一次（重试）只留一份。
func Stage(l List, rev uint64, m Message) Result {
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	if slices.Contains(l.Sent, m.ID) || slices.ContainsFunc(l.Items, func(x Message) bool { return x.ID == m.ID }) {
		return same(l)
	}
	if rev != l.Rev {
		return reject(l, wire.StagedStale)
	}
	if blank(m.Text, m.Attachments) {
		return reject(l, wire.StagedEmpty)
	}
	if len(l.Items) >= wire.StagedMax {
		return reject(l, wire.StagedFull)
	}
	m.LeaseUntil = 0
	out := l.Clone()
	out.Items = append(out.Items, m)
	return accept(next(out, false))
}

// StartEdit：页面进入编辑，拿 LeaseTTL 的租约。别处正拿着的这一条不能再拿（editing）。
func StartEdit(l List, rev uint64, id string, now int64) Result {
	i, why := find(l, rev, id)
	if why != "" {
		return reject(l, why)
	}
	if l.Items[i].Editing() {
		return reject(l, wire.StagedEditing)
	}
	out := l.Clone()
	out.Items[i].LeaseUntil = now + LeaseTTL.Milliseconds()
	return accept(next(out, false))
}

// RenewLease：开着编辑框的页面每 LeaseRenew 续一次。续租不改内容，不加版本。
func RenewLease(l List, id string, now int64) Result {
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	i := slices.IndexFunc(l.Items, func(m Message) bool { return m.ID == id })
	if i < 0 {
		return reject(l, wire.StagedMissing)
	}
	if !l.Items[i].Editing() {
		return reject(l, wire.StagedMissing)
	}
	out := l.Clone()
	out.Items[i].LeaseUntil = now + LeaseTTL.Milliseconds()
	return accept(out)
}

// finishEdit：保存或取消编辑。欠着的那一次送出（轮结束时队首在编辑）在这里补上——送的仍是队首。
func finishEdit(l List, i int, set func(*Message)) Result {
	out := l.Clone()
	set(&out.Items[i])
	out.Items[i].LeaseUntil = 0
	head := out.Items[0]
	if out.Owed && out.Mode == wire.StagedModeAuto && !head.Editing() {
		out.Items = out.Items[1:]
		out.Owed = false
		out.Sent = append(out.Sent, head.ID)
		r := accept(next(out, false))
		r.Send = &head
		return r
	}
	return accept(next(out, false))
}

// SaveEdit 保存编辑；attachments 为 nil 表示附件不动，非 nil（含空）表示换成这一组。
func SaveEdit(l List, rev uint64, id, text string, attachments []wire.DeliverAttachment) Result {
	i, why := find(l, rev, id)
	if why != "" {
		return reject(l, why)
	}
	atts := l.Items[i].Attachments
	if attachments != nil {
		atts = attachments
	}
	if blank(text, atts) {
		return reject(l, wire.StagedEmpty)
	}
	return finishEdit(l, i, func(m *Message) {
		m.Text = text
		m.ExpandMentions = true
		m.Attachments = slices.Clone(atts)
	})
}

// EditDirect 是智能体（MCP）的编辑：一步改完，不拿租约。有页面正拿着这一条编辑时不动它（editing）。
func EditDirect(l List, rev uint64, id, text string) Result {
	i, why := find(l, rev, id)
	if why != "" {
		return reject(l, why)
	}
	if l.Items[i].Editing() {
		return reject(l, wire.StagedEditing)
	}
	if blank(text, l.Items[i].Attachments) {
		return reject(l, wire.StagedEmpty)
	}
	out := l.Clone()
	out.Items[i].Text = text
	out.Items[i].ExpandMentions = true
	return accept(next(out, false))
}

// Restore 把一条标了「已送出」、其实没能写进终端的消息放回队首（送达入口永久拒绝了它）：
// 不静默丢，留给用户看见、再决定。会话已经结束的也放回（标着没送到，只能复制）。
func Restore(l List, m Message) Result {
	if !slices.Contains(l.Sent, m.ID) {
		return same(l)
	}
	out := l.Clone()
	out.Sent = slices.DeleteFunc(out.Sent, func(id string) bool { return id == m.ID })
	m.LeaseUntil = 0
	out.Items = append([]Message{m}, out.Items...)
	return accept(next(out, false))
}

// ReturnQueued 把从智能体自己排队里撤回的各句按原先后放回队首（用户 2026-11-07 定：撤回 = 全部退回待发送）。
// 列表停在「暂停逐条送出」：用户撤回是要改或删，不能因为这一轮刚好结束就又被自动送走。
// 撤下来的话已经离开了终端，只剩在这里：不受条数上限约束（与 Restore 同理）。会话已结束的不收。
func ReturnQueued(l List, msgs []Message) Result {
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	out := l.Clone()
	head := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if blank(m.Text, m.Attachments) || slices.ContainsFunc(out.Items, func(x Message) bool { return x.ID == m.ID }) || slices.Contains(out.Sent, m.ID) {
			continue
		}
		m.LeaseUntil = 0
		m.Attachments = slices.Clone(m.Attachments)
		head = append(head, m)
	}
	if len(head) == 0 {
		return same(l)
	}
	out.Items = append(head, out.Items...)
	out.Mode, out.Owed = wire.StagedModeHeld, false
	return accept(next(out, false))
}

// CancelEdit 取消编辑；欠着的送出同样补上，送的是原文。
func CancelEdit(l List, rev uint64, id string) Result {
	i, why := find(l, rev, id)
	if why != "" {
		return reject(l, why)
	}
	return finishEdit(l, i, func(*Message) {})
}

// Remove 删一条。
func Remove(l List, rev uint64, id string) Result {
	i, why := find(l, rev, id)
	if why != "" {
		return reject(l, why)
	}
	out := l.Clone()
	out.Items = slices.Delete(out.Items, i, i+1)
	return accept(next(out, false))
}

// ExpireItem 把一条满一小时没送出的暂存消息从列表里拿走。和 Remove 不同：不比版本、不看模式（自动 / 停止 / 已结束都收），
// 因为没有人在操作；幂等——这一条已经不在 Items 里（已送出、已删、已作废、已被拿走）就什么都不改。
// 调用方先为它落一行失败(超时)的送达记录，再调这里，所以消息不会在两步之间凭空消失。
func ExpireItem(l List, id string) Result {
	i := slices.IndexFunc(l.Items, func(m Message) bool { return m.ID == id })
	if i < 0 {
		return same(l)
	}
	out := l.Clone()
	out.Items = slices.Delete(out.Items, i, i+1)
	return accept(next(out, false))
}

// RemoveAll 全部删除，同时清掉「欠着」。
func RemoveAll(l List, rev uint64) Result {
	if rev != l.Rev {
		return reject(l, wire.StagedStale)
	}
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	out := l.Clone()
	out.Items = nil
	out.Owed = false
	return accept(next(out, false))
}

// InsertNow 立即插话：只取出这一条，交给调用方走送达事务写进终端；其余原序继续等。正在编辑的先保存。
func InsertNow(l List, rev uint64, id string) Result {
	i, why := find(l, rev, id)
	if why != "" {
		return reject(l, why)
	}
	m := l.Items[i]
	if m.Editing() {
		return reject(l, wire.StagedEditing)
	}
	out := l.Clone()
	out.Items = slices.Delete(out.Items, i, i+1)
	out.Sent = append(out.Sent, m.ID)
	r := accept(next(out, false))
	r.Send = &m
	return r
}

// TurnEnded：一轮正常结束。同一个结束信号只算一次。自动送出时从队首取一条；队首正在编辑就不送、
// 也不越过它，记一笔欠着。停止之后 / 会话结束：不自动送。
func TurnEnded(l List, turnKey string) Result {
	if slices.Contains(l.Turns, turnKey) {
		return same(l)
	}
	out := l.Clone()
	out.Turns = append(out.Turns, turnKey)
	if out.Mode != wire.StagedModeAuto || len(out.Items) == 0 {
		return accept(next(out, true))
	}
	head := out.Items[0]
	if head.Editing() {
		out.Owed = true
		return accept(next(out, true))
	}
	out.Items = out.Items[1:]
	out.Sent = append(out.Sent, head.ID)
	out.UpdateHold = ""
	r := accept(next(out, false))
	r.Send = &head
	return r
}

// Kick releases the next automatically queued message without a turn-end signal.
func Kick(l List, key string) Result {
	if l.Mode != wire.StagedModeAuto || len(l.Items) == 0 {
		return same(l)
	}
	return TurnEnded(l, key)
}

// TurnInterrupted：一轮被中断（用户按了停止，或在终端里按了 Esc）。中断不算「结束」：留着的这些停在原地，
// 进入停止状态，由用户定。没有留着的就只记下这一轮已经停了。
func TurnInterrupted(l List, turnKey string) Result {
	if slices.Contains(l.Turns, turnKey) {
		return same(l)
	}
	out := l.Clone()
	out.Turns = append(out.Turns, turnKey)
	if out.Mode == wire.StagedModeAuto && len(out.Items) > 0 {
		out.Mode, out.Owed = wire.StagedModeHeld, false
	}
	return accept(next(out, true))
}

// TurnYielded：这一轮是强制送达按的 ESC 让出来的（终端排队里那条插队，智能体随后就会接着做它）。
// 不是用户要停：列表不停住、留着的也不在这时出队——智能体紧接着处理排队的那条，那一轮结束时照常送队首。
// 只记下这个结束信号，重复来的不再算。
func TurnYielded(l List, turnKey string) Result {
	if slices.Contains(l.Turns, turnKey) {
		return same(l)
	}
	out := l.Clone()
	out.Turns = append(out.Turns, turnKey)
	return accept(next(out, true))
}

// Merge 把选中的两条以上合成一条：按列表里的先后拼正文、中间空一行；附件按先后并到一起，同一个文件只留一份。
// 合出来的那条换新编号（新的幂等键），落在选中各条里最靠前的位置；旧条作废。可撤销这一步。
func Merge(l List, rev uint64, ids []string, newID string) Result {
	if rev != l.Rev {
		return reject(l, wire.StagedStale)
	}
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	for _, id := range ids {
		if slices.Contains(l.Sent, id) {
			return reject(l, wire.StagedSent)
		}
		if slices.Contains(l.Void, id) {
			return reject(l, wire.StagedVoid)
		}
		if !slices.ContainsFunc(l.Items, func(m Message) bool { return m.ID == id }) {
			return reject(l, wire.StagedMissing)
		}
	}
	var picked []Message
	for _, m := range l.Items {
		if slices.Contains(ids, m.ID) {
			picked = append(picked, m)
		}
	}
	if len(picked) < 2 {
		return reject(l, wire.StagedTooFew)
	}
	if slices.ContainsFunc(picked, func(m Message) bool { return !m.ExpandMentions && wire.HasMentionToken(m.Text) }) {
		return reject(l, wire.StagedMixedMentions)
	}
	if slices.ContainsFunc(picked, Message.Editing) {
		return reject(l, wire.StagedEditing)
	}
	if slices.ContainsFunc(l.Items, func(m Message) bool { return m.ID == newID }) || slices.Contains(l.Sent, newID) || slices.Contains(l.Void, newID) {
		return reject(l, wire.StagedSent)
	}
	seen := map[string]bool{}
	var atts []wire.DeliverAttachment
	parts := make([]string, 0, len(picked))
	merged := Message{ID: newID, At: picked[0].At, Owner: picked[0].Owner, Source: picked[0].Source, From: picked[0].From}
	for _, p := range picked {
		merged.ExpandMentions = merged.ExpandMentions || p.ExpandMentions
		if t := strings.TrimSpace(p.Text); t != "" {
			parts = append(parts, t)
		}
		for _, a := range p.Attachments {
			if !seen[a.Path] {
				seen[a.Path] = true
				atts = append(atts, a)
			}
		}
		if p.At < merged.At {
			merged.At = p.At
		}
		// 来自不同发起方的几条合在一起：不再属于哪一个会话，From 清掉。
		if p.From != merged.From {
			merged.From = ""
		}
	}
	merged.Text, merged.Attachments = strings.Join(parts, "\n\n"), atts
	out := l.Clone()
	first := picked[0].ID
	items := make([]Message, 0, len(out.Items))
	for _, m := range out.Items {
		switch {
		case m.ID == first:
			items = append(items, merged)
		case slices.Contains(ids, m.ID):
		default:
			items = append(items, m)
		}
	}
	out.Items = items
	for _, p := range picked {
		out.Void = append(out.Void, p.ID)
	}
	n := next(out, false)
	n.Undo = &Undo{Merged: newID, Before: cloneMessages(l.Items)}
	return accept(n)
}

// MergePreview 与真合并同一个函数，不改列表。
func MergePreview(l List, ids []string) (Message, bool) {
	const previewID = "\x00preview"
	r := Merge(l, l.Rev, ids, previewID)
	if !r.OK {
		return Message{}, false
	}
	for _, m := range r.List.Items {
		if m.ID == previewID {
			return m, true
		}
	}
	return Message{}, false
}

// UndoMerge 撤销合并：只撤紧挨着的那一步，且合出来的那条还原样在列表里（没被送出、没被改过）。
func UndoMerge(l List, rev uint64) Result {
	if rev != l.Rev {
		return reject(l, wire.StagedStale)
	}
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	u := l.Undo
	if u == nil || !slices.ContainsFunc(l.Items, func(m Message) bool { return m.ID == u.Merged }) {
		return reject(l, wire.StagedMissing)
	}
	out := l.Clone()
	back := map[string]bool{}
	for _, m := range u.Before {
		back[m.ID] = true
	}
	out.Items = cloneMessages(u.Before)
	var void []string
	for _, id := range out.Void {
		if !back[id] {
			void = append(void, id)
		}
	}
	out.Void = append(void, u.Merged)
	return accept(next(out, false))
}

// Hold 用户按了停止 / 会话续上：列表留着，不自动送，由用户定。没有留着的就不用停。
func Hold(l List) Result {
	if l.Mode != wire.StagedModeAuto || len(l.Items) == 0 {
		return same(l)
	}
	out := l.Clone()
	out.Mode, out.Owed = wire.StagedModeHeld, false
	return accept(next(out, true))
}

// ResumeAuto 恢复逐条送出。智能体此刻空着（busy 为假，由 relay 按会话阶段给）就当场送队首一条：不会再有一轮结束来触发它。
func ResumeAuto(l List, rev uint64, busy bool) Result {
	if rev != l.Rev {
		return reject(l, wire.StagedStale)
	}
	if l.Mode == wire.StagedModeEnded {
		return reject(l, wire.StagedEnded)
	}
	if l.Mode != wire.StagedModeHeld {
		return reject(l, wire.StagedNotHeld)
	}
	out := l.Clone()
	out.Mode = wire.StagedModeAuto
	if !busy && len(out.Items) > 0 && !out.Items[0].Editing() {
		head := out.Items[0]
		out.Items = out.Items[1:]
		out.Sent = append(out.Sent, head.ID)
		r := accept(next(out, false))
		r.Send = &head
		return r
	}
	return accept(next(out, false))
}

// SessionEnded 会话结束：留着的这些如实标「没送到」（只能复制），不再接受任何改动。
func SessionEnded(l List) Result {
	if l.Mode == wire.StagedModeEnded {
		return same(l)
	}
	out := l.Clone()
	out.EndedFrom = out.Mode
	out.Mode, out.Owed = wire.StagedModeEnded, false
	for i := range out.Items {
		out.Items[i].LeaseUntil = 0
	}
	return accept(next(out, false))
}

// SessionResumed 会话续上：和停止一样，留着的都不自动送，由用户定。结束时标了「没送到」的那些也回到可处理的状态。
func SessionResumed(l List) Result {
	out := l.Clone()
	switch {
	case len(out.Items) > 0 && out.Mode != wire.StagedModeHeld:
		out.Mode, out.Owed = wire.StagedModeHeld, false
	case len(out.Items) == 0 && out.Mode == wire.StagedModeEnded:
		out.Mode = wire.StagedModeAuto
	default:
		return same(l)
	}
	return accept(next(out, true))
}

// UpgradeResumed restores the mode carried across a planned update.
func UpgradeResumed(l List) Result {
	if l.Mode != wire.StagedModeEnded {
		return same(l)
	}
	out := l.Clone()
	out.Mode = out.EndedFrom
	if out.Mode == "" {
		out.Mode = wire.StagedModeAuto
	}
	out.EndedFrom = ""
	return accept(next(out, true))
}

// ExpireLeases：到期的编辑租约按「取消编辑」处理；队首的租约过期并且欠着一次送出，这一次随之补上。
func ExpireLeases(l List, now int64) (List, []Message, bool) {
	cur, changed := l, false
	var sends []Message
	for {
		i := slices.IndexFunc(cur.Items, func(m Message) bool { return m.Editing() && m.LeaseUntil <= now })
		if i < 0 {
			return cur, sends, changed
		}
		r := finishEdit(cur, i, func(*Message) {})
		cur, changed = r.List, true
		if r.Send != nil {
			sends = append(sends, *r.Send)
		}
	}
}

// NextLeaseExpiry 回最早的租约到期时刻（毫秒），没有在编辑的就是 0。
func NextLeaseExpiry(l List) int64 {
	var at int64
	for _, m := range l.Items {
		if m.Editing() && (at == 0 || m.LeaseUntil < at) {
			at = m.LeaseUntil
		}
	}
	return at
}
