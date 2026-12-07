// Package secretout 是密钥交付的流式过滤 ③在会话输出上的实现：会话输出进留存（ring、plain、
// 屏幕模型）与上行之前，只能经这里的 Filter / Pump。
//
// 编译器守着这一条：Output 的字段不导出，别的包构造不出非零的 Output，也不能从别的结构体类型转换过来——
// 写留存的函数只收 Output，就只能先过滤。
package secretout

import (
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
)

// Output 是过滤器放行的字节。
type Output struct{ b []byte }

// Bytes 返回放行的字节。
func (o Output) Bytes() []byte { return o.b }

// Len 返回字节数。
func (o Output) Len() int { return len(o.b) }

// Join 把 more 接在后面（两段都已过滤）。
func (o Output) Join(more Output) Output {
	if len(more.b) == 0 {
		return o
	}
	if len(o.b) == 0 {
		return more
	}
	return Output{b: append(o.b, more.b...)}
}

// Env 是过滤器的外部依赖：进程级守卫与命中上报。Guard 为 nil（或返回 nil）时原样放行（能力关着）。
type Env struct {
	Guard func() *secretguard.Guard
	Hit   func(sessionID, exit string)
}

// Filter 是一路会话输出的过滤器。调用方串行调用。守卫在第一次有数据时才取：会话可能先于守卫装上
// （daemon 启动时续接的会话）。
type Filter struct {
	env       Env
	sessionID string
	idle      time.Duration
	stream    *secretguard.Stream
}

// NewFilter 建一路过滤器：指纹按 sessionID 的范围匹配，扣住的尾巴空闲 idle 之后放行。
func NewFilter(env Env, sessionID string, idle time.Duration) *Filter {
	return &Filter{env: env, sessionID: sessionID, idle: idle}
}

func (f *Filter) ensure() *secretguard.Stream {
	if f.stream == nil && f.env.Guard != nil {
		if g := f.env.Guard(); g != nil {
			f.stream = secretguard.NewSessionStream(g, f.sessionID).WithIdle(f.idle)
		}
	}
	return f.stream
}

// Filter 喂入新字节，返回现在可以放行的部分；遮住过东西时按 exit 上报命中。
func (f *Filter) Filter(p []byte, exit string) Output {
	st := f.ensure()
	if st == nil {
		return Output{b: p}
	}
	return f.note(st.Write(p), exit)
}

// Idle 放行空闲到点的尾巴（没有就返回零值）。
func (f *Filter) Idle(now time.Time, exit string) Output {
	if f.stream == nil {
		return Output{}
	}
	return f.note(f.stream.Idle(now), exit)
}

// Flush 无条件放行扣住的尾巴（一轮结束）。
func (f *Filter) Flush(exit string) Output {
	if f.stream == nil {
		return Output{}
	}
	return f.note(f.stream.Flush(), exit)
}

// Close 放行扣住的尾巴并丢掉续接用的原文（流结束）。
func (f *Filter) Close(exit string) Output {
	if f.stream == nil {
		return Output{}
	}
	return f.note(f.stream.Close(), exit)
}

// Held 返回扣住的字节数（还没装上守卫时为 0）。
func (f *Filter) Held() int { return f.stream.Held() }

// IdleWindow 返回扣尾的放行等待。
func (f *Filter) IdleWindow() time.Duration { return f.idle }

// SetIdle 改扣尾的放行等待（之后扣住的尾巴按新的等待放行）。
func (f *Filter) SetIdle(d time.Duration) {
	f.idle = d
	if f.stream != nil {
		f.stream.WithIdle(d)
	}
}

func (f *Filter) note(out []byte, exit string) Output {
	if f.stream.TakeHits() > 0 && f.env.Hit != nil {
		f.env.Hit(f.sessionID, exit)
	}
	return Output{b: out}
}

// Pump 是「来一块喂一块」的承载用的过滤器：过滤与投递在同一把锁下，投递顺序与喂入顺序一致；
// 扣住的尾巴由定时器到点放行。deliver 只会收到非空的字节。daemon 自己写的固定文字也走 Write：
// 它们排在会话输出的同一条流里，过滤器顺带保证了先后顺序。
type Pump struct {
	exit    string
	deliver func(Output)

	mu     sync.Mutex
	f      *Filter
	timer  *time.Timer
	closed bool
	// noIdle：扣住的尾巴不按空闲放行，只在下一块到来、Flush、Close 时一起判断（见 NewHoldPump）。
	noIdle bool
}

// NewPump 建一个 Pump。
func NewPump(env Env, sessionID, exit string, idle time.Duration, deliver func(Output)) *Pump {
	return &Pump{exit: exit, deliver: deliver, f: NewFilter(env, sessionID, idle)}
}

// NewHoldPump 建一个不按空闲放行的 Pump：扣住的尾巴等下一块来了一起判断，或由调用方 Flush / Close 放行。
// 给放行之后会被对端长期留存的出口用（模型正文流 turn.delta 在 relay 落成会话历史）：停顿之后先放行的前半截
// 收不回来，等到后半截就能整段认出、整段遮掉。代价是最后不到一个值长的字节晚一点显示。
func NewHoldPump(env Env, sessionID, exit string, deliver func(Output)) *Pump {
	return &Pump{exit: exit, deliver: deliver, f: NewFilter(env, sessionID, 0), noIdle: true}
}

// Write 过滤一块输出并投递可以放行的部分。
func (p *Pump) Write(b []byte) {
	if len(b) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.emitLocked(p.f.Filter(b, p.exit))
	p.armLocked()
}

// Flush 放行扣住的尾巴（一轮结束、要发别的帧之前）。
func (p *Pump) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopTimerLocked()
	p.emitLocked(p.f.Flush(p.exit))
}

// Close 放行扣住的尾巴、丢掉续接原文，之后的写入一律丢弃（会话结束）。
func (p *Pump) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.stopTimerLocked()
	p.emitLocked(p.f.Close(p.exit))
	p.closed = true
}

// Held 返回扣住的字节数。
func (p *Pump) Held() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.f.Held()
}

// SetIdle 改扣尾的放行等待（例如 DeepSeek 一轮模型输出期间等长一些，轮外的键入回显跟手）。
func (p *Pump) SetIdle(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.f.SetIdle(d)
}

func (p *Pump) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.emitLocked(p.f.Idle(time.Now(), p.exit))
	p.armLocked() // 期间又来了新字节、还没到点的，重新计时
}

func (p *Pump) armLocked() {
	if p.noIdle || p.f.Held() == 0 {
		return
	}
	wait := p.f.IdleWindow() + 5*time.Millisecond
	if p.timer == nil {
		p.timer = time.AfterFunc(wait, p.release)
		return
	}
	p.timer.Reset(wait)
}

func (p *Pump) stopTimerLocked() {
	if p.timer != nil {
		p.timer.Stop()
	}
}

func (p *Pump) emitLocked(out Output) {
	if out.Len() > 0 {
		p.deliver(out)
	}
}
