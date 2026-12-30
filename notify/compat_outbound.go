package notify

import (
	"context"
	"errors"
	"time"
)

// compat: T-42 (scripts/guards/transitions.md) — 旧外发厂商类型、常量与 notify.ChannelHost 兼容垫片。
// 下游 0.54 钉版仍编译这些符号；新核心不再渲染或保存厂商 webhook。

// OutboundProvider is the legacy group-bot provider kind.
type OutboundProvider string

const (
	ProviderFeishu   OutboundProvider = "feishu"
	ProviderWecom    OutboundProvider = "wecom"
	ProviderDingtalk OutboundProvider = "dingtalk"
)

// Valid reports whether the legacy provider is known.
func (p OutboundProvider) Valid() bool {
	switch p {
	case ProviderFeishu, ProviderWecom, ProviderDingtalk:
		return true
	}
	return false
}

// AllOutboundProviders is the fixed legacy provider order.
var AllOutboundProviders = []OutboundProvider{ProviderFeishu, ProviderWecom, ProviderDingtalk}

// Valid reports whether the event is one of the four core trusted events.
func (e OutboundEvent) Valid() bool {
	switch e {
	case EventAuthzPending, EventDelegationDone, EventDelegationFailed, EventMachineOffline:
		return true
	}
	return false
}

// OutboundChannelConfig is the legacy plaintext channel view. Reads through the
// compatibility adapter leave WebhookURL and Secret empty.
type OutboundChannelConfig struct {
	ID         string
	Owner      string
	Provider   OutboundProvider
	WebhookURL string
	Secret     string
	Events     []OutboundEvent
	Enabled    bool
	CreatedAt  time.Time
}

// SubscribedTo reports whether this channel is enabled and subscribed to ev.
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

// OutboundChannelPatch is the legacy partial update input.
type OutboundChannelPatch struct {
	WebhookURL *string
	Secret     *string
	Events     *[]OutboundEvent
	Enabled    *bool
}

// OutboundStore is the legacy owner-scoped channel store.
type OutboundStore interface {
	ListByOwner(ctx context.Context, owner string) ([]OutboundChannelConfig, error)
	Get(ctx context.Context, owner, id string) (OutboundChannelConfig, bool, error)
	Add(ctx context.Context, cfg OutboundChannelConfig) error
	Update(ctx context.Context, owner, id string, patch OutboundChannelPatch) (bool, error)
	Delete(ctx context.Context, owner, id string) (bool, error)
	EnabledForEvent(ctx context.Context, owner string, ev OutboundEvent) ([]OutboundChannelConfig, error)
}

// OutboundStoreHost supplies the notification store before the dispatcher starts.
type OutboundStoreHost interface {
	OutboundNoticeStore() Store
}

// ChannelHost is the legacy host surface kept for downstream editions.
type ChannelHost interface {
	OutboundChannels() OutboundStore
	OutboundTester() OutboundTester
}

// OutboundTester sends a test message through one legacy channel id.
type OutboundTester interface {
	TestSend(ctx context.Context, owner, id string) error
}

// ErrOutboundMigrated is returned by legacy channel writes: configuration now
// lives in installed notification plugins.
var ErrOutboundMigrated = errors.New("outbound channels moved to notification plugins")
