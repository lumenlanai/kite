package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
)

// The projection owns its lifecycle with the store. No global store map, TTL,
// or ad hoc write marker is involved. Reads wait for an in-flight local write
// and its refresh; bus refreshes serialize through refreshMu as well.
type announcementStateSA struct {
	initMu    sync.Mutex
	writeMu   sync.RWMutex
	refreshMu sync.Mutex
	mu        sync.RWMutex
	registry  *cache.Registry
	resident  *cache.Resident
	rows      []notify.Announcement
	loadErr   error
}

func (r *mysqlNotifyStore) bindAnnouncementsSA(ctx context.Context, registry *cache.Registry) error {
	s := &r.announcements
	s.initMu.Lock()
	defer s.initMu.Unlock()
	if s.registry == registry && s.resident != nil {
		return nil
	}
	return r.bindAnnouncementsLockedSA(ctx, registry)
}

func (r *mysqlNotifyStore) ActiveAnnouncements(ctx context.Context, now time.Time) ([]notify.Announcement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := r.announcementResidentSA(ctx); err != nil {
		return nil, err
	}
	s := &r.announcements
	s.mu.RLock()
	failed := s.loadErr != nil
	s.mu.RUnlock()
	if failed {
		if err := r.refreshAnnouncementsSA(ctx); err != nil {
			return nil, err
		}
	}
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	out := []notify.Announcement{}
	for _, a := range s.rows {
		if a.StartsAt != nil && a.StartsAt.After(now) || a.EndsAt != nil && a.EndsAt.Before(now) {
			continue
		}
		out = append(out, cloneAnnouncementSA(a))
		if len(out) == 500 {
			break
		}
	}
	return out, nil
}

func (r *mysqlNotifyStore) nextAnnouncementSA(ctx context.Context, now time.Time) (time.Time, error) {
	if _, err := r.announcementResidentSA(ctx); err != nil {
		return time.Time{}, err
	}
	s := &r.announcements
	s.mu.RLock()
	failed := s.loadErr != nil
	s.mu.RUnlock()
	if failed {
		if err := r.refreshAnnouncementsSA(ctx); err != nil {
			return time.Time{}, err
		}
	}
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.loadErr != nil {
		return time.Time{}, s.loadErr
	}
	var next time.Time
	for _, a := range s.rows {
		if a.StartsAt == nil || !a.StartsAt.After(now) || a.EndsAt != nil && !a.EndsAt.After(*a.StartsAt) {
			continue
		}
		if next.IsZero() || a.StartsAt.Before(next) {
			next = *a.StartsAt
		}
	}
	return next, nil
}

func (r *mysqlNotifyStore) bindAnnouncementsLockedSA(ctx context.Context, registry *cache.Registry) error {
	if r.pg.startup != nil && !r.pg.startup.ready.Load() {
		return errors.New("announcements: schema migrations have not completed")
	}
	if err := r.refreshAnnouncementsSA(ctx); err != nil {
		return err
	}
	s := &r.announcements
	s.resident = cache.DeclareResident(registry, cache.ResidentSpec{
		Name: "announcements", Table: "announcements",
		// Announcements are shared product facts, not owned by the deleting account.
		Purge:   func(context.Context, string) error { return nil },
		Size:    func() int { s.mu.RLock(); defer s.mu.RUnlock(); return len(s.rows) },
		Refresh: r.refreshAnnouncementsSA,
	})
	s.registry = registry
	return nil
}

func (r *mysqlNotifyStore) refreshAnnouncementsSA(ctx context.Context) error {
	s := &r.announcements
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	rows, err := r.loadAnnouncementsSA(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadErr = err
	if err == nil {
		s.rows = rows
	}
	return err
}

func (r *mysqlNotifyStore) loadAnnouncementsSA(ctx context.Context) ([]notify.Announcement, error) {
	const query = `SELECT id, title, body, audience, starts_at, ends_at, created_by, created_at FROM announcements ORDER BY created_at DESC`
	rows, err := r.pg.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []notify.Announcement{}
	for rows.Next() {
		var a notify.Announcement
		var body sql.NullString
		var aud []byte
		var starts, ends sql.NullTime
		if err := rows.Scan(&a.ID, &a.Title, &body, &aud, &starts, &ends, &a.CreatedBy, &a.CreatedAt); err != nil {
			return nil, err
		}
		if body.Valid {
			a.Body = body.String
		}
		if len(aud) > 0 {
			_ = json.Unmarshal(aud, &a.Audience)
		}
		a.StartsAt = sqlx.NullTimePtr(starts)
		a.EndsAt = sqlx.NullTimePtr(ends)
		out = append(out, a)
	}
	return out, rows.Err()
}

func cloneAnnouncementSA(a notify.Announcement) notify.Announcement {
	a.Audience.Accounts = append([]string(nil), a.Audience.Accounts...)
	if a.StartsAt != nil {
		at := *a.StartsAt
		a.StartsAt = &at
	}
	if a.EndsAt != nil {
		at := *a.EndsAt
		a.EndsAt = &at
	}
	return a
}

func (r *mysqlNotifyStore) announcementResidentSA(ctx context.Context) (*cache.Resident, error) {
	s := &r.announcements
	s.initMu.Lock()
	defer s.initMu.Unlock()
	if s.resident == nil {
		// Standalone repositories use the same public Resident boundary. App startup
		// rebinds this projection to its observed registry before serving requests.
		if err := r.bindAnnouncementsLockedSA(ctx, cache.NewRegistry(cache.NoopBus(), nil)); err != nil {
			return nil, err
		}
	}
	return s.resident, nil
}

func (r *mysqlNotifyStore) InsertAnnouncement(ctx context.Context, a *notify.Announcement) error {
	aud, err := json.Marshal(a.Audience)
	if err != nil {
		return err
	}
	resident, err := r.announcementResidentSA(ctx)
	if err != nil {
		return err
	}
	r.announcements.writeMu.Lock()
	defer r.announcements.writeMu.Unlock()
	return resident.Write(ctx, func(writeCtx context.Context) error {
		const query = `INSERT INTO announcements (id, title, body, audience, starts_at, ends_at, created_by, created_at) VALUES (?,?,?,?,?,?,?,?)`
		_, err := r.pg.db.ExecContext(writeCtx, query, a.ID, a.Title, bodyArg(a.Body), aud, sqlx.TimeOrNull(a.StartsAt), sqlx.TimeOrNull(a.EndsAt), a.CreatedBy, a.CreatedAt)
		return err // The original autocommit completes inside the public write boundary.
	})
}

func (r *mysqlNotifyStore) PurgeExpiredAnnouncements(ctx context.Context, endedBefore time.Time) (int64, error) {
	resident, err := r.announcementResidentSA(ctx)
	if err != nil {
		return 0, err
	}
	r.announcements.writeMu.Lock()
	defer r.announcements.writeMu.Unlock()
	var deleted int64
	err = resident.Write(ctx, func(writeCtx context.Context) error {
		writeCtx = dbpolicy.WithCrossCut(writeCtx, "announcements_store_sa.go", dbpolicy.CrossPurge)
		// Preserve the three existing autocommit steps and their original order.
		if _, err := r.pg.db.ExecContext(writeCtx, `DELETE FROM announcement_reads WHERE announcement_id IN (SELECT id FROM (SELECT id FROM announcements WHERE ends_at IS NOT NULL AND ends_at < ?) t)`, endedBefore); err != nil {
			return err
		}
		res, err := r.pg.db.ExecContext(writeCtx, `DELETE FROM announcements WHERE ends_at IS NOT NULL AND ends_at < ?`, endedBefore)
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		if err != nil {
			return err
		}
		_, _ = r.pg.db.ExecContext(writeCtx, `DELETE FROM announcement_reads WHERE announcement_id NOT IN (SELECT id FROM (SELECT id FROM announcements) t)`)
		return nil
	})
	return deleted, err
}
