package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"

	"github.com/lumenlanai/kite/notify"
)

// 数据回填不进入 schema migrations，也不占用 0136/0137。读取走主键游标、
// 每页 3000、每次更新最多 750 个已存在的主键，独立自动提交，无长事务/范围 UPDATE。
// 每页让出 100ms；请求与后台退出共用根 ctx，单页 10s 超时。重启从头重扫，已迁行不再写。
//
// 回填的内容：category=system 的行里，**不是运营公告**的，按类型改到它该进的分类
// （notify.CategoryForType：会话 / 机器 / 发布 / 密钥 → session，安全 → security，
// 分享 → share，没有归属 → other）。系统公告页签只收运营公告，分类在写入端定死，读的时候不再过滤。
func notificationBackfillWait(ctx context.Context, delay time.Duration) error {
	attempt := 0
	return schedule.Retry(ctx, "sb.category.page.wait", schedule.RetryPolicy{MaxAttempts: 2, InitialInterval: delay}, func(context.Context) (bool, error) {
		attempt++
		if attempt == 1 {
			return true, errWaitingSB
		}
		return false, nil
	})
}

type sessionCategoryBackfill struct {
	rules               notify.Rules
	db                  *sql.DB
	batchSize           int
	pause               func(context.Context) error
	notificationAfter   string
	notificationCeiling string
	notificationStarted bool
	notificationDone    bool
	streamAfter         notificationStreamKey
	streamCeiling       notificationStreamKey
	streamStarted       bool
	streamDone          bool
	// 本进程已改到各目标分类的行数（notifications 表与通知流事件分开记），完成时写进日志，作为影响面的实测数。
	movedNotifications map[notify.Category]int
	movedStream        map[notify.Category]int
}

func newSessionCategoryBackfill(db *sql.DB, rules notify.Rules) *sessionCategoryBackfill {
	return &sessionCategoryBackfill{rules: rules, db: db, batchSize: 3000, pause: func(ctx context.Context) error { return notificationBackfillWait(ctx, 100*time.Millisecond) },
		movedNotifications: map[notify.Category]int{}, movedStream: map[notify.Category]int{}}
}

// 启动立即返回；不等待扫描/锁等待/重试。返回 done 供 shutdown 在关 DB 前等取消完成。
func startSessionCategoryBackfill(ctx context.Context, db readinessProbe, log *zap.Logger, rules notify.Rules) <-chan struct{} {
	done := make(chan struct{})
	pg, ok := db.(*MySQLStore)
	if !ok || pg == nil {
		close(done)
		return done
	}
	worker := newSessionCategoryBackfill(pg.db, rules)
	local := schedule.New(nil)
	finished := false
	work, cancel := context.WithCancel(ctx)
	spec := categorySpecSB("sb.notification.categories.standalone", func(context.Context) (bool, error) { return !finished, nil })
	// Standalone keeps the historical whole-scan/retry contract. Main uses the
	// bounded one-page Spec, so its 30s per-turn timeout must not cut this scan.
	spec.Timeout = 24 * time.Hour
	spec.Budget = schedule.Budget{Reads: 1200, Writes: 7200, RowsWritten: 1800000}
	handle, err := local.Register(spec, func(ctx context.Context) (schedule.Outcome, error) {
		err := schedule.Retry(ctx, "sb.category.standalone.retry", schedule.RetryPolicy{MaxAttempts: 8, InitialInterval: notificationBackfillRetryDelay(0), Multiplier: 2, MaxInterval: notificationBackfillRetryDelay(7)}, func(ctx context.Context) (bool, error) { err := worker.run(ctx); return err != nil, err })
		finished = true
		defer cancel()
		if err != nil && ctx.Err() == nil {
			log.Error("notification session backfill retry limit reached", zap.Error(err))
		}
		return sbResult(1, err)
	})
	if err != nil {
		panic(err)
	}
	go func() { defer close(done); defer cancel(); local.Start(work); handle.Kick(); local.Wait() }()
	return done
}

func (b *sessionCategoryBackfill) run(ctx context.Context) error {
	if err := b.notifications(ctx); err != nil {
		return err
	}
	return b.stream(ctx)
}

func (b *sessionCategoryBackfill) notifications(ctx context.Context) error {
	if b.notificationDone {
		return nil
	}
	if !b.notificationStarted {
		if err := b.db.QueryRowContext(ctx, "SELECT id FROM notifications ORDER BY id DESC LIMIT 1").Scan(&b.notificationCeiling); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		b.notificationStarted = true
	}
	for {
		next, err := b.notificationPage(ctx, b.notificationAfter, b.notificationCeiling)
		if err != nil {
			return err
		}
		if next == "" {
			b.notificationDone = true
			return nil
		}
		b.notificationAfter = next
		if err := b.pause(ctx); err != nil {
			return err
		}
	}
}

func (b *sessionCategoryBackfill) notificationPage(parent context.Context, after, ceiling string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	rows, err := b.db.QueryContext(ctx, "SELECT id,type,category FROM notifications FORCE INDEX (PRIMARY) WHERE id>? AND id<=? ORDER BY id LIMIT ?", after, ceiling, b.batchSize)
	if err != nil {
		return "", err
	}
	byTarget := map[notify.Category][]string{}
	next := ""
	for rows.Next() {
		var id, typ, cat string
		if err := rows.Scan(&id, &typ, &cat); err != nil {
			_ = rows.Close()
			return "", err
		}
		next = id
		if cat == "system" && !notify.IsAnnouncementType(typ) {
			target := b.rules.CategoryForType(typ)
			byTarget[target] = append(byTarget[target], id)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return "", err
	}
	for target, ids := range byTarget {
		for start := 0; start < len(ids); start += 750 {
			part := ids[start:min(start+750, len(ids))]
			args := make([]any, 0, len(part)+1)
			args = append(args, string(target))
			for _, id := range part {
				args = append(args, id)
			}
			// 再验原分类与「不是公告」，不能覆盖扫描后发生的并发更改。
			query := "UPDATE notifications SET category=? WHERE id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(part)), ",") + ") AND category='system' AND type NOT IN (" + announcementTypeSQL() + ")"
			res, err := b.db.ExecContext(ctx, query, args...)
			if err != nil {
				return "", err
			}
			if n, err := res.RowsAffected(); err == nil {
				b.movedNotifications[target] += int(n)
			}
		}
	}
	return next, nil
}

// announcementTypeSQL 是运营公告类型（含别名）的 SQL 列表，只由常量组成。
func announcementTypeSQL() string {
	return "'" + notify.TypeAnnouncement + "','system.announcement'"
}

type notificationStreamKey struct {
	owner  string
	cursor uint64
}

func (b *sessionCategoryBackfill) stream(ctx context.Context) error {
	if b.streamDone {
		return nil
	}
	if !b.streamStarted {
		err := b.db.QueryRowContext(ctx, "SELECT owner,cursor_id FROM notification_stream_events ORDER BY owner DESC,cursor_id DESC LIMIT 1").Scan(&b.streamCeiling.owner, &b.streamCeiling.cursor)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		b.streamStarted = true
	}
	for {
		next, err := b.streamPage(ctx, b.streamAfter, b.streamCeiling)
		if err != nil {
			return err
		}
		if next.owner == "" {
			b.streamDone = true
			return nil
		}
		b.streamAfter = next
		if err := b.pause(ctx); err != nil {
			return err
		}
	}
}

func (b *sessionCategoryBackfill) streamPage(parent context.Context, after, ceiling notificationStreamKey) (notificationStreamKey, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	rows, err := b.db.QueryContext(ctx, `SELECT owner,cursor_id,type,
 COALESCE(JSON_UNQUOTE(JSON_EXTRACT(payload_json,'$.category')),''),
 COALESCE(JSON_UNQUOTE(JSON_EXTRACT(payload_json,'$.notifType')),'')
 FROM notification_stream_events FORCE INDEX (PRIMARY)
 WHERE (owner>? OR (owner=? AND cursor_id>?)) AND (owner<? OR (owner=? AND cursor_id<=?))
 ORDER BY owner,cursor_id LIMIT ?`, after.owner, after.owner, after.cursor, ceiling.owner, ceiling.owner, ceiling.cursor, b.batchSize)
	if err != nil {
		return notificationStreamKey{}, err
	}
	keysByTarget := map[notify.Category][]notificationStreamKey{}
	var next notificationStreamKey
	for rows.Next() {
		var key notificationStreamKey
		var typ, cat, notifType string
		if err := rows.Scan(&key.owner, &key.cursor, &typ, &cat, &notifType); err != nil {
			_ = rows.Close()
			return notificationStreamKey{}, err
		}
		next = key
		if typ == "notification.new" && cat == "system" && notifType != "" && !notify.IsAnnouncementType(notifType) {
			target := b.rules.CategoryForType(notifType)
			keysByTarget[target] = append(keysByTarget[target], key)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return notificationStreamKey{}, err
	}
	for target, keys := range keysByTarget {
		for start := 0; start < len(keys); start += 750 {
			part := keys[start:min(start+750, len(keys))]
			args := make([]any, 0, len(part)*2+1)
			args = append(args, string(target))
			terms := make([]string, 0, len(part))
			for _, key := range part {
				terms = append(terms, "(?,?)")
				args = append(args, key.owner, key.cursor)
			}
			query := `UPDATE notification_stream_events FORCE INDEX (PRIMARY) SET payload_json=JSON_SET(payload_json,'$.category',?) WHERE (owner,cursor_id) IN (` + strings.Join(terms, ",") + `) AND type='notification.new' AND JSON_UNQUOTE(JSON_EXTRACT(payload_json,'$.category'))='system' AND JSON_UNQUOTE(JSON_EXTRACT(payload_json,'$.notifType')) NOT IN (` + announcementTypeSQL() + `)`
			res, err := b.db.ExecContext(ctx, query, args...)
			if err != nil {
				return notificationStreamKey{}, err
			}
			if n, err := res.RowsAffected(); err == nil {
				b.movedStream[target] += int(n)
			}
		}
	}
	return next, nil
}

func notificationBackfillRetryDelay(attempt int) time.Duration {
	return time.Duration(1<<min(attempt, 6)) * time.Second
}

func (b *sessionCategoryBackfill) notificationCeilingSB(ctx context.Context) error {
	return b.db.QueryRowContext(ctx, "SELECT id FROM notifications ORDER BY id DESC LIMIT 1").Scan(&b.notificationCeiling)
}
func (b *sessionCategoryBackfill) streamCeilingSB(ctx context.Context) error {
	return b.db.QueryRowContext(ctx, "SELECT owner,cursor_id FROM notification_stream_events ORDER BY owner DESC,cursor_id DESC LIMIT 1").Scan(&b.streamCeiling.owner, &b.streamCeiling.cursor)
}
