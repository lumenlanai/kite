package relay

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// mysqlArchiveRepo 是 ArchiveRepo 的 MySQL 实现（session_archives 表，迁移 0012 建）。
// 服务启动时装配数据库持久层，使归档跨重启保留。
type mysqlArchiveRepo struct {
	pg *MySQLStore
}

func NewMysqlArchiveRepo(pg *MySQLStore) *mysqlArchiveRepo {
	return &mysqlArchiveRepo{pg: pg}
}

func (r *mysqlArchiveRepo) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.pg.ctx, 10*time.Second)
}

func (r *mysqlArchiveRepo) Save(held context.Context, a SessionArchive) error {
	if err := validArchiveStorageStatus(&a); err != nil {
		return err
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	var tx *sql.Tx
	var exec interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	} = r.pg.db
	if upload := recordTx(held); upload != nil && a.Status != archiveStatusDeleted {
		exec = upload
	} else if a.Status == archiveStatusDeleted {
		var err error
		tx, err = r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		exec = tx
	}
	_, err := exec.ExecContext(ctx, `
		INSERT INTO session_archives
			(id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
			 key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
			state=IF(state='purged','active',state),trashed_at=IF(state='active',NULL,trashed_at),purge_after=IF(state='active',NULL,purge_after),
 machine_name=VALUES(machine_name), title=VALUES(title), vendor=VALUES(vendor), workspace=VALUES(workspace),
			key_jsonl=VALUES(key_jsonl), key_md=VALUES(key_md), key_meta=VALUES(key_meta),
			status=VALUES(status), archive_status=VALUES(archive_status), redacted=VALUES(redacted), raw_size=VALUES(raw_size),
			archived_at=VALUES(archived_at)`,
		a.ID, a.SessionID, a.AccountID, a.MachineID, a.MachineName, a.Title, a.Vendor, a.Workspace,
		a.KeyJSONL, a.KeyMD, a.KeyMeta, a.Status, a.StorageStatus, a.Redacted, a.RawSize, a.ArchivedAt)
	if err != nil || tx == nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM session_record_text WHERE archive_id=?`, a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *mysqlArchiveRepo) ListByAccount(_ context.Context, accountID string, limit int) ([]SessionArchive, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	q := `SELECT id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
			key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at, digested_at
		  FROM session_archives
		  WHERE account_id=? AND status='archived' AND state='active'
		  ORDER BY archived_at DESC`
	args := []any{accountID}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := r.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanArchives(rows)
}

// archiveTitleChunk：一次 IN 查询最多带多少个会话 ID。
const archiveTitleChunk = 200

// TitlesBySessionIDs 见 archiveTitleStore：只要标题，是 InfoBySessionIDs 的窄视图。
func (r *mysqlArchiveRepo) TitlesBySessionIDs(ctx context.Context, accountID string, sessionIDs []string) (map[string]string, error) {
	info, err := r.InfoBySessionIDs(ctx, accountID, sessionIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(info))
	for id, i := range info {
		out[id] = i.Title
	}
	return out, nil
}

// InfoBySessionIDs 走 idx_archives_session，只取 session_id、title、vendor、machine_name 四列，按点名的会话分批查。
func (r *mysqlArchiveRepo) InfoBySessionIDs(_ context.Context, accountID string, sessionIDs []string) (map[string]archivedSessionInfo, error) {
	out := map[string]archivedSessionInfo{}
	for start := 0; start < len(sessionIDs); start += archiveTitleChunk {
		end := start + archiveTitleChunk
		if end > len(sessionIDs) {
			end = len(sessionIDs)
		}
		chunk := sessionIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		args = append(args, accountID)
		for _, id := range chunk {
			args = append(args, id)
		}
		ctx, cancel := r.queryCtx()
		rows, err := r.pg.db.QueryContext(ctx, `SELECT session_id, title, vendor, machine_name FROM session_archives
			WHERE account_id=? AND status='archived' AND state='active' AND title<>'' AND session_id IN (`+placeholders+`)
			ORDER BY archived_at ASC`, args...)
		if err != nil {
			cancel()
			return nil, err
		}
		for rows.Next() {
			var sid string
			var info archivedSessionInfo
			if err := rows.Scan(&sid, &info.Title, &info.Vendor, &info.MachineName); err != nil {
				_ = rows.Close()
				cancel()
				return nil, err
			}
			if strings.TrimSpace(info.Title) != "" {
				out[sid] = info // 升序读，后写的（更新的归档）覆盖旧的
			}
		}
		err = rows.Err()
		_ = rows.Close()
		cancel()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListByMachineIDs 见 ArchiveRepo.ListByMachineIDs（owner 看自己机器上 grantee 归档）。
func (r *mysqlArchiveRepo) ListByMachineIDs(_ context.Context, machineIDs []string, limit int) ([]SessionArchive, error) {
	if len(machineIDs) == 0 {
		return nil, nil
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	placeholders := make([]string, len(machineIDs))
	args := make([]any, 0, len(machineIDs)+1)
	for i, id := range machineIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	q := `SELECT id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
			key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at, digested_at
		  FROM session_archives
		  WHERE machine_id IN (` + strings.Join(placeholders, ",") + `) AND status='archived' AND state='active'
		  ORDER BY archived_at DESC`
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := r.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanArchives(rows)
}

func (r *mysqlArchiveRepo) Get(_ context.Context, id string) (SessionArchive, bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
			key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at, digested_at
		FROM session_archives WHERE id=? AND status='archived' AND state='active' LIMIT 1`, id)
	if err != nil {
		return SessionArchive{}, false, err
	}
	defer rows.Close()
	list, err := scanArchives(rows)
	if err != nil || len(list) == 0 {
		return SessionArchive{}, false, err
	}
	return list[0], true, nil
}

func scanArchives(rows *sql.Rows) ([]SessionArchive, error) {
	var out []SessionArchive
	for rows.Next() {
		var a SessionArchive
		var ws sql.NullString
		var digestedAt sql.NullTime
		if err := rows.Scan(&a.ID, &a.SessionID, &a.AccountID, &a.MachineID, &a.MachineName, &a.Title, &a.Vendor, &ws,
			&a.KeyJSONL, &a.KeyMD, &a.KeyMeta, &a.Status, &a.StorageStatus, &a.Redacted, &a.RawSize, &a.ArchivedAt,
			&digestedAt); err != nil {
			return nil, err
		}
		a.Workspace = ws.String
		// 「什么时候被纳入记忆的」：列早就在，只是从没被取出来过。
		if digestedAt.Valid {
			at := digestedAt.Time.UTC()
			a.DigestedAt = &at
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ── 提炼队列────────────────────────────────────────
//
// 取活口径：没提炼过（digested_at IS NULL），或者提炼逻辑升级了（digest_version 落后）。
// 规则一升级就把 memoryDigestVersion +1，存量自动重新入队，**不必清表**。
// 试过太多次的那几条排掉——失败不写 digested_at 是对的（下轮自然重来），
// 但一条毒药归档会因此被无限重试。

var _ archiveDigestQueue = (*mysqlArchiveRepo)(nil)

func (r *mysqlArchiveRepo) ListPendingDigest(
	ctx context.Context, accountID string, version, limit int,
) ([]SessionArchive, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT id, session_id, account_id, machine_id, machine_name, title, vendor,
		        workspace, key_jsonl, key_md, key_meta, status, redacted, raw_size, archived_at
		   FROM session_archives
		  WHERE account_id=? AND deleted_at IS NULL AND status<>'deleted' AND state='active'
		    AND archive_status='stored' AND (digested_at IS NULL OR digest_version < ?)
		    AND digest_attempts < ?
		  ORDER BY archived_at DESC LIMIT ?`,
		accountID, version, memoryDigestMaxAttempts, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SessionArchive, 0, limit)
	for rows.Next() {
		var a SessionArchive
		var machineName, workspace sql.NullString
		// 三个 Key 必须取：这一批行会被拿去**回查原话**，
		// 而回查要读正文、读正文要有 Key。不取的下场是每一条称呼都因为「这一条没读到」
		// 被丢掉——判据看着在生效，实际上从来没查过。2026-08-24 实验场实撞。
		if err := rows.Scan(&a.ID, &a.SessionID, &a.AccountID, &a.MachineID, &machineName,
			&a.Title, &a.Vendor, &workspace, &a.KeyJSONL, &a.KeyMD, &a.KeyMeta,
			&a.Status, &a.Redacted, &a.RawSize, &a.ArchivedAt,
		); err != nil {
			return nil, err
		}
		a.MachineName, a.Workspace = machineName.String, workspace.String
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *mysqlArchiveRepo) MarkDigested(ctx context.Context, ids []string, version int) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+2)
	args = append(args, time.Now().UTC(), version)
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := r.pg.db.ExecContext(ctx,
		`UPDATE session_archives SET digested_at=?, digest_version=?, digest_attempts=0
		  WHERE id IN (`+placeholders+`)`, args...)
	return err
}

func (r *mysqlArchiveRepo) MarkDigestFailed(ctx context.Context, id string) error {
	_, err := r.pg.db.ExecContext(ctx,
		`UPDATE session_archives SET digest_attempts = digest_attempts + 1 WHERE id=?`, id)
	return err
}

// ── 存量回洗────────────────────────────────────────────

var (
	_ archiveTitleSetter   = (*mysqlArchiveRepo)(nil)
	_ archiveRescrubLister = (*mysqlArchiveRepo)(nil)
)

func (r *mysqlArchiveRepo) SetTitle(ctx context.Context, id, title string) error {
	_, err := r.pg.db.ExecContext(ctx,
		`UPDATE session_archives SET title=? WHERE id=?`, title, id)
	return err
}

// ListForRescrub 按归档时间升序翻页列出某 vendor 的未删归档。
//
// 游标是 archived_at 严格大于：翻页不重不漏。同一时刻有多条时会漏掉同刻的其余几条——
// 回洗本身是幂等的（洗过的第二遍 changed=false），再跑一遍即可，不为此引入复合游标。
func (r *mysqlArchiveRepo) ListForRescrub(
	ctx context.Context, vendor string, after time.Time, limit int,
) ([]SessionArchive, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	query := `SELECT id, session_id, account_id, machine_id, machine_name, title, vendor,
	                 workspace, key_jsonl, key_md, key_meta, status, redacted, raw_size, archived_at
	            FROM session_archives
	           WHERE deleted_at IS NULL AND status<>'deleted' AND state='active'`
	args := []any{}
	if vendor != "" {
		query += ` AND vendor=?`
		args = append(args, vendor)
	}
	if !after.IsZero() {
		query += ` AND archived_at > ?`
		args = append(args, after.UTC())
	}
	query += ` ORDER BY archived_at ASC LIMIT ?`
	args = append(args, limit)
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SessionArchive, 0, limit)
	for rows.Next() {
		var a SessionArchive
		var machineName, workspace sql.NullString
		// 🔴 三个 Key 必须取：回洗要按 Key 读回正文、写回洗过的产物。
		if err := rows.Scan(&a.ID, &a.SessionID, &a.AccountID, &a.MachineID, &machineName,
			&a.Title, &a.Vendor, &workspace, &a.KeyJSONL, &a.KeyMD, &a.KeyMeta,
			&a.Status, &a.Redacted, &a.RawSize, &a.ArchivedAt,
		); err != nil {
			return nil, err
		}
		a.MachineName, a.Workspace = machineName.String, workspace.String
		out = append(out, a)
	}
	return out, rows.Err()
}
