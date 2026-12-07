package relay

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/lumenlanai/kite/notify"
)

// notify_outbound_store.go —— 通知外发渠道（群机器人 webhook）的 per-owner 配置存储。
//
// 存储抽成接口 outboundStore（内存实现在本文件，MySQL 加密落库在 notify_outbound_store_mysql.go），全部方法以
// owner 为边界——任一登录用户只能列 / 改 / 删自己配的渠道，越权天然隔离（WHERE owner=actor）。

type OutboundChannelConfig = notify.OutboundChannelConfig
type OutboundChannelPatch = notify.OutboundChannelPatch
type outboundStore = notify.OutboundStore

// parseEvents 把逗号分隔的事件键解析成合法事件集（忽略未知/空）。
func parseEvents(s string) []notify.OutboundEvent {
	var out []notify.OutboundEvent
	for _, part := range strings.Split(s, ",") {
		e := notify.OutboundEvent(strings.TrimSpace(part))
		if e.Valid() {
			out = append(out, e)
		}
	}
	return out
}

// joinEvents 把事件集拼成逗号分隔存储串（去重、稳定顺序）。
func joinEvents(evs []notify.OutboundEvent) string {
	seen := map[notify.OutboundEvent]bool{}
	var keys []string
	for _, e := range evs {
		if e.Valid() && !seen[e] {
			seen[e] = true
			keys = append(keys, string(e))
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// ── 内存实现（dev / 无 DSN / 单测）──
type memOutboundStore struct {
	mu   sync.RWMutex
	rows map[string]OutboundChannelConfig // id → cfg
}

func newMemOutboundStore() *memOutboundStore {
	return &memOutboundStore{rows: map[string]OutboundChannelConfig{}}
}

var _ outboundStore = (*memOutboundStore)(nil)

func (s *memOutboundStore) ListByOwner(_ context.Context, owner string) ([]OutboundChannelConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []OutboundChannelConfig
	for _, c := range s.rows {
		if c.Owner == owner {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *memOutboundStore) Get(_ context.Context, owner, id string) (OutboundChannelConfig, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.rows[id]
	if !ok || c.Owner != owner {
		return OutboundChannelConfig{}, false, nil
	}
	return c, true, nil
}

func (s *memOutboundStore) Add(_ context.Context, cfg OutboundChannelConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[cfg.ID] = cfg
	return nil
}

func (s *memOutboundStore) Update(_ context.Context, owner, id string, patch OutboundChannelPatch) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.rows[id]
	if !ok || c.Owner != owner {
		return false, nil
	}
	applyOutboundPatch(&c, patch)
	s.rows[id] = c
	return true, nil
}

func (s *memOutboundStore) Delete(_ context.Context, owner, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.rows[id]
	if !ok || c.Owner != owner {
		return false, nil
	}
	delete(s.rows, id)
	return true, nil
}

func (s *memOutboundStore) EnabledForEvent(ctx context.Context, owner string, ev notify.OutboundEvent) ([]OutboundChannelConfig, error) {
	all, err := s.ListByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	var out []OutboundChannelConfig
	for _, c := range all {
		if c.SubscribedTo(ev) {
			out = append(out, c)
		}
	}
	return out, nil
}

// applyOutboundPatch 把部分更新应用到 cfg（内存 / MySQL backend 共用，防口径漂移）。
func applyOutboundPatch(c *OutboundChannelConfig, patch OutboundChannelPatch) {
	if patch.WebhookURL != nil {
		c.WebhookURL = *patch.WebhookURL
	}
	if patch.Secret != nil {
		c.Secret = *patch.Secret
	}
	if patch.Events != nil {
		c.Events = *patch.Events
	}
	if patch.Enabled != nil {
		c.Enabled = *patch.Enabled
	}
}
