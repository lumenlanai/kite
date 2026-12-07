package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

func (r *mysqlTerminalFinalizationOutbox) finalLedgerCA2() (*cache.Ledger, error) {
	r.trafficFinalMuCA2.Lock()
	defer r.trafficFinalMuCA2.Unlock()
	if r.trafficFinalCA2 != nil {
		return r.trafficFinalCA2, nil
	}
	ledger, err := cache.NewLedger(cache.NewRegistry(nil, nil), schedule.New(nil), cache.LedgerSpec{Name: "ca2.traffic.final.standalone", Table: "traffic_monthly", Mode: cache.Additive, Checkpoint: time.Minute, ReplicaTTL: 30 * time.Second, ReadTimeout: 50 * time.Millisecond, WriteTimeout: 100 * time.Millisecond, LossNote: "Standalone finalization writes directly in the caller transaction; it has no additive buffer."}, newMemoryLedgerCA2("ca2.traffic.final.standalone"), &ca2TrafficSettler{db: r.pg.db})
	if err == nil {
		r.trafficFinalCA2 = ledger
	}
	return ledger, err
}
func (r *mysqlTerminalFinalizationOutbox) writeFinalTrafficCA2(ctx context.Context, tx *sql.Tx, key string, traffic terminalTrafficFinalization) (func(context.Context) error, error) {
	ledger, err := r.finalLedgerCA2()
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(key))
	snapshot := trafficSnapshotCA2(traffic.Row, traffic.RecordedAt, "final:"+hex.EncodeToString(digest[:24]), false)
	if traffic.RecordedAt.IsZero() {
		meta, _ := trafficMetaCA2(snapshot)
		meta.Day = traffic.Day
		meta.Legacy = true
		scope, _ := json.Marshal(meta)
		snapshot.Key.Scope = string(scope)
	}
	if _, err := ledger.SettleFinal(ctx, tx, snapshot); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error { return ledger.FinalCommitted(ctx, snapshot) }, nil
}
func (r *mysqlTerminalFinalizationOutbox) commitFinalTrafficCA2(ctx context.Context, tx *sql.Tx, after func(context.Context) error) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if after != nil {
		if err := after(ctx); err != nil && r.pg.log != nil {
			r.pg.log.Warn("traffic final backend acknowledgement failed", zap.Error(err))
		}
	}
	return nil
}
