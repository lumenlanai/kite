package relay

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/wire"
)

// 会话记录检索：正文进 session_record_text 的 FULLTEXT（ngram），
// 标题与结局走 agent_tasks 的 LIKE。只搜脱敏后的记录正文（R9）。
const (
	recordTextChunkBytes = 16 << 10
	recordTextMaxChunks  = 16
	historySearchMax     = 20
	historySearchScanCap = 200
)

// sqlDB 取底层 *sql.DB：生产上 a.db 就是 *MySQLStore（实现 readinessProbe）；内存态时返回 nil。
func (a *App) sqlDB() *sql.DB {
	if pg, ok := a.db.(*MySQLStore); ok && pg != nil {
		return pg.db
	}
	return nil
}

// 每账号每分钟 30 次检索（与约定同口径）。包级单例：检索没有别的状态要挂。
var historySearchLimiter = ratelimit.NewKeyed(30, 10)

var errSearchUnavailable = errors.New("search_unavailable")

// indexRecordText 在记录 ready 时派生检索正文（daemon 交的与补算的同一入口）。
// 记录被取代（R1）或删除时先删旧块，再写新块。
func (a *App) indexRecordText(ctx context.Context, row SessionArchive, rec wire.ConvRecord) {
	db := a.sqlDB()
	if db == nil {
		return
	}
	if state, ok := a.archiveRecordState(ctx, row); !ok || state.State != wire.ConvRecordStateReady {
		return
	}
	body := convproj.RecordText(rec)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := replaceRecordText(ctx, db, row.AccountID, row.ID, row.SessionID, rec.TaskID, body); err != nil {
		a.log.Warn("会话记录检索正文写入失败", zap.String("archive", row.ID), zap.Error(err))
	}
}

func replaceRecordText(ctx context.Context, db *sql.DB, owner, archiveID, sessionID, taskID, body string) error {
	if tx := recordTx(ctx); tx != nil {
		return replaceRecordTextTx(ctx, tx, owner, archiveID, sessionID, taskID, body)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := replaceRecordTextTx(ctx, tx, owner, archiveID, sessionID, taskID, body); err != nil {
		return err
	}
	return tx.Commit()
}
func replaceRecordTextTx(ctx context.Context, tx *sql.Tx, owner, archiveID, sessionID, taskID, body string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_record_text WHERE archive_id=?`, archiveID); err != nil {
		return err
	}
	chunks := splitRecordText(body, recordTextChunkBytes, recordTextMaxChunks)
	for i, chunk := range chunks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_record_text
			(owner, archive_id, session_id, task_id, chunk_no, body) VALUES (?,?,?,?,?,?)`,
			owner, archiveID, sessionID, taskID, i, chunk); err != nil {
			return err
		}
	}
	return nil
}

// splitRecordText 按字节切块并把切点退到字符边界；最多 max 块（超出丢弃尾部）。
func splitRecordText(s string, size, max int) []string {
	if s == "" || size <= 0 || max <= 0 {
		return nil
	}
	out := make([]string, 0, max)
	for len(s) > 0 && len(out) < max {
		n := size
		if n > len(s) {
			n = len(s)
		}
		for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
			n--
		}
		if n == 0 {
			_, n = utf8.DecodeRuneInString(s)
		}
		out = append(out, s[:n])
		s = s[n:]
	}
	return out
}

// searchHistory 按标题 / 结局 / 正文检索。owner 是调用者，所有查询都带 owner 等值（不越账号）。
func (a *App) searchHistory(ctx context.Context, owner, q string, limit int, after string) (wire.HistorySearchPage, error) {
	q = strings.TrimSpace(q)
	if n := utf8.RuneCountInString(q); n == 0 || n > 100 {
		return wire.HistorySearchPage{}, errors.New(wire.HistoryErrInvalidQuery)
	}
	if limit <= 0 {
		limit = historySearchMax
	}
	if limit > historySearchMax {
		limit = historySearchMax
	}
	db := a.sqlDB()
	if db == nil {
		return wire.HistorySearchPage{}, errSearchUnavailable
	}
	offset, _ := strconv.Atoi(after)
	if offset < 0 {
		offset = 0
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	like := "%" + escapeLikePattern(q) + "%"
	items := make([]wire.HistorySearchItem, 0, 32)

	// 标题与结局。
	rows, err := db.QueryContext(ctx, `
		SELECT id, main_session_id, title, ended_at, end_note, COALESCE(history_at, ended_at)
		  FROM agent_tasks
		 WHERE owner=? AND deleted_at IS NULL AND ended_at IS NOT NULL
		   AND (title LIKE ? ESCAPE '\\' OR end_note LIKE ? ESCAPE '\\')
		 ORDER BY COALESCE(history_at, ended_at) DESC, id DESC LIMIT ?`, owner, like, like, historySearchScanCap)
	if err != nil {
		return wire.HistorySearchPage{}, errSearchUnavailable
	}
	for rows.Next() {
		var id, sid, title, note string
		var endedAt time.Time
		var historyAt sql.NullTime
		if err := rows.Scan(&id, &sid, &title, &endedAt, &note, &historyAt); err != nil {
			rows.Close()
			return wire.HistorySearchPage{}, errSearchUnavailable
		}
		item := wire.HistorySearchItem{
			TaskID:    id,
			SessionID: sid,
			Title:     title,
			Outcome:   note,
			EndedAt:   endedAt.UnixMilli(),
			Hit:       wire.HistorySearchHit{Field: wire.HistoryHitTitle},
		}
		if historyAt.Valid {
			item.HistoryAt = historyAt.Time.UnixMilli()
		}
		if !containsFold(title, q) && containsFold(note, q) {
			item.Hit = wire.HistorySearchHit{Field: wire.HistoryHitOutcome}
		}
		items = append(items, item)
	}
	rows.Close()

	// 正文（至少两个字才查；一个字只查标题与结局）。
	if utf8.RuneCountInString(q) >= 2 {
		bodyHits, err := a.searchRecordText(ctx, db, owner, q, items)
		if err != nil {
			return wire.HistorySearchPage{}, err
		}
		items = append(items, bodyHits...)
	}

	rank := func(it wire.HistorySearchItem) int {
		switch it.Hit.Field {
		case wire.HistoryHitTitle:
			return 0
		case wire.HistoryHitOutcome:
			return 1
		}
		return 2
	}
	sort.SliceStable(items, func(i, j int) bool {
		ri, rj := rank(items[i]), rank(items[j])
		if ri != rj {
			return ri < rj
		}
		if items[i].HistoryAt != items[j].HistoryAt {
			return items[i].HistoryAt > items[j].HistoryAt
		}
		return items[i].TaskID+items[i].SessionID > items[j].TaskID+items[j].SessionID
	})
	page := wire.HistorySearchPage{Items: []wire.HistorySearchItem{}}
	if offset >= len(items) {
		return page, nil
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	page.Items = items[offset:end]
	if end < len(items) {
		page.Next = strconv.Itoa(end)
	}
	return page, nil
}

// searchRecordText 查正文命中：FULLTEXT 取前 200 块，按会话 / 归档归并，每条取最靠前的一块做片段。
func (a *App) searchRecordText(ctx context.Context, db *sql.DB, owner, q string, existing []wire.HistorySearchItem) ([]wire.HistorySearchItem, error) {
	match, ok := fulltextPhrase(q)
	if !ok {
		return nil, nil
	}
	seen := map[string]struct{}{}
	for _, it := range existing {
		seen[it.SessionID] = struct{}{}
	}
	rows, err := db.QueryContext(ctx, `
		SELECT t.archive_id, t.session_id, t.task_id, t.body
		  FROM session_record_text t
		  JOIN session_archives a ON a.id = t.archive_id
		  LEFT JOIN agent_tasks task ON task.id=t.task_id AND task.owner=t.owner
		 WHERE t.owner=? AND a.status='archived' AND a.state='active'
		   AND (t.task_id='' OR (task.id IS NOT NULL AND task.deleted_at IS NULL))
		   AND MATCH(t.body) AGAINST(? IN BOOLEAN MODE)
		 LIMIT ?`, owner, match, historySearchScanCap)
	if err != nil {
		return nil, errSearchUnavailable
	}
	defer rows.Close()
	out := []wire.HistorySearchItem{}
	for rows.Next() {
		var archiveID, sessionID, taskID, body string
		if err := rows.Scan(&archiveID, &sessionID, &taskID, &body); err != nil {
			return nil, errSearchUnavailable
		}
		key := sessionID
		if key == "" {
			key = archiveID
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, wire.HistorySearchItem{
			TaskID:    taskID,
			SessionID: sessionID,
			ArchiveID: archiveID,
			Hit:       wire.HistorySearchHit{Field: wire.HistoryHitContent, Snippet: snippetAround(body, q, 40)},
		})
	}
	return out, rows.Err()
}

// fulltextPhrase 把查询包成短语并转义布尔运算符：`+ - > < ( ) ~ * " @` 一律按字面。
func fulltextPhrase(q string) (string, bool) {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range q {
		switch r {
		case '"', '+', '-', '>', '<', '(', ')', '~', '*', '@', '\\':
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	s := strings.TrimSpace(b.String())
	return s, len(s) > 2
}

// snippetAround 取命中处前后各 radius 个字符；正文里找不到原词（ngram 命中）时取开头。
func snippetAround(body, q string, radius int) string {
	runes := []rune(body)
	idx := strings.Index(strings.ToLower(body), strings.ToLower(q))
	if idx < 0 {
		if len(runes) > radius*2 {
			return string(runes[:radius*2]) + "…"
		}
		return body
	}
	start := utf8.RuneCountInString(body[:idx])
	lo := start - radius
	if lo < 0 {
		lo = 0
	}
	hi := start + utf8.RuneCountInString(q) + radius
	if hi > len(runes) {
		hi = len(runes)
	}
	s := string(runes[lo:hi])
	if lo > 0 {
		s = "…" + s
	}
	if hi < len(runes) {
		s += "…"
	}
	return s
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// getHistorySearch 是 GET /v1/history/search（网页）。
func (a *App) getHistorySearch(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	if historySearchLimiter != nil {
		if ok, retry := historySearchLimiter.Allow(actor); !ok {
			c.Header("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			c.JSON(429, gin.H{"error": wire.HistoryErrRateLimited})
			return
		}
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	page, err := a.searchHistory(c.Request.Context(), actor, c.Query("q"), limit, c.Query("after"))
	if err != nil {
		switch {
		case err.Error() == wire.HistoryErrInvalidQuery:
			c.JSON(400, gin.H{"error": wire.HistoryErrInvalidQuery})
		default:
			c.JSON(503, gin.H{"error": wire.HistoryErrUnavailable})
		}
		return
	}
	c.JSON(200, page)
}
