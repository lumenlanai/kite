package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/textx"
)

// 4000 records and 4000 tasks (2000 per owner), using replayed real Claude
// transcripts through RecordText and replaceRecordText. CI: 90% 20 KiB + 10%
// 128 KiB = 30.8 KiB mean. The win-lab full-size gate sets
// KITE_HISTORY_P95_FULL_SIZE=1: 90% 16 KiB + 10% 256 KiB = 40 KiB mean,
// including the production maximum of 16 text blocks. Both gates keep p95 <= 1s.
func TestHistorySearchP95(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	if v, err := ngramTokenSize(ctx, pg); err != nil {
		t.Fatalf("读 @@ngram_token_size: %v", err)
	} else if v != 2 {
		t.Fatalf("ngram_token_size = %d，期望 2（FULLTEXT ngram 的前提）", v)
	}
	if _, err := pg.db.ExecContext(ctx, "DELETE FROM session_record_text WHERE owner IN ('xkh-p95','xkh-p95-b')"); err != nil {
		t.Fatalf("清检索表: %v", err)
	}
	if _, err := pg.db.ExecContext(ctx, "DELETE FROM session_archives WHERE account_id IN ('xkh-p95','xkh-p95-b')"); err != nil {
		t.Fatalf("清归档表: %v", err)
	}
	if _, err := pg.db.ExecContext(ctx, "DELETE FROM agent_tasks WHERE owner IN ('xkh-p95','xkh-p95-b')"); err != nil {
		t.Fatal(err)
	}
	corpus := loadSearchCorpus(t)
	bytesTotal, chunksTotal := 0, 0
	// 任务与归档两张表是普通夹具，按批多行插入；检索正文仍逐条走生产索引路径 replaceRecordText。
	insertRows := func(head, row string, rows [][]any) {
		t.Helper()
		const batch = 250
		for len(rows) > 0 {
			n := min(batch, len(rows))
			args := make([]any, 0, n*len(rows[0]))
			for _, r := range rows[:n] {
				args = append(args, r...)
			}
			if _, err := pg.db.ExecContext(ctx, head+strings.TrimSuffix(strings.Repeat(row+",", n), ","), args...); err != nil {
				t.Fatal(err)
			}
			rows = rows[n:]
		}
	}
	seed := func(owner string) {
		t.Helper()
		var tasks, archives [][]any
		for i := 0; i < 2000; i++ {
			sid := fmt.Sprintf("%s-s%04d", owner, i)
			at := time.Now().UTC().Add(-time.Duration(i) * time.Minute)
			tasks = append(tasks, []any{fmt.Sprintf("tk_%s_%04d", owner, i), owner, sid, fmt.Sprintf("第 %d 份 %s", i, textx.TruncRunes(corpus, 50)), textx.TruncRunes(corpus, 200), at.Add(-time.Hour), at, at, at})
			archives = append(archives, []any{fmt.Sprintf("arch_%s_%04d", owner, i), sid, owner, "会话 " + sid, at})
		}
		insertRows(`INSERT INTO agent_tasks(id,owner,main_session_id,title,end_note,created_at,updated_at,ended_at,history_at,state) VALUES `, `(?,?,?,?,?,?,?,?,?,'ended')`, tasks)
		insertRows(`INSERT INTO session_archives(id,session_id,account_id,machine_id,title,vendor,archived_at,record_state,record_source) VALUES `, `(?,?,?,'m1',?,'claude-code',?,'ready','native')`, archives)
		for i := 0; i < 2000; i++ {
			sid := fmt.Sprintf("%s-s%04d", owner, i)
			arch := fmt.Sprintf("arch_%s_%04d", owner, i)
			task := fmt.Sprintf("tk_%s_%04d", owner, i)
			body := buildSearchBody(corpus, i)
			if err := replaceRecordText(ctx, pg.db, owner, arch, sid, task, body); err != nil {
				t.Fatalf("production index path %s: %v", arch, err)
			}
			bytesTotal += len(body)
			chunksTotal += len(splitRecordText(body, recordTextChunkBytes, recordTextMaxChunks))
		}
	}
	seed("xkh-p95")
	seed("xkh-p95-b")
	t.Logf("seed: tasks=4000 records=4000 bytes=%d meanBytes=%d chunks=%d fullSize=%t", bytesTotal, bytesTotal/4000, chunksTotal, os.Getenv("KITE_HISTORY_P95_FULL_SIZE") == "1")

	a := newTestApp()
	a.db = pg
	a.archiveRepo = NewMysqlArchiveRepo(pg)

	queries := []string{"发布", "release", "发布脚本", "无此词条xyzzy"}
	var all []time.Duration
	for _, q := range queries {
		for i := 0; i < 50; i++ {
			start := time.Now()
			page, err := a.searchHistory(ctx, "xkh-p95", q, 20, "")
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("检索 %q: %v", q, err)
			}
			all = append(all, elapsed)
			if q == "无此词条xyzzy" && len(page.Items) != 0 {
				t.Fatalf("无命中查询返回了 %d 条", len(page.Items))
			}
			for _, it := range page.Items {
				if it.SessionID != "" && !strings.HasPrefix(it.SessionID, "xkh-p95-s") {
					t.Fatalf("检索越账号：%q 命中 %q", q, it.SessionID)
				}
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	p := func(pct float64) time.Duration {
		idx := int(float64(len(all)) * pct)
		if idx >= len(all) {
			idx = len(all) - 1
		}
		return all[idx]
	}
	result := map[string]any{
		"queries": len(all), "recordsPerAccount": 2000, "tasksPerAccount": 2000, "corpusBytes": bytesTotal, "meanRecordBytes": bytesTotal / 4000, "chunks": chunksTotal, "fullSize": os.Getenv("KITE_HISTORY_P95_FULL_SIZE") == "1",
		"p50Ms": float64(p(0.50).Microseconds()) / 1000, "p95Ms": float64(p(0.95).Microseconds()) / 1000,
		"p99Ms": float64(p(0.99).Microseconds()) / 1000, "mysqlVersion": "8.0.13", "at": time.Now().UTC().Format(time.RFC3339),
	}
	if raw, err := json.MarshalIndent(result, "", "  "); err == nil {
		t.Logf("search latency: %s", raw)
		_ = os.MkdirAll("../../../docs/validation/visual/v0.27.1", 0o755)
		_ = os.WriteFile("../../../docs/validation/visual/v0.27.1/search-latency.json", append(raw, '\n'), 0o644)
	}
	if p95 := p(0.95); p95 > time.Second {
		t.Fatalf("p95 = %v，超过 1s", p95)
	}
}

func ngramTokenSize(ctx context.Context, pg *MySQLStore) (int, error) {
	var v int
	err := pg.db.QueryRowContext(ctx, "SELECT @@ngram_token_size").Scan(&v)
	return v, err
}

// Extract rendered conversation text, not JSON keys/UUIDs from the source files.
func loadSearchCorpus(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir("../convproj/testdata/claude")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("../convproj/testdata/claude", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		projection := convproj.New(convproj.Options{SessionID: "p95-" + e.Name(), Vendor: convproj.VendorClaude})
		projection.FeedBatchNoDefer(archiveLines(raw), time.Now().UnixMilli())
		text := convproj.RecordText(projection.Record(convproj.RecordOptions{EndedAt: time.Now().UnixMilli()}))
		b.WriteString(text)
		b.WriteByte('\n')
	}
	if strings.TrimSpace(b.String()) == "" {
		t.Fatal("real corpus replay produced no text")
	}
	return b.String()
}

func buildSearchBody(corpus string, i int) string {
	size, large := 20<<10, 128<<10
	if os.Getenv("KITE_HISTORY_P95_FULL_SIZE") == "1" {
		size, large = 16<<10, 256<<10
	}
	if i%10 == 0 {
		size = large
	}
	prefix := fmt.Sprintf("会话编号 xkh-p95-s%04d 发布脚本 release notes\n", i)
	body := prefix + strings.Repeat(corpus, size/len(corpus)+1)
	cut := size
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return body[:cut] + strings.Repeat(" ", size-cut)
}
