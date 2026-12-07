package relay

import "sync/atomic"

// mysqlMigrationStartup belongs to a raw opener's store. Cache construction is
// permitted only after the synchronous startup migration completed successfully.
// Manually assembled test stores have no raw-opener startup lifecycle.
type mysqlMigrationStartup struct{ ready atomic.Bool }

func (s *mysqlMigrationStartup) run(migrate func() error) error {
	if err := migrate(); err != nil {
		return err
	}
	s.ready.Store(true)
	return nil
}
