package relay

import (
	"context"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

func TestAppRunRecoveryPersistsFailures(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	restored := newTestApp()
	restored.appRuns = newAppRunStore(pg.db, cache.NewRegistry(cache.NoopBus(), nil))
	oldAck := time.Now().Add(-25 * time.Hour)
	// Both recovery regressions use the production MySQL store and cloud provider.
	const recoveryOwner = "creator-r53-recovery"
	t.Cleanup(func() { _, _ = pg.db.ExecContext(ctx, "DELETE FROM app_runs WHERE owner=?", recoveryOwner) })
	seed := func(t *testing.T, id, kind, state string, created time.Time, ack *time.Time) {
		t.Helper()
		row := ext.AppRun{Owner: recoveryOwner, RunID: id, QuoteID: id, Kind: kind, State: state,
			Phase: "preparing", CreatedAt: created, TicketExpiresAt: created, CallbackAckAt: ack}
		if ack != nil {
			row.CallbackEnc = []byte("old")
		}
		if err := restored.appRuns.Put(ctx, row, 0); err != nil {
			t.Fatal(err)
		}
	}
	expectFailure := func(t *testing.T, id, code string, earliest time.Time) {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for {
			var correct bool
			if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*)=1 FROM app_runs WHERE id=?
				AND state='failed' AND end_code=? AND finished_at>=? AND revision=2
				AND step=phase AND callback_body->>'$.step'=phase AND callback_body->>'$.endCode'=?`, id, code, earliest, code).Scan(&correct); err != nil {
				t.Fatal(err)
			}
			if correct {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("%s did not persist failed/%s at its recovery deadline", id, code)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	t.Run("expired-detail-read", func(t *testing.T) {
		deadline := time.Now().UTC().Truncate(time.Millisecond).Add(time.Second)
		start := deadline.Add(-10 * time.Minute)
		const id = "recovery-expired-read"
		seed(t, id, "image", "running", start, nil)
		// The startup scan has returned this row, but its budget expires before cloud hydration.
		expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
		restored.resumeRunningAppRun(expired, ext.AppRunKey{Owner: recoveryOwner, ID: id}, "image", start)
		expectFailure(t, id, "timeout", deadline)
	})
	t.Run("malformed-sibling", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		seed(t, "recovery-website", "site", "running", now, nil)
		seed(t, "recovery-overdue", "image", "running", now.Add(-time.Hour), nil)
		seed(t, "recovery-ack", "image", "done", now, &oldAck)
		if _, err := pg.db.ExecContext(ctx, `UPDATE app_runs SET image_keys=JSON_OBJECT('old',1) WHERE id IN ('recovery-overdue','recovery-ack')`); err != nil {
			t.Fatal(err)
		}
		restored.recoverAppRuns()
		expectFailure(t, "recovery-website", "agent_failed", now)
		expectFailure(t, "recovery-overdue", "timeout", now)
		var preserved int
		if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_runs WHERE owner=? AND image_keys->>'$.old'='1'
			AND revision=2 AND (id='recovery-overdue' OR (id='recovery-ack' AND state='done' AND callback_enc IS NULL))`, recoveryOwner).Scan(&preserved); err != nil || preserved != 2 {
			t.Fatalf("malformed rows after recovery: count=%d err=%v", preserved, err)
		}
	})
}
