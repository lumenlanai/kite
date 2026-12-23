package relay

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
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

// timezoneAffectedLimit caps the automations listed by a preview; the rest only count.
const timezoneAffectedLimit = 3

type timezoneAffected struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	NextAt *time.Time `json:"nextAt"`
}

// accountTimezoneView answers both the plain read and the preview of a change.
type accountTimezoneView struct {
	Name          string             `json:"tz"`
	Source        string             `json:"source"`
	Set           bool               `json:"set"`
	Affected      []timezoneAffected `json:"affected,omitzero"`
	AffectedTotal int                `json:"affectedTotal"`
}

type accountTimezoneChange struct {
	accountTimezoneRow
	Rescheduled int `json:"rescheduled"`
	Expired     int `json:"expired"`
}

// timezonePlan is what switching time zones does to the account's automations.
type timezonePlan struct {
	// rows carry the new next run and must be saved.
	rows []botRow
	// rescheduled get a new next run; expired had one and will not run again.
	rescheduled, expired []timezoneAffected
}

// planTimezone is the only calculation behind both the preview and the save.
func planTimezone(bots []botRow, current accountTimezoneRow, name string, loc *time.Location, now time.Time) timezonePlan {
	var plan timezonePlan
	if current.Name == name {
		return plan
	}
	for _, b := range bots {
		if b.State != "enabled" {
			continue
		}
		next := botTimePointer(nextDue(b.Triggers, loc, now))
		// An unchanged next run is not a change: nothing to save, announce or count.
		if (next == nil && b.NextAt == nil) || (next != nil && b.NextAt != nil && next.Equal(*b.NextAt)) {
			continue
		}
		had := b.NextAt != nil
		b.NextAt = next
		plan.rows = append(plan.rows, b)
		item := timezoneAffected{ID: b.BotID, Name: b.Name, NextAt: next}
		switch {
		case next != nil:
			plan.rescheduled = append(plan.rescheduled, item)
		// An event trigger keeps the automation running, so it has not expired.
		case had && !botHasEvent(b.Triggers):
			plan.expired = append(plan.expired, item)
		}
	}
	return plan
}

func parseAccountTimezone(name string) (*time.Location, error) {
	loc, err := time.LoadLocation(name)
	if err != nil || name == "" || name == "Local" || len(name) > 64 {
		return nil, botInvalid("tz")
	}
	return loc, nil
}

// readTimezoneView reports the zone in effect; Set is true only for a stored one.
func (a *App) readTimezoneView(ctx context.Context, owner string) (accountTimezoneView, error) {
	row, err := a.bots.timezone(ctx, owner)
	zone := accountTimezoneLocation(row)
	if row.Name == "" && a.localZone != nil {
		zone = a.localZone
	}
	return accountTimezoneView{Name: a.zoneName(zone), Source: row.Source, Set: row.Name != ""}, err
}

// zoneName is the IANA name a browser accepts for loc, or "" when there is none.
// The server's own zone is only called "Local", so its name comes from the localtime link.
func (a *App) zoneName(loc *time.Location) string {
	name := loc.String()
	if name == "Local" {
		path := a.localtimePath
		if path == "" {
			path = "/etc/localtime"
		}
		name, _ = os.Readlink(path)
	}
	if _, zone, ok := strings.Cut(name, "zoneinfo/"); ok {
		name = zone
	}
	if _, err := time.LoadLocation(name); err != nil || name == "" || name == "Local" {
		return ""
	}
	return name
}

// previewAccountTimezone lists what saving name would change, without writing.
func (a *App) previewAccountTimezone(ctx context.Context, owner, name string) (accountTimezoneView, error) {
	loc, err := parseAccountTimezone(name)
	if err != nil {
		return accountTimezoneView{}, err
	}
	current, err := a.bots.timezone(ctx, owner)
	if err != nil {
		return accountTimezoneView{}, err
	}
	bots, err := a.bots.list(ctx, owner)
	if err != nil {
		return accountTimezoneView{}, err
	}
	view, err := a.readTimezoneView(ctx, owner)
	if err != nil {
		return view, err
	}
	plan := planTimezone(bots, current, name, loc, a.botNow())
	slices.SortStableFunc(plan.rescheduled, func(x, y timezoneAffected) int { return x.NextAt.Compare(*y.NextAt) })
	// Automations that will not run again come first.
	view.Affected = append(append([]timezoneAffected{}, plan.expired...), plan.rescheduled...)
	view.AffectedTotal = len(view.Affected)
	view.Affected = view.Affected[:min(view.AffectedTotal, timezoneAffectedLimit)]
	return view, nil
}

func (a *App) setAccountTimezone(ctx context.Context, owner, name, source string) (accountTimezoneChange, error) {
	loc, err := parseAccountTimezone(name)
	if err != nil {
		return accountTimezoneChange{}, err
	}
	if source != "browser" && source != "user" {
		return accountTimezoneChange{}, botInvalid("source")
	}
	now := a.botNow()
	var result accountTimezoneChange
	var saved []botRow
	err = a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
		result = accountTimezoneChange{accountTimezoneRow: accountTimezoneRow{Name: name, Source: source}}
		saved = nil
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
			result.accountTimezoneRow = current
			return nil
		}
		plan := planTimezone(bots, current, name, loc, now)
		// A browser suggestion is applied silently, so it must not move automations
		// the user has not previewed.
		if source == "browser" && len(plan.rows) > 0 {
			result.accountTimezoneRow = current
			return nil
		}
		if tx == nil {
			a.bots.timezones[owner] = result.accountTimezoneRow
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO kite_account_timezones (owner,tz,source,updated_at)
				VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE tz=?,source=?,updated_at=?`, owner, name, source, now, name, source, now); err != nil {
				return err
			}
		}
		result.Rescheduled, result.Expired = len(plan.rescheduled), len(plan.expired)
		for _, b := range plan.rows {
			b.UpdatedAt = now
			b.Rev++
			if err := a.bots.saveBot(ctx, tx, b); err != nil {
				return err
			}
			b.Running = b.ActiveRunID != ""
			saved = append(saved, b)
		}
		return nil
	})
	if err != nil {
		return accountTimezoneChange{}, err
	}
	// Open pages hear about the new due times only after they are committed.
	for _, b := range saved {
		a.botChanged(b, "bot.changed")
	}
	return result, nil
}

func botTimePointer(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
