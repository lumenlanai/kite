package convproj

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"sort"

	"github.com/lumenlanai/kite/wire"
)

// 快照一次最多给多少条；请求里的 Limit 超过也按这个封顶。
const (
	DefaultSnapshotItems = 300
	MaxSnapshotItems     = 1000
	// A tail snapshot frame stays within these bounds.
	TailMaxItems    = 200
	TailBudgetBytes = 1 << 20
)

// store 是当前链上的条目：按原生 id 去重，seq 只在「新原生 id」时分配并且单调不回退。
// 所有方法都在 Projection 的锁里调用。
type store struct {
	sessionID string
	epoch     string
	rev       int64
	lastSeq   int64
	items     map[string]*wire.ConvItem
	order     []*wire.ConvItem // 按 seq 升序，只含没被撤回的
	patches   map[string][]string
	muted     bool
	ingest    *ingestProjection

	// itemRev：每个条目最后一次变化的帧号（flushLocked 发帧时记）。增量请求按「自某个 rev 以来变过的条目」取，
	// 而不是按 seq——旧条目会被原地更新（动作结果晚到、提问卡收卡、送达状态），按 seq 取不到这些变化。
	itemRev map[string]int64
	// retired 是有界墓碑：被撤回的编号与撤回时的帧号；超出上限时丢最旧的并把墓碑下限抬到它的 rev，
	// 下限之下的增量请求只能回整窗。
	retired     []retireTomb
	retireFloor int64

	// 一次加锁期间被碰过的条目：按第一次碰到的顺序记下，Projection.flushLocked 收尾时只按最终态各发一帧
	// （块内同一条目的多次变化不闪动），rev 也在那时才加——快照的 rev 与已发出的帧始终对得上。
	touched     []string
	touchedPrev map[string]bool // 第一次被碰到时条目是否已经存在
}

func newStore(sessionID, epoch string) *store {
	return &store{sessionID: sessionID, epoch: epoch, items: map[string]*wire.ConvItem{}, patches: map[string][]string{}, itemRev: map[string]int64{}}
}

// maxRetiredTombstones 是墓碑上限：2000 个提回撤的编号足够覆盖一次网页会话的翻页跨度。
const maxRetiredTombstones = 2000

type retireTomb struct {
	id  string
	rev int64
}

// noteEmit 记下这一帧动了哪些条目（flushLocked 在 rev 定下来之后调）。
func (s *store) noteEmit(d wire.ConvDelta) {
	switch d.Op {
	case wire.ConvOpUpsert:
		if d.Item != nil {
			s.itemRev[d.Item.ID] = s.rev
		}
	case wire.ConvOpRetract:
		s.itemRev[d.ID] = s.rev
		s.retired = append(s.retired, retireTomb{id: d.ID, rev: s.rev})
		if len(s.retired) > maxRetiredTombstones {
			s.retireFloor = s.retired[0].rev
			s.retired = append([]retireTomb{}, s.retired[1:]...)
		}
	}
}

func (s *store) get(id string) *wire.ConvItem { return s.items[id] }

// touch 记下一条被碰过的条目（必须在改动之前调，才知道它原来在不在）。
func (s *store) touch(id string) {
	if _, ok := s.touchedPrev[id]; ok {
		return
	}
	if s.touchedPrev == nil {
		s.touchedPrev = map[string]bool{}
	}
	s.touchedPrev[id] = s.items[id] != nil
	s.touched = append(s.touched, id)
}

// pendingOp 是收尾时要发的一帧：条目最终还在 = upsert，原来在而现在没了 = retract。
type pendingOp struct {
	id     string
	item   *wire.ConvItem // upsert 时是最终态的拷贝
	retire bool
}

// takePending 取走本次加锁期间的变化（不加 rev，rev 由 flushLocked 按帧加）。
func (s *store) takePending() []pendingOp {
	var ops []pendingOp
	for _, id := range s.touched {
		cur := s.items[id]
		switch {
		case cur != nil:
			c := *cur
			ops = append(ops, pendingOp{id: id, item: &c})
		case s.touchedPrev[id]:
			ops = append(ops, pendingOp{id: id, retire: true})
		}
	}
	s.touched, s.touchedPrev = nil, nil
	return ops
}

// put 写入一条条目（新 id 分配 seq；已有 id 保留原 seq 整条替换）。内容没变就什么也不发，
// 返回是否真的变了。
func (s *store) put(it wire.ConvItem) bool {
	cur := s.items[it.ID]
	if cur != nil {
		it.Seq = cur.Seq
		it.Ver = cur.Ver
		if reflect.DeepEqual(*cur, it) {
			return false
		}
		if s.ingest != nil {
			it.Ver++
			s.ingest.dirty[it.ID] = struct{}{}
		}
		s.touch(it.ID)
		*cur = it
		return true
	}
	s.touch(it.ID)
	s.lastSeq++
	it.Seq = s.lastSeq
	if s.ingest != nil {
		it.Ver = 1
		if committed, ok := s.ingest.committed[itemIDHash(it.ID)]; ok {
			it.Seq = committed.Seq
			s.lastSeq--
		}
		s.ingest.source[it.ID] = s.ingest.current
		s.ingest.dirty[it.ID] = struct{}{}
	}
	p := new(wire.ConvItem)
	*p = it
	s.items[it.ID] = p
	if len(s.order) > 0 && s.order[len(s.order)-1].Seq > it.Seq {
		i := sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq >= it.Seq })
		s.order = append(s.order, nil)
		copy(s.order[i+1:], s.order[i:])
		s.order[i] = p
	} else {
		s.order = append(s.order, p)
	}
	return true
}

func (s *store) retract(id string) bool {
	cur := s.items[id]
	if cur == nil {
		return false
	}
	s.touch(id)
	delete(s.items, id)
	if s.ingest != nil {
		delete(s.ingest.source, id)
		delete(s.ingest.dirty, id)
		delete(s.ingest.published, id)
	}
	delete(s.patches, id)
	i := sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq >= cur.Seq })
	if i < len(s.order) && s.order[i] == cur {
		s.order = append(s.order[:i], s.order[i+1:]...)
	}
	return true
}

func itemIDHash(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])
}

type ingestPoint struct {
	src    wire.ConvSrc
	off    int64
	anchor string
}

type ingestProjection struct {
	cursor       wire.ConvCursor
	current      ingestPoint
	source       map[string]ingestPoint
	dirty        map[string]struct{} // changed items and open items that may become final
	published    map[string]int64
	committed    map[string]wire.ConvSeqID
	rebuildCarry bool
	settled      bool
	holding      bool                // HoldCommitted is on
	carried      map[string]struct{} // matched to a committed version while rebuildCarry is on
	reanchor     []wire.ConvReanchor
	// notified holds final items handed to the uploader whose notification
	// has not returned yet; a batch cursor must not pass them.
	notified map[int64]string
	hides    []wire.ConvSeqRange
	parent   string
	advanced bool
}

func newIngestProjection(cursor wire.ConvCursor) *ingestProjection {
	return &ingestProjection{
		cursor:    cursor,
		current:   ingestPoint{src: wire.ConvSrc{File: cursor.File}, off: cursor.ReadOff, anchor: cursor.Anchor},
		source:    make(map[string]ingestPoint),
		dirty:     make(map[string]struct{}),
		published: make(map[string]int64),
		notified:  make(map[int64]string),
	}
}

// IngestProgress is a notification from the projection. The uploader fetches
// current versions by sequence when it builds a batch.
type IngestProgress struct {
	Final         []int64
	Hides         []wire.ConvSeqRange
	Reanchor      []wire.ConvReanchor
	Rebuild       *wire.ConvRebuild
	Settled       bool
	Resets        uint64
	MissingParent string
	TurnEnded     bool
}

func (s *store) ingestProgress(include func(wire.ConvItem) bool) *IngestProgress {
	i := s.ingest
	if i == nil || len(i.dirty) == 0 && len(i.hides) == 0 && len(i.reanchor) == 0 && !i.advanced && !i.settled && i.parent == "" {
		return nil
	}
	out := &IngestProgress{Hides: i.hides, Reanchor: i.reanchor, Settled: i.settled, MissingParent: i.parent}
	for id := range i.dirty {
		it := s.get(id)
		if it != nil && include != nil && !include(*it) {
			delete(i.dirty, id)
			continue
		}
		if it == nil || !s.finalLocked(it) {
			continue
		}
		delete(i.dirty, id)
		if committed, replayed := i.committed[itemIDHash(id)]; replayed {
			if it.Ver <= committed.Ver && i.holding {
				continue // a later replayed update of the item is compared again
			}
			delete(i.committed, itemIDHash(id))
			if it.Ver <= committed.Ver {
				it.Ver = committed.Ver
				i.published[id] = committed.Ver
				if i.rebuildCarry {
					if i.carried == nil {
						i.carried = make(map[string]struct{})
					}
					i.carried[id] = struct{}{}
				}
				continue
			}
		}
		if it.Ver > i.published[id] {
			i.published[id] = it.Ver
			i.notified[it.Seq] = id
			out.Final = append(out.Final, it.Seq)
		}
	}
	sort.Slice(out.Final, func(a, b int) bool { return out.Final[a] < out.Final[b] })
	i.hides, i.reanchor, i.parent, i.advanced = nil, nil, "", false
	i.settled = false
	return out
}

// through stops at the first outstanding ordinary item. An open card can be
// skipped in the sequence scan, while cursorSrc retains its native location.
func (s *store) through() int64 {
	through := s.lastSeq
	for id := range s.ingest.dirty {
		it := s.get(id)
		if it != nil && it.Kind != wire.ConvKindWaiting && !it.AwaitingApproval && !s.finalLocked(it) {
			through = min(through, it.Seq-1)
		}
	}
	return through
}

func (s *store) cursorSrc() wire.ConvCursor {
	i := s.ingest
	cur := i.cursor
	for id := range i.dirty {
		it := s.get(id)
		if it == nil || s.finalLocked(it) {
			continue
		}
		point := i.source[id]
		if point.src.File < cur.File || point.src.File == cur.File && point.off < cur.ReadOff {
			cur.File, cur.ReadOff, cur.Anchor = point.src.File, point.off, point.anchor
		}
	}
	cur.Files = append([]string(nil), cur.Files...)
	return cur
}

func (s *store) seed(maxSeq int64, cursor wire.ConvCursor, committed []wire.ConvSeqID) {
	s.lastSeq = max(s.lastSeq, maxSeq)
	s.ingest = newIngestProjection(cursor)
	s.ingest.committed = make(map[string]wire.ConvSeqID, len(committed))
	for _, id := range committed {
		s.ingest.committed[id.IDHash] = id
	}
}

// finalLocked is the common finality rule for all native record formats.
func (s *store) finalLocked(it *wire.ConvItem) bool {
	switch it.Kind {
	case wire.ConvKindUser, wire.ConvKindNote:
		return it.Shell == nil || it.Shell.State != wire.ConvActionRunning
	case wire.ConvKindText, wire.ConvKindThinking:
		turn := s.get(it.Turn)
		if turn == nil || turn.State != wire.ConvTurnRunning {
			return true
		}
		i := sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq > it.Seq })
		for _, later := range s.order[i:] {
			if later.Turn == it.Turn {
				return true
			}
		}
		return false
	case wire.ConvKindAction:
		return it.State != wire.ConvActionRunning && !it.AwaitingApproval && subtaskFinal(it.Subtask)
	case wire.ConvKindTurn:
		return it.State != wire.ConvTurnRunning
	case wire.ConvKindWaiting:
		return it.State != wire.ConvWaitOpen
	}
	return false
}

// SnapshotBudgetBytes 是一份快照里条目内容的字节预算（估算）：一帧不能大到被中继拒收，
// 取不完的部分靠 OlderSeq（往上翻）或 More（往后取）继续拿。单个条目再大也至少放一条。
const SnapshotBudgetBytes = 1 << 20

// itemWeight 估算一个条目放进帧里的字节数（文本类字段之和加固定开销）。
func itemWeight(it *wire.ConvItem) int {
	n := 512 + len(it.Text) + len(it.Prompt) + len(it.Detail) + len(it.Answer)
	if child := it.Subtask; child != nil {
		n += 256 + len(child.Title) + len(child.Role) + len(child.Result) + len(child.Failure)
		for _, step := range child.Recent {
			n += len(step.Kind) + len(step.Label) + 32
		}
	}
	if it.Summary != nil {
		n += len(it.Summary.Command) + len(it.Summary.Desc) + len(it.Summary.Path) + len(it.Summary.Pattern) + len(it.Summary.URL)
	}
	if it.Result != nil {
		n += len(it.Result.Preview)
	}
	if it.Shell != nil {
		n += len(it.Shell.Command) + len(it.Shell.Stdout) + len(it.Shell.Stderr)
	}
	for _, o := range it.Options {
		n += len(o.Label) + len(o.Hint) + 32
	}
	for _, q := range it.Questions {
		n += len(q.Header) + len(q.Text) + 64
		for _, o := range q.Options {
			n += len(o.Label) + len(o.Hint) + 32
		}
		if q.Answer != nil {
			n += len(q.Answer.Text) + len(q.Answer.Raw) + 32
		}
	}
	return n
}

// window 按请求取一段条目（见 wire.ConvSnapshotRequest 的三种取法），条数与字节预算两头封顶。
func (s *store) window(req wire.ConvSnapshotRequest) (items []wire.ConvItem, olderSeq int64, more bool) {
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultSnapshotItems
	}
	if limit > MaxSnapshotItems {
		limit = MaxSnapshotItems
	}
	lo, hi := 0, len(s.order)
	budget := SnapshotBudgetBytes
	if req.AroundSeq > 0 && len(s.order) > 0 {
		anchor := sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq > req.AroundSeq }) - 1
		if anchor < 0 {
			anchor = 0
		}
		lo, hi = anchor, anchor+1
		budget -= itemWeight(s.order[anchor])
		// Reserve up to one third before the anchor, then fill either side.
		for lo > 0 && anchor-lo < limit/3 && hi-lo < limit && itemWeight(s.order[lo-1]) <= budget {
			lo--
			budget -= itemWeight(s.order[lo])
		}
		for hi < len(s.order) && hi-lo < limit && itemWeight(s.order[hi]) <= budget {
			budget -= itemWeight(s.order[hi])
			hi++
		}
		for lo > 0 && hi-lo < limit && itemWeight(s.order[lo-1]) <= budget {
			lo--
			budget -= itemWeight(s.order[lo])
		}
		more = hi < len(s.order)
	} else if req.AfterSeq > 0 || req.AfterSeqSet {
		lo = sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq > req.AfterSeq })
		hi = lo
		for hi < len(s.order) && hi-lo < limit {
			w := itemWeight(s.order[hi])
			if hi > lo && w > budget {
				break
			}
			budget -= w
			hi++
		}
		more = hi < len(s.order)
	} else {
		if req.BeforeSeq > 0 {
			hi = sort.Search(len(s.order), func(i int) bool { return s.order[i].Seq >= req.BeforeSeq })
		}
		lo = hi
		for lo > 0 && hi-lo < limit {
			w := itemWeight(s.order[lo-1])
			if lo < hi && w > budget {
				break
			}
			budget -= w
			lo--
		}
	}
	items = make([]wire.ConvItem, 0, hi-lo)
	for _, it := range s.order[lo:hi] {
		items = append(items, *it)
	}
	if lo > 0 && lo < hi {
		olderSeq = s.order[lo].Seq
	}
	return items, olderSeq, more
}

// deltaWindow 按「自 req.SinceRev 以来变过的条目」取增量。回 ok=false 表示只能回整窗：
// 纪元对不上、墓碑下限之下、条目条数或字节预算超了。
func (s *store) deltaWindow(req wire.ConvSnapshotRequest) (items []wire.ConvItem, retracted []string, ok bool) {
	if req.Epoch != s.epoch {
		return nil, nil, false
	}
	if req.SinceRev < s.retireFloor || req.SinceRev > s.rev {
		return nil, nil, false
	}
	if req.SinceRev == 0 {
		// 「我什么都没有、但这个纪元是好的」：按线协议回空增量（记录视图用它省掉整份重发）。
		return []wire.ConvItem{}, nil, true
	}
	budget := SnapshotBudgetBytes
	items = make([]wire.ConvItem, 0, 16)
	for _, it := range s.order {
		if s.itemRev[it.ID] <= req.SinceRev {
			continue
		}
		w := itemWeight(it)
		if len(items) > 0 && w > budget {
			return nil, nil, false
		}
		if len(items) >= MaxSnapshotItems {
			return nil, nil, false
		}
		budget -= w
		items = append(items, *it)
	}
	for _, t := range s.retired {
		if t.rev > req.SinceRev {
			retracted = append(retracted, t.id)
		}
	}
	if len(items) == 0 && len(retracted) == 0 {
		items = []wire.ConvItem{}
	}
	return items, retracted, true
}

// WindowItems 按与进行中快照完全相同的三种取法（最新 / beforeSeq / limit、afterSeq）切一段记录条目
// 记录视图与 daemon 的 store.window 必须逐字段一致，所以共用同一份实现。
func WindowItems(items []wire.ConvItem, req wire.ConvSnapshotRequest) (out []wire.ConvItem, olderSeq int64, more bool) {
	s := newStore("", "")
	for _, it := range items {
		p := new(wire.ConvItem)
		*p = it
		s.items[it.ID] = p
		s.order = append(s.order, p)
		if it.Seq > s.lastSeq {
			s.lastSeq = it.Seq
		}
	}
	sort.SliceStable(s.order, func(i, j int) bool { return s.order[i].Seq < s.order[j].Seq })
	return s.window(req)
}
