package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

// cachedAuthn 是 Authn 的**缓存装饰器**——热路径 authz 判定的根治项。
//
// daemonReadLoop 按机器串行处理，每帧调
// BroadcastPTYOutput → allow 闭包 → sessionAccessibleTo，owner 路径展开有 **3 次 OwnerOf**
// （authz.go:105 / :47 / :176），grantee 路径最多再叠 ScopeOf + 第 4 次 OwnerOf。
// mysqlAuthn.OwnerOf（authn_mysql.go:174）是裸 QueryRowContext、无缓存 → 每帧 × 观众数 × 3 次
// **同步 MySQL 往返**阻塞读循环。现网实测：Recv-Q 积压 1.4MB、读速率 6.8 KB/s，而 CPU idle 65%、
// RTT 1.6ms —— relay 不是忙，是**卡在等 DB**。
// 单测直证（authz_hotpath_cache_test.go）：修前 200 帧 × 2 观众 = **1200 次 OwnerOf**。
//
// 设计要点：
//   - **装饰器而非改调用点**：Authn 是接口，包一层即可，authz.go 的语义与调用点一行不改
//     （避免碰 WS-B 的 hydrated fail-close 等安全语义）。
//   - **主动失效为主、TTL 为辅**：所有会改动 owner/scope 的写方法（Issue/UpdateScope/BindOwner/
//     Revoke/Remove）都在本层拦截并**立即失效**该机条目。TTL 只兜底「绕过本实例的外部改动」
//     （直接改 DB / 未来多实例）。
//   - **撤 grant 语义不受影响**：authz.go:298 强调 per-frame 校验是为「owner 撤 grant 后当帧即断流」。
//     grant 存在 shares（ShareStore），**不经 authn** —— 本缓存不碰 shares.ActiveGrant，
//     故撤 grant 仍是当帧生效。本层只缓存 token 的 owner/scope。
//   - **TTL=0 关闭**：逃生阀，退回每次穿透（KITE_RELAY_AUTHZ_CACHE_TTL=0）。
//
// ⚠ 多实例（未来）：本层是**进程内** L1，实例 A 的写不会失效实例 B 的 L1 → 跨实例最长 TTL 的
// stale 窗。当前 relay 单实例、无此问题；多实例化时须配 Redis pub/sub 失效广播（WS-3）。
// 这也是「热路径读只走 L1、Redis 不进热路径」的原因：每帧查 Redis 仍是网络往返（~1-2ms），
// 2 观众 × 3 次 = 6 次/帧 ≈ 12ms，仍会把转发限死在 ~80 帧/s。
type cachedAuthn struct {
	inner Authn
	ttl   time.Duration
	now   func() time.Time

	mu     sync.RWMutex
	owners *cache.Entity[string, ownerCacheEntry]
	scopes *cache.Entity[string, scopeCacheEntry]

	// 命中/穿透计数（WS-4 metrics 用；原子性由 mu 保证）。
	hits, misses uint64
}

type ownerCacheEntry struct {
	owner string
	ok    bool
	at    time.Time
}

type scopeCacheEntry struct {
	scope MachineScope
	ok    bool
	at    time.Time
}

var _ Authn = (*cachedAuthn)(nil)

// NewCachedAuthn 用缓存层包住 inner。ttl<=0 → 直接返回 inner（不加壳，零开销逃生）。
func NewCachedAuthn(inner Authn, ttl time.Duration) Authn {
	if inner == nil || ttl <= 0 {
		return inner
	}
	c := &cachedAuthn{inner: inner, ttl: ttl, now: time.Now}
	c.bindCA1(cache.NewRegistry(cache.NoopBus(), nil))
	return c
}

// fresh 报告条目是否仍在 TTL 内。
func (c *cachedAuthn) fresh(at time.Time) bool {
	return c.now().Sub(at) < c.ttl
}

// invalidate 清掉某机的 owner+scope 缓存（所有写路径必调）。
func (c *cachedAuthn) bindCA1(r *cache.Registry) {
	c.owners = cache.NewEntity(r, cache.EntitySpec[string, ownerCacheEntry]{Name: "ca1.authn.owners", Table: "machine_tokens", Owner: func(string) string { return "" }, MaxEntries: 4096, NegativeTTL: time.Second, Load: func(_ context.Context, id string) (ownerCacheEntry, bool, error) {
		owner, ok, err := lookupMachineOwner(c.inner, id)
		c.mu.Lock()
		c.misses++
		c.mu.Unlock()
		return ownerCacheEntry{owner: owner, ok: ok, at: c.now()}, err == nil, err
	}})
	c.scopes = cache.NewEntity(r, cache.EntitySpec[string, scopeCacheEntry]{Name: "ca1.authn.scopes", Table: "machine_tokens", Owner: func(string) string { return "" }, MaxEntries: 4096, NegativeTTL: time.Second, Load: func(_ context.Context, id string) (scopeCacheEntry, bool, error) {
		scope, ok, err := lookupMachineScope(c.inner, id)
		c.mu.Lock()
		c.misses++
		c.mu.Unlock()
		return scopeCacheEntry{scope: scope, ok: ok, at: c.now()}, err == nil, err
	}})
}
func (c *cachedAuthn) invalidate(machineID string) {
	c.owners.Invalidate(machineID)
	c.scopes.Invalidate(machineID)
}
func (c *cachedAuthn) OwnerOf(machineID string) (string, bool) {
	v, ok, _ := c.OwnerOfChecked(machineID)
	return v, ok
}
func (c *cachedAuthn) OwnerOfChecked(machineID string) (string, bool, error) {
	e, _, err := c.owners.Get(context.Background(), machineID)
	if err == nil && !c.fresh(e.at) {
		c.owners.Invalidate(machineID)
		e, _, err = c.owners.Get(context.Background(), machineID)
	}
	c.mu.Lock()
	c.hits++
	c.mu.Unlock()
	return e.owner, e.ok, err
}
func (c *cachedAuthn) ScopeOf(machineID string) (MachineScope, bool) {
	v, ok, _ := c.ScopeOfChecked(machineID)
	return v, ok
}
func (c *cachedAuthn) ScopeOfChecked(machineID string) (MachineScope, bool, error) {
	e, _, err := c.scopes.Get(context.Background(), machineID)
	if err == nil && !c.fresh(e.at) {
		c.scopes.Invalidate(machineID)
		e, _, err = c.scopes.Get(context.Background(), machineID)
	}
	c.mu.Lock()
	c.hits++
	c.mu.Unlock()
	return cloneCA1Scope(e.scope), e.ok, err
}

// ── 写路径（主动失效）──

func (c *cachedAuthn) Issue(machineID string, scope MachineScope) MachineToken {
	tok, _ := c.IssueOwnedChecked(machineID, "", scope)
	return tok
}

func (c *cachedAuthn) IssueOwnedChecked(machineID, owner string, scope MachineScope) (MachineToken, error) {
	var out MachineToken
	err := c.owners.Write(context.Background(), machineID, func(ctx context.Context) error {
		return c.scopes.Write(ctx, machineID, func(context.Context) error {
			var err error
			out, err = issueOwnedMachineToken(c.inner, machineID, owner, scope)
			return err
		})
	})
	return out, err
}

func (c *cachedAuthn) UpdateScope(machineID string, scope MachineScope) bool {
	updated, _ := c.UpdateScopeChecked(machineID, scope)
	return updated
}

func (c *cachedAuthn) UpdateScopeChecked(machineID string, scope MachineScope) (bool, error) {
	var out bool
	err := c.owners.Write(context.Background(), machineID, func(ctx context.Context) error {
		return c.scopes.Write(ctx, machineID, func(context.Context) error {
			var err error
			out, err = updateMachineScope(c.inner, machineID, scope)
			return err
		})
	})
	return out, err
}

func (c *cachedAuthn) BindOwner(machineID, owner string) {
	_, _ = c.BindOwnerChecked(machineID, owner)
}

func (c *cachedAuthn) BindOwnerChecked(machineID, owner string) (bool, error) {
	var out bool
	err := c.owners.Write(context.Background(), machineID, func(ctx context.Context) error {
		return c.scopes.Write(ctx, machineID, func(context.Context) error {
			var err error
			out, err = bindMachineOwner(c.inner, machineID, owner)
			return err
		})
	})
	return out, err
}

func (c *cachedAuthn) Revoke(machineID string) bool {
	revoked, _ := c.RevokeChecked(machineID)
	return revoked
}

func (c *cachedAuthn) RevokeChecked(machineID string) (bool, error) {
	var out bool
	err := c.owners.Write(context.Background(), machineID, func(ctx context.Context) error {
		return c.scopes.Write(ctx, machineID, func(context.Context) error {
			var err error
			out, err = revokeMachineTokens(c.inner, machineID)
			return err
		})
	})
	return out, err
}

func (c *cachedAuthn) Remove(machineID string) bool {
	removed, _ := c.RemoveChecked(machineID)
	return removed
}

func (c *cachedAuthn) RemoveChecked(machineID string) (bool, error) {
	var out bool
	err := c.owners.Write(context.Background(), machineID, func(ctx context.Context) error {
		return c.scopes.Write(ctx, machineID, func(context.Context) error {
			var err error
			out, err = removeMachineTokens(c.inner, machineID)
			return err
		})
	})
	return out, err
}

// ── 透传（不涉 owner/scope 缓存）──

func (c *cachedAuthn) Verify(token string) (MachineToken, error) { return c.inner.Verify(token) }
func (c *cachedAuthn) IsRemovedToken(token string) bool          { return c.inner.IsRemovedToken(token) }

func (c *cachedAuthn) IdentityRejectReason(token string) (string, error) {
	if checked, ok := c.inner.(ext.IdentityRejectReasonProvider); ok {
		return checked.IdentityRejectReason(token)
	}
	if c.inner.IsRemovedToken(token) {
		return "removed", nil
	}
	return "rotate", nil
}
func (c *cachedAuthn) List() []MachineToken {
	list, _ := c.ListChecked()
	return list
}
func (c *cachedAuthn) ListChecked() ([]MachineToken, error) { return lookupMachineTokens(c.inner) }

// cacheStats 返回命中/穿透计数（WS-4 metrics）。
func (c *cachedAuthn) cacheStats() (hits, misses uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hits - min(c.hits, c.misses), c.misses
}

func (c *cachedAuthn) MachineIDsForOwnerChecked(owner string) ([]string, error) {
	return c.inner.MachineIDsForOwnerChecked(owner)
}
