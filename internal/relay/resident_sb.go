package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/relay/cache"
)

func (r *mysqlShareRepo) bindResidentSB(reg *cache.Registry, s *shareStore) {
	r.residentSB = declareSharesSB(cache.RegistryOrStandalone(reg), s)
}
func declareSharesSB(reg *cache.Registry, s *shareStore) *cache.Resident {
	return cache.DeclareResident(reg, cache.ResidentSpec{Name: "sb.machine.shares", Table: "machine_shares",
		Size: func() int {
			if s == nil {
				return 0
			}
			s.mu.RLock()
			defer s.mu.RUnlock()
			return len(s.grants)
		},
		Purge: func(_ context.Context, owner string) error {
			if s == nil {
				return nil
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for id, g := range s.grants {
				if g.SharerAccount == owner || g.GranteeAccount == owner {
					delete(s.grants, id)
				}
			}
			return nil
		},
	})
}
func (a *App) WriteSharesSB(ctx context.Context, fn func(context.Context) error) error {
	return a.sharesResidentSB.Write(ctx, fn)
}
func (a *App) execShareBackfillSB(ctx context.Context, db *sql.DB, q string, args ...any) error {
	return a.WriteSharesSB(ctx, func(writeCtx context.Context) error { _, err := db.ExecContext(writeCtx, q, args...); return err })
}
