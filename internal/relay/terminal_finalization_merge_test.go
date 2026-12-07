package relay

import (
	"context"
	"testing"
	"time"
)

// 防：机器合并后，已结束会话的收尾意图每轮对账都报一次 identity conflict（生产 30 分钟 145 条），
// 真正的冲突淹没在里面没人看得见。合并会把已结束的会话改挂到新机器，同一生命周期的那一行仍记着旧机器。
// 断言：同会话同结束时刻、只是机器变了——不报错，先落的那一条照旧生效（不认领调用方的流量尾巴）；
// 不同会话撞上同一个键仍然报冲突。
func TestFinalizationAfterMachineMergeIsTheSameLifecycle(t *testing.T) {
	ctx := context.Background()
	o := newMemTerminalFinalizationOutbox(nil, nil)
	key := terminalSessionFinalizationKey("s_merge", time.Date(2026, 11, 3, 1, 0, 0, 0, time.UTC))

	first := terminalFinalizationIntent{Key: key, SessionID: "s_merge", MachineID: "m_old", PayloadSHA: "a"}
	if res, err := o.Put(ctx, first); err != nil || !res.Inserted {
		t.Fatalf("首次落收尾意图：res=%+v err=%v", res, err)
	}

	merged := first
	merged.MachineID, merged.PayloadSHA = "m_new", "b"
	res, err := o.Put(ctx, merged)
	if err != nil {
		t.Fatalf("机器合并后对账报错：%v", err)
	}
	if res.ownsExactIntent() {
		t.Fatal("合并后的意图不是落库的那一条，不应认领流量尾巴")
	}

	other := first
	other.SessionID = "s_other"
	if _, err := o.Put(ctx, other); err == nil {
		t.Fatal("不同会话撞上同一个键应当报冲突")
	}

	if !testMySQLConfigured() {
		return
	}
	pg, fixture := historyTestMySQL(t)
	truncateExtra(t, pg, terminalFinalTableName)
	t.Cleanup(func() { truncateExtra(t, pg, terminalFinalTableName) })
	mysql := newMySQLTerminalFinalizationOutbox(pg)
	now := time.Now().UTC().Truncate(time.Microsecond)
	ended := now.Add(-time.Minute)
	sess := Session{ID: "mysql-finalization-restart", MachineID: "mysql-machine", EndedAt: &ended}
	intent, err := newTerminalFinalizationIntent(sess, "daemon_restart", nil, nil, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if put, err := mysql.Put(fixture, intent); err != nil || !put.Inserted {
		t.Fatalf("put=%+v err=%v", put, err)
	}
	claimed, err := mysql.Claim(fixture, "relay-a:finalize-1", now.Add(2*time.Second), time.Second)
	if err != nil || claimed == nil || claimed.Key != intent.Key || claimed.Code != "daemon_restart" {
		t.Fatalf("restart claim=%+v err=%v", claimed, err)
	}
	if err := mysql.ApplyTraffic(fixture, intent.Key, claimed.LeaseOwner, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	checkTerminalFinalizationTombstone(t, fixture, pg, mysql, intent, claimed.LeaseOwner, now)
}

func checkTerminalFinalizationTombstone(t *testing.T, ctx context.Context, pg *MySQLStore, restarted *mysqlTerminalFinalizationOutbox, intent terminalFinalizationIntent, leaseOwner string, now time.Time) {
	t.Helper()
	if err := restarted.MarkOpsApplied(ctx, intent.Key, leaseOwner, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := restarted.MarkApplied(ctx, intent.Key, leaseOwner, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	var code string
	var opsLength int
	var scrubbedTraffic, shellAudit, notification any
	if err := pg.db.QueryRowContext(ctx, `SELECT code,JSON_LENGTH(ops_event),traffic_event,shell_audit,session_notification
FROM terminal_session_finalization WHERE finalization_key=?`, intent.Key).
		Scan(&code, &opsLength, &scrubbedTraffic, &shellAudit, &notification); err != nil {
		t.Fatal(err)
	}
	if code != "" || opsLength != 0 || scrubbedTraffic != nil || shellAudit != nil || notification != nil {
		t.Fatalf("applied finalization tombstone retained payload: code=%q ops=%d traffic=%v shell=%v notification=%v",
			code, opsLength, scrubbedTraffic, shellAudit, notification)
	}
	if claimed, err := restarted.Claim(ctx, "relay-c:finalize-3", now.Add(10*time.Second), time.Second); err != nil || claimed != nil {
		t.Fatalf("applied finalization must not replay: %+v err=%v", claimed, err)
	}
	if removed, err := restarted.PruneApplied(ctx, now.Add(5*time.Second), 10); err != nil || removed != 0 {
		t.Fatalf("finalization lifecycle tombstone must not prune: removed=%d err=%v", removed, err)
	}
	if claimed, err := restarted.Claim(ctx, "relay-d:finalize-4", now.Add(20*time.Second), time.Second); err != nil || claimed != nil {
		t.Fatalf("permanent applied tombstone must remain non-claimable: %+v err=%v", claimed, err)
	}
}
