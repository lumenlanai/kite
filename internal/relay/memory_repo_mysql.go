package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// mysqlMemoryRepo 是上下文层的持久实现（迁移 0081）。
type mysqlMemoryRepo struct {
	pg *MySQLStore
	tx *sql.Tx
}

type memorySQL interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (r *mysqlMemoryRepo) connection() memorySQL {
	if r.tx != nil {
		return r.tx
	}
	return r.pg.db
}

func NewMysqlMemoryRepo(pg *MySQLStore) *mysqlMemoryRepo {
	return &mysqlMemoryRepo{pg: pg}
}

var _ memoryRepo = (*mysqlMemoryRepo)(nil)

const memorySelectColumns = `id, owner, category, project_id, content, evidence_json,
	source, source_ref, sample_count, state, created_at, updated_at,
	read_count, revise_count, last_read_at, library_json, library_version`

func (r *mysqlMemoryRepo) Put(ctx context.Context, entry MemoryEntry) (MemoryEntry, error) {
	entry, err := normalizeMemoryEntry(entry)
	if err != nil {
		return MemoryEntry{}, err
	}
	evidenceJSON, err := json.Marshal(entry.Evidence)
	if err != nil {
		return MemoryEntry{}, err
	}
	libraryJSON, err := json.Marshal(entry.Library)
	if err != nil {
		return MemoryEntry{}, err
	}
	now := time.Now().UTC()
	if entry.ID == "" {
		entry.ID = "mem_" + uuid.NewString()
		entry.CreatedAt = now
	}
	entry.UpdatedAt = now
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	_, err = r.connection().ExecContext(ctx,
		`INSERT INTO memories (id, owner, category, project_id, content, evidence_json,
		   source, source_ref, sample_count, state, created_at, updated_at,library_json)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE
		   category=VALUES(category), project_id=VALUES(project_id), content=VALUES(content),
		   evidence_json=VALUES(evidence_json), source=VALUES(source), source_ref=VALUES(source_ref),
		   sample_count=VALUES(sample_count), state=VALUES(state), updated_at=VALUES(updated_at),
		   revise_count=memories.revise_count+1,library_version=memories.library_version+1`,
		entry.ID, entry.Owner, string(entry.Category), entry.ProjectID, entry.Content, evidenceJSON,
		entry.Source, entry.SourceRef, entry.SampleCount, entry.State, entry.CreatedAt, entry.UpdatedAt, libraryJSON,
	)
	if err != nil {
		return MemoryEntry{}, err
	}
	saved, found, err := r.Get(ctx, entry.Owner, entry.ID)
	if err != nil {
		return MemoryEntry{}, err
	}
	if !found {
		return MemoryEntry{}, errMemoryNotFound
	}
	return saved, nil
}

func (r *mysqlMemoryRepo) Get(ctx context.Context, owner, id string) (MemoryEntry, bool, error) {
	row := r.connection().QueryRowContext(ctx,
		`SELECT `+memorySelectColumns+` FROM memories WHERE owner=? AND id=?`, owner, id)
	return scanMemoryEntry(row)
}

func (r *mysqlMemoryRepo) List(
	ctx context.Context, owner string, category MemoryCategory, includeDisabled bool,
) ([]MemoryEntry, error) {
	query := `SELECT ` + memorySelectColumns + ` FROM memories WHERE owner=?`
	args := []any{owner}
	if category != "" {
		query += ` AND category=?`
		args = append(args, string(category))
	}
	if !includeDisabled {
		query += ` AND state=?`
		args = append(args, MemoryStateActive)
	}
	query += ` ORDER BY updated_at DESC LIMIT 1000`
	rows, err := r.connection().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MemoryEntry, 0, 8)
	for rows.Next() {
		entry, _, err := scanMemoryEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortMemoryEntries(out)
	return out, nil
}

func (r *mysqlMemoryRepo) Search(
	ctx context.Context, owner string, category MemoryCategory, query string, limit int,
) ([]MemoryEntry, error) {
	all, err := r.List(ctx, owner, category, false)
	if err != nil {
		return nil, err
	}
	return filterMemoriesByQuery(all, query, limit), nil
}

func (r *mysqlMemoryRepo) Query(
	ctx context.Context, owner string, opts memoryQueryOptions,
) ([]MemoryEntry, error) {
	all, err := r.List(ctx, owner, opts.Category, opts.IncludeDisabled)
	if err != nil {
		return nil, err
	}
	return queryMemories(all, opts), nil
}

// TouchRead 见 memoryRepo.TouchRead：一次 UPDATE 记完这一批。
// 🔴 调用方异步调它，写不进去只落 Warn——统计错一次没有后果，
// 检索因为统计失败而变慢或报错才是真问题。
func (r *mysqlMemoryRepo) TouchRead(ctx context.Context, owner string, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+2)
	args = append(args, at.UTC(), owner)
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := r.pg.db.ExecContext(ctx,
		`UPDATE memories SET read_count=read_count+1, last_read_at=?
		  WHERE owner=? AND id IN (`+placeholders+`)`, args...)
	return err
}

func (r *mysqlMemoryRepo) SetState(ctx context.Context, owner, id, state string) (MemoryEntry, error) {
	if state != MemoryStateActive && state != MemoryStateDisabled {
		return MemoryEntry{}, memoryNotAllowed("state", MemoryStateActive, MemoryStateDisabled)
	}
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE memories SET state=?, updated_at=?, revise_count=revise_count+1,library_version=library_version+1
		   WHERE owner=? AND id=?`,
		state, time.Now().UTC(), owner, id)
	if err != nil {
		return MemoryEntry{}, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		// 值没变时 MySQL 也报 0 行，回读一次再判断在不在。
		entry, found, getErr := r.Get(ctx, owner, id)
		if getErr != nil {
			return MemoryEntry{}, getErr
		}
		if !found {
			return MemoryEntry{}, errMemoryNotFound
		}
		return entry, nil
	}
	entry, found, err := r.Get(ctx, owner, id)
	if err != nil {
		return MemoryEntry{}, err
	}
	if !found {
		return MemoryEntry{}, errMemoryNotFound
	}
	return entry, nil
}

func (r *mysqlMemoryRepo) UpdateContent(ctx context.Context, owner, id, content string) (MemoryEntry, error) {
	content = strings.TrimSpace(content)
	if err := validateMemoryContent(content); err != nil {
		return MemoryEntry{}, err
	}
	if _, err := r.pg.db.ExecContext(ctx,
		`UPDATE memories SET content=?, updated_at=?, revise_count=revise_count+1,library_version=library_version+1
		   WHERE owner=? AND id=?`,
		content, time.Now().UTC(), owner, id,
	); err != nil {
		return MemoryEntry{}, err
	}
	entry, found, err := r.Get(ctx, owner, id)
	if err != nil {
		return MemoryEntry{}, err
	}
	if !found {
		return MemoryEntry{}, errMemoryNotFound
	}
	return entry, nil
}

func (r *mysqlMemoryRepo) Delete(ctx context.Context, owner, id string) error {
	result, err := r.connection().ExecContext(ctx, `DELETE FROM memories WHERE owner=? AND id=?`, owner, id)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return errMemoryNotFound
	}
	return nil
}

func (r *mysqlMemoryRepo) DeleteCategory(
	ctx context.Context, owner string, category MemoryCategory,
) (int, error) {
	query := `DELETE FROM memories WHERE owner=?`
	args := []any{owner}
	if category != "" {
		query += ` AND category=?`
		args = append(args, string(category))
	}
	result, err := r.pg.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	affected, _ := result.RowsAffected()
	return int(affected), nil
}

func (r *mysqlMemoryRepo) GetSettings(ctx context.Context, owner string) (MemorySettings, error) {
	var out MemorySettings
	var lastRunAt, digestStartedAt sql.NullTime
	err := r.pg.db.QueryRowContext(ctx,
		`SELECT context_enabled, agent_machine_id, agent, cadence,
		        last_run_at, last_run_status, last_run_archives, last_run_ms,
		        last_run_trigger, last_run_changes, digest_started_at, revision, updated_at
		   FROM memory_settings WHERE owner=?`, owner,
	).Scan(&out.ContextEnabled, &out.AgentMachineID, &out.Agent, &out.Cadence,
		&lastRunAt, &out.LastRunStatus, &out.LastRunArchives, &out.LastRunMillis,
		&out.LastRunTrigger, &out.LastRunChanges, &digestStartedAt, &out.Revision, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultMemorySettings(), nil
	}
	if err != nil {
		return MemorySettings{}, err
	}
	if lastRunAt.Valid {
		at := lastRunAt.Time
		out.LastRunAt = &at
	}
	if digestStartedAt.Valid {
		at := digestStartedAt.Time.UTC()
		out.DigestStartedAt = &at
	}
	return out, nil
}

// BeginDigest 抢「正在整理」这个位置。
//
// 🔴 一条 UPDATE 就是全部的并发控制：`digest_started_at IS NULL OR < staleBefore`
// 让两个并发请求里只有一个能把它从空改成 now，另一个影响 0 行。
// 不走 PutSettings 那条乐观并发路径——那把锁管的是「用户在改设置」，
// 与「有一轮整理在跑」互不相干，混在一起会互相顶掉。
func (r *mysqlMemoryRepo) BeginDigest(
	ctx context.Context, owner string, now, staleBefore time.Time,
) (MemorySettings, bool, error) {
	if strings.TrimSpace(owner) == "" {
		return MemorySettings{}, false, errMemoryOwnerRequired
	}
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE memory_settings SET digest_started_at=?
		  WHERE owner=? AND (digest_started_at IS NULL OR digest_started_at < ?)`,
		now.UTC(), owner, staleBefore.UTC(),
	)
	if err != nil {
		return MemorySettings{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return MemorySettings{}, false, err
	}
	settings, getErr := r.GetSettings(ctx, owner)
	if getErr != nil {
		return MemorySettings{}, affected > 0, getErr
	}
	return settings, affected > 0, nil
}

// ListDueForDigest 捞「设置上说了要自动整理」的账号。
//
// 只按设置筛，不判断到没到点：到点与否要读 registry 和会话，仓储层够不着也不该够着。
// 云端候选必须先配置记忆智能体，团队版在运行时从本人工作空间与派活策略取目标。
//
// 🔴 **排序必须是「最久没整理的优先」，不能按 owner**（自省抓到，五门都验不到）：
// 这条查询带 LIMIT，按 owner 排等于给字典序靠后的账号判了死刑——账号一多，
// 他们选了「每天一次」却永远轮不到，而那正是本版要修的那个病。
// 从没整理过的（last_run_at IS NULL）排最前，其次是隔得最久的。
func (r *mysqlMemoryRepo) ListDueForDigest(
	ctx context.Context, limit int, teamEdition bool,
) ([]MemoryDigestCandidate, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT owner, cadence, last_run_at, digest_started_at, agent_machine_id, agent
		   FROM memory_settings
		  WHERE context_enabled=1 AND cadence<>? AND (? OR (agent_machine_id<>'' AND agent<>''))
		  ORDER BY last_run_at IS NULL DESC, last_run_at ASC, owner
		  LIMIT ?`, MemoryCadenceManual, teamEdition, limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]MemoryDigestCandidate, 0, 8)
	for rows.Next() {
		var candidate MemoryDigestCandidate
		var lastRunAt, digestStartedAt sql.NullTime
		if err := rows.Scan(&candidate.Owner, &candidate.Cadence, &lastRunAt,
			&digestStartedAt, &candidate.AgentMachineID, &candidate.Agent); err != nil {
			return nil, err
		}
		if lastRunAt.Valid {
			at := lastRunAt.Time.UTC()
			candidate.LastRunAt = &at
		}
		if digestStartedAt.Valid {
			at := digestStartedAt.Time.UTC()
			candidate.DigestStartedAt = &at
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

func (r *mysqlMemoryRepo) EndDigest(ctx context.Context, owner string) error {
	if strings.TrimSpace(owner) == "" {
		return errMemoryOwnerRequired
	}
	_, err := r.pg.db.ExecContext(ctx,
		`UPDATE memory_settings SET digest_started_at=NULL WHERE owner=?`, owner,
	)
	return err
}

func (r *mysqlMemoryRepo) PutSettings(
	ctx context.Context, owner string, settings MemorySettings,
) (MemorySettings, error) {
	if strings.TrimSpace(owner) == "" {
		return MemorySettings{}, errMemoryOwnerRequired
	}
	if !validMemoryCadence(settings.Cadence) {
		return MemorySettings{}, memoryNotAllowed("cadence", MemoryCadenceManual, MemoryCadenceDaily, MemoryCadenceIdle)
	}
	current, err := r.GetSettings(ctx, owner)
	if err != nil {
		return MemorySettings{}, err
	}
	if settings.Revision != current.Revision {
		return MemorySettings{}, errMemoryConflict
	}
	next := settings
	next.Revision = current.Revision + 1
	next.UpdatedAt = time.Now().UTC()
	var lastRunAt any
	if next.LastRunAt != nil {
		lastRunAt = *next.LastRunAt
	}
	// 乐观并发：WHERE revision=? 命中 0 行即表示有人先写了一版。
	result, err := r.pg.db.ExecContext(ctx,
		`INSERT INTO memory_settings (owner, context_enabled, agent_machine_id, agent, cadence,
		   last_run_at, last_run_status, last_run_archives, last_run_ms, last_run_trigger,
		   last_run_changes, revision, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE
		   context_enabled=IF(memory_settings.revision=?, VALUES(context_enabled), memory_settings.context_enabled),
		   agent_machine_id=IF(memory_settings.revision=?, VALUES(agent_machine_id), memory_settings.agent_machine_id),
		   agent=IF(memory_settings.revision=?, VALUES(agent), memory_settings.agent),
		   cadence=IF(memory_settings.revision=?, VALUES(cadence), memory_settings.cadence),
		   last_run_at=IF(memory_settings.revision=?, VALUES(last_run_at), memory_settings.last_run_at),
		   last_run_status=IF(memory_settings.revision=?, VALUES(last_run_status), memory_settings.last_run_status),
		   last_run_archives=IF(memory_settings.revision=?, VALUES(last_run_archives), memory_settings.last_run_archives),
		   last_run_ms=IF(memory_settings.revision=?, VALUES(last_run_ms), memory_settings.last_run_ms),
		   last_run_trigger=IF(memory_settings.revision=?, VALUES(last_run_trigger), memory_settings.last_run_trigger),
		   last_run_changes=IF(memory_settings.revision=?, VALUES(last_run_changes), memory_settings.last_run_changes),
		   updated_at=IF(memory_settings.revision=?, VALUES(updated_at), memory_settings.updated_at),
		   revision=IF(memory_settings.revision=?, VALUES(revision), memory_settings.revision)`,
		owner, next.ContextEnabled, next.AgentMachineID, next.Agent, next.Cadence,
		lastRunAt, next.LastRunStatus, next.LastRunArchives, next.LastRunMillis,
		normalizeMemoryTrigger(next.LastRunTrigger), next.LastRunChanges, next.Revision, next.UpdatedAt,
		current.Revision, current.Revision, current.Revision, current.Revision, current.Revision,
		current.Revision, current.Revision, current.Revision, current.Revision, current.Revision,
		current.Revision, current.Revision,
	)
	if err != nil {
		return MemorySettings{}, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return MemorySettings{}, errMemoryConflict
	}
	stored, err := r.GetSettings(ctx, owner)
	if err != nil {
		return MemorySettings{}, err
	}
	if stored.Revision != next.Revision {
		return MemorySettings{}, errMemoryConflict
	}
	return stored, nil
}

func scanMemoryEntry(row rowScanner) (MemoryEntry, bool, error) {
	var out MemoryEntry
	var evidenceJSON, libraryJSON []byte
	var category string
	var lastReadAt sql.NullTime
	err := row.Scan(&out.ID, &out.Owner, &category, &out.ProjectID, &out.Content, &evidenceJSON,
		&out.Source, &out.SourceRef, &out.SampleCount, &out.State, &out.CreatedAt, &out.UpdatedAt,
		&out.ReadCount, &out.ReviseCount, &lastReadAt, &libraryJSON, &out.LibraryVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return MemoryEntry{}, false, nil
	}
	if err != nil {
		return MemoryEntry{}, false, err
	}
	out.Category = MemoryCategory(category)
	if len(libraryJSON) > 0 && string(libraryJSON) != "null" {
		if err := json.Unmarshal(libraryJSON, &out.Library); err != nil {
			return MemoryEntry{}, false, err
		}
	}
	lib, err := normalizeMemoryLibraryInLayer(out.Library, out.Category, memoryLayerOfOwner(out.Owner))
	if err != nil {
		return MemoryEntry{}, false, err
	}
	out.Library = lib
	if lastReadAt.Valid {
		at := lastReadAt.Time.UTC()
		out.LastReadAt = &at
	}
	out.Evidence = []MemoryEvidence{}
	if len(evidenceJSON) > 0 {
		if err := json.Unmarshal(evidenceJSON, &out.Evidence); err != nil {
			return MemoryEntry{}, false, err
		}
	}
	return out, true, nil
}
