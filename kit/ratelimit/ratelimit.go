package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Keyed 是一组按 key（actor / IP）分桶的 token bucket，惰性建桶 + 周期回收闲置桶
// （避免无界 key 攒满内存）。线程安全。
type Keyed struct {
	mu      sync.Mutex
	buckets map[string]*limiterEntry
	Limit   rate.Limit // 每秒允许速率
	burst   int        // 突发桶容量
	Now     func() time.Time
	IdleTTL time.Duration
}

type limiterEntry struct {
	suppressed uint64
	lim        *rate.Limiter
	seen       time.Time // 末次访问，用于回收闲置桶
}

// NewKeyed 据「每分钟次数」+ 突发容量构建限流器。perMin<=0 返回 nil（表示不限流）。
func NewKeyed(perMin, burst int) *Keyed {
	if perMin <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = 1
	}
	return &Keyed{
		buckets: make(map[string]*limiterEntry),
		Limit:   rate.Limit(float64(perMin) / 60.0), // 次/分 → 次/秒
		burst:   burst,
		Now:     time.Now,
		IdleTTL: 10 * time.Minute,
	}
}

// Allow 判断 key 是否还有令牌；返回 (放行?, 建议重试间隔)。
func (k *Keyed) Allow(key string) (bool, time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.Now()
	e, ok := k.buckets[key]
	if !ok {
		e = &limiterEntry{lim: rate.NewLimiter(k.Limit, k.burst)}
		k.buckets[key] = e
	}
	e.seen = now
	k.sweepLocked()

	if e.lim.AllowN(now, 1) {
		return true, 0
	}
	// 估算下一枚令牌的等待：reservation 不消费、立即取消，仅用于算 Retry-After。
	r := e.lim.ReserveN(now, 1)
	delay := r.DelayFrom(now)
	r.CancelAt(now)
	if delay <= 0 {
		delay = time.Second
	}
	return false, delay
}

// sweepLocked 回收空闲桶（调用方持锁）。
func (k *Keyed) sweepLocked() {
	if len(k.buckets) < 1024 {
		return // 小规模不必每次扫
	}
	cutoff := k.Now().Add(-k.IdleTTL)
	for key, e := range k.buckets {
		if e.seen.Before(cutoff) {
			delete(k.buckets, key)
		}
	}
}

// Sampled audit uses the same bounded-lifetime buckets as request throttling.
func (k *Keyed) AllowSample(key string) (bool, uint64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	e := k.buckets[key]
	if e == nil {
		e = &limiterEntry{lim: rate.NewLimiter(k.Limit, k.burst)}
		k.buckets[key] = e
	}
	e.seen = k.Now()
	k.sweepLocked()
	if !e.lim.AllowN(e.seen, 1) {
		e.suppressed++
		return false, 0
	}
	count := e.suppressed
	e.suppressed = 0
	return true, count
}
