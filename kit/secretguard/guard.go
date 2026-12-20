package secretguard

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/kit/secretmem"
)

// MaxExactValueLen 是用精确变形表匹配的值的最大长度。更长的值（变形加起来会占满锁页池）在持有期间用
// 带密钥指纹认完整的值，用「开头精确 + 分段检查点」认写到一半的值（见 longHead），流式输出的效果一样。
const MaxExactValueLen = 4096

// longHeadLen 是长值每个变形在锁页池里留的开头字节数，也是分段检查点的间隔。
const longHeadLen = 64

// ErrNoKey 表示守卫没有 K_guard：不能生成指纹，这条交付要拒收（失败即关闭）。
var ErrNoKey = errors.New("secretguard: 缺少 K_guard")

// Options 配置一个 Guard。
type Options struct {
	// Pool 存放值、变形和 K_guard。必须非 nil。
	Pool *secretmem.Pool
	// Key 是 K_guard（32 字节）。Guard 会把它拷进 Pool，调用方应在返回后自行清零。
	Key []byte
	// PersistLowEntropy 为 true 表示钥匙串可用，低熵值的指纹也可以落盘；
	// 为 false（降级为凭证文件）时，只有高熵值的指纹才会出现在 Export 里。
	PersistLowEntropy bool
	// ExactMaxLen 是放精确变形表的值的最大长度；0 = MaxExactValueLen。更长的值持有期间也只靠指纹匹配。
	// `secret run` 客户端的锁页池只有 16 KB，用它把变形表的占用压在池子以内。
	ExactMaxLen int
	// SlowScan defaults to one second. OnSlowScan runs on the scanner after it releases guard locks.
	SlowScan   time.Duration
	OnSlowScan func(ScanStat)
}

type ScanStat struct {
	Bytes                      int
	ScopeAll                   bool
	Passes, FPSessions, FPLens int
	Took                       time.Duration
}

type Shape struct {
	Entries, Held, FPSessions, FPLens, LegacyGroups, MachineLens, TaintScopes, TaintsMaxPerScope int
}

type scanSample struct {
	stat  ScanStat
	since time.Time
}

type writerSample struct {
	op    string
	since time.Time
}

// Guard 保存本机全部有效的已交付值及其指纹，并提供改写入口。并发安全。
type Guard struct {
	pool     *secretmem.Pool
	key      *secretmem.Buf
	persistL bool
	exactMax int

	buildMu    sync.Mutex
	mu         sync.RWMutex
	entries    map[string]*Entry // requestID → entry
	taints     map[string][]taint
	taintSizes [maxTaintsPerSession + 1]int
	retired    []*Entry // removed entries whose buffers are cleared after index publication

	idx       atomic.Pointer[fpIndex]
	active    atomic.Bool
	closed    atomic.Bool
	inflight  atomic.Int64
	drained   chan struct{}
	drainOnce sync.Once
	closeDone chan struct{}

	scans      [32]atomic.Pointer[scanSample]
	shape      atomic.Pointer[Shape]
	legacy     atomic.Int64
	writerWait atomic.Pointer[writerSample]
	slowScan   time.Duration
	onSlowScan func(ScanStat)

	testHookFPScan        func()
	testHookFPProbe       func()
	testHookBeforePublish func()
}

// Entry 是一条已交付值的守卫记录。
//
// 指纹按申请会话确认，适用于本机所有会话。
type Entry struct {
	SessionID string
	RequestID string

	value    *secretmem.Buf
	variants []heldVariant
	heads    []longHead
	fps      []Fingerprint
	persist  bool
	dropping bool
}

type heldVariant struct {
	kind string
	buf  *secretmem.Buf
}

// longHead 让流式过滤在值的持有期间也认得出长值「写到一半」：变形的开头 longHeadLen 个字节放在锁页池里精确比较，
// 更长的前缀按每 longHeadLen 个字节一个带密钥的检查点核对（最后不满一段的几个字节不核对，宁可多遮）。
// 检查点只在内存里、值作废即清掉，从不落盘——落盘的只有整个变形的指纹，拿到 K_guard 与指纹文件也无法逐段猜出原值。
type longHead struct {
	kind string
	n    int                // 变形全长
	head *secretmem.Buf     // 前 min(longHeadLen, n−1) 个字节
	cps  [][confirmLen]byte // cps[i]：前 (i+2)·longHeadLen 个字节的检查点
}

// taint 是一条续接遮罩记录：某个值的前半截已经按普通输出放行、进了会话的留存，后半截来时才认出来、在流里
// 遮成了 Mask。留存里因此是「前半截 + Mask」：前半截已经认不出来，整条值的指纹也对不上。记下前半截的带密钥
// 确认值（不存前半截本身），快照、归档、读屏这些从留存派生的出口扫描时，把「这段前半截 + Mask」整段遮掉。
// 只在内存里，随会话移除删掉。前半截在实时画面上已经露过，这条记录不比留存本身多泄露任何东西。
type taint struct {
	n       int // 前半截去掉 CR/LF 之后的字节数
	confirm [confirmLen]byte
}

// maxTaintsPerSession 是每个会话最多留的续接遮罩记录数；超出丢最早的。
const maxTaintsPerSession = 256

// New 建一个 Guard。
func New(o Options) (*Guard, error) {
	if o.Pool == nil {
		return nil, errors.New("secretguard: 需要锁页池")
	}
	if len(o.Key) == 0 {
		return nil, ErrNoKey
	}
	k, err := o.Pool.Copy(o.Key)
	if err != nil {
		return nil, err
	}
	exactMax := o.ExactMaxLen
	if exactMax <= 0 || exactMax > MaxExactValueLen {
		exactMax = MaxExactValueLen
	}
	slowScan := o.SlowScan
	if slowScan <= 0 {
		slowScan = time.Second
	}
	g := &Guard{
		pool: o.Pool, key: k, persistL: o.PersistLowEntropy, exactMax: exactMax,
		entries: make(map[string]*Entry), taints: make(map[string][]taint),
		drained: make(chan struct{}), closeDone: make(chan struct{}),
		slowScan: slowScan, onSlowScan: o.OnSlowScan,
	}
	g.idx.Store(&fpIndex{})
	return g, nil
}

// Active 报告当前是否有任何需要过滤的条目。
func (g *Guard) Active() bool {
	return g != nil && !g.closed.Load() && g.active.Load()
}

func (g *Guard) enter() bool {
	if g == nil || g.closed.Load() {
		return false
	}
	g.inflight.Add(1)
	// Close may have started between the first check and registration.
	if g.closed.Load() {
		g.leave()
		return false
	}
	return true
}

func (g *Guard) leave() {
	if g.inflight.Add(-1) == 0 && g.closed.Load() {
		g.drainOnce.Do(func() { close(g.drained) })
	}
}

func (g *Guard) lockWriter(op string) bool {
	if g == nil || g.closed.Load() {
		return false
	}
	wait := &writerSample{op: op, since: time.Now()}
	g.writerWait.CompareAndSwap(nil, wait)
	g.buildMu.Lock()
	g.writerWait.CompareAndSwap(wait, nil)
	if !g.enter() {
		g.buildMu.Unlock()
		return false
	}
	return true
}

func (g *Guard) unlockWriter() {
	g.buildMu.Unlock()
	g.leave()
}

func (g *Guard) mutate(op string, fn func() (changed bool, needIndex bool)) bool {
	if !g.lockWriter(op) {
		return false
	}
	defer g.unlockWriter()
	return g.mutateLocked(fn)
}

func (g *Guard) mutateLocked(fn func() (changed bool, needIndex bool)) bool {
	g.mu.Lock()
	changed, needIndex := fn()
	var input []indexInput
	if needIndex {
		input = g.collectIndexInputLocked()
	}
	g.updateActiveLocked()
	if !needIndex {
		g.updateShapeLocked()
	}
	g.mu.Unlock()

	if needIndex {
		idx := buildIndex(g.idx.Load(), g.key.Bytes(), input)
		if g.testHookBeforePublish != nil {
			g.testHookBeforePublish()
		}
		g.idx.Store(idx)

		g.mu.Lock()
		for _, e := range g.entries {
			if e.dropping {
				e.releaseValue()
				e.dropping = false
			}
		}
		for _, e := range g.retired {
			e.releaseValue()
		}
		g.retired = nil
		g.updateShapeLocked()
		g.mu.Unlock()
	}
	return changed
}

func (g *Guard) updateActiveLocked() {
	g.active.Store(len(g.entries) > 0 || len(g.taints) > 0)
}

func (g *Guard) updateShapeLocked() {
	idx := g.idx.Load()
	shape := Shape{
		Entries: len(g.entries), LegacyGroups: len(idx.legacy), TaintScopes: len(g.taints),
		FPSessions: len(idx.legacy), FPLens: idx.lengths,
	}
	if idx.machine != nil {
		shape.MachineLens = len(idx.machine.lens)
		shape.FPSessions++
	}
	var legacy int64
	for _, e := range g.entries {
		if e.value != nil {
			shape.Held++
		}
		for _, fingerprint := range e.fps {
			if !fingerprint.hasMachine {
				legacy++
				break
			}
		}
	}
	for n := len(g.taintSizes) - 1; n > 0; n-- {
		if g.taintSizes[n] > 0 {
			shape.TaintsMaxPerScope = n
			break
		}
	}
	g.shape.Store(&shape)
	g.legacy.Store(legacy)
}

// LegacyCount reports entries that still require the session prefilter.
func (g *Guard) LegacyCount() int64 {
	return g.legacy.Load()
}

func (g *Guard) Shape() Shape {
	if g != nil {
		if shape := g.shape.Load(); shape != nil {
			return *shape
		}
	}
	return Shape{}
}

func (g *Guard) WriterWait() (op string, since time.Time) {
	if g != nil {
		if wait := g.writerWait.Load(); wait != nil {
			return wait.op, wait.since
		}
	}
	return "", time.Time{}
}

func (g *Guard) Inflight() []ScanStat {
	var out []ScanStat
	if g != nil {
		now := time.Now()
		for i := range g.scans {
			if scan := g.scans[i].Load(); scan != nil {
				stat := scan.stat
				stat.Took = now.Sub(scan.since)
				out = append(out, stat)
			}
		}
	}
	return out
}

func (g *Guard) beginScan(n int, scope string) (int, *scanSample) {
	sample := &scanSample{stat: ScanStat{Bytes: n, ScopeAll: scope == AllSessions}, since: time.Now()}
	for i := range g.scans {
		if g.scans[i].CompareAndSwap(nil, sample) {
			return i, sample
		}
	}
	return -1, sample
}

func (g *Guard) endScan(slot int, sample *scanSample, idx *fpIndex, passes int) {
	if slot >= 0 {
		g.scans[slot].Store(nil)
	}
	stat := sample.stat
	stat.Took = time.Since(sample.since)
	stat.Passes = passes
	if idx != nil {
		stat.FPSessions = len(idx.legacy)
		if idx.machine != nil {
			stat.FPSessions++
		}
		stat.FPLens = idx.lengths
	}
	g.leave()
	if g.onSlowScan != nil && stat.Took >= g.slowScan {
		g.onSlowScan(stat)
	}
}

// Add 登记一个已交付的值：生成变形放进锁页池，并生成指纹。池不够时整条拒收，不留半截。
// 守卫自己在池里存一份值的拷贝；调用方的 value 仍归调用方（用完自己清零）。
func (g *Guard) Add(sessionID, requestID string, value []byte) (*Entry, error) {
	if !g.enter() {
		return nil, ErrNoKey
	}
	defer g.leave()
	if len(value) < MinVariantLen {
		return nil, errors.New("secretguard: 值太短")
	}
	vbuf, err := g.pool.Copy(value)
	if err != nil {
		return nil, err
	}
	e, err := g.add(sessionID, requestID, vbuf)
	if err != nil {
		vbuf.Free()
		return nil, err
	}
	return e, nil
}

// AddOwned 同 Add，但接管调用方已经放在守卫同一块池里的值，不再多拷一份：池只有 16 KB 的客户端
// （secret run）上，一个 8 KB 的值放两份就放不下了。成功返回之后这块缓冲归守卫所有（作废时由守卫清零归还），
// 调用方不得再 Free 它、也不得再写它；失败时缓冲仍归调用方，由调用方清零归还。value 必须来自守卫所用的那块池。
func (g *Guard) AddOwned(sessionID, requestID string, value *secretmem.Buf) (*Entry, error) {
	if g == nil {
		return nil, ErrNoKey
	}
	if value == nil || value.Len() < MinVariantLen {
		return nil, errors.New("secretguard: 值太短")
	}
	return g.add(sessionID, requestID, value)
}

// add 以 vbuf 作为条目持有的值生成变形与指纹。失败时不碰 vbuf（归调用方处置），已经放进池里的变形一并释放。
func (g *Guard) add(sessionID, requestID string, vbuf *secretmem.Buf) (*Entry, error) {
	if !g.lockWriter("add") {
		return nil, ErrNoKey
	}
	defer g.unlockWriter()
	value := vbuf.Bytes()
	e := &Entry{SessionID: sessionID, RequestID: requestID}
	rollback := func() { e.releaseValue() }
	vars := Variants(value)
	defer func() {
		for i := range vars {
			clear(vars[i].Data)
		}
	}()
	key := g.key.Bytes()
	legacyBase, base := prefilterBase(key, sessionID), machineBase(key)
	for _, v := range vars {
		e.fps = append(e.fps, Fingerprint{
			Kind: v.Kind, Len: len(v.Data), Pre: rollHash(legacyBase, v.Data),
			Confirm: confirmValue(key, sessionID, v.Kind, v.Data),
			machine: rollHash(base, v.Data), hasMachine: true,
		})
		if len(value) > g.exactMax {
			h, err := g.makeLongHead(key, v)
			if err != nil {
				rollback()
				return nil, err
			}
			e.heads = append(e.heads, h)
			continue
		}
		b, err := g.pool.Copy(v.Data)
		if err != nil {
			rollback()
			return nil, err
		}
		e.variants = append(e.variants, heldVariant{kind: v.Kind, buf: b})
	}
	e.value = vbuf // 变形都放得下了才把值交给条目：此前任何一步失败，rollback 都不会碰 vbuf
	e.persist = g.CanPersist(value)
	g.mutateLocked(func() (bool, bool) {
		old := g.entries[requestID]
		if old != nil {
			g.retired = append(g.retired, old)
		}
		g.entries[requestID] = e
		return true, old != nil || len(e.variants) == 0
	})
	return e, nil
}

func (g *Guard) makeLongHead(key []byte, v Variant) (longHead, error) {
	hl := min(longHeadLen, len(v.Data)-1)
	b, err := g.pool.Copy(v.Data[:hl])
	if err != nil {
		return longHead{}, err
	}
	h := longHead{kind: v.Kind, n: len(v.Data), head: b}
	for m := 2; m*longHeadLen < len(v.Data); m++ {
		h.cps = append(h.cps, confirmIn(key, checkpointDomain, "", v.Kind, v.Data[:m*longHeadLen]))
	}
	return h, nil
}

// prefixOf 报告 t 是不是这个变形的真前缀（开头精确比较，更长的部分核对到最后一个检查点）。
func (h *longHead) prefixOf(key, t []byte) bool {
	if len(t) == 0 || len(t) >= h.n {
		return false
	}
	hd := h.head.Bytes()
	if len(t) <= len(hd) {
		return bytes.Equal(hd[:len(t)], t)
	}
	if !bytes.Equal(hd, t[:len(hd)]) {
		return false
	}
	m := len(t) / longHeadLen
	if m < 2 {
		return true
	}
	want := h.cps[m-2]
	got := confirmIn(key, checkpointDomain, "", h.kind, t[:m*longHeadLen])
	return hmac.Equal(got[:], want[:])
}

// Load 从落盘的指纹恢复条目（daemon 重启后）。恢复的条目没有值也没有精确变形，只靠指纹。
func (g *Guard) Load(sessionID, requestID string, fps []Fingerprint) {
	if len(fps) == 0 {
		return
	}
	e := &Entry{SessionID: sessionID, RequestID: requestID, fps: append([]Fingerprint(nil), fps...), persist: true}
	g.mutate("Load", func() (bool, bool) {
		if g.entries[requestID] != nil {
			return false, false
		}
		g.entries[requestID] = e
		return true, true
	})
}

// DropValue 让一个条目放弃值和精确变形（值作废 / 撤销），只留指纹。
func (g *Guard) DropValue(requestID string) {
	g.mutate("DropValue", func() (bool, bool) {
		if e := g.entries[requestID]; e != nil && e.value != nil {
			e.dropping = true
			return true, true
		}
		return false, false
	})
}

// RemoveSession 释放该会话名下的值并移除该会话的续接记录。指纹仍对本机有效。
func (g *Guard) RemoveSession(sessionID string) {
	g.mutate("RemoveSession", func() (bool, bool) {
		changed := g.dropScopeLocked(sessionID)
		needIndex := false
		for _, e := range g.entries {
			if e.SessionID == sessionID && e.value != nil {
				e.dropping = true
				needIndex = true
			}
		}
		return changed || needIndex, needIndex
	})
}

// Expire 删除一个会话名下的全部条目。
func (g *Guard) Expire(sessionID string) {
	g.mutate("Expire", func() (bool, bool) {
		changed := g.dropScopeLocked(sessionID)
		needIndex := false
		for id, e := range g.entries {
			if e.SessionID == sessionID {
				g.retireLocked(id, e)
				needIndex = true
			}
		}
		return changed || needIndex, needIndex
	})
}

// Remove 删除一个条目。
func (g *Guard) Remove(requestID string) {
	g.mutate("Remove", func() (bool, bool) {
		if e := g.entries[requestID]; e != nil {
			g.retireLocked(requestID, e)
			return true, true
		}
		return false, false
	})
}

func (g *Guard) retireLocked(id string, e *Entry) {
	g.retired = append(g.retired, e)
	delete(g.entries, id)
}

// Value 把条目当前的值拷给调用方（调用方负责清零）。值已作废时 ok=false。
func (g *Guard) Value(requestID string) (value []byte, ok bool) {
	if g == nil {
		return nil, false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	e := g.entries[requestID]
	if g.closed.Load() || e == nil || e.value == nil {
		return nil, false
	}
	return append([]byte(nil), e.value.Bytes()...), true
}

// Holds 报告条目是否仍持有值。
func (g *Guard) Holds(requestID string) bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	e := g.entries[requestID]
	return !g.closed.Load() && e != nil && e.value != nil
}

// Close 等待所有已进入的操作，然后清零并归还锁页。
func (g *Guard) Close() {
	if g == nil {
		return
	}
	if !g.closed.CompareAndSwap(false, true) {
		<-g.closeDone
		return
	}
	if g.inflight.Load() == 0 {
		g.drainOnce.Do(func() { close(g.drained) })
	}
	<-g.drained

	g.buildMu.Lock()
	g.mu.Lock()
	g.idx.Store(&fpIndex{})
	g.active.Store(false)
	for id, e := range g.entries {
		e.releaseValue()
		delete(g.entries, id)
	}
	clear(g.taints)
	clear(g.taintSizes[:])
	g.updateShapeLocked()
	g.key.Free()
	g.mu.Unlock()
	g.buildMu.Unlock()
	close(g.closeDone)
}

// AddTaint 登记一条续接遮罩记录（见 taint）；prefix 中的 CR/LF 不计。
func (g *Guard) AddTaint(scope string, prefix []byte) {
	if scope == AllSessions || !g.enter() {
		return
	}
	defer g.leave()
	flat := prefix
	if bytes.ContainsAny(prefix, "\r\n") {
		flat, _ = stripCRLF(prefix)
		defer clear(flat)
	}
	if len(flat) == 0 {
		return
	}
	t := taint{n: len(flat), confirm: confirmIn(g.key.Bytes(), taintDomain, scope, "", flat)}
	g.mu.Lock()
	defer g.mu.Unlock()
	list := g.taints[scope]
	for _, x := range list {
		if x == t {
			return
		}
	}
	if len(list) == maxTaintsPerSession {
		copy(list, list[1:])
		list[len(list)-1] = t
		return
	}
	if len(list) > 0 {
		g.taintSizes[len(list)]--
	}
	g.taints[scope] = append(list, t)
	g.taintSizes[len(list)+1]++
	g.updateActiveLocked()
	g.updateShapeLocked()
}

// DropScope 移除指定 scope 的续接记录。
func (g *Guard) DropScope(scope string) {
	if g == nil || g.closed.Load() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed.Load() && g.dropScopeLocked(scope) {
		g.updateActiveLocked()
		g.updateShapeLocked()
	}
}

func (g *Guard) dropScopeLocked(scope string) bool {
	if n := len(g.taints[scope]); n > 0 {
		g.taintSizes[n]--
		delete(g.taints, scope)
		return true
	}
	return false
}

// ExportEntry 是 Export 的一条记录：属于哪个会话、哪条请求、哪些指纹。
type ExportEntry struct {
	SessionID   string
	RequestID   string
	Fingerprint []FileFingerprint
}

// CanPersist 报告这个值的指纹能不能落盘：钥匙串可用时都能；降级成凭证文件时只有高熵值能。
// 取件时先问它：不能落盘的值一旦 daemon 重启，指纹就只剩内存里的那一份，值就遮不住了。
// 调用方（L-CLOUD 的取件路径）据此以 guard_unavailable 收掉，不把值交给对话。
func (g *Guard) CanPersist(value []byte) bool {
	if g == nil {
		return false
	}
	return g.persistL || HighEntropy(value)
}

// Export 返回可以落盘的指纹：钥匙串可用时是全部条目，降级时只有高熵值的条目。
func (g *Guard) Export() []ExportEntry {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed.Load() {
		return nil
	}
	var out []ExportEntry
	for _, e := range g.entries {
		if !e.persist {
			continue
		}
		fe := ExportEntry{SessionID: e.SessionID, RequestID: e.RequestID}
		for _, f := range e.fps {
			fe.Fingerprint = append(fe.Fingerprint, f.toFile())
		}
		out = append(out, fe)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

// LoadFile 把落盘记录恢复成条目。
func (g *Guard) LoadFile(sessionID, requestID string, fps []FileFingerprint) {
	var parsed []Fingerprint
	for _, f := range fps {
		if fp, ok := f.toFingerprint(); ok {
			parsed = append(parsed, fp)
		}
	}
	g.Load(sessionID, requestID, parsed)
}

// Fingerprints 返回条目的指纹（测试和落盘用）。
func (g *Guard) Fingerprints(requestID string) []Fingerprint {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed.Load() {
		return nil
	}
	if e := g.entries[requestID]; e != nil {
		return append([]Fingerprint(nil), e.fps...)
	}
	return nil
}

func (e *Entry) releaseValue() {
	if e.value != nil {
		e.value.Free()
		e.value = nil
	}
	for _, v := range e.variants {
		v.buf.Free()
	}
	e.variants = nil
	for _, h := range e.heads {
		h.head.Free()
		clear(h.cps)
	}
	e.heads = nil
}

// ---- 指纹索引 ----

// fpIndex is immutable after publication. Machine fingerprints share a rolling
// hash; old fingerprints retain the base derived for their owner.
type fpIndex struct {
	machine                  *fpGroup
	legacy                   map[string]*fpGroup
	maxLen, holdMax, lengths int
}

type fpGroup struct {
	base     uint64
	lens     []int
	byLength map[int]int
	pow      []uint64
	tables   []map[uint64][]fpCand
	filters  []fpFilter
}

// fpFilter 是一个长度槽的预筛：只放行表里可能有候选的哈希。发布后不可变。
type fpFilter struct {
	single bool       // 槽里只有一个哈希值
	pre    uint64     // single 时的那个值
	bits   [32]uint64 // 多个值时的 2048 位图：第 h&2047 位与第 (h>>11)&2047 位
}

func (f *fpFilter) mayHave(h uint64) bool {
	if f.single {
		return h == f.pre
	}
	lo := h & 2047
	hi := (h >> 11) & 2047
	return f.bits[lo>>6]&(1<<(lo&63)) != 0 && f.bits[hi>>6]&(1<<(hi&63)) != 0
}

// minScanLen：任何匹配需要的最少字节数（I6）。
const minScanLen = MinVariantLen - 1

type fpCand struct {
	lenIdx       int
	pre          uint64
	ownerSession string
	kind         string
	c            []byte
}

type indexInput struct {
	session   string
	fps       []Fingerprint
	valueGone bool
}

func (g *Guard) collectIndexInputLocked() []indexInput {
	in := make([]indexInput, 0, len(g.entries))
	for _, e := range g.entries {
		if len(e.variants) == 0 || e.dropping {
			in = append(in, indexInput{session: e.SessionID, fps: e.fps, valueGone: e.value == nil || e.dropping})
		}
	}
	return in
}

func buildIndex(prev *fpIndex, key []byte, in []indexInput) *fpIndex {
	idx := &fpIndex{legacy: make(map[string]*fpGroup)}
	for _, item := range in {
		for _, f := range item.fps {
			var group, previous *fpGroup
			pre := f.Pre
			if f.hasMachine {
				previous = prev.machine
				if idx.machine == nil {
					idx.machine = newFPGroup(previous, func() uint64 { return machineBase(key) })
				}
				group, pre = idx.machine, f.machine
			} else {
				previous = prev.legacy[item.session]
				group = idx.legacy[item.session]
				if group == nil {
					group = newFPGroup(previous, func() uint64 { return prefilterBase(key, item.session) })
					idx.legacy[item.session] = group
				}
			}
			at, exists := group.byLength[f.Len]
			if !exists {
				at = group.addLength(f.Len, previous)
				idx.lengths++
			}
			cand := fpCand{lenIdx: at, pre: pre, ownerSession: item.session, kind: f.Kind, c: f.Confirm[:]}
			table := group.tables[cand.lenIdx]
			table[cand.pre] = append(table[cand.pre], cand)
			idx.maxLen = max(idx.maxLen, f.Len)
			if item.valueGone {
				idx.holdMax = max(idx.holdMax, f.Len)
			}
		}
	}
	if idx.machine != nil {
		idx.machine.sealFilters()
	}
	for _, group := range idx.legacy {
		group.sealFilters()
	}
	return idx
}

func newFPGroup(prev *fpGroup, base func() uint64) *fpGroup {
	group := &fpGroup{byLength: make(map[int]int)}
	if prev != nil {
		group.base = prev.base
	} else {
		group.base = base()
	}
	return group
}

func (s *fpGroup) sealFilters() {
	s.filters = make([]fpFilter, len(s.tables))
	for i, table := range s.tables {
		var f fpFilter
		if len(table) == 1 {
			f.single = true
			for h := range table {
				f.pre = h
			}
		} else {
			for h := range table {
				lo := h & 2047
				hi := (h >> 11) & 2047
				f.bits[lo>>6] |= 1 << (lo & 63)
				f.bits[hi>>6] |= 1 << (hi & 63)
			}
		}
		s.filters[i] = f
	}
}

func (s *fpGroup) addLength(n int, prev *fpGroup) int {
	at := len(s.lens)
	s.byLength[n] = at
	s.lens = append(s.lens, n)
	s.tables = append(s.tables, make(map[uint64][]fpCand))
	if prev != nil {
		if i, ok := prev.byLength[n]; ok {
			s.pow = append(s.pow, prev.pow[i])
			return at
		}
	}
	pow, base := uint64(1), s.base
	for L := n; L > 0; L >>= 1 {
		if L&1 != 0 {
			pow = mulmod61(pow, base)
		}
		base = mulmod61(base, base)
	}
	s.pow = append(s.pow, pow)
	return at
}

type interval struct{ s, e int }

// AllSessions is used when the input has no specific scope for continuation records.
const AllSessions = ""

var exactWindow = 1 << 20

// findExactLocked finds matches with starts in [lo, hi), including patterns
// that extend into the overlap after hi. The caller holds the read lock.
func (g *Guard) findExactLocked(b []byte, lo, hi int) []interval {
	var hits []interval
	check := func(pat []byte) {
		if len(pat) == 0 {
			return
		}
		end := hi + min(len(pat)-1, len(b)-hi)
		var match interval
		for from := lo; from < hi && from <= end-len(pat); {
			i := bytes.Index(b[from:end], pat)
			if i < 0 {
				break
			}
			start := from + i
			if match.e < start && match.e > match.s {
				hits = append(hits, match)
				match = interval{}
			}
			if match.e == match.s {
				match.s = start
			}
			match.e = start + len(pat)
			from = start + 1
		}
		if match.e > match.s {
			hits = append(hits, match)
		}
	}
	for _, e := range g.entries {
		for _, v := range e.variants {
			check(v.buf.Bytes())
		}
		for _, h := range e.heads {
			check(h.head.Bytes())
		}
	}
	return hits
}

// scanFP hashes against the published snapshot without holding guard locks.
// The caller has registered its use of the key with enter.
func (g *Guard) scanFP(idx *fpIndex, b []byte, scope string) []interval {
	if idx.lengths == 0 || len(b) < MinVariantLen {
		return nil
	}
	if g.testHookFPScan != nil {
		g.testHookFPScan()
	}
	key := g.key.Bytes()
	var hits []interval
	check := func(s *fpGroup) {
		if s == nil || !s.inScope(scope) {
			return
		}
		for n, L := range s.lens {
			if len(b) < L {
				continue
			}
			table, pow := s.tables[n], s.pow[n]
			var h uint64
			for i, c := range b {
				h = mulmod61(h, s.base) + uint64(c) + 1
				if h >= mod61 {
					h -= mod61
				}
				if i >= L {
					out := mulmod61(pow, uint64(b[i-L])+1)
					if h >= out {
						h -= out
					} else {
						h = h + mod61 - out
					}
				}
				if i < L-1 {
					continue
				}
				start := i - L + 1
				if !s.filters[n].mayHave(h) {
					continue
				}
				if g.testHookFPProbe != nil {
					g.testHookFPProbe()
				}
				for _, c := range table[h] {
					want := confirmValue(key, c.ownerSession, c.kind, b[start:i+1])
					if hmac.Equal(want[:], c.c) {
						hits = append(hits, interval{start, i + 1})
						break
					}
				}
			}
		}
	}
	check(idx.machine)
	for _, group := range idx.legacy {
		check(group)
	}
	return hits
}

func (s *fpGroup) inScope(scope string) bool { return true }

func mergeIntervals(hits []interval) []interval {
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].s != hits[j].s {
			return hits[i].s < hits[j].s
		}
		return hits[i].e > hits[j].e
	})
	out := []interval{hits[0]}
	for _, h := range hits[1:] {
		last := &out[len(out)-1]
		if h.s <= last.e {
			if h.e > last.e {
				last.e = h.e
			}
			continue
		}
		out = append(out, h)
	}
	return out
}

func applyMask(b []byte, iv []interval) []byte {
	if len(iv) == 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	prev := 0
	for _, h := range iv {
		out = append(out, b[prev:h.s]...)
		out = append(out, Mask...)
		prev = h.e
	}
	return append(out, b[prev:]...)
}

// Bytes 把 b 里命中的变形换成 Mask，返回新切片和命中次数。没有命中时原样返回 b。指纹按全部会话匹配。
func (g *Guard) Bytes(b []byte) ([]byte, int) { return g.BytesIn(AllSessions, b) }

// BytesIn applies the byte matcher to input from scope.
func (g *Guard) BytesIn(scope string, b []byte) ([]byte, int) {
	if len(b) < minScanLen {
		return b, 0
	}
	if !g.Active() || !g.enter() {
		return b, 0
	}
	slot, sample := g.beginScan(len(b), scope)
	found := g.findMatches(b, scope, false, false)
	g.endScan(slot, sample, found.idx, found.passes)
	iv := mergeIntervals(found.hits)
	return applyMask(b, iv), len(iv)
}

// String 同 Bytes，作用于字符串。
func (g *Guard) String(s string) (string, int) {
	if s == "" || !g.Active() {
		return s, 0
	}
	out, n := g.Text([]byte(s))
	if n == 0 {
		return s, 0
	}
	return string(out), n
}

// Text also masks forms split by CR/LF.
func (g *Guard) Text(b []byte) ([]byte, int) { return g.TextIn(AllSessions, b) }

// TextIn uses scope to select continuation records.
func (g *Guard) TextIn(scope string, b []byte) ([]byte, int) {
	if len(b) < minScanLen {
		return b, 0
	}
	if !g.Active() || !g.enter() {
		return b, 0
	}
	iv := mergeIntervals(g.findText(b, scope))
	return applyMask(b, iv), len(iv)
}

func (g *Guard) findText(b []byte, scope string) []interval {
	slot, sample := g.beginScan(len(b), scope)
	found := g.findMatches(b, scope, true, false)
	g.endScan(slot, sample, found.idx, found.passes)
	return found.hits
}

type scanResult struct {
	hits    []interval
	idx     *fpIndex
	passes  int
	partial int
	over    interval
	maxLen  int
}

func (g *Guard) findMatches(b []byte, scope string, text, stream bool) scanResult {
	budget := taintScanBudget
	folded := text && bytes.ContainsAny(b, "\r\n")
	raw := g.scanExactWindows(b, scope, text && !folded, stream, &budget)
	if !folded {
		raw.hits = append(raw.hits, g.scanFP(raw.idx, b, scope)...)
		return raw
	}

	stripped, removed := stripCRLF(b)
	defer clear(stripped)
	flat := g.scanExactWindows(stripped, scope, true, stream, &budget)
	// Use the last index observed under a read lock for both passes.
	raw.idx = flat.idx
	raw.hits = append(raw.hits, g.scanFP(raw.idx, b, scope)...)
	flat.hits = append(flat.hits, g.scanFP(raw.idx, stripped, scope)...)
	for _, h := range flat.hits {
		raw.hits = append(raw.hits, interval{originOf(removed, h.s), originOf(removed, h.e-1) + 1})
	}
	raw.passes += flat.passes
	raw.maxLen = max(raw.maxLen, flat.maxLen)
	if stream && flat.partial >= 0 && len(stripped)-flat.partial >= minWrappedHold {
		start := originOf(removed, flat.partial)
		if len(b)-start > wrappedSpanMax(len(stripped)-flat.partial) {
			raw.over = interval{start, originOf(removed, len(stripped)-1) + 1}
		} else if raw.partial < 0 || start < raw.partial {
			raw.partial = start
		}
	}
	return raw
}

func (g *Guard) scanExactWindows(b []byte, scope string, taints, stream bool, budget *int) scanResult {
	found := scanResult{partial: -1, passes: 1}
	for lo := 0; ; {
		hi := lo + min(exactWindow, len(b)-lo)
		g.mu.RLock()
		found.hits = append(found.hits, g.findExactLocked(b, lo, hi)...)
		if taints && len(g.taints) > 0 {
			found.hits = append(found.hits, g.findTaintsLocked(b, scope, lo, hi, budget)...)
		}
		found.idx = g.idx.Load()
		if stream && hi == len(b) {
			heldMax := g.maxPatternLenLocked(&fpIndex{})
			found.maxLen = max(heldMax, g.fpMaxLenLocked(found.idx))
			from := max(0, len(b)-exactWindow)
			from -= min(from, wrappedSpanMax(heldMax))
			found.partial, found.over = g.partialStartLocked(b[from:])
			if found.partial >= 0 {
				found.partial += from
			}
			if found.over.e > found.over.s {
				found.over.s += from
				found.over.e += from
			}
		}
		g.mu.RUnlock()
		if hi == len(b) {
			return found
		}
		lo = hi
	}
}

// taintScanBudget bounds the total number of prefix bytes fed to HMAC in a
// scan. When it runs out, mask the longest possible prefix conservatively.
const taintScanBudget = 4096

// findTaintsLocked 在（去掉 CR/LF 的）b 里找「续接遮罩记录的前半截 + Mask」。调用方持读锁。
// 同一会话的记录按前半截长度分组：每处 Mask 对每种长度只算一次 HMAC，再查集合。
func (g *Guard) findTaintsLocked(b []byte, scope string, lo, hi int, budget *int) []interval {
	end := hi + min(len(Mask)-1, len(b)-hi)
	if !bytes.Contains(b[lo:end], []byte(Mask)) {
		return nil
	}
	key := g.key.Bytes()
	mac := hmac.New(sha256.New, key)
	var sum [sha256.Size]byte
	var hits []interval
	check := func(sid string, list []taint) {
		byLen := map[int]map[[confirmLen]byte]bool{}
		maxN := 0
		for _, t := range list {
			if byLen[t.n] == nil {
				byLen[t.n] = map[[confirmLen]byte]bool{}
			}
			byLen[t.n][t.confirm] = true
			maxN = max(maxN, t.n)
		}
		for from := lo; from < hi; {
			i := bytes.Index(b[from:end], []byte(Mask))
			if i < 0 {
				return
			}
			m := from + i
			from = m + len(Mask)
			for n, set := range byLen {
				if n > m {
					continue
				}
				if *budget < n {
					hits = append(hits, interval{max(0, m-maxN), m + len(Mask)})
					*budget = 0
					break
				}
				*budget -= n
				mac.Reset()
				writeConfirmHeader(mac, taintDomain, sid, "")
				mac.Write(b[m-n : m])
				var got [confirmLen]byte
				copy(got[:], mac.Sum(sum[:0]))
				if set[got] {
					hits = append(hits, interval{m - n, m + len(Mask)})
				}
			}
		}
	}
	if scope != AllSessions {
		if list := g.taints[scope]; len(list) > 0 {
			check(scope, list)
		}
		return hits
	}
	for sid, list := range g.taints {
		check(sid, list)
	}
	return hits
}

// stripCRLF records each deletion at its offset in the stripped input.
func stripCRLF(b []byte) (stripped []byte, removed []int32) {
	stripped = make([]byte, 0, len(b))
	for _, c := range b {
		if c == '\r' || c == '\n' {
			removed = append(removed, int32(len(stripped)))
		} else {
			stripped = append(stripped, c)
		}
	}
	return stripped, removed
}

func originOf(removed []int32, i int) int {
	return i + sort.Search(len(removed), func(j int) bool { return int(removed[j]) > i })
}

// minWrappedHold：换行之后的尾巴至少有这么多个字符对得上某个变形的开头，才因「可能是换行 base64 写到一半」扣住。
// 只对上一两个字符就扣，会让恰好以那个字符结尾的普通输出行平白多等一个空闲窗口。
const minWrappedHold = 4

// wrappedSpanMax 是「对上 k 个字符的折行前缀」最多能占的原文字节数：一行一个字符、行尾 CRLF 是 3 个字节，
// 再留一点余量。超过它就不再当成写到一半扣着——否则一段前缀后面跟着源源不断的空行，扣住的尾巴会无限增长。
func wrappedSpanMax(k int) int {
	const maxInt = int(^uint(0) >> 1)
	return 3*min(k, (maxInt-16)/3) + 16
}

// partialStartLocked 返回 b 末尾「某个变形写到一半」的起点（取最早的那个，扣得最多）；没有返回 -1。
// 另按去掉 \r\n 之后的文本再看一遍：换行 base64 写到一半时（比如 base64 -w 20 刚输出头一两行），起点落在
// 它开头的原文上，换行一并算进去——这一路至少要对上 minWrappedHold 个字符，而且原文跨度不超过 wrappedSpanMax。
// 跨度超了（前缀后面跟着大量换行）就按「等不到后半截」处理：over 是要当场遮掉的前缀区间，不再扣。调用方持读锁。
func (g *Guard) partialStartLocked(b []byte) (start int, over interval) {
	start = -1
	if n := g.partialLenLocked(b); n > 0 {
		start = len(b) - n
	}
	if !bytes.ContainsAny(b, "\r\n") {
		return start, over
	}
	stripped, removed := stripCRLF(b)
	defer clear(stripped)
	if len(stripped) == 0 {
		return start, over
	}
	k := g.partialLenLocked(stripped)
	if k < minWrappedHold {
		return start, over
	}
	i := originOf(removed, len(stripped)-k)
	if len(b)-i > wrappedSpanMax(k) {
		return start, interval{i, originOf(removed, len(stripped)-1) + 1}
	}
	if start < 0 || i < start {
		start = i
	}
	return start, over
}

// partialLenLocked 返回 b 的尾部是某个变形真前缀的最长长度（0 = 没有）：持有中的精确变形，以及持有中的长值
// （开头与检查点）。值作废之后只剩指纹，认不出写到一半，靠 fpHoldLenLocked 一直扣着尾巴。调用方持读锁。
func (g *Guard) partialLenLocked(b []byte) int {
	return max(g.exactPartialLenLocked(b), g.longPartialLenLocked(b))
}

// longPartialLenLocked 同 exactPartialLenLocked，作用于持有中的长值。调用方持读锁。
func (g *Guard) longPartialLenLocked(b []byte) int {
	best := 0
	var key []byte
	for _, e := range g.entries {
		for i := range e.heads {
			h := &e.heads[i]
			first := h.head.Bytes()[0]
			for at := max(0, len(b)-(h.n-1)); at < len(b); at++ {
				j := bytes.IndexByte(b[at:], first)
				if j < 0 {
					break
				}
				at += j
				if len(b)-at <= best {
					break // 再往后的起点只会更短
				}
				if key == nil {
					key = g.key.Bytes()
				}
				if h.prefixOf(key, b[at:]) {
					best = len(b) - at
					break
				}
			}
		}
	}
	return best
}

// exactPartialLenLocked 返回 b 的尾部是某个精确变形真前缀的最长长度（0 = 没有）。调用方持读锁。
func (g *Guard) exactPartialLenLocked(b []byte) int {
	hold := 0
	for _, e := range g.entries {
		for _, v := range e.variants {
			pat := v.buf.Bytes()
			if len(pat) < 2 {
				continue
			}
			lo := len(b) - (len(pat) - 1)
			if lo < 0 {
				lo = 0
			}
			for i := lo; i < len(b); i++ {
				if b[i] == pat[0] && bytes.HasPrefix(pat, b[i:]) {
					if n := len(b) - i; n > hold {
						hold = n
					}
					break
				}
			}
		}
	}
	return hold
}

func (g *Guard) fpMaxLenLocked(idx *fpIndex) int { return idx.maxLen }

// fpHoldLenLocked reports the longest value that is matched only by fingerprint.
func (g *Guard) fpHoldLenLocked(idx *fpIndex) int { return idx.holdMax }

// maxPatternLenLocked reports the longest exact or fingerprint match.
func (g *Guard) maxPatternLenLocked(idx *fpIndex) int {
	n := g.fpMaxLenLocked(idx)
	for _, e := range g.entries {
		for _, v := range e.variants {
			if l := v.buf.Len(); l > n {
				n = l
			}
		}
		for _, h := range e.heads {
			n = max(n, h.n)
		}
	}
	return n
}
