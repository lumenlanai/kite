package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type accountTimezoneRow struct {
	Name   string `json:"tz"`
	Source string `json:"source"`
}

func (s *botStore) timezone(ctx context.Context, owner string) (accountTimezoneRow, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.timezones[owner], nil
	}
	return readAccountTimezone(ctx, s.db, owner)
}

func (s *botStore) timezoneLocked(ctx context.Context, tx *sql.Tx, owner string) (*time.Location, error) {
	if tx == nil {
		return accountTimezoneLocation(s.timezones[owner]), nil
	}
	row, err := readAccountTimezone(ctx, tx, owner)
	return accountTimezoneLocation(row), err
}

func readAccountTimezone(ctx context.Context, db groupSQLReader, owner string) (accountTimezoneRow, error) {
	var row accountTimezoneRow
	err := db.QueryRowContext(ctx, "SELECT tz,source FROM kite_account_timezones WHERE owner=?", owner).Scan(&row.Name, &row.Source)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return row, err
}

func accountTimezoneLocation(row accountTimezoneRow) *time.Location {
	if row.Name != "" {
		if loc, err := time.LoadLocation(row.Name); err == nil {
			return loc
		}
	}
	if time.Local != nil {
		return time.Local
	}
	return time.UTC
}

func (a *App) accountTimezone(ctx context.Context, owner string) (*time.Location, error) {
	row, err := a.bots.timezone(ctx, owner)
	return accountTimezoneLocation(row), err
}

func (a *App) setAccountTimezone(ctx context.Context, owner, name, source string) (accountTimezoneRow, error) {
	loc, err := time.LoadLocation(name)
	if err != nil || name == "" || name == "Local" || len(name) > 64 {
		return accountTimezoneRow{}, botInvalid("tz")
	}
	if source != "browser" && source != "user" {
		return accountTimezoneRow{}, botInvalid("source")
	}
	now := a.botNow()
	next := accountTimezoneRow{Name: name, Source: source}
	err = a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
		var bots []botRow
		var current accountTimezoneRow
		if tx != nil {
			// Take the same bot row locks as claimDue before changing their due times.
			bots, err = groupSQLRows(tx, ctx, scanBot, "SELECT "+botColumns+
				" FROM kite_bots WHERE owner=? AND deleted_at IS NULL ORDER BY bot_id FOR UPDATE", owner)
			if err != nil {
				return err
			}
			err = tx.QueryRowContext(ctx, "SELECT tz,source FROM kite_account_timezones WHERE owner=? FOR UPDATE", owner).
				Scan(&current.Name, &current.Source)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else {
			current = a.bots.timezones[owner]
			for _, b := range a.bots.bots {
				if b.Owner == owner && b.DeletedAt == nil {
					bots = append(bots, b)
				}
			}
		}
		if current.Name != "" && source == "browser" {
			next = current
			return nil
		}
		if tx == nil {
			a.bots.timezones[owner] = next
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO kite_account_timezones (owner,tz,source,updated_at)
				VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE tz=?,source=?,updated_at=?`, owner, name, source, now, name, source, now); err != nil {
				return err
			}
		}
		for _, b := range bots {
			if b.State != "enabled" {
				continue
			}
			b.NextAt = botTimePointer(nextDue(b.Triggers, loc, now))
			b.UpdatedAt = now
			b.Rev++
			if err := a.bots.saveBot(ctx, tx, b); err != nil {
				return err
			}
		}
		return nil
	})
	return next, err
}

func botTimePointer(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
