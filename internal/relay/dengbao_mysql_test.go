package relay

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/relay/dbpolicy"
)

// 这些测试 gated on KITE_TEST_DB_DSN（docker mysql:8.0.13 --gtid-mode=ON）。验证 三级等保核心的
// DB round-trip：E4 加密落库 / 回填、E2/E12 审计哈希链 + 重启恢复 + 篡改检测 + 裁剪重锚、E1 step-up secret 加密落库。

func truncateExtra(t *testing.T, pg *MySQLStore, tables ...string) {
	t.Helper()
	relaytestTruncate(t, pg.db, tables...)
}

// AC-6 / AC-8：审计哈希链落库 + VerifyChain + 篡改检测 + 重启续号 + 裁剪重锚。
func TestAuditChainMySQL(t *testing.T) {
	{
		sql := &fstest.MapFile{Data: []byte("SELECT 1;\n")}
		core := fstest.MapFS{"0001_core.sql": sql, "0300_core_late.sql": sql}
		team := fstest.MapFS{"0002_team.sql": sql, "0400_team.sql": sql}
		cloud := fstest.MapFS{"0003_cloud.sql": sql}

		files, err := mergeMigrationSets([]migrationSet{{set: "core", fsys: core}, {set: "team", fsys: team}, {set: "cloud", fsys: cloud}})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, file := range files {
			body, err := fs.ReadFile(file.fsys, file.name)
			if err != nil || string(body) != "SELECT 1;\n" {
				t.Fatalf("%s/%s unreadable: %v", file.set, file.name, err)
			}
			got = append(got, file.set+":"+file.name)
		}
		want := []string{"core:0001_core.sql", "team:0002_team.sql", "cloud:0003_cloud.sql", "core:0300_core_late.sql", "team:0400_team.sql"}
		if !slices.Equal(got, want) {
			t.Fatalf("merged order = %v, want %v", got, want)
		}

		_, err = mergeMigrationSets([]migrationSet{{set: "core", fsys: core}, {set: "team", fsys: fstest.MapFS{"0300_core_late.sql": sql}}})
		if err == nil || !strings.Contains(err.Error(), "0300_core_late.sql") {
			t.Fatalf("duplicate name error = %v", err)
		}

		merged, err := relayMigrationFiles()
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		wantCore := map[string]bool{"0281_server_codes.sql": false}
		for _, file := range merged {
			if file.set == "core" {
				names = append(names, file.name)
				if _, required := wantCore[file.name]; required {
					wantCore[file.name] = true
				}
			}
		}
		if !slices.IsSorted(names) {
			t.Fatalf("core migrations are not in filename order: %v", names)
		}
		for name, found := range wantCore {
			if !found {
				t.Errorf("migration %s must belong to core", name)
			}
		}
		policy, ok := dbpolicy.Lookup("server_codes")
		if !ok || policy.Home != "ca1" || policy.Class != dbpolicy.Direct || policy.Reason != dbpolicy.Idempotency {
			t.Fatalf("device code policy = %+v, registered = %v", policy, ok)
		}
	}
	dsn := mysqlDSN(t)
	pg, done := openTestMySQL(t, dsn)
	defer done()
	truncateExtra(t, pg, "audit_chain_anchor")
	key := []byte("audit-hmac-key-xyz")

	audit := NewMysqlAudit(pg)
	audit.auditHMACKey = key
	for i := 0; i < 5; i++ {
		audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", MachineID: "PC-A", Detail: "cmd", SourceIP: "1.1.1.1", UA: "wechat"})
	}
	ok, brokeAt, err := audit.VerifyChain()
	if err != nil || !ok || brokeAt != 0 {
		t.Fatalf("完整链应 ok, got ok=%v brokeAt=%d err=%v", ok, brokeAt, err)
	}
	// 落库字段核验。
	q := audit.Query(AuditQuery{Limit: 10})
	if len(q) != 5 {
		t.Fatalf("应查回 5 条, got %d", len(q))
	}
	if q[0].SourceIP != "1.1.1.1" || q[0].UA != "wechat" || q[0].Result != "ok" {
		t.Fatalf("审计字段未落齐: %+v", q[0])
	}

	// AC-8 重启续号：新实例从 MAX 恢复，继续 Log，链不断。
	audit2 := NewMysqlAudit(pg)
	audit2.auditHMACKey = key
	audit2.Log(AuditEntry{Kind: AuditAuthLogin, Actor: "bob"})
	ok, _, _ = audit2.VerifyChain()
	if !ok {
		t.Fatal("重启续号后链应仍可验")
	}
	var maxSeq int64
	_ = pg.db.QueryRow(`SELECT MAX(chain_seq) FROM audit_log`).Scan(&maxSeq)
	if maxSeq != 6 {
		t.Fatalf("重启后 chain_seq 应续到 6, got %d", maxSeq)
	}

	// AC-6 篡改检测：改一条 detail → VerifyChain 断裂于该 seq。
	if _, err := pg.db.Exec(`UPDATE audit_log SET detail='TAMPERED' WHERE chain_seq=3`); err != nil {
		t.Fatal(err)
	}
	ok, brokeAt, _ = audit2.VerifyChain()
	if ok || brokeAt != 3 {
		t.Fatalf("篡改后应断裂于 seq=3, got ok=%v brokeAt=%d", ok, brokeAt)
	}

	// 裁剪重锚：把 seq<=2 的行 at 设为 200 天前，Prune(180) 删它们并写锚点；VerifyChain 从锚点起仍可验
	//（先把篡改的第 3 条改回，否则验链仍断）。
	if _, err := pg.db.Exec(`UPDATE audit_log SET at = NOW(6) - INTERVAL 200 DAY WHERE chain_seq <= 2`); err != nil {
		t.Fatal(err)
	}
	// 修复被篡改条（重算正确 hash 不现实，直接删除重建场景：这里删掉 seq=3..6 重灌一条干净链段做锚点验证）。
	// 简化：重置整表后重灌，专注验「Prune 删旧前缀 + 重锚 + 余下从锚点可验」。
	truncateExtra(t, pg, "audit_chain_anchor")
	if _, err := pg.db.Exec(`TRUNCATE TABLE audit_log`); err != nil {
		t.Fatal(err)
	}
	audit3 := NewMysqlAudit(pg)
	audit3.auditHMACKey = key
	for i := 0; i < 6; i++ {
		audit3.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "c"})
	}
	if _, err := pg.db.Exec(`UPDATE audit_log SET at = NOW(6) - INTERVAL 200 DAY WHERE chain_seq <= 2`); err != nil {
		t.Fatal(err)
	}
	n, err := audit3.Prune(180)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n != 2 {
		t.Fatalf("应删 2 条旧前缀, got %d", n)
	}
	var anchorSeq int64
	if err := pg.db.QueryRow(`SELECT anchor_seq FROM audit_chain_anchor WHERE id=1`).Scan(&anchorSeq); err != nil {
		t.Fatalf("应写锚点: %v", err)
	}
	if anchorSeq != 2 {
		t.Fatalf("锚点 seq 应为被删段末条 2, got %d", anchorSeq)
	}
	okv, brokev, _ := audit3.VerifyChain()
	if !okv || brokev != 0 {
		t.Fatalf("裁剪重锚后余下行应从锚点可验, got ok=%v brokeAt=%d", okv, brokev)
	}

	var lastHash string
	if err := pg.db.QueryRow(`SELECT entry_hash FROM audit_log WHERE chain_seq=6`).Scan(&lastHash); err != nil {
		t.Fatal(err)
	}
	audit3.now = func() time.Time { return time.Now().AddDate(1, 0, 0) }
	if n, err := audit3.Prune(180); err != nil || n != 4 {
		t.Fatalf("prune all remaining rows: deleted=%d err=%v", n, err)
	}
	restarted := NewMysqlAudit(pg)
	restarted.auditHMACKey = key
	if err := restarted.LogChecked(AuditEntry{Kind: AuditAuthLogin, Actor: "bob"}); err != nil {
		t.Fatal(err)
	}
	rows, err := restarted.QueryChecked(AuditQuery{Limit: 2})
	if err != nil || len(rows) != 1 {
		t.Fatalf("after restart: rows=%d err=%v", len(rows), err)
	}
	if row := rows[0]; row.ChainSeq != 7 || row.PrevHash != lastHash {
		t.Fatalf("after full prune: seq=%d prev=%q, want 7 and %q", row.ChainSeq, row.PrevHash, lastHash)
	}
	if ok, broke, err := restarted.VerifyChain(); !ok || broke != 0 || err != nil {
		t.Fatalf("verify after full prune: ok=%t brokeAt=%d err=%v", ok, broke, err)
	}

	resetAudit := func(t *testing.T) *mysqlAudit {
		truncateExtra(t, pg, "audit_chain_anchor")
		_, err := pg.db.Exec(`TRUNCATE TABLE audit_log`)
		mcpCheck.NoError(t, err)
		a := NewMysqlAudit(pg)
		a.auditHMACKey = key
		return a
	}
	type auditOutcome struct {
		ok       bool
		broke, n int64
		err      error
	}
	waitCall := func(t *testing.T, done <-chan error, what string) {
		select {
		case err := <-done:
			mcpCheck.NoError(t, err)
		case <-time.After(500 * time.Millisecond):
			t.Fatal(what)
		}
	}
	oldAt := time.Now().Add(-200 * 24 * time.Hour)
	t.Run("prune", func(t *testing.T) {
		audit := resetAudit(t)
		for i := 0; i < 5; i++ {
			mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: oldAt, Detail: "old"}))
		}
		for i := 0; i < 2; i++ {
			mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "new"}))
		}
		anchored, release := make(chan struct{}), make(chan struct{})
		var releaseOnce, anchoredOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		audit.testHookMaint = func(stage string) {
			if stage == "prune.anchored" {
				anchoredOnce.Do(func() { close(anchored) })
				<-release
			}
		}
		pruneDone := make(chan auditOutcome, 1)
		go func() { n, err := audit.Prune(180); pruneDone <- auditOutcome{n: n, err: err} }()
		srvTestWait(t, anchored, 3*time.Second, "prune did not reach its anchor hook")
		lateDone := make(chan error, 1)
		go func() {
			lateDone <- audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: time.Now().Add(-190 * 24 * time.Hour), Detail: "late-old"})
		}()
		waitCall(t, lateDone, "LogChecked waited for the blocked prune")
		unblock()
		result := <-pruneDone
		mcpCheck.NoError(t, result.err)
		mcpCheck.Equal(t, int64(5), result.n)
		var anchorSeq int64
		mcpCheck.NoError(t, pg.db.QueryRow(`SELECT anchor_seq FROM audit_chain_anchor WHERE id=1`).Scan(&anchorSeq))
		var atOrBefore int
		mcpCheck.NoError(t, pg.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE chain_seq <= ?`, anchorSeq).Scan(&atOrBefore))
		mcpCheck.Equal(t, 0, atOrBefore)
		rows, err := pg.db.Query(`SELECT chain_seq, detail FROM audit_log ORDER BY chain_seq`)
		mcpCheck.NoError(t, err)
		defer rows.Close()
		var seqs []int64
		lateFound := false
		for rows.Next() {
			var seq int64
			var detail string
			mcpCheck.NoError(t, rows.Scan(&seq, &detail))
			seqs = append(seqs, seq)
			lateFound = lateFound || detail == "late-old"
		}
		mcpCheck.NoError(t, rows.Err())
		mcpCheck.Equal(t, []int64{6, 7, 8}, seqs)
		mcpCheck.True(t, lateFound, "late old row missing")
		ok, broke, err := audit.VerifyChain()
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, ok && broke == 0)
		second, err := audit.Prune(180)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, int64(0), second)
		var remaining int
		mcpCheck.NoError(t, pg.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE chain_seq BETWEEN 6 AND 8`).Scan(&remaining))
		mcpCheck.Equal(t, 3, remaining)
		mcpCheck.NoError(t, pg.db.QueryRow(`SELECT anchor_seq FROM audit_chain_anchor WHERE id=1`).Scan(&anchorSeq))
		mcpCheck.Equal(t, int64(5), anchorSeq)
		ok, broke, err = audit.VerifyChain()
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, ok && broke == 0)
	})
	t.Run("verify", func(t *testing.T) {
		oldPage := auditVerifyPage
		auditVerifyPage = 2
		t.Cleanup(func() { auditVerifyPage = oldPage })
		audit := resetAudit(t)
		for i := 0; i < 3; i++ {
			mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: oldAt, Detail: "old"}))
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce, pageOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		pruneAnchored := make(chan struct{}, 1)
		audit.testHookMaint = func(stage string) {
			switch stage {
			case "verify.page":
				pageOnce.Do(func() { close(entered); <-release })
			case "prune.anchored":
				select {
				case pruneAnchored <- struct{}{}:
				default:
				}
			}
		}
		verifyDone := make(chan auditOutcome, 1)
		go func() {
			ok, broke, err := audit.VerifyChain()
			verifyDone <- auditOutcome{ok: ok, broke: broke, err: err}
		}()
		srvTestWait(t, entered, 3*time.Second, "verify did not reach its page hook")
		appendDone := make(chan error, 1)
		go func() {
			appendDone <- audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "new-during-verify"})
		}()
		waitCall(t, appendDone, "LogChecked waited for the blocked verify")
		pruneErr := make(chan error, 1)
		go func() { _, err := audit.Prune(180); pruneErr <- err }()
		select {
		case <-pruneAnchored:
			t.Fatal("prune reached its anchor hook while verify held maintMu")
		case <-time.After(100 * time.Millisecond):
		}
		unblock()
		verify := <-verifyDone
		mcpCheck.NoError(t, verify.err)
		mcpCheck.True(t, verify.ok && verify.broke == 0)
		mcpCheck.NoError(t, <-pruneErr)
	})
	t.Run("empty", func(t *testing.T) {
		audit := resetAudit(t)
		ok, broke, err := audit.VerifyChain()
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, ok && broke == 0)
		for i := 0; i < 3; i++ {
			mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: oldAt, Detail: "old"}))
		}
		_, err = audit.Prune(180)
		mcpCheck.NoError(t, err)
		ok, broke, err = audit.VerifyChain()
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, ok && broke == 0)
	})
	t.Run("empty page", func(t *testing.T) {
		oldPage := auditVerifyPage
		auditVerifyPage = 2
		t.Cleanup(func() { auditVerifyPage = oldPage })
		audit := resetAudit(t)
		for i := 0; i < 4; i++ {
			mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "new"}))
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce, pageOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		audit.testHookMaint = func(stage string) {
			if stage == "verify.page" {
				pageOnce.Do(func() { close(entered); <-release })
			}
		}
		verifyDone := make(chan auditOutcome, 1)
		go func() {
			ok, broke, err := audit.VerifyChain()
			verifyDone <- auditOutcome{ok: ok, broke: broke, err: err}
		}()
		srvTestWait(t, entered, 3*time.Second, "verify did not reach its page hook")
		_, err := pg.db.Exec(`DELETE FROM audit_log WHERE chain_seq IN (3,4)`)
		mcpCheck.NoError(t, err)
		unblock()
		verify := <-verifyDone
		mcpCheck.NoError(t, verify.err)
		mcpCheck.True(t, verify.ok && verify.broke == 0)
	})
	t.Run("long result normalized before MySQL write", func(t *testing.T) {
		truncateExtra(t, pg, "audit_chain_anchor")
		_, err := pg.db.Exec(`TRUNCATE TABLE audit_log`)
		mcpCheck.NoError(t, err)
		core, logs := observer.New(zap.WarnLevel)
		auditPG := &MySQLStore{db: pg.db, log: zap.New(core), ctx: pg.ctx}
		audit := NewMysqlAudit(auditPG)
		audit.auditHMACKey = key
		long := strings.Repeat("审", 20)
		mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Result: long}))
		mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Result: long, Detail: "keep=1"}))
		mcpCheck.NoError(t, audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Result: long, Detail: strings.Repeat("边", 30000)}))
		wantResult := string([]rune(long)[:auditResultMaxChars])
		wantDetails := []string{"result=" + long + "; ", "result=" + long + "; keep=1"}
		rows, err := pg.db.Query(`SELECT result, detail, CHAR_LENGTH(result), LENGTH(detail) FROM audit_log ORDER BY chain_seq ASC`)
		mcpCheck.NoError(t, err)
		defer rows.Close()
		index := 0
		for rows.Next() {
			var result, detail string
			var chars, detailBytes int
			mcpCheck.NoError(t, rows.Scan(&result, &detail, &chars, &detailBytes))
			mcpCheck.Equal(t, wantResult, result)
			mcpCheck.Equal(t, int64(auditResultMaxChars), int64(chars))
			mcpCheck.True(t, utf8.ValidString(result))
			if index < len(wantDetails) {
				mcpCheck.Equal(t, wantDetails[index], detail)
			} else {
				mcpCheck.True(t, detailBytes <= auditDetailMaxBytes)
				mcpCheck.True(t, utf8.ValidString(detail))
				mcpCheck.True(t, strings.HasPrefix(detail, "result="+long+"; "))
			}
			index++
		}
		mcpCheck.NoError(t, rows.Err())
		mcpCheck.Equal(t, len(wantDetails)+1, index)
		warnings := logs.All()
		mcpCheck.Len(t, warnings, 3)
		for _, entry := range warnings {
			fields := entry.ContextMap()
			mcpCheck.Equal(t, string(AuditSessionPrompt), fields["kind"])
			mcpCheck.Equal(t, wantResult, fields["result"])
			mcpCheck.Equal(t, long, fields["originalResult"])
		}
		ok, broke, err := audit.VerifyChain()
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, ok && broke == 0)
	})
}

func TestAuditResultNormalizationMySQL(t *testing.T) {
	dsn := mysqlDSN(t)
	pg, done := openTestMySQL(t, dsn)
	defer done()
	truncateExtra(t, pg, "audit_chain_anchor", "action_approvals")
	audit := NewMysqlAudit(pg)
	audit.auditHMACKey = []byte("audit-result-normalization-key")

	t.Run("declined approval lands as declined", func(t *testing.T) {
		ctx := context.Background()
		a := newTestApp()
		a.audit = audit
		a.actionGrants.db = pg.db
		const owner = "userA"
		const apID = "ap_audit_result_declined"
		taskID := seedCodenameTask(t, a, "审计结果")
		ap := actionApproval{DecisionID: apID, Owner: owner, TaskID: taskID, Kind: approvalRaiseLimit,
			Payload: actionApprovalPayload{To: 3}, CreatedAt: time.Now().UTC()}
		if err := a.actionGrants.putApproval(ctx, ap); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.db.ExecContext(ctx, "DELETE FROM action_approvals WHERE decision_id=?", apID) })
		mustCreateChoiceCard(t, a, AgentDecision{ID: apID, Owner: owner, TaskID: taskID, SessionID: "sLead",
			Question: "调高？", Options: relayChoiceLabels("approval")})
		mustAnswerOK(t, decisionChoiceRouter(a, owner), apID, "approval.decline")
		var result, detail string
		if err := pg.db.QueryRowContext(ctx,
			`SELECT result, detail FROM audit_log WHERE kind=? AND target=? ORDER BY chain_seq DESC LIMIT 1`,
			string(AuditActionGrant), apID).Scan(&result, &detail); err != nil {
			t.Fatalf("审批拒绝审计未落库: %v", err)
		}
		if result != "declined" {
			t.Fatalf("审批拒绝 result = %q, want declined (detail=%q)", result, detail)
		}
		if !strings.Contains(detail, "task="+taskID) || !strings.Contains(detail, "kind=") ||
			!strings.Contains(detail, "code=") || !strings.Contains(detail, "session=") {
			t.Fatalf("审批拒绝 Detail 丢了原有字段: %q", detail)
		}
	})

	t.Run("overlong result keeps original in detail", func(t *testing.T) {
		const original = "0123456789abcdefghijklmnopqrst"
		const wantResult = "0123456789abcdef"
		const tail = "tail=1"
		if err := audit.LogChecked(AuditEntry{At: time.Now().UTC(), Kind: AuditSessionPrompt, Actor: "alice",
			Target: "oversize-audit-result", Result: original, Detail: tail}); err != nil {
			t.Fatalf("超长 result 写入失败: %v", err)
		}
		var result, detail string
		if err := pg.db.QueryRowContext(context.Background(),
			`SELECT result, detail FROM audit_log WHERE kind=? AND target=? ORDER BY chain_seq DESC LIMIT 1`,
			string(AuditSessionPrompt), "oversize-audit-result").Scan(&result, &detail); err != nil {
			t.Fatalf("超长 result 审计未落库: %v", err)
		}
		if result != wantResult {
			t.Fatalf("截断后 result = %q, want %q", result, wantResult)
		}
		if detail != "result="+original+"; "+tail {
			t.Fatalf("Detail = %q, want 原值在开头并保留旧 Detail", detail)
		}
		if ok, brokeAt, err := audit.VerifyChain(); err != nil || !ok || brokeAt != 0 {
			t.Fatalf("归一后验链失败: ok=%v brokeAt=%d err=%v", ok, brokeAt, err)
		}
	})
}

// 注：原 TestStepUpRepoMySQL（step-up secret 加密落库 round-trip）已删——step-up TOTP 子系统退役
// 。操作密码哈希直落库（无加密），另见 op_password_repo（mem 单测覆盖）。
