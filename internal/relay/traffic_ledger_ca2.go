package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

type ca2TrafficMeta struct {
	Batch   string
	Period  string
	Machine string
	Day     string
	At      time.Time
	File    bool
	Legacy  bool
}

func trafficSnapshotCA2(row TrafficUsageRow, at time.Time, batch string, file bool) cache.Snapshot {
	meta := ca2TrafficMeta{Batch: batch, Period: row.Period, Machine: row.MachineID, Day: dayKeyUTC(at), At: at.UTC(), File: file}
	scope, _ := json.Marshal(meta)
	return cache.Snapshot{Key: cache.LedgerKey{Owner: row.AccountID, Scope: string(scope), ID: row.SessionID}, Fields: map[string]int64{"down": row.Down, "up": row.Up}, UpdatedAt: at.UTC()}
}
func trafficMetaCA2(snapshot cache.Snapshot) (ca2TrafficMeta, error) {
	var meta ca2TrafficMeta
	err := json.Unmarshal([]byte(snapshot.Key.Scope), &meta)
	if err == nil && (meta.Batch == "" || len(meta.Batch) > 64) {
		err = errors.New("ca2: invalid traffic checkpoint identity")
	}
	return meta, err
}
func trafficRowCA2(snapshot cache.Snapshot, meta ca2TrafficMeta) TrafficUsageRow {
	return TrafficUsageRow{Period: meta.Period, SessionID: snapshot.Key.ID, AccountID: snapshot.Key.Owner, MachineID: meta.Machine, Down: snapshot.Fields["down"], Up: snapshot.Fields["up"]}
}

type ca2TrafficLedgers struct {
	app     *App
	source  *ca2TrafficBackend
	monthly *cache.Ledger
	// Real MySQL deduplication is transactional in traffic_entries. This map is
	// only the corresponding committed marker for injected in-memory repositories.
	fakeMu        sync.Mutex
	fakeSettleMu  sync.Mutex
	fakeCommitted map[string]string
}
type ca2TrafficBackend struct {
	app     *App
	pending *ca2MemoryLedger
	stageMu sync.Mutex
}

func (b *ca2TrafficBackend) WithStageLock(fn func()) {
	b.stageMu.Lock()
	defer b.stageMu.Unlock()
	fn()
}

var _ cache.PinnedAdditiveBackend = (*ca2TrafficBackend)(nil)

func (*ca2TrafficBackend) PinsAdditiveBatches() {}

func (b *ca2TrafficBackend) Healthy() bool { return b.pending.Healthy() }
func (b *ca2TrafficBackend) Apply(ctx context.Context, delta cache.Delta) (cache.ApplyResult, error) {
	if strings.HasPrefix(delta.Key.Scope, "hot:") {
		if err := ctx.Err(); err != nil {
			return cache.Degraded, err
		}
		b.app.traffic.addRawTrafficCA2(delta.Key.ID, strings.TrimPrefix(delta.Key.Scope, "hot:"), delta.Add["down"], delta.Add["up"])
		return cache.Applied, nil
	}
	return b.pending.Apply(ctx, delta)
}
func (b *ca2TrafficBackend) Read(ctx context.Context, key cache.LedgerKey) (cache.Snapshot, bool, error) {
	if strings.HasPrefix(key.Scope, "hot:") {
		return cache.Snapshot{}, false, ctx.Err()
	}
	return b.pending.Read(ctx, key)
}
func (b *ca2TrafficBackend) DirtyBefore(ctx context.Context, before time.Time, limit int) ([]cache.LedgerKey, error) {
	b.stageMu.Lock()
	defer b.stageMu.Unlock()
	if b.app.trafficRepo != nil {
		rows := b.app.traffic.DrainDelta()
		usage, err := b.app.trafficUsageRowsCheckedContextCA2(ctx, rows)
		if err != nil {
			for _, row := range rows {
				b.app.traffic.Restore(row)
			}
			return nil, err
		}
		at := time.Now().UTC()
		for i, row := range usage {
			snapshot := trafficSnapshotCA2(row, at, "ca2:"+uuid.NewString(), false)
			_, err := b.pending.Apply(ctx, cache.Delta{Key: snapshot.Key, Add: snapshot.Fields})
			if err != nil {
				for _, unapplied := range rows[i:] {
					b.app.traffic.Restore(unapplied)
				}
				return nil, err
			}
		}
	}
	// The detach above represents input that already existed at this checkpoint.
	// Include its newly materialized keys in this very drain, including Close's last alias.
	cutoff := time.Now()
	if before.After(cutoff) {
		cutoff = before
	}
	return b.pending.DirtyBefore(ctx, cutoff, limit)
}
func (b *ca2TrafficBackend) MarkFlushed(ctx context.Context, key cache.LedgerKey, epoch string, rev uint64) error {
	return b.pending.MarkFlushed(ctx, key, epoch, rev)
}
func (b *ca2TrafficBackend) MarkFinal(ctx context.Context, key cache.LedgerKey, epoch string, rev uint64) error {
	return b.pending.MarkFinal(ctx, key, epoch, rev)
}
func (b *ca2TrafficBackend) PurgeOwner(ctx context.Context, owner string) error {
	return b.pending.PurgeOwner(ctx, owner)
}

type ca2TrafficSettler struct {
	book *ca2TrafficLedgers
	db   *sql.DB
}

func (s *ca2TrafficSettler) Checkpoint(ctx context.Context, snapshot cache.Snapshot) (bool, error) {
	meta, err := trafficMetaCA2(snapshot)
	if err != nil {
		return false, err
	}
	book := s.book
	if book == nil {
		return false, errors.New("ca2: standalone traffic checkpoint has no source")
	}
	work, done, err := book.app.operationHooks().Admit(ctx, snapshot.Key.Owner)
	if errors.Is(err, ErrWebTokenInvalid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer done()
	written := false
	if s.db != nil {
		tx, err := s.db.BeginTx(work, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()
		written, err = s.Final(work, tx, snapshot)
		if err != nil {
			return false, err
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
	} else {
		book.fakeSettleMu.Lock()
		defer book.fakeSettleMu.Unlock()
		book.fakeMu.Lock()
		_, exists := book.fakeCommitted[meta.Batch]
		book.fakeMu.Unlock()
		if exists {
			return false, nil
		}
		row := trafficRowCA2(snapshot, meta)
		if !meta.File && book.app.trafficRepo != nil {
			if err := book.app.trafficRepo.UpsertDelta(work, []TrafficUsageRow{row}); err != nil {
				return false, err
			}
		}
		if row.AccountID != "" && row.Down+row.Up > 0 && book.app.trafficLedger != nil {
			if ledger, ok := book.app.trafficLedger.(*memTrafficLedger); ok {
				err = ledger.recordAt(work, row.AccountID, row.Down+row.Up, meta.At)
			} else {
				err = book.app.trafficLedger.RecordDaily(work, row.AccountID, row.Down+row.Up)
			}
			if err != nil {
				return false, err
			}
		}
		book.fakeMu.Lock()
		book.fakeCommitted[meta.Batch] = snapshot.Key.Owner
		book.fakeMu.Unlock()
		written = true
	}
	if written {
		row := trafficRowCA2(snapshot, meta)
		book.app.recordTrafficSources([]TrafficUsageRow{row})
		if !meta.File && book.app.onTrafficSample != nil {
			book.app.onTrafficSample([]TrafficUsageRow{row})
		}
	}
	return written, nil
}

// The unique entry is both the real timestamped usage record and the transaction
// marker. Legacy finals add a zero-byte marker, never a synthetic billed instant.
func (s *ca2TrafficSettler) Final(ctx context.Context, tx *sql.Tx, snapshot cache.Snapshot) (bool, error) {
	meta, err := trafficMetaCA2(snapshot)
	if err != nil {
		return false, err
	}
	row := trafficRowCA2(snapshot, meta)
	bytes := row.Down + row.Up
	entryBytes, entryAt := bytes, meta.At
	if meta.Legacy || row.AccountID == "" {
		entryBytes = 0
	}
	if entryAt.IsZero() {
		entryAt = time.Now().UTC()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO traffic_entries(account_id,recorded_at,bytes,checkpoint_key) VALUES (?,?,?,?)`, row.AccountID, entryAt, entryBytes, meta.Batch)
	if err != nil {
		var duplicate *mysql.MySQLError
		if errors.As(err, &duplicate) && duplicate.Number == 1062 {
			return false, nil
		}
		return false, err
	}
	if !meta.File {
		if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_monthly (period,session_id,account_id,machine_id,bytes_down,bytes_up) VALUES (?,?,?,?,?,?) ON DUPLICATE KEY UPDATE bytes_down=bytes_down+VALUES(bytes_down),bytes_up=bytes_up+VALUES(bytes_up),account_id=VALUES(account_id),machine_id=VALUES(machine_id)`, row.Period, row.SessionID, row.AccountID, row.MachineID, row.Down, row.Up); err != nil {
			return false, err
		}
	}
	if row.AccountID != "" && bytes > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_daily(account_id,day,bytes) VALUES (?,?,?) ON DUPLICATE KEY UPDATE bytes=bytes+VALUES(bytes)`, row.AccountID, meta.Day, bytes); err != nil {
			return false, err
		}
	}
	return true, nil
}
func (s *ca2TrafficSettler) Load(ctx context.Context, key cache.LedgerKey) (cache.Snapshot, bool, error) {
	snapshot := cache.Snapshot{Key: key}
	meta, err := trafficMetaCA2(snapshot)
	if err != nil {
		return snapshot, false, err
	}
	if s.db == nil {
		if s.book == nil {
			return snapshot, false, nil
		}
		s.book.fakeMu.Lock()
		_, found := s.book.fakeCommitted[meta.Batch]
		s.book.fakeMu.Unlock()
		snapshot.Final = found
		return snapshot, found, nil
	}
	var bytes int64
	var at time.Time
	err = s.db.QueryRowContext(ctx, `SELECT bytes,recorded_at FROM traffic_entries WHERE checkpoint_key=?`, meta.Batch).Scan(&bytes, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshot, false, nil
	}
	snapshot.Fields = map[string]int64{"bytes": bytes}
	snapshot.Final = err == nil
	snapshot.UpdatedAt = at
	return snapshot, err == nil, err
}
func (s *ca2TrafficSettler) PurgeOwner(_ context.Context, owner string) error {
	if s.book != nil {
		s.book.fakeMu.Lock()
		for token, o := range s.book.fakeCommitted {
			if o == owner {
				delete(s.book.fakeCommitted, token)
			}
		}
		s.book.fakeMu.Unlock()
	}
	return nil // Usage records are deleted by the existing account-purge transaction.
}
func (a *App) bindTrafficLedgersCA2(scheduler *schedule.Scheduler) error {
	book := &ca2TrafficLedgers{app: a, fakeCommitted: map[string]string{}}
	book.source = &ca2TrafficBackend{app: a, pending: newMemoryLedgerCA2("ca2.traffic")}
	db := trafficDatabaseCA2(a)
	settler := &ca2TrafficSettler{book: book, db: db}
	for _, table := range []string{"traffic_monthly", "traffic_daily", "traffic_entries", "traffic_source_hourly"} {
		ledger, err := cache.NewLedger(a.cache, scheduler, cache.LedgerSpec{Name: "ca2." + strings.ReplaceAll(table, "_", "."), Table: table, Mode: cache.Additive, SharedCheckpoint: table != "traffic_monthly", Checkpoint: trafficFlushInterval, ReplicaTTL: 30 * time.Second, ReadTimeout: 50 * time.Millisecond, WriteTimeout: 100 * time.Millisecond, LossNote: "Abrupt process loss can lose at most one checkpoint interval. Monthly/daily/entry share one idempotent transaction; source-hourly is best effort after daily usage commits."}, book.source, settler)
		if err != nil {
			return err
		}
		if table == "traffic_monthly" {
			book.monthly = ledger
		}
	}
	a.trafficBook = book
	a.traffic.mu.Lock()
	a.traffic.pendingViewCA2 = book.pendingRowsCA2
	a.traffic.mu.Unlock()
	a.traffic.ledgerCA2.Store(book.monthly)
	if outbox, ok := a.terminalFinalizationOutbox.(*mysqlTerminalFinalizationOutbox); ok {
		outbox.trafficFinalMuCA2.Lock()
		outbox.trafficFinalCA2 = book.monthly
		outbox.trafficFinalMuCA2.Unlock()
	}
	return nil
}
func (book *ca2TrafficLedgers) pendingRowsCA2() []TrafficRow {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	keys, err := book.source.pending.PendingSourceKeys(ctx, time.Now(), 0)
	if err != nil {
		return nil
	}
	out := []TrafficRow{}
	for _, key := range keys {
		snapshot, found, err := book.monthly.Read(ctx, key)
		if err != nil || !found || snapshot.Final {
			continue
		}
		meta, err := trafficMetaCA2(snapshot)
		if err != nil || meta.File {
			continue
		}
		out = append(out, TrafficRow{SessionID: key.ID, MachineID: meta.Machine, Down: snapshot.Fields["down"], Up: snapshot.Fields["up"]})
	}
	return out
}
func (a *App) recordOSSLedgerCA2(owner string, bytes int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	book := a.trafficBook
	work, done, err := a.operationHooks().Admit(ctx, owner)
	if errors.Is(err, ErrWebTokenInvalid) {
		return
	}
	if err != nil {
		a.log.Warn("OSS traffic admission failed", zap.Error(err))
		return
	}
	defer done()
	ctx = work
	snapshot := trafficSnapshotCA2(TrafficUsageRow{Period: ext.CurrentTrafficPeriod(), SessionID: fileTransferSourceKey, AccountID: owner, Down: bytes}, time.Now().UTC(), "ca2:"+uuid.NewString(), true)
	db := trafficDatabaseCA2(a)
	if db == nil {
		if _, err := (&ca2TrafficSettler{book: book}).Checkpoint(ctx, snapshot); err != nil {
			a.log.Warn("OSS traffic ledger failed", zap.Error(err))
		}
		return
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		a.log.Warn("OSS traffic ledger failed", zap.Error(err))
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, err = book.monthly.SettleFinal(ctx, tx, snapshot)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		a.log.Warn("OSS traffic ledger failed", zap.Error(err))
		return
	}
	if err := book.monthly.FinalCommitted(ctx, snapshot); err != nil {
		a.log.Warn("OSS traffic backend acknowledgement failed", zap.Error(err))
	}
	a.recordTrafficSources([]TrafficUsageRow{trafficRowCA2(snapshot, func() ca2TrafficMeta { m, _ := trafficMetaCA2(snapshot); return m }())})
}

// Preserve injectable store contracts. The production pair shares one MySQL
// connection pool; mixed/in-memory implementations retain their existing seam.
func trafficDatabaseCA2(a *App) *sql.DB {
	ledger, ok := a.trafficLedger.(*mysqlTrafficLedger)
	if !ok {
		return nil
	}
	if a.trafficRepo != nil {
		repo, ok := a.trafficRepo.(*mysqlTrafficRepo)
		if !ok || repo.pg.db != ledger.pg.db {
			return nil
		}
	}
	return ledger.pg.db
}

func (a *App) trafficUsageRowsCheckedContextCA2(ctx context.Context, rows []TrafficRow) ([]TrafficUsageRow, error) {
	out := make([]TrafficUsageRow, 0, len(rows))
	period := ext.CurrentTrafficPeriod()
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		owner, _, err := lookupMachineOwner(a.authn, row.MachineID)
		if err != nil {
			return nil, err
		}
		out = append(out, TrafficUsageRow{Period: period, SessionID: row.SessionID, AccountID: owner, MachineID: row.MachineID, Down: row.Down, Up: row.Up})
	}
	return out, nil
}
