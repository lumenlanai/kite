package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// 通知推送流的持久事件日志。
//
// 记的就是 WS 上推出去的那三种帧的载荷（internal/wire/notify.go），一字不改；推送流只是换一条
// 只读的路把同一份东西送出去，并让断线的客户端凭游标补上。
//
// 三条约束（#1162 审查）：
//   - **只为用这条流的账号记**：连上推送流时登记（last_connected_at），只有登记在留存窗口内的
//     账号才写日志——没用这条流的账号一行都不写，也就不多留一份通知副本；
//   - **副本不比原件活得久**：按 created_at 裁剪，窗口取已读 / 未读两种保留期里较短的那个
//     （原件至少活这么久，见 notificationStreamRetentionWindow），与原通知同一轮裁剪；
//   - **同一条通知的 notification.new 只记一次**（dedupe_key）：WS 为了等回执会重推，流里不重复。

// notificationStreamRetain 是每个账号最多保留的条数（与按时间裁剪并行，先到先删）。
// 一条新通知通常伴一条未读计数，置读伴一条已读状态与一条未读计数——够覆盖几百条通知的来去。
const notificationStreamRetain = 1000

// notificationStreamTrimEvery 每追加这么多条按条数修剪一次，把删除摊薄。
const notificationStreamTrimEvery = 100

// NotificationStreamEvent 是日志里的一条。
type NotificationStreamEvent = ext.NotificationStreamEvent

// NotificationStreamLog 是通知推送流的持久边界。
type NotificationStreamLog interface {
	// RegisterNotificationStream 记下这个账号此刻连着推送流（没有就建发号行，游标从 0 起）。
	RegisterNotificationStream(ctx context.Context, owner string, now time.Time) error
	// AppendNotificationStreamEvent 只在账号的登记不早于 activeSince 时才记；dedupeKey 非空且已记过
	// 时不重复记。recorded=false 表示这一帧没进日志（不是错误）。
	AppendNotificationStreamEvent(
		ctx context.Context, owner, eventType, dedupeKey string, payload json.RawMessage, activeSince time.Time,
	) (event NotificationStreamEvent, recorded bool, err error)
	// ListNotificationStreamEvents 按游标升序返回 cursor > since 的事件。
	ListNotificationStreamEvents(ctx context.Context, owner string, since uint64, limit int) ([]NotificationStreamEvent, error)
	// NotificationStreamBounds 返回这个账号还保留着的最早游标与已发到的最大游标；从没发过都为 0。
	NotificationStreamBounds(ctx context.Context, owner string) (oldest, head uint64, err error)
	// PurgeNotificationStreamBefore 删掉 created_at 早于 before 的全部事件。
	PurgeNotificationStreamBefore(ctx context.Context, before time.Time) (int64, error)
	DeleteNotificationStreamAccount(ctx context.Context, owner string) error
}

var errNotificationStreamInvalid = errors.New("notification stream event invalid")

func validNotificationStreamEvent(owner, eventType, dedupeKey string, payload json.RawMessage) bool {
	return strings.TrimSpace(owner) != "" && len(owner) <= 191 && len(dedupeKey) <= 191 &&
		validNotificationStreamType(eventType) && len(payload) > 0 && json.Valid(payload)
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

type memNotificationStreamEvent struct {
	NotificationStreamEvent
	dedupeKey string
}

type memNotificationStreamLog struct {
	mu        sync.RWMutex
	events    map[string][]memNotificationStreamEvent
	heads     map[string]uint64
	connected map[string]time.Time
}

func newMemNotificationStreamLog() *memNotificationStreamLog {
	return &memNotificationStreamLog{
		events:    make(map[string][]memNotificationStreamEvent),
		heads:     make(map[string]uint64),
		connected: make(map[string]time.Time),
	}
}

func (l *memNotificationStreamLog) RegisterNotificationStream(_ context.Context, owner string, now time.Time) error {
	if strings.TrimSpace(owner) == "" {
		return errNotificationStreamInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.connected[owner] = now.UTC()
	if _, found := l.heads[owner]; !found {
		l.heads[owner] = 0
	}
	return nil
}

func (l *memNotificationStreamLog) AppendNotificationStreamEvent(
	_ context.Context, owner, eventType, dedupeKey string, payload json.RawMessage, activeSince time.Time,
) (NotificationStreamEvent, bool, error) {
	if !validNotificationStreamEvent(owner, eventType, dedupeKey, payload) {
		return NotificationStreamEvent{}, false, errNotificationStreamInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	connected, registered := l.connected[owner]
	if !registered || connected.Before(activeSince) {
		return NotificationStreamEvent{}, false, nil
	}
	if dedupeKey != "" {
		for _, existing := range l.events[owner] {
			if existing.dedupeKey == dedupeKey {
				return existing.NotificationStreamEvent, false, nil
			}
		}
	}
	l.heads[owner]++
	event := NotificationStreamEvent{
		Cursor: l.heads[owner], Owner: owner, Type: eventType,
		Payload: append(json.RawMessage(nil), payload...), CreatedAt: time.Now().UTC(),
	}
	rows := append(l.events[owner], memNotificationStreamEvent{NotificationStreamEvent: event, dedupeKey: dedupeKey})
	if len(rows) > notificationStreamRetain {
		rows = append([]memNotificationStreamEvent(nil), rows[len(rows)-notificationStreamRetain:]...)
	}
	l.events[owner] = rows
	return event, true, nil
}

func (l *memNotificationStreamLog) ListNotificationStreamEvents(
	_ context.Context, owner string, since uint64, limit int,
) ([]NotificationStreamEvent, error) {
	limit = normalizeSharedEventPage(limit)
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]NotificationStreamEvent, 0, limit)
	for _, row := range l.events[owner] {
		if row.Cursor <= since {
			continue
		}
		event := row.NotificationStreamEvent
		event.Payload = append(json.RawMessage(nil), event.Payload...)
		out = append(out, event)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (l *memNotificationStreamLog) NotificationStreamBounds(_ context.Context, owner string) (uint64, uint64, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	rows := l.events[owner]
	if len(rows) == 0 {
		return 0, l.heads[owner], nil
	}
	return rows[0].Cursor, l.heads[owner], nil
}

func (l *memNotificationStreamLog) PurgeNotificationStreamBefore(_ context.Context, before time.Time) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var removed int64
	for owner, rows := range l.events {
		kept := rows[:0]
		for _, row := range rows {
			if row.CreatedAt.Before(before) {
				removed++
				continue
			}
			kept = append(kept, row)
		}
		l.events[owner] = kept
	}
	return removed, nil
}

func (l *memNotificationStreamLog) DeleteNotificationStreamAccount(_ context.Context, owner string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.events, owner)
	delete(l.heads, owner)
	delete(l.connected, owner)
	return nil
}

// ── MySQL 实现 ──────────────────────────────────────────────────────────────

type mysqlNotificationStreamLog struct {
	pg    *MySQLStore
	fence ext.AccountFenceWriter
}

func NewMysqlNotificationStreamLog(pg *MySQLStore) NotificationStreamLog {
	return &mysqlNotificationStreamLog{pg: pg, fence: openAccountOperations{}}
}

func (l *mysqlNotificationStreamLog) RegisterNotificationStream(ctx context.Context, owner string, now time.Time) error {
	return l.fence.Wrap(ctx, func(ctx context.Context) error {
		if strings.TrimSpace(owner) == "" {
			return errNotificationStreamInvalid
		}
		now = now.UTC()
		tx, err := l.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		// Admission may already have authenticated before account deletion began.
		// Serialize the head write with the fence insert, including the absent-key gap.
		fenced, err := l.fence.FencedTx(ctx, tx, owner)
		if err != nil || fenced {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO notification_stream_heads (owner, last_cursor, updated_at, last_connected_at)
		 VALUES (?,0,?,?) ON DUPLICATE KEY UPDATE last_connected_at=VALUES(last_connected_at)`,
			owner, now, now)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
}

// AppendNotificationStreamEvent 发号并落一条。
//
// 🔴 发号持锁到提交：同一账号的下一笔追加排在 heads 行锁后面，游标的提交顺序与数值顺序一致，
// 读方按 cursor>since 取永远看到无空洞前缀。没登记（或登记已过窗口）的账号 UPDATE 命中 0 行，
// 什么都不写。dedupe_key 撞唯一键时整笔回滚——刚发的号一并撤掉，不留空洞。
func (l *mysqlNotificationStreamLog) AppendNotificationStreamEvent(
	ctx context.Context, owner, eventType, dedupeKey string, payload json.RawMessage, activeSince time.Time,
) (NotificationStreamEvent, bool, error) {
	if !validNotificationStreamEvent(owner, eventType, dedupeKey, payload) {
		return NotificationStreamEvent{}, false, errNotificationStreamInvalid
	}
	var (
		event    NotificationStreamEvent
		recorded bool
		err      error
	)
	for attempt := 0; attempt < 3; attempt++ {
		event, recorded, err = l.appendOnce(ctx, owner, eventType, dedupeKey, payload, activeSince)
		if err == nil || !isMySQLErrorNumber(err, 1213) {
			break
		}
	}
	return event, recorded, err
}

func (l *mysqlNotificationStreamLog) appendOnce(
	ctx context.Context, owner, eventType, dedupeKey string, payload json.RawMessage, activeSince time.Time,
) (NotificationStreamEvent, bool, error) {
	now := time.Now().UTC()
	tx, err := l.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return NotificationStreamEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE notification_stream_heads SET last_cursor=last_cursor+1, updated_at=?
		  WHERE owner=? AND last_connected_at>=?`, now, owner, activeSince.UTC())
	if err != nil {
		return NotificationStreamEvent{}, false, err
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return NotificationStreamEvent{}, false, err
	}
	var cursor uint64
	if err := tx.QueryRowContext(ctx,
		`SELECT last_cursor FROM notification_stream_heads WHERE owner=?`, owner).Scan(&cursor); err != nil {
		return NotificationStreamEvent{}, false, err
	}
	var dedupe any
	if dedupeKey != "" {
		dedupe = dedupeKey
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO notification_stream_events (owner, cursor_id, type, dedupe_key, payload_json, created_at)
		 VALUES (?,?,?,?,?,?)`,
		owner, cursor, eventType, dedupe, []byte(payload), now); err != nil {
		if actionRuntimeDuplicate(err) {
			// 这条通知的 new 已经记过：回滚（连同刚发的号）。
			return NotificationStreamEvent{}, false, nil
		}
		return NotificationStreamEvent{}, false, err
	}
	if cursor%notificationStreamTrimEvery == 0 && cursor > notificationStreamRetain {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM notification_stream_events WHERE owner=? AND cursor_id<=?`,
			owner, cursor-notificationStreamRetain); err != nil {
			return NotificationStreamEvent{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return NotificationStreamEvent{}, false, err
	}
	return NotificationStreamEvent{Cursor: cursor, Owner: owner, Type: eventType, Payload: payload, CreatedAt: now}, true, nil
}

func (l *mysqlNotificationStreamLog) ListNotificationStreamEvents(
	ctx context.Context, owner string, since uint64, limit int,
) ([]NotificationStreamEvent, error) {
	limit = normalizeSharedEventPage(limit)
	rows, err := l.pg.db.QueryContext(ctx,
		`SELECT cursor_id, type, payload_json, created_at FROM notification_stream_events
		  WHERE owner=? AND cursor_id>? ORDER BY cursor_id LIMIT ?`, owner, since, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]NotificationStreamEvent, 0, limit)
	for rows.Next() {
		event := NotificationStreamEvent{Owner: owner}
		var payload []byte
		if err := rows.Scan(&event.Cursor, &event.Type, &payload, &event.CreatedAt); err != nil {
			return nil, err
		}
		event.Payload = json.RawMessage(payload)
		event.CreatedAt = event.CreatedAt.UTC()
		out = append(out, event)
	}
	return out, rows.Err()
}

func (l *mysqlNotificationStreamLog) NotificationStreamBounds(ctx context.Context, owner string) (uint64, uint64, error) {
	var head uint64
	err := l.pg.db.QueryRowContext(ctx,
		`SELECT last_cursor FROM notification_stream_heads WHERE owner=?`, owner).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	var oldest sql.NullInt64
	if err := l.pg.db.QueryRowContext(ctx,
		`SELECT MIN(cursor_id) FROM notification_stream_events WHERE owner=?`, owner).Scan(&oldest); err != nil {
		return 0, 0, err
	}
	if !oldest.Valid {
		return 0, head, nil
	}
	return uint64(oldest.Int64), head, nil
}

// PurgeNotificationStreamBefore 分批删，避免一条大 DELETE 长时间占锁。
func (l *mysqlNotificationStreamLog) PurgeNotificationStreamBefore(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	for {
		result, err := l.pg.db.ExecContext(ctx,
			`DELETE FROM notification_stream_events WHERE created_at<? LIMIT 5000`, before.UTC())
		if err != nil {
			return total, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return total, err
		}
		total += affected
		if affected < 5000 {
			return total, nil
		}
	}
}

func (l *mysqlNotificationStreamLog) DeleteNotificationStreamAccount(ctx context.Context, owner string) error {
	tx, err := l.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_stream_events WHERE owner=?`, owner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_stream_heads WHERE owner=?`, owner); err != nil {
		return err
	}
	return tx.Commit()
}
