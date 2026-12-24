package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	kitdigest "github.com/lumenlanai/kite/kit/digest"
)

// action_dossier_store_mysql.go —— ActionDossierStore 的 MySQL 实现（迁移 0150）。

// laneListLimit 是 ListLanes 的单次返回上限；快照里的补查也按它判断是否可能被截断。
const laneListLimit = 200

type mysqlActionDossierStore struct {
	ca2TelemetryBinding
	ca2TaskBinding
	pg                  *MySQLStore
	syncWake            func()
	robinSyncLabel      string
	observePut          func(context.Context, *sql.Tx, ActionDocPut, int) error
	beforeAccountDelete func(context.Context, string) error
}

func jsonOrNil(v any) any {
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == "null" || string(raw) == "[]" {
		return nil
	}
	return string(raw)
}

func decodeStrings(raw sql.NullString) []string {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(raw.String), &out)
	return out
}

func (s *mysqlActionDossierStore) PutDoc(ctx context.Context, p ActionDocPut) (ActionDoc, error) {
	return s.putDocWriteCA2(ctx, p)
}

func (s *mysqlActionDossierStore) rawPutDocCA2(ctx context.Context, p ActionDocPut) (ActionDoc, error) {
	if p.Owner == "" || p.TaskID == "" || !validDocPath(p.Path) {
		return ActionDoc{}, errDocPathInvalid
	}
	if len(p.Content) > actionDocMaxBytes {
		return ActionDoc{}, errDocTooLarge
	}
	kind := p.Kind
	if kind == "" {
		kind = docKindOf(p.Path)
	}
	if !validDocKind(kind) {
		kind = docKindOther
	}
	digest := kitdigest.Bytes(p.Content)
	var out ActionDoc
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionDoc{}, err
	}
	commit := false
	defer func() {
		if !commit {
			_ = tx.Rollback()
		}
	}()
	// 同一条行动的写入串行化：锁住任务行，版本号和总量核对才不会被并发写穿。
	lockedTask, lockErr := readTaskFreshCA2(ctx, tx, p.Owner, p.TaskID, true, false)
	if lockErr != nil || lockedTask.Owner != p.Owner {
		return ActionDoc{}, errActionNotFound
	}
	var trashState string
	stateErr := tx.QueryRowContext(ctx, "SELECT state FROM agent_task_docs WHERE owner=? AND task_id=? AND path=? ORDER BY version DESC LIMIT 1", p.Owner, p.TaskID, p.Path).Scan(&trashState)
	if stateErr == nil && (trashState == "trashed" || trashState == "purging") {
		return ActionDoc{}, storageErr("doc_in_trash", map[string]any{"path": p.Path})
	}
	if stateErr != nil && !errors.Is(stateErr, sql.ErrNoRows) {
		return ActionDoc{}, stateErr
	}
	var lastVersion int
	var lastSHA, lastKind, lastState string
	var lastFinal sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT version, sha256, finalized_at,kind,state FROM agent_task_docs WHERE task_id=? AND path=? ORDER BY version DESC LIMIT 1`, p.TaskID, p.Path).Scan(&lastVersion, &lastSHA, &lastFinal, &lastKind, &lastState)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return ActionDoc{}, err
	default:
		if lastState == "active" && lastSHA == digest && lastKind == kind {
			doc, _, getErr := s.getDocTx(ctx, tx, p.Owner, p.TaskID, p.Path, lastVersion, false)
			if getErr != nil {
				return ActionDoc{}, getErr
			}
			commit = true
			return doc, tx.Commit()
		}
		if lastState == "active" && lastFinal.Valid && !p.AllowFinalized {
			return ActionDoc{}, errDocFinalized
		}
	}
	var total sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT SUM(size) FROM agent_task_docs WHERE task_id=? AND owner=? AND state='active'`, p.TaskID, p.Owner).Scan(&total); err != nil {
		return ActionDoc{}, err
	}
	lanePaths, err := dossierLanePathsQ(ctx, tx, p.Owner, p.TaskID)
	if err != nil {
		return ActionDoc{}, err
	}
	class := dossierDocClass(p.Path, len(p.Content), p.Content, lanePaths, false)
	if err := (dossierWritePolicy{}).check(class, total.Int64, int64(len(p.Content))); err != nil {
		return ActionDoc{}, err
	}
	now := p.Now.UTC()
	rev, err := advanceDossierCursorTx(ctx, tx, p.Owner, p.TaskID, p.WriterKind+":"+p.WriterID, now)
	if err != nil {
		return ActionDoc{}, err
	}
	var finalized any
	if p.KeepFinalized && lastFinal.Valid {
		finalized = lastFinal.Time
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_docs (task_id, path, version, owner, kind, sha256, size, content, writer_kind, writer_id, created_at,rev,finalized_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.TaskID, p.Path, lastVersion+1, p.Owner, kind, digest, len(p.Content), p.Content, p.WriterKind, p.WriterID, now, rev, finalized); err != nil {
		return ActionDoc{}, err
	}
	if err := storageSyncRefsTx(ctx, tx, p.Owner, p.TaskID, "doc_link", storageRefSource(p.Path, lastVersion+1), string(p.Content)); err != nil {
		return ActionDoc{}, err
	}
	if s.observePut != nil {
		if err := s.observePut(ctx, tx, p, lastVersion+1); err != nil {
			return ActionDoc{}, err
		}
	}
	if err := enqueueRobinReceiptTx(ctx, tx, p, s.robinSyncLabel); err != nil {
		return ActionDoc{}, err
	}
	out = ActionDoc{Rev: rev, TaskID: p.TaskID, Owner: p.Owner, Path: p.Path, Version: lastVersion + 1, Kind: kind, SHA256: digest, Size: len(p.Content), WriterKind: p.WriterKind, WriterID: p.WriterID, CreatedAt: now}
	if p.KeepFinalized && lastFinal.Valid {
		at := lastFinal.Time.UTC()
		out.FinalizedAt = &at
	}
	commit = true
	err = tx.Commit()
	if err == nil && s.syncWake != nil {
		s.syncWake()
	}
	return out, err
}

const actionDocMetaColumns = `task_id, path, version, owner, kind, sha256, size, writer_kind, writer_id, finalized_at, created_at, rev, state`

func scanActionDocMeta(row rowScanner) (ActionDoc, error) {
	var d ActionDoc
	var fin sql.NullTime
	if err := row.Scan(&d.TaskID, &d.Path, &d.Version, &d.Owner, &d.Kind, &d.SHA256, &d.Size, &d.WriterKind, &d.WriterID, &fin, &d.CreatedAt, &d.Rev, &d.State); err != nil {
		return ActionDoc{}, err
	}
	d.CreatedAt = d.CreatedAt.UTC()
	if fin.Valid {
		t := fin.Time.UTC()
		d.FinalizedAt = &t
	}
	return d, nil
}

type queryRower = ext.QueryRower

func (s *mysqlActionDossierStore) getDocTx(ctx context.Context, q queryRower, owner, taskID, path string, version int, withContent bool) (ActionDoc, bool, error) {
	cond, args := `task_id=? AND path=? AND owner=?`, []any{taskID, path, owner}
	if version > 0 {
		cond += ` AND version=?`
		args = append(args, version)
	}
	var storageState string
	if e := q.QueryRowContext(ctx, "SELECT state FROM agent_task_docs WHERE "+cond+" ORDER BY version DESC LIMIT 1", args...).Scan(&storageState); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return ActionDoc{}, false, nil
		}
		return ActionDoc{}, false, e
	}
	if e := storageDocStateError(storageState); e != nil {
		return ActionDoc{}, false, e
	}
	row := q.QueryRowContext(ctx, `SELECT `+actionDocMetaColumns+` FROM agent_task_docs WHERE `+cond+` ORDER BY version DESC LIMIT 1`, args...)
	d, err := scanActionDocMeta(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ActionDoc{}, false, nil
	}
	if err != nil {
		return ActionDoc{}, false, err
	}
	if withContent {
		if err := q.QueryRowContext(ctx, `SELECT content FROM agent_task_docs WHERE state='active' AND task_id=? AND path=? AND version=?`, taskID, path, d.Version).Scan(&d.Content); err != nil {
			return ActionDoc{}, false, err
		}
	}
	return d, true, nil
}

func (s *mysqlActionDossierStore) GetDoc(ctx context.Context, owner, taskID, path string, version int) (ActionDoc, bool, error) {
	return s.getDocTx(ctx, s.pg.db, owner, taskID, path, version, true)
}

func (s *mysqlActionDossierStore) queryDocs(ctx context.Context, q string, args ...any) ([]ActionDoc, error) {
	rows, err := s.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionDoc{}
	for rows.Next() {
		d, err := scanActionDocMeta(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListDocs(ctx context.Context, owner, taskID string) ([]ActionDoc, error) {
	return s.queryDocs(ctx, `SELECT `+actionDocMetaColumns+` FROM agent_task_docs d
		WHERE task_id=? AND owner=? AND d.state='active' AND version=(SELECT MAX(version) FROM agent_task_docs m WHERE m.task_id=d.task_id AND m.path=d.path AND m.state='active')
		ORDER BY path LIMIT 2000`, taskID, owner)
}

func (s *mysqlActionDossierStore) DocsSummary(ctx context.Context, owner, taskID string, keyPaths []string) (ActionDocsSummary, error) {
	out := ActionDocsSummary{KeyFiles: []ActionDoc{}}
	if err := s.pg.db.QueryRowContext(ctx, actionDocsCountSQL, taskID, owner).Scan(&out.Files, &out.Writes); err != nil {
		return ActionDocsSummary{}, err
	}
	args := []any{taskID, owner}
	for _, p := range keyPaths {
		args = append(args, p)
	}
	key, err := s.queryDocs(ctx, actionDocsKeySQL(len(keyPaths)), args...)
	if err != nil {
		return ActionDocsSummary{}, err
	}
	out.KeyFiles = key
	return out, nil
}

func (s *mysqlActionDossierStore) ListDocVersions(ctx context.Context, owner, taskID, path string) ([]ActionDoc, error) {
	return s.queryDocs(ctx, `SELECT `+actionDocMetaColumns+` FROM agent_task_docs WHERE task_id=? AND owner=? AND path=? AND state='active' ORDER BY version LIMIT 500`, taskID, owner, path)
}

func (s *mysqlActionDossierStore) DossierBytes(ctx context.Context, owner, taskID string) (dossierBytes, error) {
	lanePaths, err := dossierLanePathsQ(ctx, s.pg.db, owner, taskID)
	if err != nil {
		return dossierBytes{}, err
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT path,size,state FROM agent_task_docs WHERE owner=? AND task_id=? AND state IN ('active','trashed')`, owner, taskID)
	if err != nil {
		return dossierBytes{}, err
	}
	defer rows.Close()
	var total dossierBytes
	for rows.Next() {
		var path, state string
		var size int
		if err := rows.Scan(&path, &size, &state); err != nil {
			return dossierBytes{}, err
		}
		total.add(path, size, state, lanePaths)
	}
	return total, rows.Err()
}

func (s *mysqlActionDossierStore) UpsertRef(ctx context.Context, r ActionRef) error {
	return s.upsertRefWriteCA2(ctx, r)
}

func (s *mysqlActionDossierStore) rawUpsertRefCA2(ctx context.Context, r ActionRef) error {
	tx, err := s.lockTaskTx(ctx, r.Owner, r.TaskID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var label, pin string
	err = tx.QueryRowContext(ctx, `SELECT label,pin FROM agent_task_refs WHERE task_id=? AND owner=? AND kind=? AND ref=?`, r.TaskID, r.Owner, r.Kind, r.Ref).Scan(&label, &pin)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if found && label == r.Label && pin == r.Pin {
		return tx.Commit()
	}
	if !found {
		var n int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_task_refs WHERE task_id=? AND owner=?`, r.TaskID, r.Owner).Scan(&n); err != nil {
			return err
		}
		if n >= actionRefsMax {
			return dossierFullError{Reason: "refs"}
		}
	}
	rev, err := advanceDossierCursorTx(ctx, tx, r.Owner, r.TaskID, "relay", time.Now())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_task_refs(task_id,kind,ref,owner,label,pin,created_at,rev) VALUES(?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE label=VALUES(label),pin=VALUES(pin),rev=VALUES(rev)`, r.TaskID, r.Kind, r.Ref, r.Owner, r.Label, r.Pin, r.CreatedAt.UTC(), rev)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM agent_task_ref_tombstones WHERE task_id=? AND owner=? AND kind=? AND ref=?`, r.TaskID, r.Owner, r.Kind, r.Ref); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *mysqlActionDossierStore) ListRefs(ctx context.Context, owner, taskID string) ([]ActionRef, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT task_id, kind, ref, owner, label, pin, created_at, rev FROM agent_task_refs WHERE task_id=? AND owner=? ORDER BY created_at, kind, ref LIMIT 500`, taskID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionRef{}
	for rows.Next() {
		var r ActionRef
		if err := rows.Scan(&r.TaskID, &r.Kind, &r.Ref, &r.Owner, &r.Label, &r.Pin, &r.CreatedAt, &r.Rev); err != nil {
			return nil, err
		}
		r.CreatedAt = r.CreatedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

const actionLaneColumns = `task_id, lane_key, owner, title, agent, model, effort, brief_doc, report_doc, status, session_id, history_json, sort_order, updated_at, contract_json, rev, lane_role, coordinator_lane`

func scanActionLane(row rowScanner) (ActionLane, error) {
	var l ActionLane
	var history, contract sql.NullString
	var obsoleteAgent, obsoleteModel, obsoleteEffort string
	if err := row.Scan(&l.TaskID, &l.LaneKey, &l.Owner, &l.Title, &obsoleteAgent, &obsoleteModel, &obsoleteEffort, &l.BriefDoc, &l.ReportDoc, &l.Status, &l.SessionID, &history, &l.SortOrder, &l.UpdatedAt, &contract, &l.Rev, &l.Role, &l.Coordinator); err != nil {
		return ActionLane{}, err
	}
	if contract.Valid {
		if err := json.Unmarshal([]byte(contract.String), &l.Contract); err != nil {
			return ActionLane{}, err
		}
	}
	l.History, l.UpdatedAt = decodeStrings(history), l.UpdatedAt.UTC()
	return l, nil
}

func (s *mysqlActionDossierStore) UpsertLane(ctx context.Context, l ActionLane) (ActionLane, error) {
	return s.upsertLaneWriteCA2(ctx, l)
}

func (s *mysqlActionDossierStore) rawUpsertLaneCA2(ctx context.Context, l ActionLane) (ActionLane, error) {
	syncInput := l
	l.SyncActor = nil
	var normalizeErr error
	l, normalizeErr = normalizeLaneWriteCarrier(l)
	if normalizeErr != nil {
		return ActionLane{}, normalizeErr
	}
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionLane{}, err
	}
	defer func() { _ = tx.Rollback() }()
	lockedTask, lockErr := readTaskFreshCA2(ctx, tx, l.Owner, l.TaskID, true, false)
	if lockErr != nil || lockedTask.Owner != l.Owner {
		return ActionLane{}, errActionNotFound
	}
	cur, err := scanActionLane(tx.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE task_id=? AND lane_key=? FOR UPDATE`, l.TaskID, l.LaneKey))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_task_lanes WHERE task_id=?`, l.TaskID).Scan(&n); err != nil {
			return ActionLane{}, err
		}
		if n >= actionLanesMax {
			return ActionLane{}, dossierFullError{Reason: "lanes"}
		}
		if l.Status == "" {
			l.Status = laneStatusPlanned
		}
		if l.SessionID != "" {
			l.History = appendUnique(l.History, l.SessionID)
		}
		cur = mergeLane(l, l)
	case err != nil:
		return ActionLane{}, err
	default:
		if l.DispatchDeclarationSHA != "" && l.DispatchDeclarationSHA != laneDeclarationSHA(cur) {
			return ActionLane{}, errors.New("preview_stale")
		}
		merged := mergeLane(cur, l)
		if sameDossierLane(cur, merged) {
			// Authenticated confirmation can enqueue evidence even when the
			// persisted lane is unchanged; it must not advance the object rev.
			if err := enqueueRobinLaneTx(ctx, tx, cur, syncInput, s.robinSyncLabel); err != nil {
				return ActionLane{}, err
			}
			err = tx.Commit()
			if err == nil && s.syncWake != nil {
				s.syncWake()
			}
			return cur, err
		}
		cur = merged
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE task_id=? AND owner=?`, l.TaskID, l.Owner)
	if err != nil {
		return ActionLane{}, err
	}
	var lanes []ActionLane
	for rows.Next() {
		v, scanErr := scanActionLane(rows)
		if scanErr != nil {
			rows.Close()
			return ActionLane{}, scanErr
		}
		lanes = append(lanes, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return ActionLane{}, err
	}
	if err := validateLaneCoordinator(cur, lanes); err != nil {
		return ActionLane{}, err
	}
	cur.DispatchDeclarationSHA = ""
	cur.DeclarationOnly = false
	cur.Owner = l.Owner
	writer := "relay"
	if syncInput.SyncActor != nil {
		writer = syncInput.SyncActor.writer()
	}
	cur.Rev, err = advanceDossierCursorTx(ctx, tx, l.Owner, l.TaskID, writer, l.UpdatedAt)
	if err != nil {
		return ActionLane{}, err
	}
	planned := plannedLaneCarrier(cur)
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_lanes (`+actionLaneColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE title=VALUES(title), agent=IF(?,VALUES(agent),agent), model=IF(?,VALUES(model),model), effort=IF(?,VALUES(effort),effort), brief_doc=VALUES(brief_doc),
		  report_doc=VALUES(report_doc), status=VALUES(status), session_id=VALUES(session_id), history_json=VALUES(history_json), sort_order=VALUES(sort_order), updated_at=VALUES(updated_at), contract_json=VALUES(contract_json),rev=VALUES(rev),lane_role=VALUES(lane_role),coordinator_lane=VALUES(coordinator_lane)`,
		cur.TaskID, cur.LaneKey, cur.Owner, cur.Title, planned.Agent, planned.Model, planned.Effort, cur.BriefDoc, cur.ReportDoc, cur.Status, cur.SessionID,
		jsonOrNil(cur.History), cur.SortOrder, cur.UpdatedAt.UTC(), jsonOrNil(cur.Contract), cur.Rev, cur.Role, cur.Coordinator, cur.Contract != nil && cur.Contract.Planned != nil, cur.Contract != nil && cur.Contract.Planned != nil, cur.Contract != nil && cur.Contract.Planned != nil); err != nil {
		return ActionLane{}, err
	}
	if cur.Role != "coordinator" {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_task_lanes SET coordinator_lane='',rev=?,updated_at=? WHERE owner=? AND task_id=? AND coordinator_lane=?`, cur.Rev, cur.UpdatedAt, cur.Owner, cur.TaskID, cur.LaneKey); err != nil {
			return ActionLane{}, err
		}
	}
	if err := storageLaneRefsTx(ctx, tx, cur); err != nil {
		return ActionLane{}, err
	}
	if err := enqueueRobinLaneTx(ctx, tx, cur, syncInput, s.robinSyncLabel); err != nil {
		return ActionLane{}, err
	}
	err = tx.Commit()
	if err == nil && s.syncWake != nil {
		s.syncWake()
	}
	return cur, err
}

func (s *mysqlActionDossierStore) GetLane(ctx context.Context, owner, taskID, laneKey string) (ActionLane, bool, error) {
	l, err := scanActionLane(s.pg.db.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE task_id=? AND lane_key=? AND owner=?`, taskID, laneKey, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return ActionLane{}, false, nil
	}
	return l, err == nil, err
}

func (s *mysqlActionDossierStore) ListLanes(ctx context.Context, owner, taskID string) ([]ActionLane, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE task_id=? AND owner=? ORDER BY sort_order, lane_key LIMIT `+strconv.Itoa(laneListLimit), taskID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionLane{}
	for rows.Next() {
		l, err := scanActionLane(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const actionTodoColumns = `id, task_id, owner, body, who, state, lane_key, decision_id, refs_json, created_at, updated_at, kind, links_json, version, done_at, done_by, rev, submission_id`

func scanActionTodo(row rowScanner) (ActionTodo, error) {
	var t ActionTodo
	var refs, links sql.NullString
	var doneAt sql.NullTime
	if err := row.Scan(&t.ID, &t.TaskID, &t.Owner, &t.Body, &t.Who, &t.State, &t.LaneKey, &t.DecisionID, &refs, &t.CreatedAt, &t.UpdatedAt, &t.Kind, &links, &t.Version, &doneAt, &t.DoneBy, &t.Rev, &t.submissionID); err != nil {
		return ActionTodo{}, err
	}
	t.Refs, t.CreatedAt, t.UpdatedAt = decodeStrings(refs), t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	if links.Valid && links.String != "" {
		_ = json.Unmarshal([]byte(links.String), &t.Links)
	}
	if doneAt.Valid {
		v := doneAt.Time.UTC()
		t.DoneAt = &v
	}
	return t, nil
}

func (s *mysqlActionDossierStore) ListTodos(ctx context.Context, owner, taskID string, openOnly bool) ([]ActionTodo, error) {
	q := `SELECT ` + actionTodoColumns + ` FROM agent_task_todos WHERE task_id=? AND owner=?`
	if openOnly {
		q += ` AND state='open'`
	}
	rows, err := s.pg.db.QueryContext(ctx, q+` ORDER BY id`, taskID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionTodo{}
	for rows.Next() {
		t, err := scanActionTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListOpenUserTodos(ctx context.Context, owner string, taskIDs []string, limit int) ([]ActionTodo, error) {
	out := []ActionTodo{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(taskIDs)+2)
	for _, id := range taskIDs {
		args = append(args, id)
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+actionTodoColumns+` FROM agent_task_todos WHERE task_id IN (?`+
		strings.Repeat(",?", len(taskIDs)-1)+`) AND owner=? AND state='open' AND who='user' ORDER BY id LIMIT ?`, append(args, owner, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanActionTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func appendActionLogTx(ctx context.Context, tx *sql.Tx, e ActionLogEntry) (ActionLogEntry, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_task_log (task_id, owner, kind, body, writer, refs_json, at) VALUES (?,?,?,?,?,?,?)`, e.TaskID, e.Owner, e.Kind, e.Body, e.Writer, jsonOrNil(e.Refs), e.At.UTC())
	if err != nil {
		return ActionLogEntry{}, err
	}
	e.ID, err = res.LastInsertId()
	return e, err
}

func (s *mysqlActionDossierStore) AppendLog(ctx context.Context, e ActionLogEntry) (ActionLogEntry, error) {
	if e.Idem == nil {
		res, err := s.pg.db.ExecContext(ctx, `INSERT INTO agent_task_log (task_id, owner, kind, body, writer, refs_json, at) VALUES (?,?,?,?,?,?,?)`, e.TaskID, e.Owner, e.Kind, e.Body, e.Writer, jsonOrNil(e.Refs), e.At.UTC())
		if err != nil {
			return ActionLogEntry{}, err
		}
		e.ID, err = res.LastInsertId()
		return e, err
	}
	tx, err := s.lockTaskTx(ctx, e.Owner, e.TaskID)
	if err != nil {
		return ActionLogEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if raw, found, err := claimKeyTx(ctx, tx, e.Owner, e.TaskID, e.Idem, e.At); err != nil {
		return ActionLogEntry{}, err
	} else if found {
		var prev ActionLogEntry
		err = json.Unmarshal(raw, &prev)
		prev.Owner, prev.TaskID = e.Owner, e.TaskID
		return prev, err
	}
	e, err = appendActionLogTx(ctx, tx, e)
	if err != nil {
		return ActionLogEntry{}, err
	}
	if err := rememberKeyTx(ctx, tx, e.Owner, e.TaskID, e.Idem, e, e.At); err != nil {
		return ActionLogEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return ActionLogEntry{}, err
	}
	e.Idem = nil
	return e, nil
}

func (s *mysqlActionDossierStore) scanLog(rows *sql.Rows) ([]ActionLogEntry, error) {
	defer rows.Close()
	out := []ActionLogEntry{}
	for rows.Next() {
		var e ActionLogEntry
		var refs sql.NullString
		if err := rows.Scan(&e.ID, &e.TaskID, &e.Owner, &e.Kind, &e.Body, &e.Writer, &refs, &e.At); err != nil {
			return nil, err
		}
		e.Refs, e.At = decodeStrings(refs), e.At.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListLogTail(ctx context.Context, owner, taskID string, limit int) ([]ActionLogEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT id, task_id, owner, kind, body, writer, refs_json, at FROM agent_task_log WHERE task_id=? AND owner=? AND kind<>'dossier_revision' ORDER BY id DESC LIMIT ?`, taskID, owner, limit)
	if err != nil {
		return nil, err
	}
	list, err := s.scanLog(rows)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	return list, nil
}

func (s *mysqlActionDossierStore) ListLogAfter(ctx context.Context, owner, taskID string, afterID int64, limit int) ([]ActionLogEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT id, task_id, owner, kind, body, writer, refs_json, at FROM agent_task_log WHERE task_id=? AND owner=? AND kind<>'dossier_revision' AND id>? ORDER BY id LIMIT ?`, taskID, owner, afterID, limit)
	if err != nil {
		return nil, err
	}
	return s.scanLog(rows)
}

func (s *mysqlActionDossierStore) DeleteAccount(ctx context.Context, owner string) error {
	if s.beforeAccountDelete != nil {
		if err := s.beforeAccountDelete(ctx, owner); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM agent_task_work_records WHERE owner=?`,
		`DELETE FROM agent_task_ref_tombstones WHERE owner=?`, `DELETE FROM agent_task_docs WHERE owner=?`, `DELETE FROM agent_task_refs WHERE owner=?`, `DELETE FROM agent_task_lanes WHERE owner=?`,
		`DELETE FROM agent_task_todos WHERE owner=?`, `DELETE FROM agent_task_log WHERE owner=?`,
		`DELETE FROM agent_task_criteria WHERE owner=?`, `DELETE FROM agent_task_overview_meta WHERE owner=?`,
		`DELETE FROM agent_task_todo_replies WHERE owner=?`, `DELETE FROM agent_task_write_keys WHERE owner=?`,
		`DELETE FROM agent_criteria_proposals WHERE owner=?`, `DELETE FROM action_dependencies WHERE owner=?`,
	} {
		if _, err := s.pg.db.ExecContext(ctx, q, owner); err != nil {
			return err
		}
	}
	return nil
}

// 档案文件目录的查询（EXPLAIN 用例要看同一份 SQL，所以放成常量）。主键是 (task_id, path, version)：
// 目录页按 task_id 前缀 + path 顺序读，不需要文件排序；每个路径只要最大版本那一行。
const actionDocsPageSQL = `SELECT ` + actionDocMetaColumns + ` FROM agent_task_docs d
 WHERE d.owner=? AND d.task_id=? AND d.state='active' AND d.path>? AND d.version=(SELECT MAX(m.version) FROM agent_task_docs m WHERE m.task_id=d.task_id AND m.path=d.path AND m.state='active')
 ORDER BY d.path LIMIT ?`

const actionDocsCountSQL = `SELECT COUNT(DISTINCT path), COUNT(*) FROM agent_task_docs WHERE task_id=? AND owner=? AND state='active'`

// actionDocsKeySQL：指名的几个路径（keyN 个）+ 已定稿的最新版本。
func actionDocsKeySQL(keyN int) string {
	cond := "d.finalized_at IS NOT NULL"
	if keyN > 0 {
		cond = "d.path IN (" + strings.TrimSuffix(strings.Repeat("?,", keyN), ",") + ") OR " + cond
	}
	return `SELECT ` + actionDocMetaColumns + ` FROM agent_task_docs d
		WHERE d.task_id=? AND d.owner=? AND d.state='active' AND d.version=(SELECT MAX(m.version) FROM agent_task_docs m WHERE m.task_id=d.task_id AND m.path=d.path AND m.state='active')
		AND (` + cond + `) ORDER BY d.path LIMIT 2000`
}

func (s *mysqlActionDossierStore) ListDocsPage(ctx context.Context, owner, taskID, after string, limit int) ([]ActionDoc, error) {
	return s.queryDocs(ctx, actionDocsPageSQL, owner, taskID, after, limit)
}

func dossierLanePathsQ(ctx context.Context, q dossierSQLQuery, owner, taskID string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT brief_doc, report_doc FROM agent_task_lanes WHERE owner=? AND task_id=?`, owner, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := map[string]bool{}
	for rows.Next() {
		var brief, report string
		if err := rows.Scan(&brief, &report); err != nil {
			return nil, err
		}
		paths[brief], paths[report] = true, true
	}
	return paths, rows.Err()
}

func (s *mysqlActionDossierStore) LargestDossierFiles(ctx context.Context, owner, taskID string) ([]ext.DossierLargeFile, int, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT path,SUM(size),COUNT(*),COUNT(*) OVER ()
		FROM agent_task_docs WHERE owner=? AND task_id=? AND state='active'
		GROUP BY path ORDER BY SUM(size) DESC,path LIMIT ?`, owner, taskID, dossierLargestCount)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	files := []ext.DossierLargeFile{}
	var total int
	for rows.Next() {
		var file ext.DossierLargeFile
		if err := rows.Scan(&file.Path, &file.Bytes, &file.Versions, &total); err != nil {
			return nil, 0, err
		}
		files = append(files, file)
	}
	return files, total - len(files), rows.Err()
}
