// Package convproj 把智能体自己的原生对话记录（Claude Code transcript、Codex rollout）
// 投影成统一的对话条目。
//
// 它只收「完整的一行记录」，不 import 屏幕 / 终端模拟器（I1）；读文件、游标、重启续读在
// apps/kite-daemon 的读取器里，这里不碰磁盘。
package convproj

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

const (
	VendorClaude = "claude-code"
	VendorCodex  = "codex"
	// VendorDSH 是 DeepSeek Harness（ACP 承载）。它没有原生记录文件可读：条目由 daemon 的 ACP 后端直接喂进来（dsh.go）。
	VendorDSH = "deepseek-harness"
)

// SupportReason 是 Snapshot.Support.Reason 的取值（码，不是文案）。
const (
	ReasonShapeMismatch   = "shape_mismatch"   // 这一个会话的记录形态与形态表不符
	ReasonUnsupportedKind = "unsupported_kind" // 这个智能体没有可读的结构化记录
	// ReasonVersionUnsupported 表示识别出原生记录版本，但当前实现无法投影该版本。
	ReasonVersionUnsupported = "version_unsupported"
)

// Options 是投影的外部依赖。所有 Sink 都在 Projection 的锁外调用，可以放心做 IO。
type Options struct {
	Commands  []wire.ConvCommand
	SessionID string
	Cwd       string
	Vendor    string
	Version   string
	// Epoch 缺省取随机串；整体重建（daemon 重启、换文件、降级）时由调用方给新的。
	Epoch        string
	Sink         func(wire.ConvDelta)
	TurnSink     func(wire.ConvTurn)
	PromptSink   func(promptID string, atMs int64)
	UserFactSink func([]UserFact)
	// PermissionSink 收终端当前的权限档，取智能体自己记录里的叫法。
	PermissionSink func(mode string)
	ModelErrorSink func(ModelError)
	ShapeSink      func(wire.ConvShape)
	SubtaskSink    func(wire.ConvSubtaskSummary)
	Ingest         func(IngestProgress)
	IngestItem     func(wire.ConvItem) bool
	BodySink       func(ConvBody)
	// Mask 在截断之前先遮住整段文字里的密钥：被截断边界劈成两半的值，事后就认不出来了。
	Mask func(string) string
	// ReportFrom（毫秒时间戳）之前开始的轮是历史，不上报 conv.turn（重启续读、续接会话挂上的旧记录）。
	ReportFrom int64
	// PairSink 通知送达配对进展（queued / paired）。
	PairSink func(PairEvent)
	Pairing  *Pairing
	// LateApprovalResultSink 只记已 ended 的审批收到迟到结果；不再改变卡的终态。
	LateApprovalResultSink func(menuID string)
	// Now 取时钟（毫秒）。缺省用系统时间；测试里注入虚拟时钟。
	Now func() int64
	// Ledger 落盘配对结果，重放 / 重启后按条目编号套回；为空时只在内存里认（配对只在当次有效）。
	Ledger Ledger
	// Child：子任务自己的过程投影（读它的原生记录，Claude 的 sidechain 记录在这里才进条目）。
	// 不配对送达、不接一轮 / 形态 / 子任务汇总上报、不落盘配对结果；等待卡只来自 OpenWaiting，子任务投影不会被调用。
	Child bool
}

type UserFact struct {
	Kind string
	AtMs int64
}

const (
	UserFactPrompt       = "prompt"
	UserFactLocalCommand = "local_command"
	UserFactCompact      = "compact"
)

// ModelError is a live native record ending a turn with a model error.
type ModelError struct {
	TurnKey, PromptID, Native, Message string
	At                                 int64
}

// Projection 是一个会话的对话投影。所有方法并发安全。
type Projection struct {
	mu                 sync.Mutex
	opt                Options
	st                 *store
	itemCount          atomic.Int64
	navMemo            *navMemo
	impl               vendorImpl
	lastSubtaskSummary *wire.ConvSubtaskSummary
	processExited      bool
	bodies             []ConvBody
	userFacts          []UserFact
	permission         string // 待上报的权限档，同一批里后写的为准

	srcPath string // 当前读的记录文件，配对的偏移比较用
	// nativeQueued：智能体自己的输入排队里还有几句（Claude 记录里的 queue-operation 累计：enqueue +1，
	// dequeue / remove / popAll 各 −1，popAll 是一句一行）。停止时据此决定要不要先把它们撤回输入框。
	nativeQueued int
	// popped：从排队撤回输入框的各句原文（popAll 一句一行，按记录先后），由 TakePopped 取走。重放历史时不记。
	popped []string

	// 账本里读出来（以及这次运行里配上）的历史配对，按记录条目编号；整体重建后重放时据此套回云鸢送达时的身份。
	restored map[string]PairRecord
	// replaying：整体重建时把前半段重喂一遍，不重报一轮与历史配对。
	replaying bool
	// lineSlim 是正在投影的这一行的瘦身统计（nil = 原样），只在 feedLineLocked 期间有值。
	lineSlim *Slim

	// 一轮的状态机
	turnID                  string // 当前轮（开着，或最近一轮）的条目编号
	turnKey                 string
	turnPrompt              string
	turnOpen                bool
	stopClosed              string // 经停止后的输入框收束的轮次编号
	turnStart               int64
	idleCompacting          *wire.ConvCompacting
	idleCompactEmitted      *wire.ConvCompacting
	idleCompactAt           time.Time
	compactMissingSince     time.Time
	compactScreenSeen       bool
	compactStatusOther      bool
	compactScreenSuppressed bool

	openActions    map[string]struct{} // 还没有结果的动作
	openShells     map[string]struct{} // 还没有输出的用户命令（终端里的 `!`）
	openWaits      map[string]struct{} // 还开着的等待
	endedApprovals map[string]string   // 已 ended 的审批：动作编号 → 菜单编号，仅用于迟到结果日志
	qs             map[string]*qState  // 提问卡的私有信息，按卡编号（q:<tool_use_id>）；卡收起时清掉

	live liveState // 进行中层（live.go）

	degraded        *wire.ConvShape
	unknownCounts   map[string]int
	reportedUnknown map[string]int

	// 锁内攒着、锁外送出的东西
	turnReports         []wire.ConvTurn
	modelErrors         []ModelError
	shapes              []wire.ConvShape
	pairs               []PairEvent
	lateApprovalResults []string

	// 送出顺序：每次在锁内取出的一包按取出的先后编号，锁外按编号顺序依次送，多路生产者（tailer、钩子 socket、
	// 定时补时钟、菜单）并发时也不会让后取出的一包抢先——网页按 rev 连续应用，乱序会触发整份重取。
	outSeq uint64 // 下一包的编号（p.mu 保护）
	// resets counts Seed and Reset calls; each ingest progress carries the
	// count it was taken under, so the uploader can drop one that a later
	// Seed or Reset made stale while it waited behind another delivery.
	resets atomic.Uint64

	sendMu      sync.Mutex
	sendPending map[uint64]outbox
	sendNext    uint64
	sending     bool
}

type navMemo struct {
	rev   int64
	epoch string
	index wire.ConvIndex
}

// vendorImpl 是各家记录到统一条目的映射。
type vendorImpl interface {
	feed(p *Projection, line []byte, off, end int64)
}

// VendorSupport 是机器清单里「这家有没有可读的结构化记录」：只看是哪家，不看版本——
// 新版本默认可用，哪个会话的记录形态不符，由那个会话自己降级并上报。
func VendorSupport(vendor, version string) wire.ConvSupport {
	switch vendor {
	case VendorOpenCode:
		if openCodeVersion2(version) {
			return wire.ConvSupport{Vendor: vendor, Version: version, Supported: true}
		}
		if major := OpenCodeMajor(version); major > 0 && major < 2 {
			return wire.ConvSupport{Vendor: vendor, Version: version, Reason: ReasonVersionUnsupported}
		}
	case VendorClaude, VendorCodex, VendorDSH:
		return wire.ConvSupport{Vendor: vendor, Version: version, Supported: true}
	}
	return wire.ConvSupport{Vendor: vendor, Version: version, Reason: ReasonUnsupportedKind}
}

// New 建一个投影。vendor 不认识时返回的投影永远不支持（Reason=unsupported_kind）。
func New(opt Options) *Projection {
	if opt.Epoch == "" {
		opt.Epoch = NewEpoch()
	}
	if opt.Child {
		opt.Pairing, opt.Ledger, opt.PairSink = nil, nil, nil
		opt.Sink, opt.TurnSink, opt.ShapeSink, opt.SubtaskSink, opt.LateApprovalResultSink = nil, nil, nil, nil, nil
		opt.Ingest, opt.BodySink = nil, nil
	}
	p := &Projection{
		opt:             opt,
		st:              newStore(opt.SessionID, opt.Epoch),
		openActions:     map[string]struct{}{},
		openShells:      map[string]struct{}{},
		openWaits:       map[string]struct{}{},
		endedApprovals:  map[string]string{},
		live:            newLiveState(),
		unknownCounts:   map[string]int{},
		reportedUnknown: map[string]int{},
		restored:        map[string]PairRecord{},
		sendPending:     map[uint64]outbox{},
	}
	if opt.Ingest != nil {
		p.st.seed(0, wire.ConvCursor{}, nil)
	}
	if opt.Ledger != nil {
		for _, r := range opt.Ledger.Load() {
			p.restored[r.ItemID] = r
		}
	}
	switch opt.Vendor {
	case VendorClaude:
		p.impl = newClaudeImpl()
	case VendorCodex:
		p.impl = newCodexImpl()
	case VendorDSH:
		p.impl = dshImpl{}
	case VendorOpenCode:
		if openCodeVersion2(opt.Version) {
			p.impl = newOpenCodeImpl()
		}
	}
	return p
}

// NewEpoch 生成一个新的纪元编号。
func NewEpoch() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// NoteDropped 记一行整条没进对话（读取器瘦身失败）：诊断里是 oversize_line，field 为「记录类型/原因」。
func (p *Projection) NoteDropped(d Drop) {
	p.mu.Lock()
	p.unknownField("oversize_line", d.RecordType+"/"+d.Reason)
	p.mu.Unlock()
}

// SetSource 告诉投影现在读的是哪份记录文件（配对的偏移只在同一份文件里可比）。
func (p *Projection) SetSource(path string) {
	p.mu.Lock()
	p.srcPath = path
	if i := p.st.ingest; i != nil {
		base := filepath.Base(path)
		file := slices.Index(i.cursor.Files, base)
		if file == -1 {
			file = len(i.cursor.Files)
			i.cursor.Files = append(i.cursor.Files, base)
		}
		if file != i.cursor.File {
			i.cursor.File, i.cursor.ReadOff, i.cursor.Anchor = file, 0, ""
			i.current = ingestPoint{src: wire.ConvSrc{File: file}}
		}
	}
	p.mu.Unlock()
}

// Muted 开关：补读历史时不发变化帧（还没有人拿着旧状态），读完由调用方推一份快照。
func (p *Projection) Muted(on bool) {
	p.mu.Lock()
	p.st.muted = on
	p.mu.Unlock()
}

// Replaying 开关：整体重建重放期间不上报一轮；新登记的送达仍按原生输入确认。
func (p *Projection) Replaying(on bool) {
	p.mu.Lock()
	p.replaying = on
	p.mu.Unlock()
}

// cut 先遮密钥（超长才需要，同 convClip 的口径），再按 UTF-8 边界截断。
func (p *Projection) cut(s string, n int) string {
	if p.opt.Mask != nil && len(s) > n {
		s = p.opt.Mask(s)
	}
	return cutText(s, n)
}

// Supported 说明投影现在能不能用，以及不能用的原因码。
func (p *Projection) Supported() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.supportLocked()
}

func (p *Projection) supportLocked() (bool, string) {
	switch {
	case p.impl == nil:
		if reason := VendorSupport(p.opt.Vendor, p.opt.Version).Reason; reason != "" {
			return false, reason // OpenCode 1.x：与发现阶段同一个原因码（version_unsupported）
		}
		return false, ReasonUnsupportedKind
	case p.degraded != nil:
		return false, ReasonShapeMismatch
	}
	return true, ""
}

// SetCommands installs the capabilities observed when the live session opens.
func (p *Projection) SetCommands(commands []wire.ConvCommand) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opt.Commands = slices.Clone(commands)
}

// Snapshot 按请求取一段当前链上的条目。
func (p *Projection) Snapshot(req wire.ConvSnapshotRequest) wire.ConvSnapshot {
	return p.snapshot(req, 0, false)
}

// TailSnapshot returns the current live layers and the entries beyond through.
func (p *Projection) TailSnapshot(req wire.ConvSnapshotRequest, through int64) wire.ConvSnapshot {
	return p.snapshot(req, through, true)
}

func (p *Projection) snapshot(req wire.ConvSnapshotRequest, through int64, tail bool) wire.ConvSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	ok, reason := p.supportLocked()
	snap := wire.ConvSnapshot{
		SessionID:  p.opt.SessionID,
		RequestID:  req.RequestID,
		Epoch:      p.st.epoch,
		Rev:        p.st.rev,
		LastSeq:    p.st.lastSeq,
		Support:    wire.ConvSupport{Vendor: p.opt.Vendor, Version: p.opt.Version, Supported: ok, Reason: reason},
		Items:      []wire.ConvItem{},
		Compacting: p.idleCompacting,
	}
	if !ok {
		return snap
	}
	snap.Support.Features = []string{wire.ConvFeatureNavV1}
	if wire.ShellVendor(p.opt.Vendor) {
		snap.Support.Features = append(snap.Support.Features, wire.ConvFeatureShellV1)
	}
	if cmds := wire.VerifiedSlashCommands(p.opt.Vendor); len(cmds) > 0 {
		snap.Support.Features = append(snap.Support.Features, wire.ConvFeatureSlashV1)
		snap.Support.SlashCommands = cmds
	}
	if len(p.opt.Commands) > 0 {
		snap.Support.Features = append(snap.Support.Features, wire.ConvFeatureCommandV1)
		snap.Support.Commands = slices.Clone(p.opt.Commands)
	}
	if tail {
		snap.Tail, snap.Through = true, through
		// The turn and the live layer share a quarter of the frame; their long
		// texts are cut the same way as an oversized first item.
		if turn := p.st.get(p.turnID); turn != nil {
			item, _ := fitItemJSON(*turn, TailBudgetBytes/8)
			snap.Turn = &item
		}
		if live := p.liveViewLocked(); len(live.Actions) > 0 || live.Queue != nil || live.TurnID != "" {
			snap.Live = copyLive(live)
			for i := range snap.Live.Actions {
				snap.Live.Actions[i], _ = fitItemJSON(snap.Live.Actions[i], TailBudgetBytes/8/len(snap.Live.Actions))
			}
		}
		// One tail frame holds at most TailMaxItems items and TailBudgetBytes;
		// More tells the client to continue with AfterSeq at the last item.
		limit := TailMaxItems
		if req.Limit > 0 {
			limit = min(limit, req.Limit)
		}
		budget := TailBudgetBytes - 1<<10
		if base, err := json.Marshal(snap); err == nil {
			budget -= len(base)
		}
		from := max(through, req.AfterSeq)
		for _, item := range p.st.order {
			if item.Seq > from || req.AfterSeq == 0 && item.Kind == wire.ConvKindWaiting && item.State == wire.ConvWaitOpen {
				entry := *item
				raw, err := json.Marshal(entry)
				if err != nil {
					continue
				}
				if len(snap.Items) >= limit || len(snap.Items) > 0 && len(raw)+1 > budget {
					snap.More = true
					break
				}
				// The first item always goes out, so it alone is cut to fit;
				// a body reference it carries still opens the full text.
				if len(raw)+1 > budget {
					entry, raw = fitItemJSON(entry, budget-1)
				}
				budget -= len(raw) + 1
				snap.Items = append(snap.Items, entry)
			}
		}
		return snap
	}
	if req.Index || req.IndexOnly {
		if p.navMemo == nil || p.navMemo.rev != p.st.rev || p.navMemo.epoch != p.st.epoch {
			p.navMemo = &navMemo{rev: p.st.rev, epoch: p.st.epoch, index: navAll(p.st.order)}
		}
		index := navPage(p.navMemo.index, req.IndexSinceSeq)
		snap.Index = &index
	}
	if !req.TurnOnly && !req.IndexOnly {
		delta := req.AroundSeq == 0 && (req.SinceRev > 0 || (req.SinceRev == 0 && req.Epoch != "" && req.Epoch == p.st.epoch))
		if delta {
			items, retracted, ok := p.st.deltaWindow(req)
			if ok {
				snap.Delta = true
				snap.Items = items
				snap.Retracted = retracted
			} else {
				snap.Items, snap.OlderSeq, snap.More = p.st.window(req)
			}
		} else {
			snap.Items, snap.OlderSeq, snap.More = p.st.window(req)
		}
	}
	if req.BeforeSeq == 0 && req.AroundSeq == 0 && !(req.AfterSeq > 0 && snap.More) {
		if cur := p.st.get(p.turnID); cur != nil && cur.Kind == wire.ConvKindTurn {
			turn := *cur
			snap.Turn = &turn
		}
		if v := p.liveViewLocked(); v.TurnID != "" {
			snap.Live = copyLive(v)
		}
	}
	return snap
}

// Reset 整体重建：换新纪元、清空条目与一轮状态，seq 接着往后编（不回退）。Codex 回滚换了文件、
// 读取器要把「沿用的前半段 + 新文件」重新喂一遍时用；不发变化帧，重建完由调用方推快照。
func (p *Projection) Reset(epoch string) {
	p.mu.Lock()
	p.resets.Add(1)
	var rebuild *wire.ConvRebuild
	var committed []wire.ConvSeqID
	if i := p.st.ingest; i != nil {
		rebuild = &wire.ConvRebuild{NewGen: i.cursor.Gen + 1}
		committed = make([]wire.ConvSeqID, 0, len(i.published)+len(i.committed))
		for _, item := range i.committed {
			committed = append(committed, item)
		}
		for id, version := range i.published {
			if item := p.st.get(id); item != nil {
				committed = append(committed, wire.ConvSeqID{Seq: item.Seq, IDHash: itemIDHash(id), Ver: version})
			}
		}
	}
	p.resetLocked(epoch)
	if rebuild == nil {
		p.mu.Unlock()
		return
	}
	p.st.seed(p.st.lastSeq, wire.ConvCursor{Gen: rebuild.NewGen}, committed)
	p.st.ingest.rebuildCarry = true
	o := p.takeOutLocked()
	o.ingest = &IngestProgress{Rebuild: rebuild, Resets: p.resets.Load()}
	p.mu.Unlock()
	p.deliver(o)
}

// SettleRebuild hides committed items that the replacement history did not
// contain, and moves the carried ones to the new generation and source.
func (p *Projection) SettleRebuild() {
	p.mu.Lock()
	i := p.st.ingest
	if i == nil || !i.rebuildCarry {
		p.mu.Unlock()
		return
	}
	i.rebuildCarry = false
	i.settled = true
	for _, item := range p.st.order {
		if _, ok := i.carried[item.ID]; ok && item.Ver == i.published[item.ID] {
			i.reanchor = append(i.reanchor, wire.ConvReanchor{ID: item.ID, Seq: item.Seq, Ver: item.Ver, Src: i.source[item.ID].src})
		}
	}
	i.carried = nil
	if len(i.committed) == 0 {
		out := p.takeOutLocked()
		p.mu.Unlock()
		p.deliver(out)
		return
	}
	for _, item := range p.st.order {
		delete(i.committed, itemIDHash(item.ID))
	}
	seqs := make([]int64, 0, len(i.committed))
	for _, item := range i.committed {
		seqs = append(seqs, item.Seq)
	}
	i.committed = nil
	slices.Sort(seqs)
	firstHide := len(i.hides)
	for _, seq := range seqs {
		if n := len(i.hides); n > firstHide && seq <= i.hides[n-1].To+1 {
			i.hides[n-1].To = max(i.hides[n-1].To, seq)
		} else {
			i.hides = append(i.hides, wire.ConvSeqRange{From: seq, To: seq})
		}
	}
	i.advanced = true
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// HoldCommitted keeps the relay's committed versions while a history replay
// updates an item more than once. Released, the items are compared again: one
// that replayed to no more than its committed version is not sent again.
func (p *Projection) HoldCommitted(on bool) {
	p.mu.Lock()
	i := p.st.ingest
	if i == nil || i.holding == on {
		p.mu.Unlock()
		return
	}
	i.holding = on
	if on {
		p.mu.Unlock()
		return
	}
	for _, item := range p.st.order {
		if _, ok := i.committed[itemIDHash(item.ID)]; ok {
			i.dirty[item.ID] = struct{}{}
		}
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// Seed replaces the provisional projection at a server-confirmed cursor.
func (p *Projection) Seed(maxSeq int64, cursor wire.ConvCursor, committed []wire.ConvSeqID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resets.Add(1)
	p.resetLocked("")
	p.st.lastSeq = maxSeq
	p.st.seed(maxSeq, cursor, committed)
}

func (p *Projection) resetLocked(epoch string) {
	if epoch == "" {
		epoch = NewEpoch()
	}
	last, muted := p.st.lastSeq, p.st.muted
	p.st = newStore(p.opt.SessionID, epoch)
	p.itemCount.Store(0)
	p.st.lastSeq, p.st.muted = last, muted
	p.opt.Epoch = epoch
	p.processExited = false
	p.lastSubtaskSummary = nil
	switch p.opt.Vendor {
	case VendorClaude:
		p.impl = newClaudeImpl()
	case VendorCodex:
		p.impl = newCodexImpl()
	case VendorOpenCode:
		p.impl = newOpenCodeImpl()
	}
	p.turnID, p.turnOpen, p.turnStart = "", false, 0
	p.turnPrompt = ""
	p.idleCompacting = nil
	p.idleCompactEmitted = nil
	p.compactStatusOther = false
	p.idleCompactAt, p.compactMissingSince = time.Time{}, time.Time{}
	p.openActions, p.openWaits = map[string]struct{}{}, map[string]struct{}{}
	p.openShells = map[string]struct{}{}
	p.endedApprovals = map[string]string{}
	p.live = newLiveState()
	p.qs = nil
	p.degraded = nil
	p.unknownCounts = map[string]int{}
	p.turnReports, p.shapes, p.pairs = nil, nil, nil
	p.modelErrors = nil
	p.lateApprovalResults = nil
	p.bodies = nil
	p.userFacts, p.permission = nil, ""
}

// Epoch 与 Rev 给读取器在整体重建后判断用。
func (p *Projection) Epoch() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.st.epoch
}

// CurrentTurn 返回当前轮的编号与状态；还没有任何一轮返回空串。
func (p *Projection) CurrentTurn() (id, state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.turnID == "" {
		return "", ""
	}
	if it := p.st.get(p.turnID); it != nil {
		return it.ID, it.State
	}
	return "", ""
}

// HasUnfinalizedWork reports whether the running turn or an unanswered blocking
// approval is still open. As in through(), a queued question card and a tool
// left running by an earlier turn do not count.
func (p *Projection) HasUnfinalizedWork() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.turnOpen {
		if turn := p.st.get(p.turnID); turn != nil && !p.st.finalLocked(turn) {
			return true
		}
	}
	for _, item := range p.st.order {
		if item.Kind == wire.ConvKindWaiting && item.WaitKind == wire.ConvWaitApproval && !item.WaitQueued && item.State == wire.ConvWaitOpen {
			return true
		}
	}
	return false
}

// InterruptAtPrompt 收束同一轮已停在输入框的 Claude 对话。
func (p *Projection) InterruptAtPrompt(turnID string, at int64) bool {
	p.mu.Lock()
	if !p.turnOpen || p.turnID != turnID {
		p.mu.Unlock()
		return false
	}
	p.endTurnLocked(wire.ConvTurnInterrupted, p.turnKey, at, 0)
	p.stopClosed = turnID
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return true
}

// UserCount 数规范化文本等于 text 的用户条目个数（送达前提里「已经有几条」的原生版本）。
func (p *Projection) UserCount(text string) int {
	norm := NormalizeUserText(text)
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, it := range p.st.order {
		if it.Kind == wire.ConvKindUser && NormalizeUserText(it.Text) == norm {
			n++
		}
	}
	return n
}

// ProcessExited 进程没了：开着的轮记为「已结束」，还在跑的动作记为未知，开着的等待撤回。
func (p *Projection) ProcessExited(at int64) {
	p.mu.Lock()
	p.processExited = true
	p.clearCompactingLocked()
	p.endTurnLocked(wire.ConvTurnEnded, "", at, 0)
	p.retractRerunsLocked()
	if p.st.ingest != nil {
		p.settleOpenLocked(wire.ConvTurnEnded, at)
		// Some non-blocking questions remain open after their turn was closed.
		for id := range p.st.ingest.dirty {
			if it := p.st.get(id); it != nil && it.Kind == wire.ConvKindWaiting && it.State == wire.ConvWaitOpen {
				p.endQuestionLocked(it)
			}
		}
	}
	p.stopSubtasksLocked(at)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// EditPatch 取动作里第 index 处改动的差异原文。reason 非空表示取不到（见 wire.ConvEdit*）。
func (p *Projection) EditPatch(actionID string, index int) (path, patch, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.degraded != nil {
		return "", "", wire.ConvEditUnavailable
	}
	it := p.st.get(actionID)
	if it == nil || it.Kind != wire.ConvKindAction || index < 0 || index >= len(it.Changes) {
		return "", "", wire.ConvEditNotFound
	}
	c := it.Changes[index]
	ps := p.st.patches[actionID]
	if !c.Diffable || index >= len(ps) || ps[index] == "" {
		return c.Path, "", wire.ConvEditNotDiffable
	}
	return c.Path, ps[index], ""
}

// FlushUnknown 上报自上次报告以来有变化的未知记录类型及其累计次数。
func (p *Projection) FlushUnknown() {
	p.mu.Lock()
	p.flushUnknownLocked()
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

func (p *Projection) flushUnknownLocked() {
	types := make([]string, 0, len(p.unknownCounts))
	for t, count := range p.unknownCounts {
		if p.reportedUnknown[t] != count {
			types = append(types, t)
		}
	}
	sort.Strings(types)
	for _, t := range types {
		count := p.unknownCounts[t]
		p.reportedUnknown[t] = count
		recordType, field, _ := strings.Cut(t, unknownFieldSep)
		p.shapes = append(p.shapes, wire.ConvShape{SessionID: p.opt.SessionID, Vendor: p.opt.Vendor, Version: p.opt.Version, RecordType: recordType, Field: field, Count: count})
	}
}

// ── 以下都在锁内，供两家的映射使用 ─────────────────────────────────────────────

type outbox struct {
	subtasks            *wire.ConvSubtaskSummary
	seq                 uint64
	deltas              []wire.ConvDelta
	turns               []wire.ConvTurn
	modelErrors         []ModelError
	shapes              []wire.ConvShape
	pairs               []PairEvent
	lateApprovalResults []string
	ingest              *IngestProgress
	bodies              []ConvBody
	userFacts           []UserFact
	permission          string
}

// takeOutLocked 在锁内取出待送的包并领一个序号。取号后必须在解锁后配对调一次 deliver：
// 送出端按序号连续放行，领了号不交，之后所有帧都会卡在这个号后面。
func (p *Projection) takeOutLocked() outbox {
	p.itemCount.Store(int64(len(p.st.items)))
	o := outbox{seq: p.outSeq, deltas: p.flushLocked(), turns: p.turnReports, modelErrors: p.modelErrors, shapes: p.shapes, pairs: p.pairs, lateApprovalResults: p.lateApprovalResults}
	o.ingest, o.bodies = p.st.ingestProgress(p.opt.IngestItem), p.bodies
	if o.ingest != nil {
		o.ingest.Resets = p.resets.Load()
		for _, turn := range o.turns {
			if turn.State != wire.ConvTurnRunning {
				o.ingest.TurnEnded = true
			}
		}
	}
	p.bodies = nil
	o.userFacts, p.userFacts = p.userFacts, nil
	o.permission, p.permission = p.permission, ""
	if p.opt.SubtaskSink != nil {
		summary := p.subtasksLocked()
		if p.lastSubtaskSummary == nil || *p.lastSubtaskSummary != summary {
			p.lastSubtaskSummary = &summary
			o.subtasks = &summary
		}
	}
	p.outSeq++
	p.turnReports, p.shapes, p.pairs = nil, nil, nil
	p.modelErrors = nil
	p.lateApprovalResults = nil
	return o
}

// Resets reports how many times Seed and Reset have replaced the projection.
func (p *Projection) Resets() uint64 { return p.resets.Load() }

// ItemCount reports the number of projected items without taking the projection lock.
func (p *Projection) ItemCount() int { return int(p.itemCount.Load()) }

// deliver 按取出的先后把各包送出去。同一时刻只有一个送出者：别的 goroutine 交来的包（含 Sink 里回调进来产生的）
// 登记后立即返回，由正在送的那一个接着送完——先取出的包一定先送。
func (p *Projection) deliver(o outbox) {
	p.sendMu.Lock()
	p.sendPending[o.seq] = o
	if p.sending {
		p.sendMu.Unlock()
		return
	}
	p.sending = true
	p.sendMu.Unlock()
	clean := false
	defer func() {
		if !clean { // Sink 里 panic：放开送出权，别让此后所有的包都卡住
			p.sendMu.Lock()
			p.sending = false
			p.sendMu.Unlock()
		}
	}()
	for {
		p.sendMu.Lock()
		next, ok := p.sendPending[p.sendNext]
		if !ok { // 下一包的主人还没来交（它在锁内取了号、锁外还没走到这里）：它来了自己接着送
			p.sending = false
			p.sendMu.Unlock()
			clean = true
			return
		}
		delete(p.sendPending, p.sendNext)
		p.sendNext++
		p.sendMu.Unlock()
		p.send(next)
	}
}

func (p *Projection) send(o outbox) {
	if len(o.userFacts) != 0 && p.opt.UserFactSink != nil {
		p.opt.UserFactSink(o.userFacts)
	}
	if o.permission != "" {
		p.opt.PermissionSink(o.permission)
	}
	if o.subtasks != nil && p.opt.SubtaskSink != nil {
		p.opt.SubtaskSink(*o.subtasks)
	}
	for _, d := range o.deltas {
		if p.opt.Sink != nil {
			p.opt.Sink(d)
		}
	}
	for _, t := range o.turns {
		if p.opt.TurnSink != nil {
			p.opt.TurnSink(t)
		}
	}
	for _, e := range o.modelErrors {
		p.opt.ModelErrorSink(e)
	}
	for _, s := range o.shapes {
		if p.opt.ShapeSink != nil {
			p.opt.ShapeSink(s)
		}
	}
	for _, e := range o.pairs {
		if p.opt.PairSink != nil {
			p.opt.PairSink(e)
		}
	}
	for _, menuID := range o.lateApprovalResults {
		if p.opt.LateApprovalResultSink != nil {
			p.opt.LateApprovalResultSink(menuID)
		}
	}
	for _, body := range o.bodies {
		p.opt.BodySink(body)
	}
	if o.ingest != nil && p.opt.Ingest != nil {
		p.opt.Ingest(*o.ingest)
		if len(o.ingest.Final) > 0 {
			p.mu.Lock()
			// A package taken before a Seed or Reset must not clear the
			// replacement projection's notifications.
			if i := p.st.ingest; i != nil && o.ingest.Resets == p.resets.Load() {
				for _, seq := range o.ingest.Final {
					delete(i.notified, seq)
				}
			}
			p.mu.Unlock()
		}
	}
}

// ConvBody is held for delivery to the uploader outside the projection lock.
type ConvBody struct {
	Ref  wire.ConvBodyRef
	Text string
}

func (p *Projection) bodyRef(text string, previewLimit int) *wire.ConvBodyRef {
	if p.opt.BodySink == nil || p.st.ingest == nil || len(text) <= previewLimit {
		return nil
	}
	if p.opt.Mask != nil {
		text = p.opt.Mask(text)
	}
	text = redact.String(text)
	if len(text) <= previewLimit || len(text) > 8<<20 {
		return nil
	}
	sum := sha256.Sum256([]byte(text))
	ref := wire.ConvBodyRef{ID: hex.EncodeToString(sum[:]), Bytes: int64(len(text))}
	p.bodies = append(p.bodies, ConvBody{Ref: ref, Text: text})
	return &ref
}

// RejectBody removes an unavailable reference while keeping the original preview.
func (p *Projection) RejectBody(id string) {
	p.mu.Lock()
	for _, cur := range p.st.order {
		item := *cur
		changed := false
		if item.Result != nil && item.Result.Ref != nil && item.Result.Ref.ID == id {
			result := *item.Result
			result.Ref, item.Result = nil, &result
			changed = true
		}
		if item.Shell != nil && item.Shell.Ref != nil && item.Shell.Ref.ID == id {
			shell := *item.Shell
			shell.Ref, item.Shell = nil, &shell
			changed = true
		}
		changesCloned := false
		for i, change := range item.Changes {
			if change.Ref != nil && change.Ref.ID == id {
				if !changesCloned {
					item.Changes = slices.Clone(item.Changes)
					changesCloned = true
				}
				item.Changes[i].Ref = nil
				changed = true
			}
		}
		if changed {
			p.st.put(item)
		}
	}
	o := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(o)
}

func (p *Projection) resultPreview(text string) string {
	if p.opt.BodySink == nil {
		return p.cut(text, maxPreview)
	}
	if p.opt.Mask != nil {
		text = p.opt.Mask(text)
	}
	if len(text) <= maxPreview {
		return text
	}
	return cutText(text, maxPreview-len("…"))
}

// IngestItems gathers the current final versions for the uploader.
func (p *Projection) IngestItems(seqs []int64, withheld []int64) ([]wire.ConvIngestItem, int64, wire.ConvCursor) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ingestItemsLocked(seqs, withheld)
}

type IngestPosition struct {
	Through int64
	Cursor  wire.ConvCursor
}

// IngestBatch captures the item versions and the cursor for every possible cut
// in a batch while the native reader is at a single projection revision.
func (p *Projection) IngestBatch(seqs []int64, limit int) ([]wire.ConvIngestItem, []IngestPosition) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := min(len(seqs), limit)
	items, through, cursor := p.ingestItemsLocked(seqs[:n], seqs[n:])
	positions := make([]IngestPosition, len(items)+1)
	for i := len(items); i >= 0; i-- {
		positions[i] = IngestPosition{Through: through, Cursor: cursor}
		if i > 0 {
			it := items[i-1].Item
			through = min(through, it.Seq-1)
			point := p.st.ingest.source[it.ID]
			if point.src.File < cursor.File || point.src.File == cursor.File && point.off < cursor.ReadOff {
				cursor.File, cursor.ReadOff, cursor.Anchor = point.src.File, point.off, point.anchor
			}
		}
	}
	return items, positions
}

func (p *Projection) ReconcileIngest(committed []wire.ConvSeqID) []int64 {
	versions := make(map[string]int64, len(committed))
	for _, item := range committed {
		versions[item.IDHash] = item.Ver
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var seqs []int64
	if p.st.ingest == nil {
		return seqs
	}
	for _, item := range p.st.order {
		if (p.opt.IngestItem == nil || p.opt.IngestItem(*item)) && p.st.finalLocked(item) && item.Ver > versions[itemIDHash(item.ID)] {
			seqs = append(seqs, item.Seq)
		}
	}
	return seqs
}

func (p *Projection) ingestItemsLocked(seqs []int64, withheld []int64) ([]wire.ConvIngestItem, int64, wire.ConvCursor) {
	s := p.st
	if s.ingest == nil {
		return nil, 0, wire.ConvCursor{}
	}
	items := make([]wire.ConvIngestItem, 0, len(seqs))
	for _, seq := range seqs {
		i := sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq >= seq })
		if i < len(s.order) && s.order[i].Seq == seq && s.finalLocked(s.order[i]) {
			it := s.order[i]
			var paths []string
			for _, attachment := range it.Attachments {
				paths = append(paths, attachment.Path)
			}
			for _, embed := range it.Embeds {
				if embed.Kind == "file" {
					paths = append(paths, embed.Path)
				}
			}
			for _, change := range it.Changes {
				paths = append(paths, change.Path)
			}
			if it.Image != nil {
				paths = append(paths, it.Image.Path)
			}
			items = append(items, wire.ConvIngestItem{Item: *it, Src: s.ingest.source[it.ID].src, NavW: int(NavWeight(it)), Paths: paths})
		}
	}
	through, cursor := s.through(), s.cursorSrc()
	hold := func(seq int64, point ingestPoint) {
		through = min(through, seq-1)
		if point.src.File < cursor.File || point.src.File == cursor.File && point.off < cursor.ReadOff {
			cursor.File, cursor.ReadOff, cursor.Anchor = point.src.File, point.off, point.anchor
		}
	}
	for _, seq := range withheld {
		i := sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq >= seq })
		if i >= len(s.order) || s.order[i].Seq != seq {
			continue
		}
		hold(seq, s.ingest.source[s.order[i].ID])
	}
	// Items already removed from dirty but not yet in the uploader's pending
	// set are outside both lists above; the cursor stays before them.
	for seq, id := range s.ingest.notified {
		if !slices.Contains(seqs, seq) {
			hold(seq, s.ingest.source[id])
		}
	}
	return items, through, cursor
}

// id 给原生 id 加上会话前缀（条目编号 = <sessionId>:<原生 id>）。
func (p *Projection) id(native string) string { return p.opt.SessionID + ":" + native }

// setVersion 记下记录里自报的 CLI 版本（取最后读到的；续接会话里旧记录的版本会被新记录盖掉）。
func (p *Projection) setVersion(v string) { p.opt.Version = v }

func (p *Projection) unknown(recordType string) { p.unknownCounts[recordType]++ }

// unknownFieldSep 把诊断计数的键拆成 RecordType 与 Field（只带 RecordType 的键不含它）。
const unknownFieldSep = "\x00"

// unknownField 按 RecordType + Field 计数。
func (p *Projection) unknownField(recordType, field string) {
	p.unknownCounts[recordType+unknownFieldSep+field]++
}

// mismatch 记录形态不符：这一个会话从此降级，只上报一次。
func (p *Projection) mismatch(recordType, field string) {
	if p.degraded != nil {
		return
	}
	s := wire.ConvShape{SessionID: p.opt.SessionID, Vendor: p.opt.Vendor, Version: p.opt.Version, RecordType: recordType, Field: field, Fatal: true}
	p.degraded = &s
	p.liveClear() // 降级为只看终端：进行中层清空并发一帧
	p.shapes = append(p.shapes, s)
}

// beginTurn 开一轮；已经有一轮开着就什么也不做（同一轮里的插话 / 吸收），并返回 false。
func (p *Projection) beginTurn(key string, at int64) bool {
	if p.turnOpen {
		return false
	}
	id := p.id("turn:" + key)
	p.turnID, p.turnOpen, p.turnStart = id, true, at
	p.turnKey = key
	p.turnPrompt = ""
	p.stopClosed = ""
	turn := wire.ConvItem{ID: id, Kind: wire.ConvKindTurn, At: at, State: wire.ConvTurnRunning, StartedAt: at}
	if p.idleCompacting != nil {
		turn.Compacting = p.idleCompacting
	}
	p.idleCompacting = nil
	p.idleCompactAt, p.compactMissingSince = time.Time{}, time.Time{}
	p.st.put(turn)
	p.reportTurn(wire.ConvTurn{SessionID: p.opt.SessionID, TurnKey: key, TurnID: id, State: wire.ConvTurnRunning, At: at})
	p.live.outputSince, p.live.outputSrc = at, wire.ConvOutputTurnStart
	p.replayStagedLocked()
	return true
}

// endTurnLocked 收束开着的轮。state 为 done / interrupted / ended；key 是上报用的原生编号。
func (p *Projection) endTurnLocked(state, key string, at, durationMs int64) {
	if !p.turnOpen {
		return
	}
	id := p.turnID
	if cur := p.st.get(id); cur != nil {
		it := *cur
		it.State, it.EndedAt, it.Compacting = state, at, nil
		if durationMs > 0 {
			it.DurationMs = durationMs
		} else if at > 0 && p.turnStart > 0 && at >= p.turnStart {
			it.DurationMs = at - p.turnStart
		}
		p.st.put(it)
	}
	p.settleOpenLocked(state, at)
	p.turnOpen = false
	p.turnKey = ""
	p.turnPrompt = ""
	p.liveClear()
	if key == "" {
		key = id
	}
	p.reportTurn(wire.ConvTurn{SessionID: p.opt.SessionID, TurnKey: key, TurnID: id, State: state, At: at})
	if !p.st.muted && !p.replaying {
		p.flushUnknownLocked()
	}
}

func (p *Projection) settleOpenLocked(state string, at int64) {
	// 还在跑的动作：被中断的记 interrupted，进程没了的记 unknown；开着的等待撤回。
	actionState := wire.ConvActionInterrupted
	if state == wire.ConvTurnEnded {
		actionState = wire.ConvActionUnknown
	}
	if state != wire.ConvTurnDone {
		for aid := range p.openActions {
			if cur := p.st.get(aid); cur != nil && cur.State == wire.ConvActionRunning {
				a := *cur
				a.State, a.EndedAt, a.AwaitingApproval = actionState, at, false
				p.st.put(a)
			}
			delete(p.openActions, aid)
		}
	}
	// 还在跑的用户命令：被中断的记 interrupted；进程没了、或这一轮正常收尾仍没等到输出的记 unknown。
	shellState := wire.ConvActionUnknown
	if state == wire.ConvTurnInterrupted {
		shellState = wire.ConvActionInterrupted
	}
	for sid := range p.openShells {
		p.finishShell(sid, shellState, at, nil)
	}
	for wid := range p.openWaits {
		if cur := p.st.get(wid); cur != nil && cur.State == wire.ConvWaitOpen {
			if cur.WaitQueued {
				if cur.WaitKind == wire.ConvWaitQuestion {
					if state == wire.ConvTurnEnded {
						p.endQuestionLocked(cur)
						delete(p.openWaits, wid)
					} else {
						p.endQuestionByMessageLocked(cur)
					}
				}
				continue // 非阻塞未答卡跨轮保留；原生面板不在时转消息回答
			}
			if cur.WaitKind == wire.ConvWaitQuestion {
				if state == wire.ConvTurnEnded {
					// 会话/进程没了：这一题再也不会有原生作答，记为已结束。
					p.endQuestionLocked(cur)
				} else {
					// 只是这一轮结束（Claude 被打断 / Codex 同步提问回合结束 / 异步 task_complete）：原生面板不在了，
					// 但问题还可以用一条消息回答。卡保持 open，标 answerBy=message。
					p.endQuestionByMessageLocked(cur)
				}
			} else {
				w := *cur
				w.State = wire.ConvWaitWithdrawn
				if cur.WaitKind == wire.ConvWaitApproval {
					w.State = wire.ConvWaitEnded
					if cur.ActionID != "" {
						p.endedApprovals[cur.ActionID] = cur.MenuID
					}
				}
				if strings.HasSuffix(w.MenuID, ManualWaitSuffix) {
					p.st.retract(wid) // 提示卡没有可记的结论
				} else {
					p.st.put(w)
				}
			}
		}
		delete(p.openWaits, wid)
	}
}

// addItem 往当前轮里放一条条目（Turn 自动填）。
func (p *Projection) addItem(it wire.ConvItem) {
	if it.Kind != wire.ConvKindTurn {
		it.Turn = p.turnID
	}
	p.st.put(it)
}

// emitUser 放一条用户条目；配得上云鸢的送达记录就以送达记录为准。
func (p *Projection) emitUser(id, text string, images int, at, off int64, queued bool) {
	if images == 0 {
		images = countImagePlaceholders(text)
	}
	p.emitUserPaired(id, text, images, at, queued, p.opt.Pairing.match(p.srcPath, off, at, text, images))
}

// emitUserClient 是 codex 的用户输入：按记录里的 client_id（云鸢的送达编号）认领，不比正文。
func (p *Projection) emitUserClient(id, clientID, text string, images int, at int64) {
	p.emitUserPaired(id, text, images, at, false, p.opt.Pairing.claim(clientID))
}

func (p *Projection) emitUserPaired(id, text string, images int, at int64, queued bool, d *Delivery) {
	p.addItem(p.userItemPaired(id, text, images, at, queued, d))
}

func (p *Projection) pairCommandEcho(id, text string, at, off int64) {
	if d := p.opt.Pairing.match(p.srcPath, off, at, text, 0); d != nil {
		p.emitUserPaired(id, text, 0, at, false, d)
	} else if _, restored := p.restoredPair(id, text, 0); restored {
		p.emitUserPaired(id, text, 0, at, false, nil)
	}
}

// userItemPaired 造一条用户条目（配得上云鸢送达记录就以送达记录为准）；放进对话由调用方做。
func (p *Projection) userItemPaired(id, text string, images int, at int64, queued bool, d *Delivery) wire.ConvItem {
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindUser, At: at, Source: wire.ConvSourceTerminal, Queued: queued}
	if d != nil {
		display, atts := extractUploads(questionReplyText(d.Text), p.opt.Cwd)
		it.Text = p.cut(display, maxItemText)
		it.Source = wire.ConvSourceKite
		it.DeliveryID = d.ID
		s := d.Sender
		it.Sender = &s
		it.Attachments = mergeAttachments(d.Attachments, atts)
		// A delivery registered while the resumed file is catching up is live.
		// Historical pairs use restoredPair below and never emit another receipt.
		p.pairs = append(p.pairs, PairEvent{DeliveryID: d.ID, Kind: PairPaired, ItemID: id})
		rec := PairRecord{ItemID: id, DeliveryID: d.ID, Text: d.Text, Norm: NormalizeUserText(text), Images: images, Attachments: d.Attachments, Sender: d.Sender}
		p.restored[id] = rec
		if p.opt.Ledger != nil {
			p.opt.Ledger.Save(rec)
		}
	} else if r, ok := p.restoredPair(id, text, images); ok {
		// 记录里这条输入当年是云鸢送的（用户在网页上说的、别的会话发来的、云鸢自己的提醒）：套回送达时的身份，不通知配对进展。
		display, atts := extractUploads(questionReplyText(r.Text), p.opt.Cwd)
		it.Text = p.cut(display, maxItemText)
		it.Source = wire.ConvSourceKite
		it.DeliveryID = r.DeliveryID
		s := r.Sender
		it.Sender = &s
		it.Attachments = mergeAttachments(r.Attachments, atts)
	} else {
		display, atts := extractUploads(displayUserText(text), p.opt.Cwd)
		it.Text = p.cut(display, maxItemText)
		it.Attachments = atts
	}
	return it
}

// emitShell 放一条用户命令条目（终端里的 `!`）：和用户条目一样配对云鸢送达（配对用 "!命令"），
// 正文是 "! 命令"，Shell 带命令、状态与输出。off 是这条记录在记录文件里的偏移；Codex 没有可比的偏移，传最大值。
func (p *Projection) emitShell(id string, at, off int64, sh wire.ConvShell) {
	var d *Delivery
	shown := "!" // 没有记下命令原文的孤儿输出
	if sh.Command != "" {
		d = p.opt.Pairing.match(p.srcPath, off, at, "!"+sh.Command, 0)
		shown = "! " + sh.Command
	}
	it := p.userItemPaired(id, "!"+sh.Command, 0, at, false, d)
	it.Text = p.cut(shown, maxItemText)
	it.Shell = &sh
	if sh.State == wire.ConvActionRunning {
		p.openShells[id] = struct{}{}
	}
	p.addItem(it)
}

// finishShell 把一条用户命令收到终态；fill 补输出等字段（可空）。
func (p *Projection) finishShell(id, state string, at int64, fill func(*wire.ConvShell)) {
	delete(p.openShells, id)
	cur := p.st.get(id)
	if cur == nil || cur.Shell == nil {
		return
	}
	it := *cur
	sh := *cur.Shell
	sh.State = state
	if fill != nil {
		fill(&sh)
	}
	if sh.DurationMs == 0 && at > cur.At && state != wire.ConvActionUnknown && state != wire.ConvActionInterrupted {
		sh.DurationMs = at - cur.At
	}
	it.Shell = &sh
	p.st.put(it)
}

// fillShellOutput 把输出放进命令条目：各用动作结果同一个上限截断，原始字节数与是否被截断照实记。
func fillShellOutput(sh *wire.ConvShell, stdout, stderr string, cut func(string, int) string) {
	sh.Stdout, sh.Stderr = cut(stdout, maxPreview), cut(stderr, maxPreview)
	sh.Bytes = int64(len(stdout) + len(stderr))
	sh.Truncated = len(stdout) > maxPreview || len(stderr) > maxPreview
}

func (p *Projection) fillShellOutput(sh *wire.ConvShell, stdout, stderr string) {
	fillShellOutput(sh, stdout, stderr, p.cut)
	if sh.Truncated {
		sh.Ref = p.bodyRef(stdout+stderr, maxPreview)
	}
}

// markModel 记下本轮的模型与深度（空值不覆盖）。
func (p *Projection) markModel(model, effort string) {
	if p.turnID == "" {
		return
	}
	cur := p.st.get(p.turnID)
	if cur == nil || (model == "" || cur.Model == model) && (effort == "" || cur.Effort == effort) {
		return
	}
	it := *cur
	if model != "" {
		it.Model = model
	}
	if effort != "" {
		it.Effort = effort
	}
	p.st.put(it)
}

// startAction / finishAction 管理「还没有结果的动作」，轮收束时用。
func (p *Projection) trackAction(id string, running bool) {
	if running {
		p.openActions[id] = struct{}{}
		p.adoptWaitsBy(id)
	} else {
		delete(p.openActions, id)
	}
}

// reportTurn 攒一条一轮进展的上报；历史（早于 ReportFrom）与重建重放时不报——那些轮早在发生时报过，
// 重报会让下游重复通知。
func (p *Projection) reportTurn(t wire.ConvTurn) {
	if !p.replaying && t.At >= p.opt.ReportFrom {
		p.turnReports = append(p.turnReports, t)
	}
}

func nowMS() int64 { return time.Now().UnixMilli() }

// retractItem 撤回一条条目，并把它从「还开着」的登记里去掉。
func (p *Projection) retractItem(id string) {
	delete(p.openActions, id)
	delete(p.openShells, id)
	delete(p.openWaits, id)
	delete(p.live.awaiting, id)
	delete(p.live.entries, id)
	p.st.retract(id)
}

// recomputeTurn 在分叉撤回之后，按留下来的条目重新认「当前轮」。
func (p *Projection) recomputeTurn() {
	previousID := p.turnID
	p.turnID, p.turnOpen, p.turnStart = "", false, 0
	defer func() {
		if !p.turnOpen || p.turnID != previousID {
			p.turnPrompt = ""
		}
	}()
	for i := len(p.st.order) - 1; i >= 0; i-- {
		it := p.st.order[i]
		if it.Kind != wire.ConvKindTurn {
			continue
		}
		p.turnID = it.ID
		if it.State == wire.ConvTurnRunning {
			p.turnOpen, p.turnStart = true, it.StartedAt
		}
		return
	}
}

// setPatches 记下动作里每处改动的差异原文（只有 Diffable 的才留）。
func (p *Projection) setPatches(actionID string, ecs []editChange, changes []wire.ConvChange) {
	ps := make([]string, len(ecs))
	any := false
	for i, ec := range ecs {
		if ec.Change.Diffable {
			ps[i] = ec.Patch
			changes[i].Ref = p.bodyRef(ec.Patch, 0)
			any = true
		}
	}
	if any {
		p.st.patches[actionID] = ps
	} else {
		delete(p.st.patches, actionID)
	}
}

// ManualWaitSuffix 结尾的等待卡只是「请到终端处理」的提示：没有可记的结论，收起时整张撤掉。
const ManualWaitSuffix = ":manual"

// WaitingSpec 是一次「等你回答」：内容来自记录里还没有结果的动作，触发来自已有的 hook 与
// 已核实的菜单识别（由 daemon 在会话一侧判定后调用 OpenWaiting）。
type WaitingSpec struct {
	Kind      string // approval / choice / question
	MenuID    string
	Prompt    string
	Detail    string
	Options   []wire.ConvOption
	Questions []wire.ConvQuestion // 非阻塞提问沿用提问卡的自由作答契约
	Multi     bool                // 单问题多选：提交时带要勾上的选项
	ActionID  string              // 缺省：确认命令的卡按命令原文认记录里在跑的那条，其余取最近一条还在跑的动作
	Tool      string              // 工具确认卡的工具名
	// 审批卡的风险、警示原文与自动拒绝时刻（见 wire.ConvItem）。
	Risk, RiskNote string
	AutoDenyAt     int64
	// Queued 是非阻塞提问卡（DSH 的 ask_user）：不占输入框，不让会话进入「等你」状态，跨轮保留；
	// 没有开着的一轮时也能放出来（它不依附于某一轮）。
	Queued bool
}

// OpenWaiting 放一张等待卡（同一个 MenuID 重复调用只更新）。返回这张卡有没有真的放出来：
// 记录里还没有开着的一轮（确认框比智能体写下这一轮的记录先出现）时放不出来，调用方不能当作已经开了，要等记录到了再来一次。
func (p *Projection) OpenWaiting(w WaitingSpec) bool {
	p.mu.Lock()
	opened := false
	if p.impl != nil && p.degraded == nil {
		opened = p.openWaitingLocked(w)
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return opened
}

func (p *Projection) openWaitingLocked(w WaitingSpec) bool {
	if !p.turnOpen && !w.Queued {
		return false // 没有开着的轮，就没有可等的东西
	}
	action := w.ActionID
	if action == "" {
		action = p.runningActionFor(w)
	}
	id := p.waitingID(w.MenuID)
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindWaiting, State: wire.ConvWaitOpen, WaitKind: w.Kind, ActionID: action, MenuID: w.MenuID,
		Prompt: p.cut(w.Prompt, maxPromptText), Detail: p.cut(w.Detail, MaxWaitDetail), Options: w.Options, Questions: w.Questions, Multi: w.Multi, WaitQueued: w.Queued, Tool: w.Tool, Risk: w.Risk, RiskNote: w.RiskNote, AutoDenyAt: w.AutoDenyAt}
	if cur := p.st.get(id); cur != nil {
		it.At = cur.At
	} else {
		it.At = nowMS()
	}
	p.addItem(it)
	p.openWaits[id] = struct{}{}
	if w.Kind == wire.ConvWaitApproval {
		if action != "" {
			p.markAwaitingLocked(action)
		}
		p.live.holdCard(p, &it)
	}
	return true
}

// ResolveWaiting 把一张等待卡收起：answered = 用户答了；withdrawn = 问题自己没了。
func (p *Projection) ResolveWaiting(menuID, state, answer string) {
	p.mu.Lock()
	p.resolveWaitingLocked(menuID, state, answer)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

func (p *Projection) resolveWaitingLocked(menuID, state, answer string) {
	id := p.waitingID(menuID)
	if cur := p.st.get(id); cur != nil && cur.State == wire.ConvWaitOpen {
		it := *cur
		it.State, it.Answer = state, answer
		if strings.HasSuffix(menuID, ManualWaitSuffix) {
			p.st.retract(id)
		} else {
			p.st.put(it)
		}
		if it.ActionID != "" {
			p.clearAwaitingLocked(it.ActionID)
		}
		p.live.dropCard(menuID)
	}
	delete(p.openWaits, id)
}

// resolveWaitsFor 动作有了结果，针对它的等待就是答过了（答完以记录为准关卡，I16）。
func (p *Projection) resolveWaitsFor(actionID string) {
	if menuID, ended := p.endedApprovals[actionID]; ended {
		delete(p.endedApprovals, actionID)
		p.lateApprovalResults = append(p.lateApprovalResults, menuID)
	}
	for wid := range p.openWaits {
		cur := p.st.get(wid)
		if cur == nil || cur.ActionID != actionID || cur.State != wire.ConvWaitOpen {
			continue
		}
		it := *cur
		it.State = wire.ConvWaitAnswered
		it.Answer = waitAnswerOf(p.st.get(actionID))
		p.st.put(it)
		delete(p.openWaits, wid)
		p.live.dropCard(cur.MenuID)
	}
}

// waitAnswerOf 从动作的结果读出这张卡是怎么收的：用户（或终端里）拒绝了、还是倒计时到点被自动拒绝；
// 批准与其它情形不写（网页只说「已回答」）。
func waitAnswerOf(action *wire.ConvItem) string {
	if action == nil || action.State != wire.ConvActionRejected {
		return ""
	}
	if action.Result != nil && claudeAutoDenied(action.Result.Preview) {
		return wire.ConvAnswerAutoDenied
	}
	return wire.ConvAnswerDenied
}

// runningActionFor 找这张卡在等的动作。确认命令的卡按命令原文对（已核实的完整命令与记录里的命令同一个截断口径），
// 不拿「最近一个在跑的动作」顶替——智能体的这条记录常常晚于确认框出现，那时对不上就先空着，记录到了再认领（adoptWaitsBy）。
func (p *Projection) runningActionFor(w WaitingSpec) string {
	if strings.HasSuffix(w.MenuID, ManualWaitSuffix) {
		return "" // 「到终端处理」的提示卡不认任何动作
	}
	if w.Kind == wire.ConvWaitApproval && w.Tool != "" {
		// 同名的调用只有一条在跑才认领；并排几条分不出是哪条，不拿别人的结果收这张卡。
		running := map[string]bool{}
		for _, it := range p.st.order {
			if it.Kind == wire.ConvKindAction && it.State == wire.ConvActionRunning && it.Tool == w.Tool {
				running[it.ID] = true
			}
		}
		for id, e := range p.live.entries {
			if e.item.State == wire.ConvActionRunning && e.item.Tool == w.Tool {
				running[id] = true
			}
		}
		for id := range running {
			if len(running) == 1 {
				return id
			}
		}
		return ""
	}
	if w.Kind != wire.ConvWaitApproval || w.Detail == "" {
		return p.lastRunningAction()
	}
	want := p.cut(w.Detail, maxCommand)
	for i := len(p.st.order) - 1; i >= 0; i-- {
		it := p.st.order[i]
		if it.Kind == wire.ConvKindAction && it.State == wire.ConvActionRunning && it.Summary != nil && it.Summary.Command == want {
			return it.ID
		}
	}
	// 记录里这条命令还没写下（Claude 整条回复生成完才落盘）：认领「等批准」的进行中条目，
	// 菜单消失 / 宽限到点时才能按这条命令的真实状态收尾（批准后在跑 → 已处理），而不是一直藏着或误记撤回。
	var best *liveEntry
	for id, e := range p.live.entries {
		if _, wait := p.live.awaiting[id]; !wait || e.item.State != wire.ConvActionRunning || e.item.Summary == nil || e.item.Summary.Command != want {
			continue
		}
		if best == nil || e.item.StartedAt < best.item.StartedAt {
			best = e
		}
	}
	if best != nil {
		return best.item.ID
	}
	return ""
}

// adoptWaitsBy 一条动作开始了：还没认到动作的确认卡，命令原文一致就认领它。
func (p *Projection) adoptWaitsBy(actionID string) {
	if len(p.openWaits) == 0 {
		return
	}
	action := p.st.get(actionID)
	if action == nil || action.Summary == nil {
		return
	}
	for wid := range p.openWaits {
		cur := p.st.get(wid)
		if cur == nil || cur.State != wire.ConvWaitOpen || cur.ActionID != "" || cur.WaitKind != wire.ConvWaitApproval {
			continue
		}
		// 同名的调用只有一条在跑才认领，与开卡时同一个判断。
		byTool := cur.Tool != "" && cur.Tool == action.Tool && p.runningActionFor(WaitingSpec{Kind: cur.WaitKind, MenuID: cur.MenuID, Tool: cur.Tool}) == actionID
		if byCommand := cur.Tool == "" && action.Summary.Command != "" && p.cut(cur.Detail, maxCommand) == action.Summary.Command; !byTool && !byCommand {
			continue
		}
		it := *cur
		it.ActionID = actionID
		p.st.put(it)
		p.markAwaitingLocked(actionID)
	}
}

func (p *Projection) lastRunningAction() string {
	for i := len(p.st.order) - 1; i >= 0; i-- {
		it := p.st.order[i]
		if it.Kind == wire.ConvKindAction && it.State == wire.ConvActionRunning {
			return it.ID
		}
	}
	return ""
}

// CompactScreen identifies the Claude status row above the input box.
type CompactScreen int

const (
	CompactScreenUnknown CompactScreen = iota
	CompactScreenOther
	CompactScreenCompacting
)

// ObserveCompacting records a compaction signal on the open turn or an idle Claude session.
func (p *Projection) ObserveCompacting(source string, at int64) {
	p.mu.Lock()
	if p.opt.Vendor == VendorClaude && source == "hook" && (p.compactStatusOther || p.toolExecutingLocked()) {
		out := p.takeOutLocked()
		p.mu.Unlock()
		p.deliver(out)
		return
	}
	if !p.turnOpen && p.opt.Vendor == VendorClaude && (source == "hook" || source == "screen") {
		if at <= 0 {
			at = time.Now().UnixMilli()
		}
		if p.idleCompacting == nil {
			p.idleCompacting = &wire.ConvCompacting{Since: time.UnixMilli(at).UTC().Format(time.RFC3339Nano), Source: source}
			p.idleCompactAt = time.UnixMilli(at)
			p.expireCompacting(p.idleCompacting)
		}
	}
	if p.turnOpen && p.opt.Vendor != VendorDSH && (source == "screen" || source == "hook" || source == "record") {
		if cur := p.st.get(p.turnID); cur != nil {
			if cur.Compacting == nil || (cur.Compacting.Source == "screen" && source != "screen") {
				if at <= 0 {
					at = time.Now().UnixMilli()
				}
				token := &wire.ConvCompacting{Since: time.UnixMilli(at).UTC().Format(time.RFC3339Nano), Source: source}
				item := *cur
				item.Compacting = token
				p.st.put(item)
				p.expireCompacting(token)
			}
		}
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

func (p *Projection) toolExecutingLocked() bool {
	for id := range p.openActions {
		entry := p.live.entries[id]
		if entry == nil || (entry.item.State != wire.ConvActionDone && entry.item.State != wire.ConvActionFailed) {
			return true
		}
	}
	return false
}

func (p *Projection) activeCompactingLocked() *wire.ConvCompacting {
	if p.turnOpen {
		if turn := p.st.get(p.turnID); turn != nil {
			return turn.Compacting
		}
	}
	return p.idleCompacting
}

func (p *Projection) expireCompacting(token *wire.ConvCompacting) {
	// poll-ok: 原生边界、轮次关闭或新产出会先撤除提示；十分钟仅为缺少这些信号时兜底。
	time.AfterFunc(10*time.Minute, func() {
		p.mu.Lock()
		if p.activeCompactingLocked() != token {
			p.mu.Unlock()
			return
		}
		p.clearCompactingLocked()
		out := p.takeOutLocked()
		p.mu.Unlock()
		p.deliver(out)
	})
}

func (p *Projection) clearCompactingOnActivityLocked(at int64) {
	if active := p.activeCompactingLocked(); active != nil {
		since, err := time.Parse(time.RFC3339Nano, active.Since)
		if err == nil && at > since.UnixMilli() {
			p.clearCompactingLocked()
		}
	}
}

func (p *Projection) ObserveCompactionEnded() {
	p.mu.Lock()
	p.clearCompactingLocked()
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// ObserveCompactingScreen recognizes a new screen indication once. After
// a native end, the same stale screen cannot restart compaction.
func (p *Projection) ObserveCompactingScreen(st CompactScreen, inputReadable bool, at time.Time) {
	p.mu.Lock()
	present := st == CompactScreenCompacting
	p.compactStatusOther = st == CompactScreenOther
	if p.compactStatusOther {
		p.clearCompactingLocked()
	}
	if p.opt.Vendor == VendorDSH {
		p.compactScreenSeen = false
		if !present {
			p.compactScreenSuppressed = false
		}
		p.mu.Unlock()
		return
	}
	if !p.turnOpen && p.opt.Vendor == VendorClaude {
		if present {
			p.compactMissingSince = time.Time{}
		} else if p.idleCompacting != nil && p.compactScreenSeen {
			if p.compactMissingSince.IsZero() {
				p.compactMissingSince = at
			}
			if inputReadable && at.Sub(p.compactMissingSince) >= 10*time.Second {
				p.clearCompactingLocked()
				p.compactScreenSeen = false
			}
		}
		if p.idleCompacting != nil && at.Sub(p.idleCompactAt) >= 10*time.Minute {
			p.clearCompactingLocked()
		}
		if !present {
			p.compactScreenSuppressed = false
			if p.idleCompacting == nil {
				p.compactScreenSeen = false
			}
			out := p.takeOutLocked()
			p.mu.Unlock()
			p.deliver(out)
			return
		}
	}
	if !p.turnOpen && p.opt.Vendor != VendorClaude {
		p.mu.Unlock()
		return
	}
	if !present {
		p.compactScreenSeen, p.compactScreenSuppressed = false, false
		out := p.takeOutLocked()
		p.mu.Unlock()
		p.deliver(out)
		return
	}
	start := !p.compactScreenSeen && !p.compactScreenSuppressed
	p.compactScreenSeen = true
	p.mu.Unlock()
	if start {
		p.ObserveCompacting("screen", at.UnixMilli())
	}
}

func (p *Projection) clearCompactingLocked() {
	p.idleCompacting = nil
	p.idleCompactAt, p.compactMissingSince = time.Time{}, time.Time{}
	if p.compactScreenSeen {
		p.compactScreenSuppressed = true
	}
	if cur := p.st.get(p.turnID); p.turnOpen && cur != nil && cur.Compacting != nil {
		item := *cur
		item.Compacting = nil
		p.st.put(item)
	}
}

// ReplayInputIdle closes an unfinished historical turn only after the carrier
// observed a ready native input. Replayed turns never announce a new outcome.
func (p *Projection) ReplayInputIdle(at int64) {
	p.mu.Lock()
	was := p.replaying
	p.replaying = true
	p.endTurnLocked(wire.ConvTurnInterrupted, "", at, 0)
	p.replaying = was
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}
