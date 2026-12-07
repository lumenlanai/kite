package relay

import (
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
)

func TestTerminalPushBacklogWithoutGateway(t *testing.T) {
	if testMySQLConfigured() {
		pg, ctx := historyTestMySQL(t)
		relaytest.Truncate(t, pg.db, terminalPushTableName)
		t.Cleanup(func() { relaytest.Truncate(t, pg.db, terminalPushTableName) })
		restarted := newMySQLTerminalPushOutbox(pg)
		now := time.Now().UTC().Truncate(time.Microsecond)
		// 团队版没有推送网关（rc5 P34）：新意图不入队；升级前积压的意图认领一次即结案，不再重试。
		backlog, err := newTerminalPushIntent(sessionDonePushEvent("team-owner", "team-session", "team-backlog"), now)
		if err != nil {
			t.Fatal(err)
		}
		if err := restarted.Put(ctx, backlog); err != nil {
			t.Fatal(err)
		}
		team := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{DB: pg, Plugins: []ext.RelayPlugin{}})
		team.terminalPushOutbox = restarted
		if err := team.enqueueTerminalPush(ctx, sessionDonePushEvent("team-owner", "team-session", "team-new"), now); err != nil {
			t.Fatal(err)
		}
		if pending, err := restarted.PendingCount(ctx); err != nil || pending != 1 {
			t.Fatalf("team edition enqueued a push it can never deliver: pending=%d err=%v", pending, err)
		}
		if processed := team.drainTerminalPushOutbox(ctx, 10); processed != 1 {
			t.Fatalf("team backlog drained %d intents, want 1", processed)
		}
		if pending, err := restarted.PendingCount(ctx); err != nil || pending != 0 {
			t.Fatalf("team backlog stays queued for retry: pending=%d err=%v", pending, err)
		}
	}
}
