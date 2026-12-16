package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/cache/ledgerredis"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const usageTestRedisDB = 14

type usageSummaryFixture struct {
	app     *App
	pg      *MySQLStore
	conn    *wsConn
	taskID  string
	firstAt time.Time
}

// These three reports come from daemon's actual usage ledger, delta encoder
// and reliable session.done batch. The load test varies identity and repeats
// the same per-message delta across a ten-minute window.
const usageDaemonReportSamples = `{
  "absolute": {
    "sessionId": "sMember",
    "nativeSessionId": "native",
    "source": "claude.transcript",
    "ledgerEpoch": "7a8947022a06c515de2fdf4af8386477",
    "revision": 1,
    "mode": "absolute",
    "final": false,
    "coverage": "partial",
    "tokens": {
      "input": 17,
      "output": 5,
      "cacheRead": 3,
      "cacheWrite": 2
    },
    "messages": 1,
    "firstAt": "2026-12-11T03:42:53.579Z",
    "lastAt": "2026-12-11T03:42:53.579Z",
    "at": "2026-12-11T03:42:53.579Z"
  },
  "delta": {
    "sessionId": "sMember",
    "nativeSessionId": "native",
    "source": "claude.transcript",
    "ledgerEpoch": "7a8947022a06c515de2fdf4af8386477",
    "prevRevision": 1,
    "revision": 2,
    "mode": "delta",
    "final": false,
    "coverage": "partial",
    "tokens": {
      "input": 17,
      "output": 5,
      "cacheRead": 3,
      "cacheWrite": 2
    },
    "messages": 1,
    "firstAt": "2026-12-11T03:42:53.579Z",
    "lastAt": "2026-12-11T03:43:08.579Z",
    "at": "2026-12-11T03:43:08.579Z"
  },
  "final": {
    "sessionId": "sMember",
    "nativeSessionId": "native",
    "source": "claude.transcript",
    "ledgerEpoch": "7a8947022a06c515de2fdf4af8386477",
    "revision": 41,
    "mode": "absolute",
    "final": true,
    "coverage": "partial",
    "tokens": {
      "input": 680,
      "output": 200,
      "cacheRead": 120,
      "cacheWrite": 80
    },
    "messages": 40,
    "firstAt": "2026-12-11T03:42:53.579Z",
    "lastAt": "2026-12-11T03:52:38.579Z",
    "at": "2026-12-11T03:52:38.623679914Z"
  }
}`

func newUsageSummaryFixture(t *testing.T, outage bool) usageSummaryFixture {
	t.Helper()
	if os.Getenv(mysqlDSNEnv) == "" || os.Getenv("KITE_TEST_REDIS_ADDR") == "" {
		t.Fatal("usage summary integration requires KITE_TEST_DB_DSN and KITE_TEST_REDIS_ADDR")
	}
	addr := os.Getenv("KITE_TEST_REDIS_ADDR")
	if outage {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = listener.Addr().String()
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
	}
	log := zap.NewNop()
	pg, err := OpenMySQL(t.Context(), mysqlDSN(t), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)

	cfg, err := LoadConfig(ext.Edition{Name: "solo"})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Inf.ActionUsageSummary = true
	cfg.Inf.UsageRedisAddr, cfg.Inf.UsageRedisDB = addr, usageTestRedisDB
	app := NewAppWithDeps(cfg, log, AppDeps{
		DB: pg, AgentTasks: NewMysqlAgentTaskStore(pg), ActionDossier: NewMysqlActionDossierStore(pg),
		TerminalInbox: NewMysqlTerminalEventInbox(pg),
	})
	_ = newRelaySchedule(app, nil)
	app.terminalInboxReady = true
	// Only one outstanding delta at a time so the harness can observe when
	// dispatch's real worker is finished before delivering the next revision.
	app.terminalInboxIngress = make(chan struct{}, 1)
	if app.usageRedis.Healthy() == outage {
		t.Fatalf("Redis health %v with outage=%v", app.usageRedis.Healthy(), outage)
	}
	if !outage {
		t.Cleanup(func() {
			if err := app.usageRedis.PurgeOwner(context.Background(), "userA"); err != nil {
				t.Errorf("remove usage fixture from Redis: %v", err)
			}
		})
	}

	conn := seedOwnedMachine(app, "userA", "m1", "")
	conn.eventAckCap = true
	codename := fmt.Sprintf("UTK%09d", time.Now().UnixNano()%1_000_000_000)
	taskID := seedCodenameTask(t, app, codename)
	firstAt := time.Now().UTC().Truncate(time.Millisecond).Add(-10 * time.Minute)
	fixtureCtx := dbpolicytest.FixtureContext(t.Context())
	if _, err := pg.db.ExecContext(fixtureCtx, "UPDATE agent_tasks SET created_at=? WHERE id=?", firstAt.Add(-time.Second), taskID); err != nil {
		t.Fatal(err)
	}
	app.invalidateTaskCA2(taskID)
	return usageSummaryFixture{app: app, pg: pg, conn: conn, taskID: taskID, firstAt: firstAt}
}

func (f usageSummaryFixture) report(t *testing.T, kind, sid, native string, messages, revision int) wire.SessionUsageReport {
	t.Helper()
	var samples map[string]wire.SessionUsageReport
	if err := json.Unmarshal([]byte(usageDaemonReportSamples), &samples); err != nil {
		t.Fatal(err)
	}
	v, ok := samples[kind]
	if !ok {
		t.Fatalf("missing daemon report sample %q", kind)
	}
	v.SessionID, v.NativeSessionID, v.LedgerEpoch = sid, native, "epoch-"+native
	v.Revision = uint64(revision)
	v.FirstAt = f.firstAt
	v.LastAt = f.firstAt.Add(time.Duration(messages-1) * 15 * time.Second)
	v.At = v.LastAt
	switch kind {
	case "delta":
		v.PrevRevision = v.Revision - 1
	case "absolute":
		v.Tokens.Input *= int64(messages)
		v.Tokens.Output *= int64(messages)
		v.Tokens.CacheRead *= int64(messages)
		v.Tokens.CacheWrite *= int64(messages)
		v.Messages *= int64(messages)
	}
	return v
}

func (f usageSummaryFixture) delta(t *testing.T, v wire.SessionUsageReport) {
	t.Helper()
	frame := mustFrame(t, wire.TypeSessionUsageDelta, v)
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if handled, keep := f.app.dispatchUsageDeltaUS("m1", f.conn, data); !handled || !keep {
		t.Fatalf("delta ingress handled=%v keep=%v", handled, keep)
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(200 * time.Microsecond)
	defer tick.Stop()
	for len(f.app.terminalInboxIngress) > 0 {
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("delta worker did not drain at revision %d", v.Revision)
		}
	}
}

func (f usageSummaryFixture) reliable(t *testing.T, frame wire.Frame) wire.DaemonEventAck {
	t.Helper()
	if !f.app.acceptReliableTerminalFrame("m1", f.conn, frame) {
		t.Fatalf("reliable ingress closed on %s", frame.Type)
	}
	frames := collectDaemonFrames(f.conn)
	for _, reply := range frames {
		var ack wire.DaemonEventAck
		if reply.Type == wire.TypeDaemonEventAck && reply.Decode(&ack) == nil && ack.DeliveryID == frame.DeliveryID {
			if !ack.IsAccepted() {
				t.Fatalf("delivery %s rejected: %+v", frame.DeliveryID, ack)
			}
			return ack
		}
	}
	t.Fatalf("missing ACK for %s: %+v", frame.DeliveryID, frames)
	return wire.DaemonEventAck{}
}

func (f usageSummaryFixture) summary(t *testing.T, sid, native string, messages, revision int, seq int64) wire.Frame {
	t.Helper()
	v := f.report(t, "final", sid, native, messages, revision)
	if messages != 40 {
		absolute := f.report(t, "absolute", sid, native, messages, revision)
		v.Tokens, v.Messages = absolute.Tokens, absolute.Messages
	}
	return reliableFrame(t, wire.TypeSessionUsageSummary, v, f.taskID+"-"+native, seq)
}

func (f usageSummaryFixture) ledgerKey(native string) cache.LedgerKey {
	return usageLedgerKeyUS(actionUsageSummaryKeyUS{Owner: "userA", TaskID: f.taskID, MachineID: "m1", NativeSessionID: native})
}

func (f usageSummaryFixture) redisSnapshot(t *testing.T, native string, revision uint64, input int64) {
	t.Helper()
	v, found, err := f.app.usageRedis.Read(t.Context(), f.ledgerKey(native))
	if err != nil || !found || v.Rev != revision || v.Fields["input"] != input ||
		v.Fields["output"] != input/17*5 || v.Fields["cache_read"] != input/17*3 ||
		v.Fields["cache_write"] != input/17*2 || v.Fields["messages"] != input/17 {
		t.Fatalf("Redis key %s revision %d input %d: snapshot=%+v, found=%v, err=%v", native, revision, input, v, found, err)
	}
}

func (f usageSummaryFixture) sqlCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.pg.db.QueryRowContext(dbpolicytest.FixtureContext(t.Context()), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f usageSummaryFixture) summaryCount(t *testing.T) int {
	t.Helper()
	return f.sqlCount(t, "SELECT COUNT(*) FROM action_usage_summaries WHERE task_id=?", f.taskID)
}

func (f usageSummaryFixture) legacyCount(t *testing.T) int {
	t.Helper()
	return f.sqlCount(t, "SELECT COUNT(*) FROM agent_task_work_records WHERE task_id=? AND kind='usage'", f.taskID)
}

func (f usageSummaryFixture) checkpoint(t *testing.T) {
	t.Helper()
	// Register the production checkpoint on its own registry, then drive
	// its synchronous runner via Close with the normal scheduler source.
	// A test can run several rounds without starting unrelated job clocks.
	checkpoint := &App{
		infCLState: infCLState{cache: cache.NewRegistry(cache.NoopBus(), relayCacheObserver{})},
		infUSState: infUSState{usageBackend: f.app.usageBackend, usageRedis: f.app.usageRedis, usageSettler: f.app.usageSettler},
	}
	for _, entry := range scheduleRegistry.items {
		if entry.lane == "us" && entry.group != nil {
			entry.group(checkpoint, schedule.New(nil))
		}
	}
	if checkpoint.usageLedger == nil {
		t.Fatal("usage checkpoint registration missing")
	}
	ctx := schedule.WithSource(t.Context(), schedule.TaskSource(usageCheckpointNameUS))
	if err := checkpoint.cache.Close(ctx); err != nil {
		t.Fatalf("usage checkpoint: %v", err)
	}
}

func (f usageSummaryFixture) assertSQL(t *testing.T, native string, version, revision uint64, final bool, want wire.UsageTokens) {
	t.Helper()
	row, found, err := f.app.usageSettler.store.load(dbpolicytest.FixtureContext(t.Context()), actionUsageSummaryKeyUS{
		Owner: "userA", TaskID: f.taskID, MachineID: "m1", NativeSessionID: native,
	})
	got, valid := usageSummaryTotalUS(row)
	if err != nil || !found || !valid || row.Version != version || got.Revision != revision || got.Final != final || got.Tokens != want {
		t.Fatalf("SQL %s: version=%d segment=%+v found=%v valid=%v err=%v, want version=%d rev=%d final=%v tokens=%+v",
			native, row.Version, got, found, valid, err, version, revision, final, want)
	}
}

func (f usageSummaryFixture) assertRetro(t *testing.T, want wire.Usage) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"actionId": f.taskID})
	if err != nil {
		t.Fatal(err)
	}
	caller := agentCredential{ID: "usage-fixture", Owner: "userA", Scopes: agentScopes}
	raw, err := f.app.agentToolCall(t.Context(), caller, sessiontools.GetActionRetroFacts, args)
	if err != nil {
		t.Fatal(err)
	}
	retro := raw.(actionRetroFacts)
	if retro.Usage == nil || *retro.Usage != want || retro.NativeFactsCount != 1 {
		t.Fatalf("retro totals: usage=%+v nativeFacts=%d, want %+v", retro.Usage, retro.NativeFactsCount, want)
	}
	for _, member := range retro.Members {
		if member.SessionID == "sMember" {
			if member.Usage == nil || *member.Usage != want || member.UsageAsOf == nil || member.UsageStatus != "已上报部分原生事实" {
				t.Fatalf("retro member usage: %+v", member)
			}
			return
		}
	}
	t.Fatalf("missing sMember in retro: %+v", retro.Members)
}

func TestUsageDeltaAccumulatesInRedisWithoutSQLWrites(t *testing.T) {
	t.Setenv("KITE_RELAY_ACTION_USAGE_TELEMETRY", "on")
	f := newUsageSummaryFixture(t, false)
	const sessions = 30
	for i := range sessions {
		sid := fmt.Sprintf("%s-%02d", f.taskID, i)
		seedTUISession(t, f.app, "m1", sid, "claude-code")
		sessionMutationOK(f.app.sessions.SetTask(sid, f.taskID, taskRoleMember))
		native := fmt.Sprintf("native-%02d", i)
		f.delta(t, f.report(t, "absolute", sid, native, 1, 1))
		for n := 2; n <= 40; n++ {
			kind := "delta"
			if i == 0 {
				switch n {
				case 37:
					continue
				case 39:
					kind = "absolute" // Daemon repairs the missing revision with an absolute snapshot.
				}
			}
			report := f.report(t, kind, sid, native, n, n)
			f.delta(t, report)
			if i == 0 && n == 2 {
				f.delta(t, report)
				f.redisSnapshot(t, native, 2, 34)
			}
			if i == 0 && n == 38 {
				f.redisSnapshot(t, native, 36, 612)
			}
		}
		f.redisSnapshot(t, native, 40, 680)
	}
	resyncs := collectDaemonFrames(f.conn)
	var request wire.SessionUsageResync
	if len(resyncs) != 1 || resyncs[0].Type != wire.TypeSessionUsageResync || resyncs[0].Decode(&request) != nil ||
		request.NativeSessionID != "native-00" {
		t.Fatalf("expected one resync for the revision-37 gap, got %+v", resyncs)
	}
	f.checkpoint(t)
	if n := f.summaryCount(t); n != 0 {
		t.Fatalf("incremental stage wrote %d SQL summary rows", n)
	}
	if n := f.sqlCount(t, "SELECT COUNT(*) FROM terminal_event_inbox WHERE session_id LIKE ?", f.taskID+"-%"); n != 0 {
		t.Fatalf("incremental stage wrote %d inbox rows", n)
	}
	if n := f.legacyCount(t); n != 0 {
		t.Fatalf("incremental stage wrote %d legacy usage rows", n)
	}

	for i := range sessions {
		sid := fmt.Sprintf("%s-%02d", f.taskID, i)
		native := fmt.Sprintf("native-%02d", i)
		f.reliable(t, f.summary(t, sid, native, 40, 41, 1))
	}
	f.checkpoint(t)
	if n := f.summaryCount(t); n != sessions {
		t.Fatalf("final stage wrote %d rows, want %d", n, sessions)
	}
	for i := range sessions {
		f.assertSQL(t, fmt.Sprintf("native-%02d", i), 1, 41, true,
			wire.UsageTokens{Input: 680, Output: 200, CacheRead: 120, CacheWrite: 80})
	}

	f.app.cfg.Inf.ActionUsageSummary = false
	cost := 0.5
	f.app.handleSessionTelemetry("m1", mustFrame(t, wire.TypeSessionUsage, wire.SessionUsage{
		SessionID: "sMember", NativeSessionID: "legacy-live", EventID: "status", Kind: "cost",
		Source: "claude.statusline", EstimatedUSD: &cost, At: time.Now().UTC(),
	}))
	if n := f.legacyCount(t); n != 0 {
		t.Fatalf("retired KITE_RELAY_ACTION_USAGE_TELEMETRY wrote %d legacy rows", n)
	}
}

func TestUsageFinalSummarySettlesOnceThroughReliableIngress(t *testing.T) {
	f := newUsageSummaryFixture(t, false)
	summary := f.summary(t, "sMember", "native-final", 40, 41, 1)
	firstAck := f.reliable(t, summary)
	conflict := f.summary(t, "sMember", "native-final", 39, 41, 1)
	if !f.app.acceptReliableTerminalFrame("m1", f.conn, conflict) {
		t.Fatal("usage summary conflict closed the connection")
	}
	var conflictAck wire.DaemonEventAck
	for _, reply := range collectDaemonFrames(f.conn) {
		if reply.Type == wire.TypeDaemonEventAck && reply.Decode(&conflictAck) == nil && conflictAck.DeliveryID == conflict.DeliveryID {
			break
		}
	}
	if conflictAck.DeliveryID != conflict.DeliveryID || conflictAck.IsAccepted() || conflictAck.Reason != "usage_conflict" {
		t.Fatalf("usage conflict ACK = %+v", conflictAck)
	}
	// C-F1.6：payload 解不开但带 deliveryId 的 summary 用自己的 NACK 结掉，不关整机连接。
	bad := reliableFrame(t, wire.TypeSessionUsageSummary, "not-a-report", f.taskID+"-bad", 3)
	if !f.app.acceptReliableTerminalFrame("m1", f.conn, bad) {
		t.Fatal("undecodable usage summary closed the connection")
	}
	var badAck wire.DaemonEventAck
	for _, reply := range collectDaemonFrames(f.conn) {
		if reply.Type == wire.TypeDaemonEventAck && reply.Decode(&badAck) == nil && badAck.DeliveryID == bad.DeliveryID {
			break
		}
	}
	if badAck.DeliveryID != bad.DeliveryID || badAck.IsAccepted() || badAck.Reason != "delivery_conflict" {
		t.Fatalf("undecodable usage summary ACK = %+v", badAck)
	}
	done := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "sMember", Code: "ok"}, f.taskID+"-done", 2)
	f.reliable(t, done)

	want := wire.UsageTokens{Input: 680, Output: 200, CacheRead: 120, CacheWrite: 80}
	f.assertSQL(t, "native-final", 1, 41, true, want)
	replayAck := f.reliable(t, summary)
	if firstAck.IsAccepted() != replayAck.IsAccepted() || firstAck.Reason != replayAck.Reason {
		t.Fatalf("first ACK %+v differs from replay %+v", firstAck, replayAck)
	}
	f.assertSQL(t, "native-final", 1, 41, true, want)
	if n := f.app.drainTerminalEventInbox(t.Context(), 16); n == 0 {
		t.Fatal("session.done did not reach the inbox worker")
	}
	if session, found := f.app.sessions.Get("sMember"); !found || session.EndedAt == nil {
		t.Fatalf("session.done was not applied: found=%v, phase=%s", found, session.Phase)
	}

	legacy := &actionUsageFact{SessionID: "sMember", MachineID: "m1", LaneKey: "J", Event: wire.SessionUsage{
		SessionID: "sMember", NativeSessionID: "native-final", EventID: "old-message", Source: "claude.transcript",
		Kind: "message", At: f.firstAt, Usage: &wire.Usage{InputTokens: 107, OutputTokens: 19},
	}}
	if _, err := f.app.dossier.UpdateActionTelemetry(t.Context(), ActionTelemetryWrite{
		Owner: "userA", TaskID: f.taskID, Kind: "usage", ID: "legacy-usage", Usage: legacy, Now: f.firstAt,
	}); err != nil {
		t.Fatal(err)
	}
	if n := f.legacyCount(t); n != 1 {
		t.Fatalf("legacy overlap fixture wrote %d rows, want 1", n)
	}
	f.assertRetro(t, wire.Usage{InputTokens: 680, OutputTokens: 200, CacheReadTokens: 120, CacheCreationTokens: 80})
	expected := map[string]wire.Usage{}
	for _, sample := range []struct {
		vendor, source string
		tokens         wire.UsageTokens
	}{
		{"codex", "codex.rollout", wire.UsageTokens{Input: 80, Output: 50, CacheRead: 20}},
		{"deepseek-harness", "daemon.turn", wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500, CacheWrite: 500}},
	} {
		id := "retro-" + sample.vendor
		seedTUISession(t, f.app, "m1", id, sample.vendor)
		sessionMutationOK(f.app.sessions.SetTask(id, f.taskID, taskRoleMember))
		report := f.report(t, "final", id, id, 1, 1)
		report.Source, report.Tokens, report.Messages = sample.source, sample.tokens, 1
		frame := reliableFrame(t, wire.TypeSessionUsageSummary, report, f.taskID+"-"+id, 1)
		f.reliable(t, frame)
		f.reliable(t, frame)
		expected[id] = wire.Usage{InputTokens: sample.tokens.Input, OutputTokens: sample.tokens.Output,
			CacheReadTokens: sample.tokens.CacheRead, CacheCreationTokens: sample.tokens.CacheWrite}
	}
	args, _ := json.Marshal(map[string]string{"actionId": f.taskID})
	raw, err := f.app.agentToolCall(t.Context(), localSessionAgent("userA", "sLead"), sessiontools.GetActionRetroFacts, args)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range raw.(actionRetroFacts).Members {
		if want, ok := expected[member.SessionID]; ok {
			if member.Usage == nil || *member.Usage != want || member.EstimatedUSD != nil {
				t.Fatalf("member native usage: %+v", member)
			}
			delete(expected, member.SessionID)
		}
	}
	if len(expected) != 0 {
		t.Fatalf("members missing from retro: %v", expected)
	}
}

func TestUsageCheckpointWaitsFiftyMinutesAndNeverRegresses(t *testing.T) {
	f := newUsageSummaryFixture(t, false)
	f.delta(t, f.report(t, "absolute", "sMember", "native-checkpoint", 1, 1))
	f.delta(t, f.report(t, "delta", "sMember", "native-checkpoint", 2, 2))
	f.checkpoint(t)
	if count := f.summaryCount(t); count != 0 {
		t.Fatalf("fresh Redis key wrote %d SQL rows", count)
	}

	client := redis.NewClient(&redis.Options{Addr: f.app.cfg.Inf.UsageRedisAddr, DB: usageTestRedisDB})
	t.Cleanup(func() { _ = client.Close() })
	dirty := ledgerredis.Prefix + "dirty"
	keys, err := client.ZRange(t.Context(), dirty, 0, -1).Result()
	if err != nil || len(keys) != 1 {
		t.Fatalf("expected one dirty key: %v, %v", keys, err)
	}
	aged := redis.Z{Score: float64(time.Now().Add(-51 * time.Minute).UnixMilli()), Member: keys[0]}
	if err := client.ZAdd(t.Context(), dirty, aged).Err(); err != nil {
		t.Fatal(err)
	}
	f.checkpoint(t)
	want := wire.UsageTokens{Input: 34, Output: 10, CacheRead: 6, CacheWrite: 4}
	if count := f.summaryCount(t); count != 1 {
		t.Fatalf("aged Redis key wrote %d SQL rows, want 1", count)
	}
	f.assertSQL(t, "native-checkpoint", 1, 2, false, want)

	if err := client.HSet(t.Context(), keys[0], "rev", "1", "sr", "0", "fl", "0",
		"f:input", "17", "f:output", "5", "f:cache_read", "3", "f:cache_write", "2", "f:messages", "1").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(t.Context(), dirty, aged).Err(); err != nil {
		t.Fatal(err)
	}
	f.checkpoint(t)
	f.assertSQL(t, "native-checkpoint", 1, 2, false, want)
}

func TestUsageSurvivesRedisOutage(t *testing.T) {
	t.Run("reported zero cost without tokens", func(t *testing.T) {
		f := newUsageSummaryFixture(t, true)
		cost := &actionUsageFact{SessionID: "sMember", MachineID: "m1", LaneKey: "J", Event: wire.SessionUsage{
			SessionID: "sMember", NativeSessionID: "cost-only", EventID: "cost", Source: "claude.statusline",
			Kind: "cost", At: f.firstAt, EstimatedUSD: new(float64),
		}}
		if _, err := f.app.dossier.UpdateActionTelemetry(t.Context(), ActionTelemetryWrite{
			Owner: "userA", TaskID: f.taskID, Kind: "usage", ID: "cost-only", Usage: cost, Now: f.firstAt,
		}); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(map[string]string{"actionId": f.taskID})
		caller := agentCredential{ID: "usage-fixture", Owner: "userA", Scopes: agentScopes}
		raw, err := f.app.agentToolCall(t.Context(), caller, sessiontools.GetActionRetroFacts, args)
		if err != nil {
			t.Fatal(err)
		}
		retro := raw.(actionRetroFacts)
		if retro.Usage != nil || retro.EstimatedUSD == nil || *retro.EstimatedUSD != 0 || retro.UsageStatus != "已上报部分原生事实" {
			t.Fatalf("retro totals: tokens=%v cost=%v status=%s", retro.Usage, retro.EstimatedUSD, retro.UsageStatus)
		}
		for _, member := range retro.Members {
			if member.SessionID == "sMember" && member.Usage == nil && member.EstimatedUSD != nil &&
				*member.EstimatedUSD == 0 && member.UsageAsOf != nil && member.UsageAsOf.Equal(f.firstAt) &&
				member.UsageStatus == "已上报部分原生事实" {
				return
			}
		}
		t.Fatalf("missing cost-only member: %+v", retro.Members)
	})

	f := newUsageSummaryFixture(t, true)
	f.reliable(t, f.summary(t, "sMember", "native-outage", 40, 41, 1))
	f.assertSQL(t, "native-outage", 1, 41, true, wire.UsageTokens{Input: 680, Output: 200, CacheRead: 120, CacheWrite: 80})
	f.assertRetro(t, wire.Usage{InputTokens: 680, OutputTokens: 200, CacheReadTokens: 120, CacheCreationTokens: 80})
}
