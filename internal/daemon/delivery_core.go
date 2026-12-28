package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/acp"

	"github.com/lumenlanai/kite/kit/durablefile"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// Shared delivery state. Callers serialize operations with their session lock;
// transports supply the write operation and evidence of receipt, never a second ledger.
const (
	deliveryStageAccepted       = "fifo" // durable spelling retained for existing ledgers
	deliveryStageHeld           = "held"
	deliveryStageWriting        = "writing"
	deliveryStageWritten        = "written"
	deliveryStageResponded      = "responded"
	deliveryLedgerMaxEntries    = 500
	deliveryLedgerMaxTombstones = 5000
)

type deliveryEntry struct {
	ID         string    `json:"id"`
	Generation string    `json:"generation,omitempty"`
	Hash       string    `json:"hash"`
	Text       string    `json:"text,omitempty"`
	EchoForm   string    `json:"echoForm,omitempty"`
	Stage      string    `json:"stage"`
	Outcome    string    `json:"outcome,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Via        string    `json:"via,omitempty"`
	Attempt    int       `json:"attempt,omitempty"`
	Erased     bool      `json:"erased,omitempty"`
	BusySince  time.Time `json:"busySince,omitzero"`
	TerminalAt time.Time `json:"terminalAt,omitempty"`

	// Optional admission metadata; old ledgers omit these fields.
	// Deadlines are inherited from relay admission, never extended on retry.
	// Source：relay 下发的沿用 TermDeliver.Source，REPL 本地提交的为 "repl"。
	Source string `json:"source,omitempty"`
	// AcceptedAt 是 daemon 受理这条送达的时刻；Deadline 是它的本地截止（收到时刻 + DeadlineInMs，见 wire.DeadlineFrom）。
	AcceptedAt time.Time `json:"acceptedAt,omitzero"`
	Deadline   time.Time `json:"deadline,omitzero"`
	// Attachments 随正文一起存，重启后本地还没写出的消息能原样恢复。
	Attachments []wire.DeliverAttachment `json:"attachments,omitempty"`
	Sender      *wire.ConvSender         `json:"sender,omitempty"` // DSH 开局消息身份；PTY 不读
	// Residue：云鸢自己写进输入框、没确认提交、也没能擦掉时，输入框里实际留着的样子（只记能证明全是云鸢写的字）。
	// 下一次送达据它把残留擦掉，不当成用户草稿暂存。
	Residue string `json:"residue,omitempty"`
	// DroppedGeneration：这条放弃过的轮次标记（钩子退回、重启重置时清掉的那个）。带着它的帧不再拿来写终端。
	DroppedGeneration string `json:"droppedGeneration,omitempty"`
	// TurnDoneFollows 见 wire.TermDelivered：重连重放和重复下发都按账本回报，丢了它 relay 会抢先结束这一轮。
	TurnDoneFollows bool `json:"turnDoneFollows,omitempty"`
}

// deliveryLedger 是会话的送达账本。Lock 记录当前持有的唯一输入锁。
type deliveryLedger struct {
	// SessionID lets a reconnect replay settled results; older ledgers omit it.
	SessionID  string              `json:"sessionId,omitempty"`
	Entries    []deliveryEntry     `json:"entries"`
	Tombstones []deliveryTombstone `json:"tombstones,omitempty"`
	Lock       *deliveryLockLog    `json:"lock,omitempty"`
}

func deliveryDigest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func deliveryTextValid(text string) bool {
	if strings.TrimSpace(text) == "" || len(text) > 64<<10 || !utf8.ValidString(text) {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}
func (p *ProcSupervisor) deliveryDir(sid string) string {
	if p.state == nil || p.state.path == "" {
		return ""
	}
	digest := deliveryDigest(sid)
	deliveryLedgerSessions.LoadOrStore(digest, sid)
	return filepath.Join(filepath.Dir(p.state.path), "session-deliveries", digest)
}

// deliveryLedgerSessions maps a ledger directory name back to its session, so
// every save path records the session without changing its signature.
var deliveryLedgerSessions sync.Map

// replayDeliveryOutcomes re-reports results settled within the replay window.
// A result emitted while the link was down is otherwise lost; relay ignores repeats.
func (p *ProcSupervisor) replayDeliveryOutcomes() {
	if p.state == nil || p.state.path == "" {
		return
	}
	root := filepath.Join(filepath.Dir(p.state.path), "session-deliveries")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return
	}
	now := p.deliveryTime()
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		ledger, err := loadDeliveryLedger(filepath.Join(root, dir.Name()))
		if err != nil || ledger.SessionID == "" {
			continue
		}
		for _, e := range ledger.Entries {
			if deliveryHasResult(e.Outcome) && !e.TerminalAt.IsZero() && now.Sub(e.TerminalAt) <= sessiontools.DeliveryReplayWindow {
				p.emitDeliveryResult(e.report(ledger.SessionID))
			}
		}
	}
}
func loadDeliveryLedger(dir string) (deliveryLedger, error) {
	var ledger deliveryLedger
	if dir == "" {
		return ledger, errors.New("ledger_unavailable")
	}
	b, err := os.ReadFile(filepath.Join(dir, "ledger.json"))
	if errors.Is(err, os.ErrNotExist) {
		return ledger, nil
	}
	if err != nil {
		return ledger, err
	}
	if len(b) > 40<<20 {
		return ledger, errors.New("ledger_invalid")
	}
	if err = json.Unmarshal(b, &ledger); err != nil {
		return ledger, err
	}
	if len(ledger.Entries) > 500 || len(ledger.Tombstones) > 5000 {
		return ledger, errors.New("ledger_invalid")
	}
	return ledger, nil
}
func saveDeliveryLedger(dir string, ledger deliveryLedger) error {
	if sid, ok := deliveryLedgerSessions.Load(filepath.Base(dir)); ok && ledger.SessionID == "" {
		ledger.SessionID = sid.(string)
	}
	return saveDurableJSON(dir, "ledger", ledger)
}

// durableSyncDirectory 是落盘最后一步（目录 fsync）的接缝：生产里就是 durablefile.SyncDirectory，
// 测试把它换成会失败的版本，验「落盘没成功就不写出」。
var durableSyncDirectory = durablefile.SyncDirectory

// saveDurableJSON 把 v 写成 <dir>/<name>.json：临时文件写完 fsync，原子替换，再 fsync 目录。
// 只有返回 nil 才算落盘成功。送达账本（ledger）和 DSH 的 dsh-state 共用这一个落盘函数。
func saveDurableJSON(dir, name string, v any) error {
	if dir == "" {
		return errors.New("ledger_unavailable")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	next, final := filepath.Join(dir, name+".next"), filepath.Join(dir, name+".json")
	f, err := os.OpenFile(next, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = durablefile.Replace(next, final); err != nil {
		return err
	}
	return durableSyncDirectory(dir)
}

// newDeliveryEntry starts a PTY write transaction. Deadline enforcement happens
// before writing; the transport retains its existing input-lock protocol.
func newDeliveryEntry(cmd wire.TermDeliver, hash string, receivedAt time.Time) deliveryEntry {
	e := deliveryEntry{ID: cmd.DeliveryID, Generation: cmd.Generation, Hash: hash, Text: cmd.Text, Stage: "writing", AcceptedAt: receivedAt, Source: cmd.Source}
	if deadline, has, _ := wire.DeadlineFrom(receivedAt, cmd.DeadlineInMs); has {
		e.Deadline = deadline
	}
	return e
}

// deliveryHashOf 是一次送达的内容摘要：正文加附件路径。同一个编号换了内容就是冲突。
func deliveryHashOf(cmd wire.TermDeliver) string {
	if len(cmd.Attachments) == 0 {
		return deliveryDigest(cmd.Text)
	}
	var b strings.Builder
	b.WriteString(cmd.Text)
	for _, a := range cmd.Attachments {
		b.WriteByte(0)
		b.WriteString(a.Path)
	}
	return deliveryDigest(b.String())
}

func (l *deliveryLedger) entry(id string) (int, *deliveryEntry) {
	for i := range l.Entries {
		if l.Entries[i].ID == id {
			return i, &l.Entries[i]
		}
	}
	return -1, nil
}

func (l *deliveryLedger) tombstone(id string) *deliveryTombstone {
	for i := range l.Tombstones {
		if l.Tombstones[i].ID == id {
			return &l.Tombstones[i]
		}
	}
	return nil
}

// compactTerminalOlderThan 把终态已超过 age 的条目转成墓碑（墓碑仍能对重放的同一编号回报原终态）。
// 返回是否有改动。墓碑满了就不转。
func compactTerminalOlderThan(l *deliveryLedger, now time.Time, age time.Duration) bool {
	changed := false
	kept := l.Entries[:0]
	for _, e := range l.Entries {
		if deliveryHasResult(e.Outcome) && !e.TerminalAt.IsZero() && now.Sub(e.TerminalAt) > age && len(l.Tombstones) < deliveryLedgerMaxTombstones {
			l.Tombstones = append(l.Tombstones, deliveryTombstone{ID: e.ID, Hash: e.Hash, Outcome: e.Outcome, TerminalAt: e.TerminalAt, Generation: e.Generation, Reason: e.Reason})
			changed = true
			continue
		}
		kept = append(kept, e)
	}
	l.Entries = kept
	return changed
}

// ledgerRoom 为再多 extra 条账本项腾地方（extra 含这一条）：先按常规压实（终态 24 小时后转墓碑），仍满就把已过重放窗口的终态项提前转墓碑；
// 还是满就返回 false——调用方必须明确失败（failed(ledger_full)），不能静默丢。changed 说明账本被改过，调用方要落盘。
func (l *deliveryLedger) ledgerRoom(now time.Time, extra int) (ok, changed bool) {
	if len(l.Entries)+extra <= deliveryLedgerMaxEntries {
		return true, false
	}
	changed = compactDeliveryLedger(l, now)
	if len(l.Entries)+extra > deliveryLedgerMaxEntries {
		if compactTerminalOlderThan(l, now, sessiontools.DeliveryReplayWindow) {
			changed = true
		}
	}
	return len(l.Entries)+extra <= deliveryLedgerMaxEntries, changed
}

// report 是账本条目此刻对 relay 的回报：终态原样回；没有终态的按阶段回。
func (e deliveryEntry) report(sessionID string) wire.TermDelivered {
	res := wire.TermDelivered{SessionID: sessionID, DeliveryID: e.ID, Generation: e.Generation, Via: e.Via, TurnDoneFollows: e.TurnDoneFollows}
	switch {
	case e.Outcome != "":
		res.Outcome, res.Reason = e.Outcome, e.Reason
	case e.Stage == deliveryStageHeld:
		res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitAnswer
	case e.Stage == deliveryStageWritten:
		res.Outcome = wire.DeliverWritten
	default:
		res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitTurn
	}
	return res
}

// deliveryItem is admitted independently of transport readiness.
type deliveryItem struct {
	sender      *wire.ConvSender
	id          string
	cmd         wire.TermDeliver
	hash        string
	repl        bool
	attachments []wire.DeliverAttachment
	plan        []string // ACP attachment dispositions planned when the turn opens
	acceptedAt  time.Time
	deadline    time.Time
	hasDeadline bool
	timer       deliveryTimer
	readyAsked  bool
	stage       string
	// writeReturned：Peer.Send 已经成功返回（整帧写完）。撤回据此在 uncertain 与 written 之间选。
	writeReturned bool
	// answeredEarly records a provisional receipt during an in-progress write.
	answeredEarly bool
	turnKey       string
	receiptGen    string
	heldNative    bool
	acpPending    *acp.Pending
	predecessor   *deliveryItem
	// steerTurn: the turn this held message was already offered to. withdrawn / expired: asked for
	// while the offer was unanswered, applied if it turns out not to have been read.
	steerTurn          string
	withdrawn, expired bool
	user               dshHistoryFact
	receiptVia         string

	turnDoneFollows bool // 见 wire.TermDelivered.TurnDoneFollows
}

func (it *deliveryItem) receiptGeneration() string {
	if it.receiptGen != "" {
		return it.receiptGen
	}
	return it.cmd.Generation
}

// advanceDelivery is the single receipt reducer (J2). Only source evidence can
// correct a provisional not_confirmed, exactly once, to delivered. Written is
// progress, never a terminal result. A matching record can also clear the
// running indication from an already delivered shell command. Duplicate requests may replay a receipt;
// duplicate facts never produce another transition.
func advanceDelivery(e *deliveryEntry, outcome, reason string, now time.Time, confirmed bool) bool {
	finishingShell := e.Reason == wire.DeliverReasonShellRunning && confirmed && outcome == wire.DeliverDelivered && reason == ""
	if e.Outcome == wire.DeliverFailed || (e.Outcome == wire.DeliverDelivered && !finishingShell) {
		return false
	}
	if e.Outcome == wire.DeliverNotConfirmed && !(confirmed && outcome == wire.DeliverDelivered) {
		return false
	}
	if e.Outcome == outcome && e.Reason == reason {
		return false
	}
	if outcome != wire.DeliverWritten && outcome != wire.DeliverDelivered && outcome != wire.DeliverFailed && outcome != wire.DeliverNotConfirmed {
		return false
	}
	e.Outcome, e.Reason = outcome, reason
	if outcome == wire.DeliverWritten {
		e.Stage = deliveryStageWritten
	} else {
		e.TerminalAt = now
		e.Text, e.Attachments = "", nil
		if outcome != wire.DeliverNotConfirmed {
			e.Stage = deliveryStageResponded
		}
	}
	return true
}

// deliveryCore owns admission, FIFO scheduling, deadlines, withdrawal and
// settlement. Its caller holds mu. The transport only supplies availability,
// writing and receipt evidence. All callbacks execute under that same lock.
type deliveryCore struct {
	id         string
	mu         sync.Locker
	clock      deliveryClock
	led        *deliveryLedger
	fifo       *[]*deliveryItem
	inflight   **deliveryItem
	held       *[]*deliveryItem
	steering   **deliveryItem // offered to the running turn, unanswered; ACP only
	abortSteer func(*deliveryItem)
	steer      func() // offers the next held message after one was removed; ACP only
	prompts    *[]*deliveryItem
	joinReady  func(wire.TermDeliver) bool
	joinGate   func(wire.TermDeliver) bool
	join       func(*deliveryItem) wire.TermDelivered
	save       func() error
	closed     func() bool
	frozen     func() bool // R3: an upgrade drain froze writes; new inputs end as daemon_upgrading
	available  func() bool
	waitReason func() string
	start      func(*deliveryItem)
	emit       func(wire.TermDelivered)
	view       func(*deliveryItem, string, string)
	filter     func(string) string
	// initialClass：首条开场改走送达时它的类别，空 = 用户自己写的。
	initialClass string
}

func findDeliveryItem(items []*deliveryItem, id string) *deliveryItem {
	for _, it := range items {
		if it.id == id {
			return it
		}
	}
	return nil
}

func (c *deliveryCore) steered() *deliveryItem {
	if c.steering == nil {
		return nil
	}
	return *c.steering
}

func (c *deliveryCore) heldRemoved() {
	if c.steer != nil {
		c.steer()
	}
}

func (c *deliveryCore) find(id string) *deliveryItem {
	if it := c.steered(); it != nil && it.id == id {
		return it
	}
	if it := findDeliveryItem(*c.fifo, id); it != nil {
		return it
	}
	if c.held != nil {
		if it := findDeliveryItem(*c.held, id); it != nil {
			return it
		}
	}
	if c.prompts != nil {
		return findDeliveryItem(*c.prompts, id)
	}
	return nil
}

func removeDeliveryItem(items []*deliveryItem, item *deliveryItem) []*deliveryItem {
	for i, it := range items {
		if it == item {
			copy(items[i:], items[i+1:])
			items[len(items)-1] = nil
			return items[:len(items)-1]
		}
	}
	return items
}

func (c *deliveryCore) remove(it *deliveryItem) {
	*c.fifo = removeDeliveryItem(*c.fifo, it)
	if c.held != nil {
		*c.held = removeDeliveryItem(*c.held, it)
	}
	if c.steered() == it && it != nil {
		*c.steering = nil
	}
	if it.timer != nil {
		it.timer.Stop()
		it.timer = nil
	}
}
func (it *deliveryItem) source() string {
	if it.repl {
		return "repl"
	}
	return it.cmd.Source
}
func (c *deliveryCore) upsert(it *deliveryItem, stage string) (idx int, existed bool, old deliveryEntry) {
	text := ""
	if it.repl {
		text = c.filter(it.cmd.Text)
	}
	e := deliveryEntry{ID: it.id, Generation: it.receiptGeneration(), Hash: it.hash, Text: text, Stage: stage,
		Source: it.source(), AcceptedAt: it.acceptedAt, Attachments: it.cmd.Attachments, Sender: it.sender}
	if stage == deliveryStageHeld {
		e.Text, e.Attachments, e.Sender = "", nil, nil
	}
	if it.heldNative {
		e.Outcome, e.Reason = wire.DeliverWritten, wire.DeliverReasonNativeQueued
	}
	if it.hasDeadline {
		e.Deadline = it.deadline
	}
	if i, cur := c.led.entry(it.id); cur != nil {
		old = *cur
		c.led.Entries[i] = e
		return i, true, old
	}
	c.led.Entries = append(c.led.Entries, e)
	return len(c.led.Entries) - 1, false, old
}
func (c *deliveryCore) revert(idx int, existed bool, old deliveryEntry) {
	if existed {
		c.led.Entries[idx] = old
	} else {
		c.led.Entries = c.led.Entries[:idx]
	}
}
func (c *deliveryCore) reserved() int {
	n := 0
	count := func(items []*deliveryItem) {
		for _, it := range items {
			if _, e := c.led.entry(it.id); e == nil {
				n++
			}
		}
	}
	count(*c.fifo)
	if c.held != nil {
		count(*c.held)
	}
	if c.prompts != nil {
		count(*c.prompts)
	}
	if it := c.steered(); it != nil {
		count([]*deliveryItem{it})
	}
	return n
}
func (c *deliveryCore) reply(r wire.TermDelivered) wire.TermDelivered { c.emit(r); return r }
func (c *deliveryCore) accept(cmd wire.TermDeliver) wire.TermDelivered {
	cmd.Text = strings.ReplaceAll(cmd.Text, "\r\n", "\n")
	now := c.clock.Now()
	res := wire.TermDelivered{SessionID: c.id, DeliveryID: cmd.DeliveryID, Generation: cmd.Generation}
	fail := func(reason string) wire.TermDelivered {
		res.Outcome, res.Reason = wire.DeliverFailed, reason
		return c.reply(res)
	}
	textOK := deliveryTextValid(cmd.Text) || cmd.Text == "" && len(cmd.Attachments) > 0
	if cmd.DeliveryID == "" || utf8.RuneCountInString(cmd.DeliveryID) > 160 || !textOK || !attachmentsValid(cmd.Attachments) || cmd.QueuePolicy != "" && cmd.QueuePolicy != "wait" {
		return fail("invalid_text")
	}
	hash := deliveryHashOf(cmd)
	if maintainDeliveryLedger(c.led, now) {
		_ = c.save()
	}
	if t := c.led.tombstone(cmd.DeliveryID); t != nil {
		if t.Hash != hash && !(t.Hash == "" && t.Outcome == wire.DeliverFailed) && !isMemberNotice(cmd) {
			return fail(wire.DeliverReasonInvalid)
		}
		res.Outcome, res.Reason, res.Generation = t.Outcome, t.Reason, t.Generation
		return c.reply(res)
	}
	if _, e := c.led.entry(cmd.DeliveryID); e != nil {
		if e.Hash != hash && !(e.Stage == "canceled" && e.Hash == "") && !c.rewordNotice(cmd, hash) {
			return fail(wire.DeliverReasonInvalid)
		}
		if it := c.find(cmd.DeliveryID); it != nil {
			c.merge(it, cmd, now)
		}
		// merge can compact or append the ledger; reacquire the entry.
		_, e = c.led.entry(cmd.DeliveryID)
		return c.reply(e.report(c.id))
	}
	if it := c.find(cmd.DeliveryID); it != nil {
		if it.hash != hash && !c.rewordNotice(cmd, hash) {
			return fail(wire.DeliverReasonInvalid)
		}
		c.merge(it, cmd, now)
		if _, e := c.led.entry(it.id); e != nil {
			return c.reply(e.report(c.id))
		}
		res.Generation, res.Outcome, res.Reason = it.receiptGeneration(), wire.DeliverWaiting, c.waitReason()
		return c.reply(res)
	}
	joining := c.join != nil && cmd.Join && cmd.Generation != ""
	if joining && !c.joinGate(cmd) {
		res.Generation, res.Outcome, res.Reason = "", wire.DeliverWaiting, wire.WaitTurn
		return c.reply(res)
	}
	if c.frozen != nil && c.frozen() {
		return fail(wire.DSRErrorDaemonUpgrading)
	}
	if c.closed() {
		return fail(wire.DeliverReasonNotSent)
	}
	deadline, has, expired := wire.DeadlineFrom(now, cmd.DeadlineInMs)
	if expired {
		return fail("timeout")
	}
	if cmd.Generation == "" && (c.joinReady != nil && c.joinReady(cmd) || c.available() && len(*c.fifo) == 0 && *c.inflight == nil) {
		res.Outcome = wire.DeliverReady
		return c.reply(res)
	}
	ok, changed := c.led.ledgerRoom(now, c.reserved()+1)
	if changed {
		_ = c.save()
	}
	if !ok {
		return fail("ledger_full")
	}
	it := &deliveryItem{id: cmd.DeliveryID, cmd: cmd, hash: hash, acceptedAt: now, stage: deliveryStageAccepted, attachments: cmd.Attachments}
	if sender := deliverySenderOf(cmd, c.initialClass); sender.Kind == wire.ConvSenderSystem {
		it.sender = &sender
	}
	if has {
		it.deadline, it.hasDeadline = deadline, true
	}
	if joining {
		return c.join(it)
	}
	if has {
		c.arm(it, now)
	}
	*c.fifo = append(*c.fifo, it)
	c.view(it, "fifo", "")
	c.pump()
	if it.stage == deliveryStageAccepted && c.find(it.id) == it {
		res.Outcome, res.Reason = wire.DeliverWaiting, c.waitReason()
		return c.reply(res)
	}
	if _, e := c.led.entry(it.id); e != nil {
		return e.report(c.id)
	}
	return res
}
func (c *deliveryCore) merge(it *deliveryItem, cmd wire.TermDeliver, now time.Time) {
	if it.stage != deliveryStageAccepted || cmd.Join || isMemberNotice(cmd) && cmd.Generation == "" {
		return
	}
	// A generation may be supplied once; replay cannot change the identity of an accepted input.
	if it.cmd.Generation == "" && it.receiptGen == "" {
		it.cmd.Generation = cmd.Generation
	}
	if it.cmd.Generation == "" {
		it.readyAsked = false
	}
	if dl, has, expired := wire.DeadlineFrom(now, cmd.DeadlineInMs); has {
		if expired {
			dl = now
		}
		if !it.hasDeadline || dl.Before(it.deadline) {
			it.deadline, it.hasDeadline = dl, true
			c.arm(it, now)
		}
	}
	c.pump()
}
func (c *deliveryCore) arm(it *deliveryItem, now time.Time) {
	if it.timer != nil {
		it.timer.Stop()
	}
	it.timer = c.clock.AfterFunc(max(it.deadline.Sub(now), 0), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.steered() == it {
			it.expired = true
			c.abortSteer(it)
			return
		}
		if (it.stage != deliveryStageAccepted && it.stage != deliveryStageHeld) || c.find(it.id) != it {
			return
		}
		c.remove(it)
		c.finish(it, wire.DeliverFailed, "timeout", true, false)
		c.pump()
		c.heldRemoved()
	})
}
func (c *deliveryCore) pump() {
	for c.available() && *c.inflight == nil && len(*c.fifo) > 0 {
		it := (*c.fifo)[0]
		if it.hasDeadline && !c.clock.Now().Before(it.deadline) {
			c.remove(it)
			c.finish(it, wire.DeliverFailed, "timeout", true, false)
			continue
		}
		if !it.repl && it.cmd.Generation == "" && it.receiptGen == "" {
			if !it.readyAsked {
				it.readyAsked = true
				c.emit(wire.TermDelivered{SessionID: c.id, DeliveryID: it.id, Outcome: wire.DeliverReady})
			}
			return
		}
		idx, existed, old := c.upsert(it, deliveryStageWriting)
		if err := c.save(); err != nil {
			c.revert(idx, existed, old)
			c.remove(it)
			c.finish(it, wire.DeliverFailed, wire.DeliverReasonNotSent, true, false)
			continue
		}
		c.remove(it)
		it.stage = deliveryStageWriting
		*c.inflight = it
		c.view(it, "sending", "")
		c.start(it)
		return
	}
}
func (c *deliveryCore) written(it *deliveryItem) {
	it.stage = deliveryStageWritten
	_, e := c.led.entry(it.id)
	if e != nil && it.heldNative {
		e.Stage = deliveryStageWritten
		_ = c.save()
		return
	}
	if e == nil || e.Stage == deliveryStageWritten && e.Outcome == "" || !advanceDelivery(e, wire.DeliverWritten, "", c.clock.Now(), false) {
		return
	}
	// Progress lives in Stage in the queue ledger. Keep Outcome empty until a
	// result exists, so a rollback reader also recovers a possibly written input
	// as uncertain instead of mistaking "written" for a finished delivery.
	e.Outcome = ""
	_ = c.save()
	c.view(it, "written", "")
	c.emit(e.report(c.id))
}

// advance also covers compacted entries, preserving original identity.
func (l *deliveryLedger) advance(id, outcome, reason string, now time.Time, confirmed bool) bool {
	if _, e := l.entry(id); e != nil {
		return advanceDelivery(e, outcome, reason, now, confirmed)
	}
	if t := l.tombstone(id); t != nil {
		e := deliveryEntry{Outcome: t.Outcome, Reason: t.Reason, TerminalAt: t.TerminalAt}
		if !advanceDelivery(&e, outcome, reason, now, confirmed) {
			return false
		}
		t.Outcome, t.Reason, t.TerminalAt = e.Outcome, e.Reason, e.TerminalAt
		return true
	}
	return false
}
func (c *deliveryCore) settle(it *deliveryItem, outcome, reason string, confirmed bool) bool {
	if _, e := c.led.entry(it.id); e == nil && c.led.tombstone(it.id) == nil {
		c.led.Entries = append(c.led.Entries, deliveryEntry{ID: it.id, Generation: it.receiptGeneration(), Hash: it.hash, Source: it.source(), AcceptedAt: it.acceptedAt, Stage: it.stage})
	}
	if !c.led.advance(it.id, outcome, reason, c.clock.Now(), confirmed) {
		return false
	}
	if _, entry := c.led.entry(it.id); entry != nil {
		entry.TurnDoneFollows = it.turnDoneFollows
		if it.receiptVia != "" {
			entry.Via = it.receiptVia
		}
	}
	_ = c.save()
	return true
}
func (c *deliveryCore) finish(it *deliveryItem, outcome, reason string, emit, confirmed bool) bool {
	if it.timer != nil {
		it.timer.Stop()
		it.timer = nil
	}
	if !c.settle(it, outcome, reason, confirmed) {
		return false
	}
	if emit {
		c.emit(wire.TermDelivered{SessionID: c.id, DeliveryID: it.id, Generation: it.receiptGeneration(), Outcome: outcome, Reason: reason, Via: it.receiptVia, TurnDoneFollows: it.turnDoneFollows})
	}
	c.view(it, deliveryViewState(outcome, reason), reason)
	return true
}
func (c *deliveryCore) cancel(cmd wire.TermDeliveryCancel) wire.TermDelivered {
	res := wire.TermDelivered{SessionID: c.id, DeliveryID: cmd.DeliveryID}
	if t := c.led.tombstone(cmd.DeliveryID); t != nil {
		res.Outcome, res.Reason, res.Generation = t.Outcome, t.Reason, t.Generation
		return c.reply(res)
	}
	if _, e := c.led.entry(cmd.DeliveryID); e != nil && (e.Outcome == wire.DeliverDelivered || e.Outcome == wire.DeliverFailed || e.Outcome == wire.DeliverNotConfirmed) {
		return c.reply(e.report(c.id))
	}
	if it := c.steered(); it != nil && it.id == cmd.DeliveryID {
		// No receipt until the agent answers: an early "written" would erase the pending withdrawal upstream.
		it.withdrawn = true
		c.abortSteer(it)
		res.Outcome, res.Reason, res.Generation = wire.DeliverWritten, wire.DeliverReasonNativeQueued, it.receiptGeneration()
		return res
	}
	it := c.find(cmd.DeliveryID)
	if it != nil && (it.stage == deliveryStageAccepted || it.stage == deliveryStageHeld) {
		c.remove(it)
		reason := "canceled"
		if it.hasDeadline && !c.clock.Now().Before(it.deadline) {
			reason = "timeout"
		}
		c.finish(it, wire.DeliverFailed, reason, false, false)
		res.Outcome, res.Reason, res.Generation = wire.DeliverFailed, reason, it.receiptGeneration()
		c.pump()
		c.heldRemoved()
		return c.reply(res)
	}
	if active := *c.inflight; active != nil && active.id == cmd.DeliveryID {
		it = active
	}
	if it != nil {
		if it.writeReturned {
			if it.heldNative {
				res.Reason = wire.DeliverReasonNativeQueued
			}
			res.Outcome, res.Generation = wire.DeliverWritten, it.receiptGeneration()
			return c.reply(res)
		}
		it.answeredEarly = true
		c.settle(it, wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, false)
		res.Outcome, res.Reason, res.Generation = wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, it.receiptGeneration()
		return c.reply(res)
	}
	if _, e := c.led.entry(cmd.DeliveryID); e != nil {
		return c.reply(e.report(c.id))
	}
	if ok, _ := c.led.ledgerRoom(c.clock.Now(), 1); ok {
		c.led.Entries = append(c.led.Entries, deliveryEntry{ID: cmd.DeliveryID, Stage: "canceled", Outcome: wire.DeliverFailed, Reason: "canceled", TerminalAt: c.clock.Now()})
		_ = c.save()
	}
	res.Outcome, res.Reason = wire.DeliverFailed, "canceled"
	return c.reply(res)
}

// A start is accepted in the relay reader, before an asynchronous launch can
// observe a missing process. The launch completion wakes retained input.
func (l *RelayLink) prepareDeliveryStart(cmd wire.SessionStart) func() {
	if l.sup == nil || cmd.RequestedSessionID == "" {
		return func() {}
	}
	return l.sup.markStartingRun(cmd.RequestedSessionID, cmd.RunID)
}

type deliveryClock interface {
	Now() time.Time
	AfterFunc(time.Duration, func()) deliveryTimer
}
type deliveryTimer interface{ Stop() bool }

func deliveryHasResult(outcome string) bool {
	return outcome == wire.DeliverDelivered || outcome == wire.DeliverFailed || outcome == wire.DeliverNotConfirmed
}

func deliveryViewState(outcome, reason string) string {
	switch outcome {
	case wire.DeliverDelivered:
		return "delivered"
	case wire.DeliverNotConfirmed:
		return "uncertain"
	case wire.DeliverWritten:
		return "written"
	case wire.DeliverFailed:
		return "failed"
	}
	return outcome
}

// restore never resends a possibly written input. Only admitted, unwritten
// inputs can re-enter the queue, with their original local deadline.
func (c *deliveryCore) restore() (recovered []wire.TermDelivered) {
	for i := range c.led.Entries {
		e := &c.led.Entries[i]
		if deliveryHasResult(e.Outcome) {
			continue
		}
		switch e.Stage {
		case deliveryStageHeld:
			advanceDelivery(e, wire.DeliverFailed, wire.DeliverReasonReturnedToStaged, c.clock.Now(), false)
			recovered = append(recovered, e.report(c.id))
		case deliveryStageWriting, deliveryStageWritten:
			advanceDelivery(e, wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, c.clock.Now(), false)
			if e.Source != "repl" {
				recovered = append(recovered, e.report(c.id))
			}
		case deliveryStageAccepted:
			it := &deliveryItem{id: e.ID, hash: e.Hash, repl: e.Source == "repl", acceptedAt: e.AcceptedAt, stage: deliveryStageAccepted, attachments: e.Attachments, sender: e.Sender,
				cmd: wire.TermDeliver{SessionID: c.id, DeliveryID: e.ID, Text: e.Text, Source: e.Source, Generation: e.Generation, Attachments: e.Attachments}}
			if !e.Deadline.IsZero() {
				it.deadline, it.hasDeadline = e.Deadline, true
				c.arm(it, c.clock.Now())
			}
			*c.fifo = append(*c.fifo, it)
			if it.repl {
				c.view(it, "fifo", "")
			}
		}
	}
	return recovered
}

// deadline metadata is retained only for admitted inputs. An invalid replay
// cannot shorten another input's lifetime or consume admission capacity.
func (q *termDeliveryQueue) inheritDeadlineLocked(now time.Time, cmd wire.TermDeliver) {
	if dl, has, _ := wire.DeadlineFrom(now, cmd.DeadlineInMs); has {
		key := cmd.SessionID + "\x00" + cmd.DeliveryID
		if old, ok := q.deadlines[key]; !ok || dl.Before(old) {
			q.deadlines[key] = dl
			q.wakeLocked(cmd.SessionID)
		}
	}
}
