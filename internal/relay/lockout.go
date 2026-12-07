package relay

import (
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// failureLockout 是失败 N 次锁定：按 key（"actor:<sub>" / "ip:<ip>"）记失败次数，窗口内累计达
// threshold → 锁定 cooldown。复用 ratelimit.go 的惰性建桶 + 周期回收范式。成功即 Reset。线程安全。
//
// 两个维度是**二选一**而非叠加（见 recordAuthFailure）：知道 actor 就按 actor 锁，不知道才
// 退到 IP。同时锁两个不会更安全，只会让同一出口 NAT 后面的无关用户陪绑。
//
// 两条必须写明的前提，别当成待补的窟窿去「加固」：
//
//  1. **逃生阀就是有效凭证本身。** 锁定门位于凭证校验**之后**（webAuth，api.go），验得过就放行；
//     且每一次校验通过都 Reset 掉该 IP 的桶。于是被锁的人只要还拿得出有效凭证（重新登录、换台
//     设备、等前端续期完成），一次成功请求即刻解锁整个出口 IP，不必干等冷却结束。relay 自身不
//     承载账号登录。登录由独立的账号服务处理，所以 relay 的限制不会锁住登录入口。操作
//     密码面按 actor 锁，锁的是本人猜自己 PIN 的重试速率，冷却到点自解——那是防爆破的本分，不是
//     需要逃生阀的连坐。见 lockout_escape_test.go。
//  2. **状态是纯进程内存，成立前提是 relay 单副本。** 部署形态见
//     deployments/common/docker-compose.kite.yml：单 service、固定 container_name（Compose 下结构上
//     就无法 scale >1）、无编排副本数。故不引入 Redis/MySQL 共享存储——对单实例是纯过度工程，还会
//     把「能不能鉴权」和「外部存储可用性」绑死。**若将来 relay 要多副本**，本结构必须换成共享计数
//     （否则各副本各锁各的，实际阈值被放大到 N 倍、冷却也各算各的），且须保留「共享存储不可用时
//     fail-open 不锁人」的语义。
type failureLockout struct {
	mu        sync.Mutex
	entries   map[string]*lockEntry
	threshold int
	window    time.Duration
	cooldown  time.Duration
	now       func() time.Time
}

type lockEntry struct {
	fails       int
	windowStart time.Time
	lockedUntil time.Time
}

// newFailureLockout 据阈值 / 窗口 / 冷却构建。threshold<=0 → nil（不启用，逃生，别误伤批量装机）。
func newFailureLockout(threshold int, window, cooldown time.Duration) *failureLockout {
	if threshold <= 0 {
		return nil
	}
	if window <= 0 {
		window = 15 * time.Minute
	}
	if cooldown <= 0 {
		cooldown = 15 * time.Minute
	}
	return &failureLockout{
		entries:   map[string]*lockEntry{},
		threshold: threshold,
		window:    window,
		cooldown:  cooldown,
		now:       time.Now,
	}
}

// Locked 报告 key 是否在锁定中 + 剩余冷却时长。
func (l *failureLockout) Locked(key string) (bool, time.Duration) {
	if l == nil {
		return false, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return false, 0
	}
	now := l.now()
	if e.lockedUntil.After(now) {
		return true, e.lockedUntil.Sub(now)
	}
	return false, 0
}

// Fail 记一次失败；窗口内累计达 threshold → 置 lockedUntil = now + cooldown 并清零计数（进入冷却）。
func (l *failureLockout) Fail(key string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweepLocked(now)
	e, ok := l.entries[key]
	if !ok || now.Sub(e.windowStart) >= l.window {
		e = &lockEntry{windowStart: now}
		l.entries[key] = e
	}
	// 已在锁定中，刷新冷却（持续攻击延长锁定）。
	if e.lockedUntil.After(now) {
		e.lockedUntil = now.Add(l.cooldown)
		return false
	}
	e.fails++
	if e.fails >= l.threshold {
		e.lockedUntil = now.Add(l.cooldown)
		e.fails = 0
		e.windowStart = now
		return true
	}
	return false
}

// Reset 成功后清零该 key（解锁 + 清失败计数）。
func (l *failureLockout) Reset(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

// sweepLocked 回收已过冷却且无失败计数的闲置项（调用方持锁）。
func (l *failureLockout) sweepLocked(now time.Time) {
	if len(l.entries) < 1024 {
		return
	}
	for k, e := range l.entries {
		if e.lockedUntil.Before(now) && now.Sub(e.windowStart) >= l.window {
			delete(l.entries, k)
		}
	}
}

// ── App 层失败锁定辅助（ 从退役的 stepup_api.go carve 到此，供操作密码 / 登录门复用）──

// lockedActor 报告 actor 是否在锁定中 + 剩余冷却（取代 lockedAny 的 actor 面）。
func (a *App) lockedActor(actor string) (bool, time.Duration) {
	if a.authLockout == nil || strings.TrimSpace(actor) == "" {
		return false, 0
	}
	return a.authLockout.Locked("actor:" + actor)
}

// recordAuthFailure 记一次鉴别失败并落审计；达阈值锁定则额外落 auth.lockout(locked)。
//
// 计数维度按 actor 是否已知分流：
//   - **actor 已知**（操作密码校验：会话已验签，只是 PIN 错）→ 只计 actor 桶。PIN 是 per-account
//     的，攻击者要试它得先持有该账号的有效会话；再叠一层 IP 桶换不来安全，只会让同一出口 NAT 下
//     的无关用户跟着一起被冻（用户实测：另一个账号、另一台机器同时报「已锁定」）。
//   - **actor 未知**（撞门的匿名请求）→ 只能计 IP 桶，这是唯一可用的维度。
//
// 原实现无条件同时 Fail 两个桶，且 actor 为空时落进 "actor:" 这个所有匿名失败共享的全局桶——
// 那个桶一旦锁上，等于把全世界的匿名请求一起锁了。
func (a *App) recordAuthFailure(c *gin.Context, actor, ip string, kind AuditKind, detail string) {
	ua := ""
	if c != nil {
		_, ua = auditFrom(c)
	}
	a.audit.Log(AuditEntry{Kind: kind, Actor: actor, SourceIP: ip, UA: ua, Result: "denied", Detail: detail})
	if a.authLockout == nil {
		return
	}
	var locked bool
	if actor = strings.TrimSpace(actor); actor != "" {
		a.authLockout.Fail("actor:" + actor)
		locked, _ = a.lockedActor(actor)
	} else {
		a.authLockout.Fail("ip:" + ip)
		locked, _ = a.authLockout.Locked("ip:" + ip)
	}
	if locked {
		a.audit.Log(AuditEntry{Kind: AuditAuthLockout, Actor: actor, SourceIP: ip, UA: ua, Result: "locked", Detail: detail})
	}
}

// resetAuthFailure 成功后清零该 actor 与来源 IP 的失败计数（成功即证明不是撞门，两边都放行）。
func (a *App) resetAuthFailure(actor, ip string) {
	if a.authLockout == nil {
		return
	}
	if actor = strings.TrimSpace(actor); actor != "" {
		a.authLockout.Reset("actor:" + actor)
	}
	a.authLockout.Reset("ip:" + ip)
}

// daemonLockoutKey 是 daemon 接入面的失败锁定桶键：与 web 面的 "ip:" 前缀分开命名空间。
//
// daemon 跑在用户自己的机器上，浏览器也在同一台机器 / 同一出口 IP —— 两者共用一个桶，等于让
// 「机器 token 轮换失效」这件与用户无关的后台事件把用户的控制台一起锁死。它们是两条独立的
// 撞门面，各锁各的。
func daemonLockoutKey(ip string) string { return "daemon-ip:" + ip }
