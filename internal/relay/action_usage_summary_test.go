package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/usageprice"
	"github.com/lumenlanai/kite/kit/agenttext"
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
	// 价目估算的预期按官方价目页（2026-12-18）的单价手算，单位美元 / 百万 token：
	// gpt-6.2-sol 输入 2、缓存读 0.10、输出 10；deepseek-flash（高峰）未命中 0.30、命中 0.006、输出 1.20。
	priced := map[string]float64{
		"retro-codex":         (80*2 + 20*0.10 + 50*10) / 1e6,
		"retro-dsh-projcache": (20000*0.30 + 1500*0.006 + 2090*1.20) / 1e6,
		// 旧写法的数组模型名：换算后按 deepseek-flash 的非高峰价 0.15 / 0.003 / 0.60 计。
		"retro-dsh-array": (20000*0.15 + 1500*0.003 + 2090*0.60) / 1e6,
	}
	for _, sample := range []struct {
		id, vendor, source string
		tokens             wire.UsageTokens
		models             []wire.UsageModelTotal
	}{
		{"retro-codex", "codex", "codex.rollout", wire.UsageTokens{Input: 80, Output: 50, CacheRead: 20},
			[]wire.UsageModelTotal{{Model: "gpt-6.2-sol", Tokens: wire.UsageTokens{Input: 80, Output: 50, CacheRead: 20}, Calls: 1}}},
		{"retro-deepseek-harness", "deepseek-harness", "daemon.turn", wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500, CacheWrite: 500}, nil},
		{"retro-dsh-projcache", "deepseek-harness", wire.UsageSourceDSHProjCache, wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500},
			[]wire.UsageModelTotal{{Model: "deepseek-official/deepseek-flash", Tokens: wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500}}}},
		{"retro-dsh-array", "deepseek-harness", wire.UsageSourceDSHProjCache, wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500},
			[]wire.UsageModelTotal{{Model: `["deepseek-official","deepseek-flash"]@offpeak`, Tokens: wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500}}}},
	} {
		id := sample.id
		seedTUISession(t, f.app, "m1", id, sample.vendor)
		sessionMutationOK(f.app.sessions.SetTask(id, f.taskID, taskRoleMember))
		report := f.report(t, "final", id, id, 1, 1)
		report.Source, report.Tokens, report.Messages, report.Models = sample.source, sample.tokens, 1, sample.models
		frame := reliableFrame(t, wire.TypeSessionUsageSummary, report, f.taskID+"-"+id, 1)
		f.reliable(t, frame)
		f.reliable(t, frame)
		expected[id] = wire.Usage{InputTokens: sample.tokens.Input, OutputTokens: sample.tokens.Output,
			CacheReadTokens: sample.tokens.CacheRead, CacheCreationTokens: sample.tokens.CacheWrite}
		if sample.models != nil {
			row, found, err := f.app.usageSettler.store.load(dbpolicytest.FixtureContext(t.Context()), actionUsageSummaryKeyUS{
				Owner: "userA", TaskID: f.taskID, MachineID: "m1", NativeSessionID: id,
			})
			want := sample.models
			if key, converted := map[string]string{"retro-codex": "openai/gpt-6.2-sol", "retro-dsh-array": "deepseek-official/deepseek-flash@offpeak"}[id]; converted { // 旧 daemon 的原生写法与旧数组写法入账时已换成键
				want = []wire.UsageModelTotal{{Model: key, Tokens: sample.models[0].Tokens, Calls: sample.models[0].Calls}}
			}
			if err != nil || !found || len(row.Segments) != 1 || !reflect.DeepEqual(row.Segments[0].Models, want) {
				t.Fatalf("%s: models not settled: %+v found=%v err=%v", id, row.Segments, found, err)
			}
		}
	}
	args, _ := json.Marshal(map[string]string{"actionId": f.taskID})
	raw, err := f.app.agentToolCall(t.Context(), localSessionAgent("userA", "sLead"), sessiontools.GetActionRetroFacts, args)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range raw.(actionRetroFacts).Members {
		if want, ok := expected[member.SessionID]; ok {
			if member.Usage == nil || *member.Usage != want || member.EstimatedUSD != nil || member.PriceEstimate == nil {
				t.Fatalf("member native usage: %+v", member)
			}
			if usd, ok := priced[member.SessionID]; ok {
				if !member.PriceEstimate.Priced || math.Abs(member.PriceEstimate.USD-usd) > 1e-12 || len(member.PriceEstimate.Unpriced) != 0 {
					t.Fatalf("%s price estimate %+v, want %v", member.SessionID, member.PriceEstimate, usd)
				}
			} else if member.PriceEstimate.Priced || len(member.PriceEstimate.Unpriced) != 1 {
				// 没有模型名的用量：花费未知，列为无价目，不当零。
				t.Fatalf("%s without a model must be unpriced: %+v", member.SessionID, member.PriceEstimate)
			}
			switch member.SessionID {
			case "retro-codex":
				if len(member.Models) != 1 || member.Models[0].Model != "openai/gpt-6.2-sol" || member.Models[0].PriceTierLabel != "" {
					t.Fatalf("retro codex model fields: %+v", member.Models)
				}
			case "retro-dsh-array":
				if len(member.Models) != 1 || member.Models[0].Model != "deepseek-official/deepseek-flash" || member.Models[0].PriceTierLabel != "低谷时段" {
					t.Fatalf("retro offpeak model fields: %+v", member.Models)
				}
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

	// 会话收尾时还在跑的成员：汇总在会话结束之后才到，但用量开始于结束之前，照收（此前整份丢弃）。
	if _, err := f.pg.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "UPDATE agent_tasks SET ended_at=?, history_at=? WHERE id=?", f.firstAt.Add(time.Minute), f.firstAt.Add(time.Minute), f.taskID); err != nil {
		t.Fatal(err)
	}
	f.app.invalidateTaskCA2(f.taskID)
	late := f.taskID + "-late" // 自己的会话：送达序号不和别的用例共用的 sMember 撞
	seedTUISession(t, f.app, "m1", late, "codex")
	sessionMutationOK(f.app.sessions.SetTask(late, f.taskID, taskRoleMember))
	f.reliable(t, f.summary(t, late, "native-late", 40, 41, 1))
	f.assertSQL(t, "native-late", 1, 41, true, wire.UsageTokens{Input: 680, Output: 200, CacheRead: 120, CacheWrite: 80})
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

// 跨会话看花费：用户凭据与不在会话里的对话看全部会话，在会话里的对话只看自己所在的那一个；
// 金额按测试里写死的官方单价手算（gpt-6.2-sol 输入 2、输出 10；claude-sonnet-5-5 输入 2、缓存读 0.10、
// 缓存写 2.5；美元 / 百万 token，2026-12-18 核对），没有价目的模型列出来、不当零。
func TestUsageReportAcrossSessionsByOwner(t *testing.T) {
	f := newUsageSummaryFixture(t, false)
	taskA := f.taskID
	taskB := seedCodenameTask(t, f.app, fmt.Sprintf("UTB%09d", time.Now().UnixNano()%1_000_000_000))
	if _, err := f.pg.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "UPDATE agent_tasks SET created_at=? WHERE id=?", f.firstAt.Add(-time.Second), taskB); err != nil {
		t.Fatal(err)
	}
	f.app.invalidateTaskCA2(taskB)
	taskC := seedCodenameTask(t, f.app, fmt.Sprintf("UTC%09d", time.Now().UnixNano()%1_000_000_000))
	if _, err := f.pg.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "UPDATE agent_tasks SET created_at=? WHERE id=?", f.firstAt.Add(-time.Second), taskC); err != nil {
		t.Fatal(err)
	}
	f.app.invalidateTaskCA2(taskC)
	own := taskA + "-" // 会话名带本用例的会话编号，送达序号不和别的用例撞
	half := 0.5
	for _, sample := range []struct {
		id, vendor, task, source string
		model                    wire.UsageModelTotal
		cliUSD                   *float64
	}{
		{own + "uA1", "codex", taskA, "codex.rollout", wire.UsageModelTotal{Model: "gpt-6.2-sol", Tokens: wire.UsageTokens{Input: 1_000_000, Output: 100_000}, Calls: 2}, nil},
		{own + "uA2", "opencode", taskA, wire.UsageSourceOpenCodePlugin, wire.UsageModelTotal{Model: "opencode/mystery-model", Tokens: wire.UsageTokens{Input: 500, Output: 10}, Calls: 1, CLIUSD: &half}, &half},
		{own + "uB1", "claude-code", taskB, "claude.transcript", wire.UsageModelTotal{Model: "claude-sonnet-5-5", Tokens: wire.UsageTokens{Input: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000}, Calls: 3}, nil},
		// DSH 成员上报的是 ["供应方","模型"] 数组写法：非高峰带 @offpeak；缓存写非零的一桶 deepseek-flash 没有缓存写价，整桶无价目。
		{own + "uC1", "deepseek-harness", taskC, wire.UsageSourceDSHProjCache, wire.UsageModelTotal{Model: `["deepseek-official","deepseek-flash"]@offpeak`, Tokens: wire.UsageTokens{Input: 1_000_000, CacheRead: 1_000_000, Output: 1_000_000}, Calls: 1}, nil},
		{own + "uC2", "deepseek-harness", taskC, wire.UsageSourceDSHProjCache, wire.UsageModelTotal{Model: `["deepseek-official","deepseek-flash"]`, Tokens: wire.UsageTokens{Input: 1_000_000, CacheWrite: 1_000_000}, Calls: 1}, nil},
		// 升级前后分别写入：这条会话已存的桶里，p/m 写法一桶（本行）加数组写法一桶（下面直接写进已存的 segments_json），读出换算后是同一个名字。
		{own + "uC3", "deepseek-harness", taskC, wire.UsageSourceDSHProjCache, wire.UsageModelTotal{Model: "deepseek-official/deepseek-flash@offpeak", Tokens: wire.UsageTokens{Input: 1_000_000, CacheRead: 1_000_000, Output: 1_000_000}, Calls: 1}, nil},
	} {
		seedTUISession(t, f.app, "m1", sample.id, sample.vendor)
		sessionMutationOK(f.app.sessions.SetTask(sample.id, sample.task, taskRoleMember))
		report := f.report(t, "final", sample.id, sample.id, 1, 1)
		report.Source, report.Tokens, report.Messages, report.EstimatedUSD = sample.source, sample.model.Tokens, sample.model.Calls, sample.cliUSD
		report.Models = []wire.UsageModelTotal{sample.model}
		f.reliable(t, reliableFrame(t, wire.TypeSessionUsageSummary, report, "usage-report-"+sample.id, 1))
	}
	seedTUISession(t, f.app, "m1", own+"uSolo", "claude-code")
	// 入口换算要能单独验出：经真实入口送数组写法，直接读 Redis 里的原始模型字段（不经过读出换算），只应有斜杠名且保留分档后缀。
	const arrayOffpeak, slashOffpeak = `["deepseek-official","deepseek-flash"]@offpeak`, "deepseek-official/deepseek-flash@offpeak"
	rawFields := func(id string) (map[string]int64, bool) {
		v, found, err := f.app.usageRedis.Read(t.Context(), usageLedgerKeyUS(actionUsageSummaryKeyUS{Owner: "userA", TaskID: taskC, MachineID: "m1", NativeSessionID: id}))
		if err != nil {
			t.Fatal(err)
		}
		return v.Fields, found
	}
	slashOnly := func(id string) {
		fields, found := rawFields(id)
		if _, array := fields[usageModelFieldUS(arrayOffpeak, "i")]; !found || array || fields[usageModelFieldUS(slashOffpeak, "i")] != 1_000_000 || fields[usageModelFieldUS(slashOffpeak, "r")] != 1_000_000 {
			t.Fatalf("%s: only the slash name with the offpeak suffix may be written: %v", id, fields)
		}
	}
	newMember := func(id, kind string) wire.SessionUsageReport {
		seedTUISession(t, f.app, "m1", id, "deepseek-harness")
		sessionMutationOK(f.app.sessions.SetTask(id, taskC, taskRoleMember))
		r := f.report(t, kind, id, id, 1, 1)
		r.Source, r.Tokens, r.Messages = wire.UsageSourceDSHProjCache, wire.UsageTokens{Input: 1_000_000, CacheRead: 1_000_000, Output: 1_000_000}, 1
		r.Models = []wire.UsageModelTotal{{Model: arrayOffpeak, Tokens: r.Tokens, Calls: 1}}
		return r
	}
	slashOnly(own + "uC1")
	f.delta(t, newMember(own+"uD1", "absolute"))
	slashOnly(own + "uD1")
	// 先校验、后合并：低谷数组桶 +1M、同名斜杠桶 −1M 合并后是 0，不能把负数抵消成合法；增量不改账，汇总被拒。
	mixed := []wire.UsageModelTotal{{Model: arrayOffpeak, Tokens: wire.UsageTokens{Input: 1_000_000}, Calls: 1}, {Model: slashOffpeak, Tokens: wire.UsageTokens{Input: -1_000_000}, Calls: 1}}
	negDelta := newMember(own+"uD2", "absolute")
	negDelta.Models = mixed
	f.delta(t, negDelta)
	if _, found := rawFields(own + "uD2"); found {
		t.Fatal("a delta with a cancelling negative bucket must not touch the books")
	}
	negFinal := newMember(own+"uD3", "final")
	negFinal.Models = mixed
	negFrame := reliableFrame(t, wire.TypeSessionUsageSummary, negFinal, "usage-report-"+own+"uD3", 1)
	_ = f.app.acceptReliableTerminalFrame("m1", f.conn, negFrame)
	var negAck wire.DaemonEventAck
	for _, reply := range collectDaemonFrames(f.conn) {
		if reply.Type == wire.TypeDaemonEventAck && reply.Decode(&negAck) == nil && negAck.DeliveryID == negFrame.DeliveryID {
			break
		}
	}
	if negAck.DeliveryID != negFrame.DeliveryID || negAck.IsAccepted() {
		t.Fatalf("a summary with a cancelling negative bucket must be rejected: %+v", negAck)
	}
	var segmentsJSON []byte
	if err := f.pg.db.QueryRowContext(dbpolicytest.FixtureContext(t.Context()), "SELECT segments_json FROM action_usage_summaries WHERE session_id=?", own+"uC3").Scan(&segmentsJSON); err != nil {
		t.Fatal(err)
	}
	// segments_json 是带 segments 数组和累计付费字段的对象：只改 segments 里的模型桶，其余原样放回。
	var doc map[string]json.RawMessage
	var stored []actionUsageSegmentUS
	if err := json.Unmarshal(segmentsJSON, &doc); err != nil || json.Unmarshal(doc["segments"], &stored) != nil || len(stored) != 1 || len(stored[0].Models) != 1 {
		t.Fatalf("stored segments: %s, %v", segmentsJSON, err)
	}
	setSegments := func(models []wire.UsageModelTotal) {
		stored[0].Models = models
		doc["segments"], _ = json.Marshal(stored)
		segmentsJSON, _ = json.Marshal(doc)
		if _, err := f.pg.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "UPDATE action_usage_summaries SET segments_json=? WHERE session_id=?", segmentsJSON, own+"uC3"); err != nil {
			t.Fatal(err)
		}
	}
	both := append(stored[0].Models, wire.UsageModelTotal{Model: arrayOffpeak, Tokens: wire.UsageTokens{Input: 1_000_000, CacheRead: 1_000_000, Output: 1_000_000}, Calls: 1})
	setSegments(mixed)
	// 已存段里负数被同名正数抵消：读出时拒收，不当作正常用量。
	if _, err := f.app.agentToolCall(t.Context(), agentCredential{ID: "usage-fixture", Owner: "userA", Scopes: agentScopes}, sessiontools.GetUsageReport, json.RawMessage(`{"actionId":"`+taskC+`"}`)); err == nil {
		t.Fatal("a stored segment whose negative bucket cancels a positive one must not be read as normal usage")
	}
	setSegments(both)
	// Redis 字段里同样并存两种写法：读出换算成同一个名字后逐字段相加，不是后读到的覆盖先读到的。
	mixedFields := map[string]int64{}
	putUsageModelFieldsUS(mixedFields, []wire.UsageModelTotal{
		{Model: `["deepseek-official","deepseek-flash"]@offpeak`, Tokens: wire.UsageTokens{Input: 7, Output: 5}, Calls: 2},
		{Model: "deepseek-official/deepseek-flash@offpeak", Tokens: wire.UsageTokens{Input: 3, Output: 1}, Calls: 1},
		{Model: `["deepseek-official","deepseek-flash"]`, Tokens: wire.UsageTokens{Input: 100}, Calls: 1},
	})
	if got := usageModelsFromFieldsUS(mixedFields); len(got) != 2 || got[0].Model != "deepseek-official/deepseek-flash" || got[0].Tokens.Input != 100 ||
		got[1].Model != "deepseek-official/deepseek-flash@offpeak" || got[1].Tokens != (wire.UsageTokens{Input: 10, Output: 6}) || got[1].Calls != 3 {
		t.Fatalf("mixed legacy and slash fields must add up per priced name: %+v", got)
	}

	call := func(caller agentCredential, args map[string]any) (usageReport, error) {
		t.Helper()
		raw, _ := json.Marshal(args)
		out, err := f.app.agentToolCall(t.Context(), caller, sessiontools.GetUsageReport, raw)
		if err != nil {
			return usageReport{}, err
		}
		return out.(usageReport), nil
	}
	ours := func(r usageReport) map[string]usageReportRow {
		rows := map[string]usageReportRow{}
		for _, row := range r.Rows {
			for _, id := range []string{taskA, taskB} {
				if strings.HasSuffix(row.Group["action"], id) {
					rows[id] = row
				}
			}
		}
		return rows
	}
	near := func(p *float64, want float64) bool { return p != nil && math.Abs(*p-want) < 1e-9 }
	user := agentCredential{ID: "usage-fixture", Owner: "userA", Scopes: agentScopes}
	for _, caller := range []agentCredential{user, localSessionAgent("userA", own+"uSolo")} {
		r, err := call(caller, map[string]any{"groupBy": []string{"action"}, "limit": 200})
		if err != nil {
			t.Fatal(err)
		}
		rows := ours(r)
		a, b := rows[taskA], rows[taskB]
		if !near(a.EstimateUSD, 2+1) || len(a.UnpricedModels) != 0 || !near(a.CLIUSD, 0.5) ||
			a.Conversations != 2 || a.Tokens != (wire.UsageTokens{Input: 1_000_500, Output: 100_010}) {
			t.Fatalf("%s: session A row %+v", caller.ID, a)
		}
		if !near(b.EstimateUSD, 2+0.10+2.5) || len(b.UnpricedModels) != 0 || b.CLIUSD != nil || b.Conversations != 1 {
			t.Fatalf("%s: session B row %+v", caller.ID, b)
		}
	}

	// 旧数组写法的 DSH 用量：按低谷价算出 0.15 + 0.003 + 0.60 = 0.753；缓存写非零的一桶无价目。
	// 低谷那一行还含 uC3 里新旧写法并存的两桶（逐字段相加后是两份）和 uD1 的增量入账（一份）：共 4 × 0.753。
	dsh, err := call(user, map[string]any{"actionId": taskC, "groupBy": []string{"model"}})
	if err != nil || len(dsh.Rows) != 2 {
		t.Fatalf("dsh rows: %+v, %v", dsh.Rows, err)
	}
	// 两行是同一个模型：model 都是键（不带分档后缀），靠 priceTierLabel 区分按哪种时段计价。
	byTier := map[string]usageReportRow{}
	for _, row := range dsh.Rows {
		byTier[row.PriceTierLabel] = row
	}
	peak, offpeak := byTier[""], byTier["低谷时段"]
	if offpeak.Group["model"] != "deepseek-official/deepseek-flash" || offpeak.Model != "deepseek-official/deepseek-flash" || offpeak.ModelLabel != "不在可选清单里的模型" || !near(offpeak.EstimateUSD, 4*0.753) || len(offpeak.UnpricedModels) != 0 {
		t.Fatalf("offpeak row %+v", offpeak)
	}
	if peak.Group["model"] != "deepseek-official/deepseek-flash" || peak.Model != "deepseek-official/deepseek-flash" || peak.EstimateUSD != nil || !slices.Equal(peak.UnpricedModels, []usageUnpriced{{Model: "deepseek-official/deepseek-flash", ModelLabel: "不在可选清单里的模型"}}) {
		t.Fatalf("cache-write bucket must stay unpriced: %+v", peak)
	}
	var offpeakFields map[string]any
	offpeakBody, _ := json.Marshal(offpeak)
	if err := json.Unmarshal(offpeakBody, &offpeakFields); err != nil || offpeakFields["model"] != "deepseek-official/deepseek-flash" || offpeakFields["modelLabel"] != "不在可选清单里的模型" || offpeakFields["priceTierLabel"] != "低谷时段" {
		t.Fatalf("receipt row lacks the documented model fields: %s %v", offpeakBody, err)
	}
	if body, _ := json.Marshal(dsh.Rows); strings.Contains(string(body), "@") || strings.Contains(string(body), `["`) {
		t.Fatalf("receipt must not carry bucket suffixes or array forms: %s", body)
	}
	// 报表附的价目：低谷那一行（0.15 / 0.003 / 0.60）必须在里面；缓存写非零的那一桶也会带出它查到的高峰价行。
	if !slices.ContainsFunc(dsh.Prices, func(p usageReportPrice) bool {
		return p.Model == "deepseek-flash@offpeak" && p.Input == 0.15 && p.CacheRead == 0.003 && p.Output == 0.6
	}) {
		t.Fatalf("prices must hit the offpeak row: %+v", dsh.Prices)
	}

	member := localSessionAgent("userA", own+"uA1")
	r, err := call(member, map[string]any{"groupBy": []string{"model"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 2 || r.Rows[0].Group["model"] != "openai/gpt-6.2-sol" || r.Rows[0].Model != "openai/gpt-6.2-sol" || !near(r.Rows[0].EstimateUSD, 3) ||
		r.Rows[1].Group["model"] != "opencode/mystery-model" || r.Rows[1].EstimateUSD != nil || !near(r.Total.EstimateUSD, 3) {
		t.Fatalf("member sees only its own session, by model: %+v", r.Rows)
	}
	if len(r.Prices) != 1 || r.Prices[0].Model != "gpt-6.2-sol" || r.Prices[0].Source == "" || r.Prices[0].CheckedAt == "" {
		t.Fatalf("prices used must carry their source: %+v", r.Prices)
	}
	if _, err := call(member, map[string]any{"actionId": taskB}); err == nil {
		t.Fatal("a member must not read another session's usage")
	}
	later := time.Now().Add(time.Minute)
	r, err = call(user, map[string]any{"groupBy": []string{"action"}, "from": later.Format(time.RFC3339), "to": later.Add(time.Hour).Format(time.RFC3339)})
	if err != nil || len(ours(r)) != 0 {
		t.Fatalf("usage outside the window must not count: %+v, %v", r.Rows, err)
	}
}

// Feed real usage summaries through the ledger before comparing the report and retro tool results.
func TestUsageReportChoosesOneCostSourcePerConversation(t *testing.T) {
	f := newUsageSummaryFixture(t, false)
	oneMillion := wire.UsageTokens{Input: 1_000_000}
	for i, sample := range []struct {
		agent, source string
		models        []wire.UsageModelTotal
		amount        *float64
	}{
		{"claude-code", "claude.transcript", []wire.UsageModelTotal{{Model: "claude-opus-5-6", Tokens: oneMillion}}, new(9.0)},
		{"claude-code", "claude.transcript", []wire.UsageModelTotal{{Model: "claude-sonnet-5-10", Tokens: oneMillion}}, nil},
		{"codex", "codex.rollout", []wire.UsageModelTotal{{Model: "gpt-6.11-sol@long", Tokens: oneMillion}}, new(0.0)},
		{"codex", "codex.rollout", []wire.UsageModelTotal{{Model: "gpt-6.2-sol", Tokens: oneMillion}, {Model: "gpt-6.3-astra", Tokens: oneMillion}}, new(7.0)},
		{"codex", "codex.rollout", []wire.UsageModelTotal{{Model: "gpt-6.11-sol@offpeak", Tokens: oneMillion}}, nil},
		{"codex", "codex.rollout", []wire.UsageModelTotal{{Model: "other-provider/gpt-6.11-sol", Tokens: oneMillion}}, nil},
		{"claude-code", "claude.transcript", []wire.UsageModelTotal{{Model: "claude-opus-5-4", Tokens: oneMillion}}, nil},
	} {
		id := fmt.Sprintf("%s-cost-%d", f.taskID, i)
		seedTUISession(t, f.app, "m1", id, sample.agent)
		sessionMutationOK(f.app.sessions.SetTask(id, f.taskID, taskRoleMember))
		r := f.report(t, "final", id, id, 1, 1)
		r.Source, r.EstimatedUSD, r.Models = sample.source, sample.amount, sample.models
		r.Tokens = wire.UsageTokens{Input: int64(len(sample.models)) * oneMillion.Input}
		r.Messages = int64(len(sample.models))
		f.reliable(t, reliableFrame(t, wire.TypeSessionUsageSummary, r, "usage-cost-"+id, 1))
	}
	caller := agentCredential{ID: "usage-cost", Owner: "userA", Scopes: agentScopes}
	args, _ := json.Marshal(map[string]any{"actionId": f.taskID, "groupBy": []string{"model"}})
	out, err := f.app.agentToolCall(t.Context(), caller, sessiontools.GetUsageReport, args)
	if err != nil {
		t.Fatal(err)
	}
	r := out.(usageReport)
	check := func(label string, got *float64, want float64) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s: missing amount, want %.4f USD", label, want)
		}
		if math.Abs(*got-want) > 1e-9 {
			t.Fatalf("%s: got %.4f USD, want %.4f USD", label, *got, want)
		}
	}
	// Tool reports 9 + 7. The remaining priceable rows cost 2 + 4 + 4.
	check("total", r.Total.CostUSD, 26)
	if r.Total.ReportedCostUSD != 16 || r.Total.EstimatedCostUSD != 10 || r.Total.Conversations != 7 {
		t.Fatalf("total cost sources: %+v", r.Total)
	}
	check("legacy estimate", r.Total.EstimateUSD, 24)
	check("legacy tool amount", r.Total.CLIUSD, 16)
	if want := []string{"openai/gpt-6.11-sol", "other-provider/gpt-6.11-sol"}; !slices.EqualFunc(r.Total.UnpricedModels, want, func(item usageUnpriced, key string) bool { return item.Model == key }) {
		t.Fatalf("unpriced models = %v, want %v", r.Total.UnpricedModels, want)
	}
	if len(r.Rows) != 9 || r.Rows[0].Group["model"] != "anthropic/claude-opus-5-6" {
		t.Fatalf("model rows should sort by costUsd: %+v", r.Rows)
	}
	byModel := map[string]usageReportRow{}
	for _, row := range r.Rows {
		byModel[cmp.Or(row.bucket, row.Group["model"])] = row
	}
	check("reported over known price", byModel["anthropic/claude-opus-5-6"].CostUSD, 9)
	check("reported zero falls back to matching tier", byModel["openai/gpt-6.11-sol@long"].CostUSD, 4)
	if offpeak := byModel["openai/gpt-6.11-sol@offpeak"]; offpeak.Model != "openai/gpt-6.11-sol" || offpeak.PriceTierLabel == "" || offpeak.CostUSD != nil {
		t.Fatalf("the unsupported off-peak tier must stay unpriced: %+v", offpeak)
	}
	if byModel["openai/gpt-6.2-sol"].CostUSD != nil || byModel["openai/gpt-6.3-astra"].CostUSD != nil {
		t.Fatal("conversation total must not be split across models")
	}
	unallocated := agenttext.T(f.app.accountAgentLocale("userA"), "usage_report.model.unallocated", nil)
	check("unallocated tool total", byModel[unallocated].CostUSD, 7)
	for model, base := range map[string]string{
		"anthropic/claude-sonnet-5-10": "claude-sonnet-5-6",
		"anthropic/claude-opus-5-4":    "claude-opus-5-5",
		"openai/gpt-6.11-sol@long":     "gpt-6.2-sol@long",
	} {
		if !slices.ContainsFunc(r.Prices, func(p usageReportPrice) bool { return p.Model == model && p.InheritedFrom == base }) {
			t.Fatalf("%s should inherit %s: %+v", model, base, r.Prices)
		}
	}
	retroArgs, _ := json.Marshal(map[string]any{"actionId": f.taskID})
	out, err = f.app.agentToolCall(t.Context(), caller, sessiontools.GetActionRetroFacts, retroArgs)
	if err != nil {
		t.Fatal(err)
	}
	retro := out.(actionRetroFacts)
	check("retro total", retro.CostUSD, 26)
	if retro.ReportedCostUSD != 16 || retro.EstimatedCostUSD != 10 || !slices.Equal(retro.UnpricedModels, r.Total.UnpricedModels) {
		t.Fatalf("retro cost sources: %+v", retro.usageCost)
	}
	for i, sample := range []struct {
		model           string
		amount          *float64
		total, estimate float64
		unpriced        []string
	}{
		{"gpt-6.2-sol", nil, 7, 2, nil},
		{"opencode/mystery-model", new(0.0), 5, 0, []string{"opencode/mystery-model"}},
		{"", nil, 0, 0, nil},
	} {
		task := seedCodenameTask(t, f.app, fmt.Sprintf("UC%d%09d", i, time.Now().UnixNano()%1_000_000_000))
		id := task + "-cost"
		if sample.model == "" {
			if _, err := f.app.dossier.UpdateActionTelemetry(t.Context(), ActionTelemetryWrite{
				Owner: "userA", TaskID: task, Kind: "usage", ID: id, Key: id, Now: f.firstAt,
				Usage: &actionUsageFact{SessionID: id, Event: wire.SessionUsage{Kind: "context", Source: "native.context", At: f.firstAt, ContextUsed: 10, ContextWindow: 100}},
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			seedTUISession(t, f.app, "m1", id, "opencode")
			sessionMutationOK(f.app.sessions.SetTask(id, task, taskRoleMember))
			r := f.report(t, "final", id, id, 1, 1)
			r.At, r.Source, r.EstimatedUSD, r.Tokens, r.Messages = time.Now().UTC(), wire.UsageSourceOpenCodePlugin, new(5.0), wire.UsageTokens{Input: 2_000_000}, 3
			r.FirstAt, r.LastAt = r.At, r.At
			r.Models = []wire.UsageModelTotal{
				{Model: "claude-opus-5-6", Tokens: oneMillion, CLIUSD: new(5.0), Calls: 1},
				{Model: sample.model, Tokens: oneMillion, CLIUSD: sample.amount, Calls: 1},
				{Model: "claude-sonnet-5-6", Calls: 1},
			}
			f.reliable(t, reliableFrame(t, wire.TypeSessionUsageSummary, r, "usage-cost-"+id, 1))
		}
		args := json.RawMessage(`{"actionId":"` + task + `"}`)
		reportResult, err := f.app.agentToolCall(t.Context(), caller, sessiontools.GetUsageReport, args)
		if err != nil {
			t.Fatal(err)
		}
		report := reportResult.(usageReport)
		if sample.model != "" {
			check("model-only total for "+sample.model, report.Total.CostUSD, sample.total)
			if report.Total.ReportedCostUSD != 5 || report.Total.EstimatedCostUSD != sample.estimate ||
				!slices.EqualFunc(report.Total.UnpricedModels, sample.unpriced, func(item usageUnpriced, key string) bool {
					return item.Model == key && item.ModelLabel == "不在可选清单里的模型"
				}) {
				t.Fatalf("model-only amounts: reported=%g estimated=%g unpriced=%v", report.Total.ReportedCostUSD, report.Total.EstimatedCostUSD, report.Total.UnpricedModels)
			}
			continue
		}
		if report.Actions != 0 || report.Total.Conversations != 0 || len(report.Rows) != 0 || len(report.Total.UnpricedModels) != 0 {
			t.Fatalf("context-only report counted usage: %+v", report)
		}
		retroResult, err := f.app.agentToolCall(t.Context(), caller, sessiontools.GetActionRetroFacts, args)
		if err != nil {
			t.Fatal(err)
		}
		retro := retroResult.(actionRetroFacts)
		if retro.NativeFactsCount != 1 || len(retro.Models) != 0 || retro.PriceEstimate != nil || len(retro.UnpricedModels) != 0 {
			t.Fatalf("context-only retro counted usage: %+v", retro)
		}
	}

	table, err := usageprice.Load([]byte(`{"rows":[
		{"vendor":"a","model":"example-5-9","input":9},
		{"vendor":"a","model":"example-5-10","input":10},
		{"vendor":"b","model":"example-5-11","input":99}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	p, ok := table.Lookup("a/example-5-12")
	if !ok || p.InheritedFrom != "example-5-10" || p.Input != 10 {
		t.Fatalf("nearest earlier version for provider a: %+v", p)
	}
}
