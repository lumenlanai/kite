package relay

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// session_start_rate.go —— 账号级起会话频率限制（防滥用）。
//
// 并发上限可以配成「不限」（KITE_RELAY_MAX_CONCURRENT=-1），那时唯一挡在「一个账号被脚本循环起会话」前面的
// 就是这一道：每个账号每分钟最多起 N 个会话（KITE_RELAY_SESSION_START_PER_MINUTE，默认 30）。
// 有限档位同样适用——并发上限限的是「同时多少个」，这里限的是「多快地起」，两件事。
//
//   - 滑动一分钟窗口，按账号计；被拒的尝试不占名额（不然越刷等得越久）。
//   - 纯内存、按 relay 实例计：多实例部署时每个实例各自一份，是防滥用的粗闸，不是计费口径。
//   - 只数「用户或智能体主动起的会话 / 行动」：网页起会话（含开 shell）、MCP start_session、陪同主对话、
//     交接继任者、调试页、控制台委派（POST /v1/delegations，429）、启动已建好的行动（429）。
//   - 不数：行动调度出来的执行体（已被项目并行上限与机器上限约束）、已有托管行动里的领队与执行体
//     （一次性非交互调用，不起会话）、行动安排预览与重新指定领队。

const (
	sessionStartPerMinuteDefault = 30
	sessionStartWindow           = time.Minute
	// errSessionStartRateLimited 是被频率限制时的稳定码：网页按码出话，MCP 原样回给智能体。
	errSessionStartRateLimited = "session_start_rate_limited"
)

// sessionStartPerMinute 读配置：正数原样，非正数（含未配）退回默认。
func sessionStartPerMinute(cfg *Config) int {
	if cfg == nil || cfg.SessionStartPerMinute <= 0 {
		return sessionStartPerMinuteDefault
	}
	return cfg.SessionStartPerMinute
}

type sessionStartLimiter struct {
	mu    sync.Mutex
	limit int
	now   func() time.Time
	seen  map[string][]time.Time
}

func newSessionStartLimiter(limit int, now func() time.Time) *sessionStartLimiter {
	if now == nil {
		now = time.Now
	}
	return &sessionStartLimiter{limit: limit, now: now, seen: map[string][]time.Time{}}
}

// take 尝试占一个名额。放行返回 (true, 0)；超限返回 (false, 还要等多久才有名额)。
func (l *sessionStartLimiter) take(actor string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-sessionStartWindow)
	recent := l.seen[actor][:0]
	for _, at := range l.seen[actor] {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	if len(recent) >= l.limit {
		l.seen[actor] = recent
		return false, recent[0].Add(sessionStartWindow).Sub(now)
	}
	l.seen[actor] = append(recent, now)
	// 机会式回收：账号很多时别让 map 只增不减。
	if len(l.seen) > 4096 {
		for k, v := range l.seen {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.seen, k)
			}
		}
	}
	return true, 0
}

// release 退还该账号最近占的一个名额（占了名额、却在真正派发前失败时用）。
func (l *sessionStartLimiter) release(actor string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if recent := l.seen[actor]; len(recent) > 0 {
		l.seen[actor] = recent[:len(recent)-1]
	}
}

// peek 只看还有没有名额，不占。
func (l *sessionStartLimiter) peek(actor string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-sessionStartWindow)
	recent := l.seen[actor][:0]
	for _, at := range l.seen[actor] {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	l.seen[actor] = recent
	if len(recent) >= l.limit {
		return false, recent[0].Add(sessionStartWindow).Sub(now)
	}
	return true, 0
}

// takeSessionStartSlot 是起会话入口共用的频率闸：返回 (放行?, 码, 给用户看的话)。dev 逃生身份不限。
func (a *App) takeSessionStartSlot(actor string) (bool, string, string) {
	if isDevEscapeActor(actor) || a.sessionStartRate == nil {
		return true, "", ""
	}
	ok, wait := a.sessionStartRate.take(actor)
	if ok {
		return true, "", ""
	}
	return false, errSessionStartRateLimited, a.sessionStartRateMessage(wait)
}

func (a *App) sessionStartRateMessage(wait time.Duration) string {
	seconds := int(wait/time.Second) + 1
	return fmt.Sprintf("起会话太频繁了：每分钟最多起 %d 个。请稍等约 %d 秒后再试。", a.sessionStartRate.limit, seconds)
}

// refundSessionStartSlot 退还 takeSessionStartSlot 占的名额。
func (a *App) refundSessionStartSlot(actor string) {
	if isDevEscapeActor(actor) || a.sessionStartRate == nil {
		return
	}
	a.sessionStartRate.release(actor)
}

// sessionStartSlotAvailable 只看还有没有名额（不占）：创建任务等有副作用的步骤之前先问一句，避免留下孤儿。
func (a *App) sessionStartSlotAvailable(actor string) (bool, string, string) {
	if isDevEscapeActor(actor) || a.sessionStartRate == nil {
		return true, "", ""
	}
	if ok, wait := a.sessionStartRate.peek(actor); !ok {
		return false, errSessionStartRateLimited, a.sessionStartRateMessage(wait)
	}
	return true, "", ""
}

// warnConcurrencyConfig 在启动时对写错的并发 / 频率配置提示一声（行为不变：非法值仍退回默认）：
// 频率上限要正数；环境变量写成非数字时记录原始输入。
func warnConcurrencyConfig(cfg *Config, log *zap.Logger) {
	if cfg == nil || log == nil {
		return
	}
	warnNonNumericLimit(log, "KITE_RELAY_SESSION_START_PER_MINUTE")
	if cfg.SessionStartPerMinute <= 0 {
		log.Warn("relay: KITE_RELAY_SESSION_START_PER_MINUTE 要正数，已退回默认值", zap.Int("value", cfg.SessionStartPerMinute), zap.Int("default", sessionStartPerMinuteDefault))
	}
}

func warnNonNumericLimit(log *zap.Logger, key string) {
	if raw, set := os.LookupEnv(key); set && strings.TrimSpace(raw) != "" {
		if _, err := strconv.Atoi(strings.TrimSpace(raw)); err != nil {
			log.Warn("relay: 配置不是数字，已退回默认值", zap.String("key", key), zap.String("value", raw))
		}
	}
}
