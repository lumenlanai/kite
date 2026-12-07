package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// ── 回洗的迁移进度──────────────────────────────────────
//
// 🔴 回洗是一次**跨全部账户的生产数据迁移**，不是一个手动脚本。
// 第一版把游标交给运维的 shell 变量，于是它缺了迁移该有的三样：
// 进度不持久、没有执行记录、靠人记得去调。这个文件补的就是这三样。

// archiveRescrubState 是某个 vendor 的回洗进度。
type archiveRescrubState = ext.ArchiveRescrubState

// archiveRescrubStateStore 是进度的持久化面。
// 没实现它的部署（内存兜底）回洗照跑，只是**不记进度**——如实降级，不假装记了。
type archiveRescrubStateStore interface {
	// BeginRescrub 抢这个 vendor 的回洗锁。ok=false 表示已经有别的副本在跑。
	// restart=true 时把进度清零重来（已经翻到底之后要再洗一遍才用得上）。
	BeginRescrub(ctx context.Context, vendor string, now, staleBefore time.Time, restart bool) (archiveRescrubState, bool, error)
	// AdvanceRescrub 记一批的成果并续心跳（游标就是断点）。
	AdvanceRescrub(ctx context.Context, vendor string, cursor time.Time, batch archiveRescrubReport, now time.Time) error
	// FinishRescrub 收尾：翻到底了写 finished_at，无论如何都放锁。
	FinishRescrub(ctx context.Context, vendor string, now time.Time, done bool) error
	// GetRescrubState 读进度（查询端点用）。
	GetRescrubState(ctx context.Context, vendor string) (archiveRescrubState, error)
}

// archiveRescrubStaleAfter 是心跳锁的自解时限。
//
// 🔴 锁必须能自己过期：回洗跑几分钟到几十分钟，relay 重启、被杀、断电都可能让它
// 没机会放锁。不设自解的话，一次崩溃就把这个 vendor 的回洗**永久锁死**。
// 取「一批的预算 + 余量」：正常推进中的那一轮绝不会被误判成陈旧。
const archiveRescrubStaleAfter = ext.ArchiveRescrubStaleAfter

// 🔴 实现挂在 mysqlArchiveRepo 上（它已经持有 pg）：与 archiveDigestQueue / archiveTitleSetter
// 同一个既有模式——调用方按接口断言取用，装配处零改动。
var _ archiveRescrubStateStore = (*mysqlArchiveRepo)(nil)

func (s *mysqlArchiveRepo) BeginRescrub(
	ctx context.Context, vendor string, now, staleBefore time.Time, restart bool,
) (archiveRescrubState, bool, error) {
	// 先确保这一行在（第一次跑时还没有）。
	if _, err := s.pg.db.ExecContext(ctx,
		`INSERT INTO archive_rescrub_state (vendor, updated_at) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE vendor=vendor`, vendor, now.UTC()); err != nil {
		return archiveRescrubState{}, false, err
	}
	// 抢锁：没人在跑（心跳空或陈旧）才拿得到。
	query := `UPDATE archive_rescrub_state
	             SET heartbeat_at=?, started_at=COALESCE(started_at, ?), finished_at=NULL, updated_at=?`
	args := []any{now.UTC(), now.UTC(), now.UTC()}
	if restart {
		// 重来一遍：进度清零，游标回到头。
		query = `UPDATE archive_rescrub_state
		            SET heartbeat_at=?, started_at=?, finished_at=NULL, cursor_at=NULL,
		                scanned=0, changed=0, written=0, lines_removed=0, titles_fixed=0, failed=0,
		                updated_at=?`
	}
	query += ` WHERE vendor=? AND (heartbeat_at IS NULL OR heartbeat_at < ?)`
	args = append(args, vendor, staleBefore.UTC())
	result, err := s.pg.db.ExecContext(ctx, query, args...)
	if err != nil {
		return archiveRescrubState{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return archiveRescrubState{}, false, err
	}
	state, getErr := s.GetRescrubState(ctx, vendor)
	return state, affected > 0, getErr
}

func (s *mysqlArchiveRepo) AdvanceRescrub(
	ctx context.Context, vendor string, cursor time.Time, batch archiveRescrubReport, now time.Time,
) error {
	_, err := s.pg.db.ExecContext(ctx,
		`UPDATE archive_rescrub_state
		    SET cursor_at=?, heartbeat_at=?, updated_at=?,
		        scanned=scanned+?, changed=changed+?, written=written+?,
		        lines_removed=lines_removed+?, titles_fixed=titles_fixed+?, failed=failed+?
		  WHERE vendor=?`,
		cursor.UTC(), now.UTC(), now.UTC(),
		batch.Scanned, batch.Changed, batch.Written,
		batch.LinesRemoved, batch.TitlesFixed, batch.Failed, vendor)
	return err
}

func (s *mysqlArchiveRepo) FinishRescrub(
	ctx context.Context, vendor string, now time.Time, done bool,
) error {
	// 🔴 无论翻没翻到底都放锁（heartbeat_at=NULL）：只有翻到底才写 finished_at。
	// 中途失败留着锁，下一次就要等自解时限——那是没必要的等待。
	if done {
		_, err := s.pg.db.ExecContext(ctx,
			`UPDATE archive_rescrub_state SET finished_at=?, heartbeat_at=NULL, updated_at=? WHERE vendor=?`,
			now.UTC(), now.UTC(), vendor)
		return err
	}
	_, err := s.pg.db.ExecContext(ctx,
		`UPDATE archive_rescrub_state SET heartbeat_at=NULL, updated_at=? WHERE vendor=?`,
		now.UTC(), vendor)
	return err
}

func (s *mysqlArchiveRepo) GetRescrubState(ctx context.Context, vendor string) (archiveRescrubState, error) {
	var st archiveRescrubState
	var cursorAt, startedAt, finishedAt, heartbeatAt sql.NullTime
	err := s.pg.db.QueryRowContext(ctx,
		`SELECT vendor, cursor_at, scanned, changed, written, lines_removed, titles_fixed,
		        failed, started_at, finished_at, heartbeat_at
		   FROM archive_rescrub_state WHERE vendor=?`, vendor).
		Scan(&st.Vendor, &cursorAt, &st.Scanned, &st.Changed, &st.Written, &st.LinesRemoved,
			&st.TitlesFixed, &st.Failed, &startedAt, &finishedAt, &heartbeatAt)
	if errors.Is(err, sql.ErrNoRows) {
		// 还没跑过：回一个空进度，不是错误。
		return archiveRescrubState{Vendor: vendor}, nil
	}
	if err != nil {
		return archiveRescrubState{}, err
	}
	if cursorAt.Valid {
		st.CursorAt = &cursorAt.Time
	}
	if startedAt.Valid {
		st.StartedAt = &startedAt.Time
	}
	if finishedAt.Valid {
		st.FinishedAt = &finishedAt.Time
	}
	// 陈旧的心跳不算在跑——判断收敛在这一处，不让每个调用方各写一遍。
	st.Running = heartbeatAt.Valid && time.Since(heartbeatAt.Time) < archiveRescrubStaleAfter
	return st, nil
}
