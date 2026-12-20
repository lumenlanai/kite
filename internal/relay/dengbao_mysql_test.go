package relay

import (
	"io/fs"
	"slices"
	"strings"
	"testing/fstest"

	"sync"
	"testing"
	"time"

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
		t.Helper()
		truncateExtra(t, pg, "audit_chain_anchor")
		if _, err := pg.db.Exec(`TRUNCATE TABLE audit_log`); err != nil {
			t.Fatal(err)
		}
		a := NewMysqlAudit(pg)
		a.auditHMACKey = key
		return a
	}
	t.Run("prune", func(t *testing.T) {
		audit := resetAudit(t)
		oldAt := time.Now().Add(-200 * 24 * time.Hour)
		for i := 0; i < 5; i++ {
			if err := audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: oldAt, Detail: "old"}); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 2; i++ {
			if err := audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "new"}); err != nil {
				t.Fatal(err)
			}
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
		type pruneResult struct {
			n   int64
			err error
		}
		pruneDone := make(chan pruneResult, 1)
		go func() {
			n, err := audit.Prune(180)
			pruneDone <- pruneResult{n: n, err: err}
		}()
		srvTestWait(t, anchored, 3*time.Second, "prune did not reach its anchor hook")
		lateDone := make(chan error, 1)
		go func() {
			lateDone <- audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: time.Now().Add(-190 * 24 * time.Hour), Detail: "late-old"})
		}()
		select {
		case err := <-lateDone:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("LogChecked waited for the blocked prune")
		}
		unblock()
		result := <-pruneDone
		if result.err != nil || result.n != 5 {
			t.Fatalf("prune deleted=%d err=%v, want 5 and nil", result.n, result.err)
		}
		var anchorSeq int64
		if err := pg.db.QueryRow(`SELECT anchor_seq FROM audit_chain_anchor WHERE id=1`).Scan(&anchorSeq); err != nil {
			t.Fatal(err)
		}
		if anchorSeq != 5 {
			t.Fatalf("anchor_seq = %d, want 5", anchorSeq)
		}
		var atOrBefore int
		if err := pg.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE chain_seq <= ?`, anchorSeq).Scan(&atOrBefore); err != nil {
			t.Fatal(err)
		}
		if atOrBefore != 0 {
			t.Fatalf("rows at or before anchor = %d, want 0", atOrBefore)
		}
		rows, err := pg.db.Query(`SELECT chain_seq, detail FROM audit_log ORDER BY chain_seq`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var seqs []int64
		var lateFound bool
		for rows.Next() {
			var seq int64
			var detail string
			if err := rows.Scan(&seq, &detail); err != nil {
				t.Fatal(err)
			}
			seqs = append(seqs, seq)
			if detail == "late-old" {
				lateFound = true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(seqs, []int64{6, 7, 8}) || !lateFound {
			t.Fatalf("remaining rows = %v lateFound=%v, want [6 7 8] and late row", seqs, lateFound)
		}
		if ok, broke, err := audit.VerifyChain(); !ok || broke != 0 || err != nil {
			t.Fatalf("verify after prune: ok=%t brokeAt=%d err=%v", ok, broke, err)
		}
	})

	t.Run("verify", func(t *testing.T) {
		oldPage := auditVerifyPage
		auditVerifyPage = 2
		t.Cleanup(func() { auditVerifyPage = oldPage })
		audit := resetAudit(t)
		oldAt := time.Now().Add(-200 * 24 * time.Hour)
		for i := 0; i < 3; i++ {
			if err := audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: oldAt, Detail: "old"}); err != nil {
				t.Fatal(err)
			}
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce, pageOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		pruneAnchored := make(chan struct{}, 1)
		audit.testHookMaint = func(stage string) {
			switch stage {
			case "verify.page":
				pageOnce.Do(func() {
					close(entered)
					<-release
				})
			case "prune.anchored":
				select {
				case pruneAnchored <- struct{}{}:
				default:
				}
			}
		}
		type verifyResult struct {
			ok    bool
			broke int64
			err   error
		}
		verifyDone := make(chan verifyResult, 1)
		go func() {
			ok, broke, err := audit.VerifyChain()
			verifyDone <- verifyResult{ok: ok, broke: broke, err: err}
		}()
		srvTestWait(t, entered, 3*time.Second, "verify did not reach its page hook")
		appendDone := make(chan error, 1)
		go func() {
			appendDone <- audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "new-during-verify"})
		}()
		select {
		case err := <-appendDone:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("LogChecked waited for the blocked verify")
		}
		type pruneResult struct {
			n   int64
			err error
		}
		pruneDone := make(chan pruneResult, 1)
		go func() {
			n, err := audit.Prune(180)
			pruneDone <- pruneResult{n: n, err: err}
		}()
		select {
		case <-pruneAnchored:
			t.Fatal("prune reached its anchor hook while verify held maintMu")
		case <-time.After(100 * time.Millisecond):
		}
		unblock()
		verify := <-verifyDone
		if verify.err != nil || !verify.ok || verify.broke != 0 {
			t.Fatalf("verify: ok=%t brokeAt=%d err=%v", verify.ok, verify.broke, verify.err)
		}
		prune := <-pruneDone
		if prune.err != nil || prune.n != 3 {
			t.Fatalf("prune after verify: deleted=%d err=%v, want 3 and nil", prune.n, prune.err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		audit := resetAudit(t)
		if ok, broke, err := audit.VerifyChain(); !ok || broke != 0 || err != nil {
			t.Fatalf("empty verify: ok=%t brokeAt=%d err=%v", ok, broke, err)
		}
		oldAt := time.Now().Add(-200 * 24 * time.Hour)
		for i := 0; i < 3; i++ {
			if err := audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", At: oldAt, Detail: "old"}); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := audit.Prune(180); err != nil || n != 3 {
			t.Fatalf("prune all: deleted=%d err=%v, want 3 and nil", n, err)
		}
		if ok, broke, err := audit.VerifyChain(); !ok || broke != 0 || err != nil {
			t.Fatalf("verify after prune all: ok=%t brokeAt=%d err=%v", ok, broke, err)
		}
	})

	t.Run("empty page", func(t *testing.T) {
		oldPage := auditVerifyPage
		auditVerifyPage = 2
		t.Cleanup(func() { auditVerifyPage = oldPage })
		audit := resetAudit(t)
		for i := 0; i < 4; i++ {
			if err := audit.LogChecked(AuditEntry{Kind: AuditSessionPrompt, Actor: "alice", Detail: "new"}); err != nil {
				t.Fatal(err)
			}
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce, pageOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		audit.testHookMaint = func(stage string) {
			if stage == "verify.page" {
				pageOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		type verifyResult struct {
			ok    bool
			broke int64
			err   error
		}
		verifyDone := make(chan verifyResult, 1)
		go func() {
			ok, broke, err := audit.VerifyChain()
			verifyDone <- verifyResult{ok: ok, broke: broke, err: err}
		}()
		srvTestWait(t, entered, 3*time.Second, "verify did not reach its page hook")
		if _, err := pg.db.Exec(`DELETE FROM audit_log WHERE chain_seq IN (3,4)`); err != nil {
			t.Fatal(err)
		}
		unblock()
		verify := <-verifyDone
		if verify.err != nil || !verify.ok || verify.broke != 0 {
			t.Fatalf("empty page verify: ok=%t brokeAt=%d err=%v", verify.ok, verify.broke, verify.err)
		}
	})
}

// 注：原 TestStepUpRepoMySQL（step-up secret 加密落库 round-trip）已删——step-up TOTP 子系统退役
// 。操作密码哈希直落库（无加密），另见 op_password_repo（mem 单测覆盖）。
