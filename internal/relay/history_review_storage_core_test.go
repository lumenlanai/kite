package relay

import (
	"context"
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/relaytest"
)

type historyReviewLedger struct {
	ext.ArchiveStore
	db *sql.DB
}

func (s historyReviewLedger) write(ctx context.Context, key string, present bool) error {
	event, err := storageEventForKey("private", key)
	if err != nil {
		return err
	}
	event.Present = present
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = recordStorageTx(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s historyReviewLedger) Delete(ctx context.Context, key string) error {
	if err := s.ArchiveStore.Delete(ctx, key); err != nil {
		return err
	}
	return s.write(dbpolicytest.FixtureContext(ctx), key, false)
}

func TestReviewPurgeMarksStorageLedgerAbsent(t *testing.T) {
	t.Setenv("KITE_RELAY_DB_POLICY", "strict")
	pg, ctx := historyTestMySQL(t)
	f := newReviewFixture(t)
	store := historyReviewLedger{ArchiveStore: f.a.archiveStore, db: pg.db}
	f.a.archiveStore = store
	f.a.viewReviews.shot.store = f.a.archiveStore
	res := f.ask(t, 1)
	f.capture(t, res.DecisionID, "open", false)
	ready := f.wait(t, res.DecisionID)
	key := ready.Shots[0].ObjectKey
	if err := store.write(ctx, key, true); err != nil {
		t.Fatal(err)
	}
	items := []reviewItemFeedback{{Index: 0, Verdict: "change", Comment: "底部按钮需要留白"}}
	w := relaytest.ServerJSON(t, f.router(reviewAppIdentity()), "", "", http.MethodPost, "/v1/decisions/"+res.DecisionID+"/review/submit",
		map[string]any{"idempotencyKey": "submit", "round": ready.Round, "items": items})
	if w.Code != 200 {
		t.Fatalf("submit %d %s", w.Code, w.Body.String())
	}
	f.clock.Add(int64(8 * 24 * time.Hour))
	f.a.viewReviews.purgeDue(context.Background())
	var present bool
	e := pg.db.QueryRowContext(dbpolicytest.FixtureContext(ctx), `SELECT present FROM storage_inventory WHERE owner='userA' AND object_key=?`, ready.Shots[0].ObjectKey).Scan(&present)
	if e != nil || present {
		t.Fatalf("purge ledger present=%v %v", present, e)
	}
}
