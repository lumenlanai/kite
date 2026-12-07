// Package secretmem 在预锁内存中保管 daemon 已交付的密钥及其派生值。
//
// 为什么用池：mlock 以页为单位，每个对象单独锁页的话，一个值加十几个变形就要 60 KB 以上，
// RLIMIT_MEMLOCK 只有 64 KB 的系统交付一条就耗尽。池在启动时一次性申请并锁定，对象从池里切片，
// 释放时先清零再归还。池不可用（锁页失败 / 限额不够 / 平台不支持）时，这项能力整体关闭（失败即关闭）。
package secretmem

import (
	"errors"
	"fmt"
	"sync"
)

// 池的规格：daemon 256 KB，`secret run` 客户端 16 KB。
const (
	DaemonPoolSize = 256 * 1024
	ClientPoolSize = 16 * 1024

	// granule 是分配粒度；粒度大小只影响碎片，不影响安全性。
	granule = 64
)

// 错误。对外可读原因由调用方映射，这里只给稳定的类别。
var (
	// ErrUnsupported：当前平台没有可用的锁页内存（例如 Windows）。
	ErrUnsupported = errors.New("secretmem: 当前平台不支持锁页内存")
	// ErrMemlockLimit：RLIMIT_MEMLOCK 不够，或 mlock 被拒。
	ErrMemlockLimit = errors.New("secretmem: 可锁定的内存不够")
	// ErrExhausted：池里没有足够的连续空间。
	ErrExhausted = errors.New("secretmem: 池已用满")
)

// Pool 是一块预锁的内存。所有方法并发安全。
type Pool struct {
	mu     sync.Mutex
	mem    []byte
	used   []bool // 每个 granule 是否占用
	locked bool
	unmap  func([]byte) error
	closed bool
	live   int // 当前存活的 Buf 数，仅测试和遥测用
}

// New 申请并锁定一块 size 字节的池。失败时返回的错误可用 errors.Is 判 ErrUnsupported / ErrMemlockLimit。
func New(size int) (*Pool, error) {
	if size <= 0 || size%granule != 0 {
		return nil, fmt.Errorf("secretmem: 池大小必须是 %d 的正整数倍", granule)
	}
	mem, unmap, err := lockedAlloc(size)
	if err != nil {
		return nil, err
	}
	return newPool(mem, unmap, true), nil
}

// NewBuffer creates an independently owned locked buffer. Free releases both
// the buffer and its mapping. Use a shared pool for related allocations.
func NewBuffer(size int) (*Buf, error) {
	if size < 0 {
		return nil, errors.New("secretmem: negative buffer size")
	}
	p, err := New(RoundUp(size))
	if err != nil {
		return nil, err
	}
	b, err := p.Alloc(size)
	if err != nil {
		_ = p.Close()
		return nil, err
	}
	b.ownsPool = true
	return b, nil
}

// NewUnlocked 建一个不锁页的池。调用者：测试、secret_setup 的守卫指纹池、
// Windows runtimeKeys 的独立值池。它不提供锁页保护，不能替代 request_secret 的锁页值池。
func NewUnlocked(size int) *Pool {
	return newPool(make([]byte, size), nil, false)
}

func newPool(mem []byte, unmap func([]byte) error, locked bool) *Pool {
	return &Pool{mem: mem, used: make([]bool, len(mem)/granule), locked: locked, unmap: unmap}
}

// Locked 报告这块池是否真的锁了页。
func (p *Pool) Locked() bool { return p != nil && p.locked }

// Size 是池的总字节数。
func (p *Pool) Size() int {
	if p == nil {
		return 0
	}
	return len(p.mem)
}

// Live 是当前存活的分配数。
func (p *Pool) Live() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live
}

// Free 返回池里仍可分配的字节数（按 granule 粒度）。
func (p *Pool) Free() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, u := range p.used {
		if !u {
			n += granule
		}
	}
	return n
}

// Backing 返回整块池的底层字节，只给测试检查「释放后是否残留明文」。
func (p *Pool) Backing() []byte { return p.mem }

// RoundUp 返回分配 n 字节实际占用的池空间：按 granule 向上取整，0 字节也占一个 granule。
// 给「这块池装不装得下最坏输入」的核算用。
func RoundUp(n int) int {
	g := (n + granule - 1) / granule
	if g == 0 {
		g = 1
	}
	return g * granule
}

// Alloc 从池里切出 n 字节（已清零）。池用满返回 ErrExhausted，不会退回堆分配。
func (p *Pool) Alloc(n int) (*Buf, error) {
	if p == nil {
		return nil, ErrUnsupported
	}
	if n < 0 {
		return nil, errors.New("secretmem: 长度不能为负")
	}
	need := (n + granule - 1) / granule
	if need == 0 {
		need = 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrExhausted
	}
	start := -1
	run := 0
	for i, u := range p.used {
		if u {
			run = 0
			continue
		}
		if run == 0 {
			start = i
		}
		run++
		if run == need {
			for j := start; j < start+need; j++ {
				p.used[j] = true
			}
			p.live++
			b := p.mem[start*granule : start*granule+n : start*granule+n]
			clear(b)
			return &Buf{pool: p, b: b, start: start, granules: need}, nil
		}
	}
	return nil, ErrExhausted
}

// Copy 在池里分配并拷入 src。
func (p *Pool) Copy(src []byte) (*Buf, error) {
	b, err := p.Alloc(len(src))
	if err != nil {
		return nil, err
	}
	copy(b.b, src)
	return b, nil
}

// Close 清零并释放整块池。之后所有 Buf 失效（其字节已清零）。
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	clear(p.mem)
	if p.unmap != nil {
		err := p.unmap(p.mem)
		p.mem = nil
		return err
	}
	return nil
}

// Buf 是池里的一段字节。String / MarshalJSON / GoString 都只输出 [redacted]，
// 免得它被格式化进日志或序列化进帧。
type Buf struct {
	pool     *Pool
	b        []byte
	start    int
	granules int
	freed    bool
	ownsPool bool
}

// Bytes 返回底层字节（释放后为 nil）。调用方不得把它拷出池外再长期持有。
func (b *Buf) Bytes() []byte {
	if b == nil {
		return nil
	}
	return b.b
}

// Len 返回长度。
func (b *Buf) Len() int {
	if b == nil {
		return 0
	}
	return len(b.b)
}

// Free 先清零再归还给池。幂等。
func (b *Buf) Free() {
	if b == nil {
		return
	}
	p := b.pool
	p.mu.Lock()
	if b.freed {
		p.mu.Unlock()
		return
	}
	b.freed = true
	if !p.closed {
		clear(p.mem[b.start*granule : (b.start+b.granules)*granule])
		for j := b.start; j < b.start+b.granules; j++ {
			p.used[j] = false
		}
		p.live--
	}
	b.b = nil
	p.mu.Unlock()
	if b.ownsPool {
		_ = p.Close()
	}
}

const redacted = "[redacted]"

// String 实现 fmt.Stringer。
func (b *Buf) String() string { return redacted }

// GoString 实现 fmt.GoStringer（%#v）。
func (b *Buf) GoString() string { return redacted }

// MarshalJSON 只输出 [redacted]。
func (b *Buf) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText 同上，防止被当作 map 键或 text 编码。
func (b *Buf) MarshalText() ([]byte, error) { return []byte(redacted), nil }
