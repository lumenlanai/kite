package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/notify"
)

// notifyOutboundCompatStore is the read-only mapping of the legacy
// notify.OutboundStore onto addon_notify_subscriptions. It never exposes a
// plaintext webhook URL or signing secret.
type notifyOutboundCompatStore struct{ a *App }

var _ notify.OutboundStore = notifyOutboundCompatStore{}

func (s notifyOutboundCompatStore) ListByOwner(ctx context.Context, owner string) ([]notify.OutboundChannelConfig, error) {
	if s.a == nil || s.a.notifySubs == nil {
		return []notify.OutboundChannelConfig{}, nil
	}
	subs, err := s.a.notifySubs.listByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]notify.OutboundChannelConfig, 0, len(subs))
	for _, sub := range subs {
		if cfg, ok := s.config(ctx, sub); ok {
			out = append(out, cfg)
		}
	}
	return out, nil
}

func (s notifyOutboundCompatStore) config(ctx context.Context, sub notify.ChannelSubscription) (notify.OutboundChannelConfig, bool) {
	if s.a == nil || s.a.addons.db == nil {
		return notify.OutboundChannelConfig{}, false
	}
	install, err := s.a.addons.getInstall(ctx, sub.InstallID)
	if err != nil {
		return notify.OutboundChannelConfig{}, false
	}
	cfg := notify.OutboundChannelConfig{
		ID: install.ID, Owner: sub.Owner, Provider: notify.OutboundProvider(install.Name),
		Events: append([]notify.OutboundEvent{}, sub.Events...), Enabled: sub.Enabled,
		CreatedAt: time.UnixMilli(install.CreatedAtMS).UTC(),
	}
	return cfg, true
}

func (s notifyOutboundCompatStore) Get(ctx context.Context, owner, id string) (notify.OutboundChannelConfig, bool, error) {
	if s.a == nil || s.a.notifySubs == nil {
		return notify.OutboundChannelConfig{}, false, nil
	}
	sub, ok, err := s.a.notifySubs.get(ctx, owner, id)
	if err != nil || !ok {
		return notify.OutboundChannelConfig{}, false, err
	}
	cfg, found := s.config(ctx, sub)
	return cfg, found, nil
}

func (s notifyOutboundCompatStore) Add(context.Context, notify.OutboundChannelConfig) error {
	return notify.ErrOutboundMigrated
}

func (s notifyOutboundCompatStore) Update(context.Context, string, string, notify.OutboundChannelPatch) (bool, error) {
	return false, notify.ErrOutboundMigrated
}

func (s notifyOutboundCompatStore) Delete(context.Context, string, string) (bool, error) {
	return false, notify.ErrOutboundMigrated
}

func (s notifyOutboundCompatStore) EnabledForEvent(ctx context.Context, owner string, ev notify.OutboundEvent) ([]notify.OutboundChannelConfig, error) {
	if s.a == nil || s.a.notifySubs == nil {
		return []notify.OutboundChannelConfig{}, nil
	}
	subs, err := s.a.notifySubs.enabledForEvent(ctx, owner, ev)
	if err != nil {
		return nil, err
	}
	out := make([]notify.OutboundChannelConfig, 0, len(subs))
	for _, sub := range subs {
		if cfg, ok := s.config(ctx, sub); ok {
			out = append(out, cfg)
		}
	}
	return out, nil
}

var (
	errNotifyChannelNotMigrated = errors.New("outbound channel not migrated")
	errNotifyChannelDisabled    = errors.New("outbound channel disabled")
)

// TestSend maps a legacy channel id to its migrated install id before calling
// the new dispatcher. An unmigrated or terminal row is reported, never sent.
func (d *notifyPluginDispatcher) TestSend(ctx context.Context, owner, id string) error {
	if d == nil || d.app == nil {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if d.app.notifyOutboundPaused() {
		return mcpError{code: "notify_paused"}
	}
	if d.app.mcp == nil || d.app.mcp.store.db == nil {
		return errNotifyChannelNotMigrated
	}
	var migrated sql.NullString
	err := d.app.mcp.store.db.QueryRowContext(ctx,
		"SELECT migrated_install_id FROM notify_outbound_channel WHERE owner=? AND id=?", owner, id).Scan(&migrated)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", errNotifyChannelNotMigrated, id)
	}
	if err != nil {
		return err
	}
	value := strings.TrimSpace(migrated.String)
	if !migrated.Valid || value == "" {
		return fmt.Errorf("%w: %s", errNotifyChannelNotMigrated, id)
	}
	if strings.HasPrefix(value, "skipped:") || strings.HasPrefix(value, "user:") {
		return fmt.Errorf("%w: %s", errNotifyChannelDisabled, id)
	}
	return d.TestInstall(ctx, owner, value)
}
