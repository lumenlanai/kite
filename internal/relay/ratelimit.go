package relay

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/num"
	"github.com/lumenlanai/kite/kit/ratelimit"
)

// per-actor 限流：relay = RCE 边界，enroll/onboard/blob 三个写端点
// 仅 account JWT 守门、无速率限制，已认证用户可批量铸 token / 灌 blob（4MB×N）打满内存。本文件
// 用 golang.org/x/time/rate 的 token bucket 做 per-key 限流中间件，超限返 429 + Retry-After。
//
// 维度（key）：
//   - enroll/onboard：挂两道——webAuth **前**按 client IP（防未认证前暴力枚举）、webAuth **后**按
//     actor（account sub，防已认证用户批量铸 token）。任一道超限即 429。
//   - blob：webAuth 后按 actor 限速 + 叠加滑动窗口字节配额（防 4MB×N 打满内存，与 maxBlobBytes
//     单张上限互补）。
//
// 参数 env 可调 + 合理默认（见 config.go，别误伤批量装机）；rate<=0 关闭该道限流（逃生）。

// writeTooMany 写 429 + Retry-After（秒，向上取整、至少 1）。
func writeTooMany(c *gin.Context, retry time.Duration) {
	c.Header("Retry-After", num.RetryAfterHeader(retry))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "请求过于频繁，请稍后再试"})
}

// rateLimitByActor 是按 webActor 限流的中间件（挂 webAuth 之后，actor 已写入上下文）。
// 限流器为 nil（perMin<=0）时直接放行。
func rateLimitByActor(k *ratelimit.Keyed) gin.HandlerFunc {
	return limitByActor(rateLimitOperation(k))
}

func rateLimitOperation(k *ratelimit.Keyed) ext.RateLimit {
	if k == nil {
		return nil
	}
	return k.Allow
}

func limitByActor(allow ext.RateLimit) gin.HandlerFunc {
	if allow == nil {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		if ok, retry := allow("actor:" + webActor(c)); !ok {
			writeTooMany(c, retry)
			return
		}
		c.Next()
	}
}

// rateLimitByIP 是按 client IP 限流的中间件（挂 webAuth 之前，兜未认证前暴力）。
// 限流器为 nil 时直接放行。
func rateLimitByIP(k *ratelimit.Keyed) gin.HandlerFunc {
	return rateLimitByIPWith(k, func(ip string) string { return "ip:" + ip }, writeTooMany)
}

func rateLimitByIPWith(k *ratelimit.Keyed, key func(string) string, reject func(*gin.Context, time.Duration)) gin.HandlerFunc {
	return limitByIP(rateLimitOperation(k), key, reject)
}

func limitByIP(allow ext.RateLimit, key func(string) string, reject func(*gin.Context, time.Duration)) gin.HandlerFunc {
	if allow == nil {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		if ok, retry := allow(key(c.ClientIP())); !ok {
			reject(c, retry)
			return
		}
		c.Next()
	}
}

// blobByteWindow 跟踪每 actor 在滑动窗口内累计暂存的 blob 字节数，超阈即拒
// （防 4MB×N 打满内存，与 maxBlobBytes 单张上限互补）。
// 窗口取限流周期（按每分钟节奏），到期清零。线程安全。
type blobByteWindow struct {
	mu       sync.Mutex
	used     map[string]*byteEntry
	maxBytes int64
	window   time.Duration
	now      func() time.Time
}

type byteEntry struct {
	bytes int64
	start time.Time
}

// newBlobByteWindow 构建字节配额窗口；maxBytes<=0 返回 nil（不限字节）。
func newBlobByteWindow(maxBytes int64, window time.Duration) *blobByteWindow {
	if maxBytes <= 0 {
		return nil
	}
	if window <= 0 {
		window = time.Minute
	}
	return &blobByteWindow{
		used:     make(map[string]*byteEntry),
		maxBytes: maxBytes,
		window:   window,
		now:      time.Now,
	}
}

// add 尝试为 actor 计入 n 字节；返回 (允许?, 距窗口重置时间)。超阈不计入、返回 false。
func (w *blobByteWindow) add(actor string, n int64) (bool, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	e, ok := w.used[actor]
	if !ok || now.Sub(e.start) >= w.window {
		e = &byteEntry{start: now}
		w.used[actor] = e
	}
	if e.bytes+n > w.maxBytes {
		return false, w.window - now.Sub(e.start)
	}
	e.bytes += n
	return true, 0
}
