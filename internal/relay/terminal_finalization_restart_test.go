package relay

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
)

// 真机用例整批找回（定）：自 清理前的 terminal_outbox_mysql_test.go 按声明抽回。

// d 造 UTC 零点时刻（窗口边界用）。
func d(y int, m time.Month, day int) time.Time {
	return time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
}

func TestMysqlTerminalFinalizationRestartAppliesTrafficExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		guard  bool
		fenced bool
		want   int64
	}{{"cloud", true, false, 1}, {"cloud-fenced", true, true, 0}, {"solo-fenced", false, true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := relaytest.MySQLDSN(t)
			t.Cleanup(func() { cleanupTerminalOutboxMySQL(t, dsn) })
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			pg, err := OpenMySQL(ctx, dsn, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{
				`CREATE TABLE IF NOT EXISTS terminal_fixture_account_fences(owner_hash VARCHAR(64) PRIMARY KEY)`,
				`TRUNCATE TABLE terminal_session_finalization`,
				`DELETE FROM notification_stream_heads WHERE owner='mysql-finalization-owner'`,
				`DELETE FROM traffic_entries WHERE account_id='mysql-finalization-owner'`,
				`DELETE FROM traffic_monthly WHERE period='2099-01' AND session_id='mysql-finalization-restart'`,
				`DELETE FROM traffic_daily WHERE account_id='mysql-finalization-owner' AND day='2099-01-02'`,
			} {
				if _, err := pg.db.ExecContext(ctx, statement); err != nil {
					pg.Close()
					t.Fatal(err)
				}
			}
			repo := newMySQLTerminalFinalizationOutbox(pg)
			if tc.fenced {
				if _, err := pg.db.ExecContext(ctx, "INSERT INTO terminal_fixture_account_fences(owner_hash) VALUES(?)", ownerHash("mysql-finalization-owner")); err != nil {
					t.Fatal(err)
				}
			}
			activated, err := repo.ActivationTime(ctx)
			if err != nil || activated.IsZero() {
				pg.Close()
				t.Fatalf("activation=%v err=%v", activated, err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			ended := now.Add(-time.Minute)
			sess := Session{ID: "mysql-finalization-restart", MachineID: "mysql-machine", EndedAt: &ended}
			traffic := &terminalTrafficFinalization{Row: ext.TrafficUsageRow{
				Period: "2099-01", SessionID: sess.ID, AccountID: "mysql-finalization-owner",
				MachineID: sess.MachineID, Down: 120, Up: 34,
			}, Day: "2099-01-02", RecordedAt: d(2099, 1, 2).Add(12 * time.Hour)}
			intent, err := newTerminalFinalizationIntent(sess, "daemon_restart", traffic, nil, nil, now)
			if err != nil {
				pg.Close()
				t.Fatal(err)
			}
			put, err := repo.Put(ctx, intent)
			if err != nil || !put.Inserted {
				pg.Close()
				t.Fatalf("put=%+v err=%v", put, err)
			}
			// A later exact daemon result is the same ended incarnation and must not
			// create a second settlement even though its diagnostic payload differs.
			refined, _ := newTerminalFinalizationIntent(sess, "completed", traffic, nil, nil, now.Add(time.Second))
			if put, err := repo.Put(ctx, refined); err != nil || put.Inserted || put.ExistingExact {
				pg.Close()
				t.Fatalf("synthetic refinement put=%+v err=%v", put, err)
			}
			pg.Close()

			pg, err = OpenMySQL(ctx, dsn, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			defer pg.Close()
			restarted := newMySQLTerminalFinalizationOutbox(pg)
			log := NewMysqlNotificationStreamLog(pg).(*mysqlNotificationStreamLog)
			if tc.guard {
				fence := terminalFixtureAccountFence{db: pg.db}
				restarted.fence = fence
				log.fence = fence
			}
			if err := log.RegisterNotificationStream(ctx, "mysql-finalization-owner", now); err != nil {
				t.Fatal(err)
			}
			var heads int64
			if err := pg.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM notification_stream_heads WHERE owner='mysql-finalization-owner'").Scan(&heads); err != nil || heads != tc.want {
				t.Fatalf("notification heads=%d, want %d, err=%v", heads, tc.want, err)
			}
			claimed, err := restarted.Claim(ctx, "relay-a:finalize-1", now.Add(2*time.Second), time.Second)
			if err != nil || claimed == nil || claimed.Key != intent.Key || claimed.Code != "daemon_restart" {
				t.Fatalf("restart claim=%+v err=%v", claimed, err)
			}
			if other, err := restarted.Claim(ctx, "relay-b:finalize-2", now.Add(2500*time.Millisecond), time.Second); err != nil || other != nil {
				t.Fatalf("unexpired finalization lease must fence second relay: %+v err=%v", other, err)
			}
			if err := restarted.ApplyTraffic(ctx, intent.Key, claimed.LeaseOwner, now.Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
			// Re-entering after the SQL committed but before the worker advanced is safe.
			if err := restarted.ApplyTraffic(ctx, intent.Key, claimed.LeaseOwner, now.Add(3500*time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			var down, up int64
			if err := pg.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes_down),0),COALESCE(SUM(bytes_up),0) FROM traffic_monthly
		WHERE period='2099-01' AND session_id='mysql-finalization-restart'`).Scan(&down, &up); err != nil {
				t.Fatal(err)
			}
			if down != tc.want*120 || up != tc.want*34 {
				t.Fatalf("monthly traffic applied more than once: down=%d up=%d", down, up)
			}
			var daily int64
			if err := pg.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM traffic_daily
		WHERE account_id='mysql-finalization-owner' AND day='2099-01-02'`).Scan(&daily); err != nil {
				t.Fatal(err)
			}
			if daily != tc.want*154 {
				t.Fatalf("daily traffic applied more than once: %d", daily)
			}
			var entries, entryBytes int64
			if err := pg.db.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(bytes),0) FROM traffic_entries WHERE account_id='mysql-finalization-owner'").Scan(&entries, &entryBytes); err != nil {
				t.Fatal(err)
			}
			if entries != tc.want || entryBytes != tc.want*154 {
				t.Fatalf("timestamped outbox replay duplicated: %d / %d", entries, entryBytes)
			}
			usage, err := NewMysqlTrafficLedger(pg).UsageInWindow(ctx, "mysql-finalization-owner", d(2099, 1, 2).Add(12*time.Hour), d(2099, 1, 3))
			if err != nil || usage != tc.want*154 {
				t.Fatalf("replayed traffic timestamp drifted: %d %v", usage, err)
			}

			checkTerminalFinalizationTombstone(t, ctx, pg, restarted, intent, claimed.LeaseOwner, now)
		})
	}
}

func cleanupTerminalOutboxMySQL(t *testing.T, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pg, err := OpenMySQL(ctx, dsn, zap.NewNop())
	if err != nil {
		t.Errorf("cleanup open mysql: %v", err)
		return
	}
	defer pg.Close()
	for _, table := range []string{terminalPushTableName, terminalFinalTableName} {
		if _, err := pg.db.ExecContext(ctx, "TRUNCATE TABLE "+table); err != nil {
			t.Errorf("cleanup %s: %v", table, err)
		}
	}
	_, _ = pg.db.ExecContext(ctx, `DELETE FROM traffic_monthly WHERE period='2099-01' AND session_id='mysql-finalization-restart'`)
	_, _ = pg.db.ExecContext(ctx, "DELETE FROM terminal_fixture_account_fences WHERE owner_hash=?", ownerHash("mysql-finalization-owner"))
	_, _ = pg.db.ExecContext(ctx, "DELETE FROM notification_stream_heads WHERE owner='mysql-finalization-owner'")
	_, _ = pg.db.ExecContext(ctx, `DELETE FROM traffic_daily WHERE account_id='mysql-finalization-owner' AND day='2099-01-02'`)
}

type terminalFixtureAccountFence struct {
	openAccountOperations
	db *sql.DB
}

func (f terminalFixtureAccountFence) Fenced(ctx context.Context, owner string) (bool, error) {
	return terminalFixtureAccountFenced(ctx, f.db, owner)
}

func (f terminalFixtureAccountFence) FencedTx(ctx context.Context, tx *sql.Tx, owner string) (bool, error) {
	return terminalFixtureAccountFenced(ctx, tx, owner)
}

func terminalFixtureAccountFenced(ctx context.Context, query ext.QueryRower, owner string) (bool, error) {
	var present bool
	err := query.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM terminal_fixture_account_fences WHERE owner_hash=?)", ownerHash(owner)).Scan(&present)
	return present, err
}
