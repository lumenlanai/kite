package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lumenlanai/kite/notify"
)

type mysqlNotifySubscriptionStore struct {
	pg *MySQLStore
}

func newMysqlNotifySubscriptionStore(pg *MySQLStore) *mysqlNotifySubscriptionStore {
	return &mysqlNotifySubscriptionStore{pg: pg}
}

var _ notifySubscriptionStore = (*mysqlNotifySubscriptionStore)(nil)

const notifySubscriptionColumns = "owner, install_id, enabled, events_json, last_delivered_at_ms, last_error_code, last_error_at_ms, updated_at_ms, skipped_count, last_skipped_at_ms"

func scanNotifySubscription(row interface{ Scan(...any) error }) (notify.ChannelSubscription, error) {
	var sub notify.ChannelSubscription
	var events string
	err := row.Scan(&sub.Owner, &sub.InstallID, &sub.Enabled, &events, &sub.LastDeliveredAtMS,
		&sub.LastErrorCode, &sub.LastErrorMS, &sub.UpdatedAtMS, &sub.SkippedCount, &sub.LastSkippedAtMS)
	if err != nil {
		return sub, err
	}
	parsed, err := notify.UnmarshalOutboundEvents([]byte(events))
	if err != nil {
		return sub, nil
	}
	sub.Events = parsed
	return sub, nil
}

func (s *mysqlNotifySubscriptionStore) listByOwner(ctx context.Context, owner string) ([]notify.ChannelSubscription, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	rows, err := s.pg.db.QueryContext(qctx,
		"SELECT "+notifySubscriptionColumns+" FROM addon_notify_subscriptions WHERE owner=? ORDER BY install_id", owner)
	if err != nil {
		return nil, err
	}
	return mcpRows(rows, err, scanNotifySubscription)
}

func (s *mysqlNotifySubscriptionStore) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 10*time.Second)
}

func (s *mysqlNotifySubscriptionStore) get(ctx context.Context, owner, installID string) (notify.ChannelSubscription, bool, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	sub, err := scanNotifySubscription(s.pg.db.QueryRowContext(qctx,
		"SELECT "+notifySubscriptionColumns+" FROM addon_notify_subscriptions WHERE owner=? AND install_id=?", owner, installID))
	if errors.Is(err, sql.ErrNoRows) {
		return notify.ChannelSubscription{}, false, nil
	}
	if err != nil {
		return notify.ChannelSubscription{}, false, err
	}
	return sub, true, nil
}

func (s *mysqlNotifySubscriptionStore) upsert(ctx context.Context, sub notify.ChannelSubscription) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	_, err := s.pg.db.ExecContext(qctx,
		`INSERT INTO addon_notify_subscriptions (`+notifySubscriptionColumns+`) VALUES (?,?,?,?,0,'',0,?,0,0)
		 ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), events_json=VALUES(events_json),
		   updated_at_ms=GREATEST(updated_at_ms+1, VALUES(updated_at_ms))`,
		sub.Owner, sub.InstallID, sub.Enabled, notify.MarshalOutboundEvents(sub.Events), sub.UpdatedAtMS)
	return err
}

func (s *mysqlNotifySubscriptionStore) recordDelivery(ctx context.Context, owner, installID string, atMS int64, errorCode string) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	if errorCode == "" {
		_, err := s.pg.db.ExecContext(qctx,
			`UPDATE addon_notify_subscriptions SET last_delivered_at_ms=?, last_error_code='', last_error_at_ms=0,
			 updated_at_ms=GREATEST(updated_at_ms+1, ?) WHERE owner=? AND install_id=?`,
			atMS, atMS, owner, installID)
		return err
	}
	_, err := s.pg.db.ExecContext(qctx,
		`UPDATE addon_notify_subscriptions SET last_error_code=?, last_error_at_ms=?,
		 updated_at_ms=GREATEST(updated_at_ms+1, ?) WHERE owner=? AND install_id=?`,
		mcpTrimRunes(errorCode, 64), atMS, atMS, owner, installID)
	return err
}

func (s *mysqlNotifySubscriptionStore) recordSkipped(ctx context.Context, owner, installID string, atMS int64) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	_, err := s.pg.db.ExecContext(qctx, `UPDATE addon_notify_subscriptions SET skipped_count=skipped_count+1, last_skipped_at_ms=?
		WHERE owner=? AND install_id=?`, atMS, owner, installID)
	return err
}

func (s *mysqlNotifySubscriptionStore) delete(ctx context.Context, owner, installID string) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	_, err := s.pg.db.ExecContext(qctx, "DELETE FROM addon_notify_subscriptions WHERE owner=? AND install_id=?", owner, installID)
	return err
}

func (s *mysqlNotifySubscriptionStore) deleteByInstall(ctx context.Context, installID string) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	_, err := s.pg.db.ExecContext(qctx, "DELETE FROM addon_notify_subscriptions WHERE install_id=?", installID)
	return err
}

func (s *mysqlNotifySubscriptionStore) deleteOwner(ctx context.Context, owner string) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	_, err := s.pg.db.ExecContext(qctx, "DELETE FROM addon_notify_subscriptions WHERE owner=?", owner)
	return err
}

func (s *mysqlNotifySubscriptionStore) enabledForEvent(ctx context.Context, owner string, ev notify.OutboundEvent) ([]notify.ChannelSubscription, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	rows, err := s.pg.db.QueryContext(qctx,
		"SELECT "+notifySubscriptionColumns+" FROM addon_notify_subscriptions WHERE owner=? AND enabled=1 ORDER BY install_id", owner)
	subs, err := mcpRows(rows, err, scanNotifySubscription)
	if err != nil {
		return nil, err
	}
	out := make([]notify.ChannelSubscription, 0, len(subs))
	for _, row := range subs {
		if row.SubscribedTo(ev) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *mysqlNotifySubscriptionStore) skippedDuplicates(ctx context.Context, owner string) (int, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	var count int
	err := s.pg.db.QueryRowContext(qctx,
		"SELECT COUNT(*) FROM notify_outbound_channel WHERE owner=? AND migrated_install_id='skipped:duplicate'", owner).Scan(&count)
	return count, err
}

func (s *mysqlNotifySubscriptionStore) confirmDuplicates(ctx context.Context, owner string) (int64, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	result, err := s.pg.db.ExecContext(qctx,
		"UPDATE notify_outbound_channel SET migrated_install_id='skipped:confirmed' WHERE owner=? AND migrated_install_id='skipped:duplicate'", owner)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *mysqlNotifySubscriptionStore) pendingNotifyProviders(ctx context.Context, owner string) (map[string]bool, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	rows, err := s.pg.db.QueryContext(qctx,
		"SELECT DISTINCT provider FROM notify_outbound_channel WHERE owner=? AND migrated_install_id IS NULL", owner)
	providers, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var name string
		return name, row.Scan(&name)
	})
	out := map[string]bool{}
	for _, name := range providers {
		out[name] = true
	}
	return out, err
}
