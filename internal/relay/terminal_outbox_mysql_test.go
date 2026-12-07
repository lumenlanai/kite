package relay

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestMysqlTerminalPushOutboxSurvivesRestartAndFencesLease(t *testing.T) {
	dsn := mysqlDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pg, err := OpenMySQL(ctx, dsn, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `TRUNCATE TABLE terminal_push_outbox`); err != nil {
		pg.Close()
		t.Fatal(err)
	}
	repo := newMySQLTerminalPushOutbox(pg)
	now := time.Now().UTC().Truncate(time.Microsecond)
	intent, err := newTerminalPushIntent(sessionDonePushEvent("mysql-owner", "mysql-session", "mysql-done"), now)
	if err != nil {
		pg.Close()
		t.Fatal(err)
	}
	if err := repo.Put(ctx, intent); err != nil {
		pg.Close()
		t.Fatal(err)
	}
	pg.Close() // process boundary: only MySQL now owns the intent.

	pg, err = OpenMySQL(ctx, dsn, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	defer truncateExtra(t, pg, terminalPushTableName)
	restarted := newMySQLTerminalPushOutbox(pg)
	claimed, err := restarted.Claim(ctx, "relay-a:claim-1", now.Add(time.Second), time.Second)
	if err != nil || claimed == nil || claimed.DedupeKey != intent.DedupeKey || claimed.Attempts != 1 {
		t.Fatalf("restart claim=%+v err=%v", claimed, err)
	}
	if other, err := restarted.Claim(ctx, "relay-b:claim-2", now.Add(1500*time.Millisecond), time.Second); err != nil || other != nil {
		t.Fatalf("unexpired claim must fence second relay: %+v err=%v", other, err)
	}
	if err := restarted.Renew(ctx, intent.DedupeKey, claimed.LeaseOwner, now.Add(1500*time.Millisecond), time.Second); err != nil {
		t.Fatal(err)
	}
	if err := restarted.MarkApplied(ctx, intent.DedupeKey, "relay-b:claim-2", now.Add(2*time.Second)); !errors.Is(err, errTerminalPushLease) {
		t.Fatalf("wrong fencing owner must fail, got %v", err)
	}
	if err := restarted.Release(ctx, intent.DedupeKey, claimed.LeaseOwner, "gateway 503", now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if early, err := restarted.Claim(ctx, "relay-b:claim-3", now.Add(4*time.Second), time.Second); err != nil || early != nil {
		t.Fatalf("retry must honor available_at: %+v err=%v", early, err)
	}
	retried, err := restarted.Claim(ctx, "relay-b:claim-3", now.Add(6*time.Second), time.Second)
	if err != nil || retried == nil || retried.Attempts != 2 {
		t.Fatalf("retry claim=%+v err=%v", retried, err)
	}
	if err := restarted.MarkApplied(ctx, intent.DedupeKey, retried.LeaseOwner, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	if pending, err := restarted.PendingCount(ctx); err != nil || pending != 0 {
		t.Fatalf("pending=%d err=%v", pending, err)
	}
	var eventLength int
	if err := pg.db.QueryRowContext(ctx, `SELECT JSON_LENGTH(event) FROM terminal_push_outbox WHERE dedupe_key=?`,
		intent.DedupeKey).Scan(&eventLength); err != nil || eventLength != 0 {
		t.Fatalf("applied push tombstone retained payload: len=%d err=%v", eventLength, err)
	}
	if removed, err := restarted.PruneApplied(ctx, now.Add(7*time.Second), 10); err != nil || removed != 0 {
		t.Fatalf("lifetime push tombstone must not prune: removed=%d err=%v", removed, err)
	}
	if err := restarted.Put(ctx, intent); err != nil {
		t.Fatalf("exact retry must match scrubbed lifetime tombstone: %v", err)
	}
}
