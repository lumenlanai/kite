package schedule

import (
	"context"
	"database/sql"
	"math/rand"
	"sync/atomic"
	"time"
)

type Leader struct {
	db     *sql.DB
	name   string
	active atomic.Bool
	epoch  atomic.Uint64
}

func NewLeader(db *sql.DB, name string) *Leader {
	db.SetMaxIdleConns(0)
	return &Leader{db: db, name: name}
}
func (l *Leader) IsLeader() bool { return l.active.Load() }
func (l *Leader) Epoch() uint64  { return l.epoch.Load() }

// Run uses a dedicated pool and holds one physical connection until lock loss or shutdown.
func (l *Leader) Run(ctx context.Context) {
	defer func() {
		l.active.Store(false)
		if o := observer(); o != nil {
			o.Leader(false)
		}
	}()
	for ctx.Err() == nil {
		conn, err := l.db.Conn(ctx)
		if err == nil {
			var got sql.NullInt64
			err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", l.name).Scan(&got)
			if err == nil && got.Valid && got.Int64 == 1 {
				l.epoch.Add(1)
				l.active.Store(true)
				if o := observer(); o != nil {
					o.Leader(true)
				}
				timer := time.NewTicker(10 * time.Second)
				checking := true
				for checking {
					select {
					case <-ctx.Done():
						checking = false
					case <-timer.C:
						checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						var held sql.NullInt64
						err = conn.QueryRowContext(checkCtx, "SELECT IS_USED_LOCK(?) = CONNECTION_ID()", l.name).Scan(&held)
						cancel()
						if err != nil || !held.Valid || held.Int64 != 1 {
							checking = false
						}
					}
				}
				timer.Stop()
				l.active.Store(false)
				if o := observer(); o != nil {
					o.Leader(false)
				}
				// Closing the dedicated physical connection releases the lock; pool must use MaxIdleConns(0).
			}
			_ = conn.Close()
		}
		timer := time.NewTimer(10*time.Second + time.Duration(rand.Float64()*float64(4*time.Second)))
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}
	}
}
