package secretguard

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"sort"
	"sync"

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
}

// Guard 保存本机全部有效的已交付值及其指纹，并提供改写入口。并发安全。
type Guard struct {
	pool     *secretmem.Pool
	key      *secretmem.Buf
	persistL bool
	exactMax int

	mu      sync.RWMutex
	entries map[string]*Entry // requestID → entry
	index   *fpIndex          // 无精确变形的条目的指纹索引；变更时重建
	taints  map[string][]taint
}

// Entry 是一条已交付值的守卫记录。
//
// 指纹按申请会话（SessionID）计算；covers 记下值有效期间这台电脑上活着的其它会话——值作废之后，它们的
// 输出、终屏快照与归档同样要按这条指纹遮（它们可能在值有效时看到过它，留存里还在）。申请会话被移除之后，
// 只要还有覆盖的会话没被移除，条目就留着（ownerGone）；覆盖的会话都移除了才删。
type Entry struct {
	SessionID string
	RequestID string

	value     *secretmem.Buf // 值本身（持有期间）
	variants  []heldVariant  // 精确变形（持有期间且值不超过 MaxExactValueLen）
	heads     []longHead     // 长值的开头与分段检查点（持有期间且值超过 MaxExactValueLen）
	fps       []Fingerprint
	persist   bool            // 指纹可以落盘
	covers    map[string]bool // 指纹另外覆盖的会话（不含 SessionID）
	ownerGone bool            // 申请会话已被移除，只为 covers 留着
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
	return &Guard{pool: o.Pool, key: k, persistL: o.PersistLowEntropy, exactMax: exactMax, entries: map[string]*Entry{}, index: &fpIndex{}, taints: map[string][]taint{}}, nil
}

// Active 报告当前是否有任何需要过滤的条目。没有时所有扫描走快速路径。
func (g *Guard) Active() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.activeLocked()
}

func (g *Guard) activeLocked() bool { return len(g.entries) > 0 || len(g.taints) > 0 }

// Add 登记一个已交付的值：生成变形放进锁页池，并生成指纹。池不够时整条拒收，不留半截。
// 守卫自己在池里存一份值的拷贝；调用方的 value 仍归调用方（用完自己清零）。
func (g *Guard) Add(sessionID, requestID string, value []byte) (*Entry, error) {
	if g == nil {
		return nil, ErrNoKey
	}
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
	value := vbuf.Bytes()
	e := &Entry{SessionID: sessionID, RequestID: requestID, covers: map[string]bool{}}
	rollback := func() { e.release() }
	vars := Variants(value)
	defer func() {
		for i := range vars {
			clear(vars[i].Data)
		}
	}()
	key := g.key.Bytes()
	for _, v := range vars {
		e.fps = append(e.fps, MakeFingerprint(key, sessionID, v))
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
	g.mu.Lock()
	if old := g.entries[requestID]; old != nil {
		old.release()
	}
	g.entries[requestID] = e
	g.rebuildLocked()
	g.mu.Unlock()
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
// covers 是落盘时记下的覆盖会话。
func (g *Guard) Load(sessionID, requestID string, fps []Fingerprint, covers []string) {
	if g == nil || len(fps) == 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entries[requestID] != nil {
		return
	}
	e := &Entry{SessionID: sessionID, RequestID: requestID, fps: append([]Fingerprint(nil), fps...), persist: true, covers: map[string]bool{}}
	for _, c := range covers {
		if c != "" && c != sessionID {
			e.covers[c] = true
		}
	}
	g.entries[requestID] = e
	g.rebuildLocked()
}

// Cover 把会话加进所有条目的覆盖范围：值有效期间活着（正在跑、刚起来）的会话，值作废后它们的
// 留存照样按指纹遮。**只留指纹的条目也要加**（E6）：值作废或 daemon 重启之后，新起的会话/续接的
// 旧会话仍可能读到那段留存，不加就按指纹认不出来。daemon 在交付落进守卫之后对当时活着的全部会话、
// 在每个会话起来时对它各调一次。返回覆盖范围有没有变：变了，调用方要把它落盘（覆盖范围随指纹一起
// 落盘，daemon 重启之后照样生效）。
func (g *Guard) Cover(sessionIDs ...string) bool {
	if g == nil || len(sessionIDs) == 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	changed := false
	for _, e := range g.entries {
		for _, sid := range sessionIDs {
			if sid != "" && sid != e.SessionID && !e.covers[sid] {
				e.covers[sid] = true
				changed = true
			}
		}
	}
	if changed {
		g.rebuildLocked()
	}
	return changed
}

// DropValue 让一个条目放弃值和精确变形（值作废 / 撤销），只留指纹。
func (g *Guard) DropValue(requestID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.entries[requestID]; e != nil {
		e.releaseValue()
		g.rebuildLocked()
	}
}

// RemoveSession 会话被移除：它名下的条目清掉值；它不再需要被任何条目覆盖。申请会话已移除、
// 覆盖的会话也都移除了的条目整条删掉。
func (g *Guard) RemoveSession(sessionID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, e := range g.entries {
		if e.SessionID == sessionID {
			e.release()
			e.ownerGone = true
		}
		delete(e.covers, sessionID)
		if e.ownerGone && len(e.covers) == 0 {
			delete(g.entries, id)
		}
	}
	delete(g.taints, sessionID)
	g.rebuildLocked()
}

// Expire 删除一个会话名下的全部条目，不管还覆盖着谁（指纹满 30 天整组删除）。
func (g *Guard) Expire(sessionID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, e := range g.entries {
		if e.SessionID == sessionID {
			e.release()
			delete(g.entries, id)
		}
	}
	delete(g.taints, sessionID)
	g.rebuildLocked()
}

// Remove 删除一个条目。
func (g *Guard) Remove(requestID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.entries[requestID]; e != nil {
		e.release()
		delete(g.entries, requestID)
		g.rebuildLocked()
	}
}

// Value 把条目当前的值拷给调用方（调用方负责清零）。值已作废时 ok=false。
func (g *Guard) Value(requestID string) (value []byte, ok bool) {
	if g == nil {
		return nil, false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	e := g.entries[requestID]
	if e == nil || e.value == nil {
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
	return e != nil && e.value != nil
}

// Close 清零并释放全部条目和 K_guard。
func (g *Guard) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, e := range g.entries {
		e.release()
		delete(g.entries, id)
	}
	clear(g.taints)
	g.key.Free()
	g.index = &fpIndex{}
}

// AddTaint 登记一条续接遮罩记录（见 taint）：scope 会话的留存里，prefix 后面紧跟着 Mask。prefix 里的 CR/LF 不算。
func (g *Guard) AddTaint(scope string, prefix []byte) {
	if g == nil || scope == AllSessions {
		return
	}
	flat, _ := stripCRLF(prefix)
	defer clear(flat)
	if len(flat) == 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.key == nil {
		return
	}
	t := taint{n: len(flat), confirm: confirmIn(g.key.Bytes(), taintDomain, scope, "", flat)}
	list := g.taints[scope]
	for _, x := range list {
		if x == t {
			return
		}
	}
	if len(list) >= maxTaintsPerSession {
		list = list[1:]
	}
	g.taints[scope] = append(list, t)
}

// ExportEntry 是 Export 的一条记录：属于哪个会话、哪条请求、哪些指纹、另外覆盖哪些会话。
type ExportEntry struct {
	SessionID   string
	RequestID   string
	Fingerprint []FileFingerprint
	Covers      []string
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
	var out []ExportEntry
	for _, e := range g.entries {
		if !e.persist {
			continue
		}
		fe := ExportEntry{SessionID: e.SessionID, RequestID: e.RequestID}
		for _, f := range e.fps {
			fe.Fingerprint = append(fe.Fingerprint, f.toFile())
		}
		for c := range e.covers {
			fe.Covers = append(fe.Covers, c)
		}
		sort.Strings(fe.Covers)
		out = append(out, fe)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

// LoadFile 把落盘记录恢复成条目。
func (g *Guard) LoadFile(sessionID, requestID string, fps []FileFingerprint, covers []string) {
	var parsed []Fingerprint
	for _, f := range fps {
		if fp, ok := f.toFingerprint(); ok {
			parsed = append(parsed, fp)
		}
	}
	g.Load(sessionID, requestID, parsed, covers)
}

// Fingerprints 返回条目的指纹（测试和落盘用）。
func (g *Guard) Fingerprints(requestID string) []Fingerprint {
	g.mu.RLock()
	defer g.mu.RUnlock()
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

func (e *Entry) release() { e.releaseValue() }

// ---- 指纹索引 ----

// fpIndex 把「没有精确变形」的条目的指纹按（会话 → 长度 → 预筛值）组织起来。
type fpIndex struct {
	sessions []*fpSession
	maxLen   int
	holdMax  int
}

type fpSession struct {
	id     string
	covers map[string]bool // 这个会话名下条目另外覆盖的会话（并集）
	base   uint64
	lens   []int
	pow    map[int]uint64 // B^L
	byLen  map[int]map[uint64][]Fingerprint
	maxLen int
	// holdMax：只靠指纹、认不出「写到一半」的条目（值已作废）里最长的变形长度。流式过滤要为它们一直扣住
	// holdMax−1 个字节的尾巴；持有中的长值有开头与检查点，不用这样扣。
	holdMax int
}

func (g *Guard) rebuildLocked() {
	idx := &fpIndex{}
	bySession := map[string]*fpSession{}
	key := g.key.Bytes()
	for _, e := range g.entries {
		if len(e.variants) > 0 {
			continue // 持有精确变形的条目走精确匹配
		}
		s := bySession[e.SessionID]
		if s == nil {
			s = &fpSession{id: e.SessionID, covers: map[string]bool{}, base: prefilterBase(key, e.SessionID), pow: map[int]uint64{}, byLen: map[int]map[uint64][]Fingerprint{}}
			bySession[e.SessionID] = s
			idx.sessions = append(idx.sessions, s)
		}
		for c := range e.covers {
			s.covers[c] = true
		}
		for _, f := range e.fps {
			m := s.byLen[f.Len]
			if m == nil {
				m = map[uint64][]Fingerprint{}
				s.byLen[f.Len] = m
				s.lens = append(s.lens, f.Len)
				p := uint64(1)
				for i := 0; i < f.Len; i++ {
					p = mulmod61(p, s.base)
				}
				s.pow[f.Len] = p
			}
			m[f.Pre] = append(m[f.Pre], f)
			if f.Len > s.maxLen {
				s.maxLen = f.Len
			}
			if e.value == nil && f.Len > s.holdMax {
				s.holdMax = f.Len
			}
		}
		if s.maxLen > idx.maxLen {
			idx.maxLen = s.maxLen
		}
		if s.holdMax > idx.holdMax {
			idx.holdMax = s.holdMax
		}
	}
	for _, s := range idx.sessions {
		sort.Ints(s.lens)
	}
	g.index = idx
}

// ---- 匹配 ----

type interval struct{ s, e int }

// AllSessions 是 scope 的「不限会话」取值：指纹按本机全部会话匹配。
const AllSessions = ""

// findLocked 找出 b 里所有命中区间（未合并）。调用方持读锁。
//
// scope 只收窄**指纹**匹配的范围（scope 非空时只用这个会话自己的指纹，以及覆盖了它的条目的指纹）：精确
// 变形一律按本机全部有效值匹配。指纹预筛值按会话各自派生，每多一个会话就多一遍滚动哈希；指纹最多保留
// 30 天，一台用过这项能力的电脑会攒下不少会话。终端输出、终屏快照这类大块内容都只属于一个会话：它自己
// 申请过的值，加上它活着期间本机交付过的值（见 Entry.covers），就是它的留存里可能出现的全部。
func (g *Guard) findLocked(b []byte, scope string) []interval {
	var hits []interval
	for _, e := range g.entries {
		for _, v := range e.variants {
			pat := v.buf.Bytes()
			if len(pat) == 0 {
				continue
			}
			from := 0
			for from <= len(b)-len(pat) {
				i := bytes.Index(b[from:], pat)
				if i < 0 {
					break
				}
				hits = append(hits, interval{from + i, from + i + len(pat)})
				from += i + 1
			}
		}
	}
	key := g.key.Bytes()
	for _, s := range g.index.sessions {
		if !s.inScope(scope) {
			continue
		}
		for _, L := range s.lens {
			if len(b) < L {
				continue
			}
			table := s.byLen[L]
			pow := s.pow[L]
			var h uint64
			for i := 0; i < len(b); i++ {
				h = mulmod61(h, s.base) + uint64(b[i]) + 1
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
				cands, ok := table[h]
				if !ok {
					continue
				}
				win := b[i-L+1 : i+1]
				for _, c := range cands {
					want := confirmValue(key, s.id, c.Kind, win)
					if hmac.Equal(want[:], c.Confirm[:]) {
						hits = append(hits, interval{i - L + 1, i + 1})
						break
					}
				}
			}
		}
	}
	return hits
}

// inScope 报告 scope 的内容要不要按这组指纹匹配。
func (s *fpSession) inScope(scope string) bool {
	return scope == AllSessions || s.id == scope || s.covers[scope]
}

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

// BytesIn 同 Bytes，指纹只用 scope 这个会话的（见 findLocked）。
func (g *Guard) BytesIn(scope string, b []byte) ([]byte, int) {
	if g == nil || len(b) == 0 {
		return b, 0
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.activeLocked() {
		return b, 0
	}
	iv := mergeIntervals(g.findLocked(b, scope))
	if len(iv) == 0 {
		return b, 0
	}
	return applyMask(b, iv), len(iv)
}

// String 同 Bytes，作用于字符串。
func (g *Guard) String(s string) (string, int) {
	if g == nil || s == "" || !g.Active() {
		return s, 0
	}
	out, n := g.Text([]byte(s))
	if n == 0 {
		return s, 0
	}
	return string(out), n
}

// Text 在 Bytes 之外再处理「换行 base64」：先去掉 \r\n 再匹配，命中区间映射回原文（含中间的换行）。
// 用于渲染后的文本、终屏快照、归档等批量扫描。指纹按全部会话匹配。
func (g *Guard) Text(b []byte) ([]byte, int) { return g.TextIn(AllSessions, b) }

// TextIn 同 Text，指纹只用 scope 这个会话的。
func (g *Guard) TextIn(scope string, b []byte) ([]byte, int) {
	if g == nil || len(b) == 0 {
		return b, 0
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.activeLocked() {
		return b, 0
	}
	iv := mergeIntervals(g.findTextLocked(b, scope))
	if len(iv) == 0 {
		return b, 0
	}
	return applyMask(b, iv), len(iv)
}

// findTextLocked 同 findLocked，另按去掉 \r\n 之后的文本再找一遍，命中区间映射回原文（未合并）；scope 会话
// 有续接遮罩记录时，「已放行的前半截 + Mask」也算命中（见 taint）。
func (g *Guard) findTextLocked(b []byte, scope string) []interval {
	hits := g.findLocked(b, scope)
	stripped, origin := b, []int(nil)
	if bytes.ContainsAny(b, "\r\n") {
		stripped, origin = stripCRLF(b)
		for _, h := range g.findLocked(stripped, scope) {
			hits = append(hits, interval{origin[h.s], origin[h.e-1] + 1})
		}
	}
	if len(g.taints) > 0 && bytes.Contains(stripped, []byte(Mask)) {
		at := func(i int) int {
			if origin == nil {
				return i
			}
			return origin[i]
		}
		for _, h := range g.findTaintsLocked(stripped, scope) {
			hits = append(hits, interval{at(h.s), at(h.e-1) + 1})
		}
	}
	return hits
}

// taintScanBudget 是一次扫描最多做的续接遮罩核对（HMAC）次数。超出之后剩下的每处 Mask 不再逐条核对，直接把它
// 前面「最长那条前半截」的字节一并遮掉（宁可多遮）：留存里有大量遮罩文字、会话里又登记了很多条时，一次快照
// 不至于做到秒级、长时间压着读锁（安全复审第 4 轮 N2）。
const taintScanBudget = 4096

// findTaintsLocked 在（去掉 CR/LF 的）b 里找「续接遮罩记录的前半截 + Mask」。调用方持读锁。
// 同一会话的记录按前半截长度分组：每处 Mask 对每种长度只算一次 HMAC，再查集合。
func (g *Guard) findTaintsLocked(b []byte, scope string) []interval {
	key := g.key.Bytes()
	mac := hmac.New(sha256.New, key)
	var sum [sha256.Size]byte
	budget := taintScanBudget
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
		for from := 0; ; {
			i := bytes.Index(b[from:], []byte(Mask))
			if i < 0 {
				return
			}
			m := from + i
			from = m + len(Mask)
			if budget < len(byLen) {
				hits = append(hits, interval{max(0, m-maxN), m + len(Mask)})
				continue
			}
			budget -= len(byLen)
			for n, set := range byLen {
				if n > m {
					continue
				}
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

// stripCRLF 去掉 \r\n，返回去掉后的文本与「去掉后的下标 → 原文下标」。
func stripCRLF(b []byte) (stripped []byte, origin []int) {
	stripped = make([]byte, 0, len(b))
	origin = make([]int, 0, len(b))
	for i, c := range b {
		if c == '\r' || c == '\n' {
			continue
		}
		stripped = append(stripped, c)
		origin = append(origin, i)
	}
	return stripped, origin
}

// minWrappedHold：换行之后的尾巴至少有这么多个字符对得上某个变形的开头，才因「可能是换行 base64 写到一半」扣住。
// 只对上一两个字符就扣，会让恰好以那个字符结尾的普通输出行平白多等一个空闲窗口。
const minWrappedHold = 4

// wrappedSpanMax 是「对上 k 个字符的折行前缀」最多能占的原文字节数：一行一个字符、行尾 CRLF 是 3 个字节，
// 再留一点余量。超过它就不再当成写到一半扣着——否则一段前缀后面跟着源源不断的空行，扣住的尾巴会无限增长。
func wrappedSpanMax(k int) int { return 3*k + 16 }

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
	stripped, origin := stripCRLF(b)
	if len(stripped) == 0 {
		return start, over
	}
	k := g.partialLenLocked(stripped)
	if k < minWrappedHold {
		return start, over
	}
	i := origin[len(stripped)-k]
	if len(b)-i > wrappedSpanMax(k) {
		return start, interval{i, origin[len(stripped)-1] + 1}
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

// fpMaxLenLocked 返回 scope 要匹配的指纹里最长的变形长度（0 = 没有只靠指纹匹配的条目）。调用方持读锁。
func (g *Guard) fpMaxLenLocked(scope string) int {
	if scope == AllSessions {
		return g.index.maxLen
	}
	n := 0
	for _, s := range g.index.sessions {
		if s.inScope(scope) && s.maxLen > n {
			n = s.maxLen
		}
	}
	return n
}

// fpHoldLenLocked 返回 scope 要匹配、但认不出「写到一半」的指纹里最长的变形长度（见 fpSession.holdMax）。
// 调用方持读锁。
func (g *Guard) fpHoldLenLocked(scope string) int {
	if scope == AllSessions {
		return g.index.holdMax
	}
	n := 0
	for _, s := range g.index.sessions {
		if s.inScope(scope) && s.holdMax > n {
			n = s.holdMax
		}
	}
	return n
}

// maxPatternLenLocked 返回 scope 下最长的匹配对象长度（精确变形、长值或指纹）。调用方持读锁。
func (g *Guard) maxPatternLenLocked(scope string) int {
	n := g.fpMaxLenLocked(scope)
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
