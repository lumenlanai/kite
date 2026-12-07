package relay

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
)

// Product recovery is an existing notify revoke, not a second notification.
// The marker and state job commit together in Kite's existing durable outbox.
// It also covers reconnect before create acceptance and restart during revoke.
func (a *App) hasMachineOfflineNotification(ctx context.Context, actor, machine string) (bool, error) {
	if r, ok := a.notifyStore.(*mysqlNotifyStore); ok {
		var exists bool
		err := r.pg.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notify_business_notifications WHERE account_id=? AND type='machine.offline' AND category='session' AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.machineId'))=? AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(payload,'$.offlineRevoked')),'false')!='true')`, actor, machine).Scan(&exists)
		return exists, err
	}
	if a.notifyStore == nil {
		return false, nil
	}
	center, ok := a.notifyStore.(notify.LocalCenterStore)
	if !ok {
		return false, notifyUnavailable()
	}
	rows, err := center.List(ctx, actor, notify.CategorySession, "", 500)
	for _, n := range rows {
		var p struct {
			MachineID string `json:"machineId"`
			Revoked   bool   `json:"offlineRevoked"`
		}
		_ = json.Unmarshal(n.Payload, &p)
		if n.Type == "machine.offline" && !p.Revoked && p.MachineID == machine && n.ActionState != notify.ActionDismissed {
			return true, err
		}
	}
	return false, err
}

// One account lock and outbox job per bounded batch, committed atomically.
func (a *App) revokeMachineOfflineNotifications(ctx context.Context, actor string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := []any{actor}
	for _, id := range ids {
		args = append(args, id)
	}
	r, ok := a.notifyStore.(*mysqlNotifyStore)
	if !ok {
		return nil
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE notify_business_notifications SET payload=JSON_SET(COALESCE(payload,JSON_OBJECT()),'$.offlineRevoked',CAST('true' AS JSON)),read_at=COALESCE(read_at,UTC_TIMESTAMP(6)) WHERE account_id=? AND id IN (`+placeholders+`) AND type='machine.offline' AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(payload,'$.offlineRevoked')),'false')!='true'`, args...)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return nil
	}
	if r.forward != nil {
		if err = r.forward.QueueRead(ctx, tx, actor, ids, true); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if r.forward != nil {
		r.forward.Wake()
	}
	return nil
}

const offlineRevokeBatch = 25

func offlineRecoveryDelay(attempt int) time.Duration {
	if attempt >= 4 {
		return time.Minute
	}
	if attempt < 0 {
		attempt = 0
	}
	return time.Duration(1<<attempt) * 5 * time.Second
}

type offlineRecoveryTask struct {
	actor, machine string
	cutoff         time.Time
	deleted        bool
	attempt        int
	nextAt         time.Time
}

// A reconnect/deletion queues only that owner's machine. Repeated hello events
// coalesce and keep a failed item's backoff rather than repeatedly taking locks.
func (a *App) queueMachineOfflineRecovery(actor, machine string, deleted bool) {
	if actor == "" || machine == "" {
		return
	}
	now := time.Now().UTC()
	key := actor + ":" + machine
	a.offlineRecoveryMu.Lock()
	if a.offlineRecoveries == nil {
		a.offlineRecoveries = map[string]offlineRecoveryTask{}
	}
	task := a.offlineRecoveries[key]
	task.actor = actor
	task.machine = machine
	task.cutoff = now
	task.deleted = task.deleted || deleted
	if task.nextAt.IsZero() {
		task.nextAt = now
	}
	a.offlineRecoveries[key] = task
	a.offlineRecoveryMu.Unlock()
	select {
	case a.offlineRecoveryWake <- struct{}{}:
	default:
	}
}

func (a *App) recoverMachineOfflineNotifications(ctx context.Context, task offlineRecoveryTask) error {
	r, ok := a.notifyStore.(*mysqlNotifyStore)
	if !ok {
		return nil
	}
	for {
		query := `SELECT id FROM notify_business_notifications WHERE account_id=? AND type='machine.offline' AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.machineId'))=? AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(payload,'$.offlineRevoked')),'false')!='true'`
		args := []any{task.actor, task.machine}
		if !task.deleted {
			query += ` AND created_at<=?`
			args = append(args, task.cutoff)
		}
		query += ` ORDER BY id LIMIT ?`
		args = append(args, offlineRevokeBatch)
		rows, err := r.pg.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if err = a.revokeMachineOfflineNotifications(ctx, task.actor, ids); err != nil {
			return err
		}
	}
}

func (a *App) processMachineOfflineRecoveries(ctx context.Context, now time.Time) {
	a.offlineRecoveryMu.Lock()
	due := map[string]offlineRecoveryTask{}
	for key, task := range a.offlineRecoveries {
		if !task.nextAt.After(now) {
			due[key] = task
		}
	}
	a.offlineRecoveryMu.Unlock()
	for key, task := range due {
		work, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.recoverMachineOfflineNotifications(work, task)
		cancel()
		a.offlineRecoveryMu.Lock()
		current := a.offlineRecoveries[key]
		if err == nil && current.cutoff.Equal(task.cutoff) && current.deleted == task.deleted {
			delete(a.offlineRecoveries, key)
		} else if err != nil {
			current.nextAt = now.Add(offlineRecoveryDelay(current.attempt))
			if current.attempt < 4 {
				current.attempt++
			}
			a.offlineRecoveries[key] = current
		}
		a.offlineRecoveryMu.Unlock()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("machine recovery notification will retry", zap.String("machine", task.machine), zap.Error(err))
		}
	}
}

func (a *App) runMachineOfflineRecoveries(ctx context.Context) {
	a.startSBJob(ctx, "sb.machine.offline", a.offlineRecoveryWake)
}
