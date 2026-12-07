package notify

import (
	"context"
	"time"
)

// OutboundChannelConfig 是一条外发渠道配置（明文域模型；加密只在 MySQL backend 落库时发生）。
type OutboundChannelConfig struct {
	ID         string
	Owner      string
	Provider   OutboundProvider
	WebhookURL string
	Secret     string // 加签 secret（可空）
	Events     []OutboundEvent
	Enabled    bool
	CreatedAt  time.Time
}

// SubscribedTo 报告该渠道是否启用且订阅了某事件。
func (c OutboundChannelConfig) SubscribedTo(ev OutboundEvent) bool {
	if !c.Enabled {
		return false
	}
	for _, e := range c.Events {
		if e == ev {
			return true
		}
	}
	return false
}

// OutboundChannelPatch 是部分更新入参（nil 字段 = 不改）。
type OutboundChannelPatch struct {
	WebhookURL *string
	Secret     *string
	Events     *[]OutboundEvent
	Enabled    *bool
}

// OutboundStore 是外发渠道配置持久层（owner 边界）。
type OutboundStore interface {
	ListByOwner(ctx context.Context, owner string) ([]OutboundChannelConfig, error)
	Get(ctx context.Context, owner, id string) (OutboundChannelConfig, bool, error)
	Add(ctx context.Context, cfg OutboundChannelConfig) error
	Update(ctx context.Context, owner, id string, patch OutboundChannelPatch) (bool, error)
	Delete(ctx context.Context, owner, id string) (bool, error)
	// EnabledForEvent 返回某 owner 下「启用且订阅了 ev」的渠道（派发用）。
	EnabledForEvent(ctx context.Context, owner string, ev OutboundEvent) ([]OutboundChannelConfig, error)
}

// OutboundStoreHost supplies the notification store before the dispatcher starts.
type OutboundStoreHost interface {
	OutboundNoticeStore() Store
}

type ChannelHost interface {
	OutboundChannels() OutboundStore
	OutboundTester() OutboundTester
}

type OutboundTester interface {
	TestSend(ctx context.Context, owner, id string) error
}
